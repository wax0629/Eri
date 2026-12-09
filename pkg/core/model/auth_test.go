package model_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/wax0629/eri/internal/testkit"
	"github.com/wax0629/eri/pkg/core/model"
)

func assertZeroTmpFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("os.ReadDir(%s) error: %v", dir, err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".tmp") {
			t.Fatalf("found leftover temp file %q in %s", entry.Name(), dir)
		}
	}
}

func assertMode0600OnUnix(t *testing.T, path string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return
	}
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("os.Lstat(%s) error: %v", path, err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("%s permission = %04o, want 0600", path, got)
	}
}

func TestAuthStoreLifecycleAndPermissions(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	authPath := filepath.Join(dir, "nested", "auth.json")

	// Missing file initialization creates auth.json atomically with 0600 permissions.
	store, err := model.OpenAuthStore(authPath)
	if err != nil {
		t.Fatalf("OpenAuthStore init error: %v", err)
	}
	assertMode0600OnUnix(t, authPath)
	assertZeroTmpFiles(t, filepath.Dir(authPath))

	if views := store.Views(); len(views) != 0 {
		t.Fatalf("initial Views() = %#v, want empty", views)
	}

	// Set and atomically replace credentials.
	if err := store.SetCredential("anthropic", model.AuthCredential{
		Type: model.AuthTypeAPIKey,
		Key:  "sk-ant-api03-1234567890abcd",
	}); err != nil {
		t.Fatalf("SetCredential(anthropic) error: %v", err)
	}
	if err := store.SetCredential("openai", model.AuthCredential{
		Type:  model.AuthTypeBearer,
		Token: "sk-proj-0123456789efgh",
	}); err != nil {
		t.Fatalf("SetCredential(openai) error: %v", err)
	}
	assertMode0600OnUnix(t, authPath)
	assertZeroTmpFiles(t, filepath.Dir(authPath))

	// A second store loads persisted credentials cleanly.
	reloaded, err := model.OpenAuthStore(authPath)
	if err != nil {
		t.Fatalf("OpenAuthStore reload error: %v", err)
	}
	res, err := reloaded.Resolve("anthropic")
	if err != nil {
		t.Fatalf("Resolve(anthropic) error: %v", err)
	}
	if res.Secret != "sk-ant-api03-1234567890abcd" || res.Type != model.AuthTypeAPIKey {
		t.Fatalf("Resolve(anthropic) = %#v, unexpected credential", res)
	}

	// Invalid JSON on disk during Reload preserves previous in-memory state.
	if err := os.WriteFile(authPath, []byte("{corrupted"), 0o600); err != nil {
		t.Fatalf("WriteFile corrupted error: %v", err)
	}
	if err := store.Reload(); err == nil {
		t.Fatal("Reload() on corrupted JSON succeeded, want error")
	}
	if v, ok := store.View("openai"); !ok || !v.Configured {
		t.Fatalf("in-memory state corrupted after failed Reload(): %#v, ok=%v", v, ok)
	}

	// Re-persist valid state and verify DeleteCredential.
	if err := store.DeleteCredential("anthropic"); err != nil {
		t.Fatalf("DeleteCredential(anthropic) error: %v", err)
	}
	assertMode0600OnUnix(t, authPath)
	if _, ok := store.View("anthropic"); ok {
		t.Fatal("anthropic credential still present after DeleteCredential")
	}
	if err := store.DeleteCredential("missing"); !errors.Is(err, model.ErrAuthNotFound) {
		t.Fatalf("DeleteCredential(missing) err = %v, want ErrAuthNotFound", err)
	}

	if runtime.GOOS != "windows" {
		// Pre-existing 0644 file is tightened to 0600 on open/load.
		loosePath := filepath.Join(dir, "loose-auth.json")
		if err := os.WriteFile(loosePath, []byte(`{"version":1,"providers":{}}`), 0o644); err != nil {
			t.Fatalf("WriteFile loose error: %v", err)
		}
		if _, err := model.OpenAuthStore(loosePath); err != nil {
			t.Fatalf("OpenAuthStore(loose) error: %v", err)
		}
		assertMode0600OnUnix(t, loosePath)

		// Symlink auth.json must be rejected.
		linkPath := filepath.Join(dir, "link-auth.json")
		if err := os.Symlink(loosePath, linkPath); err != nil {
			t.Fatalf("Symlink error: %v", err)
		}
		if _, err := model.OpenAuthStore(linkPath); !errors.Is(err, model.ErrInsecureCredentialFile) {
			t.Fatalf("OpenAuthStore(symlink) err = %v, want ErrInsecureCredentialFile", err)
		}
	}
}

func TestAuthStoreEnvPlaceholderAndNoPlaintextWriteback(t *testing.T) {
	const envName = "ERI_TEST_OPENAI_KEY"
	const envSecret = "sk-proj-secret-value-9a2b"
	t.Setenv(envName, envSecret)

	authPath := filepath.Join(t.TempDir(), "auth.json")
	store, err := model.OpenAuthStore(authPath)
	if err != nil {
		t.Fatalf("OpenAuthStore error: %v", err)
	}

	placeholder := "${" + envName + "}"
	if err := store.SetCredential("openai", model.AuthCredential{
		Type:  model.AuthTypeBearer,
		Token: placeholder,
	}); err != nil {
		t.Fatalf("SetCredential error: %v", err)
	}

	// Runtime resolution must expand ${ENV_VAR}.
	resolved, err := store.Resolve("openai")
	if err != nil {
		t.Fatalf("Resolve error: %v", err)
	}
	if resolved.Secret != envSecret {
		t.Fatalf("Resolve secret = %q, want %q", resolved.Secret, envSecret)
	}

	// AuthProvider Apply & Refresh must work via runtime expansion.
	ap, err := store.AuthProvider("openai", model.WireAPIOpenAIResponses)
	if err != nil {
		t.Fatalf("AuthProvider error: %v", err)
	}
	if err := ap.Refresh(context.Background()); err != nil {
		t.Fatalf("AuthProvider.Refresh error: %v", err)
	}
	req := httptest.NewRequest(http.MethodGet, "https://example.invalid/v1/models", nil)
	if err := ap.Apply(context.Background(), req); err != nil {
		t.Fatalf("AuthProvider.Apply error: %v", err)
	}
	if got := req.Header.Get("Authorization"); got != "Bearer "+envSecret {
		t.Fatalf("Authorization header = %q, want Bearer %q", got, envSecret)
	}

	// Redacted View must not leak plaintext.
	view, ok := store.View("openai")
	if !ok || !view.Configured || view.MaskedValue != "sk-****9a2b" {
		t.Fatalf("View(openai) = %#v, ok=%v", view, ok)
	}
	if len(view.EnvVars) != 1 || view.EnvVars[0] != envName {
		t.Fatalf("View.EnvVars = %#v, want [%q]", view.EnvVars, envName)
	}

	// Trigger another write and verify disk auth.json STILL stores ${ENV_VAR}, never plaintext.
	if err := store.SetCredential("gemini", model.AuthCredential{
		Type: model.AuthTypeAPIKey,
		Key:  "${ERI_TEST_MISSING_KEY}",
	}); err != nil {
		t.Fatalf("SetCredential(gemini) error: %v", err)
	}
	diskBytes, err := os.ReadFile(authPath)
	if err != nil {
		t.Fatalf("ReadFile error: %v", err)
	}
	diskText := string(diskBytes)
	if strings.Contains(diskText, envSecret) {
		t.Fatalf("auth.json leaked plaintext env secret onto disk:\n%s", diskText)
	}
	if !strings.Contains(diskText, placeholder) {
		t.Fatalf("auth.json lost placeholder %q:\n%s", placeholder, diskText)
	}

	// Unset env var resolves to ErrMissingEnvVar and View reports Configured=false.
	if _, err := store.Resolve("gemini"); !errors.Is(err, model.ErrMissingEnvVar) {
		t.Fatalf("Resolve(gemini) err = %v, want ErrMissingEnvVar", err)
	}
	gemView, ok := store.View("gemini")
	if !ok || gemView.Configured || gemView.MaskedValue != "" {
		t.Fatalf("View(gemini) = %#v, want unconfigured empty mask", gemView)
	}

	// Malformed placeholder and invalid credentials rejected at SetCredential.
	for _, tc := range []struct {
		id      string
		cred    model.AuthCredential
		wantErr error
	}{
		{id: "bad", cred: model.AuthCredential{Type: model.AuthTypeAPIKey, Key: "${}"}, wantErr: model.ErrInvalidEnvPlaceholder},
		{id: "bad", cred: model.AuthCredential{Type: model.AuthTypeAPIKey, Key: "${1INVALID}"}, wantErr: model.ErrInvalidEnvPlaceholder},
		{id: "bad", cred: model.AuthCredential{Type: model.AuthTypeAPIKey, Key: "${UNCLOSED"}, wantErr: model.ErrInvalidEnvPlaceholder},
		{id: "bad", cred: model.AuthCredential{Type: "oauth", Key: "abc"}, wantErr: model.ErrInvalidCredential},
		{id: "bad", cred: model.AuthCredential{Type: model.AuthTypeBearer, Key: "a", Token: "b"}, wantErr: model.ErrInvalidCredential},
		{id: "bad", cred: model.AuthCredential{Type: model.AuthTypeAPIKey, Key: "abc", Header: "Bad\r\nHeader"}, wantErr: model.ErrInvalidCredential},
		{id: "bad/slash", cred: model.AuthCredential{Type: model.AuthTypeAPIKey, Key: "abc"}, wantErr: model.ErrInvalidModelConfig},
	} {
		if err := store.SetCredential(tc.id, tc.cred); !errors.Is(err, tc.wantErr) {
			t.Fatalf("SetCredential(%q, %#v) err = %v, want %v", tc.id, tc.cred, err, tc.wantErr)
		}
	}
}

func TestMaskSecretAllLengthsInvariant(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		secret   string
		want     string
		fullMask bool
	}{
		{name: "empty", secret: "", want: ""},
		{name: "len 1", secret: "a", want: "****", fullMask: true},
		{name: "len 4", secret: "k123", want: "****", fullMask: true},
		{name: "len 8", secret: "sk-12345", want: "****", fullMask: true},
		{name: "len 12", secret: "sk-123459a2b", want: "****", fullMask: true},
		{name: "len 15 boundary", secret: "sk-123456789a2b", want: "****", fullMask: true},
		{name: "len 16 boundary", secret: "sk-1234567899a2b", want: "sk-****9a2b"},
		{name: "standard openai key", secret: "sk-proj-abcdef12345678909a2b", want: "sk-****9a2b"},
		{name: "long anthropic key", secret: "sk-ant-api03-very-long-secret-token-with-many-chars-9a2b", want: "sk-****9a2b"},
		{name: "multibyte utf8 long", secret: "密钥前缀-0123456789-末尾四位", want: "密钥前****末尾四位"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := model.MaskSecret(tc.secret)
			if got != tc.want {
				t.Fatalf("MaskSecret(%q) = %q, want %q", tc.secret, got, tc.want)
			}
			if tc.secret != "" && strings.Contains(got, tc.secret) {
				t.Fatalf("MaskSecret leaked entire secret: %q", got)
			}
			if tc.fullMask {
				for _, r := range tc.secret {
					if r != '*' && strings.ContainsRune(got, r) {
						t.Fatalf("short secret %q leaked rune %q in %q", tc.secret, string(r), got)
					}
				}
			}
		})
	}

	// Verify Views() JSON never leaks any plaintext middle portion.
	authPath := filepath.Join(t.TempDir(), "auth.json")
	store, err := model.OpenAuthStore(authPath, model.WithEnvLookup(testkit.EnvLookup(map[string]string{
		"SHORT_KEY": "tiny-999",
		"LONG_KEY":  "sk-super-secret-middle-chunk-9a2b",
	})))
	if err != nil {
		t.Fatalf("OpenAuthStore error: %v", err)
	}
	if err := store.SetCredential("short", model.AuthCredential{Type: model.AuthTypeAPIKey, Key: "${SHORT_KEY}"}); err != nil {
		t.Fatal(err)
	}
	if err := store.SetCredential("long", model.AuthCredential{Type: model.AuthTypeBearer, Token: "${LONG_KEY}"}); err != nil {
		t.Fatal(err)
	}
	rawJSON, err := json.Marshal(store.Views())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawJSON), "tiny-999") || strings.Contains(string(rawJSON), "super-secret-middle-chunk") {
		t.Fatalf("Views() JSON leaked secret fragment: %s", string(rawJSON))
	}
}

func TestAuthProvidersAndWireHeaders(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		provider   model.AuthProvider
		wantType   string
		wantHeader string
		wantValue  string
	}{
		{
			name:       "standalone api key default header",
			provider:   model.NewAPIKeyAuthProvider("", "sk-ant-key"),
			wantType:   "api_key",
			wantHeader: "X-Api-Key",
			wantValue:  "sk-ant-key",
		},
		{
			name:       "standalone api key custom header",
			provider:   model.NewAPIKeyAuthProvider("x-goog-api-key", "gem-key"),
			wantType:   "api_key",
			wantHeader: "X-Goog-Api-Key",
			wantValue:  "gem-key",
		},
		{
			name:       "standalone bearer",
			provider:   model.NewBearerAuthProvider("tok-123"),
			wantType:   "bearer",
			wantHeader: "Authorization",
			wantValue:  "Bearer tok-123",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if tc.provider.Type() != tc.wantType {
				t.Fatalf("Type() = %q, want %q", tc.provider.Type(), tc.wantType)
			}
			if err := tc.provider.Refresh(context.Background()); err != nil {
				t.Fatalf("Refresh error: %v", err)
			}
			req := httptest.NewRequest(http.MethodPost, "https://example.invalid", nil)
			if err := tc.provider.Apply(context.Background(), req); err != nil {
				t.Fatalf("Apply error: %v", err)
			}
			if got := req.Header.Get(tc.wantHeader); got != tc.wantValue {
				t.Fatalf("header %s = %q, want %q", tc.wantHeader, got, tc.wantValue)
			}

			canceled, cancel := context.WithCancel(context.Background())
			cancel()
			if err := tc.provider.Apply(canceled, req); !errors.Is(err, context.Canceled) {
				t.Fatalf("Apply(canceled) = %v, want context.Canceled", err)
			}
			if err := tc.provider.Apply(context.Background(), nil); !errors.Is(err, model.ErrNilHTTPRequest) {
				t.Fatalf("Apply(nil req) = %v, want ErrNilHTTPRequest", err)
			}
		})
	}

	// Store-backed AuthProvider honors wireAPI defaults and hot updates.
	store, err := model.OpenAuthStore(filepath.Join(t.TempDir(), "auth.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetCredential("google", model.AuthCredential{Type: model.AuthTypeAPIKey, Key: "gem-v1"}); err != nil {
		t.Fatal(err)
	}
	ap, err := store.AuthProvider("google", model.WireAPIGoogleGemini)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetCredential("google", model.AuthCredential{Type: model.AuthTypeAPIKey, Key: "gem-v2"}); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "https://example.invalid", nil)
	if err := ap.Apply(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if got := req.Header.Get("X-Goog-Api-Key"); got != "gem-v2" {
		t.Fatalf("X-Goog-Api-Key after hot update = %q, want gem-v2", got)
	}
}

func TestAuthStoreConcurrentRace(t *testing.T) {
	t.Parallel()

	authPath := filepath.Join(t.TempDir(), "auth.json")
	store, err := model.OpenAuthStore(authPath, model.WithEnvLookup(testkit.EnvLookup(map[string]string{
		"RACE_KEY": "sk-race-0123456789abcd",
	})))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetCredential("openai", model.AuthCredential{Type: model.AuthTypeBearer, Token: "${RACE_KEY}"}); err != nil {
		t.Fatal(err)
	}
	ap, err := store.AuthProvider("openai", model.WireAPIOpenAIResponses)
	if err != nil {
		t.Fatal(err)
	}

	const workers = 6
	const iters = 15
	var wg sync.WaitGroup
	errCh := make(chan error, workers*iters)

	for w := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range iters {
				switch id % 3 {
				case 0:
					if err := store.SetCredential(fmt.Sprintf("p-%d", id), model.AuthCredential{
						Type: model.AuthTypeAPIKey,
						Key:  fmt.Sprintf("sk-worker-%02d-%04d-9a2b", id, i),
					}); err != nil {
						errCh <- err
					}
				case 1:
					_ = store.Views()
					req := httptest.NewRequest(http.MethodGet, "https://example.invalid", nil)
					if err := ap.Apply(context.Background(), req); err != nil {
						errCh <- err
					}
				default:
					if err := store.Reload(); err != nil {
						errCh <- err
					}
				}
			}
		}(w)
	}
	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatalf("concurrent AuthStore operation failed: %v", err)
	}
	assertMode0600OnUnix(t, authPath)
	assertZeroTmpFiles(t, filepath.Dir(authPath))
}
