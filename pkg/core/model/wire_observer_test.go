package model_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wax0629/eri/pkg/core/model"
)

type staticTestAuth struct {
	authType string
	applyFn  func(req *http.Request)
}

func (a staticTestAuth) Type() string { return a.authType }
func (a staticTestAuth) Apply(_ context.Context, req *http.Request) error {
	if a.applyFn != nil {
		a.applyFn(req)
	}
	return nil
}
func (a staticTestAuth) Refresh(context.Context) error { return nil }

func drainStreamEvents(t *testing.T, ch <-chan model.StreamEvent) []model.StreamEvent {
	t.Helper()
	var out []model.StreamEvent
	for ev := range ch {
		out = append(out, ev)
	}
	return out
}

func assertNoSecretLeak(t *testing.T, ev model.WireRequestEvent, secrets ...string) {
	t.Helper()
	serialized, err := json.Marshal(ev)
	if err != nil {
		t.Fatalf("marshal WireRequestEvent: %v", err)
	}
	raw := string(serialized)
	for _, secret := range secrets {
		if secret != "" && strings.Contains(raw, secret) {
			t.Fatalf("plaintext secret %q leaked into WireRequestEvent: %s", secret, raw)
		}
	}
}

func TestWireObserver_FourWireProtocolsAndRedaction(t *testing.T) {
	t.Parallel()

	const (
		anthropicSecret = "sk-ant-secret-1234567890"
		openaiSecret    = "sk-openai-secret-9876543210"
		customHeaderVal = "opaque-vendor-cred-never-leak"
		geminiSecret    = "AIzaSySecretKeyForGeminiTest12345"
		cookieSecret    = "session=super-secret-cookie-value"
		metaSecret      = "sk-meta-secret-1122334455"
	)

	cases := []struct {
		name             string
		wireAPI          model.WireAPI
		modelID          string
		purpose          model.UsagePurpose
		sseBody          string
		buildProvider    func(serverURL string) model.Provider
		compatHeaders    map[string]string
		wantRedactedHdrs []string
		wantQueryRed     string
		secrets          []string
	}{
		{
			name:    "anthropic_messages",
			wireAPI: model.WireAPIAnthropicMessages,
			modelID: "claude-sonnet-4-5",
			purpose: model.UsagePurposeMain,
			sseBody: "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":10}}}\n\n" +
				"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
				"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"ok\"}}\n\n" +
				"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\n" +
				"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
			buildProvider: func(serverURL string) model.Provider {
				return model.NewAnthropicMessagesProvider(
					model.WithAnthropicName("anthropic-test"),
					model.WithAnthropicBaseURL(serverURL),
					model.WithAnthropicAuth(staticTestAuth{
						authType: "api_key",
						applyFn: func(r *http.Request) {
							r.Header.Set("x-api-key", anthropicSecret)
						},
					}),
				)
			},
			compatHeaders:    map[string]string{"Cookie": cookieSecret, "X-Trace-Safe": "trace-42"},
			wantRedactedHdrs: []string{"X-Api-Key", "Cookie"},
			secrets:          []string{anthropicSecret, cookieSecret, metaSecret},
		},
		{
			name:    "openai_completions",
			wireAPI: model.WireAPIOpenAICompletions,
			modelID: "gpt-4o",
			purpose: model.UsagePurposeCompaction,
			sseBody: "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"summary\"},\"finish_reason\":\"stop\"}]}\n\n" +
				"data: [DONE]\n\n",
			buildProvider: func(serverURL string) model.Provider {
				return model.NewOpenAICompletionsProvider(model.OpenAICompletionsConfig{
					Name:    "openai-comp-test",
					BaseURL: serverURL,
					Auth: staticTestAuth{
						authType: "bearer",
						applyFn: func(r *http.Request) {
							r.Header.Set("Authorization", "Bearer "+openaiSecret)
						},
					},
				})
			},
			compatHeaders:    map[string]string{"X-Trace-Safe": "trace-42"},
			wantRedactedHdrs: []string{"Authorization"},
			secrets:          []string{openaiSecret, metaSecret},
		},
		{
			name:    "openai_responses_with_custom_auth_header_and_query",
			wireAPI: model.WireAPIOpenAIResponses,
			modelID: "gpt-5",
			purpose: model.UsagePurposeMain,
			sseBody: "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"delta\":\"hello\"}\n\n" +
				"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"usage\":{\"input_tokens\":10,\"output_tokens\":3}}}\n\n",
			buildProvider: func(serverURL string) model.Provider {
				return model.NewOpenAIResponsesProvider(
					model.WithOpenAIResponsesName("openai-resp-test"),
					model.WithOpenAIResponsesBaseURL(serverURL),
					model.WithOpenAIResponsesAuth(staticTestAuth{
						authType: "custom",
						applyFn: func(r *http.Request) {
							r.Header.Set("Authorization", "Bearer "+openaiSecret)
							// Unconventional header name without "auth"/"key"/"token" keywords.
							r.Header.Set("X-Vendor-Slot", customHeaderVal)
							q := r.URL.Query()
							q.Set("api_key", geminiSecret)
							r.URL.RawQuery = q.Encode()
						},
					}),
				)
			},
			compatHeaders:    map[string]string{"X-Trace-Safe": "trace-42"},
			wantRedactedHdrs: []string{"Authorization", "X-Vendor-Slot"},
			wantQueryRed:     "api_key",
			secrets:          []string{openaiSecret, customHeaderVal, geminiSecret, metaSecret},
		},
		{
			name:    "google_gemini_with_header_and_query_key",
			wireAPI: model.WireAPIGoogleGemini,
			modelID: "gemini-2.5-pro",
			purpose: model.UsagePurposeMain,
			sseBody: "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"hi\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":8,\"candidatesTokenCount\":2}}\n\n",
			buildProvider: func(serverURL string) model.Provider {
				return model.NewGeminiProvider(
					model.WithGeminiName("gemini-test"),
					model.WithGeminiBaseURL(serverURL),
					model.WithGeminiAuth(staticTestAuth{
						authType: "api_key",
						applyFn: func(r *http.Request) {
							r.Header.Set("x-goog-api-key", geminiSecret)
							q := r.URL.Query()
							q.Set("key", geminiSecret)
							r.URL.RawQuery = q.Encode()
						},
					}),
				)
			},
			compatHeaders:    map[string]string{"X-Trace-Safe": "trace-42"},
			wantRedactedHdrs: []string{"X-Goog-Api-Key"},
			wantQueryRed:     "key",
			secrets:          []string{geminiSecret, metaSecret},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var serverBody []byte
			var serverMethod string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				serverMethod = r.Method
				serverBody, _ = io.ReadAll(r.Body)
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(tc.sseBody))
			}))
			defer srv.Close()

			var mu sync.Mutex
			var observed []model.WireRequestEvent
			ctx := model.WithWireObserver(context.Background(), model.WireObserverFunc(func(_ context.Context, ev model.WireRequestEvent) {
				mu.Lock()
				observed = append(observed, ev)
				mu.Unlock()
			}))

			prov := tc.buildProvider(srv.URL)
			ch, err := prov.Stream(ctx, &model.GenerateRequest{
				Model: model.ModelSpec{
					Provider: prov.Name(),
					Model:    tc.modelID,
					WireAPI:  tc.wireAPI,
					Compat:   &model.CompatConfig{Headers: tc.compatHeaders},
				},
				System: "Static system prompt",
				Messages: []model.Message{
					{Role: model.RoleUser, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "ping"}}},
				},
				Metadata: map[string]string{
					model.MetadataKeyPurpose:   string(tc.purpose),
					model.MetadataKeySessionID: "sess_1",
					model.MetadataKeyRunID:     "run_1",
					model.MetadataKeyStepNo:    "2",
					"api_key":                  metaSecret,
				},
			})
			if err != nil {
				t.Fatalf("Stream() err = %v", err)
			}
			_ = drainStreamEvents(t, ch)

			mu.Lock()
			defer mu.Unlock()
			if len(observed) != 1 {
				t.Fatalf("observed %d wire events, want 1", len(observed))
			}
			ev := observed[0]

			if ev.Provider != prov.Name() || ev.WireAPI != tc.wireAPI || ev.Model != tc.modelID {
				t.Fatalf("identity mismatch: got (%q, %q, %q), want (%q, %q, %q)",
					ev.Provider, ev.WireAPI, ev.Model, prov.Name(), tc.wireAPI, tc.modelID)
			}
			if ev.Purpose != tc.purpose || ev.Attempt != 1 || ev.Method != serverMethod {
				t.Fatalf("purpose/attempt/method = (%q, %d, %q), want (%q, 1, %q)",
					ev.Purpose, ev.Attempt, ev.Method, tc.purpose, serverMethod)
			}
			if !bytes.Equal(ev.Body, serverBody) {
				t.Fatalf("WireRequestEvent.Body does not match upstream HTTP body byte-for-byte:\n got: %s\nwant: %s",
					string(ev.Body), string(serverBody))
			}
			if ev.Headers["X-Trace-Safe"] != "trace-42" {
				t.Fatalf("non-sensitive header lost: %+v", ev.Headers)
			}
			for _, hdr := range tc.wantRedactedHdrs {
				if ev.Headers[hdr] != "[REDACTED]" {
					t.Fatalf("header %q = %q, want [REDACTED]", hdr, ev.Headers[hdr])
				}
				if !slices.Contains(ev.Redactions, "header:"+hdr) {
					t.Fatalf("Redactions %v missing %q", ev.Redactions, "header:"+hdr)
				}
			}
			if tc.wantQueryRed != "" {
				if !strings.Contains(ev.URL, tc.wantQueryRed+"=REDACTED") {
					t.Fatalf("URL %q did not redact query key %q", ev.URL, tc.wantQueryRed)
				}
				if !slices.Contains(ev.Redactions, "query:"+tc.wantQueryRed) {
					t.Fatalf("Redactions %v missing query:%s", ev.Redactions, tc.wantQueryRed)
				}
			}
			if ev.Metadata["api_key"] != "[REDACTED]" || ev.Metadata[model.MetadataKeySessionID] != "sess_1" {
				t.Fatalf("unexpected sanitized metadata: %+v", ev.Metadata)
			}
			assertNoSecretLeak(t, ev, tc.secrets...)
		})
	}
}

func TestWireObserver_RetriesCompactionAndChaining(t *testing.T) {
	t.Parallel()

	const bearerSecret = "sk-retry-secret-99999999"
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := calls.Add(1)
		if n == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"rate limited"}}`))
			return
		}
		if n == 2 {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"message":"upstream 500"}}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
	}))
	defer srv.Close()

	base := model.NewOpenAICompletionsProvider(model.OpenAICompletionsConfig{
		Name:    "openai-retry",
		BaseURL: srv.URL,
		Auth: staticTestAuth{
			authType: "bearer",
			applyFn: func(r *http.Request) {
				r.Header.Set("Authorization", "Bearer "+bearerSecret)
			},
		},
	})
	retried := model.NewRetryProvider(
		base,
		model.WithMaxRetries(3),
		model.WithRetryBaseDelay(1*time.Millisecond),
		model.WithRetryJitterFactor(0),
	)

	var mu sync.Mutex
	var obs1Events, obs2Events []model.WireRequestEvent
	ctx := model.WithWireObserver(context.Background(), model.WireObserverFunc(func(_ context.Context, ev model.WireRequestEvent) {
		// Mutate event to prove chained observers receive isolated deep copies.
		ev.Headers["Authorization"] = "MUTATED_BY_OBS1"
		if len(ev.Body) > 0 {
			ev.Body[0] = 'X'
		}
		mu.Lock()
		obs1Events = append(obs1Events, ev)
		mu.Unlock()
	}))
	ctx = model.WithWireObserver(ctx, model.WireObserverFunc(func(_ context.Context, ev model.WireRequestEvent) {
		mu.Lock()
		obs2Events = append(obs2Events, ev)
		mu.Unlock()
	}))

	ch, err := retried.Stream(ctx, &model.GenerateRequest{
		Model: model.ModelSpec{
			Provider: "openai-retry",
			Model:    "gpt-4o",
			WireAPI:  model.WireAPIOpenAICompletions,
		},
		Messages: []model.Message{
			{Role: model.RoleUser, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "compact me"}}},
		},
		Metadata: map[string]string{model.MetadataKeyPurpose: string(model.UsagePurposeCompaction)},
	})
	if err != nil {
		t.Fatalf("retried.Stream err = %v", err)
	}
	_ = drainStreamEvents(t, ch)

	mu.Lock()
	defer mu.Unlock()
	if len(obs1Events) != 3 || len(obs2Events) != 3 {
		t.Fatalf("observed counts = (%d, %d), want (3, 3)", len(obs1Events), len(obs2Events))
	}
	for i := range 3 {
		wantAttempt := i + 1
		ev2 := obs2Events[i]
		if ev2.Attempt != wantAttempt || ev2.Purpose != model.UsagePurposeCompaction {
			t.Fatalf("obs2[%d] attempt/purpose = (%d, %q), want (%d, compaction)", i, ev2.Attempt, ev2.Purpose, wantAttempt)
		}
		if ev2.Headers["Authorization"] != "[REDACTED]" {
			t.Fatalf("obs2[%d] header corrupted by obs1 mutation: %q", i, ev2.Headers["Authorization"])
		}
		if len(ev2.Body) == 0 || ev2.Body[0] != '{' {
			t.Fatalf("obs2[%d] body corrupted by obs1 mutation: %q", i, string(ev2.Body))
		}
		assertNoSecretLeak(t, ev2, bearerSecret)
	}
}

func TestWireObserver_ReplayProviderAndRedaction(t *testing.T) {
	t.Parallel()

	const (
		urlKeySecret    = "AIzaSyReplaySecret12345678901234"
		headerKeySecret = "sk-replay-secret-1234567890"
		userPassSecret  = "alice:topsecretpw"
	)

	replay := model.NewReplayProvider([]model.ReplayTurn{
		{
			Err: &model.ProviderError{
				Kind:      model.ProviderErrorRateLimited,
				Provider:  "replay-test",
				Retryable: true,
				Message:   "transient 429",
			},
		},
		{
			Events: []model.StreamEvent{
				{Type: model.StreamEventTextDelta, Delta: "ok"},
				{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
			},
		},
	}, model.WithReplayName("replay-test"))

	retried := model.NewRetryProvider(
		replay,
		model.WithMaxRetries(2),
		model.WithRetryBaseDelay(1*time.Millisecond),
		model.WithRetryJitterFactor(0),
	)

	var events []model.WireRequestEvent
	ctx := model.WithWireObserver(context.Background(), model.WireObserverFunc(func(_ context.Context, ev model.WireRequestEvent) {
		events = append(events, ev)
	}))

	ch, err := retried.Stream(ctx, &model.GenerateRequest{
		Model: model.ModelSpec{
			Provider: "replay-test",
			Model:    "claude-sonnet-4-5",
			WireAPI:  model.WireAPIAnthropicMessages,
			BaseURL:  fmt.Sprintf("https://%s@api.example.com/v1/messages?key=%s&alt=sse", userPassSecret, urlKeySecret),
			Compat: &model.CompatConfig{
				Headers: map[string]string{
					"Authorization": "Bearer " + headerKeySecret,
					"X-Safe-Header": "visible",
				},
			},
		},
		System: "System L1",
		Messages: []model.Message{
			{Role: model.RoleUser, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "hello replay"}}},
		},
		Metadata: map[string]string{
			model.MetadataKeyPurpose: string(model.UsagePurposeMain),
			"access_token":           headerKeySecret,
		},
	})
	if err != nil {
		t.Fatalf("retried replay Stream err = %v", err)
	}
	_ = drainStreamEvents(t, ch)

	if len(events) != 2 {
		t.Fatalf("expected 2 wire events across retry attempts, got %d", len(events))
	}
	for i, ev := range events {
		if ev.Attempt != i+1 || ev.Provider != "replay-test" || ev.Model != "claude-sonnet-4-5" {
			t.Fatalf("event[%d] = %+v", i, ev)
		}
		if ev.Headers["Authorization"] != "[REDACTED]" || ev.Headers["X-Safe-Header"] != "visible" {
			t.Fatalf("event[%d] headers = %+v", i, ev.Headers)
		}
		if !strings.Contains(ev.URL, "key=REDACTED") || !strings.Contains(ev.URL, "alt=sse") {
			t.Fatalf("event[%d] URL = %q", i, ev.URL)
		}
		if !json.Valid(ev.Body) || !strings.Contains(string(ev.Body), "hello replay") {
			t.Fatalf("event[%d] body invalid or missing prompt: %s", i, string(ev.Body))
		}
		assertNoSecretLeak(t, ev, urlKeySecret, headerKeySecret, userPassSecret)
	}
}

func TestWireObserver_SameValueCustomAuthHeaderRedacted(t *testing.T) {
	t.Parallel()

	const (
		customHeader = "X-Vendor-Slot"
		plainSecret  = "vendor-slot-opaque-value-9988"
	)

	authStore, err := model.OpenAuthStore(filepath.Join(t.TempDir(), "auth.json"))
	if err != nil {
		t.Fatalf("OpenAuthStore: %v", err)
	}
	if err := authStore.SetCredential("anthropic-custom", model.AuthCredential{
		Type:   model.AuthTypeAPIKey,
		Key:    plainSecret,
		Header: customHeader,
	}); err != nil {
		t.Fatalf("SetCredential: %v", err)
	}
	authProv, err := authStore.AuthProvider("anthropic-custom", model.WireAPIAnthropicMessages)
	if err != nil {
		t.Fatalf("AuthProvider: %v", err)
	}

	var receivedHeader string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedHeader = r.Header.Get(customHeader)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":5}}}\n\n")
		_, _ = io.WriteString(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\n")
		_, _ = io.WriteString(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer srv.Close()

	prov := model.NewAnthropicMessagesProvider(
		model.WithAnthropicName("anthropic-custom"),
		model.WithAnthropicBaseURL(srv.URL),
		model.WithAnthropicAuth(authProv),
	)

	var events []model.WireRequestEvent
	ctx := model.WithWireObserver(context.Background(), model.WireObserverFunc(func(_ context.Context, ev model.WireRequestEvent) {
		events = append(events, ev)
	}))

	// Compat.Headers intentionally carries the exact same custom auth header and plaintext secret
	// that AuthStore.Apply will overwrite with the identical value.
	ch, err := prov.Stream(ctx, &model.GenerateRequest{
		Model: model.ModelSpec{
			Provider: "anthropic-custom",
			Model:    "claude-sonnet-4-5",
			WireAPI:  model.WireAPIAnthropicMessages,
			Compat: &model.CompatConfig{
				Headers: map[string]string{
					customHeader:   plainSecret,
					"X-Plain-Meta": "keep-me",
				},
			},
		},
		Messages: []model.Message{
			{Role: model.RoleUser, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "ping"}}},
		},
	})
	if err != nil {
		t.Fatalf("Stream err = %v", err)
	}
	_ = drainStreamEvents(t, ch)

	if receivedHeader != plainSecret {
		t.Fatalf("upstream received %s=%q, want %q", customHeader, receivedHeader, plainSecret)
	}
	if len(events) != 1 {
		t.Fatalf("observed %d events, want 1", len(events))
	}
	ev := events[0]
	if ev.Headers[customHeader] != "[REDACTED]" {
		t.Fatalf("observed %s = %q, want [REDACTED]", customHeader, ev.Headers[customHeader])
	}
	if ev.Headers["X-Plain-Meta"] != "keep-me" {
		t.Fatalf("X-Plain-Meta = %q, want keep-me", ev.Headers["X-Plain-Meta"])
	}
	if !slices.Contains(ev.Redactions, "header:"+customHeader) {
		t.Fatalf("Redactions = %v, want to contain header:%s", ev.Redactions, customHeader)
	}
	assertNoSecretLeak(t, ev, plainSecret)
}

func TestWireObserver_TransportBoundaryObservesRedirectsAndAuthMutatedBody(t *testing.T) {
	t.Parallel()

	t.Run("same_origin_307_redirect_records_both_hops", func(t *testing.T) {
		t.Parallel()

		var mu sync.Mutex
		var seenPaths []string
		var seenBodies [][]byte

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			seenPaths = append(seenPaths, r.URL.Path)
			seenBodies = append(seenBodies, raw)
			mu.Unlock()

			if r.URL.Path == "/v1/messages" {
				w.Header().Set("Location", "/v2/messages")
				w.WriteHeader(http.StatusTemporaryRedirect)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":5}}}\n\n")
			_, _ = io.WriteString(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\n")
			_, _ = io.WriteString(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		}))
		defer srv.Close()

		prov := model.NewAnthropicMessagesProvider(
			model.WithAnthropicName("anthropic-redir"),
			model.WithAnthropicBaseURL(srv.URL),
			model.WithAnthropicAuth(model.NewAPIKeyAuthProvider("x-api-key", "sk-ant-redir-secret")),
		)

		var events []model.WireRequestEvent
		ctx := model.WithWireObserver(context.Background(), model.WireObserverFunc(func(_ context.Context, ev model.WireRequestEvent) {
			events = append(events, ev)
		}))

		ch, err := prov.Stream(ctx, &model.GenerateRequest{
			Model: model.ModelSpec{
				Provider: "anthropic-redir",
				Model:    "claude-sonnet-4-5",
				WireAPI:  model.WireAPIAnthropicMessages,
			},
			Messages: []model.Message{
				{Role: model.RoleUser, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "follow 307"}}},
			},
		})
		if err != nil {
			t.Fatalf("Stream err = %v", err)
		}
		_ = drainStreamEvents(t, ch)

		if len(seenPaths) != 2 || len(events) != 2 {
			t.Fatalf("upstream hops=%v, observed events=%d, want 2 each", seenPaths, len(events))
		}
		if !strings.HasSuffix(events[0].URL, "/v1/messages") || !strings.HasSuffix(events[1].URL, "/v2/messages") {
			t.Fatalf("observed URLs = [%q, %q], want /v1/messages then /v2/messages", events[0].URL, events[1].URL)
		}
		for i := range 2 {
			if events[i].Attempt != 1 || events[i].Method != http.MethodPost {
				t.Fatalf("event[%d] attempt/method = (%d, %q), want (1, POST)", i, events[i].Attempt, events[i].Method)
			}
			if !bytes.Equal(events[i].Body, seenBodies[i]) {
				t.Fatalf("event[%d] body mismatch:\ngot:  %s\nwant: %s", i, string(events[i].Body), string(seenBodies[i]))
			}
			assertNoSecretLeak(t, events[i], "sk-ant-redir-secret")
		}
	})

	t.Run("auth_mutated_body_matches_actual_upstream_payload", func(t *testing.T) {
		t.Parallel()

		const mutatedPayload = `{"signed_envelope":"after"}`
		var upstreamBody []byte
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			upstreamBody, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		}))
		defer srv.Close()

		prov := model.NewOpenAICompletionsProvider(model.OpenAICompletionsConfig{
			Name:    "openai-mutated",
			BaseURL: srv.URL,
			Auth: staticTestAuth{
				authType: "signed",
				applyFn: func(r *http.Request) {
					r.Header.Set("Authorization", "Bearer sk-signed-secret")
					// Deliberately replace Body without touching GetBody to verify transport-boundary capture.
					r.Body = io.NopCloser(strings.NewReader(mutatedPayload))
					r.ContentLength = int64(len(mutatedPayload))
				},
			},
		})

		var events []model.WireRequestEvent
		ctx := model.WithWireObserver(context.Background(), model.WireObserverFunc(func(_ context.Context, ev model.WireRequestEvent) {
			events = append(events, ev)
		}))

		ch, err := prov.Stream(ctx, &model.GenerateRequest{
			Model: model.ModelSpec{
				Provider: "openai-mutated",
				Model:    "gpt-4o",
				WireAPI:  model.WireAPIOpenAICompletions,
			},
			Messages: []model.Message{
				{Role: model.RoleUser, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "before"}}},
			},
		})
		if err != nil {
			t.Fatalf("Stream err = %v", err)
		}
		_ = drainStreamEvents(t, ch)

		if string(upstreamBody) != mutatedPayload {
			t.Fatalf("upstream received %q, want %q", string(upstreamBody), mutatedPayload)
		}
		if len(events) != 1 || string(events[0].Body) != mutatedPayload {
			t.Fatalf("observed body = %q (count=%d), want %q", func() string {
				if len(events) == 0 {
					return ""
				}
				return string(events[0].Body)
			}(), len(events), mutatedPayload)
		}
		assertNoSecretLeak(t, events[0], "sk-signed-secret")
	})
}

func TestWireObserver_ReplayProviderMatchesFourWireProtocolsAndLayerMap(t *testing.T) {
	t.Parallel()

	layerMapJSON := `[{"index":0,"layer":2,"role":"user","blocks":1},{"index":1,"layer":3,"role":"user","blocks":1}]`

	t.Run("anthropic_messages_merges_adjacent_users_matching_layer_map", func(t *testing.T) {
		t.Parallel()
		replay := model.NewReplayProvider([]model.ReplayTurn{{
			Events: []model.StreamEvent{
				{Type: model.StreamEventTextDelta, Delta: "ok"},
				{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
			},
		}}, model.WithReplayName("anthropic"))

		var events []model.WireRequestEvent
		ctx := model.WithWireObserver(context.Background(), model.WireObserverFunc(func(_ context.Context, ev model.WireRequestEvent) {
			events = append(events, ev)
		}))

		ch, err := replay.Stream(ctx, &model.GenerateRequest{
			Model: model.ModelSpec{
				Provider: "anthropic",
				Model:    "claude-sonnet-4-5",
				WireAPI:  model.WireAPIAnthropicMessages,
				BaseURL:  "https://api.anthropic.com?api_key=sk-ant-replay-secret",
			},
			System: "Static L1",
			Messages: []model.Message{
				{Role: model.RoleUser, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "Layer 2 summary"}}},
				{Role: model.RoleUser, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "Layer 3 first turn"}}},
			},
			Metadata: map[string]string{
				model.MetadataKeyPurpose:  string(model.UsagePurposeMain),
				model.MetadataKeyLayerMap: layerMapJSON,
			},
		})
		if err != nil {
			t.Fatalf("Stream err = %v", err)
		}
		_ = drainStreamEvents(t, ch)

		if len(events) != 1 {
			t.Fatalf("events = %d, want 1", len(events))
		}
		ev := events[0]
		if ev.Metadata[model.MetadataKeyTransport] != "replay" {
			t.Fatalf("transport metadata = %q, want replay", ev.Metadata[model.MetadataKeyTransport])
		}
		assertNoSecretLeak(t, ev, "sk-ant-replay-secret")

		var body struct {
			Messages []struct {
				Role    string            `json:"role"`
				Content []json.RawMessage `json:"content"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(ev.Body, &body); err != nil {
			t.Fatalf("unmarshal anthropic body: %v (raw=%s)", err, string(ev.Body))
		}
		if len(body.Messages) != 1 || body.Messages[0].Role != "user" || len(body.Messages[0].Content) != 2 {
			t.Fatalf("anthropic replay body messages = %+v, want 1 merged user message with 2 content blocks", body.Messages)
		}
	})

	t.Run("openai_responses_google_gemini_openai_completions_and_empty_fallback", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name     string
			wireAPI  model.WireAPI
			wantKeys []string
		}{
			{name: "openai_responses", wireAPI: model.WireAPIOpenAIResponses, wantKeys: []string{"instructions", "input"}},
			{name: "google_gemini", wireAPI: model.WireAPIGoogleGemini, wantKeys: []string{"systemInstruction", "contents"}},
			{name: "openai_completions", wireAPI: model.WireAPIOpenAICompletions, wantKeys: []string{"messages", "stream"}},
			{name: "empty_wire_api_fallback", wireAPI: "", wantKeys: []string{"system", "messages"}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				replay := model.NewReplayProvider([]model.ReplayTurn{{
					Events: []model.StreamEvent{
						{Type: model.StreamEventTextDelta, Delta: "ok"},
						{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
					},
				}}, model.WithReplayName(tc.name))

				var events []model.WireRequestEvent
				ctx := model.WithWireObserver(context.Background(), model.WireObserverFunc(func(_ context.Context, ev model.WireRequestEvent) {
					events = append(events, ev)
				}))

				ch, err := replay.Stream(ctx, &model.GenerateRequest{
					Model: model.ModelSpec{
						Provider: tc.name,
						Model:    "demo-model",
						WireAPI:  tc.wireAPI,
						BaseURL:  "https://relay.example.com/v1?key=secret-replay-key",
					},
					System: "Static L1",
					Messages: []model.Message{
						{Role: model.RoleUser, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "hello"}}},
					},
				})
				if err != nil {
					t.Fatalf("Stream err = %v", err)
				}
				_ = drainStreamEvents(t, ch)

				if len(events) != 1 {
					t.Fatalf("events = %d, want 1", len(events))
				}
				if events[0].Metadata[model.MetadataKeyTransport] != "replay" {
					t.Fatalf("transport metadata = %q, want replay", events[0].Metadata[model.MetadataKeyTransport])
				}
				assertNoSecretLeak(t, events[0], "secret-replay-key")

				var obj map[string]json.RawMessage
				if err := json.Unmarshal(events[0].Body, &obj); err != nil {
					t.Fatalf("unmarshal body: %v", err)
				}
				for _, k := range tc.wantKeys {
					if _, ok := obj[k]; !ok {
						t.Fatalf("%s body missing expected key %q; body=%s", tc.name, k, string(events[0].Body))
					}
				}
			})
		}
	})
}
