package model_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wax0629/eri/internal/testkit"
	"github.com/wax0629/eri/internal/testkit/contract"
	"github.com/wax0629/eri/pkg/core/model"
)

func claudeModelSpec(modelID, baseURL string) model.ModelSpec {
	cfg := model.InferModelConfig(model.WireAPIAnthropicMessages, model.MetadataHint{ID: modelID})
	return cfg.ToSpec("anthropic", testkit.ProviderCfg("anthropic", model.WireAPIAnthropicMessages, baseURL, cfg))
}

func claudeSonnetSpec(baseURL string) model.ModelSpec {
	return claudeModelSpec("claude-sonnet-4-5", baseURL)
}

func writeAnthropicSSE(t *testing.T, w io.Writer, flusher http.Flusher, frames ...string) bool {
	t.Helper()
	for _, f := range frames {
		if _, err := io.WriteString(w, f); err != nil {
			return false
		}
		if flusher != nil {
			flusher.Flush()
		}
	}
	return true
}

func sseFrame(event, dataJSON string) string {
	if event == "" {
		return "data: " + dataJSON + "\n\n"
	}
	return "event: " + event + "\ndata: " + dataJSON + "\n\n"
}

func newAnthropicSSEServer(t *testing.T, fn http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(fn)
	if tr, ok := srv.Client().Transport.(*http.Transport); ok {
		tr.DisableKeepAlives = true
	}
	t.Cleanup(func() {
		srv.Client().CloseIdleConnections()
		srv.Close()
	})
	return srv
}

func newContractAnthropicProvider(srv *httptest.Server, withRetry bool) model.Provider {
	var p model.Provider = model.NewAnthropicMessagesProvider(
		model.WithAnthropicBaseURL(srv.URL),
		model.WithAnthropicHTTPClient(srv.Client()),
		model.WithAnthropicAuth(model.NewAPIKeyAuthProvider("", "sk-ant-contract")),
	)
	if withRetry {
		p = model.NewRetryProvider(p, model.WithRetryBaseDelay(time.Millisecond))
	}
	return p
}

func TestAnthropicMessagesProviderContract(t *testing.T) {
	t.Parallel()

	build := func(withRetry bool) contract.ProviderContract {
		newReq := func(srv *httptest.Server) *model.GenerateRequest {
			return &model.GenerateRequest{
				Model:    claudeSonnetSpec(srv.URL),
				System:   "be concise",
				Messages: []model.Message{testkit.UserText("hi")},
				Tools:    []model.ToolDefinition{{Name: "read", Parameters: json.RawMessage(`{"type":"object"}`)}},
			}
		}
		return contract.ProviderContract{
			Name:               "anthropic-messages",
			ExpectedText:       "hello world",
			ExpectedToolInputs: map[string]json.RawMessage{"toolu_1": json.RawMessage(`{"path":"a.go"}`)},
			TextStream: func(t *testing.T) (model.Provider, *model.GenerateRequest) {
				srv := newAnthropicSSEServer(t, func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "text/event-stream")
					fl, _ := w.(http.Flusher)
					writeAnthropicSSE(t, w, fl,
						sseFrame("message_start", `{"type":"message_start","message":{"usage":{"input_tokens":12,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":1}}}`),
						sseFrame("ping", `{"type":"ping"}`),
						sseFrame("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`),
						sseFrame("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hello "}}`),
						sseFrame("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"world"}}`),
						sseFrame("content_block_stop", `{"type":"content_block_stop","index":0}`),
						sseFrame("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":4}}`),
						sseFrame("message_stop", `{"type":"message_stop"}`),
					)
				})
				return newContractAnthropicProvider(srv, withRetry), newReq(srv)
			},
			ToolUseStream: func(t *testing.T) (model.Provider, *model.GenerateRequest) {
				srv := newAnthropicSSEServer(t, func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "text/event-stream")
					fl, _ := w.(http.Flusher)
					writeAnthropicSSE(t, w, fl,
						sseFrame("message_start", `{"type":"message_start","message":{"usage":{"input_tokens":20,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":1}}}`),
						sseFrame("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"read","input":{}}}`),
						sseFrame("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"path\":"}}`),
						sseFrame("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"\"a.go\"}"}}`),
						sseFrame("content_block_stop", `{"type":"content_block_stop","index":0}`),
						sseFrame("message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":9}}`),
						sseFrame("message_stop", `{"type":"message_stop"}`),
					)
				})
				return newContractAnthropicProvider(srv, withRetry), newReq(srv)
			},
			PreFirstError: func(t *testing.T) (model.Provider, *model.GenerateRequest) {
				srv := newAnthropicSSEServer(t, func(w http.ResponseWriter, _ *http.Request) {
					if withRetry {
						w.Header().Set("Content-Type", "text/event-stream")
						fl, _ := w.(http.Flusher)
						writeAnthropicSSE(t, w, fl, sseFrame("error", `{"type":"error","error":{"type":"invalid_request_error","message":"bad schema"}}`))
						return
					}
					w.WriteHeader(http.StatusBadRequest)
					_, _ = io.WriteString(w, `{"type":"error","error":{"type":"invalid_request_error","message":"bad schema"}}`)
				})
				return newContractAnthropicProvider(srv, withRetry), newReq(srv)
			},
			ExpectPreFirstError: func(t *testing.T, err error) {
				if !errors.Is(err, model.ErrProviderBadRequest) {
					t.Fatalf("PreFirstError = %v, want ErrProviderBadRequest", err)
				}
			},
			CancelStream: func(t *testing.T) contract.CancelStreamSetup {
				handlerDone := make(chan struct{})
				srv := newAnthropicSSEServer(t, func(w http.ResponseWriter, r *http.Request) {
					defer close(handlerDone)
					_, _ = io.Copy(io.Discard, r.Body)
					w.Header().Set("Content-Type", "text/event-stream")
					fl, _ := w.(http.Flusher)
					if !writeAnthropicSSE(t, w, fl,
						sseFrame("message_start", `{"type":"message_start","message":{"usage":{"input_tokens":5,"cache_read_input_tokens":0,"cache_creation_input_tokens":0,"output_tokens":1}}}`),
						sseFrame("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`),
					) {
						return
					}
					for range 32 {
						if !writeAnthropicSSE(t, w, nil, sseFrame("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"chunk"}}`)) {
							return
						}
					}
					if fl != nil {
						fl.Flush()
					}
					<-r.Context().Done()
				})
				return contract.CancelStreamSetup{
					Provider:       newContractAnthropicProvider(srv, withRetry),
					Request:        newReq(srv),
					WaitFirstEvent: true,
					WaitIdle: func(t *testing.T) {
						select {
						case <-handlerDone:
						case <-time.After(time.Second):
							t.Fatal("server handler leaked after cancel")
						}
					},
				}
			},
		}
	}

	t.Run("direct", func(t *testing.T) { contract.RunProviderContract(t, build(false)) })
	t.Run("with_retry_provider", func(t *testing.T) { contract.RunProviderContract(t, build(true)) })
}

func TestAnthropicMessagesRequestEncodingAuthAndThinkingClamp(t *testing.T) {
	t.Parallel()

	type capturedReq struct {
		path    string
		headers http.Header
		body    map[string]any
	}
	newCaptureServer := func(t *testing.T) (*httptest.Server, <-chan capturedReq) {
		t.Helper()
		capture := make(chan capturedReq, 4)
		srv := newAnthropicSSEServer(t, func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var decoded map[string]any
			_ = json.Unmarshal(raw, &decoded)
			capture <- capturedReq{path: r.URL.Path, headers: r.Header.Clone(), body: decoded}
			w.Header().Set("Content-Type", "text/event-stream")
			fl, _ := w.(http.Flusher)
			writeAnthropicSSE(t, w, fl,
				sseFrame("message_start", `{"type":"message_start","message":{"usage":{"input_tokens":10,"cache_read_input_tokens":0,"cache_creation_input_tokens":0,"output_tokens":1}}}`),
				sseFrame("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}`),
				sseFrame("message_stop", `{"type":"message_stop"}`),
			)
		})
		return srv, capture
	}

	t.Run("transform_signatures_tool_merging_and_clamp", func(t *testing.T) {
		t.Parallel()
		srv, capture := newCaptureServer(t)
		claude := claudeSonnetSpec(srv.URL)
		claude.MaxOutput = 0 // Verify automatic max_tokens bump above high thinking budget.
		claude.Compat = &model.CompatConfig{Headers: map[string]string{"anthropic-beta": "interleaved-thinking-2025-05-14"}}
		other := testkit.Spec("openai", model.WireAPIOpenAIResponses, "gpt-5")

		req := &model.GenerateRequest{
			Model:         claude,
			System:        "system prompt",
			ThinkingLevel: model.ThinkingLevelUltra, // Clamped to high on sonnet-4-5.
			Temperature:   testkit.Ptr(0.3),         // Must be omitted when thinking is enabled.
			StopSequences: []string{"DONE"},
			Metadata:      map[string]string{model.MetadataKeyPurpose: string(model.UsagePurposeMain)},
			Tools: []model.ToolDefinition{
				{Name: "read", Description: "read file", Parameters: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`)},
				{Name: "pwd"}, // Empty parameters default to {"type":"object"}.
			},
			Messages: []model.Message{
				testkit.UserMsg(
					testkit.TextBlock("inspect"),
					testkit.MediaBlock("image/png", "", []byte{1, 2, 3}),
					testkit.MediaBlock("", "https://example.com/chart.png", nil),
				),
				testkit.AssistantMsg(other, model.StopReasonStop, testkit.ThinkingBlock("foreign thought", "foreign-sig"), testkit.TextBlock("from gpt")),
				testkit.AssistantMsg(claude, model.StopReasonToolUse,
					testkit.ThinkingBlock("claude thought", "sig_valid_1"),
					testkit.ToolUseBlock("call|1", "read", `{"path":"a.go"}`),
					testkit.ToolUseBlock("call_orphan", "pwd", ""),
				),
				testkit.ToolResultMsg(testkit.ToolResultBlock("call|1", "read", "package main")),
				testkit.UserText("continue"),
				testkit.AssistantMsg(claude, model.StopReasonAborted, testkit.TextBlock("aborted draft")),
			},
		}
		orig := req.Clone()

		p := model.NewAnthropicMessagesProvider(
			model.WithAnthropicName("custom-ant"),
			model.WithAnthropicVersion("2024-06-01"),
			model.WithAnthropicHeaders(map[string]string{"X-Relay-Env": "test"}),
			model.WithAnthropicAuth(model.NewAPIKeyAuthProvider("", "sk-ant-secret")),
			model.WithAnthropicHTTPClient(srv.Client()),
		)
		if p.Name() != "custom-ant" {
			t.Fatalf("Name() = %q", p.Name())
		}
		if _, err := contract.CollectStream(context.Background(), p, req); err != nil {
			t.Fatalf("CollectStream failed: %v", err)
		}
		if !reflect.DeepEqual(req, orig) {
			t.Fatal("Stream mutated caller GenerateRequest")
		}

		got := <-capture
		if got.path != "/v1/messages" ||
			got.headers.Get("x-api-key") != "sk-ant-secret" ||
			got.headers.Get("anthropic-version") != "2024-06-01" ||
			got.headers.Get("anthropic-beta") != "interleaved-thinking-2025-05-14" ||
			got.headers.Get("x-relay-env") != "test" {
			t.Fatalf("unexpected request path/headers: path=%q headers=%v", got.path, got.headers)
		}
		if got.body["system"] != "system prompt" || got.body["stream"] != true {
			t.Fatalf("unexpected top-level fields: %v", got.body)
		}
		if _, hasTemp := got.body["temperature"]; hasTemp {
			t.Fatalf("temperature != 1 should be omitted when thinking is enabled: %v", got.body["temperature"])
		}
		if _, hasMeta := got.body["metadata"]; hasMeta {
			t.Fatalf("internal req.Metadata must not leak to Anthropic metadata field: %v", got.body["metadata"])
		}

		thinkingObj, _ := got.body["thinking"].(map[string]any)
		maxTok, _ := got.body["max_tokens"].(float64)
		budget, _ := thinkingObj["budget_tokens"].(float64)
		if thinkingObj["type"] != "enabled" || budget != 16384 || maxTok <= budget {
			t.Fatalf("thinking/max_tokens clamp unexpected: thinking=%v max_tokens=%v", thinkingObj, maxTok)
		}

		tools, _ := got.body["tools"].([]any)
		if len(tools) != 2 || tools[1].(map[string]any)["input_schema"].(map[string]any)["type"] != "object" {
			t.Fatalf("tools encoding unexpected: %v", tools)
		}

		msgs, _ := got.body["messages"].([]any)
		// Expected roles: user (with image), assistant (foreign text + claude thinking+tool_use merged), user (call_1 tool_result + orphan tool_result + "continue").
		if len(msgs) != 3 {
			t.Fatalf("expected 3 merged alternating messages, got %d: %v", len(msgs), msgs)
		}
		asstBlocks := msgs[1].(map[string]any)["content"].([]any)
		if asstBlocks[0].(map[string]any)["type"] != "text" ||
			asstBlocks[2].(map[string]any)["type"] != "thinking" ||
			asstBlocks[2].(map[string]any)["signature"] != "sig_valid_1" ||
			asstBlocks[3].(map[string]any)["id"] != "call_1" ||
			asstBlocks[4].(map[string]any)["input"] == nil {
			t.Fatalf("assistant blocks unexpected: %v", asstBlocks)
		}
		finalUser := msgs[2].(map[string]any)
		userBlocks := finalUser["content"].([]any)
		if finalUser["role"] != "user" || len(userBlocks) != 3 ||
			userBlocks[0].(map[string]any)["tool_use_id"] != "call_1" ||
			userBlocks[1].(map[string]any)["is_error"] != true ||
			userBlocks[2].(map[string]any)["text"] != "continue" {
			t.Fatalf("merged tool_result + user blocks unexpected: %v", finalUser)
		}
	})

	t.Run("bearer_relay_non_reasoning_and_custom_budget", func(t *testing.T) {
		t.Parallel()
		srv, capture := newCaptureServer(t)
		opus47Spec := claudeModelSpec("claude-opus-4-7", srv.URL)
		for _, tc := range []struct {
			name        string
			spec        *model.ModelSpec
			modelID     string
			baseURL     string
			reasoning   bool
			thinkingMap map[model.ThinkingLevel]*string
			desired     model.ThinkingLevel
			maxTokens   int
			wantPath    string
			wantTemp    bool
			wantThink   string
			wantBudget  float64
			wantEffort  string
		}{
			{
				name:    "non_reasoning_bearer_custom_v1_url",
				modelID: "claude-test", baseURL: srv.URL + "/proxy/v1", reasoning: false, desired: model.ThinkingLevelHigh, maxTokens: 512,
				wantPath: "/proxy/v1/messages", wantTemp: true,
			},
			{
				name:    "max_tokens_too_small_disables_thinking_budget",
				modelID: "claude-test", baseURL: srv.URL, reasoning: true, maxTokens: 1024,
				thinkingMap: testkit.ThinkingMap(map[model.ThinkingLevel]string{model.ThinkingLevelLow: "low"}),
				desired:     model.ThinkingLevelLow, wantPath: "/v1/messages", wantTemp: true,
			},
			{
				name:    "explicit_numeric_budget_clamped_below_max_tokens",
				modelID: "claude-test", baseURL: srv.URL + "/v1/messages", reasoning: true, maxTokens: 4096,
				thinkingMap: testkit.ThinkingMap(map[model.ThinkingLevel]string{model.ThinkingLevelHigh: "8192"}),
				desired:     model.ThinkingLevelHigh, wantPath: "/v1/messages", wantThink: "enabled", wantBudget: 3072,
			},
			{
				name:    "adaptive_thinking_mode",
				modelID: "claude-test", baseURL: srv.URL, reasoning: true, maxTokens: 8192,
				thinkingMap: testkit.ThinkingMap(map[model.ThinkingLevel]string{model.ThinkingLevelMedium: "adaptive"}),
				desired:     model.ThinkingLevelMedium, wantPath: "/v1/messages", wantThink: "adaptive",
			},
			{
				name:    "adaptive_thinking_explicit_effort",
				modelID: "claude-test", baseURL: srv.URL, reasoning: true, maxTokens: 8192,
				thinkingMap: testkit.ThinkingMap(map[model.ThinkingLevel]string{model.ThinkingLevelHigh: "adaptive:high"}),
				desired:     model.ThinkingLevelHigh, wantPath: "/v1/messages", wantThink: "adaptive", wantEffort: "high",
			},
			{
				name: "opus_4_7_inferred_default_uses_adaptive_and_effort",
				spec: &opus47Spec, desired: "", maxTokens: 16000,
				wantPath: "/v1/messages", wantThink: "adaptive", wantEffort: "medium",
			},
			{
				name: "opus_4_7_explicit_high_uses_adaptive_and_high_effort",
				spec: &opus47Spec, desired: model.ThinkingLevelHigh, maxTokens: 16000,
				wantPath: "/v1/messages", wantThink: "adaptive", wantEffort: "high",
			},
			{
				name:    "opus_4_7_relay_explicit_numeric_budget_preserved",
				modelID: "claude-opus-4-7", baseURL: srv.URL, reasoning: true, maxTokens: 16000,
				thinkingMap: testkit.ThinkingMap(map[model.ThinkingLevel]string{model.ThinkingLevelHigh: "4096"}),
				desired:     model.ThinkingLevelHigh, wantPath: "/v1/messages", wantThink: "enabled", wantBudget: 4096,
			},
		} {
			var spec model.ModelSpec
			if tc.spec != nil {
				spec = tc.spec.Clone()
			} else {
				spec = testkit.Spec("relay", model.WireAPIAnthropicMessages, tc.modelID)
				spec.BaseURL = tc.baseURL
				spec.Reasoning = tc.reasoning
				spec.ThinkingLevelMap = tc.thinkingMap
			}
			p := model.NewAnthropicMessagesProvider(
				model.WithAnthropicAuth(model.NewBearerAuthProvider("relay-bearer-tok")),
				model.WithAnthropicHTTPClient(srv.Client()),
			)
			req := &model.GenerateRequest{
				Model: spec, Messages: []model.Message{testkit.UserText("hi")},
				ThinkingLevel: tc.desired, MaxTokens: tc.maxTokens, Temperature: testkit.Ptr(0.5),
			}
			if _, err := contract.CollectStream(context.Background(), p, req); err != nil {
				t.Fatalf("%s: CollectStream failed: %v", tc.name, err)
			}
			got := <-capture
			if got.path != tc.wantPath || got.headers.Get("Authorization") != "Bearer relay-bearer-tok" {
				t.Fatalf("%s: path=%q auth=%q", tc.name, got.path, got.headers.Get("Authorization"))
			}
			_, hasTemp := got.body["temperature"]
			if hasTemp != tc.wantTemp {
				t.Fatalf("%s: hasTemp=%v, want %v", tc.name, hasTemp, tc.wantTemp)
			}
			if tc.wantThink == "" {
				if _, ok := got.body["thinking"]; ok {
					t.Fatalf("%s: unexpected thinking field: %v", tc.name, got.body["thinking"])
				}
				continue
			}
			th := got.body["thinking"].(map[string]any)
			if th["type"] != tc.wantThink || (tc.wantBudget > 0 && th["budget_tokens"] != tc.wantBudget) || (tc.wantBudget == 0 && th["budget_tokens"] != nil) {
				t.Fatalf("%s: thinking=%v", tc.name, th)
			}
			if tc.wantEffort == "" {
				if _, hasOut := got.body["output_config"]; hasOut {
					t.Fatalf("%s: unexpected output_config: %v", tc.name, got.body["output_config"])
				}
			} else {
				outCfg, _ := got.body["output_config"].(map[string]any)
				if outCfg["effort"] != tc.wantEffort {
					t.Fatalf("%s: output_config=%v, want effort=%q", tc.name, outCfg, tc.wantEffort)
				}
			}
		}
	})
}

func TestAnthropicMessagesSSEParsingUsageAndStopReasons(t *testing.T) {
	t.Parallel()

	t.Run("thinking_signature_split_roundtrip_and_5_bucket_usage", func(t *testing.T) {
		t.Parallel()
		var turn atomic.Int32
		var secondReqBody string
		var mu sync.Mutex
		srv := newAnthropicSSEServer(t, func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			if turn.Add(1) == 2 {
				mu.Lock()
				secondReqBody = string(raw)
				mu.Unlock()
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fl, _ := w.(http.Flusher)
			writeAnthropicSSE(t, w, fl,
				sseFrame("message_start", `{"type":"message_start","message":{"usage":{"input_tokens":2000,"cache_creation_input_tokens":10000,"cache_read_input_tokens":80000,"output_tokens":1}}}`),
				sseFrame("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`),
				sseFrame("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"step 1 "}}`),
				sseFrame("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"step 2"}}`),
				sseFrame("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig_part_a_"}}`),
				sseFrame("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig_part_b"}}`),
				sseFrame("content_block_stop", `{"type":"content_block_stop","index":0}`),
				sseFrame("content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`),
				sseFrame("content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"final answer"}}`),
				sseFrame("content_block_stop", `{"type":"content_block_stop","index":1}`),
				sseFrame("message_delta", `{"type":"message_delta","delta":{"stop_reason":"stop_sequence"},"usage":{"output_tokens":3000}}`),
				sseFrame("message_stop", `{"type":"message_stop"}`),
			)
		})

		spec := claudeSonnetSpec(srv.URL)
		p := model.NewAnthropicMessagesProvider(model.WithAnthropicHTTPClient(srv.Client()))
		events, err := contract.CollectStream(context.Background(), p, &model.GenerateRequest{
			Model: spec, Messages: []model.Message{testkit.UserText("solve")},
		})
		if err != nil {
			t.Fatalf("CollectStream: %v", err)
		}

		var thinking, sig, text strings.Builder
		var finalUsage *model.Usage
		for _, ev := range events {
			switch ev.Type {
			case model.StreamEventThinkingDelta:
				thinking.WriteString(ev.Delta)
			case model.StreamEventThinkingSignature:
				sig.WriteString(ev.Signature)
			case model.StreamEventTextDelta:
				text.WriteString(ev.Delta)
			case model.StreamEventUsage:
				finalUsage = ev.Usage
			}
		}
		if thinking.String() != "step 1 step 2" || sig.String() != "sig_part_a_sig_part_b" || text.String() != "final answer" {
			t.Fatalf("got thinking=%q sig=%q text=%q", thinking.String(), sig.String(), text.String())
		}
		wantUsage := testkit.UsageWithCache(2000, 80000, 10000, 3000, 0)
		if finalUsage == nil || !reflect.DeepEqual(*finalUsage, *wantUsage) {
			t.Fatalf("Usage = %+v, want %+v", finalUsage, wantUsage)
		}
		if cost := model.CalculateCost(finalUsage, spec.Pricing); cost.Status != model.CostStatusEstimated || cost.CostUSD == nil || *cost.CostUSD <= 0 {
			t.Fatalf("CalculateCost = %+v", cost)
		}
		if events[len(events)-1].Type != model.StreamEventDone || events[len(events)-1].StopReason != model.StopReasonStop {
			t.Fatalf("final event = %+v", events[len(events)-1])
		}

		// Round-trip signature back into next turn for the same model, even when caller omits req.Model.WireAPI.
		turn2Spec := spec.Clone()
		turn2Spec.WireAPI = ""
		turn2Req := &model.GenerateRequest{
			Model: turn2Spec,
			Messages: []model.Message{
				testkit.UserText("solve"),
				testkit.AssistantMsg(spec, model.StopReasonStop,
					testkit.ThinkingBlock(thinking.String(), sig.String()),
					testkit.TextBlock(text.String()),
				),
				testkit.UserText("follow-up"),
			},
		}
		_, err = contract.CollectStream(context.Background(), p, turn2Req)
		if err != nil {
			t.Fatalf("roundtrip CollectStream: %v", err)
		}
		if turn2Req.Model.WireAPI != "" {
			t.Fatalf("Stream mutated req.Model.WireAPI to %q", turn2Req.Model.WireAPI)
		}
		mu.Lock()
		rawTurn2 := secondReqBody
		mu.Unlock()
		var parsedTurn2 struct {
			Messages []struct {
				Role    string `json:"role"`
				Content []struct {
					Type      string `json:"type"`
					Thinking  string `json:"thinking"`
					Signature string `json:"signature"`
					Text      string `json:"text"`
				} `json:"content"`
			} `json:"messages"`
		}
		if err := json.Unmarshal([]byte(rawTurn2), &parsedTurn2); err != nil {
			t.Fatalf("unmarshal turn 2 request: %v", err)
		}
		if len(parsedTurn2.Messages) != 3 || parsedTurn2.Messages[1].Role != "assistant" || len(parsedTurn2.Messages[1].Content) != 2 {
			t.Fatalf("unexpected turn 2 messages: %+v", parsedTurn2.Messages)
		}
		blk0, blk1 := parsedTurn2.Messages[1].Content[0], parsedTurn2.Messages[1].Content[1]
		if blk0.Type != "thinking" || blk0.Thinking != "step 1 step 2" || blk0.Signature != "sig_part_a_sig_part_b" ||
			blk1.Type != "text" || blk1.Text != "final answer" {
			t.Fatalf("unexpected turn 2 assistant blocks: blk0=%+v blk1=%+v", blk0, blk1)
		}
	})

	t.Run("redacted_thinking_tool_use_multi_turn_roundtrip", func(t *testing.T) {
		t.Parallel()
		const (
			redactedFirst  = "EmwK_opaque_redacted_block_1"
			redactedSecond = "EmwK_opaque_redacted_block_2"
		)
		var turn atomic.Int32
		var secondReqBody string
		var mu sync.Mutex
		srv := newAnthropicSSEServer(t, func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			if turn.Add(1) == 2 {
				mu.Lock()
				secondReqBody = string(raw)
				mu.Unlock()
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fl, _ := w.(http.Flusher)
			if turn.Load() == 1 {
				writeAnthropicSSE(t, w, fl,
					sseFrame("message_start", `{"type":"message_start","message":{"usage":{"input_tokens":100,"cache_read_input_tokens":0,"cache_creation_input_tokens":0,"output_tokens":1}}}`),
					sseFrame("content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":0,"content_block":{"type":"redacted_thinking","data":%q}}`, redactedFirst)),
					sseFrame("content_block_stop", `{"type":"content_block_stop","index":0}`),
					sseFrame("content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"thinking","thinking":""}}`),
					sseFrame("content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"thinking_delta","thinking":"inspecting "}}`),
					sseFrame("content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"signature_delta","signature":"sig_ant_1"}}`),
					sseFrame("content_block_stop", `{"type":"content_block_stop","index":1}`),
					sseFrame("content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":2,"content_block":{"type":"redacted_thinking","data":%q}}`, redactedSecond)),
					sseFrame("content_block_stop", `{"type":"content_block_stop","index":2}`),
					sseFrame("content_block_start", `{"type":"content_block_start","index":3,"content_block":{"type":"tool_use","id":"toolu_rt_1","name":"read"}}`),
					sseFrame("content_block_delta", `{"type":"content_block_delta","index":3,"delta":{"type":"input_json_delta","partial_json":"{\"path\":\"ir.go\"}"}}`),
					sseFrame("content_block_stop", `{"type":"content_block_stop","index":3}`),
					sseFrame("message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":20}}`),
					sseFrame("message_stop", `{"type":"message_stop"}`),
				)
				return
			}
			writeAnthropicSSE(t, w, fl,
				sseFrame("message_start", `{"type":"message_start","message":{"usage":{"input_tokens":150,"cache_read_input_tokens":0,"cache_creation_input_tokens":0,"output_tokens":1}}}`),
				sseFrame("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`),
				sseFrame("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"done"}}`),
				sseFrame("content_block_stop", `{"type":"content_block_stop","index":0}`),
				sseFrame("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}`),
				sseFrame("message_stop", `{"type":"message_stop"}`),
			)
		})

		spec := claudeSonnetSpec(srv.URL)
		p := model.NewAnthropicMessagesProvider(model.WithAnthropicHTTPClient(srv.Client()))
		events, err := contract.CollectStream(context.Background(), p, &model.GenerateRequest{
			Model: spec, Messages: []model.Message{testkit.UserText("read ir.go")},
		})
		if err != nil {
			t.Fatalf("turn 1 CollectStream: %v", err)
		}

		// Build turn-1 assistant blocks in exact stream arrival order and verify ciphertext never hits thinking/text deltas.
		var assistantBlocks []model.ContentBlock
		var thinkingBuf strings.Builder
		for _, ev := range events {
			switch ev.Type {
			case model.StreamEventThinkingDelta:
				if strings.Contains(ev.Delta, "EmwK_opaque") {
					t.Fatalf("redacted_thinking data leaked into ThinkingDelta: %q", ev.Delta)
				}
				thinkingBuf.WriteString(ev.Delta)
			case model.StreamEventThinkingSignature:
				assistantBlocks = append(assistantBlocks, testkit.ThinkingBlock(thinkingBuf.String(), ev.Signature))
				thinkingBuf.Reset()
			case model.StreamEventRedactedThinking:
				assistantBlocks = append(assistantBlocks, testkit.RedactedThinkingBlock(ev.RedactedData))
			case model.StreamEventTextDelta:
				if strings.Contains(ev.Delta, "EmwK_opaque") {
					t.Fatalf("redacted_thinking data leaked into TextDelta: %q", ev.Delta)
				}
			case model.StreamEventToolUseEnd:
				assistantBlocks = append(assistantBlocks, model.ContentBlock{
					Type: model.BlockTypeToolUse, ToolUseID: ev.ToolUseID, ToolName: ev.ToolName, ToolInput: ev.ToolInput,
				})
			}
		}
		if len(assistantBlocks) != 4 ||
			assistantBlocks[0].Type != model.BlockTypeRedactedThinking || assistantBlocks[0].RedactedData != redactedFirst ||
			assistantBlocks[1].Type != model.BlockTypeThinking ||
			assistantBlocks[2].Type != model.BlockTypeRedactedThinking || assistantBlocks[2].RedactedData != redactedSecond ||
			assistantBlocks[3].Type != model.BlockTypeToolUse {
			t.Fatalf("unexpected reconstructed assistant blocks: %+v", assistantBlocks)
		}

		// Turn 2: empty WireAPI must still fill in WireAPIAnthropicMessages on a copy and preserve block order & data.
		turn2Spec := spec.Clone()
		turn2Spec.WireAPI = ""
		turn2Req := &model.GenerateRequest{
			Model: turn2Spec,
			Messages: []model.Message{
				testkit.UserText("read ir.go"),
				testkit.AssistantMsg(spec, model.StopReasonToolUse, assistantBlocks...),
				testkit.ToolResultMsg(testkit.ToolResultBlock("toolu_rt_1", "read", "package model")),
			},
		}
		turn2Orig := turn2Req.Clone()
		if _, err := contract.CollectStream(context.Background(), p, turn2Req); err != nil {
			t.Fatalf("turn 2 CollectStream: %v", err)
		}
		if !reflect.DeepEqual(turn2Req, turn2Orig) {
			t.Fatal("AnthropicMessagesProvider.Stream mutated caller GenerateRequest")
		}

		mu.Lock()
		rawTurn2 := secondReqBody
		mu.Unlock()
		var parsedTurn2 struct {
			Messages []struct {
				Role    string           `json:"role"`
				Content []map[string]any `json:"content"`
			} `json:"messages"`
		}
		if err := json.Unmarshal([]byte(rawTurn2), &parsedTurn2); err != nil {
			t.Fatalf("unmarshal turn 2 body: %v", err)
		}
		if len(parsedTurn2.Messages) != 3 || parsedTurn2.Messages[1].Role != "assistant" || len(parsedTurn2.Messages[1].Content) != 4 {
			t.Fatalf("unexpected turn 2 messages: %+v", parsedTurn2.Messages)
		}
		c := parsedTurn2.Messages[1].Content
		if !reflect.DeepEqual(c[0], map[string]any{"type": "redacted_thinking", "data": redactedFirst}) ||
			c[1]["type"] != "thinking" || c[1]["thinking"] != "inspecting " || c[1]["signature"] != "sig_ant_1" ||
			!reflect.DeepEqual(c[2], map[string]any{"type": "redacted_thinking", "data": redactedSecond}) ||
			c[3]["type"] != "tool_use" || c[3]["id"] != "toolu_rt_1" || c[3]["name"] != "read" {
			t.Fatalf("unexpected turn 2 assistant content order/fields: %+v", c)
		}

		// Cross-model outbound requests must drop redacted_thinking completely and never leak ciphertext.
		var crossReqBody string
		crossSrv := newAnthropicSSEServer(t, func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			crossReqBody = string(raw)
			w.Header().Set("Content-Type", "text/event-stream")
			fl, _ := w.(http.Flusher)
			writeAnthropicSSE(t, w, fl,
				sseFrame("message_start", `{"type":"message_start","message":{"usage":{"input_tokens":10,"cache_read_input_tokens":0,"cache_creation_input_tokens":0,"output_tokens":1}}}`),
				sseFrame("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`),
				sseFrame("message_stop", `{"type":"message_stop"}`),
			)
		})
		otherSpec := claudeModelSpec("claude-opus-4-5", crossSrv.URL)
		crossProv := model.NewAnthropicMessagesProvider(model.WithAnthropicHTTPClient(crossSrv.Client()))
		if _, err := contract.CollectStream(context.Background(), crossProv, &model.GenerateRequest{
			Model:    otherSpec,
			Messages: turn2Req.Messages,
		}); err != nil {
			t.Fatalf("cross-model CollectStream: %v", err)
		}
		var parsedCross struct {
			Messages []struct {
				Role    string           `json:"role"`
				Content []map[string]any `json:"content"`
			} `json:"messages"`
		}
		if err := json.Unmarshal([]byte(crossReqBody), &parsedCross); err != nil {
			t.Fatalf("unmarshal cross-model request body: %v (raw=%s)", err, crossReqBody)
		}
		if len(parsedCross.Messages) != 3 || parsedCross.Messages[1].Role != "assistant" {
			t.Fatalf("unexpected cross-model messages: %+v", parsedCross.Messages)
		}
		for mi, m := range parsedCross.Messages {
			for bi, blk := range m.Content {
				if blk["type"] == "redacted_thinking" {
					t.Fatalf("cross-model message[%d].content[%d] leaked redacted_thinking block: %+v", mi, bi, blk)
				}
				for k, v := range blk {
					if s, ok := v.(string); ok && (strings.Contains(s, redactedFirst) || strings.Contains(s, redactedSecond)) {
						t.Fatalf("cross-model message[%d].content[%d][%q] leaked ciphertext: %q", mi, bi, k, s)
					}
				}
			}
		}
		crossAsst := parsedCross.Messages[1].Content
		if len(crossAsst) != 2 ||
			crossAsst[0]["type"] != "text" || crossAsst[0]["text"] != "inspecting " ||
			crossAsst[1]["type"] != "tool_use" || crossAsst[1]["id"] != "toolu_rt_1" {
			t.Fatalf("unexpected cross-model assistant blocks after filtering: %+v", crossAsst)
		}
	})

	t.Run("stop_reason_truncation_and_usage_without_cache_fields", func(t *testing.T) {
		t.Parallel()
		for _, stopReason := range []string{"max_tokens", "model_context_window_exceeded"} {
			srv := newAnthropicSSEServer(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				fl, _ := w.(http.Flusher)
				// Truncated tool_use JSON + omitted cache fields -> StopReasonLength & HasCacheBreakdown=false.
				writeAnthropicSSE(t, w, fl,
					sseFrame("message_start", `{"type":"message_start","message":{"usage":{"input_tokens":50,"output_tokens":1}}}`),
					sseFrame("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_trunc","name":"write"}}`),
					sseFrame("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"path\":\"unclosed"}}`),
					sseFrame("content_block_stop", `{"type":"content_block_stop","index":0}`),
					sseFrame("message_delta", fmt.Sprintf(`{"type":"message_delta","delta":{"stop_reason":%q},"usage":{"output_tokens":12}}`, stopReason)),
					sseFrame("message_stop", `{"type":"message_stop"}`),
				)
			})
			p := model.NewAnthropicMessagesProvider(model.WithAnthropicHTTPClient(srv.Client()))
			events, err := contract.CollectStream(context.Background(), p, &model.GenerateRequest{
				Model: claudeSonnetSpec(srv.URL), Messages: []model.Message{testkit.UserText("go")},
			})
			if err != nil {
				t.Fatalf("%s CollectStream: %v", stopReason, err)
			}
			var gotUsage *model.Usage
			for _, ev := range events {
				if ev.Type == model.StreamEventToolUseEnd || ev.Type == model.StreamEventError {
					t.Fatalf("%s: unexpected tool_use_end/error on truncated stream: %+v", stopReason, ev)
				}
				if ev.Type == model.StreamEventUsage {
					gotUsage = ev.Usage
				}
			}
			if gotUsage == nil || gotUsage.HasCacheBreakdown || gotUsage.UncachedInputTokens != 50 || gotUsage.OutputTokens != 12 {
				t.Fatalf("%s: Usage = %+v", stopReason, gotUsage)
			}
			if events[len(events)-1].Type != model.StreamEventDone || events[len(events)-1].StopReason != model.StopReasonLength {
				t.Fatalf("%s: last event = %+v, want StopReasonLength", stopReason, events[len(events)-1])
			}
		}
	})

	t.Run("fragmented_chunks_ping_and_no_arg_tool_use", func(t *testing.T) {
		t.Parallel()
		streamPayload := strings.Join([]string{
			sseFrame("message_start", `{"type":"message_start","message":{"usage":{"input_tokens":8,"cache_read_input_tokens":0,"cache_creation_input_tokens":0,"output_tokens":1}}}`),
			sseFrame("ping", `{"type":"ping"}`),
			sseFrame("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_pwd","name":"pwd","input":{}}}`),
			sseFrame("content_block_stop", `{"type":"content_block_stop","index":0}`),
			sseFrame("message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":3}}`),
			sseFrame("message_stop", `{"type":"message_stop"}`),
		}, "")
		srv := newAnthropicSSEServer(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fl, _ := w.(http.Flusher)
			for i := 0; i < len(streamPayload); i += 7 {
				end := min(i+7, len(streamPayload))
				_, _ = io.WriteString(w, streamPayload[i:end])
				if fl != nil {
					fl.Flush()
				}
			}
		})
		p := model.NewAnthropicMessagesProvider(model.WithAnthropicBaseURL(srv.URL), model.WithAnthropicHTTPClient(srv.Client()))
		spec := claudeSonnetSpec("")
		events, err := contract.CollectStream(context.Background(), p, &model.GenerateRequest{
			Model: spec, Messages: []model.Message{testkit.UserText("pwd")},
		})
		if err != nil {
			t.Fatalf("CollectStream: %v", err)
		}
		var endEv *model.StreamEvent
		for i := range events {
			if events[i].Type == model.StreamEventToolUseEnd {
				endEv = &events[i]
			}
		}
		if endEv == nil || string(endEv.ToolInput) != "{}" || events[len(events)-1].StopReason != model.StopReasonToolUse {
			t.Fatalf("unexpected events for fragmented no-arg tool_use: %+v", events)
		}
	})

	t.Run("ignores_global_http_client_timeout_during_slow_stream", func(t *testing.T) {
		t.Parallel()
		srv := newAnthropicSSEServer(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fl, _ := w.(http.Flusher)
			writeAnthropicSSE(t, w, fl,
				sseFrame("message_start", `{"type":"message_start","message":{"usage":{"input_tokens":3,"cache_read_input_tokens":0,"cache_creation_input_tokens":0,"output_tokens":1}}}`),
				sseFrame("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`),
				sseFrame("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"a"}}`),
			)
			time.Sleep(25 * time.Millisecond)
			writeAnthropicSSE(t, w, fl,
				sseFrame("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"b"}}`),
				sseFrame("content_block_stop", `{"type":"content_block_stop","index":0}`),
				sseFrame("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}`),
				sseFrame("message_stop", `{"type":"message_stop"}`),
			)
		})
		badClient := srv.Client()
		badClient.Timeout = 5 * time.Millisecond
		p := model.NewAnthropicMessagesProvider(
			model.WithAnthropicStreamConfig(model.StreamClientConfig{HTTPClient: badClient, IdleTimeout: 500 * time.Millisecond}),
		)
		events, err := contract.CollectStream(context.Background(), p, &model.GenerateRequest{
			Model: claudeSonnetSpec(srv.URL), Messages: []model.Message{testkit.UserText("slow")},
		})
		if err != nil || events[len(events)-1].StopReason != model.StopReasonStop {
			t.Fatalf("slow stream failed: err=%v events=%+v", err, events)
		}
	})
}

func TestAnthropicMessagesErrorsAndRetryIntegration(t *testing.T) {
	t.Parallel()

	t.Run("input_validation_errors", func(t *testing.T) {
		t.Parallel()
		var transportCalls atomic.Int32
		offlineClient := &http.Client{
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				transportCalls.Add(1)
				return nil, errors.New("unexpected outbound HTTP call during validation test")
			}),
		}
		p := model.NewAnthropicMessagesProvider(model.WithAnthropicHTTPClient(offlineClient))
		validSpec := claudeSonnetSpec("https://api.anthropic.com")
		badURLSpec := claudeSonnetSpec("https://api.anthropic.com")
		badURLSpec.BaseURL = "ftp://invalid"
		malformedURLSpec := claudeSonnetSpec("https://api.anthropic.com")
		malformedURLSpec.BaseURL = "https://user:secretpass@relay.example.com/%zz?token=leaked_query"
		overflowSpec := testkit.Spec("anthropic", model.WireAPIAnthropicMessages, "claude-sonnet-4-5")
		overflowSpec.BaseURL = "https://api.anthropic.com"
		overflowSpec.Reasoning = true
		overflowSpec.MaxOutput = 0
		overflowSpec.ThinkingLevelMap = testkit.ThinkingMap(map[model.ThinkingLevel]string{
			model.ThinkingLevelHigh: strconv.Itoa(math.MaxInt),
		})
		for _, tc := range []struct {
			name          string
			req           *model.GenerateRequest
			forbidSubstrs []string
		}{
			{name: "nil_req", req: nil},
			{name: "wrong_wire_api", req: &model.GenerateRequest{Model: testkit.Spec("openai", model.WireAPIOpenAICompletions, "gpt-5"), Messages: []model.Message{testkit.UserText("hi")}}},
			{name: "empty_model", req: &model.GenerateRequest{Model: testkit.Spec("anthropic", model.WireAPIAnthropicMessages, ""), Messages: []model.Message{testkit.UserText("hi")}}},
			{name: "bad_base_url", req: &model.GenerateRequest{Model: badURLSpec, Messages: []model.Message{testkit.UserText("hi")}}},
			{
				name:          "malformed_base_url_redacts_url",
				req:           &model.GenerateRequest{Model: malformedURLSpec, Messages: []model.Message{testkit.UserText("hi")}},
				forbidSubstrs: []string{"secretpass", "leaked_query", "relay.example.com"},
			},
			{name: "empty_messages", req: &model.GenerateRequest{Model: validSpec}},
			{name: "bad_tool_schema", req: &model.GenerateRequest{Model: validSpec, Messages: []model.Message{testkit.UserText("hi")}, Tools: []model.ToolDefinition{{Name: "t", Parameters: json.RawMessage("{")}}}},
			{name: "non_object_tool_schema", req: &model.GenerateRequest{Model: validSpec, Messages: []model.Message{testkit.UserText("hi")}, Tools: []model.ToolDefinition{{Name: "t", Parameters: json.RawMessage("[]")}}}},
			{
				name: "non_object_history_tool_input",
				req: &model.GenerateRequest{
					Model: validSpec,
					Messages: []model.Message{
						testkit.UserText("hi"),
						testkit.AssistantMsg(validSpec, model.StopReasonToolUse, testkit.ToolUseBlock("c1", "t", `[]`)),
						testkit.ToolResultMsg(testkit.ToolResultBlock("c1", "t", "ok")),
					},
				},
			},
			{
				name: "thinking_budget_overflow",
				req:  &model.GenerateRequest{Model: overflowSpec, Messages: []model.Message{testkit.UserText("hi")}, ThinkingLevel: model.ThinkingLevelHigh},
			},
		} {
			_, err := p.Stream(context.Background(), tc.req)
			if !errors.Is(err, model.ErrProviderInvalidInput) {
				t.Errorf("%s: err=%v, want ErrProviderInvalidInput", tc.name, err)
				continue
			}
			for _, bad := range tc.forbidSubstrs {
				if strings.Contains(err.Error(), bad) {
					t.Errorf("%s: error message leaked %q: %q", tc.name, bad, err.Error())
				}
			}
		}
		if got := transportCalls.Load(); got != 0 {
			t.Fatalf("expected 0 outbound HTTP calls for invalid inputs, got %d", got)
		}
	})

	t.Run("sse_error_classification_and_malformed_eof", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name      string
			frames    []string
			wantSent  error
			wantRetry bool
		}{
			{"overloaded", []string{sseFrame("error", `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`)}, model.ErrProviderUpstream, true},
			{"api_error", []string{sseFrame("error", `{"type":"error","error":{"type":"api_error","message":"Internal error"}}`)}, model.ErrProviderUpstream, true},
			{"timeout_error", []string{sseFrame("error", `{"type":"error","error":{"type":"timeout_error","message":"Timed out"}}`)}, model.ErrProviderTimeout, true},
			{"rate_limit", []string{sseFrame("error", `{"type":"error","error":{"type":"rate_limit_error","message":"Too fast sk-live1234567890"}}`)}, model.ErrProviderRateLimited, true},
			{"auth_error", []string{sseFrame("error", `{"type":"error","error":{"type":"authentication_error","message":"Bad key"}}`)}, model.ErrProviderAuth, false},
			{"bad_json_frame", []string{"event: message_start\ndata: {broken\n\n"}, model.ErrProviderStream, false},
			{"unclosed_tool_use_at_message_stop", []string{
				sseFrame("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"t1","name":"read"}}`),
				sseFrame("message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"}}`),
				sseFrame("message_stop", `{"type":"message_stop"}`),
			}, model.ErrProviderStream, false},
			{"invalid_tool_json_non_truncated", []string{
				sseFrame("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"t1","name":"read"}}`),
				sseFrame("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{bad"}}`),
				sseFrame("content_block_stop", `{"type":"content_block_stop","index":0}`),
				sseFrame("message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"}}`),
				sseFrame("message_stop", `{"type":"message_stop"}`),
			}, model.ErrProviderStream, false},
			{"non_object_tool_json_delta", []string{
				sseFrame("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"t1","name":"read"}}`),
				sseFrame("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"[]"}}`),
				sseFrame("content_block_stop", `{"type":"content_block_stop","index":0}`),
				sseFrame("message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"}}`),
				sseFrame("message_stop", `{"type":"message_stop"}`),
			}, model.ErrProviderStream, false},
			{"non_object_tool_initial_input", []string{
				sseFrame("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"t1","name":"read","input":[]}}`),
				sseFrame("content_block_stop", `{"type":"content_block_stop","index":0}`),
				sseFrame("message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"}}`),
				sseFrame("message_stop", `{"type":"message_stop"}`),
			}, model.ErrProviderStream, false},
			{"premature_eof", []string{sseFrame("ping", `{"type":"ping"}`)}, model.ErrProviderNetwork, true},
		} {
			srv := newAnthropicSSEServer(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				fl, _ := w.(http.Flusher)
				writeAnthropicSSE(t, w, fl, tc.frames...)
			})
			p := model.NewAnthropicMessagesProvider(model.WithAnthropicHTTPClient(srv.Client()))
			events, err := contract.CollectStream(context.Background(), p, &model.GenerateRequest{
				Model: claudeSonnetSpec(srv.URL), Messages: []model.Message{testkit.UserText("hi")},
			})
			if err != nil || len(events) == 0 {
				t.Fatalf("%s: err=%v events=%+v", tc.name, err, events)
			}
			for _, ev := range events {
				if ev.Type == model.StreamEventToolUseEnd {
					t.Fatalf("%s: unexpected StreamEventToolUseEnd: %+v", tc.name, ev)
				}
			}
			last := events[len(events)-1]
			if last.Type != model.StreamEventError || !errors.Is(last.Err, tc.wantSent) || model.IsRetryableError(last.Err) != tc.wantRetry {
				t.Fatalf("%s: last=%+v (err=%v retry=%v)", tc.name, last, last.Err, model.IsRetryableError(last.Err))
			}
			if strings.Contains(last.Error, "sk-live1234567890") {
				t.Fatalf("%s: leaked secret in error text: %q", tc.name, last.Error)
			}
		}
	})

	t.Run("stream_buffer_and_active_block_bounds", func(t *testing.T) {
		t.Parallel()
		t.Run("cumulative_buffer_limit", func(t *testing.T) {
			t.Parallel()
			srv := newAnthropicSSEServer(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				fl, _ := w.(http.Flusher)
				frames := []string{
					sseFrame("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"t1","name":"write"}}`),
				}
				chunk := strings.Repeat("a", 40)
				for range 6 {
					frames = append(frames, sseFrame("content_block_delta", fmt.Sprintf(`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":%q}}`, chunk)))
				}
				writeAnthropicSSE(t, w, fl, frames...)
			})
			p := model.NewAnthropicMessagesProvider(model.WithAnthropicStreamConfig(model.StreamClientConfig{
				HTTPClient: srv.Client(), MaxSSEEventBytes: 200,
			}))
			events, err := contract.CollectStream(context.Background(), p, &model.GenerateRequest{
				Model: claudeSonnetSpec(srv.URL), Messages: []model.Message{testkit.UserText("hi")},
			})
			if err != nil || len(events) == 0 || events[len(events)-1].Type != model.StreamEventError || !errors.Is(events[len(events)-1].Err, model.ErrProviderStream) {
				t.Fatalf("expected ErrProviderStream on cumulative buffer overflow, err=%v events=%+v", err, events)
			}
		})

		t.Run("redacted_thinking_buffer_limit", func(t *testing.T) {
			t.Parallel()
			for _, tc := range []struct {
				name       string
				maxBytes   int
				frames     []string
				wantTypes  []model.StreamEventType
				wantErrEvt bool
			}{
				{
					name:     "cumulative_reserveBuffer_thinking_then_redacted",
					maxBytes: 240,
					frames: []string{
						sseFrame("content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","signature":%q}}`, strings.Repeat("s", 120))),
						sseFrame("content_block_stop", `{"type":"content_block_stop","index":0}`),
						sseFrame("content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":1,"content_block":{"type":"redacted_thinking","data":%q}}`, strings.Repeat("r", 130))),
					},
					wantTypes:  []model.StreamEventType{model.StreamEventThinkingSignature, model.StreamEventError},
					wantErrEvt: true,
				},
				{
					name:     "cumulative_reserveBuffer_redacted_then_thinking",
					maxBytes: 240,
					frames: []string{
						sseFrame("content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":0,"content_block":{"type":"redacted_thinking","data":%q}}`, strings.Repeat("r", 120))),
						sseFrame("content_block_stop", `{"type":"content_block_stop","index":0}`),
						sseFrame("content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":1,"content_block":{"type":"thinking","signature":%q}}`, strings.Repeat("s", 130))),
					},
					wantTypes:  []model.StreamEventType{model.StreamEventRedactedThinking, model.StreamEventError},
					wantErrEvt: true,
				},
				{
					name:     "single_oversized_redacted_thinking_frame",
					maxBytes: 200,
					frames: []string{
						sseFrame("content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":0,"content_block":{"type":"redacted_thinking","data":%q}}`, strings.Repeat("x", 220))),
					},
					wantTypes:  []model.StreamEventType{model.StreamEventError},
					wantErrEvt: true,
				},
			} {
				t.Run(tc.name, func(t *testing.T) {
					t.Parallel()
					srv := newAnthropicSSEServer(t, func(w http.ResponseWriter, _ *http.Request) {
						w.Header().Set("Content-Type", "text/event-stream")
						fl, _ := w.(http.Flusher)
						writeAnthropicSSE(t, w, fl, tc.frames...)
					})
					p := model.NewAnthropicMessagesProvider(model.WithAnthropicStreamConfig(model.StreamClientConfig{
						HTTPClient: srv.Client(), MaxSSEEventBytes: tc.maxBytes,
					}))
					events, err := contract.CollectStream(context.Background(), p, &model.GenerateRequest{
						Model: claudeSonnetSpec(srv.URL), Messages: []model.Message{testkit.UserText("hi")},
					})
					if err != nil {
						t.Fatalf("unexpected pre-stream err=%v", err)
					}
					gotTypes := make([]model.StreamEventType, len(events))
					for i, ev := range events {
						gotTypes[i] = ev.Type
					}
					if !reflect.DeepEqual(gotTypes, tc.wantTypes) {
						t.Fatalf("event types = %v, want %v (events=%+v)", gotTypes, tc.wantTypes, events)
					}
					if tc.wantErrEvt && !errors.Is(events[len(events)-1].Err, model.ErrProviderStream) {
						t.Fatalf("terminal error = %v, want ErrProviderStream", events[len(events)-1].Err)
					}
				})
			}
		})

		t.Run("active_blocks_limit", func(t *testing.T) {
			t.Parallel()
			srv := newAnthropicSSEServer(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				fl, _ := w.(http.Flusher)
				frames := make([]string, 0, 258)
				for i := range 257 {
					frames = append(frames, sseFrame("content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":{"type":"text","text":""}}`, i)))
				}
				writeAnthropicSSE(t, w, fl, frames...)
			})
			p := model.NewAnthropicMessagesProvider(model.WithAnthropicHTTPClient(srv.Client()))
			events, err := contract.CollectStream(context.Background(), p, &model.GenerateRequest{
				Model: claudeSonnetSpec(srv.URL), Messages: []model.Message{testkit.UserText("hi")},
			})
			if err != nil || len(events) == 0 || events[len(events)-1].Type != model.StreamEventError || !errors.Is(events[len(events)-1].Err, model.ErrProviderStream) {
				t.Fatalf("expected ErrProviderStream on active block overflow, err=%v events=%+v", err, events)
			}
		})
	})

	t.Run("retry_provider_retries_pre_first_overloaded_and_not_midstream", func(t *testing.T) {
		t.Parallel()
		var preAttempts atomic.Int32
		preSrv := newAnthropicSSEServer(t, func(w http.ResponseWriter, _ *http.Request) {
			switch preAttempts.Add(1) {
			case 1:
				w.Header().Set("Retry-After", "0.002")
				http.Error(w, `{"type":"error","error":{"type":"rate_limit_error","message":"limit"}}`, http.StatusTooManyRequests)
			case 2:
				w.Header().Set("Content-Type", "text/event-stream")
				fl, _ := w.(http.Flusher)
				writeAnthropicSSE(t, w, fl, sseFrame("error", `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`))
			default:
				w.Header().Set("Content-Type", "text/event-stream")
				fl, _ := w.(http.Flusher)
				writeAnthropicSSE(t, w, fl,
					sseFrame("message_start", `{"type":"message_start","message":{"usage":{"input_tokens":5,"cache_read_input_tokens":0,"cache_creation_input_tokens":0,"output_tokens":1}}}`),
					sseFrame("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`),
					sseFrame("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"recovered"}}`),
					sseFrame("content_block_stop", `{"type":"content_block_stop","index":0}`),
					sseFrame("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}`),
					sseFrame("message_stop", `{"type":"message_stop"}`),
				)
			}
		})
		rp := model.NewRetryProvider(
			model.NewAnthropicMessagesProvider(model.WithAnthropicHTTPClient(preSrv.Client())),
			model.WithMaxRetries(3), model.WithRetryBaseDelay(time.Millisecond),
		)
		events, err := contract.CollectStream(context.Background(), rp, &model.GenerateRequest{
			Model: claudeSonnetSpec(preSrv.URL), Messages: []model.Message{testkit.UserText("hi")},
		})
		if err != nil || preAttempts.Load() != 3 || events[len(events)-1].Type != model.StreamEventDone {
			t.Fatalf("pre-first retry failed: attempts=%d err=%v events=%+v", preAttempts.Load(), err, events)
		}

		// Mid-stream failure after text_delta must never be retried.
		var midAttempts atomic.Int32
		midSrv := newAnthropicSSEServer(t, func(w http.ResponseWriter, _ *http.Request) {
			midAttempts.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			fl, _ := w.(http.Flusher)
			writeAnthropicSSE(t, w, fl,
				sseFrame("message_start", `{"type":"message_start","message":{"usage":{"input_tokens":5,"cache_read_input_tokens":0,"cache_creation_input_tokens":0,"output_tokens":1}}}`),
				sseFrame("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`),
				sseFrame("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"partial"}}`),
				sseFrame("error", `{"type":"error","error":{"type":"overloaded_error","message":"mid-stream boom"}}`),
			)
		})
		midRP := model.NewRetryProvider(
			model.NewAnthropicMessagesProvider(model.WithAnthropicHTTPClient(midSrv.Client())),
			model.WithMaxRetries(3), model.WithRetryBaseDelay(time.Millisecond),
		)
		midEvents, err := contract.CollectStream(context.Background(), midRP, &model.GenerateRequest{
			Model: claudeSonnetSpec(midSrv.URL), Messages: []model.Message{testkit.UserText("hi")},
		})
		if err != nil || midAttempts.Load() != 1 || midEvents[len(midEvents)-1].Type != model.StreamEventError {
			t.Fatalf("mid-stream must not retry: attempts=%d err=%v events=%+v", midAttempts.Load(), err, midEvents)
		}
	})
}
