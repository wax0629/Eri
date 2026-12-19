package core_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wax0629/eri/internal/testkit"
	"github.com/wax0629/eri/internal/testkit/contract"
	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
)

type capturedWireCall struct {
	method, path, query string
	headers             http.Header
}

type wireMockServer struct {
	srv   *httptest.Server
	mu    sync.Mutex
	calls []capturedWireCall
}

type taggingRoundTripper struct {
	base  http.RoundTripper
	count atomic.Int64
}

func (rt *taggingRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	rt.count.Add(1)
	cp := req.Clone(req.Context())
	cp.Header.Set("X-Stream-Client", "custom-rt")
	return rt.base.RoundTrip(cp)
}

func startWireMockServer(t *testing.T, failFirstStatus int, sseBody string) *wireMockServer {
	t.Helper()
	m := &wireMockServer{}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		m.mu.Lock()
		m.calls = append(m.calls, capturedWireCall{r.Method, r.URL.Path, r.URL.RawQuery, r.Header.Clone()})
		attempt := len(m.calls)
		m.mu.Unlock()
		if failFirstStatus > 0 && attempt == 1 {
			http.Error(w, `{"error":"rate limited"}`, failFirstStatus)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, sseBody)
	}))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *wireMockServer) snapshot() []capturedWireCall {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]capturedWireCall, len(m.calls))
	copy(out, m.calls)
	return out
}

func openTempStores(t *testing.T) (*model.ModelRegistry, *model.AuthStore) {
	t.Helper()
	dir := t.TempDir()
	reg, err := model.OpenModelRegistry(filepath.Join(dir, "models.json"))
	if err != nil {
		t.Fatalf("OpenModelRegistry: %v", err)
	}
	auth, err := model.OpenAuthStore(filepath.Join(dir, "auth.json"))
	if err != nil {
		t.Fatalf("OpenAuthStore: %v", err)
	}
	return reg, auth
}

func mustUpsertProvider(t *testing.T, reg *model.ModelRegistry, id string, cfg model.ProviderConfig) {
	t.Helper()
	if err := reg.UpsertProvider(id, cfg); err != nil {
		t.Fatalf("UpsertProvider(%s): %v", id, err)
	}
}

func mustSetCred(t *testing.T, auth *model.AuthStore, id string, cred model.AuthCredential) {
	t.Helper()
	if err := auth.SetCredential(id, cred); err != nil {
		t.Fatalf("SetCredential(%s): %v", id, err)
	}
}

func mustNewRouter(t *testing.T, cfg core.ProviderRouterConfig) *core.ProviderRouter {
	t.Helper()
	r, err := core.NewProviderRouter(cfg)
	if err != nil {
		t.Fatalf("NewProviderRouter: %v", err)
	}
	return r
}

func streamText(t *testing.T, prov model.Provider, spec model.ModelSpec) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	events, err := contract.CollectStream(ctx, prov, &model.GenerateRequest{
		Model: spec, Messages: []model.Message{testkit.UserText("ping")},
	})
	if err != nil {
		t.Fatalf("Stream(%s/%s): %v", spec.Provider, spec.Model, err)
	}
	var text strings.Builder
	var sawDone bool
	for _, ev := range events {
		switch ev.Type {
		case model.StreamEventTextDelta:
			text.WriteString(ev.Delta)
		case model.StreamEventDone:
			sawDone = true
			if ev.StopReason != model.StopReasonStop {
				t.Fatalf("stop_reason = %q, want stop", ev.StopReason)
			}
		case model.StreamEventError:
			t.Fatalf("stream error event: %s (%v)", ev.Error, ev.Err)
		}
	}
	if !sawDone {
		t.Fatalf("stream ended without done event: %+v", events)
	}
	return text.String()
}

func newTextReplay(name, text string) *model.ReplayProvider {
	return model.NewReplayProvider(
		[]model.ReplayTurn{{Events: []model.StreamEvent{
			{Type: model.StreamEventTextDelta, Delta: text},
			{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
		}}},
		model.WithReplayName(name), model.WithReplayLoop(true),
	)
}

func TestProviderRouterFourWiresHotReloadAndRetry(t *testing.T) {
	t.Parallel()

	cases := []struct {
		providerID, modelID, baseSuffix, wantPath, wantQuery, relayHdr, wantText, sseBody string
		wireAPI                                                                           model.WireAPI
		extraHdr, initAuthHdr, updAuthHdr                                                 [2]string
		absentAfterUpd                                                                    string
		initCred, updCred                                                                 model.AuthCredential
	}{
		{
			providerID: "openai-chat", modelID: "gpt-4o", wireAPI: model.WireAPIOpenAICompletions,
			baseSuffix: "/v1", wantPath: "/v1/chat/completions", relayHdr: "chat-relay", wantText: "chat-ok",
			initCred:    model.AuthCredential{Type: model.AuthTypeBearer, Token: "sk-chat-v1"},
			initAuthHdr: [2]string{"Authorization", "Bearer sk-chat-v1"},
			updCred:     model.AuthCredential{Type: model.AuthTypeBearer, Token: "sk-chat-v2"},
			updAuthHdr:  [2]string{"Authorization", "Bearer sk-chat-v2"},
			sseBody:     "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"chat-ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n",
		},
		{
			providerID: "openai-resp", modelID: "gpt-5", wireAPI: model.WireAPIOpenAIResponses,
			baseSuffix: "/v1", wantPath: "/v1/responses", relayHdr: "resp-relay", wantText: "resp-ok",
			initCred:       model.AuthCredential{Type: model.AuthTypeBearer, Token: "sk-resp-v1"},
			initAuthHdr:    [2]string{"Authorization", "Bearer sk-resp-v1"},
			updCred:        model.AuthCredential{Type: model.AuthTypeAPIKey, Key: "resp-key-v2", Header: "X-Custom-Key"},
			updAuthHdr:     [2]string{"X-Custom-Key", "resp-key-v2"},
			absentAfterUpd: "Authorization",
			sseBody: "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"item_id\":\"m1\",\"output_index\":0,\"delta\":\"resp-ok\"}\n\n" +
				"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n",
		},
		{
			providerID: "anthropic", modelID: "claude-sonnet-4-5", wireAPI: model.WireAPIAnthropicMessages,
			wantPath: "/v1/messages", extraHdr: [2]string{"anthropic-version", model.DefaultAnthropicVersion},
			relayHdr: "ant-relay", wantText: "ant-ok",
			initCred:    model.AuthCredential{Type: model.AuthTypeAPIKey, Key: "sk-ant-v1"},
			initAuthHdr: [2]string{"x-api-key", "sk-ant-v1"},
			updCred:     model.AuthCredential{Type: model.AuthTypeAPIKey, Key: "sk-ant-v2"},
			updAuthHdr:  [2]string{"x-api-key", "sk-ant-v2"},
			sseBody: "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":4,\"output_tokens\":1}}}\n\n" +
				"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
				"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"ant-ok\"}}\n\n" +
				"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
				"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\n" +
				"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
		},
		{
			providerID: "google", modelID: "gemini-2.5-pro", wireAPI: model.WireAPIGoogleGemini,
			baseSuffix: "/v1beta", wantPath: "/v1beta/models/gemini-2.5-pro:streamGenerateContent",
			wantQuery: "alt=sse", relayHdr: "gem-relay", wantText: "gem-ok",
			initCred:    model.AuthCredential{Type: model.AuthTypeAPIKey, Key: "gem-key-v1"},
			initAuthHdr: [2]string{"x-goog-api-key", "gem-key-v1"},
			updCred:     model.AuthCredential{Type: model.AuthTypeAPIKey, Key: "gem-key-v2"},
			updAuthHdr:  [2]string{"x-goog-api-key", "gem-key-v2"},
			sseBody:     "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"gem-ok\"}]},\"finishReason\":\"STOP\"}]}\n\n",
		},
	}

	reg, auth := openTempStores(t)
	servers := make(map[string]*wireMockServer, len(cases))
	for _, tc := range cases {
		mock := startWireMockServer(t, http.StatusTooManyRequests, tc.sseBody)
		servers[tc.providerID] = mock
		provCfg := testkit.ProviderCfg(tc.providerID, tc.wireAPI, mock.srv.URL+tc.baseSuffix, testkit.ModelCfg(tc.modelID))
		provCfg.Compat = &model.CompatConfig{Headers: map[string]string{"X-Relay": tc.relayHdr}}
		mustUpsertProvider(t, reg, tc.providerID, provCfg)
		mustSetCred(t, auth, tc.providerID, tc.initCred)
	}

	rt := &taggingRoundTripper{base: http.DefaultTransport}
	httpClient := &http.Client{Transport: rt}
	router := mustNewRouter(t, core.ProviderRouterConfig{
		Models:       reg,
		Auth:         auth,
		StreamConfig: model.StreamClientConfig{HTTPClient: httpClient, ResponseHeaderTimeout: 2 * time.Second, IdleTimeout: 2 * time.Second},
		RetryOptions: []model.RetryOption{model.WithMaxRetries(2), model.WithRetryBaseDelay(time.Millisecond), model.WithRetryJitterFactor(0)},
		ModelSpecs: map[string]model.ModelSpec{
			"openai-chat/gpt-4o":       {ContextWindow: 999}, // Models must take precedence over ModelSpecs.
			"openai-chat/preview-chat": {ContextWindow: 128000, Compat: &model.CompatConfig{Headers: map[string]string{"X-Model": "preview"}}},
		},
	})
	httpClient.Transport = nil // Must not affect router (shallow-copied HTTPClient).

	for _, tc := range cases {
		t.Run(string(tc.wireAPI), func(t *testing.T) {
			ref := model.FormatModelRef(tc.providerID, tc.modelID)
			spec, prov, err := router.Resolve(ref)
			if err != nil {
				t.Fatalf("Resolve(%q): %v", ref, err)
			}
			if spec.Provider != tc.providerID || spec.Model != tc.modelID || spec.WireAPI != tc.wireAPI || prov.Name() != tc.providerID || spec.ContextWindow == 999 {
				t.Fatalf("resolved = (%+v, name=%q), want %s/%s (%s) from Models", spec, prov.Name(), tc.providerID, tc.modelID, tc.wireAPI)
			}

			// Strip BaseURL/Compat on GenerateRequest.Model to prove adapter-level wiring from ProviderRouter.
			strippedSpec := model.ModelSpec{Provider: spec.Provider, Model: spec.Model, WireAPI: spec.WireAPI}
			if got := streamText(t, prov, strippedSpec); got != tc.wantText {
				t.Fatalf("first stream text = %q, want %q", got, tc.wantText)
			}
			mock := servers[tc.providerID]
			calls := mock.snapshot()
			if len(calls) != 2 {
				t.Fatalf("expected 2 attempts (429 retry + success), got %d", len(calls))
			}
			for i, c := range calls {
				if c.method != http.MethodPost || c.path != tc.wantPath || c.query != tc.wantQuery {
					t.Fatalf("attempt %d -> %s %s?%s, want POST %s?%s", i+1, c.method, c.path, c.query, tc.wantPath, tc.wantQuery)
				}
				if got := c.headers.Get(tc.initAuthHdr[0]); got != tc.initAuthHdr[1] {
					t.Fatalf("attempt %d %s = %q, want %q", i+1, tc.initAuthHdr[0], got, tc.initAuthHdr[1])
				}
				if c.headers.Get("X-Relay") != tc.relayHdr || c.headers.Get("X-Stream-Client") != "custom-rt" {
					t.Fatalf("attempt %d headers X-Relay=%q X-Stream-Client=%q", i+1, c.headers.Get("X-Relay"), c.headers.Get("X-Stream-Client"))
				}
				if tc.extraHdr[0] != "" && c.headers.Get(tc.extraHdr[0]) != tc.extraHdr[1] {
					t.Fatalf("attempt %d %s = %q, want %q", i+1, tc.extraHdr[0], c.headers.Get(tc.extraHdr[0]), tc.extraHdr[1])
				}
			}

			// Hot-update credential via AuthStore.SetCredential without rebuilding ProviderRouter.
			mustSetCred(t, auth, tc.providerID, tc.updCred)
			if got := streamText(t, prov, strippedSpec); got != tc.wantText {
				t.Fatalf("reused provider post-hot-update text = %q, want %q", got, tc.wantText)
			}
			spec2, prov2, err := router.Resolve(ref)
			if err != nil {
				t.Fatalf("second Resolve(%q): %v", ref, err)
			}
			if got := streamText(t, prov2, spec2); got != tc.wantText {
				t.Fatalf("re-resolved post-hot-update text = %q, want %q", got, tc.wantText)
			}
			calls = mock.snapshot()
			if len(calls) != 4 {
				t.Fatalf("expected 4 total calls, got %d", len(calls))
			}
			for _, idx := range [2]int{2, 3} {
				if got := calls[idx].headers.Get(tc.updAuthHdr[0]); got != tc.updAuthHdr[1] {
					t.Fatalf("call %d %s = %q, want hot-updated %q", idx+1, tc.updAuthHdr[0], got, tc.updAuthHdr[1])
				}
				if tc.absentAfterUpd != "" && calls[idx].headers.Get(tc.absentAfterUpd) != "" {
					t.Fatalf("call %d unexpectedly retained stale header %s=%q", idx+1, tc.absentAfterUpd, calls[idx].headers.Get(tc.absentAfterUpd))
				}
			}
		})
	}

	// Verify partial ModelSpecs merges provider WireAPI/BaseURL/Compat without dropping provider headers.
	previewSpec, previewProv, err := router.Resolve("openai-chat/preview-chat")
	if err != nil {
		t.Fatalf("Resolve(openai-chat/preview-chat): %v", err)
	}
	if previewSpec.WireAPI != model.WireAPIOpenAICompletions || previewSpec.Compat == nil ||
		previewSpec.Compat.Headers["X-Relay"] != "chat-relay" || previewSpec.Compat.Headers["X-Model"] != "preview" {
		t.Fatalf("unexpected merged spec: %+v", previewSpec)
	}
	if got := streamText(t, previewProv, previewSpec); got != "chat-ok" {
		t.Fatalf("preview stream text = %q, want chat-ok", got)
	}
	if rt.count.Load() != 17 {
		t.Fatalf("custom StreamConfig RoundTripper observed %d requests, want 17", rt.count.Load())
	}
}

func TestProviderRouterOverridesAndPriority(t *testing.T) {
	t.Parallel()

	t.Run("priority_provider_over_wire_over_wildcard_without_retry_or_auth", func(t *testing.T) {
		t.Parallel()
		reg, _ := openTempStores(t)
		mustUpsertProvider(t, reg, "openai", testkit.ProviderCfg("openai", model.WireAPIOpenAICompletions, "https://example.invalid/v1", testkit.ModelCfg("gpt-4o")))
		mustUpsertProvider(t, reg, "deepseek", testkit.ProviderCfg("deepseek", model.WireAPIOpenAICompletions, "https://example.invalid/v1",
			testkit.ModelCfg("deepseek-chat"),
			testkit.ModelCfg("claude-bridge", func(m *model.ModelConfig) { m.WireAPI = model.WireAPIAnthropicMessages }),
		))
		mustUpsertProvider(t, reg, "google", testkit.ProviderCfg("google", model.WireAPIGoogleGemini, "https://example.invalid/v1beta", testkit.ModelCfg("gemini-2.5-pro")))

		byProvider := model.NewReplayProvider([]model.ReplayTurn{
			{Err: &model.ProviderError{Kind: model.ProviderErrorRateLimited, Retryable: true, Message: "injected 429"}},
			{Events: []model.StreamEvent{{Type: model.StreamEventTextDelta, Delta: "no-retry"}, {Type: model.StreamEventDone, StopReason: model.StopReasonStop}}},
		}, model.WithReplayName("override-provider"))
		byOpenAIWire := newTextReplay("override-openai-wire", "wire-hit")
		byAnthropicWire := newTextReplay("override-anthropic-wire", "ant-wire-hit")
		byWildcard := newTextReplay("override-wildcard", "wildcard-hit")

		// Auth is nil: matched overrides must bypass AuthStore and RetryProvider.
		router := mustNewRouter(t, core.ProviderRouterConfig{
			Models:       reg,
			RetryOptions: []model.RetryOption{model.WithMaxRetries(3), model.WithRetryBaseDelay(time.Millisecond)},
			Overrides: map[string]model.Provider{
				"openai": byProvider, string(model.WireAPIOpenAICompletions): byOpenAIWire,
				string(model.WireAPIAnthropicMessages): byAnthropicWire, core.ProviderOverrideWildcard: byWildcard,
			},
		})
		for _, tc := range []struct {
			ref      string
			wantProv model.Provider
		}{
			{"openai/gpt-4o", byProvider},
			{"deepseek/deepseek-chat", byOpenAIWire},
			{"deepseek/claude-bridge", byAnthropicWire}, // Per-model WireAPI overrides provider WireAPI.
			{"google/gemini-2.5-pro", byWildcard},
		} {
			spec, prov, err := router.Resolve(tc.ref)
			if err != nil {
				t.Fatalf("Resolve(%q): %v", tc.ref, err)
			}
			if prov != tc.wantProv {
				t.Fatalf("Resolve(%q) = %q, want %q", tc.ref, prov.Name(), tc.wantProv.Name())
			}
			if tc.wantProv == byProvider {
				_, streamErr := prov.Stream(context.Background(), &model.GenerateRequest{Model: spec, Messages: []model.Message{testkit.UserText("hi")}})
				if !errors.Is(streamErr, model.ErrProviderRateLimited) || len(byProvider.Calls()) != 1 {
					t.Fatalf("override retry check failed: err=%v calls=%d", streamErr, len(byProvider.Calls()))
				}
			}
		}
	})

	t.Run("pure_override_replay_without_registry_or_auth", func(t *testing.T) {
		t.Parallel()
		replay := newTextReplay("offline-replay", "zero-cost-reply")
		router := mustNewRouter(t, core.ProviderRouterConfig{
			DefaultModel: "replay/demo",
			Overrides:    map[string]model.Provider{core.ProviderOverrideWildcard: replay},
			ModelSpecs: map[string]model.ModelSpec{
				"custom/meta-model":                    {ContextWindow: 64000, SupportsTools: true},
				"bare-spec":                            {ContextWindow: 32000},
				"openrouter/anthropic/claude-sonnet-4": {ContextWindow: 200000},
			},
		})
		for _, tc := range []struct {
			ref, wantProv, wantModel string
			wantCtx                  int
		}{
			{"", "replay", "demo", model.DefaultContextWindow},
			{"standalone-model", "offline-replay", "standalone-model", model.DefaultContextWindow},
			{"bare-spec", "offline-replay", "bare-spec", 32000},
			{"custom/meta-model", "custom", "meta-model", 64000},
			{"meta-model", "custom", "meta-model", 64000},
			{"tenant/bare-spec", "tenant", "bare-spec", 32000},
			{"anthropic/claude-sonnet-4", "openrouter", "anthropic/claude-sonnet-4", 200000},
		} {
			spec, prov, err := router.Resolve(tc.ref)
			if err != nil {
				t.Fatalf("Resolve(%q): %v", tc.ref, err)
			}
			if prov != replay || spec.Provider != tc.wantProv || spec.Model != tc.wantModel || spec.ContextWindow != tc.wantCtx {
				t.Fatalf("Resolve(%q) = (%+v, %q), want (%s/%s ctx=%d)", tc.ref, spec, prov.Name(), tc.wantProv, tc.wantModel, tc.wantCtx)
			}
			if got := streamText(t, prov, spec); got != "zero-cost-reply" {
				t.Fatalf("Resolve(%q) text = %q, want zero-cost-reply", tc.ref, got)
			}
		}
	})
}

func TestProviderRouterFallbackErrorsAndConfigValidation(t *testing.T) {
	t.Parallel()

	t.Run("empty_ref_fallback_precedence", func(t *testing.T) {
		t.Parallel()
		replay := newTextReplay("replay", "ok")
		cases := []struct {
			name, defaultModel, wantRef string
			models                      map[string][]string
			favorites                   []string
			nilReg                      bool
			wantErr                     error
		}{
			{
				name: "default_beats_favorites", defaultModel: "openai/gpt-4o", wantRef: "openai/gpt-4o",
				models: map[string][]string{"openai": {"gpt-4o"}, "anthropic": {"claude-sonnet-4-5"}}, favorites: []string{"anthropic/claude-sonnet-4-5"},
			},
			{
				name: "first_valid_favorite", wantRef: "openai/gpt-4o",
				models: map[string][]string{"openai": {"gpt-4o"}, "anthropic": {"claude-sonnet-4-5"}}, favorites: []string{"deleted/stale", "openai/gpt-4o", "anthropic/claude-sonnet-4-5"},
			},
			{name: "unique_model_without_favorites", wantRef: "solo/only-model", models: map[string][]string{"empty-prov": {}, "solo": {"only-model"}}},
			{name: "multiple_models_no_favorites", models: map[string][]string{"openai": {"gpt-4o", "gpt-5"}}, wantErr: core.ErrModelRequired},
			{name: "empty_registry", models: map[string][]string{}, wantErr: core.ErrModelRequired},
			{name: "nil_registry_no_default", nilReg: true, wantErr: core.ErrModelRequired},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				var reg *model.ModelRegistry
				if !tc.nilReg {
					reg, _ = openTempStores(t)
					for provID, ids := range tc.models {
						cfgs := make([]model.ModelConfig, 0, len(ids))
						for _, id := range ids {
							cfgs = append(cfgs, testkit.ModelCfg(id))
						}
						mustUpsertProvider(t, reg, provID, testkit.ProviderCfg(provID, model.WireAPIOpenAICompletions, "https://example.invalid/v1", cfgs...))
					}
					if len(tc.favorites) > 0 {
						if err := reg.SetFavorites(tc.favorites); err != nil {
							t.Fatalf("SetFavorites: %v", err)
						}
					}
				}
				router := mustNewRouter(t, core.ProviderRouterConfig{
					Models: reg, DefaultModel: tc.defaultModel, Overrides: map[string]model.Provider{core.ProviderOverrideWildcard: replay},
				})
				spec, _, err := router.Resolve("   ")
				if tc.wantErr != nil {
					if !errors.Is(err, tc.wantErr) {
						t.Fatalf("err = %v, want %v", err, tc.wantErr)
					}
					return
				}
				if err != nil {
					t.Fatalf("Resolve(\"\"): %v", err)
				}
				if got := model.FormatModelRef(spec.Provider, spec.Model); got != tc.wantRef {
					t.Fatalf("got %q, want %q", got, tc.wantRef)
				}
			})
		}
	})

	t.Run("error_boundaries", func(t *testing.T) {
		t.Parallel()
		reg, auth := openTempStores(t)
		mustUpsertProvider(t, reg, "p1", testkit.ProviderCfg("p1", model.WireAPIOpenAICompletions, "https://example.invalid/v1", testkit.ModelCfg("shared")))
		mustUpsertProvider(t, reg, "p2", testkit.ProviderCfg("p2", model.WireAPIOpenAICompletions, "https://example.invalid/v1", testkit.ModelCfg("shared")))
		wc := map[string]model.Provider{core.ProviderOverrideWildcard: newTextReplay("r", "ok")}

		for _, tc := range []struct {
			name    string
			router  *core.ProviderRouter
			ref     string
			wantErr error
		}{
			{"nil_router", nil, "p1/shared", core.ErrInvalidProviderRouterConfig},
			{"unsupported_wire_api", mustNewRouter(t, core.ProviderRouterConfig{Auth: auth, ModelSpecs: map[string]model.ModelSpec{"c/bad": {WireAPI: "legacy-grpc"}}}), "c/bad", core.ErrUnsupportedWireAPI},
			{"empty_wire_api", mustNewRouter(t, core.ProviderRouterConfig{Auth: auth, ModelSpecs: map[string]model.ModelSpec{"c/none": {}}}), "c/none", core.ErrUnsupportedWireAPI},
			{"missing_auth_store", mustNewRouter(t, core.ProviderRouterConfig{Models: reg}), "p1/shared", core.ErrAuthStoreRequired},
			{"missing_auth_cred", mustNewRouter(t, core.ProviderRouterConfig{Models: reg, Auth: auth}), "p1/shared", model.ErrAuthNotFound},
			{"empty_provider_spec", mustNewRouter(t, core.ProviderRouterConfig{Auth: auth, ModelSpecs: map[string]model.ModelSpec{"orphan": {WireAPI: model.WireAPIOpenAICompletions}}}), "orphan", model.ErrProviderNotFound},
			{"ambiguous_registry", mustNewRouter(t, core.ProviderRouterConfig{Models: reg, Auth: auth}), "shared", model.ErrAmbiguousModel},
			{"ambiguous_model_specs", mustNewRouter(t, core.ProviderRouterConfig{ModelSpecs: map[string]model.ModelSpec{"a/dup": {}, "b/dup": {}}, Overrides: wc}), "dup", model.ErrAmbiguousModel},
			{"unknown_model", mustNewRouter(t, core.ProviderRouterConfig{Models: reg, Auth: auth}), "p1/missing", model.ErrModelNotFound},
			{"malformed_ref_with_wildcard", mustNewRouter(t, core.ProviderRouterConfig{Overrides: wc}), "openai/", model.ErrModelNotFound},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				if _, _, err := tc.router.Resolve(tc.ref); !errors.Is(err, tc.wantErr) {
					t.Fatalf("Resolve(%q) err = %v, want %v", tc.ref, err, tc.wantErr)
				}
			})
		}
	})

	t.Run("config_validation_and_defensive_copy", func(t *testing.T) {
		t.Parallel()
		var typedNilReplay *model.ReplayProvider
		for i, cfg := range []core.ProviderRouterConfig{
			{Overrides: map[string]model.Provider{"": newTextReplay("r", "ok")}},
			{Overrides: map[string]model.Provider{" openai ": newTextReplay("r", "ok")}},
			{Overrides: map[string]model.Provider{"openai/gpt-4o": newTextReplay("r", "ok")}},
			{Overrides: map[string]model.Provider{"bad key": newTextReplay("r", "ok")}},
			{Overrides: map[string]model.Provider{"openai": nil}},
			{Overrides: map[string]model.Provider{"*": typedNilReplay}},
			{ModelSpecs: map[string]model.ModelSpec{"": {}}},
			{ModelSpecs: map[string]model.ModelSpec{"openai/": {}}},
			{ModelSpecs: map[string]model.ModelSpec{"/gpt-5": {}}},
		} {
			if _, err := core.NewProviderRouter(cfg); !errors.Is(err, core.ErrInvalidProviderRouterConfig) {
				t.Fatalf("invalid[%d] err = %v, want ErrInvalidProviderRouterConfig", i, err)
			}
		}

		var wireAttempts atomic.Int64
		always429 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			wireAttempts.Add(1)
			http.Error(w, `{"error":"rate limited"}`, http.StatusTooManyRequests)
		}))
		t.Cleanup(always429.Close)
		_, auth := openTempStores(t)
		mustSetCred(t, auth, "wire", model.AuthCredential{Type: model.AuthTypeBearer, Token: "sk-copy"})

		replay := newTextReplay("orig", "ok")
		overrides := map[string]model.Provider{"custom": replay}
		specs := map[string]model.ModelSpec{
			"custom/m1": {Compat: &model.CompatConfig{Headers: map[string]string{"X-Tag": "v1"}}},
			"wire/m2":   {WireAPI: model.WireAPIOpenAICompletions, BaseURL: always429.URL + "/v1"},
		}
		retryOpts := []model.RetryOption{model.WithMaxRetries(1), nil, model.WithRetryBaseDelay(time.Millisecond), model.WithRetryJitterFactor(0)}
		router := mustNewRouter(t, core.ProviderRouterConfig{Auth: auth, Overrides: overrides, ModelSpecs: specs, RetryOptions: retryOpts})

		overrides["custom"] = newTextReplay("mutated", "bad")
		delete(overrides, "custom")
		specs["custom/m1"].Compat.Headers["X-Tag"] = "corrupted"
		retryOpts[0] = model.WithMaxRetries(0)

		spec1, prov1, err := router.Resolve("custom/m1")
		if err != nil || prov1 != replay || spec1.Compat.Headers["X-Tag"] != "v1" {
			t.Fatalf("caller mutation leaked: err=%v prov=%v header=%v", err, prov1, spec1.Compat)
		}
		spec1.Compat.Headers["X-Tag"] = "caller-mutated"
		if spec2, _, err := router.Resolve("custom/m1"); err != nil || spec2.Compat.Headers["X-Tag"] != "v1" {
			t.Fatalf("returned spec mutation leaked: err=%v header=%v", err, spec2.Compat)
		}

		wireSpec, wireProv, err := router.Resolve("wire/m2")
		if err != nil {
			t.Fatalf("Resolve(wire/m2): %v", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, streamErr := contract.CollectStream(ctx, wireProv, &model.GenerateRequest{
			Model: wireSpec, Messages: []model.Message{testkit.UserText("ping")},
		})
		if !errors.Is(streamErr, model.ErrProviderRateLimited) || wireAttempts.Load() != 2 {
			t.Fatalf("RetryOptions defensive copy check: err=%v attempts=%d, want ErrProviderRateLimited with 2 attempts", streamErr, wireAttempts.Load())
		}
	})
}

func TestProviderRouterConcurrentResolve(t *testing.T) {
	t.Parallel()

	reg, auth := openTempStores(t)
	mustUpsertProvider(t, reg, "openai", testkit.ProviderCfg("openai", model.WireAPIOpenAIResponses, "https://example.invalid/v1", testkit.ModelCfg("gpt-5")))
	mustUpsertProvider(t, reg, "anthropic", testkit.ProviderCfg("anthropic", model.WireAPIAnthropicMessages, "https://example.invalid", testkit.ModelCfg("claude-sonnet-4-5")))
	if err := reg.SetFavorites([]string{"openai/gpt-5"}); err != nil {
		t.Fatalf("SetFavorites: %v", err)
	}
	mustSetCred(t, auth, "openai", model.AuthCredential{Type: model.AuthTypeBearer, Token: "sk-race-0"})

	router := mustNewRouter(t, core.ProviderRouterConfig{
		Models: reg, Auth: auth, Overrides: map[string]model.Provider{"anthropic": newTextReplay("anthropic-replay", "ok")},
	})

	const workers, iters = 16, 30
	errCh := make(chan error, workers*iters+1)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := range iters {
			if err := auth.SetCredential("openai", model.AuthCredential{Type: model.AuthTypeBearer, Token: "sk-race-" + string(rune('a'+(i%26)))}); err != nil {
				errCh <- err
				return
			}
			fav := "openai/gpt-5"
			if i%2 == 1 {
				fav = "anthropic/claude-sonnet-4-5"
			}
			if err := reg.SetFavorites([]string{fav}); err != nil {
				errCh <- err
				return
			}
		}
	}()

	refs := [3]string{"", "openai/gpt-5", "anthropic/claude-sonnet-4-5"}
	for w := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range iters {
				spec, prov, err := router.Resolve(refs[(id+i)%len(refs)])
				if err != nil {
					errCh <- err
					return
				}
				if spec.Model == "" || prov == nil {
					errCh <- errors.New("resolved empty spec or nil provider")
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent Resolve failed: %v", err)
	}
}
