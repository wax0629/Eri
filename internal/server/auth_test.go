package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/wax0629/eri/internal/testkit"
	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
)

func assertAuthMode0600OnUnix(t *testing.T, path string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return
	}
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("os.Lstat(%s): %v", path, err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("%s perm = %04o, want 0600", path, got)
	}
}

func assertNoSecretLeak(t *testing.T, contextLabel, payload string, forbidden ...string) {
	t.Helper()
	for _, secret := range forbidden {
		if secret != "" && strings.Contains(payload, secret) {
			t.Fatalf("%s leaked sensitive substring %q in raw payload:\n%s", contextLabel, secret, payload)
		}
	}
	var decoded any
	if err := json.Unmarshal([]byte(payload), &decoded); err == nil {
		assertNoSecretLeakInValue(t, contextLabel, decoded, forbidden...)
	}
}

func assertNoSecretLeakInValue(t *testing.T, contextLabel string, v any, forbidden ...string) {
	t.Helper()
	switch x := v.(type) {
	case string:
		for _, secret := range forbidden {
			if secret != "" && strings.Contains(x, secret) {
				t.Fatalf("%s leaked sensitive substring %q in decoded JSON string %q", contextLabel, secret, x)
			}
		}
	case []any:
		for _, item := range x {
			assertNoSecretLeakInValue(t, contextLabel, item, forbidden...)
		}
	case map[string]any:
		for k, val := range x {
			assertNoSecretLeakInValue(t, contextLabel, k, forbidden...)
			assertNoSecretLeakInValue(t, contextLabel, val, forbidden...)
		}
	}
}

func TestAuthEndpointsLifecycleAndPermissions(t *testing.T) {
	t.Parallel()

	const envSecret = "sk-env-parallel-0123456789-9a2b"
	authPath := filepath.Join(t.TempDir(), "auth.json")
	authStore, err := model.OpenAuthStore(authPath, model.WithEnvLookup(testkit.EnvLookup(map[string]string{
		"PARALLEL_OPENAI_KEY": envSecret,
	})))
	if err != nil {
		t.Fatalf("OpenAuthStore: %v", err)
	}
	rt, err := core.New(core.WithHome(t.TempDir()), core.WithAuthStore(authStore))
	if err != nil {
		t.Fatalf("core.New: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	srv, err := New(rt)
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	h := srv.Handler()

	// Empty GET /api/auth returns non-null empty list; missing provider returns 404.
	emptyListRec := doAPIRequest(t, h, http.MethodGet, "/api/auth", nil)
	if emptyListRec.Code != http.StatusOK || strings.TrimSpace(emptyListRec.Body.String()) != `{"credentials":[]}` {
		t.Fatalf("empty GET /api/auth = (%d, %s)", emptyListRec.Code, emptyListRec.Body.String())
	}
	assertAPIError(t, doAPIRequest(t, h, http.MethodGet, "/api/auth/openai", nil), http.StatusNotFound, ErrCodeNotFound)

	// PUT plaintext api_key, env-backed bearer, and unset env-var placeholder.
	antView := decodeAPIJSON[model.AuthCredentialView](t, doAPIRequest(t, h, http.MethodPut, "/api/auth/anthropic", strings.NewReader(`{
		"type":"api_key",
		"key":"sk-ant-api03-plaintext-99887766-4c5d",
		"header":"x-api-key"
	}`)), http.StatusOK)
	if antView.Provider != "anthropic" || !antView.Configured || antView.MaskedValue != "sk-****4c5d" || antView.Header != "x-api-key" {
		t.Fatalf("PUT anthropic view = %+v", antView)
	}

	oaiView := decodeAPIJSON[model.AuthCredentialView](t, doAPIRequest(t, h, http.MethodPut, "/api/auth/openai", strings.NewReader(`{
		"type":"bearer",
		"token":"${PARALLEL_OPENAI_KEY}"
	}`)), http.StatusOK)
	if !oaiView.Configured || oaiView.MaskedValue != "sk-****9a2b" || len(oaiView.EnvVars) != 1 || oaiView.EnvVars[0] != "PARALLEL_OPENAI_KEY" {
		t.Fatalf("PUT openai view = %+v", oaiView)
	}

	unsetView := decodeAPIJSON[model.AuthCredentialView](t, doAPIRequest(t, h, http.MethodPut, "/api/auth/pending", strings.NewReader(`{
		"type":"bearer",
		"token":"${MISSING_API_KEY}"
	}`)), http.StatusOK)
	if unsetView.Configured || unsetView.MaskedValue != "" || len(unsetView.EnvVars) != 1 || unsetView.EnvVars[0] != "MISSING_API_KEY" {
		t.Fatalf("PUT unset env view = %+v", unsetView)
	}

	assertAuthMode0600OnUnix(t, authPath)

	// GET /api/auth returns views sorted by provider ID; GET /api/auth/{provider_id} matches.
	list := decodeAPIJSON[authListResponse](t, doAPIRequest(t, h, http.MethodGet, "/api/auth", nil), http.StatusOK)
	if len(list.Credentials) != 3 ||
		list.Credentials[0].Provider != "anthropic" ||
		list.Credentials[1].Provider != "openai" ||
		list.Credentials[2].Provider != "pending" {
		t.Fatalf("GET /api/auth sorted list = %+v", list.Credentials)
	}
	gotOAI := decodeAPIJSON[model.AuthCredentialView](t, doAPIRequest(t, h, http.MethodGet, "/api/auth/openai", nil), http.StatusOK)
	if gotOAI.MaskedValue != "sk-****9a2b" {
		t.Fatalf("GET /api/auth/openai = %+v", gotOAI)
	}

	// DELETE removes entry and returns 404 on subsequent GET/DELETE.
	del := decodeAPIJSON[map[string]any](t, doAPIRequest(t, h, http.MethodDelete, "/api/auth/anthropic", nil), http.StatusOK)
	if del["deleted"] != true || del["provider"] != "anthropic" {
		t.Fatalf("DELETE /api/auth/anthropic = %#v", del)
	}
	assertAPIError(t, doAPIRequest(t, h, http.MethodGet, "/api/auth/anthropic", nil), http.StatusNotFound, ErrCodeNotFound)
	assertAPIError(t, doAPIRequest(t, h, http.MethodDelete, "/api/auth/anthropic", nil), http.StatusNotFound, ErrCodeNotFound)
}

// TestAuthCanaryRedactionInvariant guards Issue #5 §3.2 #9: plaintext keys and expanded ${ENV_VAR}
// values must never appear in any HTTP response, error message, or auth.json on disk.
func TestAuthCanaryRedactionInvariant(t *testing.T) {
	const (
		plaintextCanary = "sk-canary-plaintext-secret-9988776655-z1y2"
		plaintextChunk  = "canary-plaintext-secret-9988776655"
		escapedCanary   = "sk-canary-<&>-escaped-secret-554433-e9f0"
		escapedChunk    = "<&>-escaped-secret-554433"
		shortCanary     = "tiny-canary-99"
		envVarName      = "ERI_CANARY_KEY"
		envCanary       = "sk-canary-env-expanded-4433221100-x7w8"
		envCanaryChunk  = "canary-env-expanded-4433221100"
	)
	t.Setenv(envVarName, envCanary)

	home := t.TempDir()
	rt, err := core.New(core.WithHome(home))
	if err != nil {
		t.Fatalf("core.New: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	srv, err := New(rt)
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	h := srv.Handler()
	authPath := filepath.Join(home, "auth.json")

	// 1. Plaintext long key and short key (<16 runes): HTTP responses must never expose secret or middle chunks.
	for _, tc := range []struct {
		provider  string
		body      string
		wantMask  string
		forbidden []string
	}{
		{
			provider:  "openai",
			body:      `{"type":"bearer","token":"` + plaintextCanary + `"}`,
			wantMask:  "sk-****z1y2",
			forbidden: []string{plaintextCanary, plaintextChunk},
		},
		{
			provider:  "escaped",
			body:      `{"type":"bearer","token":"` + escapedCanary + `"}`,
			wantMask:  "sk-****e9f0",
			forbidden: []string{escapedCanary, escapedChunk},
		},
		{
			provider:  "short",
			body:      `{"type":"api_key","key":"` + shortCanary + `"}`,
			wantMask:  "****",
			forbidden: []string{shortCanary, "tiny", "canary-99"},
		},
	} {
		putRec := doAPIRequest(t, h, http.MethodPut, "/api/auth/"+tc.provider, strings.NewReader(tc.body))
		view := decodeAPIJSON[model.AuthCredentialView](t, putRec, http.StatusOK)
		if !view.Configured || view.MaskedValue != tc.wantMask {
			t.Fatalf("PUT %s view = %+v, want mask %q", tc.provider, view, tc.wantMask)
		}
		assertNoSecretLeak(t, "PUT /api/auth/"+tc.provider, putRec.Body.String(), tc.forbidden...)

		getRec := doAPIRequest(t, h, http.MethodGet, "/api/auth/"+tc.provider, nil)
		_ = decodeAPIJSON[model.AuthCredentialView](t, getRec, http.StatusOK)
		assertNoSecretLeak(t, "GET /api/auth/"+tc.provider, getRec.Body.String(), tc.forbidden...)
	}

	// 2. ${ERI_CANARY_KEY}: HTTP responses and on-disk auth.json must never contain envCanary or its middle chunk.
	envPlaceholder := "${" + envVarName + "}"
	putEnvRec := doAPIRequest(t, h, http.MethodPut, "/api/auth/envprov", strings.NewReader(`{
		"type":"bearer",
		"token":"`+envPlaceholder+`"
	}`))
	envView := decodeAPIJSON[model.AuthCredentialView](t, putEnvRec, http.StatusOK)
	if !envView.Configured || envView.MaskedValue != "sk-****x7w8" || len(envView.EnvVars) != 1 || envView.EnvVars[0] != envVarName {
		t.Fatalf("PUT envprov view = %+v", envView)
	}
	assertNoSecretLeak(t, "PUT /api/auth/envprov", putEnvRec.Body.String(), envCanary, envCanaryChunk, envPlaceholder)

	listRec := doAPIRequest(t, h, http.MethodGet, "/api/auth", nil)
	_ = decodeAPIJSON[authListResponse](t, listRec, http.StatusOK)
	assertNoSecretLeak(t, "GET /api/auth", listRec.Body.String(),
		plaintextCanary, plaintextChunk, escapedCanary, escapedChunk, shortCanary, envCanary, envCanaryChunk)

	diskBytes, err := os.ReadFile(authPath)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", authPath, err)
	}
	assertAuthMode0600OnUnix(t, authPath)
	assertNoSecretLeak(t, "on-disk auth.json", string(diskBytes), envCanary, envCanaryChunk)
	var diskCfg model.AuthConfig
	if err := json.Unmarshal(diskBytes, &diskCfg); err != nil {
		t.Fatalf("unmarshal auth.json: %v", err)
	}
	if got := diskCfg.Providers["envprov"].Token; got != envPlaceholder {
		t.Fatalf("auth.json envprov.token = %q, want %q", got, envPlaceholder)
	}

	// 3. Upstream discover returning 401 while echoing envCanary must still redact completely.
	leakyUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"rejected ` + envCanary + `"}}`))
	}))
	defer leakyUpstream.Close()
	if err := rt.Models().UpsertProvider("envprov", testkit.ProviderCfg("EnvProv", model.WireAPIOpenAIResponses, leakyUpstream.URL+"/v1")); err != nil {
		t.Fatal(err)
	}
	discErrRec := doAPIRequest(t, h, http.MethodPost, "/api/providers/envprov/discover", nil)
	assertAPIError(t, discErrRec, http.StatusBadGateway, ErrCodeUpstreamError)
	assertNoSecretLeak(t, "POST /api/providers/envprov/discover 401", discErrRec.Body.String(), envCanary, envCanaryChunk)

	// 4. Delete responses must not echo secrets.
	delEnvRec := doAPIRequest(t, h, http.MethodDelete, "/api/auth/envprov", nil)
	if delEnvRec.Code != http.StatusOK {
		t.Fatalf("DELETE envprov status = %d", delEnvRec.Code)
	}
	assertNoSecretLeak(t, "DELETE /api/auth/envprov", delEnvRec.Body.String(), envCanary, envCanaryChunk)

	// 5. All error paths receiving canary secrets must never echo them back.
	errCases := []struct {
		name       string
		method     string
		target     string
		body       string
		wantStatus int
		wantCode   string
	}{
		{"unknown field", http.MethodPut, "/api/auth/openai", `{"type":"bearer","token":"` + plaintextCanary + `","extra":1}`, http.StatusBadRequest, ErrCodeInvalidInput},
		{"malformed json", http.MethodPut, "/api/auth/openai", `{"type":"bearer","token":"` + plaintextCanary + `"`, http.StatusBadRequest, ErrCodeInvalidInput},
		{"wrong field type", http.MethodPut, "/api/auth/openai", `{"type":123,"token":"` + plaintextCanary + `"}`, http.StatusBadRequest, ErrCodeInvalidInput},
		{"trailing token", http.MethodPut, "/api/auth/openai", `{"type":"bearer","token":"` + plaintextCanary + `"}{}`, http.StatusBadRequest, ErrCodeInvalidInput},
		{"invalid auth type", http.MethodPut, "/api/auth/openai", `{"type":"oauth","token":"` + plaintextCanary + `"}`, http.StatusBadRequest, ErrCodeInvalidInput},
		{"escaped canary in invalid auth type", http.MethodPut, "/api/auth/escaped", `{"type":"oauth","token":"` + escapedCanary + `"}`, http.StatusBadRequest, ErrCodeInvalidInput},
		{"conflicting key and token", http.MethodPut, "/api/auth/openai", `{"type":"api_key","key":"` + plaintextCanary + `","token":"` + envCanary + `"}`, http.StatusBadRequest, ErrCodeInvalidInput},
		{"invalid header", http.MethodPut, "/api/auth/openai", `{"type":"api_key","key":"` + plaintextCanary + `","header":"Bad Header"}`, http.StatusBadRequest, ErrCodeInvalidInput},
		{"invalid prefix", http.MethodPut, "/api/auth/openai", "{\"type\":\"api_key\",\"key\":\"" + plaintextCanary + "\",\"prefix\":\"Bearer\\nX\"}", http.StatusBadRequest, ErrCodeInvalidInput},
		{"invalid env placeholder", http.MethodPut, "/api/auth/openai", `{"type":"api_key","key":"${UNCLOSED_` + plaintextCanary + `}"}`, http.StatusBadRequest, ErrCodeInvalidInput},
		{"provider mismatch in body", http.MethodPut, "/api/auth/openai", `{"provider":"other","type":"bearer","token":"` + plaintextCanary + `"}`, http.StatusBadRequest, ErrCodeInvalidInput},
		{"invalid path provider_id", http.MethodPut, "/api/auth/bad%2Fid", `{"type":"bearer","token":"` + plaintextCanary + `"}`, http.StatusBadRequest, ErrCodeInvalidInput},
		{"empty secret returns 422", http.MethodPut, "/api/auth/openai", `{"type":"bearer","token":"   "}`, http.StatusUnprocessableEntity, ErrCodeAuthNotConfigured},
		{"oversized body returns 413", http.MethodPut, "/api/auth/openai", `{"type":"bearer","token":"` + plaintextCanary + strings.Repeat("x", int(MaxJSONBodyBytes)) + `"}`, http.StatusRequestEntityTooLarge, ErrCodeRequestTooLarge},
		{"unsupported method 405", http.MethodPost, "/api/auth", `{"type":"bearer","token":"` + plaintextCanary + `"}`, http.StatusMethodNotAllowed, ErrCodeMethodNotAllowed},
	}

	for _, tc := range errCases {
		rec := doAPIRequest(t, h, tc.method, tc.target, strings.NewReader(tc.body))
		assertAPIError(t, rec, tc.wantStatus, tc.wantCode)
		assertNoSecretLeak(t, "error case "+tc.name, rec.Body.String(),
			plaintextCanary, plaintextChunk, escapedCanary, escapedChunk, envCanary, envCanaryChunk, shortCanary)
	}

	// 6. Insecure auth.json symlink rejection must return fixed 500 without leaking paths or secrets.
	if runtime.GOOS != "windows" {
		symHome := t.TempDir()
		symRT, err := core.New(core.WithHome(symHome))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = symRT.Close() })
		symSrv, err := New(symRT)
		if err != nil {
			t.Fatal(err)
		}
		symAuthPath := filepath.Join(symHome, "auth.json")
		if err := os.Remove(symAuthPath); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(symHome, "target.json"), symAuthPath); err != nil {
			t.Fatal(err)
		}
		symRec := doAPIRequest(t, symSrv.Handler(), http.MethodPut, "/api/auth/openai", strings.NewReader(`{
			"type":"bearer","token":"`+plaintextCanary+`"
		}`))
		env := assertAPIError(t, symRec, http.StatusInternalServerError, ErrCodeInternalError)
		if env.Error.Message != "internal server error" {
			t.Fatalf("symlink error message = %q, want fixed safe message", env.Error.Message)
		}
		assertNoSecretLeak(t, "symlink auth.json error", symRec.Body.String(), plaintextCanary, plaintextChunk, symHome)
	}
}

func TestAuthEndpointsClosedRuntimeReturns503WithoutWritingAuthFile(t *testing.T) {
	t.Parallel()

	srv, rt := newTestServer(t)
	h := srv.Handler()
	authPath := filepath.Join(rt.HomeDir(), "auth.json")
	beforeBytes, err := os.ReadFile(authPath)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", authPath, err)
	}
	if err := rt.Close(); err != nil {
		t.Fatalf("rt.Close: %v", err)
	}

	assertAPIError(t, doAPIRequest(t, h, http.MethodGet, "/api/auth", nil), http.StatusServiceUnavailable, ErrCodeRuntimeClosed)
	assertAPIError(t, doAPIRequest(t, h, http.MethodPut, "/api/auth/openai", strings.NewReader(`{
		"type":"bearer","token":"sk-closed-runtime-canary-123456"
	}`)), http.StatusServiceUnavailable, ErrCodeRuntimeClosed)

	afterBytes, err := os.ReadFile(authPath)
	if err != nil {
		t.Fatalf("ReadFile(%s) after close: %v", authPath, err)
	}
	if !bytes.Equal(beforeBytes, afterBytes) {
		t.Fatalf("auth.json mutated after rt.Close():\nbefore: %s\nafter: %s", beforeBytes, afterBytes)
	}
}
