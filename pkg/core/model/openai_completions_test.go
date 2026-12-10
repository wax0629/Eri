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
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wax0629/eri/internal/testkit"
	"github.com/wax0629/eri/internal/testkit/contract"
	"github.com/wax0629/eri/pkg/core/model"
)

type capturedHTTPReq struct {
	Path, RequestURI, Query string
	Header                  http.Header
	Body                    map[string]any
}

func captureRequest(t *testing.T, cfg model.OpenAICompletionsConfig, req *model.GenerateRequest) capturedHTTPReq {
	t.Helper()
	var mu sync.Mutex
	var got capturedHTTPReq
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var decoded map[string]any
		_ = json.Unmarshal(raw, &decoded)
		mu.Lock()
		got = capturedHTTPReq{Path: r.URL.Path, RequestURI: r.RequestURI, Query: r.URL.RawQuery, Header: r.Header.Clone(), Body: decoded}
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)

	if req.Model.BaseURL != "" && strings.HasPrefix(req.Model.BaseURL, "MOCK") {
		req.Model.BaseURL = strings.Replace(req.Model.BaseURL, "MOCK", srv.URL, 1)
	}
	orig := req.Clone()
	events, err := contract.CollectStream(context.Background(), newOpenAIProvider(srv, cfg), req)
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	if len(events) == 0 || events[len(events)-1].Type != model.StreamEventDone {
		t.Fatalf("unexpected events: %+v", events)
	}
	if !reflect.DeepEqual(req, orig) {
		t.Fatal("Stream mutated GenerateRequest")
	}
	mu.Lock()
	defer mu.Unlock()
	return got
}

func TestOpenAICompletionsCompatThinkingAndTransform(t *testing.T) {
	t.Parallel()

	reasoningSpec := func(offParam string, compat *model.CompatConfig) model.ModelSpec {
		spec := testkit.Spec("openai", model.WireAPIOpenAICompletions, "gpt-5")
		spec.Reasoning = true
		spec.DefaultThinking = model.ThinkingLevelMedium
		spec.ThinkingLevelMap = testkit.ThinkingMap(map[model.ThinkingLevel]string{
			model.ThinkingLevelOff:    offParam,
			model.ThinkingLevelLow:    "low",
			model.ThinkingLevelMedium: "medium",
			model.ThinkingLevelHigh:   "high",
			model.ThinkingLevelXHigh:  "extra_high",
		}, model.ThinkingLevelMax, model.ThinkingLevelUltra)
		spec.Compat = compat
		return spec
	}

	t.Run("compat_defaults_and_overrides", func(t *testing.T) {
		t.Parallel()
		reqDefault := newBaseOpenAIReq()
		reqDefault.MaxTokens = 1024
		reqDefault.Temperature = testkit.Ptr(0.2)
		reqDefault.StopSequences = []string{"END"}
		got := captureRequest(t, model.OpenAICompletionsConfig{Auth: model.NewBearerAuthProvider("sk-test-token")}, reqDefault)
		if got.Path != "/v1/chat/completions" || got.Header.Get("Authorization") != "Bearer sk-test-token" {
			t.Fatalf("path=%q auth=%q", got.Path, got.Header.Get("Authorization"))
		}
		msgs := got.Body["messages"].([]any)
		if msgs[0].(map[string]any)["role"] != "system" {
			t.Fatalf("default system role = %v", msgs[0])
		}
		if _, hasStore := got.Body["store"]; hasStore {
			t.Fatalf("default store should be omitted, got %v", got.Body["store"])
		}
		if so, ok := got.Body["stream_options"].(map[string]any); !ok || so["include_usage"] != true {
			t.Fatalf("stream_options = %v", got.Body["stream_options"])
		}
		if got.Body["max_tokens"] != float64(1024) || got.Body["temperature"] != 0.2 {
			t.Fatalf("max_tokens/temperature = %v / %v", got.Body["max_tokens"], got.Body["temperature"])
		}

		reqOverride := newBaseOpenAIReq()
		reqOverride.MaxTokens = 2048
		reqOverride.Model.BaseURL = "MOCK/openai/deployments/tenant%2Fd1?api-version=2024-10-21"
		reqOverride.Model.Compat = &model.CompatConfig{
			SupportsStore:            testkit.Ptr(true),
			SupportsDeveloperRole:    testkit.Ptr(true),
			SupportsUsageInStreaming: testkit.Ptr(false),
			MaxTokensField:           "max_completion_tokens",
			Headers:                  map[string]string{"X-Relay": "model-v2"},
		}
		got2 := captureRequest(t, model.OpenAICompletionsConfig{
			Auth: model.NewAPIKeyAuthProvider("api-key", "azure-secret"),
			Compat: &model.CompatConfig{
				SupportsStore: testkit.Ptr(false),
				Headers:       map[string]string{"X-Base": "p1", "X-Relay": "base-v1"},
			},
		}, reqOverride)
		if got2.RequestURI != "/openai/deployments/tenant%2Fd1/chat/completions?api-version=2024-10-21" || got2.Query != "api-version=2024-10-21" {
			t.Fatalf("endpoint requestURI=%q path=%q query=%q", got2.RequestURI, got2.Path, got2.Query)
		}
		if got2.Header.Get("api-key") != "azure-secret" || got2.Header.Get("X-Base") != "p1" || got2.Header.Get("X-Relay") != "model-v2" {
			t.Fatalf("headers = %v", got2.Header)
		}
		msgs2 := got2.Body["messages"].([]any)
		if msgs2[0].(map[string]any)["role"] != "developer" || got2.Body["store"] != false {
			t.Fatalf("developer/store = %v / %v", msgs2[0], got2.Body["store"])
		}
		if _, hasSO := got2.Body["stream_options"]; hasSO {
			t.Fatalf("stream_options should be omitted when SupportsUsageInStreaming=false")
		}
		if _, hasMT := got2.Body["max_tokens"]; hasMT || got2.Body["max_completion_tokens"] != float64(2048) {
			t.Fatalf("max tokens fields: max_tokens=%v max_completion_tokens=%v", got2.Body["max_tokens"], got2.Body["max_completion_tokens"])
		}
	})

	t.Run("thinking_mapping_clamp_and_formats", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name    string
			spec    model.ModelSpec
			level   model.ThinkingLevel
			wantKey string
			wantVal any
		}{
			{"clamp_ultra_to_xhigh_custom_field", reasoningSpec("none", &model.CompatConfig{ReasoningEffortField: "effort_level"}), model.ThinkingLevelUltra, "effort_level", "extra_high"},
			{"default_thinking_used_when_empty", reasoningSpec("none", nil), "", "reasoning_effort", "medium"},
			{"explicit_off_sends_none_when_mapped", reasoningSpec("none", nil), model.ThinkingLevelOff, "reasoning_effort", "none"},
			{"explicit_off_omitted_when_mapped_off", reasoningSpec("off", nil), model.ThinkingLevelOff, "reasoning_effort", nil},
			{"suppressed_by_compat", reasoningSpec("none", &model.CompatConfig{SupportsReasoningEffort: testkit.Ptr(false)}), model.ThinkingLevelHigh, "reasoning_effort", nil},
			{"non_reasoning_model_omits_effort", testkit.Spec("openai", model.WireAPIOpenAICompletions, "gpt-4.1"), model.ThinkingLevelHigh, "reasoning_effort", nil},
			{"thinking_format_none_omits", reasoningSpec("none", &model.CompatConfig{ThinkingFormat: "none"}), model.ThinkingLevelHigh, "reasoning_effort", nil},
			{"openrouter_active", reasoningSpec("off", &model.CompatConfig{ThinkingFormat: "openrouter"}), model.ThinkingLevelHigh, "reasoning", map[string]any{"effort": "high"}},
			{"openrouter_off", reasoningSpec("off", &model.CompatConfig{ThinkingFormat: "openrouter"}), model.ThinkingLevelOff, "reasoning", map[string]any{"enabled": false}},
			{"anthropic_active_level_budget", reasoningSpec("off", &model.CompatConfig{ThinkingFormat: "anthropic"}), model.ThinkingLevelHigh, "thinking", map[string]any{"type": "enabled", "budget_tokens": float64(16384)}},
			{"anthropic_off", reasoningSpec("off", &model.CompatConfig{ThinkingFormat: "anthropic"}), model.ThinkingLevelOff, "thinking", map[string]any{"type": "disabled"}},
			{"zai_active", reasoningSpec("off", &model.CompatConfig{ThinkingFormat: "zai"}), model.ThinkingLevelLow, "thinking", map[string]any{"type": "enabled"}},
			{"zai_off", reasoningSpec("off", &model.CompatConfig{ThinkingFormat: "zai"}), model.ThinkingLevelOff, "thinking", map[string]any{"type": "disabled"}},
			{"qwen_active", reasoningSpec("off", &model.CompatConfig{ThinkingFormat: "qwen"}), model.ThinkingLevelLow, "enable_thinking", true},
			{"qwen_off", reasoningSpec("off", &model.CompatConfig{ThinkingFormat: "qwen"}), model.ThinkingLevelOff, "enable_thinking", false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				req := &model.GenerateRequest{Model: tc.spec, ThinkingLevel: tc.level, Messages: []model.Message{testkit.UserText("hi")}}
				got := captureRequest(t, model.OpenAICompletionsConfig{}, req)
				if !reflect.DeepEqual(got.Body[tc.wantKey], tc.wantVal) {
					t.Fatalf("body[%q] = %#v, want %#v (body=%v)", tc.wantKey, got.Body[tc.wantKey], tc.wantVal, got.Body)
				}
			})
		}

		numSpec := reasoningSpec("off", &model.CompatConfig{ThinkingFormat: "anthropic"})
		numSpec.ThinkingLevelMap[model.ThinkingLevelMedium] = testkit.Ptr("12000")
		gotNum := captureRequest(t, model.OpenAICompletionsConfig{}, &model.GenerateRequest{
			Model: numSpec, ThinkingLevel: model.ThinkingLevelMedium, Messages: []model.Message{testkit.UserText("hi")},
		})
		if !reflect.DeepEqual(gotNum.Body["thinking"], map[string]any{"type": "enabled", "budget_tokens": float64(12000)}) {
			t.Fatalf("numeric anthropic thinking = %#v", gotNum.Body["thinking"])
		}

		// When a requested level clamps down to off (model supports only off and high), emit explicit disable.
		clampedOffSpec := testkit.Spec("qwen", model.WireAPIOpenAICompletions, "qwen3-max")
		clampedOffSpec.Reasoning = true
		clampedOffSpec.ThinkingLevelMap = testkit.ThinkingMap(map[model.ThinkingLevel]string{
			model.ThinkingLevelOff:  "off",
			model.ThinkingLevelHigh: "high",
		}, model.ThinkingLevelLow, model.ThinkingLevelMedium, model.ThinkingLevelXHigh, model.ThinkingLevelMax, model.ThinkingLevelUltra)
		clampedOffSpec.Compat = &model.CompatConfig{ThinkingFormat: "qwen"}
		gotClamped := captureRequest(t, model.OpenAICompletionsConfig{}, &model.GenerateRequest{
			Model: clampedOffSpec, ThinkingLevel: model.ThinkingLevelLow, Messages: []model.Message{testkit.UserText("hi")},
		})
		if gotClamped.Body["enable_thinking"] != false {
			t.Fatalf("clamped-to-off enable_thinking = %#v, want false", gotClamped.Body["enable_thinking"])
		}
	})

	t.Run("transform_messages_immutability_and_wire_encoding", func(t *testing.T) {
		t.Parallel()
		target := testkit.Spec("deepseek", model.WireAPIOpenAICompletions, "deepseek-reasoner")
		claude := testkit.Spec("anthropic", model.WireAPIAnthropicMessages, "claude-sonnet-4-5")
		longID := "tool|very_long_cross_vendor_id_" + strings.Repeat("x", 30)

		req := &model.GenerateRequest{
			Model: target,
			Tools: []model.ToolDefinition{{Name: "ping"}},
			Messages: []model.Message{
				testkit.UserMsg(testkit.TextBlock("inspect"), testkit.MediaBlock("image/png", "", []byte{1, 2, 3})),
				testkit.AssistantMsg(claude, model.StopReasonToolUse,
					testkit.ThinkingBlock("cross-model plan", "sig_claude"),
					testkit.ToolUseBlock(longID, "read", `{"path":"a.go"}`),
					testkit.ToolUseBlock("orphan_call", "grep", ""),
				),
				testkit.ToolResultMsg(testkit.ToolResultBlock(longID, "read", "contents")),
				testkit.AssistantMsg(claude, model.StopReasonAborted, testkit.TextBlock("aborted partial")),
				testkit.AssistantMsg(target, model.StopReasonStop,
					testkit.ThinkingBlock("same-model reasoning", ""),
					testkit.TextBlock("done"),
				),
			},
		}
		got := captureRequest(t, model.OpenAICompletionsConfig{}, req)
		msgs := got.Body["messages"].([]any)
		if len(msgs) != 5 {
			t.Fatalf("encoded messages len = %d, want 5: %#v", len(msgs), msgs)
		}
		userParts := msgs[0].(map[string]any)["content"].([]any)
		if len(userParts) != 2 || !strings.HasPrefix(userParts[1].(map[string]any)["image_url"].(map[string]any)["url"].(string), "data:image/png;base64,") {
			t.Fatalf("multimodal user parts = %#v", userParts)
		}
		asst1 := msgs[1].(map[string]any)
		if asst1["content"] != "cross-model plan" || asst1["reasoning_content"] != nil {
			t.Fatalf("cross-model thinking must downgrade to text content, got %#v", asst1)
		}
		normID := asst1["tool_calls"].([]any)[0].(map[string]any)["id"].(string)
		if len(normID) > 40 || normID == longID || msgs[2].(map[string]any)["tool_call_id"] != normID {
			t.Fatalf("tool_call_id mismatch: norm=%q toolMsg=%#v", normID, msgs[2])
		}
		if msgs[3].(map[string]any)["tool_call_id"] != "orphan_call" || msgs[3].(map[string]any)["content"] != "No result provided" {
			t.Fatalf("synthetic orphan tool result missing: %#v", msgs[3])
		}
		asst2 := msgs[4].(map[string]any)
		if asst2["reasoning_content"] != "same-model reasoning" || asst2["content"] != "done" {
			t.Fatalf("same-model reasoning_content = %#v", asst2)
		}
		tools := got.Body["tools"].([]any)
		if tools[0].(map[string]any)["function"].(map[string]any)["parameters"].(map[string]any)["type"] != "object" {
			t.Fatalf("default tool schema missing: %#v", tools)
		}
	})
}

func TestOpenAICompletionsStreamingUsageToolsAndStopReasons(t *testing.T) {
	t.Parallel()

	t.Run("fragmented_sse_reasoning_and_interleaved_tools", func(t *testing.T) {
		t.Parallel()
		frames := []string{
			": keep-alive\r\n\r\n",
			"data: {\"choices\":[{\"index\":0,\"delta\":{\"reasoning_content\":\"思考中...\"}}]}\r\n\r\n",
			"data: {\"choices\":[{\"index\":1,\"delta\":{\"content\":\"IGNORED_CHOICE_1\"},\"finish_reason\":\"length\"}]}\r\n\r\n",
			"data: {\"choices\":[{\"index\":0,\"delta\":{\"reasoning\":\" step2\"}}]}\r\n\r\n",
			"data: {\"choices\":[{\"index\":0,\"delta\":{\"reasoning_text\":\" step3\",\"content\":\"准备调用\"}}]}\r\n\r\n",
			"data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_a\",\"function\":{\"arguments\":\"{\\\"path\\\":\"}}]}}]}\r\n\r\n",
			"data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":1,\"id\":\"call_b\",\"function\":{\"name\":\"grep\",\"arguments\":\"{\\\"q\\\":\"}}]}}]}\r\n\r\n",
			"data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_a\",\"function\":{\"name\":\"read\",\"arguments\":\"\\\"a.go\\\"}\"}}]}}]}\r\n\r\n",
			"data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":1,\"id\":\"call_b\",\"function\":{\"name\":\"grep\",\"arguments\":\"\\\"hi\\\"}\"}}]}}]}\r\n\r\n",
			"data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":2,\"function\":{\"name\":\"pwd\",\"arguments\":\"\"}}]},\"finish_reason\":\"tool_calls\"}]}\r\n\r\n",
			"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":1000,\"completion_tokens\":300,\"prompt_tokens_details\":{\"cached_tokens\":800},\"completion_tokens_details\":{\"reasoning_tokens\":200}}}\r\n\r\n",
			"data: [DONE]\r\n\r\n",
		}
		srv := openAISSEServer(t, frames, 3)
		events, err := contract.CollectStream(context.Background(), newOpenAIProvider(srv, model.OpenAICompletionsConfig{}), newBaseOpenAIReq())
		if err != nil {
			t.Fatalf("CollectStream failed: %v", err)
		}
		var thinking, text strings.Builder
		ended := map[string]string{}
		toolSeq := map[string][]model.StreamEventType{}
		toolDeltas := map[string]string{}
		var endedOrder []string
		var gotUsage *model.Usage
		for _, ev := range events {
			switch ev.Type {
			case model.StreamEventThinkingDelta:
				thinking.WriteString(ev.Delta)
			case model.StreamEventTextDelta:
				text.WriteString(ev.Delta)
			case model.StreamEventToolUseStart:
				toolSeq[ev.ToolUseID] = append(toolSeq[ev.ToolUseID], ev.Type)
			case model.StreamEventToolUseDelta:
				toolSeq[ev.ToolUseID] = append(toolSeq[ev.ToolUseID], ev.Type)
				toolDeltas[ev.ToolUseID] += ev.Delta
			case model.StreamEventToolUseEnd:
				toolSeq[ev.ToolUseID] = append(toolSeq[ev.ToolUseID], ev.Type)
				ended[ev.ToolUseID] = fmt.Sprintf("%s:%s", ev.ToolName, string(ev.ToolInput))
				endedOrder = append(endedOrder, ev.ToolUseID)
			case model.StreamEventUsage:
				gotUsage = ev.Usage
			}
		}
		if thinking.String() != "思考中... step2 step3" || text.String() != "准备调用" {
			t.Fatalf("thinking=%q text=%q", thinking.String(), text.String())
		}
		if !reflect.DeepEqual(endedOrder, []string{"call_a", "call_b", "call_2"}) ||
			ended["call_a"] != `read:{"path":"a.go"}` || ended["call_b"] != `grep:{"q":"hi"}` || ended["call_2"] != `pwd:{}` {
			t.Fatalf("tools endedOrder=%v ended=%v", endedOrder, ended)
		}
		wantStartDeltaEnd := []model.StreamEventType{model.StreamEventToolUseStart, model.StreamEventToolUseDelta, model.StreamEventToolUseDelta, model.StreamEventToolUseEnd}
		if !reflect.DeepEqual(toolSeq["call_a"], wantStartDeltaEnd) || toolDeltas["call_a"] != `{"path":"a.go"}` ||
			!reflect.DeepEqual(toolSeq["call_b"], wantStartDeltaEnd) || toolDeltas["call_b"] != `{"q":"hi"}` ||
			!reflect.DeepEqual(toolSeq["call_2"], []model.StreamEventType{model.StreamEventToolUseStart, model.StreamEventToolUseEnd}) {
			t.Fatalf("tool sequences=%v deltas=%v", toolSeq, toolDeltas)
		}
		if want := testkit.UsageWithCache(200, 800, 0, 100, 200); !reflect.DeepEqual(gotUsage, want) {
			t.Fatalf("usage = %+v, want %+v", gotUsage, want)
		}
		if last := events[len(events)-1]; last.Type != model.StreamEventDone || last.StopReason != model.StopReasonToolUse {
			t.Fatalf("final event = %+v, want done/toolUse", last)
		}
	})

	t.Run("usage_five_bucket_variants", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name, usageJSON string
			want            *model.Usage
		}{
			{"no_cache_breakdown", `{"prompt_tokens":500,"completion_tokens":120}`, testkit.UsageNoCache(500, 120, 0)},
			{"explicit_zero_cache_hit", `{"prompt_tokens":500,"completion_tokens":120,"prompt_tokens_details":{"cached_tokens":0}}`, testkit.UsageWithCache(500, 0, 0, 120, 0)},
			{"deepseek_prompt_cache_hit_tokens", `{"prompt_tokens":500,"completion_tokens":80,"prompt_cache_hit_tokens":300,"completion_tokens_details":{"reasoning_tokens":50}}`, testkit.UsageWithCache(200, 300, 0, 30, 50)},
		} {
			t.Run(tc.name, func(t *testing.T) {
				srv := openAISSEServer(t, []string{
					`data: {"choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":"stop"}]}` + "\n\n",
					`data: {"choices":[],"usage":` + tc.usageJSON + "}\n\n",
					"data: [DONE]\n\n",
				}, 0)
				events, err := contract.CollectStream(context.Background(), newOpenAIProvider(srv, model.OpenAICompletionsConfig{}), newBaseOpenAIReq())
				if err != nil {
					t.Fatalf("CollectStream error: %v", err)
				}
				var got *model.Usage
				for _, ev := range events {
					if ev.Type == model.StreamEventUsage {
						got = ev.Usage
					}
				}
				if !reflect.DeepEqual(got, tc.want) {
					t.Fatalf("usage = %+v, want %+v", got, tc.want)
				}
			})
		}
	})

	t.Run("finish_reason_five_states_and_length_truncation_invariant", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name   string
			frames []string
			want   model.StopReason
			check  func(t *testing.T, events []model.StreamEvent)
		}{
			{"stop_without_done_on_eof", []string{"data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\n"}, model.StopReasonStop, nil},
			{"length_text_truncation", []string{"data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"cut\"},\"finish_reason\":\"length\"}]}\n\n", "data: [DONE]\n\n"}, model.StopReasonLength, nil},
			// Issue #5 §3.2 Invariant #1: truncated tool_use preserves StopReasonLength and valid JSON events.
			{"length_truncated_tool_use", []string{
				"data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_trunc\",\"function\":{\"name\":\"write\",\"arguments\":\"{\\\"content\\\":\\\"unterminated\"}}]}}]}\n\n",
				"data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":1,\"id\":\"call_partial\"}]},\"finish_reason\":\"length\"}]}\n\n",
				"data: [DONE]\n\n",
			}, model.StopReasonLength, func(t *testing.T, events []model.StreamEvent) {
				var ends []model.StreamEvent
				for _, ev := range events {
					if ev.Type == model.StreamEventToolUseEnd {
						ends = append(ends, ev)
					}
				}
				if len(ends) != 1 || ends[0].ToolUseID != "call_trunc" || string(ends[0].ToolInput) != "{}" {
					t.Fatalf("truncated tool ends = %+v, want single call_trunc with {}", ends)
				}
			}},
			{"aborted_incomplete_tool_use", []string{
				"data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_ab\",\"function\":{\"name\":\"write\",\"arguments\":\"{\\\"k\\\":\\\"cut\"}}]},\"finish_reason\":\"aborted\"}]}\n\n",
				"data: [DONE]\n\n",
			}, model.StopReasonAborted, nil},
			{"content_filter_incomplete_tool_use", []string{
				"data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_cf\",\"function\":{\"name\":\"write\",\"arguments\":\"{\\\"k\\\":\\\"cut\"}}]},\"finish_reason\":\"content_filter\"}]}\n\n",
				"data: [DONE]\n\n",
			}, model.StopReasonError, nil},
			{"legacy_function_call", []string{
				"data: {\"choices\":[{\"index\":0,\"delta\":{\"function_call\":{\"name\":\"lookup\",\"arguments\":\"{\\\"k\\\":\"}}}]}\n\n",
				"data: {\"choices\":[{\"index\":0,\"delta\":{\"function_call\":{\"arguments\":\"1}\"}},\"finish_reason\":\"function_call\"}]}\n\n",
				"data: [DONE]\n\n",
			}, model.StopReasonToolUse, func(t *testing.T, events []model.StreamEvent) {
				var end *model.StreamEvent
				for i := range events {
					if events[i].Type == model.StreamEventToolUseEnd {
						end = &events[i]
					}
				}
				if end == nil || end.ToolUseID != "call_0" || end.ToolName != "lookup" || string(end.ToolInput) != `{"k":1}` {
					t.Fatalf("legacy function_call end = %+v", end)
				}
			}},
			{"fallback_tool_id_avoids_collision", []string{
				"data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"function\":{\"name\":\"a\",\"arguments\":\"{}\"}}]}}]}\n\n",
				"data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":1,\"function\":{\"name\":\"b\",\"arguments\":\"{}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n",
				"data: [DONE]\n\n",
			}, model.StopReasonToolUse, func(t *testing.T, events []model.StreamEvent) {
				var ids []string
				for _, ev := range events {
					if ev.Type == model.StreamEventToolUseEnd {
						ids = append(ids, ev.ToolUseID)
					}
				}
				if !reflect.DeepEqual(ids, []string{"call_1", "call_1_1"}) {
					t.Fatalf("tool end ids = %v, want [call_1 call_1_1]", ids)
				}
			}},
			{"omitted_index_sequential_tools", []string{
				"data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"id\":\"c1\",\"function\":{\"name\":\"a\",\"arguments\":\"{}\"}}]}}]}\n\n",
				"data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"id\":\"c2\",\"function\":{\"name\":\"b\",\"arguments\":\"{}\"}}]},\"finish_reason\":\"stop\"}]}\n\n",
				"data: [DONE]\n\n",
			}, model.StopReasonToolUse, nil},
		} {
			t.Run(tc.name, func(t *testing.T) {
				srv := openAISSEServer(t, tc.frames, 0)
				events, err := contract.CollectStream(context.Background(), newOpenAIProvider(srv, model.OpenAICompletionsConfig{}), newBaseOpenAIReq())
				if err != nil {
					t.Fatalf("CollectStream error: %v", err)
				}
				for i, ev := range events {
					if _, mErr := json.Marshal(ev); mErr != nil {
						t.Fatalf("event[%d] not JSON-marshalable: %v (%+v)", i, mErr, ev)
					}
				}
				if last := events[len(events)-1]; last.Type != model.StreamEventDone || last.StopReason != tc.want {
					t.Fatalf("final event = %+v, want done/%q", last, tc.want)
				}
				if tc.check != nil {
					tc.check(t, events)
				}
			})
		}
	})
}

func TestOpenAICompletionsValidationErrorsAndRetry(t *testing.T) {
	t.Parallel()

	t.Run("preflight_validation_and_auth_errors", func(t *testing.T) {
		t.Parallel()
		var nilProv *model.OpenAICompletionsProvider
		if nilProv.Name() != string(model.WireAPIOpenAICompletions) {
			t.Fatalf("nil provider Name = %q", nilProv.Name())
		}
		if _, err := nilProv.Stream(context.Background(), newBaseOpenAIReq()); !errors.Is(err, model.ErrProviderInvalidInput) {
			t.Fatalf("nil provider err = %v", err)
		}
		p := model.NewOpenAICompletionsProvider(model.OpenAICompletionsConfig{BaseURL: "http://127.0.0.1:1"})
		for _, tc := range []struct {
			name string
			req  *model.GenerateRequest
		}{
			{"nil_req", nil},
			{"empty_model", &model.GenerateRequest{Model: testkit.Spec("openai", model.WireAPIOpenAICompletions, "")}},
			{"empty_wire_api", &model.GenerateRequest{Model: model.ModelSpec{Model: "gpt-5"}}},
			{"wrong_wire_api", &model.GenerateRequest{Model: testkit.Spec("anthropic", model.WireAPIAnthropicMessages, "claude")}},
			{"negative_max_tokens", &model.GenerateRequest{Model: testkit.Spec("openai", model.WireAPIOpenAICompletions, "gpt-5"), MaxTokens: -1}},
			{"nan_temperature", &model.GenerateRequest{Model: testkit.Spec("openai", model.WireAPIOpenAICompletions, "gpt-5"), Temperature: testkit.Ptr(math.NaN())}},
			{"bad_base_url", &model.GenerateRequest{Model: model.ModelSpec{WireAPI: model.WireAPIOpenAICompletions, Model: "gpt-5", BaseURL: "ftp://bad"}}},
			{"plaintext_http_sensitive_compat_header", &model.GenerateRequest{Model: model.ModelSpec{WireAPI: model.WireAPIOpenAICompletions, Model: "gpt-5", BaseURL: "http://api.example.com/v1", Compat: &model.CompatConfig{Headers: map[string]string{"X-Custom-Token": "tok-123"}}}}},
			{"bad_max_tokens_field", &model.GenerateRequest{Model: model.ModelSpec{WireAPI: model.WireAPIOpenAICompletions, Model: "gpt-5", Compat: &model.CompatConfig{MaxTokensField: "bad_field"}}}},
			{"bad_thinking_format", &model.GenerateRequest{Model: model.ModelSpec{WireAPI: model.WireAPIOpenAICompletions, Model: "gpt-5", Compat: &model.CompatConfig{ThinkingFormat: "unknown"}}}},
			{"reserved_effort_field", &model.GenerateRequest{Model: model.ModelSpec{WireAPI: model.WireAPIOpenAICompletions, Model: "gpt-5", Compat: &model.CompatConfig{ReasoningEffortField: "messages"}}}},
			{"empty_tool_name", &model.GenerateRequest{Model: testkit.Spec("openai", model.WireAPIOpenAICompletions, "gpt-5"), Tools: []model.ToolDefinition{{Name: ""}}}},
			{"invalid_tool_schema", &model.GenerateRequest{Model: testkit.Spec("openai", model.WireAPIOpenAICompletions, "gpt-5"), Tools: []model.ToolDefinition{{Name: "t", Parameters: json.RawMessage("{bad")}}}},
		} {
			if _, err := p.Stream(context.Background(), tc.req); !errors.Is(err, model.ErrProviderInvalidInput) {
				t.Errorf("%s: err = %v, want ErrProviderInvalidInput", tc.name, err)
			}
		}
		authProv := model.NewOpenAICompletionsProvider(model.OpenAICompletionsConfig{BaseURL: "http://127.0.0.1:1", Auth: model.NewBearerAuthProvider("")})
		if _, err := authProv.Stream(context.Background(), newBaseOpenAIReq()); !errors.Is(err, model.ErrProviderAuth) {
			t.Fatalf("empty bearer auth err = %v, want ErrProviderAuth", err)
		}

		// Canceling ctx while OpenSSEStream reads a 5xx error body must classify as cancellation.
		headersSent := make(chan struct{})
		errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			w.(http.Flusher).Flush()
			close(headersSent)
			<-r.Context().Done()
		}))
		t.Cleanup(errSrv.Close)
		cancelCtx, cancel := context.WithCancel(context.Background())
		go func() {
			<-headersSent
			cancel()
		}()
		if _, err := newOpenAIProvider(errSrv, model.OpenAICompletionsConfig{}).Stream(cancelCtx, newBaseOpenAIReq()); !errors.Is(err, model.ErrProviderCanceled) || !errors.Is(err, context.Canceled) {
			t.Fatalf("cancel during error body err = %v, want ErrProviderCanceled + context.Canceled", err)
		}
	})

	t.Run("stream_errors_and_inline_secret_redaction", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name        string
			frames      []string
			wantSent    error
			redact      string
			maxCalls    int
			maxArgBytes int
		}{
			{"malformed_json", []string{"data: {not-json}\n\n"}, model.ErrProviderStream, "", 0, 0},
			{"inline_401_redacts_secret", []string{`data: {"error":{"message":"bad key sk-secret99999999","type":"authentication_error"}}` + "\n\n"}, model.ErrProviderAuth, "sk-secret99999999", 0, 0},
			{"inline_400_bad_request", []string{`data: {"error":{"message":"bad param","code":400}}` + "\n\n"}, model.ErrProviderBadRequest, "", 0, 0},
			{"corrupt_tool_args", []string{`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"read","arguments":"{broken"}}]},"finish_reason":"tool_calls"}]}` + "\n\n", "data: [DONE]\n\n"}, model.ErrProviderStream, "", 0, 0},
			{"missing_tool_name", []string{`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"arguments":"{}"}}]},"finish_reason":"tool_calls"}]}` + "\n\n", "data: [DONE]\n\n"}, model.ErrProviderStream, "", 0, 0},
			{"conflicting_finish_reason", []string{
				`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"write","arguments":"{\"x\":\"cut"}}]},"finish_reason":"length"}]}` + "\n\n",
				`data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}` + "\n\n",
			}, model.ErrProviderStream, "", 0, 0},
			{"tool_calls_finish_without_tools", []string{`data: {"choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"tool_calls"}]}` + "\n\n", "data: [DONE]\n\n"}, model.ErrProviderStream, "", 0, 0},
			{"tool_delta_after_finish", []string{
				`data: {"choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}]}` + "\n\n",
				`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"a","arguments":"{}"}}]}}]}` + "\n\n",
			}, model.ErrProviderStream, "", 0, 0},
			{"negative_tool_index", []string{`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":-1,"id":"c1","function":{"name":"a","arguments":"{}"}}]}}]}` + "\n\n"}, model.ErrProviderStream, "", 0, 0},
			{"tool_call_count_limit", []string{
				`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c0","function":{"name":"a","arguments":"{}"}},{"index":1,"id":"c1","function":{"name":"b","arguments":"{}"}},{"index":2,"id":"c2","function":{"name":"c","arguments":"{}"}}]}}]}` + "\n\n",
			}, model.ErrProviderStream, "", 2, 0},
			{"tool_arg_bytes_limit", []string{
				`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c0","function":{"name":"a","arguments":"{\"payload\":\"1234567890\"}"}}]}}]}` + "\n\n",
			}, model.ErrProviderStream, "", 0, 12},
			{"unexpected_midstream_eof", []string{`data: {"choices":[{"index":0,"delta":{"content":"partial"}}]}` + "\n\n"}, model.ErrProviderStream, "", 0, 0},
		} {
			t.Run(tc.name, func(t *testing.T) {
				srv := openAISSEServer(t, tc.frames, 0)
				prov := newOpenAIProvider(srv, model.OpenAICompletionsConfig{})
				model.ConfigureOpenAICompletionsForTest(prov, tc.maxCalls, tc.maxArgBytes, nil)
				events, err := contract.CollectStream(context.Background(), prov, newBaseOpenAIReq())
				if err != nil {
					t.Fatalf("CollectStream err = %v", err)
				}
				if len(events) == 0 || events[len(events)-1].Type != model.StreamEventError {
					t.Fatalf("expected terminal StreamEventError, got %+v", events)
				}
				last := events[len(events)-1]
				if !errors.Is(last.Err, tc.wantSent) {
					t.Fatalf("err = %v, want %v", last.Err, tc.wantSent)
				}
				if tc.redact != "" && strings.Contains(last.Error, tc.redact) {
					t.Fatalf("secret leaked in error text: %q", last.Error)
				}
			})
		}
	})

	t.Run("retry_provider_429_5xx_inline_empty_and_midstream_guard", func(t *testing.T) {
		t.Parallel()
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			switch attempts.Add(1) {
			case 1:
				w.Header().Set("Retry-After", "0.005")
				http.Error(w, `{"error":{"message":"rate limit"}}`, http.StatusTooManyRequests)
			case 2:
				http.Error(w, `{"error":{"message":"upstream down"}}`, http.StatusServiceUnavailable)
			case 3:
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, `data: {"error":{"message":"overloaded","type":"server_error"}}`+"\n\n")
			case 4:
				w.Header().Set("Content-Type", "text/event-stream") // pre-first empty EOF -> retryable
			default:
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"recovered\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
			}
		}))
		t.Cleanup(srv.Close)

		rp := model.NewRetryProvider(newOpenAIProvider(srv, model.OpenAICompletionsConfig{Name: "openai"}),
			model.WithMaxRetries(4), model.WithRetryBaseDelay(2*time.Millisecond), model.WithMaxRetryDelay(10*time.Millisecond))
		events, err := contract.CollectStream(context.Background(), rp, newBaseOpenAIReq())
		if err != nil || attempts.Load() != 5 || len(events) != 2 || events[0].Delta != "recovered" {
			t.Fatalf("retry recovery failed: err=%v attempts=%d events=%+v", err, attempts.Load(), events)
		}

		// Retryable inline server_error emitted AFTER the first token MUST NOT retry.
		var midAttempts atomic.Int32
		midSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			midAttempts.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"partial\"}}]}\n\n")
			_, _ = io.WriteString(w, `data: {"error":{"message":"overloaded","type":"server_error"}}`+"\n\n")
		}))
		t.Cleanup(midSrv.Close)

		rpMid := model.NewRetryProvider(newOpenAIProvider(midSrv, model.OpenAICompletionsConfig{}), model.WithMaxRetries(3), model.WithRetryBaseDelay(time.Millisecond))
		midEvents, err := contract.CollectStream(context.Background(), rpMid, newBaseOpenAIReq())
		if err != nil || midAttempts.Load() != 1 || len(midEvents) != 2 || midEvents[1].Type != model.StreamEventError || !model.IsRetryableError(midEvents[1].Err) {
			t.Fatalf("midstream must not retry retryable error: err=%v attempts=%d events=%+v", err, midAttempts.Load(), midEvents)
		}
	})
}
