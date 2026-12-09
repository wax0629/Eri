package model_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/wax0629/eri/pkg/core/model"
)

func float64Ptr(v float64) *float64 { return &v }
func boolPtr(v bool) *bool          { return &v }
func stringPtr(v string) *string    { return &v }

func TestEnumIsValid(t *testing.T) {
	t.Parallel()

	t.Run("Role", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			val  model.Role
			want bool
		}{
			{model.RoleUser, true},
			{model.RoleAssistant, true},
			{model.RoleToolResult, true},
			{"", false},
			{"system", false},
			{"USER", false},
			{"tool", false},
		}
		for _, tc := range cases {
			if got := tc.val.IsValid(); got != tc.want {
				t.Errorf("Role(%q).IsValid() = %v, want %v", tc.val, got, tc.want)
			}
		}
	})

	t.Run("BlockType", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			val  model.BlockType
			want bool
		}{
			{model.BlockTypeText, true},
			{model.BlockTypeThinking, true},
			{model.BlockTypeToolUse, true},
			{model.BlockTypeToolResult, true},
			{model.BlockTypeMedia, true},
			{"", false},
			{"image", false},
			{"TEXT", false},
		}
		for _, tc := range cases {
			if got := tc.val.IsValid(); got != tc.want {
				t.Errorf("BlockType(%q).IsValid() = %v, want %v", tc.val, got, tc.want)
			}
		}
	})

	t.Run("StopReason", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			val  model.StopReason
			want bool
		}{
			{model.StopReasonStop, true},
			{model.StopReasonToolUse, true},
			{model.StopReasonLength, true},
			{model.StopReasonAborted, true},
			{model.StopReasonError, true},
			{"", false},
			{"tool_use", false},
			{"done", false},
			{"STOP", false},
		}
		for _, tc := range cases {
			if got := tc.val.IsValid(); got != tc.want {
				t.Errorf("StopReason(%q).IsValid() = %v, want %v", tc.val, got, tc.want)
			}
		}
	})

	t.Run("WireAPI", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			val  model.WireAPI
			want bool
		}{
			{model.WireAPIOpenAICompletions, true},
			{model.WireAPIAnthropicMessages, true},
			{model.WireAPIGoogleGemini, true},
			{model.WireAPIOpenAIResponses, true},
			{"", false},
			{"openai", false},
			{"gemini", false},
		}
		for _, tc := range cases {
			if got := tc.val.IsValid(); got != tc.want {
				t.Errorf("WireAPI(%q).IsValid() = %v, want %v", tc.val, got, tc.want)
			}
		}
	})

	t.Run("PricingSource", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			val  model.PricingSource
			want bool
		}{
			{model.PricingSourceConfigured, true},
			{model.PricingSourceEstimated, true},
			{"", false},
			{"unknown", false},
			{"CONFIGURED", false},
		}
		for _, tc := range cases {
			if got := tc.val.IsValid(); got != tc.want {
				t.Errorf("PricingSource(%q).IsValid() = %v, want %v", tc.val, got, tc.want)
			}
		}
	})

	t.Run("ThinkingLevel", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			val  model.ThinkingLevel
			want bool
		}{
			{model.ThinkingLevelOff, true},
			{model.ThinkingLevelLow, true},
			{model.ThinkingLevelMedium, true},
			{model.ThinkingLevelHigh, true},
			{model.ThinkingLevelXHigh, true},
			{model.ThinkingLevelMax, true},
			{model.ThinkingLevelUltra, true},
			{"", false},
			{"minimal", false},
			{"extra_high", false},
			{"HIGH", false},
		}
		for _, tc := range cases {
			if got := tc.val.IsValid(); got != tc.want {
				t.Errorf("ThinkingLevel(%q).IsValid() = %v, want %v", tc.val, got, tc.want)
			}
		}
	})

	t.Run("ThinkingMapSource", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			val  model.ThinkingMapSource
			want bool
		}{
			{model.ThinkingMapSourceAuto, true},
			{model.ThinkingMapSourceUser, true},
			{"", false},
			{"request-probe", false},
			{"USER", false},
		}
		for _, tc := range cases {
			if got := tc.val.IsValid(); got != tc.want {
				t.Errorf("ThinkingMapSource(%q).IsValid() = %v, want %v", tc.val, got, tc.want)
			}
		}
	})

	t.Run("StreamEventType", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			val  model.StreamEventType
			want bool
		}{
			{model.StreamEventTextDelta, true},
			{model.StreamEventThinkingDelta, true},
			{model.StreamEventThinkingSignature, true},
			{model.StreamEventToolUseStart, true},
			{model.StreamEventToolUseDelta, true},
			{model.StreamEventToolUseEnd, true},
			{model.StreamEventUsage, true},
			{model.StreamEventDone, true},
			{model.StreamEventError, true},
			{"", false},
			{"tool_call", false},
			{"DONE", false},
		}
		for _, tc := range cases {
			if got := tc.val.IsValid(); got != tc.want {
				t.Errorf("StreamEventType(%q).IsValid() = %v, want %v", tc.val, got, tc.want)
			}
		}
	})
}

func assertJSONRoundtrip[T any](t *testing.T, input T) {
	t.Helper()
	raw, err := json.Marshal(input)
	if err != nil {
		t.Fatalf("json.Marshal(%T) error: %v", input, err)
	}
	var decoded T
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("json.Unmarshal(%T) error: %v (raw=%s)", input, err, string(raw))
	}
	if !reflect.DeepEqual(decoded, input) {
		t.Fatalf("roundtrip mismatch for %T:\n got: %#v\nwant: %#v\njson: %s", input, decoded, input, string(raw))
	}
}

func TestJSONRoundtrip(t *testing.T) {
	t.Parallel()

	t.Run("ContentBlock", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name  string
			block model.ContentBlock
		}{
			{
				name:  "text",
				block: model.ContentBlock{Type: model.BlockTypeText, Text: "hello eri"},
			},
			{
				name: "thinking with signature",
				block: model.ContentBlock{
					Type:      model.BlockTypeThinking,
					Text:      "step 1: check invariants",
					Signature: "sig_anthropic_abc",
				},
			},
			{
				name: "tool_use with thought signature",
				block: model.ContentBlock{
					Type:             model.BlockTypeToolUse,
					ToolUseID:        "call_001",
					ToolName:         "read",
					ToolInput:        json.RawMessage(`{"path":"pkg/core/model/ir.go"}`),
					ThoughtSignature: "gemini_sig_xyz",
				},
			},
			{
				name: "tool_result error",
				block: model.ContentBlock{
					Type:       model.BlockTypeToolResult,
					ToolUseID:  "call_001",
					ToolName:   "read",
					ToolOutput: "file not found",
					IsError:    true,
				},
			},
			{
				name: "media inline and url",
				block: model.ContentBlock{
					Type: model.BlockTypeMedia,
					Media: &model.Media{
						MIME: "image/png",
						URL:  "https://example.invalid/chart.png",
						Data: []byte{0x89, 0x50, 0x4e, 0x47},
					},
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				assertJSONRoundtrip(t, tc.block)
			})
		}
	})

	t.Run("Usage", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name  string
			usage model.Usage
		}{
			{
				name: "with cache breakdown and reasoning",
				usage: model.Usage{
					UncachedInputTokens: 2000,
					CacheReadTokens:     80000,
					CacheWriteTokens:    10000,
					OutputTokens:        1000,
					ReasoningTokens:     2000,
					HasCacheBreakdown:   true,
				},
			},
			{
				name: "without cache breakdown",
				usage: model.Usage{
					UncachedInputTokens: 10000,
					HasCacheBreakdown:   false,
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				assertJSONRoundtrip(t, tc.usage)
			})
		}
	})

	t.Run("Message", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name string
			msg  model.Message
		}{
			{
				name: "user text message",
				msg: model.Message{
					Role:    model.RoleUser,
					Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "inspect repo"}},
				},
			},
			{
				name: "assistant message with provenance and usage",
				msg: model.Message{
					Role: model.RoleAssistant,
					Content: []model.ContentBlock{
						{Type: model.BlockTypeThinking, Text: "thinking...", Signature: "sig1"},
						{Type: model.BlockTypeToolUse, ToolUseID: "t1", ToolName: "bash", ToolInput: json.RawMessage(`{"cmd":"go test ./..."}`)},
					},
					Provider:      "anthropic",
					WireAPI:       model.WireAPIAnthropicMessages,
					Model:         "claude-sonnet-4-5",
					ThinkingLevel: model.ThinkingLevelMedium,
					StopReason:    model.StopReasonToolUse,
					Usage: &model.Usage{
						UncachedInputTokens: 120,
						CacheReadTokens:     800,
						OutputTokens:        64,
						ReasoningTokens:     128,
						HasCacheBreakdown:   true,
					},
				},
			},
			{
				name: "assistant error without usage",
				msg: model.Message{
					Role:         model.RoleAssistant,
					Content:      []model.ContentBlock{},
					Provider:     "openai",
					WireAPI:      model.WireAPIOpenAICompletions,
					Model:        "gpt-4.1",
					StopReason:   model.StopReasonError,
					ErrorMessage: "upstream 502 bad gateway",
					Usage:        nil,
				},
			},
			{
				name: "tool_result message",
				msg: model.Message{
					Role: model.RoleToolResult,
					Content: []model.ContentBlock{
						{
							Type:       model.BlockTypeToolResult,
							ToolUseID:  "t1",
							ToolName:   "bash",
							ToolOutput: "PASS",
							IsError:    false,
						},
					},
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				assertJSONRoundtrip(t, tc.msg)
			})
		}
	})

	t.Run("StreamEvent", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name  string
			event model.StreamEvent
		}{
			{
				name:  "text_delta",
				event: model.StreamEvent{Type: model.StreamEventTextDelta, Delta: "hello "},
			},
			{
				name:  "thinking_delta",
				event: model.StreamEvent{Type: model.StreamEventThinkingDelta, Delta: "analyzing"},
			},
			{
				name:  "thinking_signature",
				event: model.StreamEvent{Type: model.StreamEventThinkingSignature, Signature: "sig_v1"},
			},
			{
				name: "tool_use_start",
				event: model.StreamEvent{
					Type:             model.StreamEventToolUseStart,
					ToolUseID:        "call_1",
					ToolName:         "read",
					ThoughtSignature: "gem_sig",
				},
			},
			{
				name: "tool_use_delta",
				event: model.StreamEvent{
					Type:      model.StreamEventToolUseDelta,
					ToolUseID: "call_1",
					Delta:     `{"path":`,
				},
			},
			{
				name: "tool_use_end",
				event: model.StreamEvent{
					Type:      model.StreamEventToolUseEnd,
					ToolUseID: "call_1",
					ToolName:  "read",
					ToolInput: json.RawMessage(`{"path":"go.mod"}`),
				},
			},
			{
				name: "usage",
				event: model.StreamEvent{
					Type: model.StreamEventUsage,
					Usage: &model.Usage{
						UncachedInputTokens: 100,
						OutputTokens:        25,
						HasCacheBreakdown:   false,
					},
				},
			},
			{
				name: "done",
				event: model.StreamEvent{
					Type:       model.StreamEventDone,
					StopReason: model.StopReasonStop,
					Usage: &model.Usage{
						UncachedInputTokens: 100,
						CacheReadTokens:     500,
						OutputTokens:        40,
						HasCacheBreakdown:   true,
					},
				},
			},
			{
				name: "error",
				event: model.StreamEvent{
					Type:  model.StreamEventError,
					Error: "stream aborted unexpectedly",
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				assertJSONRoundtrip(t, tc.event)
			})
		}
	})

	t.Run("GenerateRequest", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name string
			req  model.GenerateRequest
		}{
			{
				name: "full request with zero temperature and nil reasoning rate",
				req: model.GenerateRequest{
					Model: model.ModelSpec{
						Provider:        "anthropic",
						Model:           "claude-sonnet-4-5",
						WireAPI:         model.WireAPIAnthropicMessages,
						BaseURL:         "https://api.anthropic.com",
						DisplayName:     "Claude Sonnet 4.5",
						ContextWindow:   200000,
						MaxOutput:       16384,
						SupportsTools:   true,
						Inputs:          []string{"text", "image"},
						Reasoning:       true,
						DefaultThinking: model.ThinkingLevelMedium,
						ThinkingLevelMap: map[model.ThinkingLevel]*string{
							model.ThinkingLevelOff:    stringPtr("none"),
							model.ThinkingLevelLow:    stringPtr("low"),
							model.ThinkingLevelMedium: stringPtr("medium"),
							model.ThinkingLevelHigh:   stringPtr("high"),
							model.ThinkingLevelXHigh:  stringPtr("extra_high"),
							model.ThinkingLevelMax:    stringPtr("max"),
							model.ThinkingLevelUltra:  nil,
						},
						ThinkingMapSource: model.ThinkingMapSourceUser,
						Pricing: &model.Pricing{
							Source:             model.PricingSourceConfigured,
							InputUncachedPer1M: float64Ptr(3.0),
							CacheReadPer1M:     float64Ptr(0.30),
							CacheWritePer1M:    float64Ptr(3.75),
							OutputPer1M:        float64Ptr(15.0),
							ReasoningPer1M:     nil,
						},
						Compat: &model.CompatConfig{
							SupportsStore:            boolPtr(false),
							SupportsDeveloperRole:    boolPtr(true),
							SupportsUsageInStreaming: boolPtr(true),
							SupportsReasoningEffort:  boolPtr(false),
							MaxTokensField:           "max_completion_tokens",
							ReasoningEffortField:     "reasoning_effort",
							ThinkingFormat:           "anthropic",
							Headers:                  map[string]string{"X-Relay": "v1"},
						},
					},
					System: "You are Eri.",
					Messages: []model.Message{
						{
							Role:    model.RoleUser,
							Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "hello"}},
						},
					},
					Tools: []model.ToolDefinition{
						{
							Name:        "read",
							Description: "Read file contents",
							Parameters:  json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`),
						},
					},
					ThinkingLevel: model.ThinkingLevelLow,
					MaxTokens:     4096,
					Temperature:   float64Ptr(0.0),
					StopSequences: []string{"</done>"},
					Metadata:      map[string]string{"purpose": "main", "run_id": "run_1"},
				},
			},
			{
				name: "minimal request",
				req: model.GenerateRequest{
					Model: model.ModelSpec{
						Provider: "openai",
						Model:    "gpt-4.1",
						WireAPI:  model.WireAPIOpenAICompletions,
					},
					Messages: []model.Message{},
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				assertJSONRoundtrip(t, tc.req)
			})
		}
	})
}

func TestCloneMessagesDeepImmutability(t *testing.T) {
	t.Parallel()

	if got := model.CloneMessages(nil); got != nil {
		t.Fatalf("CloneMessages(nil) = %#v, want nil", got)
	}
	emptyClone := model.CloneMessages([]model.Message{})
	if emptyClone == nil || len(emptyClone) != 0 {
		t.Fatalf("CloneMessages(empty) = %#v, want non-nil empty slice", emptyClone)
	}

	origInput := json.RawMessage(`{"path":"main.go"}`)
	origMediaBytes := []byte{1, 2, 3, 4}
	origMsgs := []model.Message{
		{
			Role: model.RoleAssistant,
			Content: []model.ContentBlock{
				{Type: model.BlockTypeThinking, Text: "plan", Signature: "sig_orig"},
				{
					Type:             model.BlockTypeToolUse,
					ToolUseID:        "id_1",
					ToolName:         "read",
					ToolInput:        origInput,
					ThoughtSignature: "thought_1",
				},
				{
					Type: model.BlockTypeMedia,
					Media: &model.Media{
						MIME: "image/png",
						URL:  "https://example.invalid/a.png",
						Data: origMediaBytes,
					},
				},
			},
			Provider:      "anthropic",
			WireAPI:       model.WireAPIAnthropicMessages,
			Model:         "claude-sonnet-4-5",
			ThinkingLevel: model.ThinkingLevelHigh,
			StopReason:    model.StopReasonToolUse,
			Usage: &model.Usage{
				UncachedInputTokens: 100,
				OutputTokens:        50,
				HasCacheBreakdown:   true,
			},
		},
	}

	snapshot := []byte(`{"path":"main.go"}`)
	cloned := model.CloneMessages(origMsgs)
	if !reflect.DeepEqual(cloned, origMsgs) {
		t.Fatalf("cloned != original: got %#v, want %#v", cloned, origMsgs)
	}

	// Mutate every nested slice, byte buffer, pointer, and field in the clone.
	cloned[0].Provider = "openai"
	cloned[0].Content[0].Text = "tampered"
	cloned[0].Content[0].Signature = ""
	cloned[0].Content[1].ToolInput[2] = 'X'
	cloned[0].Content[1].ToolInput = append(cloned[0].Content[1].ToolInput, '!')
	cloned[0].Content[2].Media.MIME = "image/jpeg"
	cloned[0].Content[2].Media.URL = "https://example.invalid/tampered.jpg"
	cloned[0].Content[2].Media.Data[0] = 0xff
	cloned[0].Usage.OutputTokens = 9999
	cloned[0].Usage.HasCacheBreakdown = false
	cloned[0].Content = append(cloned[0].Content, model.ContentBlock{Type: model.BlockTypeText, Text: "extra"})
	cloned = append(cloned, model.Message{Role: model.RoleUser})
	_ = cloned

	// Assert original history and backing byte buffers remain completely untouched.
	if origMsgs[0].Provider != "anthropic" {
		t.Fatalf("original Provider mutated: %q", origMsgs[0].Provider)
	}
	if len(origMsgs) != 1 || len(origMsgs[0].Content) != 3 {
		t.Fatalf("original slice lengths mutated: msgs=%d content=%d", len(origMsgs), len(origMsgs[0].Content))
	}
	if origMsgs[0].Content[0].Text != "plan" || origMsgs[0].Content[0].Signature != "sig_orig" {
		t.Fatalf("original thinking block mutated: %#v", origMsgs[0].Content[0])
	}
	if string(origMsgs[0].Content[1].ToolInput) != string(snapshot) || string(origInput) != string(snapshot) {
		t.Fatalf("original ToolInput mutated: got %q, want %q", string(origMsgs[0].Content[1].ToolInput), string(snapshot))
	}
	if origMsgs[0].Content[2].Media.MIME != "image/png" || origMsgs[0].Content[2].Media.URL != "https://example.invalid/a.png" {
		t.Fatalf("original Media metadata mutated: %#v", origMsgs[0].Content[2].Media)
	}
	if !reflect.DeepEqual(origMediaBytes, []byte{1, 2, 3, 4}) {
		t.Fatalf("original Media.Data mutated: %v", origMediaBytes)
	}
	if origMsgs[0].Usage.OutputTokens != 50 || !origMsgs[0].Usage.HasCacheBreakdown {
		t.Fatalf("original Usage mutated: %#v", origMsgs[0].Usage)
	}
}

func TestCloneRequestAndStreamEventImmutability(t *testing.T) {
	t.Parallel()

	// Nil receivers must be safe.
	if (*model.Usage)(nil).Clone() != nil {
		t.Fatal("(*Usage)(nil).Clone() != nil")
	}
	if (*model.Media)(nil).Clone() != nil {
		t.Fatal("(*Media)(nil).Clone() != nil")
	}
	if (*model.Pricing)(nil).Clone() != nil {
		t.Fatal("(*Pricing)(nil).Clone() != nil")
	}
	if (*model.CompatConfig)(nil).Clone() != nil {
		t.Fatal("(*CompatConfig)(nil).Clone() != nil")
	}
	if (*model.GenerateRequest)(nil).Clone() != nil {
		t.Fatal("(*GenerateRequest)(nil).Clone() != nil")
	}

	req := &model.GenerateRequest{
		Model: model.ModelSpec{
			Provider:  "openai",
			Model:     "gpt-5.6-sol",
			WireAPI:   model.WireAPIOpenAIResponses,
			Inputs:    []string{"text", "image"},
			Reasoning: true,
			ThinkingLevelMap: map[model.ThinkingLevel]*string{
				model.ThinkingLevelOff:   stringPtr("none"),
				model.ThinkingLevelXHigh: stringPtr("extra_high"),
				model.ThinkingLevelUltra: nil,
			},
			ThinkingMapSource: model.ThinkingMapSourceAuto,
			Pricing: &model.Pricing{
				Source:             model.PricingSourceEstimated,
				InputUncachedPer1M: float64Ptr(2.5),
				OutputPer1M:        float64Ptr(10.0),
			},
			Compat: &model.CompatConfig{
				SupportsStore: boolPtr(true),
				Headers:       map[string]string{"X-Test": "1"},
			},
		},
		Messages: []model.Message{
			{Role: model.RoleUser, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "hi"}}},
		},
		Tools: []model.ToolDefinition{
			{Name: "read", Parameters: json.RawMessage(`{"type":"object"}`)},
		},
		Temperature:   float64Ptr(0.2),
		StopSequences: []string{"STOP"},
		Metadata:      map[string]string{"purpose": "main"},
	}

	reqCopy := req.Clone()
	if !reflect.DeepEqual(reqCopy, req) {
		t.Fatalf("GenerateRequest.Clone() mismatch: got %#v, want %#v", reqCopy, req)
	}

	minimalReq := &model.GenerateRequest{
		Model: model.ModelSpec{
			Provider: "openai",
			Model:    "gpt-4.1",
			WireAPI:  model.WireAPIOpenAICompletions,
			Compat:   &model.CompatConfig{},
		},
	}
	minimalClone := minimalReq.Clone()
	if minimalClone.Messages != nil || minimalClone.Tools != nil || minimalClone.StopSequences != nil || minimalClone.Metadata != nil || minimalClone.Model.Inputs != nil || minimalClone.Model.ThinkingLevelMap != nil || minimalClone.Model.Compat.Headers != nil {
		t.Fatalf("GenerateRequest.Clone() did not preserve nil collections: %#v", minimalClone)
	}

	reqCopy.Model.Inputs[0] = "audio"
	*reqCopy.Model.ThinkingLevelMap[model.ThinkingLevelXHigh] = "tampered"
	reqCopy.Model.ThinkingLevelMap[model.ThinkingLevelUltra] = stringPtr("ultra")
	*reqCopy.Model.Pricing.InputUncachedPer1M = 999.0
	*reqCopy.Model.Compat.SupportsStore = false
	reqCopy.Model.Compat.Headers["X-Test"] = "2"
	reqCopy.Messages[0].Content[0].Text = "mutated"
	reqCopy.Tools[0].Parameters[0] = '['
	*reqCopy.Temperature = 0.9
	reqCopy.StopSequences[0] = "MUTATED"
	reqCopy.Metadata["purpose"] = "compaction"

	if req.Model.Inputs[0] != "text" {
		t.Fatalf("original Inputs mutated: %v", req.Model.Inputs)
	}
	if *req.Model.ThinkingLevelMap[model.ThinkingLevelXHigh] != "extra_high" || req.Model.ThinkingLevelMap[model.ThinkingLevelUltra] != nil {
		t.Fatalf("original ThinkingLevelMap mutated: %#v", req.Model.ThinkingLevelMap)
	}
	if *req.Model.Pricing.InputUncachedPer1M != 2.5 {
		t.Fatalf("original Pricing mutated: %v", *req.Model.Pricing.InputUncachedPer1M)
	}
	if !*req.Model.Compat.SupportsStore || req.Model.Compat.Headers["X-Test"] != "1" {
		t.Fatalf("original Compat mutated: %#v", req.Model.Compat)
	}
	if req.Messages[0].Content[0].Text != "hi" {
		t.Fatalf("original Messages mutated: %#v", req.Messages)
	}
	if string(req.Tools[0].Parameters) != `{"type":"object"}` {
		t.Fatalf("original Tools[0].Parameters mutated: %q", string(req.Tools[0].Parameters))
	}
	if *req.Temperature != 0.2 || req.StopSequences[0] != "STOP" || req.Metadata["purpose"] != "main" {
		t.Fatalf("original request scalars/maps mutated: temp=%v stop=%v meta=%v", *req.Temperature, req.StopSequences, req.Metadata)
	}

	ev := model.StreamEvent{
		Type:      model.StreamEventToolUseEnd,
		ToolUseID: "call_1",
		ToolName:  "read",
		ToolInput: json.RawMessage(`{"path":"a.go"}`),
		Usage:     &model.Usage{UncachedInputTokens: 10, OutputTokens: 5},
	}
	evCopy := ev.Clone()
	evCopy.ToolInput[2] = 'Z'
	evCopy.Usage.OutputTokens = 777
	if string(ev.ToolInput) != `{"path":"a.go"}` || ev.Usage.OutputTokens != 5 {
		t.Fatalf("original StreamEvent mutated: input=%q usage=%#v", string(ev.ToolInput), ev.Usage)
	}
}

type stubProvider struct {
	name   string
	events []model.StreamEvent
}

func (p *stubProvider) Name() string { return p.name }

func (p *stubProvider) Stream(ctx context.Context, req *model.GenerateRequest) (<-chan model.StreamEvent, error) {
	if req == nil {
		return nil, errors.New("nil request")
	}
	ch := make(chan model.StreamEvent)
	go func() {
		defer close(ch)
		for _, ev := range p.events {
			select {
			case <-ctx.Done():
				return
			case ch <- ev.Clone():
			}
		}
	}()
	return ch, nil
}

type stubAuthProvider struct {
	scheme string
	token  string
}

func (a *stubAuthProvider) Type() string { return a.scheme }

func (a *stubAuthProvider) Apply(ctx context.Context, req *http.Request) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+a.token)
	return nil
}

func (a *stubAuthProvider) Refresh(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	a.token = "refreshed-token"
	return nil
}

func TestProviderAndAuthProviderContracts(t *testing.T) {
	t.Parallel()

	var prov model.Provider = &stubProvider{
		name: "stub",
		events: []model.StreamEvent{
			{Type: model.StreamEventTextDelta, Delta: "ok"},
			{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
		},
	}
	if prov.Name() != "stub" {
		t.Fatalf("Provider.Name() = %q, want %q", prov.Name(), "stub")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ch, err := prov.Stream(ctx, &model.GenerateRequest{
		Model: model.ModelSpec{Provider: "stub", Model: "m1", WireAPI: model.WireAPIOpenAICompletions},
	})
	if err != nil {
		t.Fatalf("Provider.Stream() unexpected error: %v", err)
	}
	var got []model.StreamEvent
	for ev := range ch {
		got = append(got, ev)
	}
	if len(got) != 2 || got[0].Delta != "ok" || got[1].StopReason != model.StopReasonStop {
		t.Fatalf("unexpected stream events: %#v", got)
	}

	var auth model.AuthProvider = &stubAuthProvider{scheme: "bearer", token: "initial-token"}
	if auth.Type() != "bearer" {
		t.Fatalf("AuthProvider.Type() = %q, want %q", auth.Type(), "bearer")
	}
	req := httptest.NewRequest(http.MethodPost, "https://api.example.invalid/v1/chat", nil)
	if err := auth.Apply(ctx, req); err != nil {
		t.Fatalf("AuthProvider.Apply() unexpected error: %v", err)
	}
	if gotAuth := req.Header.Get("Authorization"); gotAuth != "Bearer initial-token" {
		t.Fatalf("Authorization = %q, want %q", gotAuth, "Bearer initial-token")
	}
	if err := auth.Refresh(ctx); err != nil {
		t.Fatalf("AuthProvider.Refresh() unexpected error: %v", err)
	}
	if err := auth.Apply(ctx, req); err != nil {
		t.Fatalf("AuthProvider.Apply() after refresh error: %v", err)
	}
	if gotAuth := req.Header.Get("Authorization"); gotAuth != "Bearer refreshed-token" {
		t.Fatalf("Authorization after refresh = %q, want %q", gotAuth, "Bearer refreshed-token")
	}
}
