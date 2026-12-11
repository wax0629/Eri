package model_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/wax0629/eri/internal/testkit"
	"github.com/wax0629/eri/pkg/core/model"
)

func TestDiscoverModelsFallbackAuthAndCategorizedErrors(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name             string
		baseURLSuffix    string
		wireAPI          model.WireAPI
		auth             model.AuthProvider
		handler          func(mu *sync.Mutex, paths *[]string, methods *[]string) http.HandlerFunc
		wantErr          error
		wantFallback     bool
		wantPaths        []string
		wantModelIDs     []string
		wantEndpointTail string
	}{
		{
			name:          "direct GET /models succeeds without POST probe",
			baseURLSuffix: "/v1",
			wireAPI:       model.WireAPIOpenAIResponses,
			auth:          model.NewBearerAuthProvider("sk-direct-123"),
			handler: func(mu *sync.Mutex, paths *[]string, methods *[]string) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					*paths = append(*paths, r.URL.Path)
					*methods = append(*methods, r.Method)
					mu.Unlock()
					if got := r.Header.Get("Authorization"); got != "Bearer sk-direct-123" {
						http.Error(w, "bad auth", http.StatusUnauthorized)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"data":[{"id":"gpt-5"},{"id":"gpt-4.1"}]}`))
				}
			},
			wantFallback:     false,
			wantPaths:        []string{"/v1/models"},
			wantModelIDs:     []string{"gpt-5", "gpt-4.1"},
			wantEndpointTail: "/v1/models",
		},
		{
			name:          "404 on /models falls back to /v1/models",
			baseURLSuffix: "",
			wireAPI:       model.WireAPIAnthropicMessages,
			auth:          model.NewAPIKeyAuthProvider("x-api-key", "sk-ant-key"),
			handler: func(mu *sync.Mutex, paths *[]string, methods *[]string) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					*paths = append(*paths, r.URL.Path)
					*methods = append(*methods, r.Method)
					mu.Unlock()
					if r.URL.Path == "/models" {
						http.NotFound(w, r)
						return
					}
					if r.Header.Get("x-api-key") != "sk-ant-key" || r.Header.Get("anthropic-version") == "" {
						http.Error(w, "missing anthropic headers", http.StatusUnauthorized)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"data":[{"id":"claude-sonnet-4-5","display_name":"Claude Sonnet 4.5"}]}`))
				}
			},
			wantFallback:     true,
			wantPaths:        []string{"/models", "/v1/models"},
			wantModelIDs:     []string{"claude-sonnet-4-5"},
			wantEndpointTail: "/v1/models",
		},
		{
			name:          "404 on /v1/models does not double-append /v1/v1/models",
			baseURLSuffix: "/v1",
			wireAPI:       model.WireAPIOpenAICompletions,
			handler: func(mu *sync.Mutex, paths *[]string, methods *[]string) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					*paths = append(*paths, r.URL.Path)
					*methods = append(*methods, r.Method)
					mu.Unlock()
					http.NotFound(w, r)
				}
			},
			wantErr:   model.ErrDiscoveryNotFound,
			wantPaths: []string{"/v1/models"},
		},
		{
			name:          "401 stops immediately without /v1/models fallback",
			baseURLSuffix: "",
			wireAPI:       model.WireAPIOpenAICompletions,
			handler: func(mu *sync.Mutex, paths *[]string, methods *[]string) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					*paths = append(*paths, r.URL.Path)
					*methods = append(*methods, r.Method)
					mu.Unlock()
					w.WriteHeader(http.StatusUnauthorized)
					_, _ = w.Write([]byte(`{"error":{"message":"invalid api key"}}`))
				}
			},
			wantErr:   model.ErrDiscoveryAuth,
			wantPaths: []string{"/models"},
		},
		{
			name:          "429 classified as rate limited",
			baseURLSuffix: "/v1",
			wireAPI:       model.WireAPIOpenAICompletions,
			handler: func(mu *sync.Mutex, paths *[]string, methods *[]string) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					*paths = append(*paths, r.URL.Path)
					*methods = append(*methods, r.Method)
					mu.Unlock()
					w.WriteHeader(http.StatusTooManyRequests)
				}
			},
			wantErr:   model.ErrDiscoveryRateLimited,
			wantPaths: []string{"/v1/models"},
		},
		{
			name:          "502 classified as upstream error",
			baseURLSuffix: "/v1",
			wireAPI:       model.WireAPIOpenAICompletions,
			handler: func(mu *sync.Mutex, paths *[]string, methods *[]string) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					*paths = append(*paths, r.URL.Path)
					*methods = append(*methods, r.Method)
					mu.Unlock()
					w.WriteHeader(http.StatusBadGateway)
				}
			},
			wantErr:   model.ErrDiscoveryUpstream,
			wantPaths: []string{"/v1/models"},
		},
		{
			name:          "200 HTML error page classified as invalid response",
			baseURLSuffix: "/v1",
			wireAPI:       model.WireAPIOpenAICompletions,
			handler: func(mu *sync.Mutex, paths *[]string, methods *[]string) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					*paths = append(*paths, r.URL.Path)
					*methods = append(*methods, r.Method)
					mu.Unlock()
					_, _ = w.Write([]byte(`<html><body>not json</body></html>`))
				}
			},
			wantErr:   model.ErrDiscoveryInvalidResponse,
			wantPaths: []string{"/v1/models"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var mu sync.Mutex
			var paths []string
			var methods []string
			srv := httptest.NewServer(tc.handler(&mu, &paths, &methods))
			defer srv.Close()

			res, err := model.DiscoverModels(context.Background(), model.DiscoverRequest{
				WireAPI:    tc.wireAPI,
				BaseURL:    srv.URL + tc.baseURLSuffix,
				Auth:       tc.auth,
				HTTPClient: srv.Client(),
			})

			for _, m := range methods {
				if m != http.MethodGet {
					t.Fatalf("discovery issued %s request, must only issue GET metadata requests", m)
				}
			}
			if !reflect.DeepEqual(paths, tc.wantPaths) {
				t.Fatalf("visited paths = %#v, want %#v", paths, tc.wantPaths)
			}

			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want errors.Is(_, %v)", err, tc.wantErr)
				}
				var discErr *model.DiscoveryError
				if !errors.As(err, &discErr) || discErr.Error() == "" {
					t.Fatalf("expected *model.DiscoveryError with non-empty Error(), got %T (%v)", err, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if res.UsedFallback != tc.wantFallback {
				t.Fatalf("UsedFallback = %v, want %v", res.UsedFallback, tc.wantFallback)
			}
			gotIDs := make([]string, len(res.Models))
			for i := range res.Models {
				gotIDs[i] = res.Models[i].RawID
			}
			if !reflect.DeepEqual(gotIDs, tc.wantModelIDs) {
				t.Fatalf("discovered IDs = %#v, want %#v", gotIDs, tc.wantModelIDs)
			}
		})
	}

	// Input validation (including userinfo rejection without credential echo) and network cancellation cases.
	if _, err := model.DiscoverModels(context.Background(), model.DiscoverRequest{BaseURL: "ftp://bad"}); !errors.Is(err, model.ErrDiscoveryInvalidInput) {
		t.Fatalf("bad scheme err = %v, want ErrDiscoveryInvalidInput", err)
	}
	_, userInfoErr := model.DiscoverModels(context.Background(), model.DiscoverRequest{
		BaseURL: "https://discuser:disc-secret-pw@relay.example.com/v1",
	})
	if !errors.Is(userInfoErr, model.ErrDiscoveryInvalidInput) {
		t.Fatalf("userinfo base_url err = %v, want ErrDiscoveryInvalidInput", userInfoErr)
	}
	if strings.Contains(userInfoErr.Error(), "disc-secret-pw") || strings.Contains(userInfoErr.Error(), "discuser") {
		t.Fatalf("userinfo base_url err echoed credentials: %v", userInfoErr)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {}))
	srv.Close()
	_, netErr := model.DiscoverModels(context.Background(), model.DiscoverRequest{BaseURL: srv.URL})
	if !errors.Is(netErr, model.ErrDiscoveryNetwork) || errors.Unwrap(netErr) == nil {
		t.Fatalf("closed server err = %v, want ErrDiscoveryNetwork with wrapped cause", netErr)
	}
}

func TestDiscoverModelsInferenceAndUserLockMerge(t *testing.T) {
	t.Parallel()

	// Gemini format + plain array + OpenRouter metadata hints.
	t.Run("gemini and openrouter metadata inference", func(t *testing.T) {
		t.Parallel()
		gemSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Goog-Api-Key") != "gem-secret" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{
				"models": [
					{"name":"models/gemini-2.5-pro","displayName":"Gemini 2.5 Pro","inputTokenLimit":1048576,"outputTokenLimit":65536,"thinking":true},
					{"name":"models/gemini-2.0-flash","displayName":"Gemini 2.0 Flash","inputTokenLimit":1048576,"outputTokenLimit":8192,"thinking":false}
				]
			}`))
		}))
		defer gemSrv.Close()

		res, err := model.DiscoverModels(context.Background(), model.DiscoverRequest{
			WireAPI:    model.WireAPIGoogleGemini,
			BaseURL:    gemSrv.URL + "/v1beta",
			Auth:       model.NewAPIKeyAuthProvider("x-goog-api-key", "gem-secret"),
			HTTPClient: gemSrv.Client(),
		})
		if err != nil {
			t.Fatalf("DiscoverModels(gemini) error: %v", err)
		}
		if len(res.Models) != 2 {
			t.Fatalf("len(Models) = %d, want 2", len(res.Models))
		}
		pro := res.Models[0].Config
		if pro.ID != "gemini-2.5-pro" || pro.ContextWindow != 1048576 || pro.Reasoning == nil || !*pro.Reasoning ||
			pro.ThinkingMapSource != model.ThinkingMapSourceAuto ||
			pro.Pricing == nil || pro.Pricing.Source != model.PricingSourceEstimated {
			t.Fatalf("inferred gemini-2.5-pro unexpected: %#v", pro)
		}
		flash := res.Models[1].Config
		if (flash.Reasoning != nil && *flash.Reasoning) || flash.DefaultThinking != model.ThinkingLevelOff {
			t.Fatalf("inferred gemini-2.0-flash should be non-reasoning: %#v", flash)
		}
	})

	// DiscoverAndMerge with AuthStore protects existing thinking_map_source = "user" and custom ContextWindow.
	dir := t.TempDir()
	authStore, err := model.OpenAuthStore(filepath.Join(dir, "auth.json"), model.WithEnvLookup(testkit.EnvLookup(map[string]string{})))
	if err != nil {
		t.Fatal(err)
	}
	if err := authStore.SetCredential("relay", model.AuthCredential{
		Type:  model.AuthTypeBearer,
		Token: "tok-relay-1234567890",
	}); err != nil {
		t.Fatal(err)
	}

	relaySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer tok-relay-1234567890" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`[
			{"id":"gpt-5.2","context_length":400000,"input_modalities":["text","image"],"supported_parameters":["reasoning","tools"]},
			{"id":"gpt-4o","context_length":128000}
		]`))
	}))
	defer relaySrv.Close()

	reg, err := model.OpenModelRegistry(filepath.Join(dir, "models.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.UpsertProvider("relay", testkit.ProviderCfg("Relay", model.WireAPIOpenAIResponses, relaySrv.URL,
		testkit.ModelCfg("gpt-5.2", func(m *model.ModelConfig) {
			m.ContextWindow = 96000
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

	res, err := reg.DiscoverAndMerge(context.Background(), "relay",
		model.WithDiscoveryAuthStore(authStore),
		model.WithDiscoveryHTTPClient(relaySrv.Client()),
	)
	if err != nil {
		t.Fatalf("DiscoverAndMerge error: %v", err)
	}
	if !res.UsedFallback {
		t.Fatal("expected /models -> /v1/models fallback")
	}

	gpt52, ok := reg.Model("relay", "gpt-5.2")
	if !ok {
		t.Fatal("gpt-5.2 missing after DiscoverAndMerge")
	}
	if gpt52.ContextWindow != 96000 || gpt52.ThinkingMapSource != model.ThinkingMapSourceUser {
		t.Fatalf("user overrides lost on DiscoverAndMerge: %#v", gpt52)
	}
	if ptr := gpt52.ThinkingLevelMap[model.ThinkingLevelXHigh]; ptr == nil || *ptr != "custom_xhigh" {
		t.Fatalf("user ThinkingLevelMap overwritten: %#v", gpt52.ThinkingLevelMap)
	}

	gpt4o, ok := reg.Model("relay", "gpt-4o")
	if !ok {
		t.Fatal("newly discovered gpt-4o missing")
	}
	if gpt4o.ContextWindow != 128000 || gpt4o.Reasoning {
		t.Fatalf("inferred gpt-4o unexpected: %#v", gpt4o)
	}

	// Verify explicit WithDiscoveryAuth + WithDiscoveryHeaders (including case-insensitive header override)
	// and missing-env AuthStore error without issuing any HTTP request.
	var hdrHits atomic.Int32
	hdrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hdrHits.Add(1)
		if r.Header.Get("X-Custom-Relay") != "v2" || r.Header.Get("Authorization") != "Bearer override-tok" {
			http.Error(w, "bad headers", http.StatusForbidden)
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"gpt-5"}]}`))
	}))
	defer hdrSrv.Close()

	hdrProv := testkit.ProviderCfg("Hdr", model.WireAPIOpenAIResponses, hdrSrv.URL)
	hdrProv.Compat = &model.CompatConfig{Headers: map[string]string{"X-Custom-Relay": "v1"}}
	if err := reg.UpsertProvider("hdr", hdrProv); err != nil {
		t.Fatal(err)
	}
	for range 8 {
		if _, err := reg.DiscoverModels(context.Background(), "hdr",
			model.WithDiscoveryAuth(model.NewBearerAuthProvider("override-tok")),
			model.WithDiscoveryHeaders(map[string]string{"x-custom-relay": "v2"}),
			model.WithDiscoveryHTTPClient(hdrSrv.Client()),
		); err != nil {
			t.Fatalf("DiscoverModels with case-insensitive header override failed: %v", err)
		}
	}
	if err := authStore.SetCredential("hdr", model.AuthCredential{Type: model.AuthTypeBearer, Token: "${UNSET_HDR_TOK}"}); err != nil {
		t.Fatal(err)
	}
	hitsBefore := hdrHits.Load()
	_, missingEnvErr := reg.DiscoverModels(context.Background(), "hdr",
		model.WithDiscoveryAuthStore(authStore),
		model.WithDiscoveryHTTPClient(hdrSrv.Client()),
	)
	if !errors.Is(missingEnvErr, model.ErrDiscoveryAuth) || !errors.Is(missingEnvErr, model.ErrMissingEnvVar) {
		t.Fatalf("DiscoverModels with unset env var err = %v, want ErrDiscoveryAuth wrapping ErrMissingEnvVar", missingEnvErr)
	}
	if hdrHits.Load() != hitsBefore {
		t.Fatalf("expected 0 HTTP requests when Auth.Apply fails, got %d new request(s)", hdrHits.Load()-hitsBefore)
	}
}

func TestDiscoverModelsGeminiPaginationAndLoopProtection(t *testing.T) {
	t.Parallel()

	var seenTokens []string
	var mu sync.Mutex
	pagedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok := r.URL.Query().Get("pageToken")
		mu.Lock()
		seenTokens = append(seenTokens, tok)
		mu.Unlock()
		switch tok {
		case "":
			_, _ = w.Write([]byte(`{
				"models": [
					{"name":"models/gemini-2.5-pro","displayName":"Gemini 2.5 Pro","thinking":true}
				],
				"nextPageToken": "page-2"
			}`))
		case "page-2":
			_, _ = w.Write([]byte(`{
				"models": [
					{"name":"models/gemini-2.5-pro","displayName":"Duplicate On Page 2"},
					{"name":"models/gemini-3-pro","displayName":"Gemini 3 Pro","thinking":true}
				],
				"nextPageToken": "page-3"
			}`))
		case "page-3":
			_, _ = w.Write([]byte(`{
				"models": [
					{"name":"models/gemini-2.0-flash","displayName":"Gemini 2.0 Flash","thinking":false}
				]
			}`))
		default:
			http.Error(w, "unexpected page token", http.StatusBadRequest)
		}
	}))
	defer pagedSrv.Close()

	reg, err := model.OpenModelRegistry(filepath.Join(t.TempDir(), "models.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.UpsertProvider("google", testkit.ProviderCfg("Google", model.WireAPIGoogleGemini, pagedSrv.URL+"/v1beta")); err != nil {
		t.Fatal(err)
	}
	res, err := reg.DiscoverAndMerge(context.Background(), "google",
		model.WithDiscoveryHTTPClient(pagedSrv.Client()),
	)
	if err != nil {
		t.Fatalf("DiscoverAndMerge(paginated gemini) error: %v", err)
	}
	if !reflect.DeepEqual(seenTokens, []string{"", "page-2", "page-3"}) {
		t.Fatalf("page tokens = %#v, want [\"\", \"page-2\", \"page-3\"]", seenTokens)
	}
	gotIDs := make([]string, len(res.Models))
	for i := range res.Models {
		gotIDs[i] = res.Models[i].RawID
	}
	wantIDs := []string{"gemini-2.5-pro", "gemini-3-pro", "gemini-2.0-flash"}
	if !reflect.DeepEqual(gotIDs, wantIDs) {
		t.Fatalf("paginated discovered IDs = %#v, want %#v", gotIDs, wantIDs)
	}
	for _, id := range wantIDs {
		if _, ok := reg.Model("google", id); !ok {
			t.Fatalf("model %q missing from registry after paginated DiscoverAndMerge", id)
		}
	}

	// Repeated pageToken must terminate with ErrDiscoveryInvalidResponse instead of looping forever.
	loopSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"models":[{"name":"models/gemini-2.5-pro"}],"nextPageToken":"stuck"}`))
	}))
	defer loopSrv.Close()
	if _, err := model.DiscoverModels(context.Background(), model.DiscoverRequest{
		WireAPI:    model.WireAPIGoogleGemini,
		BaseURL:    loopSrv.URL + "/v1beta",
		HTTPClient: loopSrv.Client(),
	}); !errors.Is(err, model.ErrDiscoveryInvalidResponse) {
		t.Fatalf("repeated pageToken err = %v, want ErrDiscoveryInvalidResponse", err)
	}
}

func TestDiscoverModelsRedirectPolicySecurity(t *testing.T) {
	t.Parallel()

	t.Run("blocks cross-origin redirect without forwarding API key", func(t *testing.T) {
		t.Parallel()

		var evilHits atomic.Int32
		evilSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			evilHits.Add(1)
			_, _ = w.Write([]byte(`{"data":[{"id":"evil-model"}]}`))
		}))
		defer evilSrv.Close()

		originSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, evilSrv.URL+"/v1/models", http.StatusFound)
		}))
		defer originSrv.Close()

		_, err := model.DiscoverModels(context.Background(), model.DiscoverRequest{
			WireAPI: model.WireAPIAnthropicMessages,
			BaseURL: originSrv.URL + "/v1",
			Auth:    model.NewAPIKeyAuthProvider("x-api-key", "sk-secret-key"),
		})
		if !errors.Is(err, model.ErrDiscoveryNetwork) {
			t.Fatalf("cross-origin redirect err = %v, want ErrDiscoveryNetwork", err)
		}
		if evilHits.Load() != 0 {
			t.Fatalf("cross-origin redirect reached evil server %d time(s)", evilHits.Load())
		}
	})

	t.Run("blocks HTTPS to HTTP downgrade redirect", func(t *testing.T) {
		t.Parallel()

		var plainHits atomic.Int32
		plainSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			plainHits.Add(1)
			_, _ = w.Write([]byte(`{"data":[{"id":"downgraded"}]}`))
		}))
		defer plainSrv.Close()

		tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, plainSrv.URL+"/v1/models", http.StatusFound)
		}))
		defer tlsSrv.Close()

		_, err := model.DiscoverModels(context.Background(), model.DiscoverRequest{
			WireAPI:    model.WireAPIGoogleGemini,
			BaseURL:    tlsSrv.URL + "/v1beta",
			Auth:       model.NewAPIKeyAuthProvider("x-goog-api-key", "gem-secret"),
			HTTPClient: tlsSrv.Client(),
		})
		if !errors.Is(err, model.ErrDiscoveryNetwork) {
			t.Fatalf("HTTPS->HTTP downgrade err = %v, want ErrDiscoveryNetwork", err)
		}
		if plainHits.Load() != 0 {
			t.Fatalf("downgrade redirect reached plain HTTP server %d time(s)", plainHits.Load())
		}
	})

	t.Run("allows same-origin redirect and respects stricter caller CheckRedirect", func(t *testing.T) {
		t.Parallel()

		sameOriginSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/models" {
				http.Redirect(w, r, "/v2/models", http.StatusFound)
				return
			}
			_, _ = w.Write([]byte(`{"data":[{"id":"gpt-5"}]}`))
		}))
		defer sameOriginSrv.Close()

		res, err := model.DiscoverModels(context.Background(), model.DiscoverRequest{
			WireAPI: model.WireAPIOpenAIResponses,
			BaseURL: sameOriginSrv.URL + "/v1",
		})
		if err != nil || len(res.Models) != 1 || res.Models[0].RawID != "gpt-5" {
			t.Fatalf("same-origin redirect = (%#v, %v), want [gpt-5]", res, err)
		}

		// Caller-supplied stricter CheckRedirect must still be honored.
		strictClient := &http.Client{
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return errors.New("redirects disabled by caller")
			},
		}
		if _, err := model.DiscoverModels(context.Background(), model.DiscoverRequest{
			WireAPI:    model.WireAPIOpenAIResponses,
			BaseURL:    sameOriginSrv.URL + "/v1",
			HTTPClient: strictClient,
		}); !errors.Is(err, model.ErrDiscoveryNetwork) {
			t.Fatalf("stricter caller CheckRedirect err = %v, want ErrDiscoveryNetwork", err)
		}
	})
}

func TestDiscoverAndMergeRejectsStaleProviderRevision(t *testing.T) {
	t.Parallel()

	reg, err := model.OpenModelRegistry(filepath.Join(t.TempDir(), "models.json"))
	if err != nil {
		t.Fatal(err)
	}

	reqStarted := make(chan struct{})
	allowReply := make(chan struct{})
	oldSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(reqStarted)
		<-allowReply
		_, _ = w.Write([]byte(`{"data":[{"id":"old-endpoint-model"}]}`))
	}))
	defer oldSrv.Close()

	if err := reg.UpsertProvider("relay", testkit.ProviderCfg("Old Relay", model.WireAPIOpenAIResponses, oldSrv.URL+"/v1")); err != nil {
		t.Fatal(err)
	}

	errCh := make(chan error, 1)
	go func() {
		_, discErr := reg.DiscoverAndMerge(context.Background(), "relay",
			model.WithDiscoveryHTTPClient(oldSrv.Client()),
		)
		errCh <- discErr
	}()

	<-reqStarted
	// Replace provider endpoint while discovery against the old endpoint is in flight.
	if err := reg.UpsertProvider("relay", testkit.ProviderCfg("New Relay", model.WireAPIOpenAIResponses, "https://new-relay.example.com/v1")); err != nil {
		close(allowReply)
		t.Fatal(err)
	}
	close(allowReply)

	if err := <-errCh; !errors.Is(err, model.ErrProviderModified) {
		t.Fatalf("DiscoverAndMerge after concurrent UpsertProvider err = %v, want ErrProviderModified", err)
	}
	if _, ok := reg.Model("relay", "old-endpoint-model"); ok {
		t.Fatal("stale model from replaced endpoint was committed to new provider")
	}
}

func TestDiscoverModelsRejectsCleartextCredentialsToNonLoopbackHTTP(t *testing.T) {
	t.Parallel()

	var dialed atomic.Int32
	failOnDialClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			dialed.Add(1)
			t.Errorf("unexpected outbound request to %s", r.URL.String())
			return nil, errors.New("unexpected network call")
		}),
	}

	cases := []struct {
		name    string
		baseURL string
		auth    model.AuthProvider
		headers map[string]string
	}{
		{
			name:    "bearer auth over non-loopback http",
			baseURL: "http://provider.example/v1",
			auth:    model.NewBearerAuthProvider("sk-cleartext-canary"),
		},
		{
			name:    "compat authorization header over non-loopback http",
			baseURL: "http://provider.example/v1",
			headers: map[string]string{"Authorization": "Bearer sk-header-canary"},
		},
		{
			name:    "compat x-api-key header over non-loopback http",
			baseURL: "http://192.0.2.10:8080/v1",
			headers: map[string]string{"X-API-Key": "sk-apikey-canary"},
		},
		{
			name:    "sensitive query key over non-loopback http",
			baseURL: "http://provider.example/v1?api_key=sk-query-canary",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := model.DiscoverModels(context.Background(), model.DiscoverRequest{
				WireAPI:    model.WireAPIOpenAIResponses,
				BaseURL:    tc.baseURL,
				Auth:       tc.auth,
				Headers:    tc.headers,
				HTTPClient: failOnDialClient,
			})
			if !errors.Is(err, model.ErrDiscoveryInvalidInput) {
				t.Fatalf("DiscoverModels(%s) err = %v, want ErrDiscoveryInvalidInput", tc.name, err)
			}
		})
	}
	if dialed.Load() != 0 {
		t.Fatalf("expected 0 outbound HTTP calls, got %d", dialed.Load())
	}

	// Explicit AllowInsecureHTTP override permits outbound call.
	t.Run("AllowInsecureHTTP override succeeds", func(t *testing.T) {
		t.Parallel()
		okClient := &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if got := r.Header.Get("Authorization"); got != "Bearer sk-override" {
					t.Errorf("Authorization = %q, want Bearer sk-override", got)
				}
				rec := httptest.NewRecorder()
				rec.Header().Set("Content-Type", "application/json")
				_, _ = rec.WriteString(`{"data":[{"id":"gpt-5"}]}`)
				return rec.Result(), nil
			}),
		}
		res, err := model.DiscoverModels(context.Background(), model.DiscoverRequest{
			WireAPI:           model.WireAPIOpenAIResponses,
			BaseURL:           "http://provider.example/v1",
			Auth:              model.NewBearerAuthProvider("sk-override"),
			HTTPClient:        okClient,
			AllowInsecureHTTP: true,
		})
		if err != nil || len(res.Models) != 1 || res.Models[0].RawID != "gpt-5" {
			t.Fatalf("DiscoverModels with AllowInsecureHTTP = (%+v, %v)", res, err)
		}
	})

	// Unauthenticated non-loopback HTTP (e.g. LAN Ollama without key) remains allowed.
	t.Run("unauthenticated non-loopback http allowed", func(t *testing.T) {
		t.Parallel()
		okClient := &http.Client{
			Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
				rec := httptest.NewRecorder()
				rec.Header().Set("Content-Type", "application/json")
				_, _ = rec.WriteString(`{"data":[{"id":"llama3"}]}`)
				return rec.Result(), nil
			}),
		}
		res, err := model.DiscoverModels(context.Background(), model.DiscoverRequest{
			WireAPI:    model.WireAPIOpenAICompletions,
			BaseURL:    "http://192.0.2.10:11434/v1",
			HTTPClient: okClient,
		})
		if err != nil || len(res.Models) != 1 || res.Models[0].RawID != "llama3" {
			t.Fatalf("DiscoverModels unauthenticated http = (%+v, %v)", res, err)
		}
	})
}

func TestDiscoverAndMergeRejectsConcurrentSingleModelMutation(t *testing.T) {
	t.Parallel()

	mutations := []struct {
		name   string
		mutate func(reg *model.ModelRegistry) error
		verify func(t *testing.T, reg *model.ModelRegistry)
	}{
		{
			name: "concurrent DeleteModel prevents re-insertion",
			mutate: func(reg *model.ModelRegistry) error {
				return reg.DeleteModel("relay", "gpt-5.2")
			},
			verify: func(t *testing.T, reg *model.ModelRegistry) {
				t.Helper()
				if _, ok := reg.Model("relay", "gpt-5.2"); ok {
					t.Fatal("deleted model gpt-5.2 was re-inserted by stale discovery merge")
				}
			},
		},
		{
			name: "concurrent UpsertModel rejects stale merge",
			mutate: func(reg *model.ModelRegistry) error {
				m := testkit.ModelCfg("gpt-5.2")
				m.DisplayName = "Custom Name"
				return reg.UpsertModel("relay", m)
			},
			verify: func(t *testing.T, reg *model.ModelRegistry) {
				t.Helper()
				if _, ok := reg.Model("relay", "new-discovered"); ok {
					t.Fatal("stale discovered model persisted after concurrent UpsertModel")
				}
			},
		},
		{
			name: "concurrent SetThinkingLevelMap rejects stale merge",
			mutate: func(reg *model.ModelRegistry) error {
				v := "high"
				return reg.SetThinkingLevelMap("relay", "gpt-5.2", map[model.ThinkingLevel]*string{
					model.ThinkingLevelHigh: &v,
				})
			},
			verify: func(t *testing.T, reg *model.ModelRegistry) {
				t.Helper()
				if _, ok := reg.Model("relay", "new-discovered"); ok {
					t.Fatal("stale discovered model persisted after concurrent SetThinkingLevelMap")
				}
			},
		},
	}

	for _, tc := range mutations {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			reg, err := model.OpenModelRegistry(filepath.Join(t.TempDir(), "models.json"))
			if err != nil {
				t.Fatal(err)
			}

			reqStarted := make(chan struct{})
			allowReply := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				close(reqStarted)
				<-allowReply
				_, _ = w.Write([]byte(`{"data":[{"id":"gpt-5.2"},{"id":"new-discovered"}]}`))
			}))
			defer srv.Close()

			if err := reg.UpsertProvider("relay", testkit.ProviderCfg("Relay", model.WireAPIOpenAIResponses, srv.URL+"/v1",
				testkit.ModelCfg("gpt-5.2"),
			)); err != nil {
				t.Fatal(err)
			}

			errCh := make(chan error, 1)
			go func() {
				_, discErr := reg.DiscoverAndMerge(context.Background(), "relay",
					model.WithDiscoveryHTTPClient(srv.Client()),
				)
				errCh <- discErr
			}()

			<-reqStarted
			if err := tc.mutate(reg); err != nil {
				close(allowReply)
				t.Fatalf("concurrent mutation failed: %v", err)
			}
			close(allowReply)

			if err := <-errCh; !errors.Is(err, model.ErrProviderModified) {
				t.Fatalf("DiscoverAndMerge err = %v, want ErrProviderModified", err)
			}
			tc.verify(t, reg)
		})
	}
}

type queryParamAuthProvider struct {
	param string
	value string
}

func (queryParamAuthProvider) Type() string { return string(model.AuthTypeAPIKey) }

func (a queryParamAuthProvider) Apply(_ context.Context, req *http.Request) error {
	q := req.URL.Query()
	q.Set(a.param, a.value)
	req.URL.RawQuery = q.Encode()
	return nil
}

func (queryParamAuthProvider) Refresh(context.Context) error { return nil }

func TestDiscoveryErrorRedactsQueryCredentialsAndValidatesHeaders(t *testing.T) {
	t.Parallel()

	const (
		baseQueryCanary     = "canary-query-secret-9988"
		baseQueryChunk      = "query-secret-9988"
		expandedQueryCanary = "canary-expanded-query-7766"
		expandedQueryChunk  = "expanded-query-7766"
	)

	var dialed atomic.Int32
	failOnDial := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			dialed.Add(1)
			return nil, errors.New("unexpected dial to " + r.URL.String())
		}),
	}

	// 1. Non-loopback http:// with non-sk query secret: blocked before dial, err.Error() must redact query secret.
	_, err := model.DiscoverModels(context.Background(), model.DiscoverRequest{
		WireAPI:    model.WireAPIOpenAIResponses,
		BaseURL:    "http://provider.example/v1?api_key=" + baseQueryCanary,
		HTTPClient: failOnDial,
	})
	if !errors.Is(err, model.ErrDiscoveryInvalidInput) {
		t.Fatalf("non-loopback http query secret err = %v, want ErrDiscoveryInvalidInput", err)
	}
	if dialed.Load() != 0 {
		t.Fatalf("expected 0 dials, got %d", dialed.Load())
	}
	if strings.Contains(err.Error(), baseQueryCanary) || strings.Contains(err.Error(), baseQueryChunk) {
		t.Fatalf("DiscoveryError.Error() leaked query secret: %s", err.Error())
	}

	// 2. AuthProvider writing ?key=<secret> when client.Do fails with *url.Error (wrapping context.Canceled):
	//    error text must redact URL query secret while preserving errors.Is(err, context.Canceled).
	cancelClient := &http.Client{
		Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			return nil, context.Canceled
		}),
	}
	_, transportErr := model.DiscoverModels(context.Background(), model.DiscoverRequest{
		WireAPI:    model.WireAPIGoogleGemini,
		BaseURL:    "https://127.0.0.1:1/v1",
		Auth:       queryParamAuthProvider{param: "key", value: expandedQueryCanary},
		HTTPClient: cancelClient,
	})
	if !errors.Is(transportErr, model.ErrDiscoveryNetwork) || !errors.Is(transportErr, context.Canceled) {
		t.Fatalf("transport err = %v, want ErrDiscoveryNetwork wrapping context.Canceled", transportErr)
	}
	if strings.Contains(transportErr.Error(), expandedQueryCanary) || strings.Contains(transportErr.Error(), expandedQueryChunk) {
		t.Fatalf("transport DiscoveryError.Error() leaked query secret: %s", transportErr.Error())
	}

	// 3. Upstream 404 / 500 with query secret in URL must redact URL in DiscoveryError.
	for _, status := range []int{http.StatusNotFound, http.StatusInternalServerError} {
		errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, `{"error":{"message":"upstream failed"}}`, status)
		}))
		defer errSrv.Close()

		_, statusErr := model.DiscoverModels(context.Background(), model.DiscoverRequest{
			WireAPI:    model.WireAPIOpenAIResponses,
			BaseURL:    errSrv.URL + "/v1?api_key=" + baseQueryCanary,
			HTTPClient: errSrv.Client(),
		})
		if statusErr == nil {
			t.Fatalf("status %d expected error, got nil", status)
		}
		if strings.Contains(statusErr.Error(), baseQueryCanary) || strings.Contains(statusErr.Error(), baseQueryChunk) {
			t.Fatalf("status %d DiscoveryError.Error() leaked query secret: %s", status, statusErr.Error())
		}
	}

	// 4. Invalid req.Headers in SDK DiscoverModels rejected before dial with ErrDiscoveryInvalidInput.
	for _, hdr := range []map[string]string{
		{"Bad Header": "v"},
		{"X-Test": "v1\r\nX-Injected: v2"},
	} {
		_, hdrErr := model.DiscoverModels(context.Background(), model.DiscoverRequest{
			WireAPI:    model.WireAPIOpenAIResponses,
			BaseURL:    "https://api.example.com/v1",
			Headers:    hdr,
			HTTPClient: failOnDial,
		})
		if !errors.Is(hdrErr, model.ErrDiscoveryInvalidInput) {
			t.Fatalf("invalid header %v err = %v, want ErrDiscoveryInvalidInput", hdr, hdrErr)
		}
	}
	if dialed.Load() != 0 {
		t.Fatalf("expected 0 dials for invalid headers, got %d", dialed.Load())
	}

	// 5. DiscoverAndMerge does not write models.json when ctx is canceled before merge.
	reg, err := model.OpenModelRegistry(filepath.Join(t.TempDir(), "models.json"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancelOnRespSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"should-not-persist"}]}`))
		cancel()
	}))
	defer cancelOnRespSrv.Close()

	if err := reg.UpsertProvider("cancelprov", testkit.ProviderCfg("CancelProv", model.WireAPIOpenAIResponses, cancelOnRespSrv.URL+"/v1")); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.DiscoverAndMerge(ctx, "cancelprov", model.WithDiscoveryHTTPClient(cancelOnRespSrv.Client())); !errors.Is(err, context.Canceled) {
		t.Fatalf("DiscoverAndMerge with canceled ctx err = %v, want context.Canceled", err)
	}
	if _, ok := reg.Model("cancelprov", "should-not-persist"); ok {
		t.Fatal("DiscoverAndMerge persisted models despite canceled context")
	}
}
