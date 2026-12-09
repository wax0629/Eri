package model_test

import (
	"encoding/json"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/wax0629/eri/pkg/core/model"
)

func isValidProtocolID(id string, maxLen int) bool {
	if id == "" || len(id) > maxLen {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-'
		if !ok {
			return false
		}
	}
	return true
}

func TestTransformMessagesNilAndEmpty(t *testing.T) {
	t.Parallel()

	target := model.ModelSpec{
		Provider: "anthropic",
		WireAPI:  model.WireAPIAnthropicMessages,
		Model:    "claude-sonnet-4-5",
	}

	if got := model.TransformMessages(nil, target); got != nil {
		t.Fatalf("TransformMessages(nil) = %#v, want nil", got)
	}

	empty := model.TransformMessages([]model.Message{}, target)
	if empty == nil || len(empty) != 0 {
		t.Fatalf("TransformMessages(empty) = %#v, want non-nil empty slice", empty)
	}

	allSkipped := model.TransformMessages([]model.Message{
		{
			Role:       model.RoleAssistant,
			Content:    []model.ContentBlock{{Type: model.BlockTypeText, Text: "partial"}},
			StopReason: model.StopReasonAborted,
		},
		{
			Role:         model.RoleAssistant,
			Content:      []model.ContentBlock{},
			StopReason:   model.StopReasonError,
			ErrorMessage: "upstream 502",
		},
	}, target)
	if allSkipped == nil || len(allSkipped) != 0 {
		t.Fatalf("TransformMessages(all skipped) = %#v, want non-nil empty slice", allSkipped)
	}
}

func TestTransformMessagesThinkingSignatureIsolation(t *testing.T) {
	t.Parallel()

	anthropicTarget := model.ModelSpec{
		Provider: "anthropic",
		WireAPI:  model.WireAPIAnthropicMessages,
		Model:    "claude-sonnet-4-5",
	}
	geminiTarget := model.ModelSpec{
		Provider: "google",
		WireAPI:  model.WireAPIGoogleGemini,
		Model:    "gemini-2.5-pro",
	}

	cases := []struct {
		name   string
		target model.ModelSpec
		input  []model.Message
		want   []model.Message
	}{
		{
			name:   "same model preserves anthropic thinking signature and redacted block",
			target: anthropicTarget,
			input: []model.Message{
				{
					Role: model.RoleAssistant,
					Content: []model.ContentBlock{
						{Type: model.BlockTypeThinking, Text: "step 1", Signature: "sig_anthropic_1"},
						{Type: model.BlockTypeThinking, Text: "", Signature: "sig_redacted_opaque"},
						{Type: model.BlockTypeThinking, Text: "   ", Signature: ""},
						{Type: model.BlockTypeThinking, Text: "unsigned thought"},
						{Type: model.BlockTypeText, Text: "final answer"},
					},
					Provider:   "anthropic",
					WireAPI:    model.WireAPIAnthropicMessages,
					Model:      "claude-sonnet-4-5",
					StopReason: model.StopReasonStop,
				},
			},
			want: []model.Message{
				{
					Role: model.RoleAssistant,
					Content: []model.ContentBlock{
						{Type: model.BlockTypeThinking, Text: "step 1", Signature: "sig_anthropic_1"},
						{Type: model.BlockTypeThinking, Text: "", Signature: "sig_redacted_opaque"},
						{Type: model.BlockTypeThinking, Text: "unsigned thought"},
						{Type: model.BlockTypeText, Text: "final answer"},
					},
					Provider:   "anthropic",
					WireAPI:    model.WireAPIAnthropicMessages,
					Model:      "claude-sonnet-4-5",
					StopReason: model.StopReasonStop,
				},
			},
		},
		{
			name:   "same model preserves gemini thoughtSignature on thinking, tool_use, and text",
			target: geminiTarget,
			input: []model.Message{
				{
					Role: model.RoleAssistant,
					Content: []model.ContentBlock{
						{Type: model.BlockTypeThinking, Text: "gemini plan", ThoughtSignature: "gem_think_sig"},
						{Type: model.BlockTypeText, Text: "calling tool", ThoughtSignature: "gem_text_sig"},
						{
							Type:             model.BlockTypeToolUse,
							ToolUseID:        "call_1",
							ToolName:         "read",
							ToolInput:        json.RawMessage(`{"path":"go.mod"}`),
							ThoughtSignature: "gem_tool_sig",
						},
					},
					Provider:   "google",
					WireAPI:    model.WireAPIGoogleGemini,
					Model:      "gemini-2.5-pro",
					StopReason: model.StopReasonToolUse,
				},
				{
					Role: model.RoleToolResult,
					Content: []model.ContentBlock{
						{Type: model.BlockTypeToolResult, ToolUseID: "call_1", ToolName: "read", ToolOutput: "module eri"},
					},
				},
			},
			want: []model.Message{
				{
					Role: model.RoleAssistant,
					Content: []model.ContentBlock{
						{Type: model.BlockTypeThinking, Text: "gemini plan", ThoughtSignature: "gem_think_sig"},
						{Type: model.BlockTypeText, Text: "calling tool", ThoughtSignature: "gem_text_sig"},
						{
							Type:             model.BlockTypeToolUse,
							ToolUseID:        "call_1",
							ToolName:         "read",
							ToolInput:        json.RawMessage(`{"path":"go.mod"}`),
							ThoughtSignature: "gem_tool_sig",
						},
					},
					Provider:   "google",
					WireAPI:    model.WireAPIGoogleGemini,
					Model:      "gemini-2.5-pro",
					StopReason: model.StopReasonToolUse,
				},
				{
					Role: model.RoleToolResult,
					Content: []model.ContentBlock{
						{Type: model.BlockTypeToolResult, ToolUseID: "call_1", ToolName: "read", ToolOutput: "module eri"},
					},
				},
			},
		},
		{
			name: "cross provider strips Signature and ThoughtSignature and downgrades thinking",
			target: model.ModelSpec{
				Provider: "anthropic-relay",
				WireAPI:  model.WireAPIAnthropicMessages,
				Model:    "claude-sonnet-4-5",
			},
			input: []model.Message{
				{
					Role: model.RoleAssistant,
					Content: []model.ContentBlock{
						{Type: model.BlockTypeThinking, Text: "reasoning trace", Signature: "sig_1", ThoughtSignature: "ts_1"},
						{Type: model.BlockTypeThinking, Text: "", Signature: "redacted_opaque"},
						{Type: model.BlockTypeText, Text: "visible reply", Signature: "txt_sig", ThoughtSignature: "txt_ts"},
						{
							Type:             model.BlockTypeToolUse,
							ToolUseID:        "call_1",
							ToolName:         "read",
							ToolInput:        json.RawMessage(`{"path":"ir.go"}`),
							Signature:        "tool_sig",
							ThoughtSignature: "gem_sig",
						},
					},
					Provider:   "anthropic",
					WireAPI:    model.WireAPIAnthropicMessages,
					Model:      "claude-sonnet-4-5",
					StopReason: model.StopReasonToolUse,
				},
				{
					Role: model.RoleToolResult,
					Content: []model.ContentBlock{
						{Type: model.BlockTypeToolResult, ToolUseID: "call_1", ToolOutput: "ok"},
					},
				},
			},
			want: []model.Message{
				{
					Role: model.RoleAssistant,
					Content: []model.ContentBlock{
						{Type: model.BlockTypeText, Text: "reasoning trace"},
						{Type: model.BlockTypeText, Text: "visible reply"},
						{
							Type:      model.BlockTypeToolUse,
							ToolUseID: "call_1",
							ToolName:  "read",
							ToolInput: json.RawMessage(`{"path":"ir.go"}`),
						},
					},
					Provider:   "anthropic",
					WireAPI:    model.WireAPIAnthropicMessages,
					Model:      "claude-sonnet-4-5",
					StopReason: model.StopReasonToolUse,
				},
				{
					Role: model.RoleToolResult,
					Content: []model.ContentBlock{
						{Type: model.BlockTypeToolResult, ToolUseID: "call_1", ToolOutput: "ok"},
					},
				},
			},
		},
		{
			name: "cross wire_api strips signatures even with same provider and model",
			target: model.ModelSpec{
				Provider: "openai",
				WireAPI:  model.WireAPIOpenAICompletions,
				Model:    "gpt-5",
			},
			input: []model.Message{
				{
					Role: model.RoleAssistant,
					Content: []model.ContentBlock{
						{Type: model.BlockTypeThinking, Text: "responses reasoning", Signature: "resp_sig_1"},
						{Type: model.BlockTypeToolUse, ToolUseID: "call_1", ToolName: "bash", ThoughtSignature: "resp_ts_1"},
					},
					Provider:   "openai",
					WireAPI:    model.WireAPIOpenAIResponses,
					Model:      "gpt-5",
					StopReason: model.StopReasonToolUse,
				},
				{
					Role: model.RoleToolResult,
					Content: []model.ContentBlock{
						{Type: model.BlockTypeToolResult, ToolUseID: "call_1", ToolOutput: "done"},
					},
				},
			},
			want: []model.Message{
				{
					Role: model.RoleAssistant,
					Content: []model.ContentBlock{
						{Type: model.BlockTypeText, Text: "responses reasoning"},
						{Type: model.BlockTypeToolUse, ToolUseID: "call_1", ToolName: "bash"},
					},
					Provider:   "openai",
					WireAPI:    model.WireAPIOpenAIResponses,
					Model:      "gpt-5",
					StopReason: model.StopReasonToolUse,
				},
				{
					Role: model.RoleToolResult,
					Content: []model.ContentBlock{
						{Type: model.BlockTypeToolResult, ToolUseID: "call_1", ToolOutput: "done"},
					},
				},
			},
		},
		{
			name: "cross model strips signatures even with same provider and wire_api",
			target: model.ModelSpec{
				Provider: "anthropic",
				WireAPI:  model.WireAPIAnthropicMessages,
				Model:    "claude-opus-4-5",
			},
			input: []model.Message{
				{
					Role: model.RoleAssistant,
					Content: []model.ContentBlock{
						{Type: model.BlockTypeThinking, Text: "sonnet reasoning", Signature: "sig_sonnet"},
						{Type: model.BlockTypeText, Text: "answer"},
					},
					Provider:   "anthropic",
					WireAPI:    model.WireAPIAnthropicMessages,
					Model:      "claude-sonnet-4-5",
					StopReason: model.StopReasonStop,
				},
			},
			want: []model.Message{
				{
					Role: model.RoleAssistant,
					Content: []model.ContentBlock{
						{Type: model.BlockTypeText, Text: "sonnet reasoning"},
						{Type: model.BlockTypeText, Text: "answer"},
					},
					Provider:   "anthropic",
					WireAPI:    model.WireAPIAnthropicMessages,
					Model:      "claude-sonnet-4-5",
					StopReason: model.StopReasonStop,
				},
			},
		},
		{
			name: "missing provenance never matches even when target has empty fields",
			target: model.ModelSpec{
				Provider: "",
				WireAPI:  model.WireAPIAnthropicMessages,
				Model:    "claude-sonnet-4-5",
			},
			input: []model.Message{
				{
					Role: model.RoleAssistant,
					Content: []model.ContentBlock{
						{Type: model.BlockTypeThinking, Text: "unverified", Signature: "sig_unverified"},
						{Type: model.BlockTypeToolUse, ToolUseID: "call_1", ToolName: "read", ThoughtSignature: "ts_unverified"},
					},
					Provider:   "",
					WireAPI:    model.WireAPIAnthropicMessages,
					Model:      "claude-sonnet-4-5",
					StopReason: model.StopReasonToolUse,
				},
				{
					Role: model.RoleToolResult,
					Content: []model.ContentBlock{
						{Type: model.BlockTypeToolResult, ToolUseID: "call_1", ToolOutput: "ok"},
					},
				},
			},
			want: []model.Message{
				{
					Role: model.RoleAssistant,
					Content: []model.ContentBlock{
						{Type: model.BlockTypeText, Text: "unverified"},
						{Type: model.BlockTypeToolUse, ToolUseID: "call_1", ToolName: "read"},
					},
					Provider:   "",
					WireAPI:    model.WireAPIAnthropicMessages,
					Model:      "claude-sonnet-4-5",
					StopReason: model.StopReasonToolUse,
				},
				{
					Role: model.RoleToolResult,
					Content: []model.ContentBlock{
						{Type: model.BlockTypeToolResult, ToolUseID: "call_1", ToolOutput: "ok"},
					},
				},
			},
		},
		{
			name:   "mixed provenance conversation preserves only matching model signatures",
			target: anthropicTarget,
			input: []model.Message{
				{
					Role: model.RoleAssistant,
					Content: []model.ContentBlock{
						{Type: model.BlockTypeThinking, Text: "claude turn 1", Signature: "sig_claude_1"},
						{Type: model.BlockTypeText, Text: "from claude"},
					},
					Provider:   "anthropic",
					WireAPI:    model.WireAPIAnthropicMessages,
					Model:      "claude-sonnet-4-5",
					StopReason: model.StopReasonStop,
				},
				{Role: model.RoleUser, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "switch to gemini"}}},
				{
					Role: model.RoleAssistant,
					Content: []model.ContentBlock{
						{Type: model.BlockTypeThinking, Text: "gemini turn 2", ThoughtSignature: "ts_gem_2"},
						{Type: model.BlockTypeToolUse, ToolUseID: "gem|call_1", ToolName: "read", ThoughtSignature: "ts_tool_2"},
					},
					Provider:   "google",
					WireAPI:    model.WireAPIGoogleGemini,
					Model:      "gemini-2.5-pro",
					StopReason: model.StopReasonToolUse,
				},
				{
					Role: model.RoleToolResult,
					Content: []model.ContentBlock{
						{Type: model.BlockTypeToolResult, ToolUseID: "gem|call_1", ToolName: "read", ToolOutput: "ok"},
					},
				},
			},
			want: []model.Message{
				{
					Role: model.RoleAssistant,
					Content: []model.ContentBlock{
						{Type: model.BlockTypeThinking, Text: "claude turn 1", Signature: "sig_claude_1"},
						{Type: model.BlockTypeText, Text: "from claude"},
					},
					Provider:   "anthropic",
					WireAPI:    model.WireAPIAnthropicMessages,
					Model:      "claude-sonnet-4-5",
					StopReason: model.StopReasonStop,
				},
				{Role: model.RoleUser, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "switch to gemini"}}},
				{
					Role: model.RoleAssistant,
					Content: []model.ContentBlock{
						{Type: model.BlockTypeText, Text: "gemini turn 2"},
						{Type: model.BlockTypeToolUse, ToolUseID: "gem_call_1", ToolName: "read"},
					},
					Provider:   "google",
					WireAPI:    model.WireAPIGoogleGemini,
					Model:      "gemini-2.5-pro",
					StopReason: model.StopReasonToolUse,
				},
				{
					Role: model.RoleToolResult,
					Content: []model.ContentBlock{
						{Type: model.BlockTypeToolResult, ToolUseID: "gem_call_1", ToolName: "read", ToolOutput: "ok"},
					},
				},
			},
		},
		{
			name:   "cross model assistant with only redacted thinking is skipped rather than emitting empty message",
			target: geminiTarget,
			input: []model.Message{
				{Role: model.RoleUser, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "hi"}}},
				{
					Role: model.RoleAssistant,
					Content: []model.ContentBlock{
						{Type: model.BlockTypeThinking, Text: "", Signature: "redacted_only"},
					},
					Provider:   "anthropic",
					WireAPI:    model.WireAPIAnthropicMessages,
					Model:      "claude-sonnet-4-5",
					StopReason: model.StopReasonStop,
				},
				{Role: model.RoleUser, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "next"}}},
			},
			want: []model.Message{
				{Role: model.RoleUser, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "hi"}}},
				{Role: model.RoleUser, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "next"}}},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := model.TransformMessages(tc.input, tc.target)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("TransformMessages mismatch:\n got: %#v\nwant: %#v", got, tc.want)
			}
		})
	}
}

func TestTransformMessagesToolUseIDNormalizationAndRemapping(t *testing.T) {
	t.Parallel()

	id40 := strings.Repeat("a", 40)
	id50 := strings.Repeat("b", 50)
	id64 := strings.Repeat("c", 64)
	id70 := strings.Repeat("d", 70)

	t.Run("protocol-specific length limits and character sanitization", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name        string
			wireAPI     model.WireAPI
			rawID       string
			maxLen      int
			expectExact string // non-empty means exact expected ID
		}{
			{
				name:        "valid short ID preserved on openai-completions",
				wireAPI:     model.WireAPIOpenAICompletions,
				rawID:       "toolu_01ABC_xyz-9",
				maxLen:      40,
				expectExact: "toolu_01ABC_xyz-9",
			},
			{
				name:        "40-char valid ID preserved on openai-completions",
				wireAPI:     model.WireAPIOpenAICompletions,
				rawID:       id40,
				maxLen:      40,
				expectExact: id40,
			},
			{
				name:    "50-char ID shortened to <=40 on openai-completions",
				wireAPI: model.WireAPIOpenAICompletions,
				rawID:   id50,
				maxLen:  40,
			},
			{
				name:        "50-char valid ID preserved on anthropic-messages",
				wireAPI:     model.WireAPIAnthropicMessages,
				rawID:       id50,
				maxLen:      64,
				expectExact: id50,
			},
			{
				name:        "64-char valid ID preserved on openai-responses",
				wireAPI:     model.WireAPIOpenAIResponses,
				rawID:       id64,
				maxLen:      64,
				expectExact: id64,
			},
			{
				name:    "70-char ID shortened to <=64 on google-gemini",
				wireAPI: model.WireAPIGoogleGemini,
				rawID:   id70,
				maxLen:  64,
			},
			{
				name:        "openai-responses pipe ID sanitized for anthropic-messages",
				wireAPI:     model.WireAPIAnthropicMessages,
				rawID:       "call_abc123|fc_xyz789",
				maxLen:      64,
				expectExact: "call_abc123_fc_xyz789",
			},
			{
				name:        "punctuation spaces and unicode sanitized",
				wireAPI:     model.WireAPIOpenAICompletions,
				rawID:       "工具 call:1/2.3",
				maxLen:      40,
				expectExact: "___call_1_2_3",
			},
			{
				name:        "unknown wire_api falls back to default 64 limit",
				wireAPI:     model.WireAPI("custom-wire"),
				rawID:       id50,
				maxLen:      64,
				expectExact: id50,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				msgs := []model.Message{
					{
						Role: model.RoleAssistant,
						Content: []model.ContentBlock{
							{
								Type:      model.BlockTypeToolUse,
								ToolUseID: tc.rawID,
								ToolName:  "read",
								ToolInput: json.RawMessage(`{"path":"ir.go"}`),
							},
						},
						Provider:   "openai",
						WireAPI:    model.WireAPIOpenAIResponses,
						Model:      "gpt-5",
						StopReason: model.StopReasonToolUse,
					},
					{
						Role: model.RoleToolResult,
						Content: []model.ContentBlock{
							{
								Type:       model.BlockTypeToolResult,
								ToolUseID:  tc.rawID,
								ToolName:   "read",
								ToolOutput: "package model",
							},
						},
					},
				}
				target := model.ModelSpec{Provider: "target", WireAPI: tc.wireAPI, Model: "m1"}

				got := model.TransformMessages(msgs, target)
				if len(got) != 2 {
					t.Fatalf("len(got) = %d, want 2", len(got))
				}
				gotUseID := got[0].Content[0].ToolUseID
				gotResID := got[1].Content[0].ToolUseID

				if !isValidProtocolID(gotUseID, tc.maxLen) {
					t.Fatalf("normalized tool_use.id %q violates charset/maxLen=%d", gotUseID, tc.maxLen)
				}
				if gotResID != gotUseID {
					t.Fatalf("tool_result.tool_use_id %q != tool_use.id %q", gotResID, gotUseID)
				}
				if tc.expectExact != "" && gotUseID != tc.expectExact {
					t.Fatalf("normalized id = %q, want %q", gotUseID, tc.expectExact)
				}

				// Determinism check.
				gotAgain := model.TransformMessages(msgs, target)
				if gotAgain[0].Content[0].ToolUseID != gotUseID {
					t.Fatalf("non-deterministic normalization: %q vs %q", gotUseID, gotAgain[0].Content[0].ToolUseID)
				}
			})
		}
	})

	t.Run("long shared-prefix IDs and sanitizing collisions stay distinct and paired 1:1", func(t *testing.T) {
		t.Parallel()

		sharedPrefix := "call_" + strings.Repeat("x", 40)
		longA := sharedPrefix + "_first"
		longB := sharedPrefix + "_second"

		msgs := []model.Message{
			{
				Role: model.RoleAssistant,
				Content: []model.ContentBlock{
					{Type: model.BlockTypeToolUse, ToolUseID: longA, ToolName: "read"},
					{Type: model.BlockTypeToolUse, ToolUseID: longB, ToolName: "read"},
					{Type: model.BlockTypeToolUse, ToolUseID: "call/1", ToolName: "bash"},
					{Type: model.BlockTypeToolUse, ToolUseID: "call:1", ToolName: "bash"},
					{Type: model.BlockTypeToolUse, ToolUseID: "call_1", ToolName: "bash"},
					{Type: model.BlockTypeToolUse, ToolUseID: "", ToolName: "read"},
				},
				Provider:   "openai",
				WireAPI:    model.WireAPIOpenAIResponses,
				Model:      "gpt-5",
				StopReason: model.StopReasonToolUse,
			},
			// Split and out-of-order tool_result messages.
			{
				Role: model.RoleToolResult,
				Content: []model.ContentBlock{
					{Type: model.BlockTypeToolResult, ToolUseID: longB, ToolOutput: "res-longB"},
					{Type: model.BlockTypeToolResult, ToolUseID: "call:1", ToolOutput: "res-colon"},
				},
			},
			{
				Role: model.RoleToolResult,
				Content: []model.ContentBlock{
					{Type: model.BlockTypeToolResult, ToolUseID: longA, ToolOutput: "res-longA"},
					{Type: model.BlockTypeToolResult, ToolUseID: "call/1", ToolOutput: "res-slash"},
					{Type: model.BlockTypeToolResult, ToolUseID: "call_1", ToolOutput: "res-underscore"},
					{Type: model.BlockTypeToolResult, ToolUseID: "", ToolOutput: "res-empty"},
				},
			},
		}

		target := model.ModelSpec{
			Provider: "openai",
			WireAPI:  model.WireAPIOpenAICompletions,
			Model:    "gpt-4.1",
		}

		got := model.TransformMessages(msgs, target)
		if len(got) != 3 {
			t.Fatalf("len(got) = %d, want 3 (no synthetic orphans expected)", len(got))
		}

		useBlocks := got[0].Content
		if len(useBlocks) != 6 {
			t.Fatalf("len(useBlocks) = %d, want 6", len(useBlocks))
		}
		seen := make(map[string]int, len(useBlocks))
		for i, b := range useBlocks {
			if !isValidProtocolID(b.ToolUseID, 40) {
				t.Fatalf("useBlocks[%d].ToolUseID = %q invalid for openai-completions", i, b.ToolUseID)
			}
			if prev, dup := seen[b.ToolUseID]; dup {
				t.Fatalf("collision between useBlocks[%d] and useBlocks[%d]: %q", prev, i, b.ToolUseID)
			}
			seen[b.ToolUseID] = i
		}

		// Verify 1:1 pairing between each tool_result and its original tool_use.
		gotOutputByID := make(map[string]string)
		for _, m := range got[1:] {
			for _, b := range m.Content {
				gotOutputByID[b.ToolUseID] = b.ToolOutput
			}
		}
		wantOutputs := []string{"res-longA", "res-longB", "res-slash", "res-colon", "res-underscore", "res-empty"}
		for i, wantOut := range wantOutputs {
			id := useBlocks[i].ToolUseID
			if gotOutputByID[id] != wantOut {
				t.Fatalf("tool_use[%d] (%q) mapped to output %q, want %q", i, id, gotOutputByID[id], wantOut)
			}
		}
	})

	t.Run("reused ID across turns gets disambiguated within maxLen and keeps turn pairing", func(t *testing.T) {
		t.Parallel()

		msgs := []model.Message{
			{
				Role: model.RoleAssistant,
				Content: []model.ContentBlock{
					{Type: model.BlockTypeToolUse, ToolUseID: id40, ToolName: "read"},
				},
				StopReason: model.StopReasonToolUse,
			},
			{
				Role: model.RoleToolResult,
				Content: []model.ContentBlock{
					{Type: model.BlockTypeToolResult, ToolUseID: id40, ToolOutput: "turn1"},
				},
			},
			{
				Role: model.RoleAssistant,
				Content: []model.ContentBlock{
					{Type: model.BlockTypeToolUse, ToolUseID: id40, ToolName: "read"},
				},
				StopReason: model.StopReasonToolUse,
			},
			{
				Role: model.RoleToolResult,
				Content: []model.ContentBlock{
					{Type: model.BlockTypeToolResult, ToolUseID: id40, ToolOutput: "turn2"},
				},
			},
		}

		target := model.ModelSpec{
			Provider: "openai",
			WireAPI:  model.WireAPIOpenAICompletions,
			Model:    "gpt-4.1",
		}
		got := model.TransformMessages(msgs, target)
		if len(got) != 4 {
			t.Fatalf("len(got) = %d, want 4", len(got))
		}
		t1Use := got[0].Content[0].ToolUseID
		t1Res := got[1].Content[0].ToolUseID
		t2Use := got[2].Content[0].ToolUseID
		t2Res := got[3].Content[0].ToolUseID

		if t1Use != id40 || t1Res != id40 {
			t.Fatalf("turn 1 IDs = (%q, %q), want %q", t1Use, t1Res, id40)
		}
		if t2Use == t1Use {
			t.Fatalf("turn 2 ID %q collided with turn 1 ID", t2Use)
		}
		if !isValidProtocolID(t2Use, 40) {
			t.Fatalf("turn 2 disambiguated ID %q invalid for maxLen 40", t2Use)
		}
		if t2Res != t2Use {
			t.Fatalf("turn 2 tool_result ID %q != tool_use ID %q", t2Res, t2Use)
		}
	})

	t.Run("standalone unmatched tool_result normalizes consistently", func(t *testing.T) {
		t.Parallel()

		msgs := []model.Message{
			{
				Role: model.RoleToolResult,
				Content: []model.ContentBlock{
					{Type: model.BlockTypeToolResult, ToolUseID: "orphan|id:1", ToolOutput: "first"},
					{Type: model.BlockTypeToolResult, ToolUseID: "orphan|id:1", ToolOutput: "dup"},
				},
			},
		}
		target := model.ModelSpec{
			Provider: "anthropic",
			WireAPI:  model.WireAPIAnthropicMessages,
			Model:    "claude-sonnet-4-5",
		}
		got := model.TransformMessages(msgs, target)
		if len(got) != 1 || len(got[0].Content) != 2 {
			t.Fatalf("unexpected result: %#v", got)
		}
		if got[0].Content[0].ToolUseID != "orphan_id_1" || got[0].Content[1].ToolUseID != "orphan_id_1" {
			t.Fatalf("unexpected standalone normalized IDs: %#v", got[0].Content)
		}
	})
}

func TestTransformMessagesSkipAbortedAndErrorAssistant(t *testing.T) {
	t.Parallel()

	target := model.ModelSpec{
		Provider: "anthropic",
		WireAPI:  model.WireAPIAnthropicMessages,
		Model:    "claude-sonnet-4-5",
	}

	t.Run("skips aborted and error assistant messages and their dangling tool results", func(t *testing.T) {
		t.Parallel()

		msgs := []model.Message{
			{Role: model.RoleUser, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "step 1"}}},
			{
				Role: model.RoleAssistant,
				Content: []model.ContentBlock{
					{Type: model.BlockTypeThinking, Text: "half thought", Signature: "sig_aborted"},
					{Type: model.BlockTypeToolUse, ToolUseID: "t_aborted", ToolName: "bash"},
				},
				Provider:   "anthropic",
				WireAPI:    model.WireAPIAnthropicMessages,
				Model:      "claude-sonnet-4-5",
				StopReason: model.StopReasonAborted,
			},
			{Role: model.RoleUser, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "step 2"}}},
			{
				Role: model.RoleAssistant,
				Content: []model.ContentBlock{
					{Type: model.BlockTypeToolUse, ToolUseID: "t_err", ToolName: "read"},
				},
				Provider:     "anthropic",
				WireAPI:      model.WireAPIAnthropicMessages,
				Model:        "claude-sonnet-4-5",
				StopReason:   model.StopReasonError,
				ErrorMessage: "upstream 500",
			},
			// Dangling tool result referencing only the skipped error assistant message.
			{
				Role: model.RoleToolResult,
				Content: []model.ContentBlock{
					{Type: model.BlockTypeToolResult, ToolUseID: "t_err", ToolOutput: "stale"},
				},
			},
			{Role: model.RoleUser, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "step 3"}}},
			// Truncated (length) assistant message MUST NOT be skipped.
			{
				Role: model.RoleAssistant,
				Content: []model.ContentBlock{
					{Type: model.BlockTypeText, Text: "truncated response"},
				},
				Provider:   "anthropic",
				WireAPI:    model.WireAPIAnthropicMessages,
				Model:      "claude-sonnet-4-5",
				StopReason: model.StopReasonLength,
			},
		}

		got := model.TransformMessages(msgs, target)
		if len(got) != 4 {
			t.Fatalf("len(got) = %d, want 4; got=%#v", len(got), got)
		}
		if got[0].Role != model.RoleUser || got[0].Content[0].Text != "step 1" {
			t.Fatalf("got[0] = %#v, want step 1 user", got[0])
		}
		if got[1].Role != model.RoleUser || got[1].Content[0].Text != "step 2" {
			t.Fatalf("got[1] = %#v, want step 2 user", got[1])
		}
		if got[2].Role != model.RoleUser || got[2].Content[0].Text != "step 3" {
			t.Fatalf("got[2] = %#v, want step 3 user", got[2])
		}
		if got[3].Role != model.RoleAssistant || got[3].StopReason != model.StopReasonLength {
			t.Fatalf("got[3] = %#v, want length assistant preserved", got[3])
		}
	})

	t.Run("interleaved error assistant does not break pairing of preceding valid tool_use", func(t *testing.T) {
		t.Parallel()

		msgs := []model.Message{
			{
				Role: model.RoleAssistant,
				Content: []model.ContentBlock{
					{Type: model.BlockTypeToolUse, ToolUseID: "t_valid", ToolName: "read"},
				},
				StopReason: model.StopReasonToolUse,
			},
			{
				Role: model.RoleAssistant,
				Content: []model.ContentBlock{
					{Type: model.BlockTypeToolUse, ToolUseID: "t_bad", ToolName: "bash"},
				},
				StopReason: model.StopReasonError,
			},
			{
				Role: model.RoleToolResult,
				Content: []model.ContentBlock{
					{Type: model.BlockTypeToolResult, ToolUseID: "t_bad", ToolOutput: "ignore"},
					{Type: model.BlockTypeToolResult, ToolUseID: "t_valid", ToolOutput: "ok"},
				},
			},
		}

		got := model.TransformMessages(msgs, target)
		if len(got) != 2 {
			t.Fatalf("len(got) = %d, want 2; got=%#v", len(got), got)
		}
		if len(got[1].Content) != 1 || got[1].Content[0].ToolUseID != "t_valid" || got[1].Content[0].ToolOutput != "ok" {
			t.Fatalf("unexpected tool_result after skipping error turn: %#v", got[1].Content)
		}
	})
}

func TestTransformMessagesOrphanToolUseSyntheticResult(t *testing.T) {
	t.Parallel()

	target := model.ModelSpec{
		Provider: "openai",
		WireAPI:  model.WireAPIOpenAICompletions,
		Model:    "gpt-4.1",
	}

	t.Run("orphan before user message gets normalized synthetic error tool_result", func(t *testing.T) {
		t.Parallel()

		msgs := []model.Message{
			{Role: model.RoleUser, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "inspect"}}},
			{
				Role: model.RoleAssistant,
				Content: []model.ContentBlock{
					{Type: model.BlockTypeToolUse, ToolUseID: "call|orphan/1", ToolName: "read", ToolInput: json.RawMessage(`{"path":"a.go"}`)},
					{Type: model.BlockTypeToolUse, ToolUseID: "call|orphan/2", ToolName: "bash", ToolInput: json.RawMessage(`{"cmd":"ls"}`)},
				},
				Provider:   "anthropic",
				WireAPI:    model.WireAPIAnthropicMessages,
				Model:      "claude-sonnet-4-5",
				StopReason: model.StopReasonToolUse,
			},
			{Role: model.RoleUser, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "stop"}}},
		}

		got := model.TransformMessages(msgs, target)
		if len(got) != 4 {
			t.Fatalf("len(got) = %d, want 4 (user, assistant, synthetic tool_result, user); got=%#v", len(got), got)
		}
		synth := got[2]
		if synth.Role != model.RoleToolResult {
			t.Fatalf("got[2].Role = %q, want %q", synth.Role, model.RoleToolResult)
		}
		if len(synth.Content) != 2 {
			t.Fatalf("len(synth.Content) = %d, want 2", len(synth.Content))
		}
		for i, wantName := range []string{"read", "bash"} {
			gotBlock := synth.Content[i]
			wantID := got[1].Content[i].ToolUseID
			if gotBlock.Type != model.BlockTypeToolResult {
				t.Fatalf("synth[%d].Type = %q, want tool_result", i, gotBlock.Type)
			}
			if gotBlock.ToolUseID != wantID {
				t.Fatalf("synth[%d].ToolUseID = %q, want normalized %q", i, gotBlock.ToolUseID, wantID)
			}
			if gotBlock.ToolName != wantName {
				t.Fatalf("synth[%d].ToolName = %q, want %q", i, gotBlock.ToolName, wantName)
			}
			if !gotBlock.IsError {
				t.Fatalf("synth[%d].IsError = false, want true", i)
			}
			if strings.TrimSpace(gotBlock.ToolOutput) == "" {
				t.Fatalf("synth[%d].ToolOutput must be non-empty", i)
			}
		}
		if got[3].Role != model.RoleUser || got[3].Content[0].Text != "stop" {
			t.Fatalf("got[3] = %#v, want trailing user message", got[3])
		}
	})

	t.Run("partial orphan keeps real result and synthesizes only missing tool_use", func(t *testing.T) {
		t.Parallel()

		msgs := []model.Message{
			{
				Role: model.RoleAssistant,
				Content: []model.ContentBlock{
					{Type: model.BlockTypeToolUse, ToolUseID: "t|1", ToolName: "read"},
					{Type: model.BlockTypeToolUse, ToolUseID: "t|2", ToolName: "bash"},
				},
				StopReason: model.StopReasonToolUse,
			},
			{
				Role: model.RoleToolResult,
				Content: []model.ContentBlock{
					{Type: model.BlockTypeToolResult, ToolUseID: "t|1", ToolName: "read", ToolOutput: "file ok"},
				},
			},
			{
				Role: model.RoleAssistant,
				Content: []model.ContentBlock{
					{Type: model.BlockTypeText, Text: "continuing"},
				},
				StopReason: model.StopReasonStop,
			},
		}

		got := model.TransformMessages(msgs, target)
		if len(got) != 4 {
			t.Fatalf("len(got) = %d, want 4; got=%#v", len(got), got)
		}
		if got[1].Content[0].ToolUseID != "t_1" || got[1].Content[0].IsError {
			t.Fatalf("real tool_result altered unexpectedly: %#v", got[1])
		}
		if got[2].Role != model.RoleToolResult || len(got[2].Content) != 1 {
			t.Fatalf("expected single synthetic tool_result at index 2: %#v", got[2])
		}
		synth := got[2].Content[0]
		if synth.ToolUseID != "t_2" || synth.ToolName != "bash" || !synth.IsError || synth.ToolOutput == "" {
			t.Fatalf("unexpected synthetic block for t_2: %#v", synth)
		}
		if got[3].Role != model.RoleAssistant || got[3].Content[0].Text != "continuing" {
			t.Fatalf("got[3] = %#v, want second assistant", got[3])
		}
	})

	t.Run("dangling orphan at end of history is closed with synthetic error tool_result", func(t *testing.T) {
		t.Parallel()

		msgs := []model.Message{
			{
				Role: model.RoleAssistant,
				Content: []model.ContentBlock{
					{Type: model.BlockTypeToolUse, ToolUseID: "tail|call", ToolName: "edit"},
				},
				StopReason: model.StopReasonLength,
			},
		}

		got := model.TransformMessages(msgs, target)
		if len(got) != 2 {
			t.Fatalf("len(got) = %d, want 2", len(got))
		}
		if got[0].Content[0].ToolUseID != "tail_call" {
			t.Fatalf("normalized tool_use.id = %q, want tail_call", got[0].Content[0].ToolUseID)
		}
		if got[1].Role != model.RoleToolResult || len(got[1].Content) != 1 {
			t.Fatalf("expected trailing synthetic tool_result: %#v", got[1])
		}
		synth := got[1].Content[0]
		if synth.ToolUseID != "tail_call" || synth.ToolName != "edit" || !synth.IsError {
			t.Fatalf("unexpected trailing synthetic tool_result: %#v", synth)
		}
	})
}

func TestTransformMessagesStrictImmutabilityAndIdempotency(t *testing.T) {
	t.Parallel()

	origToolInput := json.RawMessage(`{"path":"pkg/core/model/transform.go"}`)
	origOrphanInput := json.RawMessage(`{"cmd":"go test ./..."}`)
	origMediaBytes := []byte{0x89, 0x50, 0x4e, 0x47}
	origUsage := &model.Usage{
		UncachedInputTokens: 200,
		CacheReadTokens:     1000,
		OutputTokens:        80,
		ReasoningTokens:     40,
		HasCacheBreakdown:   true,
	}

	origMsgs := []model.Message{
		{
			Role: model.RoleUser,
			Content: []model.ContentBlock{
				{Type: model.BlockTypeText, Text: "please inspect"},
				{
					Type: model.BlockTypeMedia,
					Media: &model.Media{
						MIME: "image/png",
						URL:  "https://example.invalid/diagram.png",
						Data: origMediaBytes,
					},
				},
			},
		},
		{
			Role: model.RoleAssistant,
			Content: []model.ContentBlock{
				{Type: model.BlockTypeThinking, Text: "deep plan", Signature: "sig_orig_1"},
				{Type: model.BlockTypeThinking, Text: "", Signature: "redacted_orig"},
				{
					Type:             model.BlockTypeToolUse,
					ToolUseID:        "call_long_" + strings.Repeat("z", 45) + "|fc_1",
					ToolName:         "read",
					ToolInput:        origToolInput,
					ThoughtSignature: "gem_orig_ts",
				},
			},
			Provider:      "anthropic",
			WireAPI:       model.WireAPIAnthropicMessages,
			Model:         "claude-sonnet-4-5",
			ThinkingLevel: model.ThinkingLevelHigh,
			StopReason:    model.StopReasonToolUse,
			Usage:         origUsage,
		},
		{
			Role: model.RoleToolResult,
			Content: []model.ContentBlock{
				{
					Type:       model.BlockTypeToolResult,
					ToolUseID:  "call_long_" + strings.Repeat("z", 45) + "|fc_1",
					ToolName:   "read",
					ToolOutput: "file content",
				},
			},
		},
		{
			Role: model.RoleAssistant,
			Content: []model.ContentBlock{
				{Type: model.BlockTypeText, Text: "aborted partial"},
			},
			Provider:   "anthropic",
			WireAPI:    model.WireAPIAnthropicMessages,
			Model:      "claude-sonnet-4-5",
			StopReason: model.StopReasonAborted,
		},
		{
			Role: model.RoleAssistant,
			Content: []model.ContentBlock{
				{
					Type:             model.BlockTypeToolUse,
					ToolUseID:        "orphan|call",
					ToolName:         "bash",
					ToolInput:        origOrphanInput,
					ThoughtSignature: "gem_orphan_ts",
				},
			},
			Provider:   "google",
			WireAPI:    model.WireAPIGoogleGemini,
			Model:      "gemini-2.5-pro",
			StopReason: model.StopReasonToolUse,
		},
	}

	beforeClone := model.CloneMessages(origMsgs)
	beforeJSON, err := json.Marshal(origMsgs)
	if err != nil {
		t.Fatalf("json.Marshal(origMsgs) before failed: %v", err)
	}

	target := model.ModelSpec{
		Provider: "openai",
		WireAPI:  model.WireAPIOpenAICompletions,
		Model:    "gpt-4.1",
	}

	out := model.TransformMessages(origMsgs, target)

	// 1. Original messages must be byte-for-byte unchanged immediately after TransformMessages.
	afterJSON, err := json.Marshal(origMsgs)
	if err != nil {
		t.Fatalf("json.Marshal(origMsgs) after failed: %v", err)
	}
	if string(afterJSON) != string(beforeJSON) {
		t.Fatalf("origMsgs mutated during TransformMessages:\nbefore: %s\n after: %s", beforeJSON, afterJSON)
	}
	if !reflect.DeepEqual(origMsgs, beforeClone) {
		t.Fatalf("origMsgs deep state mutated during TransformMessages")
	}

	// 2. Idempotency: transforming an already-transformed slice for the same target is a no-op.
	outSecond := model.TransformMessages(out, target)
	if !reflect.DeepEqual(outSecond, out) {
		t.Fatalf("TransformMessages is not idempotent:\nfirst:  %#v\nsecond: %#v", out, outSecond)
	}

	// 2b. Concurrent pure execution against shared input must be race-free and deterministic.
	var wg sync.WaitGroup
	targets := []model.ModelSpec{
		target,
		{Provider: "anthropic", WireAPI: model.WireAPIAnthropicMessages, Model: "claude-sonnet-4-5"},
		{Provider: "google", WireAPI: model.WireAPIGoogleGemini, Model: "gemini-2.5-pro"},
		{Provider: "openai", WireAPI: model.WireAPIOpenAIResponses, Model: "gpt-5"},
	}
	for _, tgt := range targets {
		wg.Add(1)
		go func(spec model.ModelSpec) {
			defer wg.Done()
			gotA := model.TransformMessages(origMsgs, spec)
			gotB := model.TransformMessages(origMsgs, spec)
			if !reflect.DeepEqual(gotA, gotB) {
				t.Errorf("concurrent TransformMessages non-deterministic for %s", spec.WireAPI)
			}
		}(tgt)
	}
	wg.Wait()

	// 3. Mutate every nested buffer, pointer, and slice in out; original backing data must stay untouched.
	out[0].Content[0].Text = "mutated user"
	out[0].Content[1].Media.MIME = "image/jpeg"
	out[0].Content[1].Media.Data[0] = 0x00
	out[1].Content[0].Text = "mutated thinking"
	out[1].Content[1].ToolInput[2] = 'X'
	out[1].Usage.OutputTokens = 99999
	out[1].Content = append(out[1].Content, model.ContentBlock{Type: model.BlockTypeText, Text: "extra"})
	out[3].Content[0].ToolInput[2] = 'Y'
	out = append(out, model.Message{Role: model.RoleUser})
	_ = out

	afterMutateJSON, err := json.Marshal(origMsgs)
	if err != nil {
		t.Fatalf("json.Marshal(origMsgs) after out mutation failed: %v", err)
	}
	if string(afterMutateJSON) != string(beforeJSON) {
		t.Fatalf("origMsgs mutated via transformed output aliases:\nbefore: %s\n after: %s", beforeJSON, afterMutateJSON)
	}
	if string(origToolInput) != `{"path":"pkg/core/model/transform.go"}` {
		t.Fatalf("origToolInput backing bytes mutated: %q", string(origToolInput))
	}
	if string(origOrphanInput) != `{"cmd":"go test ./..."}` {
		t.Fatalf("origOrphanInput backing bytes mutated: %q", string(origOrphanInput))
	}
	if !reflect.DeepEqual(origMediaBytes, []byte{0x89, 0x50, 0x4e, 0x47}) {
		t.Fatalf("origMediaBytes mutated: %v", origMediaBytes)
	}
	if origUsage.OutputTokens != 80 {
		t.Fatalf("origUsage mutated: %#v", origUsage)
	}
}
