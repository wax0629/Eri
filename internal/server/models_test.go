package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/wax0629/eri/internal/testkit"
	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
)

func doAPIRequest(t *testing.T, handler http.Handler, method, target string, body io.Reader) *httptest.ResponseRecorder {
	t.Helper()
	return doAPIRequestWithContext(context.Background(), t, handler, method, target, body)
}

func doAPIRequestWithContext(ctx context.Context, t *testing.T, handler http.Handler, method, target string, body io.Reader) *httptest.ResponseRecorder {
	t.Helper()
	if body == nil {
		body = http.NoBody
	}
	req := httptest.NewRequest(method, target, body).WithContext(ctx)
	if body != http.NoBody {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func decodeAPIJSON[T any](t *testing.T, rec *httptest.ResponseRecorder, wantStatus int) T {
	t.Helper()
	if rec.Code != wantStatus {
		t.Fatalf("status = %d, want %d (body=%s)", rec.Code, wantStatus, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != contentTypeJSON {
		t.Fatalf("Content-Type = %q, want %q", ct, contentTypeJSON)
	}
	if inst := rec.Header().Get(EventInstanceHeader); inst == "" {
		t.Fatalf("missing %s header", EventInstanceHeader)
	}
	if seq := rec.Header().Get(SnapshotSeqHeader); seq == "" {
		t.Fatalf("missing %s header", SnapshotSeqHeader)
	}
	var out T
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("json.Unmarshal(%s) failed: %v", rec.Body.String(), err)
	}
	return out
}

func TestModelProviderFavoritesAndThinkingMapLifecycle(t *testing.T) {
	t.Parallel()

	srv, rt := newTestServer(t)
	h := srv.Handler()

	// Empty state returns non-null [] arrays on both /api/models and /api/providers.
	emptyModels := decodeAPIJSON[model.GroupedModels](t, doAPIRequest(t, h, http.MethodGet, "/api/models", nil), http.StatusOK)
	if emptyModels.Favorites == nil || len(emptyModels.Favorites) != 0 ||
		emptyModels.Providers == nil || len(emptyModels.Providers) != 0 {
		t.Fatalf("empty GET /api/models = %+v, want non-nil empty favorites and providers", emptyModels)
	}
	emptyProvs := decodeAPIJSON[providersListResponse](t, doAPIRequest(t, h, http.MethodGet, "/api/providers", nil), http.StatusOK)
	if emptyProvs.Providers == nil || len(emptyProvs.Providers) != 0 {
		t.Fatalf("empty GET /api/providers = %+v, want non-nil empty providers", emptyProvs)
	}

	// Upsert providers out of alphabetical order and verify GET /api/providers sorts by provider_id.
	putOR := doAPIRequest(t, h, http.MethodPut, "/api/providers/openrouter", strings.NewReader(`{
		"name":"OpenRouter",
		"wire_api":"openai-completions",
		"base_url":"https://openrouter.ai/api/v1",
		"compat":{"supports_store":false,"headers":{"HTTP-Referer":"https://eri.local"}}
	}`))
	orProv := decodeAPIJSON[providerResponse](t, putOR, http.StatusOK)
	if orProv.ProviderID != "openrouter" || orProv.Models == nil || len(orProv.Models) != 0 {
		t.Fatalf("PUT openrouter = %+v", orProv)
	}

	putOAI := doAPIRequest(t, h, http.MethodPut, "/api/providers/openai", strings.NewReader(`{
		"wire_api":"openai-responses",
		"base_url":"https://api.openai.com/v1"
	}`))
	oaiProv := decodeAPIJSON[providerResponse](t, putOAI, http.StatusOK)
	if oaiProv.ProviderID != "openai" || oaiProv.Name != "openai" {
		t.Fatalf("PUT openai default name = %+v", oaiProv)
	}

	provsList := decodeAPIJSON[providersListResponse](t, doAPIRequest(t, h, http.MethodGet, "/api/providers", nil), http.StatusOK)
	if len(provsList.Providers) != 2 || provsList.Providers[0].ProviderID != "openai" || provsList.Providers[1].ProviderID != "openrouter" {
		t.Fatalf("GET /api/providers order = %+v", provsList.Providers)
	}

	// Upsert models: test auto-filled ID and %2F URL-encoded slashed model ID.
	putGPT5 := doAPIRequest(t, h, http.MethodPut, "/api/providers/openai/models/gpt-5", strings.NewReader(`{
		"display_name":"GPT-5",
		"context_window":400000,
		"max_output":128000,
		"supports_tools":true,
		"inputs":["text","image"],
		"reasoning":true,
		"default_thinking":"medium"
	}`))
	gpt5Resp := decodeAPIJSON[providerModelResponse](t, putGPT5, http.StatusOK)
	if gpt5Resp.Model.ID != "gpt-5" || gpt5Resp.Spec.WireAPI != model.WireAPIOpenAIResponses {
		t.Fatalf("PUT gpt-5 = %+v", gpt5Resp)
	}

	putSlashed := doAPIRequest(t, h, http.MethodPut, "/api/providers/openrouter/models/anthropic%2Fclaude-sonnet-4", strings.NewReader(`{
		"id":"anthropic/claude-sonnet-4",
		"display_name":"Claude Sonnet 4",
		"context_window":200000,
		"reasoning":true
	}`))
	slashedResp := decodeAPIJSON[providerModelResponse](t, putSlashed, http.StatusOK)
	if slashedResp.Model.ID != "anthropic/claude-sonnet-4" || slashedResp.Spec.Compat == nil ||
		slashedResp.Spec.Compat.Headers["HTTP-Referer"] != "https://eri.local" {
		t.Fatalf("PUT slashed openrouter model = %+v", slashedResp)
	}

	// Lock thinking_level_map via PUT .../thinking-map (including %2F model ID and explicit null tier).
	putTM := doAPIRequest(t, h, http.MethodPut, "/api/providers/openrouter/models/anthropic%2Fclaude-sonnet-4/thinking-map", strings.NewReader(`{
		"thinking_level_map":{"off":"disabled","low":"low","medium":"medium","xhigh":null}
	}`))
	tmResp := decodeAPIJSON[providerModelResponse](t, putTM, http.StatusOK)
	if tmResp.Model.ThinkingMapSource != model.ThinkingMapSourceUser ||
		tmResp.Spec.ThinkingMapSource != model.ThinkingMapSourceUser {
		t.Fatalf("thinking_map_source = (%q, %q), want user", tmResp.Model.ThinkingMapSource, tmResp.Spec.ThinkingMapSource)
	}
	if ptr, ok := tmResp.Model.ThinkingLevelMap[model.ThinkingLevelXHigh]; !ok || ptr != nil {
		t.Fatalf("expected explicit nil for xhigh, got (%v, %v)", ptr, ok)
	}

	// SetFavorites pins favorite models first and excludes empty provider groups from providers list.
	favResp := decodeAPIJSON[favoritesResponse](t, doAPIRequest(t, h, http.MethodPut, "/api/models/favorites", strings.NewReader(`{
		"favorites":[" openrouter/anthropic/claude-sonnet-4 ","openai/gpt-5"]
	}`)), http.StatusOK)
	wantFavs := []string{"openrouter/anthropic/claude-sonnet-4", "openai/gpt-5"}
	if !reflect.DeepEqual(favResp.Favorites, wantFavs) {
		t.Fatalf("PUT favorites = %#v, want %#v", favResp.Favorites, wantFavs)
	}
	grouped := decodeAPIJSON[model.GroupedModels](t, doAPIRequest(t, h, http.MethodGet, "/api/models", nil), http.StatusOK)
	if len(grouped.Favorites) != 2 || grouped.Favorites[0].Ref != "openrouter/anthropic/claude-sonnet-4" ||
		grouped.Favorites[1].Ref != "openai/gpt-5" || len(grouped.Providers) != 0 {
		t.Fatalf("GET /api/models with all favored = %+v", grouped)
	}

	// Clear favorites restores provider groups.
	cleared := decodeAPIJSON[favoritesResponse](t, doAPIRequest(t, h, http.MethodPut, "/api/models/favorites", strings.NewReader(`{"favorites":[]}`)), http.StatusOK)
	if len(cleared.Favorites) != 0 {
		t.Fatalf("cleared favorites = %#v, want []", cleared.Favorites)
	}
	groupedAfterClear := decodeAPIJSON[model.GroupedModels](t, doAPIRequest(t, h, http.MethodGet, "/api/models", nil), http.StatusOK)
	if len(groupedAfterClear.Favorites) != 0 || len(groupedAfterClear.Providers) != 2 {
		t.Fatalf("GET /api/models after clear = %+v", groupedAfterClear)
	}

	// Delete single model cascades favorite cleanup; Delete provider cascades remaining cleanup.
	_ = decodeAPIJSON[favoritesResponse](t, doAPIRequest(t, h, http.MethodPut, "/api/models/favorites", strings.NewReader(`{
		"favorites":["openrouter/anthropic/claude-sonnet-4","openai/gpt-5"]
	}`)), http.StatusOK)

	delModel := decodeAPIJSON[map[string]any](t, doAPIRequest(t, h, http.MethodDelete, "/api/providers/openrouter/models/anthropic%2Fclaude-sonnet-4", nil), http.StatusOK)
	if delModel["deleted"] != true || delModel["model_id"] != "anthropic/claude-sonnet-4" {
		t.Fatalf("DELETE model = %#v", delModel)
	}
	if _, ok := rt.Models().Model("openrouter", "anthropic/claude-sonnet-4"); ok {
		t.Fatal("model still present after DELETE")
	}

	delProv := decodeAPIJSON[map[string]any](t, doAPIRequest(t, h, http.MethodDelete, "/api/providers/openai", nil), http.StatusOK)
	if delProv["deleted"] != true || delProv["provider_id"] != "openai" {
		t.Fatalf("DELETE provider = %#v", delProv)
	}
	if got := rt.Models().Config().Favorites; len(got) != 0 {
		t.Fatalf("favorites not cascaded on delete: %#v", got)
	}
	assertAPIError(t, doAPIRequest(t, h, http.MethodDelete, "/api/providers/openai", nil), http.StatusNotFound, ErrCodeNotFound)

	// Bulk provider upsert accepts valid slashed model IDs.
	bulkSlashed := decodeAPIJSON[providerResponse](t, doAPIRequest(t, h, http.MethodPut, "/api/providers/bulk-slashed", strings.NewReader(`{
		"wire_api":"openai-completions",
		"base_url":"https://openrouter.ai/api/v1",
		"models":[{"id":"openai/gpt-4.1-mini"}]
	}`)), http.StatusOK)
	if len(bulkSlashed.Models) != 1 || bulkSlashed.Models[0].ID != "openai/gpt-4.1-mini" {
		t.Fatalf("bulk slashed PUT provider = %+v", bulkSlashed)
	}
}

func TestDiscoverModelsPreviewMergeAndErrorMapping(t *testing.T) {
	t.Parallel()

	const envToken = "sk-discover-canary-9876543210-abcd"
	authStore, err := model.OpenAuthStore(filepath.Join(t.TempDir(), "auth.json"), model.WithEnvLookup(testkit.EnvLookup(map[string]string{
		"DISC_TOKEN": envToken,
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

	var (
		mu      sync.Mutex
		methods []string
		paths   []string
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		methods = append(methods, r.Method)
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		if r.URL.Path == "/models" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+envToken {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"invalid token"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"gpt-5.2"},{"id":"gpt-4.1"}]}`))
	}))
	defer upstream.Close()

	// Seed provider with user-locked model and env-backed auth.
	if err := rt.Models().UpsertProvider("relay", testkit.ProviderCfg("Relay", model.WireAPIOpenAIResponses, upstream.URL,
		testkit.ModelCfg("gpt-5.2", func(m *model.ModelConfig) {
			m.ContextWindow = 64000
			m.Reasoning = testkit.Ptr(true)
			m.ThinkingLevelMap = testkit.ThinkingMap(map[model.ThinkingLevel]string{
				model.ThinkingLevelOff:   "none",
				model.ThinkingLevelXHigh: "custom_xhigh",
			})
			m.ThinkingMapSource = model.ThinkingMapSourceUser
		}),
	)); err != nil {
		t.Fatal(err)
	}
	if err := authStore.SetCredential("relay", model.AuthCredential{
		Type:  model.AuthTypeBearer,
		Token: "${DISC_TOKEN}",
	}); err != nil {
		t.Fatal(err)
	}

	// Default discover (merge=false) returns preview without mutating models.json.
	preview := decodeAPIJSON[discoverModelsResponse](t,
		doAPIRequest(t, h, http.MethodPost, "/api/providers/relay/discover", nil), http.StatusOK)
	if preview.ProviderID != "relay" || preview.Merged || !preview.UsedFallback || len(preview.Models) != 2 {
		t.Fatalf("discover preview = %+v", preview)
	}
	if _, ok := rt.Models().Model("relay", "gpt-4.1"); ok {
		t.Fatal("preview discover unexpectedly persisted gpt-4.1")
	}

	// Discover with merge=true via query (empty body) persists new models and keeps user locks.
	merged := decodeAPIJSON[discoverModelsResponse](t,
		doAPIRequest(t, h, http.MethodPost, "/api/providers/relay/discover?merge=true", nil),
		http.StatusOK)
	if !merged.Merged || len(merged.Models) != 2 {
		t.Fatalf("discover merge via query = %+v", merged)
	}
	// Discover with merge=true via JSON body (no query param) is equally supported.
	mergedBody := decodeAPIJSON[discoverModelsResponse](t,
		doAPIRequest(t, h, http.MethodPost, "/api/providers/relay/discover", strings.NewReader(`{"merge":true}`)),
		http.StatusOK)
	if !mergedBody.Merged || len(mergedBody.Models) != 2 {
		t.Fatalf("discover merge via body = %+v", mergedBody)
	}
	gpt52, ok := rt.Models().Model("relay", "gpt-5.2")
	if !ok || gpt52.ContextWindow != 64000 || gpt52.ThinkingMapSource != model.ThinkingMapSourceUser {
		t.Fatalf("user lock overwritten on discover merge: %+v, ok=%v", gpt52, ok)
	}
	if _, ok := rt.Models().Model("relay", "gpt-4.1"); !ok {
		t.Fatal("gpt-4.1 missing after discover merge=true")
	}
	for _, m := range methods {
		if m != http.MethodGet {
			t.Fatalf("discovery issued %s request, must only use GET", m)
		}
	}
	if !reflect.DeepEqual(paths, []string{"/models", "/v1/models", "/models", "/v1/models", "/models", "/v1/models"}) {
		t.Fatalf("visited upstream paths = %#v", paths)
	}

	// TLS upstream via optional discovery HTTP client injection.
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":[{"id":"gpt-5"}]}`))
	}))
	defer tlsSrv.Close()
	if err := rt.Models().UpsertProvider("tlsprov", testkit.ProviderCfg("TLS", model.WireAPIOpenAIResponses, tlsSrv.URL+"/v1")); err != nil {
		t.Fatal(err)
	}
	tlsCtx := withDiscoveryHTTPClient(context.Background(), tlsSrv.Client())
	tlsResp := decodeAPIJSON[discoverModelsResponse](t,
		doAPIRequestWithContext(tlsCtx, t, h, http.MethodPost, "/api/providers/tlsprov/discover", strings.NewReader(`{}`)),
		http.StatusOK)
	if len(tlsResp.Models) != 1 || tlsResp.Models[0].RawID != "gpt-5" {
		t.Fatalf("TLS discover = %+v", tlsResp)
	}

	// Upstream and local credential error mapping (must not echo secrets).
	errCases := []struct {
		name       string
		statusCode int
		body       string
		authToken  string
		wantStatus int
		wantCode   string
	}{
		{name: "upstream 401 maps to 502", statusCode: http.StatusUnauthorized, body: `{"error":{"message":"bad ` + envToken + `"}}`, wantStatus: http.StatusBadGateway, wantCode: ErrCodeUpstreamError},
		{name: "upstream 404 maps to 404", statusCode: http.StatusNotFound, wantStatus: http.StatusNotFound, wantCode: ErrCodeNotFound},
		{name: "upstream 429 maps to 429", statusCode: http.StatusTooManyRequests, wantStatus: http.StatusTooManyRequests, wantCode: ErrCodeRateLimited},
		{name: "upstream 500 maps to 502", statusCode: http.StatusInternalServerError, wantStatus: http.StatusBadGateway, wantCode: ErrCodeUpstreamError},
		{name: "upstream non-JSON 200 maps to 502", statusCode: http.StatusOK, body: `<html>bad</html>`, wantStatus: http.StatusBadGateway, wantCode: ErrCodeUpstreamError},
		{name: "unset local env var maps to 422", authToken: "${MISSING_DISC_VAR}", wantStatus: http.StatusUnprocessableEntity, wantCode: ErrCodeAuthNotConfigured},
	}

	for _, tc := range errCases {
		t.Run(tc.name, func(t *testing.T) {
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.statusCode)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer up.Close()

			provID := "err-" + strings.ReplaceAll(tc.name, " ", "-")
			if err := rt.Models().UpsertProvider(provID, testkit.ProviderCfg(provID, model.WireAPIOpenAIResponses, up.URL+"/v1")); err != nil {
				t.Fatal(err)
			}
			if tc.authToken != "" {
				if err := authStore.SetCredential(provID, model.AuthCredential{Type: model.AuthTypeBearer, Token: tc.authToken}); err != nil {
					t.Fatal(err)
				}
			}
			rec := doAPIRequest(t, h, http.MethodPost, "/api/providers/"+provID+"/discover", nil)
			assertAPIError(t, rec, tc.wantStatus, tc.wantCode)
			if strings.Contains(rec.Body.String(), envToken) {
				t.Fatalf("discover error leaked token: %s", rec.Body.String())
			}
		})
	}
}

func TestDiscoverAndMergeConcurrentProviderConflict(t *testing.T) {
	t.Parallel()

	srv, rt := newTestServer(t)
	h := srv.Handler()

	reqStarted := make(chan struct{})
	allowReply := make(chan struct{})
	slowUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(reqStarted)
		<-allowReply
		_, _ = w.Write([]byte(`{"data":[{"id":"stale-model"}]}`))
	}))
	defer slowUpstream.Close()

	if err := rt.Models().UpsertProvider("raceprov", testkit.ProviderCfg("Race", model.WireAPIOpenAIResponses, slowUpstream.URL+"/v1")); err != nil {
		t.Fatal(err)
	}

	recCh := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		recCh <- doAPIRequest(t, h, http.MethodPost, "/api/providers/raceprov/discover?merge=true", nil)
	}()

	<-reqStarted
	updateRec := doAPIRequest(t, h, http.MethodPut, "/api/providers/raceprov", strings.NewReader(`{
		"wire_api":"openai-responses",
		"base_url":"https://replacement.example.com/v1"
	}`))
	if updateRec.Code != http.StatusOK {
		close(allowReply)
		t.Fatalf("concurrent PUT /api/providers/raceprov failed: %d %s", updateRec.Code, updateRec.Body.String())
	}
	close(allowReply)

	assertAPIError(t, <-recCh, http.StatusConflict, ErrCodeConflict)
	if _, ok := rt.Models().Model("raceprov", "stale-model"); ok {
		t.Fatal("stale discovered model persisted after concurrent provider modification")
	}

	// Concurrent single-model DELETE during DiscoverAndMerge must also return 409 and prevent re-insertion.
	delStarted := make(chan struct{})
	delAllowReply := make(chan struct{})
	delUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(delStarted)
		<-delAllowReply
		_, _ = w.Write([]byte(`{"data":[{"id":"gpt-5.2"}]}`))
	}))
	defer delUpstream.Close()

	if err := rt.Models().UpsertProvider("delrace", testkit.ProviderCfg("DelRace", model.WireAPIOpenAIResponses, delUpstream.URL+"/v1",
		testkit.ModelCfg("gpt-5.2"),
	)); err != nil {
		t.Fatal(err)
	}

	delRecCh := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		delRecCh <- doAPIRequest(t, h, http.MethodPost, "/api/providers/delrace/discover?merge=true", nil)
	}()

	<-delStarted
	delModelRec := doAPIRequest(t, h, http.MethodDelete, "/api/providers/delrace/models/gpt-5.2", nil)
	if delModelRec.Code != http.StatusOK {
		close(delAllowReply)
		t.Fatalf("concurrent DELETE model failed: %d %s", delModelRec.Code, delModelRec.Body.String())
	}
	close(delAllowReply)

	assertAPIError(t, <-delRecCh, http.StatusConflict, ErrCodeConflict)
	if _, ok := rt.Models().Model("delrace", "gpt-5.2"); ok {
		t.Fatal("deleted model gpt-5.2 was re-inserted after concurrent discovery merge")
	}
}

type failingRoundTripper struct {
	called atomic.Int32
}

func (f *failingRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	f.called.Add(1)
	return nil, errors.New("unexpected outbound request to " + r.URL.String())
}

func TestDiscoverEndpointRejectsCleartextCredentialsToNonLoopbackHTTP(t *testing.T) {
	t.Parallel()

	srv, rt := newTestServer(t)
	h := srv.Handler()

	// Case 1: credentials in AuthStore + non-loopback http:// base_url.
	if err := rt.Models().UpsertProvider("cleartext-auth", testkit.ProviderCfg("CleartextAuth", model.WireAPIOpenAIResponses, "http://provider.example/v1")); err != nil {
		t.Fatal(err)
	}
	if err := rt.Auth().SetCredential("cleartext-auth", model.AuthCredential{
		Type:  model.AuthTypeBearer,
		Token: "sk-cleartext-auth-canary-9876",
	}); err != nil {
		t.Fatal(err)
	}

	// Case 2: credentials in compat.headers + non-loopback http:// base_url.
	compatProv := testkit.ProviderCfg("CleartextCompat", model.WireAPIOpenAIResponses, "http://provider.example/v1")
	compatProv.Compat = &model.CompatConfig{
		Headers: map[string]string{"Authorization": "Bearer sk-cleartext-compat-canary-5432"},
	}
	if err := rt.Models().UpsertProvider("cleartext-compat", compatProv); err != nil {
		t.Fatal(err)
	}

	// Case 3: sensitive query credential in non-loopback http:// base_url (non-sk prefix).
	const querySecretCanary = "canary-query-secret-9988"
	if err := rt.Models().UpsertProvider("cleartext-query", testkit.ProviderCfg("CleartextQuery", model.WireAPIOpenAIResponses, "http://provider.example/v1?api_key="+querySecretCanary)); err != nil {
		t.Fatal(err)
	}

	rtTrip := &failingRoundTripper{}
	ctx := withDiscoveryHTTPClient(context.Background(), &http.Client{Transport: rtTrip})
	for _, providerID := range []string{"cleartext-auth", "cleartext-compat", "cleartext-query"} {
		rec := doAPIRequestWithContext(ctx, t, h, http.MethodPost, "/api/providers/"+providerID+"/discover", nil)
		assertAPIError(t, rec, http.StatusBadRequest, ErrCodeInvalidInput)
		assertNoSecretLeak(t, "discover cleartext "+providerID, rec.Body.String(),
			"sk-cleartext-auth-canary-9876", "sk-cleartext-compat-canary-5432", querySecretCanary, "query-secret-9988")
	}
	if got := rtTrip.called.Load(); got != 0 {
		t.Fatalf("expected 0 outbound calls for cleartext non-loopback http, got %d", got)
	}
}

func TestDiscoverAndMergeSkipsDirtyUpstreamModelIDs(t *testing.T) {
	t.Parallel()

	srv, rt := newTestServer(t)
	h := srv.Handler()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"models":[{"id":"gpt-5.2"},{"id":"dirty\tmodel"},{"id":"nul\u0000id"},{"name":"models/ gemini-2.5-pro"}]}`))
	}))
	defer upstream.Close()

	if err := rt.Models().UpsertProvider("dirty-gw", testkit.ProviderCfg("DirtyGW", model.WireAPIOpenAIResponses, upstream.URL+"/v1")); err != nil {
		t.Fatal(err)
	}

	rec := doAPIRequest(t, h, http.MethodPost, "/api/providers/dirty-gw/discover?merge=true", nil)
	resp := decodeAPIJSON[discoverModelsResponse](t, rec, http.StatusOK)
	if !resp.Merged || len(resp.Models) != 2 {
		t.Fatalf("discover?merge=true with dirty upstream IDs = %+v, want 2 clean models", resp)
	}
	if _, ok := rt.Models().Model("dirty-gw", "gpt-5.2"); !ok {
		t.Fatal("expected gpt-5.2 to be persisted")
	}
	if _, ok := rt.Models().Model("dirty-gw", "gemini-2.5-pro"); !ok {
		t.Fatal("expected trimmed gemini-2.5-pro to be persisted")
	}
	if _, ok := rt.Models().Model("dirty-gw", "dirty\tmodel"); ok {
		t.Fatal("dirty tab model ID should have been skipped")
	}
	if err := rt.Models().Config().Validate(); err != nil {
		t.Fatalf("persisted ModelsConfig invalid after merge: %v", err)
	}
}

func TestCompatHeadersValidationRejectsInvalidNamesAndCRLF(t *testing.T) {
	t.Parallel()

	srv, rt := newTestServer(t)
	h := srv.Handler()
	if err := rt.Models().UpsertProvider("openai", testkit.ProviderCfg("OpenAI", model.WireAPIOpenAIResponses, "https://api.openai.com/v1",
		testkit.ModelCfg("gpt-5"),
	)); err != nil {
		t.Fatal(err)
	}

	modelsPath := filepath.Join(rt.HomeDir(), "models.json")
	beforeBytes, err := os.ReadFile(modelsPath)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", modelsPath, err)
	}

	cases := []struct {
		name   string
		target string
		body   string
	}{
		{
			name:   "provider compat invalid header name",
			target: "/api/providers/openai",
			body:   `{"wire_api":"openai-responses","compat":{"headers":{"Bad Header":"1"}}}`,
		},
		{
			name:   "provider compat CRLF header value",
			target: "/api/providers/openai",
			body:   `{"wire_api":"openai-responses","compat":{"headers":{"X-Test":"v1\r\nX-Injected: v2"}}}`,
		},
		{
			name:   "model compat invalid header name",
			target: "/api/providers/openai/models/gpt-5",
			body:   `{"compat":{"headers":{"Bad Header":"1"}}}`,
		},
		{
			name:   "model compat CRLF header value",
			target: "/api/providers/openai/models/gpt-5",
			body:   `{"compat":{"headers":{"X-Test":"v1\r\nX-Injected: v2"}}}`,
		},
	}

	for _, tc := range cases {
		rec := doAPIRequest(t, h, http.MethodPut, tc.target, strings.NewReader(tc.body))
		assertAPIError(t, rec, http.StatusBadRequest, ErrCodeInvalidInput)
	}

	afterBytes, err := os.ReadFile(modelsPath)
	if err != nil {
		t.Fatalf("ReadFile(%s) after invalid writes: %v", modelsPath, err)
	}
	if !bytes.Equal(beforeBytes, afterBytes) {
		t.Fatalf("models.json mutated by invalid compat.headers:\nbefore: %s\nafter: %s", beforeBytes, afterBytes)
	}
}

func TestModelEndpointsValidationAndErrorPaths(t *testing.T) {
	t.Parallel()

	srv, rt := newTestServer(t)
	h := srv.Handler()
	if err := rt.Models().UpsertProvider("openai", testkit.ProviderCfg("OpenAI", model.WireAPIOpenAIResponses, "https://api.openai.com/v1",
		testkit.ModelCfg("gpt-5"),
	)); err != nil {
		t.Fatal(err)
	}

	const canaryPass = "userinfo-canary-secret-9988"
	oversized := `{"favorites":["` + strings.Repeat("a", int(MaxJSONBodyBytes)) + `"]}`

	cases := []struct {
		name       string
		method     string
		target     string
		body       string
		wantStatus int
		wantCode   string
	}{
		{"invalid provider_id slash", http.MethodPut, "/api/providers/bad%2Fid", `{"wire_api":"openai-responses"}`, http.StatusBadRequest, ErrCodeInvalidInput},
		{"invalid provider_id space", http.MethodDelete, "/api/providers/%20", "", http.StatusBadRequest, ErrCodeInvalidInput},
		{"provider_id mismatch in body", http.MethodPut, "/api/providers/openai", `{"provider_id":"other","wire_api":"openai-responses"}`, http.StatusBadRequest, ErrCodeInvalidInput},
		{"bulk provider model id with control char rejected", http.MethodPut, "/api/providers/openai", `{"wire_api":"openai-responses","models":[{"id":"a\u0001b"}]}`, http.StatusBadRequest, ErrCodeInvalidInput},
		{"userinfo in base_url rejected", http.MethodPut, "/api/providers/openai", `{"wire_api":"openai-responses","base_url":"https://u:` + canaryPass + `@example.com/v1"}`, http.StatusBadRequest, ErrCodeInvalidInput},
		{"invalid wire_api", http.MethodPut, "/api/providers/openai", `{"wire_api":"unknown"}`, http.StatusBadRequest, ErrCodeInvalidInput},
		{"null JSON body rejected", http.MethodPut, "/api/providers/openai/models/gpt-5", `null`, http.StatusBadRequest, ErrCodeInvalidInput},
		{"model id mismatch in body", http.MethodPut, "/api/providers/openai/models/gpt-5", `{"id":"gpt-4"}`, http.StatusBadRequest, ErrCodeInvalidInput},
		{"invalid model_id trailing space", http.MethodDelete, "/api/providers/openai/models/bad%20", "", http.StatusBadRequest, ErrCodeInvalidInput},
		{"invalid model_id leading space", http.MethodPut, "/api/providers/openai/models/%20bad", `{}`, http.StatusBadRequest, ErrCodeInvalidInput},
		{"missing provider on upsert model", http.MethodPut, "/api/providers/missing/models/gpt-5", `{}`, http.StatusNotFound, ErrCodeNotFound},
		{"missing model on delete", http.MethodDelete, "/api/providers/openai/models/missing", "", http.StatusNotFound, ErrCodeNotFound},
		{"missing favorites field", http.MethodPut, "/api/models/favorites", `{}`, http.StatusBadRequest, ErrCodeInvalidInput},
		{"empty favorite entry", http.MethodPut, "/api/models/favorites", `{"favorites":[" "]}`, http.StatusBadRequest, ErrCodeInvalidInput},
		{"oversized favorites body", http.MethodPut, "/api/models/favorites", oversized, http.StatusRequestEntityTooLarge, ErrCodeRequestTooLarge},
		{"missing thinking_level_map", http.MethodPut, "/api/providers/openai/models/gpt-5/thinking-map", `{}`, http.StatusBadRequest, ErrCodeInvalidInput},
		{"invalid thinking level key", http.MethodPut, "/api/providers/openai/models/gpt-5/thinking-map", `{"thinking_level_map":{"turbo":"x"}}`, http.StatusBadRequest, ErrCodeInvalidInput},
		{"missing model on thinking-map", http.MethodPut, "/api/providers/openai/models/missing/thinking-map", `{"thinking_level_map":{"off":"none"}}`, http.StatusNotFound, ErrCodeNotFound},
		{"discover invalid merge query", http.MethodPost, "/api/providers/openai/discover?merge=maybe", "", http.StatusBadRequest, ErrCodeInvalidInput},
		{"discover repeated merge query", http.MethodPost, "/api/providers/openai/discover?merge=true&merge=false", "", http.StatusBadRequest, ErrCodeInvalidInput},
		{"discover conflicting query and body merge", http.MethodPost, "/api/providers/openai/discover?merge=true", `{"merge":false}`, http.StatusBadRequest, ErrCodeInvalidInput},
		{"discover unknown body field", http.MethodPost, "/api/providers/openai/discover", `{"unknown":true}`, http.StatusBadRequest, ErrCodeInvalidInput},
		{"discover missing provider", http.MethodPost, "/api/providers/missing/discover", "", http.StatusNotFound, ErrCodeNotFound},
		{"unsupported method 405", http.MethodGet, "/api/providers/openai", "", http.StatusMethodNotAllowed, ErrCodeMethodNotAllowed},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var r io.Reader
			if tc.body != "" {
				r = bytes.NewBufferString(tc.body)
			}
			rec := doAPIRequest(t, h, tc.method, tc.target, r)
			assertAPIError(t, rec, tc.wantStatus, tc.wantCode)
			if strings.Contains(rec.Body.String(), canaryPass) {
				t.Fatalf("error leaked secret: %s", rec.Body.String())
			}
		})
	}

	t.Run("nil runtime returns 503 runtime_closed", func(t *testing.T) {
		t.Parallel()
		closedHandler := (&Server{}).Handler()
		for _, target := range []string{"/api/models", "/api/providers", "/api/auth"} {
			assertAPIError(t, doAPIRequest(t, closedHandler, http.MethodGet, target, nil), http.StatusServiceUnavailable, ErrCodeRuntimeClosed)
		}
	})

	t.Run("closed runtime rejects model reads and writes with 503 without mutating models.json", func(t *testing.T) {
		t.Parallel()
		closedSrv, closedRT := newTestServer(t)
		retainedHandler := closedSrv.Handler()
		modelsPath := filepath.Join(closedRT.HomeDir(), "models.json")
		beforeBytes, err := os.ReadFile(modelsPath)
		if err != nil {
			t.Fatalf("ReadFile(%s): %v", modelsPath, err)
		}
		if err := closedRT.Close(); err != nil {
			t.Fatalf("closedRT.Close: %v", err)
		}

		assertAPIError(t, doAPIRequest(t, retainedHandler, http.MethodGet, "/api/models", nil), http.StatusServiceUnavailable, ErrCodeRuntimeClosed)
		assertAPIError(t, doAPIRequest(t, retainedHandler, http.MethodPut, "/api/models/favorites", strings.NewReader(`{"favorites":["openai/gpt-5"]}`)), http.StatusServiceUnavailable, ErrCodeRuntimeClosed)

		afterBytes, err := os.ReadFile(modelsPath)
		if err != nil {
			t.Fatalf("ReadFile(%s) after close: %v", modelsPath, err)
		}
		if !bytes.Equal(beforeBytes, afterBytes) {
			t.Fatalf("models.json mutated after rt.Close():\nbefore: %s\nafter: %s", beforeBytes, afterBytes)
		}
	})
}
