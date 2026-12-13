package model_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wax0629/eri/internal/testkit"
	"github.com/wax0629/eri/internal/testkit/contract"
	"github.com/wax0629/eri/pkg/core/model"
)

func completedResponsesSSE(usageJSON string) string {
	return "event: response.output_text.delta\n" +
		`data: {"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"delta":"ok"}` + "\n\n" +
		"event: response.completed\n" +
		`data: {"type":"response.completed","response":{"status":"completed"` + usageJSON + `}}` + "\n\n"
}

type responsesCapturedReq struct {
	headers http.Header
	body    []byte
	path    string
}

func startResponsesCaptureServer(t *testing.T, status int, sseBody string) (*httptest.Server, <-chan responsesCapturedReq) {
	t.Helper()
	captured := make(chan responsesCapturedReq, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		select {
		case captured <- responsesCapturedReq{headers: r.Header.Clone(), body: body, path: r.URL.RequestURI()}:
		default:
		}
		if status != http.StatusOK {
			http.Error(w, sseBody, status)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, sseBody)
	}))
	t.Cleanup(srv.Close)
	return srv, captured
}

func TestOpenAIResponsesRequestMappingAndAuth(t *testing.T) {
	t.Parallel()

	sameSpec := testkit.Spec("openai", model.WireAPIOpenAIResponses, "gpt-5")
	otherSpec := testkit.Spec("anthropic", model.WireAPIAnthropicMessages, "claude-sonnet-4-5")

	t.Run("transform_input_tools_store_headers_and_auth", func(t *testing.T) {
		t.Parallel()
		srv, captured := startResponsesCaptureServer(t, http.StatusOK, completedResponsesSSE(""))

		// Configure AuthStore with ${ENV_VAR} expansion so we verify end-to-end AuthProvider.Apply.
		authStore, err := model.OpenAuthStore(
			filepath.Join(t.TempDir(), "auth.json"),
			model.WithEnvLookup(testkit.EnvLookup(map[string]string{"OPENAI_TEST_KEY": "sk-test-env-secret"})),
		)
		if err != nil {
			t.Fatal(err)
		}
		if err := authStore.SetCredential("openai", model.AuthCredential{Type: model.AuthTypeBearer, Token: "${OPENAI_TEST_KEY}"}); err != nil {
			t.Fatal(err)
		}
		authProv, err := authStore.AuthProvider("openai", model.WireAPIOpenAIResponses)
		if err != nil {
			t.Fatal(err)
		}

		reqSpec := sameSpec.Clone()
		reqSpec.BaseURL = srv.URL + "/v1"
		reqSpec.Reasoning = true
		reqSpec.ThinkingLevelMap = testkit.ThinkingMap(map[model.ThinkingLevel]string{
			model.ThinkingLevelOff:    "none",
			model.ThinkingLevelLow:    "low",
			model.ThinkingLevelMedium: "medium",
			model.ThinkingLevelHigh:   "high",
		}, model.ThinkingLevelXHigh)
		reqSpec.Compat = &model.CompatConfig{
			Headers: map[string]string{"X-Env": "model-override", "X-Model": "m1"},
		}

		req := &model.GenerateRequest{
			Model:         reqSpec,
			System:        "You are Eri.",
			ThinkingLevel: model.ThinkingLevelXHigh, // Must clamp down to "high".
			MaxTokens:     2048,
			Temperature:   testkit.Ptr(0.25),
			Messages: []model.Message{
				testkit.UserMsg(
					testkit.TextBlock("inspect"),
					testkit.MediaBlock("image/png", "https://example.invalid/a.png", nil),
					testkit.MediaBlock("image/png", "", []byte{0x89, 0x50}),
					testkit.MediaBlock("application/pdf", "", []byte("ignored")),
				),
				testkit.AssistantMsg(sameSpec, model.StopReasonToolUse,
					testkit.ThinkingBlock("same-model plan", "enc_sig_1"),
					testkit.ThinkingBlock("unsigned thought", ""),
					testkit.ToolUseBlock("call|bad/1", "read", `{"path":"ir.go"}`),
					testkit.ToolUseBlock("call_orphan", "ls", ""),
				),
				testkit.ToolResultMsg(testkit.ToolResultBlock("call|bad/1", "read", "")),
				testkit.AssistantMsg(sameSpec, model.StopReasonAborted, testkit.TextBlock("aborted partial")),
				testkit.AssistantMsg(otherSpec, model.StopReasonStop,
					testkit.ThinkingBlock("foreign thought", "anthropic_sig"),
					testkit.TextBlock("foreign text"),
				),
				testkit.ToolResultMsg(testkit.ToolErrorBlock("call_err", "bash", "")),
			},
			Tools: []model.ToolDefinition{
				{Name: "read", Description: "Read file", Parameters: json.RawMessage(`{"type":"object"}`)},
				{Name: "ping"},
			},
		}
		origReq := req.Clone()

		p := model.NewOpenAIResponsesProvider(
			model.WithOpenAIResponsesName("openai-custom"),
			model.WithOpenAIResponsesAuth(authProv),
			model.WithOpenAIResponsesHeaders(map[string]string{"X-Env": "base", "X-Base": "b1"}),
			model.WithOpenAIResponsesHTTPClient(srv.Client()),
		)
		if p.Name() != "openai-custom" {
			t.Fatalf("Name = %q", p.Name())
		}

		events, err := contract.CollectStream(context.Background(), p, req)
		if err != nil {
			t.Fatalf("CollectStream failed: %v", err)
		}
		if !reflect.DeepEqual(req, origReq) {
			t.Fatal("Provider.Stream mutated input GenerateRequest")
		}
		if len(events) != 2 || events[0].Delta != "ok" || events[1].StopReason != model.StopReasonStop {
			t.Fatalf("unexpected events: %+v", events)
		}
		got := <-captured
		if got.path != "/v1/responses" {
			t.Fatalf("request path = %q, want /v1/responses", got.path)
		}
		if got.headers.Get("Authorization") != "Bearer sk-test-env-secret" || got.headers.Get("X-Base") != "b1" ||
			got.headers.Get("X-Env") != "model-override" || got.headers.Get("X-Model") != "m1" {
			t.Fatalf("headers = %#v", got.headers)
		}
		var body struct {
			Model           string            `json:"model"`
			Instructions    string            `json:"instructions"`
			Stream          bool              `json:"stream"`
			Store           *bool             `json:"store"`
			MaxOutputTokens int               `json:"max_output_tokens"`
			Temperature     *float64          `json:"temperature"`
			Include         []string          `json:"include"`
			Reasoning       map[string]string `json:"reasoning"`
			Tools           []map[string]any  `json:"tools"`
			Input           []map[string]any  `json:"input"`
		}
		if err := json.Unmarshal(got.body, &body); err != nil {
			t.Fatalf("unmarshal request body: %v (raw=%s)", err, string(got.body))
		}
		if body.Model != "gpt-5" || body.Instructions != "You are Eri." || !body.Stream ||
			body.Store == nil || *body.Store || body.MaxOutputTokens != 2048 ||
			body.Temperature == nil || *body.Temperature != 0.25 || body.Reasoning["effort"] != "high" ||
			!reflect.DeepEqual(body.Include, []string{"reasoning.encrypted_content"}) ||
			len(body.Tools) != 2 || body.Tools[0]["type"] != "function" || body.Tools[0]["strict"] != false {
			t.Fatalf("unexpected request envelope/tools: %+v", body)
		}
		// 0:user(text+url+data) 1:reasoning 2:downgraded-text 3:fn_call 4:fn_orphan 5:fn_out 6:synth_orphan 7:foreign 8:fn_err
		if len(body.Input) != 9 || body.Input[1]["type"] != "reasoning" || body.Input[1]["encrypted_content"] != "enc_sig_1" ||
			body.Input[3]["call_id"] != "call_bad_1" || body.Input[6]["call_id"] != "call_orphan" {
			t.Fatalf("input mismatch: %#v", body.Input)
		}
		if userContent, _ := body.Input[0]["content"].([]any); len(userContent) != 3 {
			t.Fatalf("user content parts = %d, want 3 (non-image media skipped)", len(userContent))
		}
		if outVal, hasOut := body.Input[5]["output"]; !hasOut || outVal != "" || body.Input[8]["output"] != "Tool execution failed" {
			t.Fatalf("function_call_output mismatch: [5]=%#v [8]=%#v", body.Input[5], body.Input[8])
		}
	})

	t.Run("two_turn_reasoning_id_and_encrypted_content_roundtrip", func(t *testing.T) {
		t.Parallel()
		turn1SSE := strings.Join([]string{
			`event: response.output_item.added` + "\n" + `data: {"type":"response.output_item.added","output_index":0,"item":{"id":"rs_turn1","type":"reasoning","summary":[]}}` + "\n\n",
			`event: response.reasoning_summary_text.delta` + "\n" + `data: {"type":"response.reasoning_summary_text.delta","item_id":"rs_turn1","output_index":0,"summary_index":0,"delta":"plan A"}` + "\n\n",
			`event: response.output_item.done` + "\n" + `data: {"type":"response.output_item.done","output_index":0,"item":{"id":"rs_turn1","type":"reasoning","encrypted_content":"enc_turn1","summary":[{"type":"summary_text","text":"plan A"}]}}` + "\n\n",
			`event: response.completed` + "\n" + `data: {"type":"response.completed","response":{"status":"completed"}}` + "\n\n",
		}, "")
		var turn atomic.Int32
		turn2Body := make(chan []byte, 1)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			if turn.Add(1) == 1 {
				_, _ = io.WriteString(w, turn1SSE)
				return
			}
			turn2Body <- raw
			_, _ = io.WriteString(w, completedResponsesSSE(""))
		}))
		t.Cleanup(srv.Close)

		p := model.NewOpenAIResponsesProvider(model.WithOpenAIResponsesBaseURL(srv.URL), model.WithOpenAIResponsesHTTPClient(srv.Client()))
		ev1, err := contract.CollectStream(context.Background(), p, &model.GenerateRequest{
			Model: sameSpec, Messages: []model.Message{testkit.UserText("step 1")},
		})
		if err != nil {
			t.Fatalf("turn 1 CollectStream: %v", err)
		}
		var thinkText, sig string
		for _, ev := range ev1 {
			switch ev.Type {
			case model.StreamEventThinkingDelta:
				thinkText += ev.Delta
			case model.StreamEventThinkingSignature:
				sig = ev.Signature
			}
		}
		if thinkText != "plan A" || sig == "" {
			t.Fatalf("turn 1 thinking=%q sig=%q", thinkText, sig)
		}

		_, err = contract.CollectStream(context.Background(), p, &model.GenerateRequest{
			Model: sameSpec,
			Messages: []model.Message{
				testkit.UserText("step 1"),
				testkit.AssistantMsg(sameSpec, model.StopReasonStop, testkit.ThinkingBlock(thinkText, sig)),
				testkit.UserText("step 2"),
			},
		})
		if err != nil {
			t.Fatalf("turn 2 CollectStream: %v", err)
		}
		var req2 struct {
			Input []map[string]any `json:"input"`
		}
		if err := json.Unmarshal(<-turn2Body, &req2); err != nil {
			t.Fatalf("unmarshal turn 2 body: %v", err)
		}
		if len(req2.Input) != 3 || req2.Input[1]["type"] != "reasoning" ||
			req2.Input[1]["id"] != "rs_turn1" || req2.Input[1]["encrypted_content"] != "enc_turn1" {
			t.Fatalf("turn 2 reasoning replay mismatch: %#v", req2.Input)
		}
	})

	t.Run("supports_store_and_thinking_clamp_variants", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name        string
			reasoning   bool
			thinkingMap map[model.ThinkingLevel]*string
			desired     model.ThinkingLevel
			compat      *model.CompatConfig
			wantEffort  string
			wantInclude bool
			wantStore   *bool
		}{
			{
				"supports_store_false_omits_store_and_include", true,
				testkit.ThinkingMap(map[model.ThinkingLevel]string{model.ThinkingLevelLow: "low"}),
				model.ThinkingLevelHigh, &model.CompatConfig{SupportsStore: testkit.Ptr(false)}, "low", false, nil,
			},
			{
				"thinking_off_maps_to_none_without_include", true,
				testkit.ThinkingMap(map[model.ThinkingLevel]string{model.ThinkingLevelOff: "none", model.ThinkingLevelMedium: "medium"}),
				model.ThinkingLevelOff, nil, "none", false, testkit.Ptr(false),
			},
			{
				"supports_reasoning_effort_false_omits_reasoning", true,
				testkit.ThinkingMap(map[model.ThinkingLevel]string{model.ThinkingLevelHigh: "high"}),
				model.ThinkingLevelHigh, &model.CompatConfig{SupportsReasoningEffort: testkit.Ptr(false)}, "", false, testkit.Ptr(false),
			},
			{
				"non_reasoning_model_omits_reasoning", false, nil,
				model.ThinkingLevelHigh, nil, "", false, testkit.Ptr(false),
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				srv, captured := startResponsesCaptureServer(t, http.StatusOK, completedResponsesSSE(""))
				spec := sameSpec.Clone()
				spec.Reasoning = tc.reasoning
				spec.ThinkingLevelMap = tc.thinkingMap
				spec.Compat = tc.compat
				p := model.NewOpenAIResponsesProvider(model.WithOpenAIResponsesBaseURL(srv.URL), model.WithOpenAIResponsesHTTPClient(srv.Client()))
				_, err := contract.CollectStream(context.Background(), p, &model.GenerateRequest{
					Model: spec, Messages: []model.Message{testkit.UserText("hi")}, ThinkingLevel: tc.desired,
				})
				if err != nil {
					t.Fatalf("CollectStream: %v", err)
				}
				var decoded map[string]any
				if err := json.Unmarshal((<-captured).body, &decoded); err != nil {
					t.Fatal(err)
				}
				_, hasStore := decoded["store"]
				if (tc.wantStore == nil && hasStore) || (tc.wantStore != nil && (!hasStore || decoded["store"] != *tc.wantStore)) {
					t.Fatalf("store = %v (has=%v), want %v", decoded["store"], hasStore, tc.wantStore)
				}
				_, hasInclude := decoded["include"]
				if hasInclude != tc.wantInclude {
					t.Fatalf("hasInclude = %v, want %v", hasInclude, tc.wantInclude)
				}
				reasoningObj, hasReasoning := decoded["reasoning"].(map[string]any)
				if (tc.wantEffort == "" && hasReasoning) || (tc.wantEffort != "" && (!hasReasoning || reasoningObj["effort"] != tc.wantEffort)) {
					t.Fatalf("reasoning = %v, want effort=%q", decoded["reasoning"], tc.wantEffort)
				}
			})
		}
	})
}

func TestOpenAIResponsesThinkingGatingRegression(t *testing.T) {
	t.Parallel()

	inferredDeepSeek := model.InferModelConfig(
		model.WireAPIOpenAIResponses,
		model.MetadataHint{ID: "deepseek-chat"},
	).ToSpec("ds", model.ProviderConfig{WireAPI: model.WireAPIOpenAIResponses})

	baseReasoningSpec := func(offParam string, compat *model.CompatConfig) model.ModelSpec {
		spec := testkit.Spec("openai", model.WireAPIOpenAIResponses, "o3")
		spec.Reasoning = true
		spec.DefaultThinking = model.ThinkingLevelMedium
		spec.ThinkingLevelMap = testkit.ThinkingMap(map[model.ThinkingLevel]string{
			model.ThinkingLevelOff:    offParam,
			model.ThinkingLevelMedium: "medium",
			model.ThinkingLevelHigh:   "high",
		}, model.ThinkingLevelLow, model.ThinkingLevelXHigh, model.ThinkingLevelMax, model.ThinkingLevelUltra)
		spec.Compat = compat
		return spec
	}

	nonReasoningExplicitMap := testkit.Spec("ds", model.WireAPIOpenAIResponses, "deepseek-chat")
	nonReasoningExplicitMap.Reasoning = false
	nonReasoningExplicitMap.ThinkingLevelMap = testkit.ThinkingMap(map[model.ThinkingLevel]string{
		model.ThinkingLevelOff:  "none",
		model.ThinkingLevelHigh: "high",
	})

	clampedOffSpec := testkit.Spec("ds", model.WireAPIOpenAIResponses, "deepseek-reasoner")
	clampedOffSpec.Reasoning = true
	clampedOffSpec.ThinkingLevelMap = testkit.ThinkingMap(map[model.ThinkingLevel]string{
		model.ThinkingLevelOff:  "off",
		model.ThinkingLevelHigh: "high",
	}, model.ThinkingLevelLow, model.ThinkingLevelMedium, model.ThinkingLevelXHigh, model.ThinkingLevelMax, model.ThinkingLevelUltra)

	for _, tc := range []struct {
		name        string
		spec        model.ModelSpec
		desired     model.ThinkingLevel
		wantEffort  string
		wantInclude bool
	}{
		{
			name:    "inferred_non_reasoning_deepseek_default_off",
			spec:    inferredDeepSeek,
			desired: "",
		},
		{
			name:    "inferred_non_reasoning_deepseek_high_clamped_off",
			spec:    inferredDeepSeek,
			desired: model.ThinkingLevelHigh,
		},
		{
			name:    "non_reasoning_explicit_map_omits_reasoning",
			spec:    nonReasoningExplicitMap,
			desired: model.ThinkingLevelOff,
		},
		{
			name:    "reasoning_off_placeholder_omitted",
			spec:    baseReasoningSpec("off", nil),
			desired: model.ThinkingLevelOff,
		},
		{
			name:    "reasoning_off_placeholder_case_and_whitespace_omitted",
			spec:    baseReasoningSpec("  OFF \t", nil),
			desired: model.ThinkingLevelOff,
		},
		{
			name:    "reasoning_clamped_to_off_placeholder_omitted",
			spec:    clampedOffSpec,
			desired: model.ThinkingLevelLow,
		},
		{
			name:       "reasoning_off_explicit_none_passthrough",
			spec:       baseReasoningSpec("none", nil),
			desired:    model.ThinkingLevelOff,
			wantEffort: "none",
		},
		{
			name:       "reasoning_off_explicit_minimal_trimmed_passthrough",
			spec:       baseReasoningSpec(" minimal ", nil),
			desired:    model.ThinkingLevelOff,
			wantEffort: "minimal",
		},
		{
			name:    "compat_supports_reasoning_effort_false_omits_active",
			spec:    baseReasoningSpec("none", &model.CompatConfig{SupportsReasoningEffort: testkit.Ptr(false)}),
			desired: model.ThinkingLevelHigh,
		},
		{
			name:    "compat_supports_reasoning_effort_false_omits_off_none",
			spec:    baseReasoningSpec("none", &model.CompatConfig{SupportsReasoningEffort: testkit.Ptr(false)}),
			desired: model.ThinkingLevelOff,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv, captured := startResponsesCaptureServer(t, http.StatusOK, completedResponsesSSE(""))
			spec := tc.spec.Clone()
			spec.BaseURL = srv.URL
			p := model.NewOpenAIResponsesProvider(model.WithOpenAIResponsesHTTPClient(srv.Client()))
			if _, err := contract.CollectStream(context.Background(), p, &model.GenerateRequest{
				Model:         spec,
				Messages:      []model.Message{testkit.UserText("hello")},
				ThinkingLevel: tc.desired,
			}); err != nil {
				t.Fatalf("CollectStream: %v", err)
			}

			var decoded map[string]any
			if err := json.Unmarshal((<-captured).body, &decoded); err != nil {
				t.Fatalf("unmarshal request body: %v", err)
			}
			_, hasInclude := decoded["include"]
			if hasInclude != tc.wantInclude {
				t.Fatalf("hasInclude = %v, want %v (body=%v)", hasInclude, tc.wantInclude, decoded)
			}
			rawReasoning, hasReasoning := decoded["reasoning"]
			if tc.wantEffort == "" {
				if hasReasoning {
					t.Fatalf("unexpected reasoning field %#v, want omitted", rawReasoning)
				}
				return
			}
			reasoningObj, ok := rawReasoning.(map[string]any)
			if !hasReasoning || !ok || reasoningObj["effort"] != tc.wantEffort {
				t.Fatalf("reasoning = %#v, want effort=%q", rawReasoning, tc.wantEffort)
			}
		})
	}
}

func TestOpenAIResponsesValidationAndURLResolution(t *testing.T) {
	t.Parallel()

	var nilProv *model.OpenAIResponsesProvider
	if _, err := nilProv.Stream(context.Background(), &model.GenerateRequest{}); !errors.Is(err, model.ErrProviderInvalidInput) {
		t.Fatalf("nil provider err = %v", err)
	}
	if nilProv.Name() != string(model.WireAPIOpenAIResponses) {
		t.Fatalf("default Name = %q", nilProv.Name())
	}

	var rtCalls atomic.Int32
	noNetClient := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		rtCalls.Add(1)
		return nil, errors.New("unexpected network transport call during request validation")
	})}
	p := model.NewOpenAIResponsesProvider(model.WithOpenAIResponsesHTTPClient(noNetClient))
	validSpec := testkit.Spec("openai", model.WireAPIOpenAIResponses, "gpt-5")
	badReqs := []struct {
		name string
		req  *model.GenerateRequest
	}{
		{"nil_req", nil},
		{"empty_model", &model.GenerateRequest{Model: testkit.Spec("openai", model.WireAPIOpenAIResponses, "  ")}},
		{"wrong_wire_api", &model.GenerateRequest{Model: testkit.Spec("openai", model.WireAPIOpenAICompletions, "gpt-5")}},
		{"neg_max_tokens", &model.GenerateRequest{Model: validSpec, MaxTokens: -1}},
		{"nan_temp", &model.GenerateRequest{Model: validSpec, Temperature: testkit.Ptr(math.NaN())}},
		{"bad_base_url", &model.GenerateRequest{Model: model.ModelSpec{Provider: "openai", WireAPI: model.WireAPIOpenAIResponses, Model: "gpt-5", BaseURL: "https://user:pw@example.com"}}},
		{"empty_tool_name", &model.GenerateRequest{Model: validSpec, Tools: []model.ToolDefinition{{Name: ""}}}},
		{"invalid_tool_json", &model.GenerateRequest{Model: validSpec, Tools: []model.ToolDefinition{{Name: "read", Parameters: json.RawMessage(`{bad`)}}}},
	}
	for _, tc := range badReqs {
		if _, err := p.Stream(context.Background(), tc.req); !errors.Is(err, model.ErrProviderInvalidInput) {
			t.Errorf("%s err = %v, want ErrProviderInvalidInput", tc.name, err)
		}
	}
	if rtCalls.Load() != 0 {
		t.Fatalf("validation failures triggered %d HTTP request(s), want 0", rtCalls.Load())
	}

	// Preserves explicit /responses suffix and query string without duplicating /responses.
	var capturedURL string
	rtClient := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		capturedURL = r.URL.String()
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(completedResponsesSSE(""))),
		}, nil
	})}
	pRT := model.NewOpenAIResponsesProvider(model.WithOpenAIResponsesHTTPClient(rtClient))
	specWithSuffix := validSpec.Clone()
	specWithSuffix.BaseURL = "https://proxy.example.com/openai/responses?api-version=2025-04-01"
	if _, err := contract.CollectStream(context.Background(), pRT, &model.GenerateRequest{
		Model: specWithSuffix, Messages: []model.Message{testkit.UserText("hi")},
	}); err != nil {
		t.Fatalf("CollectStream failed: %v", err)
	}
	if capturedURL != "https://proxy.example.com/openai/responses?api-version=2025-04-01" {
		t.Fatalf("capturedURL = %q", capturedURL)
	}
}

func TestOpenAIResponsesUsageAndTerminalEvents(t *testing.T) {
	t.Parallel()

	t.Run("five_bucket_usage_conversion", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name      string
			usageJSON string
			want      *model.Usage
		}{
			{
				name:      "with_cache_and_reasoning",
				usageJSON: `,"usage":{"input_tokens":1200,"input_tokens_details":{"cached_tokens":800},"output_tokens":350,"output_tokens_details":{"reasoning_tokens":150}}`,
				want:      testkit.UsageWithCache(400, 800, 0, 200, 150),
			},
			{
				name:      "without_input_details_has_cache_breakdown_false",
				usageJSON: `,"usage":{"input_tokens":500,"output_tokens":120}`,
				want:      testkit.UsageNoCache(500, 120, 0),
			},
			{
				name:      "explicit_zero_cached_tokens_sets_breakdown_true",
				usageJSON: `,"usage":{"input_tokens":300,"input_tokens_details":{"cached_tokens":0},"output_tokens":90,"output_tokens_details":{"reasoning_tokens":40}}`,
				want:      testkit.UsageWithCache(300, 0, 0, 50, 40),
			},
			{
				name:      "missing_usage_emits_no_usage_event",
				usageJSON: "",
				want:      nil,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				srv, _ := startResponsesCaptureServer(t, http.StatusOK, completedResponsesSSE(tc.usageJSON))
				p := model.NewOpenAIResponsesProvider(model.WithOpenAIResponsesBaseURL(srv.URL), model.WithOpenAIResponsesHTTPClient(srv.Client()))
				events, err := contract.CollectStream(context.Background(), p, &model.GenerateRequest{
					Model:    testkit.Spec("openai", model.WireAPIOpenAIResponses, "gpt-5"),
					Messages: []model.Message{testkit.UserText("hi")},
				})
				if err != nil {
					t.Fatalf("CollectStream: %v", err)
				}
				var gotUsage *model.Usage
				for _, ev := range events {
					if ev.Type == model.StreamEventUsage {
						gotUsage = ev.Usage
					}
				}
				if !reflect.DeepEqual(gotUsage, tc.want) {
					t.Fatalf("Usage = %#v, want %#v", gotUsage, tc.want)
				}
			})
		}
	})

	t.Run("incomplete_failed_error_and_eof_cases", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name        string
			sse         string
			wantStop    model.StopReason
			wantErrSent error
			wantUsage   *model.Usage
			wantNoUsage bool
			wantRetry   bool
			wantRedact  string
			wantNoTools bool
		}{
			{
				name: "incomplete_max_output_tokens_suppresses_truncated_tool_end",
				sse: "event: response.output_item.added\n" +
					`data: {"type":"response.output_item.added","output_index":0,"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"bash"}}` + "\n\n" +
					"event: response.function_call_arguments.delta\n" +
					`data: {"type":"response.function_call_arguments.delta","item_id":"fc_1","output_index":0,"delta":"{\"cmd\":"}` + "\n\n" +
					"event: response.incomplete\n" +
					`data: {"type":"response.incomplete","response":{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"usage":{"input_tokens":10,"output_tokens":50}}}` + "\n\n",
				wantStop:    model.StopReasonLength,
				wantNoTools: true,
			},
			{
				name:        "incomplete_content_filter_without_usage_emits_only_error",
				sse:         "event: response.incomplete\ndata: {\"type\":\"response.incomplete\",\"response\":{\"status\":\"incomplete\",\"incomplete_details\":{\"reason\":\"content_filter\"}}}\n\n",
				wantErrSent: model.ErrProviderUpstream,
				wantNoUsage: true,
			},
			{
				name: "incomplete_content_filter_preserves_reported_usage_before_error",
				sse: "event: response.incomplete\n" +
					`data: {"type":"response.incomplete","response":{"status":"incomplete","incomplete_details":{"reason":"content_filter"},"usage":{"input_tokens":100,"input_tokens_details":{"cached_tokens":20},"output_tokens":30}}}` + "\n\n",
				wantErrSent: model.ErrProviderUpstream,
				wantUsage:   testkit.UsageWithCache(80, 20, 0, 30, 0),
			},
			{
				name:        "response_failed_rate_limit_retryable",
				sse:         "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"status\":\"failed\",\"error\":{\"code\":\"rate_limit_exceeded\",\"message\":\"slow down\"}}}\n\n",
				wantErrSent: model.ErrProviderRateLimited,
				wantRetry:   true,
			},
			{
				name:        "sse_error_event_auth_scrubs_secrets",
				sse:         "event: error\ndata: {\"type\":\"error\",\"error\":{\"code\":\"invalid_api_key\",\"message\":\"bad key sk-secret1234567890\"}}\n\n",
				wantErrSent: model.ErrProviderAuth,
				wantRedact:  "sk-secret1234567890",
			},
			{
				name:        "unexpected_eof_before_terminal_event",
				sse:         "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"item_id\":\"msg_1\",\"delta\":\"partial\"}\n\n",
				wantErrSent: model.ErrProviderNetwork,
				wantRetry:   true,
			},
			{
				name:        "premature_done_before_terminal_event",
				sse:         "data: [DONE]\n\n",
				wantErrSent: model.ErrProviderStream,
				wantRetry:   true,
			},
			{
				name:        "malformed_json_payload",
				sse:         "event: response.output_text.delta\ndata: {broken\n\n",
				wantErrSent: model.ErrProviderStream,
			},
			{
				name: "invalid_tool_arguments_json",
				sse: "event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"call_1\",\"name\":\"read\"}}\n\n" +
					"event: response.function_call_arguments.done\ndata: {\"type\":\"response.function_call_arguments.done\",\"item_id\":\"fc_1\",\"output_index\":0,\"arguments\":\"{broken\"}\n\n",
				wantErrSent: model.ErrProviderStream,
			},
			{
				name:        "tool_item_missing_call_id_and_name",
				sse:         "event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"type\":\"function_call\"}}\n\n",
				wantErrSent: model.ErrProviderStream,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				srv, _ := startResponsesCaptureServer(t, http.StatusOK, tc.sse)
				p := model.NewOpenAIResponsesProvider(model.WithOpenAIResponsesBaseURL(srv.URL), model.WithOpenAIResponsesHTTPClient(srv.Client()))
				events, err := contract.CollectStream(context.Background(), p, &model.GenerateRequest{
					Model:    testkit.Spec("openai", model.WireAPIOpenAIResponses, "gpt-5"),
					Messages: []model.Message{testkit.UserText("hi")},
				})
				if err != nil || len(events) == 0 {
					t.Fatalf("CollectStream err=%v events=%+v", err, events)
				}
				var gotUsage *model.Usage
				for _, ev := range events {
					if ev.Type == model.StreamEventUsage {
						gotUsage = ev.Usage
					}
					if tc.wantNoTools && ev.Type == model.StreamEventToolUseEnd {
						t.Fatalf("unexpected ToolUseEnd on truncated response: %+v", ev)
					}
				}
				if tc.wantNoUsage && gotUsage != nil {
					t.Fatalf("unexpected Usage event %+v when upstream omitted usage", gotUsage)
				}
				if tc.wantUsage != nil && !reflect.DeepEqual(gotUsage, tc.wantUsage) {
					t.Fatalf("Usage = %#v, want %#v", gotUsage, tc.wantUsage)
				}
				last := events[len(events)-1]
				if tc.wantStop != "" {
					if last.Type != model.StreamEventDone || last.StopReason != tc.wantStop {
						t.Fatalf("last = %+v, want done/%q", last, tc.wantStop)
					}
					return
				}
				if last.Type != model.StreamEventError || !errors.Is(last.Err, tc.wantErrSent) || model.IsRetryableError(last.Err) != tc.wantRetry {
					t.Fatalf("last = %+v, want Err=%v retryable=%v", last, tc.wantErrSent, tc.wantRetry)
				}
				if tc.wantRedact != "" && strings.Contains(last.Error, tc.wantRedact) {
					t.Fatalf("secret leaked in error message: %q", last.Error)
				}
			})
		}
	})

	t.Run("stream_resource_caps", func(t *testing.T) {
		t.Parallel()
		// Cumulative tool argument bytes exceed stream cap across individually small SSE frames.
		chunk := strings.Repeat("a", 120)
		bigArgsSSE := "event: response.output_item.added\n" +
			`data: {"type":"response.output_item.added","output_index":0,"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"write"}}` + "\n\n" +
			strings.Repeat(`data: {"type":"response.function_call_arguments.delta","item_id":"fc_1","output_index":0,"delta":"`+chunk+`"}`+"\n\n", 4)
		srvArgs, _ := startResponsesCaptureServer(t, http.StatusOK, bigArgsSSE)
		pArgs := model.NewOpenAIResponsesProvider(
			model.WithOpenAIResponsesBaseURL(srvArgs.URL),
			model.WithOpenAIResponsesStreamConfig(model.StreamClientConfig{HTTPClient: srvArgs.Client(), MaxSSEEventBytes: 300}),
		)
		evArgs, err := contract.CollectStream(context.Background(), pArgs, &model.GenerateRequest{
			Model: testkit.Spec("openai", model.WireAPIOpenAIResponses, "gpt-5"), Messages: []model.Message{testkit.UserText("hi")},
		})
		if err != nil || len(evArgs) == 0 || !errors.Is(evArgs[len(evArgs)-1].Err, model.ErrProviderStream) || model.IsRetryableError(evArgs[len(evArgs)-1].Err) {
			t.Fatalf("tool arg cap events=%+v err=%v", evArgs, err)
		}

		// Exceeding maximum tracked output items aborts the stream with ErrProviderStream.
		var manyItems strings.Builder
		for i := range 257 {
			id := strconv.Itoa(i)
			manyItems.WriteString(`data: {"type":"response.output_item.added","output_index":` + id + `,"item":{"id":"fc_` + id + `","type":"message"}}` + "\n\n")
		}
		srvItems, _ := startResponsesCaptureServer(t, http.StatusOK, manyItems.String())
		pItems := model.NewOpenAIResponsesProvider(model.WithOpenAIResponsesBaseURL(srvItems.URL), model.WithOpenAIResponsesHTTPClient(srvItems.Client()))
		evItems, err := contract.CollectStream(context.Background(), pItems, &model.GenerateRequest{
			Model: testkit.Spec("openai", model.WireAPIOpenAIResponses, "gpt-5"), Messages: []model.Message{testkit.UserText("hi")},
		})
		if err != nil || len(evItems) != 1 || !errors.Is(evItems[0].Err, model.ErrProviderStream) || model.IsRetryableError(evItems[0].Err) {
			t.Fatalf("item count cap events=%+v err=%v", evItems, err)
		}
	})

	// Idle timeout works cleanly on stalled stream even when caller passed nonzero Client.Timeout.
	stallSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	t.Cleanup(stallSrv.Close)
	badClient := stallSrv.Client()
	badClient.Timeout = 2 * time.Millisecond
	pIdle := model.NewOpenAIResponsesProvider(
		model.WithOpenAIResponsesBaseURL(stallSrv.URL),
		model.WithOpenAIResponsesStreamConfig(model.StreamClientConfig{HTTPClient: badClient, IdleTimeout: 25 * time.Millisecond}),
	)
	events, err := contract.CollectStream(context.Background(), pIdle, &model.GenerateRequest{
		Model: testkit.Spec("openai", model.WireAPIOpenAIResponses, "gpt-5"), Messages: []model.Message{testkit.UserText("hi")},
	})
	if err != nil || len(events) != 1 || !errors.Is(events[0].Err, model.ErrStreamIdleTimeout) {
		t.Fatalf("idle events=%+v err=%v", events, err)
	}
}
