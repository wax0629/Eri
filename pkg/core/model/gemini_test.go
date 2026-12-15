package model_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/wax0629/eri/internal/testkit"
	"github.com/wax0629/eri/internal/testkit/contract"
	"github.com/wax0629/eri/pkg/core/model"
)

func newGeminiReq(spec model.ModelSpec, msgs ...model.Message) *model.GenerateRequest {
	return &model.GenerateRequest{
		Model:    spec,
		Messages: msgs,
	}
}

func startGeminiSSE(t *testing.T, fn func(w http.ResponseWriter, r *http.Request)) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(fn))
	t.Cleanup(srv.Close)
	return srv
}

func writeGeminiSSEFrames(w http.ResponseWriter, frames ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	for _, f := range frames {
		_, _ = io.WriteString(w, "data: "+f+"\n\n")
	}
}

func geminiTextChunk(text, finishReason string, usage string) string {
	payload := map[string]any{
		"candidates": []map[string]any{{
			"content": map[string]any{
				"role":  "model",
				"parts": []map[string]any{{"text": text}},
			},
			"finishReason": finishReason,
		}},
	}
	if usage != "" {
		payload["usageMetadata"] = json.RawMessage(usage)
	}
	b, _ := json.Marshal(payload)
	return string(b)
}

func TestGeminiProviderContract(t *testing.T) {
	t.Parallel()

	geminiSpec := func(srv *httptest.Server) model.ModelSpec {
		s := testkit.Spec("google", model.WireAPIGoogleGemini, "gemini-2.5-pro")
		s.BaseURL = srv.URL + "/v1beta"
		return s
	}

	buildContract := func(withRetry bool) contract.ProviderContract {
		wrap := func(srv *httptest.Server, client *http.Client) model.Provider {
			if client == nil {
				client = srv.Client()
			}
			var p model.Provider = model.NewGeminiProvider(
				model.WithGeminiAuth(model.NewAPIKeyAuthProvider("x-goog-api-key", "gem-contract-key")),
				model.WithGeminiStreamClient(model.StreamClientConfig{HTTPClient: client, IdleTimeout: time.Second}),
			)
			if withRetry {
				p = model.NewRetryProvider(p, model.WithRetryBaseDelay(time.Millisecond))
			}
			return p
		}

		return contract.ProviderContract{
			Name:               "google-gemini",
			ExpectedText:       "hello world",
			ExpectedToolInputs: map[string]json.RawMessage{"call_1": json.RawMessage(`{"path":"a.go"}`)},
			TextStream: func(t *testing.T) (model.Provider, *model.GenerateRequest) {
				srv := startGeminiSSE(t, func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path != "/v1beta/models/gemini-2.5-pro:streamGenerateContent" || r.URL.Query().Get("alt") != "sse" {
						http.Error(w, "unexpected path "+r.URL.String(), http.StatusNotFound)
						return
					}
					if r.Header.Get("x-goog-api-key") != "gem-contract-key" {
						http.Error(w, "missing key", http.StatusUnauthorized)
						return
					}
					writeGeminiSSEFrames(w,
						geminiTextChunk("hello ", "", ""),
						geminiTextChunk("world", "STOP", `{"promptTokenCount":120,"cachedContentTokenCount":20,"candidatesTokenCount":5,"thoughtsTokenCount":10}`),
					)
				})
				req := newGeminiReq(geminiSpec(srv), testkit.UserText("hi"))
				req.System = "be concise"
				return wrap(srv, nil), req
			},
			ToolUseStream: func(t *testing.T) (model.Provider, *model.GenerateRequest) {
				srv := startGeminiSSE(t, func(w http.ResponseWriter, _ *http.Request) {
					writeGeminiSSEFrames(w,
						`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"call_1","name":"read","args":{"path":"a.go"}},"thoughtSignature":"sig_call_1"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":80,"candidatesTokenCount":12}}`,
					)
				})
				req := newGeminiReq(geminiSpec(srv), testkit.UserText("read a.go"))
				req.Tools = []model.ToolDefinition{{Name: "read", Parameters: json.RawMessage(`{"type":"object"}`)}}
				return wrap(srv, nil), req
			},
			PreFirstError: func(t *testing.T) (model.Provider, *model.GenerateRequest) {
				srv := startGeminiSSE(t, func(w http.ResponseWriter, _ *http.Request) {
					http.Error(w, `{"error":{"code":400,"message":"bad request schema","status":"INVALID_ARGUMENT"}}`, http.StatusBadRequest)
				})
				return wrap(srv, nil), newGeminiReq(geminiSpec(srv), testkit.UserText("bad"))
			},
			ExpectPreFirstError: func(t *testing.T, err error) {
				if !errors.Is(err, model.ErrProviderBadRequest) {
					t.Fatalf("PreFirstError = %v, want ErrProviderBadRequest", err)
				}
			},
			CancelStream: func(t *testing.T) contract.CancelStreamSetup {
				handlerDone := make(chan struct{})
				bodyClosed := make(chan struct{})
				var closeBodyOnce sync.Once
				srv := startGeminiSSE(t, func(w http.ResponseWriter, r *http.Request) {
					defer close(handlerDone)
					w.Header().Set("Content-Type", "text/event-stream")
					frame := "data: " + geminiTextChunk("chunk", "", "") + "\n\n"
					for range 32 {
						if _, err := io.WriteString(w, frame); err != nil {
							return
						}
					}
					w.(http.Flusher).Flush()
					<-r.Context().Done()
				})
				rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
					resp, err := srv.Client().Transport.RoundTrip(r)
					if resp != nil {
						orig := resp.Body
						resp.Body = struct {
							io.Reader
							io.Closer
						}{orig, closeFunc(func() error {
							closeBodyOnce.Do(func() { close(bodyClosed) })
							return orig.Close()
						})}
					}
					return resp, err
				})
				return contract.CancelStreamSetup{
					Provider:       wrap(srv, &http.Client{Transport: rt}),
					Request:        newGeminiReq(geminiSpec(srv), testkit.UserText("stream")),
					WaitFirstEvent: true,
					WaitIdle: func(t *testing.T) {
						timer := time.NewTimer(time.Second)
						defer timer.Stop()
						select {
						case <-handlerDone:
						case <-timer.C:
							t.Fatal("server handler leaked after cancel")
						}
						select {
						case <-bodyClosed:
						case <-timer.C:
							t.Fatal("response body was not closed after cancel")
						}
					},
				}
			},
		}
	}

	t.Run("direct", func(t *testing.T) { contract.RunProviderContract(t, buildContract(false)) })
	t.Run("with_retry_provider", func(t *testing.T) { contract.RunProviderContract(t, buildContract(true)) })
}

func TestGeminiRequestEncodingAndThinkingMapping(t *testing.T) {
	t.Parallel()

	t.Run("same_model_thoughtSignature_coalescing_tools_auth_and_immutability", func(t *testing.T) {
		t.Parallel()

		var gotPath, gotQuery, gotAuth, gotCustom, gotRelay string
		var gotRawBody []byte
		srv := startGeminiSSE(t, func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.Path
			gotQuery = r.URL.RawQuery
			gotAuth = r.Header.Get("Authorization")
			gotCustom = r.Header.Get("X-Default")
			gotRelay = r.Header.Get("X-Relay")
			gotRawBody, _ = io.ReadAll(r.Body)
			writeGeminiSSEFrames(w, geminiTextChunk("done", "STOP", `{"promptTokenCount":10,"candidatesTokenCount":2}`))
		})

		spec := testkit.Spec("google", model.WireAPIGoogleGemini, "models/gemini-2.5-pro")
		spec.BaseURL = srv.URL + "/v1beta?api-version=2025"
		spec.Reasoning = true
		spec.ThinkingLevelMap = testkit.ThinkingMap(map[model.ThinkingLevel]string{
			model.ThinkingLevelOff:    "off",
			model.ThinkingLevelLow:    "low",
			model.ThinkingLevelMedium: "medium",
			model.ThinkingLevelHigh:   "high",
		})
		// Different header casing ("x-default" vs default "X-Default") must deterministically override.
		spec.Compat = &model.CompatConfig{Headers: map[string]string{"x-default": "override", "X-Relay": "r1"}}

		otherSpec := testkit.Spec("anthropic", model.WireAPIAnthropicMessages, "claude-sonnet-4-5")
		longToolID := strings.Repeat("x", 70)

		req := &model.GenerateRequest{
			Model:         spec,
			System:        "System rule",
			ThinkingLevel: model.ThinkingLevelUltra, // Clamps silently to high -> thinkingBudget 24576
			MaxTokens:     2048,
			Temperature:   testkit.Ptr(0.0),
			StopSequences: []string{"END"},
			Tools: []model.ToolDefinition{{
				Name:        "read",
				Description: "Read file",
				Parameters:  json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}},"additionalProperties":false}`),
			}},
			Messages: []model.Message{
				testkit.UserMsg(testkit.TextBlock("turn 1"), testkit.MediaBlock("image/png", "", []byte{1, 2, 3})),
				testkit.AssistantMsg(otherSpec, model.StopReasonToolUse,
					testkit.ThinkingBlock("claude thought", "sig_claude"),
					testkit.ToolUseBlock(longToolID, "read", `["arr"]`),
				),
				testkit.ToolResultMsg(testkit.ToolResultBlock(longToolID, "", "ok-from-claude")),
				testkit.AssistantMsg(spec, model.StopReasonAborted, testkit.TextBlock("aborted partial")),
				testkit.AssistantMsg(spec, model.StopReasonToolUse,
					testkit.GeminiThinkingBlock("gemini thought", "gem_think_sig"),
					testkit.GeminiThinkingBlock("", "gem_redacted_sig"),
					testkit.WithSignatures(testkit.TextBlock("calling tool"), "", "gem_text_sig"),
					testkit.WithSignatures(testkit.TextBlock(""), "", "gem_empty_text_sig"),
					testkit.WithSignatures(testkit.ToolUseBlock("fc_1", "read", `{"path":"go.mod"}`), "", "gem_tool_sig"),
					testkit.WithSignatures(testkit.ToolUseBlock("fc_orphan", "read", ""), "", "gem_orphan_sig"),
				),
				testkit.ToolResultMsg(testkit.ToolErrorBlock("fc_1", "read", "permission denied")),
				testkit.UserMsg(testkit.TextBlock("continue"), testkit.MediaBlock("image/jpeg", "gs://bucket/a.jpg", nil)),
			},
		}
		orig := req.Clone()

		p := model.NewGeminiProvider(
			model.WithGeminiName("google-custom"),
			model.WithGeminiAuth(model.NewBearerAuthProvider("tok-gem")),
			model.WithGeminiHeaders(map[string]string{"X-Default": "base"}),
			model.WithGeminiHTTPClient(srv.Client()),
		)
		if p.Name() != "google-custom" {
			t.Fatalf("Name() = %q, want google-custom", p.Name())
		}
		events, err := contract.CollectStream(context.Background(), p, req)
		if err != nil {
			t.Fatalf("CollectStream failed: %v", err)
		}
		if !reflect.DeepEqual(req, orig) {
			t.Fatal("GeminiProvider.Stream mutated caller GenerateRequest")
		}
		if len(events) == 0 || events[len(events)-1].StopReason != model.StopReasonStop {
			t.Fatalf("unexpected events: %+v", events)
		}

		if gotPath != "/v1beta/models/gemini-2.5-pro:streamGenerateContent" ||
			!strings.Contains(gotQuery, "alt=sse") || !strings.Contains(gotQuery, "api-version=2025") ||
			gotAuth != "Bearer tok-gem" || gotCustom != "override" || gotRelay != "r1" {
			t.Fatalf("request metadata mismatch: path=%q query=%q auth=%q custom=%q relay=%q",
				gotPath, gotQuery, gotAuth, gotCustom, gotRelay)
		}

		assertGeminiStructuredRequest(t, gotRawBody)
	})

	t.Run("parameters_json_schema_preserves_standard_keywords_and_strips_meta_schema", func(t *testing.T) {
		t.Parallel()

		var gotBody []byte
		srv := startGeminiSSE(t, func(w http.ResponseWriter, r *http.Request) {
			var err error
			gotBody, err = io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read body: %v", err)
			}
			writeGeminiSSEFrames(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}`)
		})
		spec := testkit.Spec("google", model.WireAPIGoogleGemini, "gemini-4-neon")
		spec.BaseURL = srv.URL + "/v1beta"
		req := newGeminiReq(spec, testkit.UserText("hi"))
		req.Tools = []model.ToolDefinition{
			{
				Name:        "read",
				Description: "Read file",
				Parameters:  json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"},"offset":{"type":"integer","minimum":1}},"required":["path"],"additionalProperties":false}`),
			},
			{
				Name:        "mcp_tool",
				Description: "Tool with $schema metadata and nested subschemas",
				Parameters: json.RawMessage(`{
					"$schema": "https://json-schema.org/draft/2020-12/schema",
					"type": "object",
					"properties": {
						"$schema": {"type": "string", "description": "user property literally named $schema"},
						"nested": {"$schema": "http://json-schema.org/draft-07/schema#", "type": "array", "items": {"$schema": "http://json-schema.org/draft-07/schema#", "type": "string"}}
					},
					"anyOf": [{"$schema": "http://json-schema.org/draft-07/schema#", "required": ["$schema"]}],
					"$defs": {"node": {"$schema": "http://json-schema.org/draft-07/schema#", "type": "string"}},
					"additionalProperties": false
				}`),
			},
			{
				Name:        "no_args_empty",
				Description: "Empty params",
			},
			{
				Name:        "no_args_null",
				Description: "Null params",
				Parameters:  json.RawMessage(`null`),
			},
		}

		p := model.NewGeminiProvider(model.WithGeminiHTTPClient(srv.Client()))
		if _, err := contract.CollectStream(context.Background(), p, req); err != nil {
			t.Fatalf("CollectStream failed: %v", err)
		}

		var doc geminiDecodedRequest
		if err := json.Unmarshal(gotBody, &doc); err != nil {
			t.Fatalf("unmarshal body: %v\nraw: %s", err, string(gotBody))
		}
		if len(doc.Tools) != 1 || len(doc.Tools[0].FunctionDeclarations) != 4 {
			t.Fatalf("functionDeclarations = %+v, want 4", doc.Tools)
		}
		decls := doc.Tools[0].FunctionDeclarations
		for i, decl := range decls {
			if decl.Parameters != nil {
				t.Fatalf("decl[%d] (%s) unexpectedly populated legacy parameters: %+v", i, decl.Name, decl.Parameters)
			}
		}

		// Tool 0: built-in style schema preserves additionalProperties: false and minimum: 1 verbatim.
		if ap, ok := decls[0].ParametersJSONSchema["additionalProperties"].(bool); !ok || ap {
			t.Fatalf("read additionalProperties = %#v, want false", decls[0].ParametersJSONSchema["additionalProperties"])
		}
		props0, _ := decls[0].ParametersJSONSchema["properties"].(map[string]any)
		offset0, _ := props0["offset"].(map[string]any)
		if offset0["minimum"] != float64(1) {
			t.Fatalf("read offset.minimum = %#v, want 1", offset0["minimum"])
		}

		// Tool 1: meta "$schema" stripped at root & nested subschemas, but user property "$schema" preserved.
		mcpSchema := decls[1].ParametersJSONSchema
		if _, hasMeta := mcpSchema["$schema"]; hasMeta {
			t.Fatalf("mcp_tool root $schema was not stripped: %+v", mcpSchema)
		}
		mcpProps, _ := mcpSchema["properties"].(map[string]any)
		if _, hasUserProp := mcpProps["$schema"]; !hasUserProp {
			t.Fatalf("mcp_tool user property literally named $schema must be preserved: %+v", mcpProps)
		}
		nestedProp, _ := mcpProps["nested"].(map[string]any)
		if _, hasMeta := nestedProp["$schema"]; hasMeta {
			t.Fatalf("mcp_tool nested property $schema was not stripped: %+v", nestedProp)
		}
		nestedItems, _ := nestedProp["items"].(map[string]any)
		if _, hasMeta := nestedItems["$schema"]; hasMeta {
			t.Fatalf("mcp_tool items $schema was not stripped: %+v", nestedItems)
		}
		anyOfList, _ := mcpSchema["anyOf"].([]any)
		if len(anyOfList) != 1 {
			t.Fatalf("mcp_tool anyOf = %#v, want 1 entry", anyOfList)
		}
		if _, hasMeta := anyOfList[0].(map[string]any)["$schema"]; hasMeta {
			t.Fatalf("mcp_tool anyOf[0] $schema was not stripped: %+v", anyOfList[0])
		}
		defsMap, _ := mcpSchema["$defs"].(map[string]any)
		nodeDef, _ := defsMap["node"].(map[string]any)
		if _, hasMeta := nodeDef["$schema"]; hasMeta {
			t.Fatalf("mcp_tool $defs.node $schema was not stripped: %+v", nodeDef)
		}

		// Tools 2 & 3: empty and null parameters omit parametersJsonSchema completely.
		if decls[2].ParametersJSONSchema != nil || decls[3].ParametersJSONSchema != nil {
			t.Fatalf("empty/null tools should omit parametersJsonSchema: %+v %+v", decls[2], decls[3])
		}
	})

	t.Run("thinking_config_and_url_variants", func(t *testing.T) {
		t.Parallel()

		inferred3Pro := model.InferModelConfig(model.WireAPIGoogleGemini, model.MetadataHint{ID: "gemini-3-pro-preview"})
		inferred31Pro := model.InferModelConfig(model.WireAPIGoogleGemini, model.MetadataHint{ID: "gemini-3.1-pro-preview"})

		cases := []struct {
			name            string
			providerBaseURL string
			baseURL         string
			modelID         string
			reasoning       bool
			defaultThinking model.ThinkingLevel
			levelMap        map[model.ThinkingLevel]*string
			desired         model.ThinkingLevel
			wantURL         string
			wantThinkingCfg string
		}{
			{
				name:            "default_base_url_and_gemini_2_5_flash_off",
				baseURL:         "",
				modelID:         "gemini-2.5-flash",
				reasoning:       true,
				levelMap:        testkit.ThinkingMap(map[model.ThinkingLevel]string{model.ThinkingLevelOff: "off", model.ThinkingLevelLow: "low"}),
				desired:         model.ThinkingLevelOff,
				wantURL:         "https://generativelanguage.googleapis.com/v1beta/models/gemini-2.5-flash:streamGenerateContent?alt=sse",
				wantThinkingCfg: `{"includeThoughts":false,"thinkingBudget":0}`,
			},
			{
				name:            "provider_fallback_base_url_when_spec_empty",
				providerBaseURL: "https://fallback.example.com/v1beta",
				baseURL:         "",
				modelID:         "gemini-2.5-flash",
				reasoning:       true,
				levelMap:        testkit.ThinkingMap(map[model.ThinkingLevel]string{model.ThinkingLevelLow: "low"}),
				desired:         model.ThinkingLevelLow,
				wantURL:         "https://fallback.example.com/v1beta/models/gemini-2.5-flash:streamGenerateContent?alt=sse",
				wantThinkingCfg: `{"includeThoughts":true,"thinkingBudget":2048}`,
			},
			{
				name:            "gemini_2_5_pro_off_omits_thinking_config",
				baseURL:         "https://generativelanguage.googleapis.com",
				modelID:         "gemini-2.5-pro",
				reasoning:       true,
				levelMap:        testkit.ThinkingMap(map[model.ThinkingLevel]string{model.ThinkingLevelOff: "off", model.ThinkingLevelHigh: "high"}),
				desired:         model.ThinkingLevelOff,
				wantURL:         "https://generativelanguage.googleapis.com/v1beta/models/gemini-2.5-pro:streamGenerateContent?alt=sse",
				wantThinkingCfg: "",
			},
			{
				name:            "gemini_3_pro_preview_inferred_default_clamps_medium_to_LOW",
				baseURL:         "https://relay.example.com/v1beta",
				modelID:         "gemini-3-pro-preview",
				reasoning:       *inferred3Pro.Reasoning,
				defaultThinking: inferred3Pro.DefaultThinking,
				levelMap:        inferred3Pro.ThinkingLevelMap,
				desired:         "",
				wantURL:         "https://relay.example.com/v1beta/models/gemini-3-pro-preview:streamGenerateContent?alt=sse",
				wantThinkingCfg: `{"includeThoughts":true,"thinkingLevel":"LOW"}`,
			},
			{
				name:            "gemini_3_pro_preview_explicit_low_stays_LOW",
				baseURL:         "https://relay.example.com/v1beta",
				modelID:         "gemini-3-pro-preview",
				reasoning:       *inferred3Pro.Reasoning,
				defaultThinking: inferred3Pro.DefaultThinking,
				levelMap:        inferred3Pro.ThinkingLevelMap,
				desired:         model.ThinkingLevelLow,
				wantURL:         "https://relay.example.com/v1beta/models/gemini-3-pro-preview:streamGenerateContent?alt=sse",
				wantThinkingCfg: `{"includeThoughts":true,"thinkingLevel":"LOW"}`,
			},
			{
				name:            "gemini_3_pro_ultra_maps_to_HIGH",
				baseURL:         "https://relay.example.com/v1beta/models",
				modelID:         "gemini-3-pro",
				reasoning:       true,
				levelMap:        testkit.ThinkingMap(map[model.ThinkingLevel]string{model.ThinkingLevelHigh: "high", model.ThinkingLevelUltra: "ultra"}),
				desired:         model.ThinkingLevelUltra,
				wantURL:         "https://relay.example.com/v1beta/models/gemini-3-pro:streamGenerateContent?alt=sse",
				wantThinkingCfg: `{"includeThoughts":true,"thinkingLevel":"HIGH"}`,
			},
			{
				name:            "gemini_3_1_pro_preview_keeps_MEDIUM",
				baseURL:         "https://relay.example.com/v1beta",
				modelID:         "gemini-3.1-pro-preview",
				reasoning:       *inferred31Pro.Reasoning,
				defaultThinking: inferred31Pro.DefaultThinking,
				levelMap:        inferred31Pro.ThinkingLevelMap,
				desired:         model.ThinkingLevelMedium,
				wantURL:         "https://relay.example.com/v1beta/models/gemini-3.1-pro-preview:streamGenerateContent?alt=sse",
				wantThinkingCfg: `{"includeThoughts":true,"thinkingLevel":"MEDIUM"}`,
			},
			{
				name:            "gemini_3_1_pro_preview_clamps_minimal_to_LOW",
				baseURL:         "https://relay.example.com/v1beta",
				modelID:         "gemini-3.1-pro-preview",
				reasoning:       true,
				levelMap:        testkit.ThinkingMap(map[model.ThinkingLevel]string{model.ThinkingLevelLow: "minimal"}),
				desired:         model.ThinkingLevelLow,
				wantURL:         "https://relay.example.com/v1beta/models/gemini-3.1-pro-preview:streamGenerateContent?alt=sse",
				wantThinkingCfg: `{"includeThoughts":true,"thinkingLevel":"LOW"}`,
			},
			{
				name:            "gemini_3_flash_off_maps_to_MINIMAL",
				baseURL:         "https://relay.example.com/v1beta",
				modelID:         "gemini-3-flash",
				reasoning:       true,
				levelMap:        testkit.ThinkingMap(map[model.ThinkingLevel]string{model.ThinkingLevelOff: "off", model.ThinkingLevelMedium: "medium"}),
				desired:         model.ThinkingLevelOff,
				wantURL:         "https://relay.example.com/v1beta/models/gemini-3-flash:streamGenerateContent?alt=sse",
				wantThinkingCfg: `{"includeThoughts":false,"thinkingLevel":"MINIMAL"}`,
			},
			{
				name:            "gemini_4_xhigh_and_full_action_url_preserves_escaped_prefix",
				baseURL:         "https://relay.example.com/tenant%2Fteam/custom:streamGenerateContent",
				modelID:         "gemini-4-pro",
				reasoning:       true,
				levelMap:        testkit.ThinkingMap(map[model.ThinkingLevel]string{model.ThinkingLevelXHigh: "xhigh"}),
				desired:         model.ThinkingLevelXHigh,
				wantURL:         "https://relay.example.com/tenant%2Fteam/custom:streamGenerateContent?alt=sse",
				wantThinkingCfg: `{"includeThoughts":true,"thinkingLevel":"XHIGH"}`,
			},
			{
				name:            "gemini_4_neon_extra_high_alias_maps_to_XHIGH",
				baseURL:         "https://relay.example.com/v1beta",
				modelID:         "gemini-4-neon",
				reasoning:       true,
				levelMap:        testkit.ThinkingMap(map[model.ThinkingLevel]string{model.ThinkingLevelXHigh: "extra high"}),
				desired:         model.ThinkingLevelXHigh,
				wantURL:         "https://relay.example.com/v1beta/models/gemini-4-neon:streamGenerateContent?alt=sse",
				wantThinkingCfg: `{"includeThoughts":true,"thinkingLevel":"XHIGH"}`,
			},
			{
				name:            "gemini_4_carbon_xhigh_clamps_to_HIGH",
				baseURL:         "https://relay.example.com/v1beta",
				modelID:         "gemini-4-carbon",
				reasoning:       true,
				levelMap:        testkit.ThinkingMap(map[model.ThinkingLevel]string{model.ThinkingLevelXHigh: "extra high"}),
				desired:         model.ThinkingLevelXHigh,
				wantURL:         "https://relay.example.com/v1beta/models/gemini-4-carbon:streamGenerateContent?alt=sse",
				wantThinkingCfg: `{"includeThoughts":true,"thinkingLevel":"HIGH"}`,
			},
			{
				name:            "escaped_gateway_prefix_and_model_with_space_single_escaped",
				baseURL:         "https://relay.example.com/tenant%2Fteam/v1beta/",
				modelID:         "relay model",
				reasoning:       false,
				wantURL:         "https://relay.example.com/tenant%2Fteam/v1beta/models/relay%20model:streamGenerateContent?alt=sse",
				wantThinkingCfg: "",
			},
			{
				name:            "custom_integer_budget_string",
				baseURL:         "https://relay.example.com",
				modelID:         "gemini-2.5-pro",
				reasoning:       true,
				levelMap:        testkit.ThinkingMap(map[model.ThinkingLevel]string{model.ThinkingLevelLow: "1024"}),
				desired:         model.ThinkingLevelLow,
				wantURL:         "https://relay.example.com/models/gemini-2.5-pro:streamGenerateContent?alt=sse",
				wantThinkingCfg: `{"includeThoughts":true,"thinkingBudget":1024}`,
			},
			{
				name:            "non_reasoning_model_omits_thinking_config",
				baseURL:         "https://relay.example.com/v1beta",
				modelID:         "gemini-2.0-flash",
				reasoning:       false,
				levelMap:        testkit.ThinkingMap(map[model.ThinkingLevel]string{model.ThinkingLevelHigh: "high"}),
				desired:         model.ThinkingLevelHigh,
				wantURL:         "https://relay.example.com/v1beta/models/gemini-2.0-flash:streamGenerateContent?alt=sse",
				wantThinkingCfg: "",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				var capturedURL string
				var capturedGenCfg json.RawMessage
				rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
					capturedURL = r.URL.String()
					raw, _ := io.ReadAll(r.Body)
					var doc struct {
						GenerationConfig json.RawMessage `json:"generationConfig"`
					}
					_ = json.Unmarshal(raw, &doc)
					capturedGenCfg = doc.GenerationConfig
					sse := "data: " + geminiTextChunk("ok", "STOP", `{"promptTokenCount":1,"candidatesTokenCount":1}`) + "\n\n"
					return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(sse))}, nil
				})

				spec := testkit.Spec("google", model.WireAPIGoogleGemini, tc.modelID)
				spec.BaseURL = tc.baseURL
				spec.Reasoning = tc.reasoning
				spec.DefaultThinking = tc.defaultThinking
				spec.ThinkingLevelMap = tc.levelMap

				p := model.NewGeminiProvider(
					model.WithGeminiHTTPClient(&http.Client{Transport: rt}),
					model.WithGeminiBaseURL(tc.providerBaseURL),
				)
				req := newGeminiReq(spec, testkit.UserText("hi"))
				req.ThinkingLevel = tc.desired
				if _, err := contract.CollectStream(context.Background(), p, req); err != nil {
					t.Fatalf("CollectStream failed: %v", err)
				}
				if capturedURL != tc.wantURL {
					t.Fatalf("URL = %q, want %q", capturedURL, tc.wantURL)
				}
				var gen struct {
					ThinkingConfig json.RawMessage `json:"thinkingConfig"`
				}
				if len(capturedGenCfg) > 0 {
					_ = json.Unmarshal(capturedGenCfg, &gen)
				}
				if string(gen.ThinkingConfig) != tc.wantThinkingCfg {
					t.Fatalf("thinkingConfig = %s, want %s", string(gen.ThinkingConfig), tc.wantThinkingCfg)
				}
			})
		}
	})
}

func TestGeminiSSEResponseParsingUsageAndFinishReasons(t *testing.T) {
	t.Parallel()

	t.Run("thought_signature_tool_dedup_trailing_usage_and_fragmented_sse", func(t *testing.T) {
		t.Parallel()

		rawSSE := strings.Join([]string{
			`: keepalive`,
			`data: {"candidates":[{"content":{"parts":[{"thought":true,"text":"plan 1","thoughtSignature":"sig_th_1"},{"thought":true,"thoughtSignature":"sig_th_empty"}]}}]}`,
			``,
			`data: {"candidates":[{"content":{"parts":[{"text":"hi","thoughtSignature":"sig_txt_1"},{"text":"bye"},{"text":"","thoughtSignature":"sig_txt_empty"}]}}]}`,
			``,
			`data: {"candidates":[{"content":{"parts":[{"functionCall":{"name":"bash","args":{"cmd":"ls"}}},{"functionCall":{"id":"dup","name":"read","args":null}},{"functionCall":{"id":"dup","name":"grep"}}]},"finishReason":"STOP"}]}`,
			``,
			`data: {"usageMetadata":{"promptTokenCount":10000,"cachedContentTokenCount":4000,"candidatesTokenCount":500,"thoughtsTokenCount":1500}}`,
			``,
			`data: [DONE]`,
			``,
		}, "\r\n")

		rt := roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: 200,
				Header:     make(http.Header),
				Body:       io.NopCloser(iotest.OneByteReader(strings.NewReader(rawSSE))),
			}, nil
		})

		p := model.NewGeminiProvider(
			model.WithGeminiBaseURL("https://generativelanguage.googleapis.com/v1beta"),
			model.WithGeminiHTTPClient(&http.Client{Transport: rt}),
		)
		ch, err := p.Stream(context.Background(),
			newGeminiReq(testkit.Spec("google", model.WireAPIGoogleGemini, "gemini-2.5-pro"), testkit.UserText("go")))
		if err != nil {
			t.Fatalf("Stream failed: %v", err)
		}

		wantUsage := testkit.UsageWithCache(6000, 4000, 0, 500, 1500)
		type partEvent struct {
			typ   model.StreamEventType
			delta string
			sig   string
		}
		var (
			events          []model.StreamEvent
			partEvents      []partEvent
			startedIDs      []string
			endedInputs     = map[string]string{}
			gotUsageInitial *model.Usage
		)
		for ev := range ch {
			events = append(events, ev)
			switch ev.Type {
			case model.StreamEventThinkingDelta, model.StreamEventTextDelta, model.StreamEventThinkingSignature:
				partEvents = append(partEvents, partEvent{typ: ev.Type, delta: ev.Delta, sig: ev.ThoughtSignature})
			case model.StreamEventToolUseStart:
				startedIDs = append(startedIDs, ev.ToolUseID)
			case model.StreamEventToolUseEnd:
				endedInputs[ev.ToolUseID] = string(ev.ToolInput)
			case model.StreamEventUsage:
				gotUsageInitial = ev.Usage.Clone()
				// Mutate delivered snapshot in place to verify no aliasing or race with internal st.lastUsage.
				ev.Usage.UncachedInputTokens = 999999
				ev.Usage.OutputTokens = 888888
			}
		}

		wantPartEvents := []partEvent{
			{typ: model.StreamEventThinkingDelta, delta: "plan 1", sig: "sig_th_1"},
			{typ: model.StreamEventThinkingSignature, delta: "", sig: "sig_th_empty"},
			{typ: model.StreamEventTextDelta, delta: "hi", sig: "sig_txt_1"},
			{typ: model.StreamEventTextDelta, delta: "bye", sig: ""},
			{typ: model.StreamEventTextDelta, delta: "", sig: "sig_txt_empty"},
		}
		if !reflect.DeepEqual(partEvents, wantPartEvents) ||
			!reflect.DeepEqual(startedIDs, []string{"call_1", "dup", "call_2"}) ||
			endedInputs["call_1"] != `{"cmd":"ls"}` || endedInputs["dup"] != `{}` || endedInputs["call_2"] != `{}` {
			t.Fatalf("parsed parts mismatch:\ngot parts=%+v\nwant parts=%+v\nids=%v inputs=%v",
				partEvents, wantPartEvents, startedIDs, endedInputs)
		}
		if !reflect.DeepEqual(gotUsageInitial, wantUsage) {
			t.Fatalf("Usage = %#v, want %#v", gotUsageInitial, wantUsage)
		}
		last := events[len(events)-1]
		if last.Type != model.StreamEventDone || last.StopReason != model.StopReasonToolUse || !reflect.DeepEqual(last.Usage, wantUsage) {
			t.Fatalf("final event = %+v, want done/toolUse with intact usage %#v", last, wantUsage)
		}
	})

	t.Run("usage_buckets_and_finish_reason_matrix", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name       string
			chunk      string
			wantStop   model.StopReason
			wantErrSub string
			wantUsage  *model.Usage
		}{
			{
				name:      "explicit_zero_cached_marks_breakdown_true",
				chunk:     `{"candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":500,"cachedContentTokenCount":0,"candidatesTokenCount":20,"thoughtsTokenCount":5}}`,
				wantStop:  model.StopReasonStop,
				wantUsage: testkit.UsageWithCache(500, 0, 0, 20, 5),
			},
			{
				name:      "omitted_cached_marks_breakdown_false",
				chunk:     `{"candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":500,"candidatesTokenCount":20}}`,
				wantStop:  model.StopReasonStop,
				wantUsage: testkit.UsageNoCache(500, 20, 0),
			},
			{
				name:     "max_tokens_even_with_functionCall_maps_to_StopReasonLength",
				chunk:    `{"candidates":[{"content":{"parts":[{"functionCall":{"name":"write","args":{"path":"x"}}}]},"finishReason":"MAX_TOKENS"}]}`,
				wantStop: model.StopReasonLength,
			},
			{
				name:       "safety_finish_maps_to_StopReasonError_and_redacts_secret",
				chunk:      `{"candidates":[{"finishReason":"SAFETY","finishMessage":"blocked key sk-live1234567890"}]}`,
				wantStop:   model.StopReasonError,
				wantErrSub: "SAFETY",
			},
			{
				name:       "long_finish_message_truncates_with_ellipsis_and_redacts_secret",
				chunk:      `{"candidates":[{"finishReason":"MALFORMED_FUNCTION_CALL","finishMessage":"sk-live1234567890 ` + strings.Repeat("reason ", 220) + `"}]}`,
				wantStop:   model.StopReasonError,
				wantErrSub: "...",
			},
			{
				name:       "promptFeedback_blockReason_maps_to_StopReasonError",
				chunk:      `{"promptFeedback":{"blockReason":"PROHIBITED_CONTENT"}}`,
				wantStop:   model.StopReasonError,
				wantErrSub: "PROHIBITED_CONTENT",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				srv := startGeminiSSE(t, func(w http.ResponseWriter, _ *http.Request) {
					writeGeminiSSEFrames(w, tc.chunk)
				})
				spec := testkit.Spec("google", model.WireAPIGoogleGemini, "gemini-2.5-pro")
				spec.BaseURL = srv.URL + "/v1beta"
				p := model.NewGeminiProvider(model.WithGeminiHTTPClient(srv.Client()))

				events, err := contract.CollectStream(context.Background(), p, newGeminiReq(spec, testkit.UserText("test")))
				if err != nil {
					t.Fatalf("CollectStream failed: %v", err)
				}
				var gotUsage *model.Usage
				for _, ev := range events {
					if ev.Type == model.StreamEventUsage {
						gotUsage = ev.Usage
					}
				}
				if !reflect.DeepEqual(gotUsage, tc.wantUsage) {
					t.Fatalf("usage = %#v, want %#v", gotUsage, tc.wantUsage)
				}
				last := events[len(events)-1]
				if last.Type != model.StreamEventDone || last.StopReason != tc.wantStop {
					t.Fatalf("final event = %+v, want done/%q", last, tc.wantStop)
				}
				if tc.wantErrSub != "" && (!strings.Contains(last.Error, tc.wantErrSub) || strings.Contains(last.Error, "sk-live1234567890")) {
					t.Fatalf("final error = %q, want %q without secret", last.Error, tc.wantErrSub)
				}
			})
		}
	})
}

func TestGeminiErrorsRetryAndTimeouts(t *testing.T) {
	t.Parallel()

	t.Run("input_and_http_error_classification", func(t *testing.T) {
		t.Parallel()
		p := model.NewGeminiProvider()

		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := p.Stream(canceledCtx, newGeminiReq(testkit.Spec("google", model.WireAPIGoogleGemini, "gemini-2.5-pro"))); !errors.Is(err, model.ErrProviderCanceled) {
			t.Fatalf("canceled err = %v, want ErrProviderCanceled", err)
		}

		badSpecs := []*model.GenerateRequest{
			nil,
			newGeminiReq(testkit.Spec("google", model.WireAPIOpenAICompletions, "gemini-2.5-pro")),
			newGeminiReq(testkit.Spec("google", model.WireAPIGoogleGemini, "")),
			func() *model.GenerateRequest {
				s := testkit.Spec("google", model.WireAPIGoogleGemini, "gemini-2.5-pro")
				s.BaseURL = "https://user:secret@generativelanguage.googleapis.com/v1beta"
				return newGeminiReq(s)
			}(),
			func() *model.GenerateRequest {
				r := newGeminiReq(testkit.Spec("google", model.WireAPIGoogleGemini, "gemini-2.5-pro"), testkit.UserText("hi"))
				r.Tools = []model.ToolDefinition{{Name: "bad", Parameters: json.RawMessage(`{broken`)}}
				return r
			}(),
			newGeminiReq(testkit.Spec("google", model.WireAPIGoogleGemini, "gemini-2.5-pro"), model.Message{Role: "system", Content: []model.ContentBlock{testkit.TextBlock("x")}}),
		}
		for i, req := range badSpecs {
			if _, err := p.Stream(context.Background(), req); !errors.Is(err, model.ErrProviderInvalidInput) {
				t.Errorf("badSpecs[%d] err = %v, want ErrProviderInvalidInput", i, err)
			}
		}

		var nilProv *model.GeminiProvider
		if _, err := nilProv.Stream(context.Background(), newGeminiReq(testkit.Spec("google", model.WireAPIGoogleGemini, "gemini-2.5-pro"))); !errors.Is(err, model.ErrProviderInvalidInput) {
			t.Fatalf("nil provider err = %v, want ErrProviderInvalidInput", err)
		}

		// HTTP status error classification (401, 429, 503).
		for _, tc := range []struct {
			status   int
			wantErr  error
			wantRtry bool
		}{
			{401, model.ErrProviderAuth, false},
			{429, model.ErrProviderRateLimited, true},
			{503, model.ErrProviderUpstream, true},
		} {
			srv := startGeminiSSE(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Retry-After", "2")
				http.Error(w, `{"error":{"message":"upstream failure"}}`, tc.status)
			})
			spec := testkit.Spec("google", model.WireAPIGoogleGemini, "gemini-2.5-pro")
			spec.BaseURL = srv.URL + "/v1beta"
			gp := model.NewGeminiProvider(model.WithGeminiHTTPClient(srv.Client()))
			_, err := gp.Stream(context.Background(), newGeminiReq(spec, testkit.UserText("hi")))
			if !errors.Is(err, tc.wantErr) || model.IsRetryableError(err) != tc.wantRtry {
				t.Fatalf("status %d -> err=%v retryable=%v", tc.status, err, model.IsRetryableError(err))
			}
		}
	})

	t.Run("retry_pre_first_vs_no_mid_stream_retry_and_malformed_chunks", func(t *testing.T) {
		t.Parallel()

		var attempts atomic.Int32
		srv := startGeminiSSE(t, func(w http.ResponseWriter, _ *http.Request) {
			switch attempts.Add(1) {
			case 1:
				http.Error(w, `{"error":{"message":"busy"}}`, http.StatusServiceUnavailable)
			case 2:
				writeGeminiSSEFrames(w, `{"error":{"code":429,"message":"quota exceeded","status":"RESOURCE_EXHAUSTED"}}`)
			default:
				writeGeminiSSEFrames(w, geminiTextChunk("recovered", "STOP", `{"promptTokenCount":5,"candidatesTokenCount":1}`))
			}
		})
		spec := testkit.Spec("google", model.WireAPIGoogleGemini, "gemini-2.5-pro")
		spec.BaseURL = srv.URL + "/v1beta"
		rp := model.NewRetryProvider(
			model.NewGeminiProvider(model.WithGeminiHTTPClient(srv.Client())),
			model.WithMaxRetries(3), model.WithRetryBaseDelay(time.Millisecond),
		)
		events, err := contract.CollectStream(context.Background(), rp, newGeminiReq(spec, testkit.UserText("retry")))
		if err != nil || attempts.Load() != 3 || events[0].Delta != "recovered" {
			t.Fatalf("pre-first retry failed: attempts=%d err=%v events=%+v", attempts.Load(), err, events)
		}

		// Mid-stream truncation (EOF without finishReason) must emit StreamEventError and never retry.
		var truncAttempts atomic.Int32
		truncSrv := startGeminiSSE(t, func(w http.ResponseWriter, _ *http.Request) {
			truncAttempts.Add(1)
			writeGeminiSSEFrames(w, geminiTextChunk("partial", "", ""))
		})
		spec.BaseURL = truncSrv.URL + "/v1beta"
		rpTrunc := model.NewRetryProvider(
			model.NewGeminiProvider(model.WithGeminiHTTPClient(truncSrv.Client())),
			model.WithMaxRetries(3), model.WithRetryBaseDelay(time.Millisecond),
		)
		truncEvents, err := contract.CollectStream(context.Background(), rpTrunc, newGeminiReq(spec, testkit.UserText("trunc")))
		if err != nil || truncAttempts.Load() != 1 || len(truncEvents) != 2 ||
			truncEvents[1].Type != model.StreamEventError || !errors.Is(truncEvents[1].Err, model.ErrProviderStream) {
			t.Fatalf("mid-stream trunc: attempts=%d err=%v events=%+v", truncAttempts.Load(), err, truncEvents)
		}

		// Malformed SSE JSON, missing functionCall name, and code-less SSE error frame emit StreamEventError.
		for _, tc := range []struct {
			frame   string
			wantErr error
		}{
			{`{not-json`, model.ErrProviderStream},
			{`{"candidates":[{"content":{"parts":[{"functionCall":{"name":""}}]}}]}`, model.ErrProviderStream},
			{`{"error":{"message":"stream internal fault"}}`, model.ErrProviderUpstream},
		} {
			badSrv := startGeminiSSE(t, func(w http.ResponseWriter, _ *http.Request) {
				writeGeminiSSEFrames(w, tc.frame)
			})
			spec.BaseURL = badSrv.URL + "/v1beta"
			gp := model.NewGeminiProvider(model.WithGeminiHTTPClient(badSrv.Client()))
			evs, err := contract.CollectStream(context.Background(), gp, newGeminiReq(spec, testkit.UserText("bad")))
			if err != nil || len(evs) != 1 || evs[0].Type != model.StreamEventError || !errors.Is(evs[0].Err, tc.wantErr) {
				t.Fatalf("bad frame %q -> err=%v evs=%+v", tc.frame, err, evs)
			}
		}
	})

	t.Run("disables_global_timeout_and_enforces_idle_timeout", func(t *testing.T) {
		t.Parallel()

		slowSrv := startGeminiSSE(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: "+geminiTextChunk("one ", "", "")+"\n\n")
			w.(http.Flusher).Flush()
			time.Sleep(25 * time.Millisecond)
			_, _ = io.WriteString(w, "data: "+geminiTextChunk("two", "STOP", `{"promptTokenCount":4,"candidatesTokenCount":2}`)+"\n\n")
		})
		badClient := slowSrv.Client()
		badClient.Timeout = 5 * time.Millisecond // Must be neutralized by OpenSSEStream
		spec := testkit.Spec("google", model.WireAPIGoogleGemini, "gemini-2.5-pro")
		spec.BaseURL = slowSrv.URL + "/v1beta"
		gp := model.NewGeminiProvider(model.WithGeminiStreamClient(model.StreamClientConfig{
			HTTPClient: badClient, IdleTimeout: 500 * time.Millisecond,
		}))
		events, err := contract.CollectStream(context.Background(), gp, newGeminiReq(spec, testkit.UserText("slow")))
		if err != nil || len(events) < 3 || events[len(events)-1].StopReason != model.StopReasonStop {
			t.Fatalf("slow stream failed: err=%v events=%+v", err, events)
		}

		// Idle stall closes resp.Body and yields ErrStreamIdleTimeout.
		bodyClosed := make(chan struct{})
		var closeBodyOnce sync.Once
		stallSrv := startGeminiSSE(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		})
		rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			resp, err := stallSrv.Client().Transport.RoundTrip(r)
			if resp != nil {
				orig := resp.Body
				resp.Body = struct {
					io.Reader
					io.Closer
				}{orig, closeFunc(func() error {
					closeBodyOnce.Do(func() { close(bodyClosed) })
					return orig.Close()
				})}
			}
			return resp, err
		})
		spec.BaseURL = stallSrv.URL + "/v1beta"
		stallGP := model.NewGeminiProvider(model.WithGeminiStreamClient(model.StreamClientConfig{
			HTTPClient: &http.Client{Transport: rt}, IdleTimeout: 25 * time.Millisecond,
		}))
		stallCtx, stallCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer stallCancel()
		stallEvents, err := contract.CollectStream(stallCtx, stallGP, newGeminiReq(spec, testkit.UserText("stall")))
		if stallCtx.Err() != nil {
			t.Fatalf("idle timeout test hit test deadline instead of ErrStreamIdleTimeout: ctxErr=%v events=%+v", stallCtx.Err(), stallEvents)
		}
		if err != nil || len(stallEvents) != 1 || !errors.Is(stallEvents[0].Err, model.ErrStreamIdleTimeout) {
			t.Fatalf("stall stream err=%v events=%+v", err, stallEvents)
		}
		select {
		case <-bodyClosed:
		case <-time.After(time.Second):
			t.Fatal("stall response body was not closed after idle timeout")
		}
	})
}

type geminiDecodedRequest struct {
	SystemInstruction *struct {
		Parts []geminiDecodedPart `json:"parts"`
	} `json:"systemInstruction"`
	Contents []struct {
		Role  string              `json:"role"`
		Parts []geminiDecodedPart `json:"parts"`
	} `json:"contents"`
	Tools []struct {
		FunctionDeclarations []struct {
			Name                 string         `json:"name"`
			Description          string         `json:"description"`
			Parameters           map[string]any `json:"parameters"`
			ParametersJSONSchema map[string]any `json:"parametersJsonSchema"`
		} `json:"functionDeclarations"`
	} `json:"tools"`
	GenerationConfig *struct {
		MaxOutputTokens *int     `json:"maxOutputTokens"`
		Temperature     *float64 `json:"temperature"`
		StopSequences   []string `json:"stopSequences"`
		ThinkingConfig  *struct {
			IncludeThoughts *bool  `json:"includeThoughts"`
			ThinkingBudget  *int   `json:"thinkingBudget"`
			ThinkingLevel   string `json:"thinkingLevel"`
		} `json:"thinkingConfig"`
	} `json:"generationConfig"`
}

type geminiDecodedPart struct {
	Text             *string `json:"text"`
	Thought          bool    `json:"thought"`
	ThoughtSignature string  `json:"thoughtSignature"`
	FunctionCall     *struct {
		ID   string         `json:"id"`
		Name string         `json:"name"`
		Args map[string]any `json:"args"`
	} `json:"functionCall"`
	FunctionResponse *struct {
		ID       string            `json:"id"`
		Name     string            `json:"name"`
		Response map[string]string `json:"response"`
	} `json:"functionResponse"`
	InlineData *struct {
		MIMEType string `json:"mimeType"`
		Data     string `json:"data"`
	} `json:"inlineData"`
	FileData *struct {
		MIMEType string `json:"mimeType"`
		FileURI  string `json:"fileUri"`
	} `json:"fileData"`
}

func assertGeminiStructuredRequest(t *testing.T, raw []byte) {
	t.Helper()

	var doc geminiDecodedRequest
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal request body: %v\nraw: %s", err, string(raw))
	}
	for _, forbidden := range []string{"sig_claude", "aborted partial"} {
		if strings.Contains(string(raw), forbidden) {
			t.Fatalf("request body leaked %q: %s", forbidden, string(raw))
		}
	}

	if doc.SystemInstruction == nil || len(doc.SystemInstruction.Parts) != 1 ||
		doc.SystemInstruction.Parts[0].Text == nil || *doc.SystemInstruction.Parts[0].Text != "System rule" {
		t.Fatalf("systemInstruction mismatch: %+v", doc.SystemInstruction)
	}
	if doc.GenerationConfig == nil ||
		doc.GenerationConfig.MaxOutputTokens == nil || *doc.GenerationConfig.MaxOutputTokens != 2048 ||
		doc.GenerationConfig.Temperature == nil || *doc.GenerationConfig.Temperature != 0 ||
		!reflect.DeepEqual(doc.GenerationConfig.StopSequences, []string{"END"}) ||
		doc.GenerationConfig.ThinkingConfig == nil ||
		doc.GenerationConfig.ThinkingConfig.IncludeThoughts == nil || !*doc.GenerationConfig.ThinkingConfig.IncludeThoughts ||
		doc.GenerationConfig.ThinkingConfig.ThinkingBudget == nil || *doc.GenerationConfig.ThinkingConfig.ThinkingBudget != 24576 {
		t.Fatalf("generationConfig mismatch: %+v", doc.GenerationConfig)
	}
	wantParams := map[string]any{
		"type":                 "object",
		"properties":           map[string]any{"path": map[string]any{"type": "string"}},
		"additionalProperties": false,
	}
	if len(doc.Tools) != 1 || len(doc.Tools[0].FunctionDeclarations) != 1 ||
		doc.Tools[0].FunctionDeclarations[0].Name != "read" ||
		doc.Tools[0].FunctionDeclarations[0].Description != "Read file" ||
		doc.Tools[0].FunctionDeclarations[0].Parameters != nil ||
		!reflect.DeepEqual(doc.Tools[0].FunctionDeclarations[0].ParametersJSONSchema, wantParams) {
		t.Fatalf("tools[0].functionDeclarations mismatch: %+v", doc.Tools)
	}

	// Expected alternating sequence: user -> model (claude) -> user (tool_result) -> model (gemini) -> user (tool_results + user follow-up coalesced).
	if len(doc.Contents) != 5 {
		t.Fatalf("coalesced contents len = %d, want 5 (%s)", len(doc.Contents), string(raw))
	}
	assertGeminiTurn0To2(t, doc)
	assertGeminiTurn3And4(t, doc)
}

func assertGeminiTurn0To2(t *testing.T, doc geminiDecodedRequest) {
	t.Helper()

	t0 := doc.Contents[0]
	if t0.Role != "user" || len(t0.Parts) != 2 ||
		t0.Parts[0].Text == nil || *t0.Parts[0].Text != "turn 1" ||
		t0.Parts[1].InlineData == nil || t0.Parts[1].InlineData.MIMEType != "image/png" || t0.Parts[1].InlineData.Data != "AQID" {
		t.Fatalf("contents[0] mismatch: %+v", t0)
	}

	t1 := doc.Contents[1]
	wantWrappedArgs := map[string]any{"value": []any{"arr"}}
	if t1.Role != "model" || len(t1.Parts) != 2 ||
		t1.Parts[0].Thought || t1.Parts[0].ThoughtSignature != "" || t1.Parts[0].Text == nil || *t1.Parts[0].Text != "claude thought" ||
		t1.Parts[1].FunctionCall == nil || t1.Parts[1].ThoughtSignature != "" ||
		t1.Parts[1].FunctionCall.Name != "read" || t1.Parts[1].FunctionCall.ID == "" ||
		!reflect.DeepEqual(t1.Parts[1].FunctionCall.Args, wantWrappedArgs) {
		t.Fatalf("contents[1] mismatch: %+v", t1)
	}

	t2 := doc.Contents[2]
	if t2.Role != "user" || len(t2.Parts) != 1 || t2.Parts[0].FunctionResponse == nil ||
		t2.Parts[0].FunctionResponse.ID != t1.Parts[1].FunctionCall.ID ||
		t2.Parts[0].FunctionResponse.Name != "read" ||
		!reflect.DeepEqual(t2.Parts[0].FunctionResponse.Response, map[string]string{"output": "ok-from-claude"}) {
		t.Fatalf("contents[2] mismatch: %+v", t2)
	}
}

func assertGeminiTurn3And4(t *testing.T, doc geminiDecodedRequest) {
	t.Helper()

	t3 := doc.Contents[3]
	if t3.Role != "model" || len(t3.Parts) != 6 {
		t.Fatalf("contents[3] mismatch: %+v", t3)
	}
	if !t3.Parts[0].Thought || t3.Parts[0].Text == nil || *t3.Parts[0].Text != "gemini thought" || t3.Parts[0].ThoughtSignature != "gem_think_sig" {
		t.Fatalf("contents[3].parts[0] mismatch: %+v", t3.Parts[0])
	}
	if !t3.Parts[1].Thought || t3.Parts[1].Text != nil || t3.Parts[1].ThoughtSignature != "gem_redacted_sig" {
		t.Fatalf("contents[3].parts[1] mismatch: %+v", t3.Parts[1])
	}
	if t3.Parts[2].Thought || t3.Parts[2].Text == nil || *t3.Parts[2].Text != "calling tool" || t3.Parts[2].ThoughtSignature != "gem_text_sig" {
		t.Fatalf("contents[3].parts[2] mismatch: %+v", t3.Parts[2])
	}
	// Explicit empty text Part carrying thoughtSignature must preserve non-nil empty "text": "".
	if t3.Parts[3].Thought || t3.Parts[3].Text == nil || *t3.Parts[3].Text != "" || t3.Parts[3].ThoughtSignature != "gem_empty_text_sig" {
		t.Fatalf("contents[3].parts[3] mismatch: %+v", t3.Parts[3])
	}
	if t3.Parts[4].FunctionCall == nil || t3.Parts[4].FunctionCall.ID != "fc_1" || t3.Parts[4].FunctionCall.Name != "read" ||
		!reflect.DeepEqual(t3.Parts[4].FunctionCall.Args, map[string]any{"path": "go.mod"}) || t3.Parts[4].ThoughtSignature != "gem_tool_sig" {
		t.Fatalf("contents[3].parts[4] mismatch: %+v", t3.Parts[4])
	}
	if t3.Parts[5].FunctionCall == nil || t3.Parts[5].FunctionCall.ID != "fc_orphan" || t3.Parts[5].FunctionCall.Name != "read" ||
		!reflect.DeepEqual(t3.Parts[5].FunctionCall.Args, map[string]any{}) || t3.Parts[5].ThoughtSignature != "gem_orphan_sig" {
		t.Fatalf("contents[3].parts[5] mismatch: %+v", t3.Parts[5])
	}

	t4 := doc.Contents[4]
	if t4.Role != "user" || len(t4.Parts) != 4 ||
		t4.Parts[0].FunctionResponse == nil || t4.Parts[0].FunctionResponse.ID != "fc_1" ||
		t4.Parts[0].FunctionResponse.Name != "read" ||
		!reflect.DeepEqual(t4.Parts[0].FunctionResponse.Response, map[string]string{"error": "permission denied"}) ||
		t4.Parts[1].FunctionResponse == nil || t4.Parts[1].FunctionResponse.ID != "fc_orphan" ||
		t4.Parts[1].FunctionResponse.Name != "read" ||
		!reflect.DeepEqual(t4.Parts[1].FunctionResponse.Response, map[string]string{"error": "No result provided"}) ||
		t4.Parts[2].Text == nil || *t4.Parts[2].Text != "continue" ||
		t4.Parts[3].FileData == nil || t4.Parts[3].FileData.MIMEType != "image/jpeg" || t4.Parts[3].FileData.FileURI != "gs://bucket/a.jpg" {
		t.Fatalf("contents[4] mismatch: %+v", t4)
	}
}
