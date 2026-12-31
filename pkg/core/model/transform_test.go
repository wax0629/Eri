package model_test

import (
	"encoding/json"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/wax0629/eri/internal/testkit"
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

// assertPureTransform runs TransformMessages while asserting two universal invariants:
// (1) msgs is byte-for-byte unmutated, and (2) transforming the output a second time is a no-op.
func assertPureTransform(t *testing.T, msgs []model.Message, target model.ModelSpec) []model.Message {
	t.Helper()
	beforeJSON, err := json.Marshal(msgs)
	if err != nil {
		t.Fatalf("json.Marshal(input) error: %v", err)
	}

	got := model.TransformMessages(msgs, target)

	afterJSON, err := json.Marshal(msgs)
	if err != nil {
		t.Fatalf("json.Marshal(input after) error: %v", err)
	}
	if string(afterJSON) != string(beforeJSON) {
		t.Fatalf("TransformMessages mutated input:\nbefore: %s\n after: %s", beforeJSON, afterJSON)
	}

	gotSecond := model.TransformMessages(got, target)
	if !reflect.DeepEqual(gotSecond, got) {
		t.Fatalf("TransformMessages not idempotent:\nfirst:  %#v\nsecond: %#v", got, gotSecond)
	}
	return got
}

func TestTransformMessagesNilAndEmpty(t *testing.T) {
	t.Parallel()

	target := testkit.Spec("anthropic", model.WireAPIAnthropicMessages, "claude-sonnet-4-5")

	if got := model.TransformMessages(nil, target); got != nil {
		t.Fatalf("TransformMessages(nil) = %#v, want nil", got)
	}
	if empty := assertPureTransform(t, []model.Message{}, target); empty == nil || len(empty) != 0 {
		t.Fatalf("TransformMessages(empty) = %#v, want non-nil empty slice", empty)
	}

	allSkipped := assertPureTransform(t, []model.Message{
		testkit.AssistantMsg(target, model.StopReasonAborted, testkit.TextBlock("partial")),
		{Role: model.RoleAssistant, Content: []model.ContentBlock{}, StopReason: model.StopReasonError, ErrorMessage: "upstream 502"},
	}, target)
	if allSkipped == nil || len(allSkipped) != 0 {
		t.Fatalf("TransformMessages(all skipped) = %#v, want non-nil empty slice", allSkipped)
	}
}

func TestTransformMessagesThinkingSignatureIsolation(t *testing.T) {
	t.Parallel()

	claude := testkit.Spec("anthropic", model.WireAPIAnthropicMessages, "claude-sonnet-4-5")
	claudeOpus := testkit.Spec("anthropic", model.WireAPIAnthropicMessages, "claude-opus-4-5")
	claudeRelay := testkit.Spec("anthropic-relay", model.WireAPIAnthropicMessages, "claude-sonnet-4-5")
	gemini := testkit.Spec("google", model.WireAPIGoogleGemini, "gemini-2.5-pro")
	openaiResp := testkit.Spec("openai", model.WireAPIOpenAIResponses, "gpt-5")
	openaiComp := testkit.Spec("openai", model.WireAPIOpenAICompletions, "gpt-5")
	deepseek := testkit.Spec("deepseek", model.WireAPIOpenAICompletions, "deepseek-reasoner")
	noProvider := testkit.Spec("", model.WireAPIAnthropicMessages, "claude-sonnet-4-5")

	cases := []struct {
		name          string
		target        model.ModelSpec
		input         []model.Message
		want          []model.Message
		wantUnchanged bool
	}{
		{
			name:   "same anthropic model keeps signed/redacted thinking, downgrades unsigned length-truncated thinking, drops blank",
			target: claude,
			input: []model.Message{
				testkit.AssistantMsg(claude, model.StopReasonLength,
					testkit.ThinkingBlock("step 1", "sig_anthropic_1"),
					testkit.ThinkingBlock("", "sig_redacted_opaque"),
					testkit.ThinkingBlock("   ", ""),
					testkit.ThinkingBlock("truncated unsigned thought", ""),
					testkit.TextBlock("final answer"),
				),
			},
			want: []model.Message{
				testkit.AssistantMsg(claude, model.StopReasonLength,
					testkit.ThinkingBlock("step 1", "sig_anthropic_1"),
					testkit.ThinkingBlock("", "sig_redacted_opaque"),
					testkit.TextBlock("truncated unsigned thought"),
					testkit.TextBlock("final answer"),
				),
			},
		},
		{
			name:   "same openai-responses model keeps encrypted thinking and downgrades unsigned thinking",
			target: openaiResp,
			input: []model.Message{
				testkit.AssistantMsg(openaiResp, model.StopReasonStop,
					testkit.ThinkingBlock("signed reasoning", "enc_sig_1"),
					testkit.ThinkingBlock("unsigned reasoning", ""),
				),
			},
			want: []model.Message{
				testkit.AssistantMsg(openaiResp, model.StopReasonStop,
					testkit.ThinkingBlock("signed reasoning", "enc_sig_1"),
					testkit.TextBlock("unsigned reasoning"),
				),
			},
		},
		{
			name:   "same openai-completions model preserves unsigned reasoning_content and drops blank thinking",
			target: deepseek,
			input: []model.Message{
				testkit.AssistantMsg(deepseek, model.StopReasonStop,
					testkit.ThinkingBlock("deepseek reasoning", ""),
					testkit.ThinkingBlock("   ", ""),
					testkit.TextBlock("answer"),
				),
			},
			want: []model.Message{
				testkit.AssistantMsg(deepseek, model.StopReasonStop,
					testkit.ThinkingBlock("deepseek reasoning", ""),
					testkit.TextBlock("answer"),
				),
			},
		},
		{
			name:   "same gemini model preserves thoughtSignature across thinking, text, and tool_use",
			target: gemini,
			input: []model.Message{
				testkit.AssistantMsg(gemini, model.StopReasonToolUse,
					testkit.GeminiThinkingBlock("gemini plan", "gem_think_sig"),
					testkit.ThinkingBlock("summary without per-part sig", ""),
					testkit.WithSignatures(testkit.TextBlock("calling tool"), "", "gem_text_sig"),
					testkit.WithSignatures(testkit.ToolUseBlock("call_1", "read", `{"path":"go.mod"}`), "", "gem_tool_sig"),
				),
				testkit.ToolResultMsg(testkit.ToolResultBlock("call_1", "read", "module eri")),
			},
			wantUnchanged: true,
		},
		{
			name:   "cross provider strips Signature and ThoughtSignature and backfills missing ToolName",
			target: claudeRelay,
			input: []model.Message{
				testkit.AssistantMsg(claude, model.StopReasonToolUse,
					testkit.WithSignatures(testkit.ThinkingBlock("reasoning trace", "sig_1"), "sig_1", "ts_1"),
					testkit.ThinkingBlock("", "redacted_opaque"),
					testkit.WithSignatures(testkit.TextBlock("visible reply"), "txt_sig", "txt_ts"),
					testkit.WithSignatures(testkit.ToolUseBlock("call_1", "read", `{"path":"ir.go"}`), "tool_sig", "gem_sig"),
				),
				testkit.ToolResultMsg(testkit.ToolResultBlock("call_1", "", "ok")),
			},
			want: []model.Message{
				testkit.AssistantMsg(claude, model.StopReasonToolUse,
					testkit.TextBlock("reasoning trace"),
					testkit.TextBlock("visible reply"),
					testkit.ToolUseBlock("call_1", "read", `{"path":"ir.go"}`),
				),
				testkit.ToolResultMsg(testkit.ToolResultBlock("call_1", "read", "ok")),
			},
		},
		{
			name:   "cross wire_api strips signatures even with same provider and model",
			target: openaiComp,
			input: []model.Message{
				testkit.AssistantMsg(openaiResp, model.StopReasonToolUse,
					testkit.ThinkingBlock("responses reasoning", "resp_sig_1"),
					testkit.WithSignatures(testkit.ToolUseBlock("call_1", "bash", ""), "", "resp_ts_1"),
				),
				testkit.ToolResultMsg(testkit.ToolResultBlock("call_1", "bash", "done")),
			},
			want: []model.Message{
				testkit.AssistantMsg(openaiResp, model.StopReasonToolUse,
					testkit.TextBlock("responses reasoning"),
					testkit.ToolUseBlock("call_1", "bash", ""),
				),
				testkit.ToolResultMsg(testkit.ToolResultBlock("call_1", "bash", "done")),
			},
		},
		{
			name:   "cross model strips signatures even with same provider and wire_api",
			target: claudeOpus,
			input: []model.Message{
				testkit.AssistantMsg(claude, model.StopReasonStop,
					testkit.ThinkingBlock("sonnet reasoning", "sig_sonnet"),
					testkit.TextBlock("answer"),
				),
			},
			want: []model.Message{
				testkit.AssistantMsg(claude, model.StopReasonStop,
					testkit.TextBlock("sonnet reasoning"),
					testkit.TextBlock("answer"),
				),
			},
		},
		{
			name:   "missing provenance never matches even when target has empty fields",
			target: noProvider,
			input: []model.Message{
				testkit.AssistantMsg(noProvider, model.StopReasonToolUse,
					testkit.ThinkingBlock("unverified", "sig_unverified"),
					testkit.WithSignatures(testkit.ToolUseBlock("call_1", "read", ""), "", "ts_unverified"),
				),
				testkit.ToolResultMsg(testkit.ToolResultBlock("call_1", "read", "ok")),
			},
			want: []model.Message{
				testkit.AssistantMsg(noProvider, model.StopReasonToolUse,
					testkit.TextBlock("unverified"),
					testkit.ToolUseBlock("call_1", "read", ""),
				),
				testkit.ToolResultMsg(testkit.ToolResultBlock("call_1", "read", "ok")),
			},
		},
		{
			name:   "mixed provenance conversation preserves only matching model signatures",
			target: claude,
			input: []model.Message{
				testkit.AssistantMsg(claude, model.StopReasonStop,
					testkit.ThinkingBlock("claude turn 1", "sig_claude_1"),
					testkit.TextBlock("from claude"),
				),
				testkit.UserText("switch to gemini"),
				testkit.AssistantMsg(gemini, model.StopReasonToolUse,
					testkit.GeminiThinkingBlock("gemini turn 2", "ts_gem_2"),
					testkit.WithSignatures(testkit.ToolUseBlock("gem|call_1", "read", ""), "", "ts_tool_2"),
				),
				testkit.ToolResultMsg(testkit.ToolResultBlock("gem|call_1", "read", "ok")),
			},
			want: []model.Message{
				testkit.AssistantMsg(claude, model.StopReasonStop,
					testkit.ThinkingBlock("claude turn 1", "sig_claude_1"),
					testkit.TextBlock("from claude"),
				),
				testkit.UserText("switch to gemini"),
				testkit.AssistantMsg(gemini, model.StopReasonToolUse,
					testkit.TextBlock("gemini turn 2"),
					testkit.ToolUseBlock("gem_call_1", "read", ""),
				),
				testkit.ToolResultMsg(testkit.ToolResultBlock("gem_call_1", "read", "ok")),
			},
		},
		{
			name:   "cross model assistant with only redacted thinking is dropped",
			target: gemini,
			input: []model.Message{
				testkit.UserText("hi"),
				testkit.AssistantMsg(claude, model.StopReasonStop, testkit.ThinkingBlock("", "redacted_only")),
				testkit.UserText("next"),
			},
			want: []model.Message{testkit.UserText("hi"), testkit.UserText("next")},
		},
		{
			name:   "same anthropic model preserves redacted_thinking block and exact order, drops empty redacted_thinking",
			target: claude,
			input: []model.Message{
				testkit.AssistantMsg(claude, model.StopReasonToolUse,
					testkit.RedactedThinkingBlock("EmwK_opaque_first"),
					testkit.ThinkingBlock("visible thought", "sig_1"),
					testkit.RedactedThinkingBlock(""),
					testkit.RedactedThinkingBlock("EmwK_opaque_second"),
					testkit.TextBlock("calling read"),
					testkit.ToolUseBlock("toolu_1", "read", `{"path":"a.go"}`),
				),
				testkit.ToolResultMsg(testkit.ToolResultBlock("toolu_1", "read", "ok")),
			},
			want: []model.Message{
				testkit.AssistantMsg(claude, model.StopReasonToolUse,
					testkit.RedactedThinkingBlock("EmwK_opaque_first"),
					testkit.ThinkingBlock("visible thought", "sig_1"),
					testkit.RedactedThinkingBlock("EmwK_opaque_second"),
					testkit.TextBlock("calling read"),
					testkit.ToolUseBlock("toolu_1", "read", `{"path":"a.go"}`),
				),
				testkit.ToolResultMsg(testkit.ToolResultBlock("toolu_1", "read", "ok")),
			},
		},
		{
			name:   "cross provider drops redacted_thinking without leaking ciphertext as text",
			target: claudeRelay,
			input: []model.Message{
				testkit.AssistantMsg(claude, model.StopReasonToolUse,
					testkit.RedactedThinkingBlock("EmwK_secret_ciphertext"),
					testkit.ThinkingBlock("thought", "sig_1"),
					testkit.ToolUseBlock("toolu_1", "read", ""),
				),
				testkit.ToolResultMsg(testkit.ToolResultBlock("toolu_1", "read", "ok")),
			},
			want: []model.Message{
				testkit.AssistantMsg(claude, model.StopReasonToolUse,
					testkit.TextBlock("thought"),
					testkit.ToolUseBlock("toolu_1", "read", ""),
				),
				testkit.ToolResultMsg(testkit.ToolResultBlock("toolu_1", "read", "ok")),
			},
		},
		{
			name:   "cross model drops redacted_thinking-only assistant message",
			target: claudeOpus,
			input: []model.Message{
				testkit.UserText("hi"),
				testkit.AssistantMsg(claude, model.StopReasonStop, testkit.RedactedThinkingBlock("EmwK_secret_only")),
				testkit.UserText("next"),
			},
			want: []model.Message{testkit.UserText("hi"), testkit.UserText("next")},
		},
		{
			name:   "cross wire_api drops redacted_thinking without leaking ciphertext",
			target: openaiComp,
			input: []model.Message{
				testkit.AssistantMsg(claude, model.StopReasonStop,
					testkit.RedactedThinkingBlock("EmwK_secret_ciphertext"),
					testkit.TextBlock("safe reply"),
				),
			},
			want: []model.Message{
				testkit.AssistantMsg(claude, model.StopReasonStop,
					testkit.TextBlock("safe reply"),
				),
			},
		},
		{
			name:   "cross wire_api gemini drops redacted_thinking without leaking ciphertext",
			target: gemini,
			input: []model.Message{
				testkit.AssistantMsg(claude, model.StopReasonStop,
					testkit.RedactedThinkingBlock("EmwK_secret_ciphertext"),
					testkit.TextBlock("safe reply"),
				),
			},
			want: []model.Message{
				testkit.AssistantMsg(claude, model.StopReasonStop,
					testkit.TextBlock("safe reply"),
				),
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			want := tc.want
			if tc.wantUnchanged {
				want = model.CloneMessages(tc.input)
			}
			got := assertPureTransform(t, tc.input, tc.target)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("TransformMessages mismatch:\n got: %#v\nwant: %#v", got, want)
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
	srcSpec := testkit.Spec("openai", model.WireAPIOpenAIResponses, "gpt-5")
	openaiComp := testkit.Spec("openai", model.WireAPIOpenAICompletions, "gpt-4.1")

	t.Run("protocol length limits and character sanitization", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name        string
			wireAPI     model.WireAPI
			rawID       string
			maxLen      int
			expectExact string
		}{
			{"valid short ID on openai-completions", model.WireAPIOpenAICompletions, "toolu_01ABC_xyz-9", 40, "toolu_01ABC_xyz-9"},
			{"40-char valid ID on openai-completions", model.WireAPIOpenAICompletions, id40, 40, id40},
			{"50-char ID shortened to <=40 on openai-completions", model.WireAPIOpenAICompletions, id50, 40, ""},
			{"50-char valid ID preserved on anthropic-messages", model.WireAPIAnthropicMessages, id50, 64, id50},
			{"64-char valid ID preserved on openai-responses", model.WireAPIOpenAIResponses, id64, 64, id64},
			{"70-char ID shortened to <=64 on google-gemini", model.WireAPIGoogleGemini, id70, 64, ""},
			{"pipe ID sanitized for anthropic-messages", model.WireAPIAnthropicMessages, "call_abc123|fc_xyz789", 64, "call_abc123_fc_xyz789"},
			{"unicode and punctuation sanitized", model.WireAPIOpenAICompletions, "工具 call:1/2.3", 40, "___call_1_2_3"},
			{"unknown wire_api falls back to 64 limit", model.WireAPI("custom-wire"), id50, 64, id50},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				msgs := []model.Message{
					testkit.AssistantMsg(srcSpec, model.StopReasonToolUse, testkit.ToolUseBlock(tc.rawID, "read", `{"path":"ir.go"}`)),
					testkit.ToolResultMsg(testkit.ToolResultBlock(tc.rawID, "read", "package model")),
				}
				target := testkit.Spec("target", tc.wireAPI, "m1")

				got := assertPureTransform(t, msgs, target)
				if len(got) != 2 {
					t.Fatalf("len(got) = %d, want 2", len(got))
				}
				useID, resID := got[0].Content[0].ToolUseID, got[1].Content[0].ToolUseID
				if !isValidProtocolID(useID, tc.maxLen) || resID != useID {
					t.Fatalf("normalized pair (%q, %q) invalid for maxLen=%d", useID, resID, tc.maxLen)
				}
				if tc.expectExact != "" && useID != tc.expectExact {
					t.Fatalf("normalized id = %q, want %q", useID, tc.expectExact)
				}
			})
		}
	})

	t.Run("long shared-prefix IDs and sanitizing collisions stay distinct and paired 1:1", func(t *testing.T) {
		t.Parallel()
		shared := "call_" + strings.Repeat("x", 40)
		longA, longB := shared+"_first", shared+"_second"

		msgs := []model.Message{
			testkit.AssistantMsg(srcSpec, model.StopReasonToolUse,
				testkit.ToolUseBlock(longA, "read", ""),
				testkit.ToolUseBlock(longB, "read", ""),
				testkit.ToolUseBlock("call/1", "bash", ""),
				testkit.ToolUseBlock("call:1", "bash", ""),
				testkit.ToolUseBlock("call_1", "bash", ""),
				testkit.ToolUseBlock("", "read", ""),
			),
			testkit.ToolResultMsg(
				testkit.ToolResultBlock(longB, "", "res-longB"),
				testkit.ToolResultBlock("call:1", "", "res-colon"),
			),
			testkit.ToolResultMsg(
				testkit.ToolResultBlock(longA, "", "res-longA"),
				testkit.ToolResultBlock("call/1", "", "res-slash"),
				testkit.ToolResultBlock("call_1", "", "res-underscore"),
				testkit.ToolResultBlock("", "", "res-empty"),
			),
		}

		got := assertPureTransform(t, msgs, openaiComp)
		if len(got) != 3 || len(got[0].Content) != 6 {
			t.Fatalf("unexpected shape: len(got)=%d, uses=%d", len(got), len(got[0].Content))
		}

		seen := make(map[string]int, 6)
		for i, b := range got[0].Content {
			if !isValidProtocolID(b.ToolUseID, 40) {
				t.Fatalf("use[%d].ToolUseID = %q invalid", i, b.ToolUseID)
			}
			if prev, dup := seen[b.ToolUseID]; dup {
				t.Fatalf("collision between use[%d] and use[%d]: %q", prev, i, b.ToolUseID)
			}
			seen[b.ToolUseID] = i
		}

		resByID := make(map[string]model.ContentBlock, 6)
		for _, m := range got[1:] {
			for _, b := range m.Content {
				resByID[b.ToolUseID] = b
			}
		}
		wantPairs := []struct{ out, name string }{
			{"res-longA", "read"}, {"res-longB", "read"}, {"res-slash", "bash"},
			{"res-colon", "bash"}, {"res-underscore", "bash"}, {"res-empty", "read"},
		}
		for i, w := range wantPairs {
			gotRes := resByID[got[0].Content[i].ToolUseID]
			if gotRes.ToolOutput != w.out || gotRes.ToolName != w.name {
				t.Fatalf("use[%d] mapped to (%q, name=%q), want (%q, name=%q)", i, gotRes.ToolOutput, gotRes.ToolName, w.out, w.name)
			}
		}
	})

	t.Run("reused ID across turns disambiguates within maxLen and keeps pairing", func(t *testing.T) {
		t.Parallel()
		msgs := []model.Message{
			testkit.AssistantMsg(model.ModelSpec{}, model.StopReasonToolUse, testkit.ToolUseBlock(id40, "read", "")),
			testkit.ToolResultMsg(testkit.ToolResultBlock(id40, "read", "turn1")),
			testkit.AssistantMsg(model.ModelSpec{}, model.StopReasonToolUse, testkit.ToolUseBlock(id40, "read", "")),
			testkit.ToolResultMsg(testkit.ToolResultBlock(id40, "read", "turn2")),
		}

		got := assertPureTransform(t, msgs, openaiComp)
		t1Use, t1Res := got[0].Content[0].ToolUseID, got[1].Content[0].ToolUseID
		t2Use, t2Res := got[2].Content[0].ToolUseID, got[3].Content[0].ToolUseID
		if t1Use != id40 || t1Res != id40 || t2Use == t1Use || !isValidProtocolID(t2Use, 40) || t2Res != t2Use {
			t.Fatalf("unexpected cross-turn IDs: t1=(%q,%q) t2=(%q,%q)", t1Use, t1Res, t2Use, t2Res)
		}
	})

	t.Run("standalone unmatched tool_result normalizes consistently", func(t *testing.T) {
		t.Parallel()
		msgs := []model.Message{
			testkit.ToolResultMsg(
				testkit.ToolResultBlock("orphan|id:1", "", "first"),
				testkit.ToolResultBlock("orphan|id:1", "", "dup"),
			),
		}
		got := assertPureTransform(t, msgs, testkit.Spec("anthropic", model.WireAPIAnthropicMessages, "claude-sonnet-4-5"))
		if len(got) != 1 || got[0].Content[0].ToolUseID != "orphan_id_1" || got[0].Content[1].ToolUseID != "orphan_id_1" {
			t.Fatalf("unexpected standalone normalized result: %#v", got)
		}
	})
}

func TestTransformMessagesSkipAbortedErrorAndOrphans(t *testing.T) {
	t.Parallel()

	claude := testkit.Spec("anthropic", model.WireAPIAnthropicMessages, "claude-sonnet-4-5")
	openaiComp := testkit.Spec("openai", model.WireAPIOpenAICompletions, "gpt-4.1")

	cases := []struct {
		name   string
		target model.ModelSpec
		input  []model.Message
		want   []model.Message
	}{
		{
			name:   "skips aborted/error turns and their dangling results (including empty IDs) while preserving length turns",
			target: claude,
			input: []model.Message{
				testkit.UserText("step 1"),
				testkit.AssistantMsg(claude, model.StopReasonAborted,
					testkit.ThinkingBlock("half thought", "sig_aborted"),
					testkit.ToolUseBlock("t_aborted", "bash", ""),
				),
				testkit.UserText("step 2"),
				testkit.AssistantMsg(claude, model.StopReasonError,
					testkit.ToolUseBlock("t_err", "read", ""),
					testkit.ToolUseBlock("", "bash", ""),
				),
				testkit.ToolResultMsg(
					testkit.ToolResultBlock("t_err", "", "stale"),
					testkit.ToolResultBlock("", "", "stale-empty"),
				),
				testkit.UserText("step 3"),
				testkit.AssistantMsg(claude, model.StopReasonLength, testkit.TextBlock("truncated response")),
			},
			want: []model.Message{
				testkit.UserText("step 1"),
				testkit.UserText("step 2"),
				testkit.UserText("step 3"),
				testkit.AssistantMsg(claude, model.StopReasonLength, testkit.TextBlock("truncated response")),
			},
		},
		{
			name:   "interleaved error turn and dropped redacted turn preserve valid pairing and still block stale result",
			target: openaiComp,
			input: []model.Message{
				testkit.AssistantMsg(model.ModelSpec{}, model.StopReasonToolUse, testkit.ToolUseBlock("t_valid", "read", "")),
				testkit.AssistantMsg(model.ModelSpec{}, model.StopReasonError, testkit.ToolUseBlock("t_bad", "bash", "")),
				testkit.AssistantMsg(claude, model.StopReasonStop, testkit.ThinkingBlock("", "redacted_dropped")),
				testkit.ToolResultMsg(
					testkit.ToolResultBlock("t_bad", "", "ignore"),
					testkit.ToolResultBlock("t_valid", "", "ok"),
				),
			},
			want: []model.Message{
				testkit.AssistantMsg(model.ModelSpec{}, model.StopReasonToolUse, testkit.ToolUseBlock("t_valid", "read", "")),
				testkit.ToolResultMsg(testkit.ToolResultBlock("t_valid", "read", "ok")),
			},
		},
		{
			name:   "orphan tool_use before user receives normalized synthetic error tool_result",
			target: openaiComp,
			input: []model.Message{
				testkit.UserText("inspect"),
				testkit.AssistantMsg(claude, model.StopReasonToolUse,
					testkit.ToolUseBlock("call|orphan/1", "read", `{"path":"a.go"}`),
					testkit.ToolUseBlock("call|orphan/2", "bash", `{"cmd":"ls"}`),
				),
				testkit.UserText("stop"),
			},
			want: []model.Message{
				testkit.UserText("inspect"),
				testkit.AssistantMsg(claude, model.StopReasonToolUse,
					testkit.ToolUseBlock("call_orphan_1", "read", `{"path":"a.go"}`),
					testkit.ToolUseBlock("call_orphan_2", "bash", `{"cmd":"ls"}`),
				),
				testkit.ToolResultMsg(
					testkit.ToolErrorBlock("call_orphan_1", "read", "No result provided"),
					testkit.ToolErrorBlock("call_orphan_2", "bash", "No result provided"),
				),
				testkit.UserText("stop"),
			},
		},
		{
			name:   "partial orphan merges synthetic error block into trailing tool_result message",
			target: openaiComp,
			input: []model.Message{
				testkit.AssistantMsg(model.ModelSpec{}, model.StopReasonToolUse,
					testkit.ToolUseBlock("t|1", "read", ""),
					testkit.ToolUseBlock("t|2", "bash", ""),
				),
				testkit.ToolResultMsg(testkit.ToolResultBlock("t|1", "read", "file ok")),
				testkit.AssistantMsg(model.ModelSpec{}, model.StopReasonStop, testkit.TextBlock("continuing")),
			},
			want: []model.Message{
				testkit.AssistantMsg(model.ModelSpec{}, model.StopReasonToolUse,
					testkit.ToolUseBlock("t_1", "read", ""),
					testkit.ToolUseBlock("t_2", "bash", ""),
				),
				testkit.ToolResultMsg(
					testkit.ToolResultBlock("t_1", "read", "file ok"),
					testkit.ToolErrorBlock("t_2", "bash", "No result provided"),
				),
				testkit.AssistantMsg(model.ModelSpec{}, model.StopReasonStop, testkit.TextBlock("continuing")),
			},
		},
		{
			name:   "dangling orphan at end of history is closed with synthetic error tool_result",
			target: openaiComp,
			input: []model.Message{
				testkit.AssistantMsg(model.ModelSpec{}, model.StopReasonLength, testkit.ToolUseBlock("tail|call", "edit", "")),
			},
			want: []model.Message{
				testkit.AssistantMsg(model.ModelSpec{}, model.StopReasonLength, testkit.ToolUseBlock("tail_call", "edit", "")),
				testkit.ToolResultMsg(testkit.ToolErrorBlock("tail_call", "edit", "No result provided")),
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := assertPureTransform(t, tc.input, tc.target)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("TransformMessages mismatch:\n got: %#v\nwant: %#v", got, tc.want)
			}
		})
	}
}

func TestTransformMessagesAliasIsolationAndConcurrency(t *testing.T) {
	t.Parallel()

	origInput := json.RawMessage(`{"path":"pkg/core/model/transform.go"}`)
	origMedia := []byte{0x89, 0x50, 0x4e, 0x47}
	origUsage := &model.Usage{UncachedInputTokens: 200, CacheReadTokens: 1000, OutputTokens: 80, ReasoningTokens: 40, HasCacheBreakdown: true}
	longID := "call_long_" + strings.Repeat("z", 45) + "|fc_1"

	claude := testkit.Spec("anthropic", model.WireAPIAnthropicMessages, "claude-sonnet-4-5")
	asst := testkit.AssistantMsg(claude, model.StopReasonToolUse,
		testkit.ThinkingBlock("deep plan", "sig_orig_1"),
		testkit.WithSignatures(model.ContentBlock{Type: model.BlockTypeToolUse, ToolUseID: longID, ToolName: "read", ToolInput: origInput}, "", "gem_ts"),
	)
	asst.Usage = origUsage

	origMsgs := []model.Message{
		testkit.UserMsg(testkit.TextBlock("inspect"), testkit.MediaBlock("image/png", "https://example.invalid/a.png", origMedia)),
		asst,
		testkit.ToolResultMsg(testkit.ToolResultBlock(longID, "read", "file content")),
	}
	beforeJSON, err := json.Marshal(origMsgs)
	if err != nil {
		t.Fatalf("json.Marshal(origMsgs) error: %v", err)
	}

	// Concurrent pure execution across all 4 wire APIs against shared input.
	targets := []model.ModelSpec{
		testkit.Spec("openai", model.WireAPIOpenAICompletions, "gpt-4.1"),
		claude,
		testkit.Spec("google", model.WireAPIGoogleGemini, "gemini-2.5-pro"),
		testkit.Spec("openai", model.WireAPIOpenAIResponses, "gpt-5"),
	}
	var wg sync.WaitGroup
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

	// Mutating every nested slice, buffer, and pointer in the transformed output must not leak back.
	out := assertPureTransform(t, origMsgs, targets[0])
	out[0].Content[1].Media.MIME = "image/jpeg"
	out[0].Content[1].Media.Data[0] = 0x00
	out[1].Content[1].ToolInput[2] = 'X'
	out[1].Usage.OutputTokens = 99999
	out[1].Content = append(out[1].Content, testkit.TextBlock("extra"))

	afterJSON, err := json.Marshal(origMsgs)
	if err != nil {
		t.Fatalf("json.Marshal(origMsgs after) error: %v", err)
	}
	if string(afterJSON) != string(beforeJSON) {
		t.Fatalf("origMsgs mutated via output aliases:\nbefore: %s\n after: %s", beforeJSON, afterJSON)
	}
	if string(origInput) != `{"path":"pkg/core/model/transform.go"}` || !reflect.DeepEqual(origMedia, []byte{0x89, 0x50, 0x4e, 0x47}) || origUsage.OutputTokens != 80 {
		t.Fatalf("original backing buffers/usage mutated")
	}
}

func TestModelSpecSupportsImageInput(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		inputs []string
		want   bool
	}{
		{name: "nil inputs defaults true for stub compatibility", inputs: nil, want: true},
		{name: "empty inputs defaults true for stub compatibility", inputs: []string{}, want: true},
		{name: "text only returns false", inputs: []string{"text"}, want: false},
		{name: "text and image returns true", inputs: []string{"text", "image"}, want: true},
		{name: "case insensitive image returns true", inputs: []string{"text", " IMAGE "}, want: true},
		{name: "audio only returns false", inputs: []string{"text", "audio"}, want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			spec := model.ModelSpec{Inputs: tc.inputs}
			if got := spec.SupportsImageInput(); got != tc.want {
				t.Fatalf("SupportsImageInput(%v) = %v, want %v", tc.inputs, got, tc.want)
			}
		})
	}
}

func TestTransformMessagesHistoryMediaDowngrade(t *testing.T) {
	t.Parallel()

	vision := testkit.Spec("anthropic", model.WireAPIAnthropicMessages, "claude-sonnet-4-5")
	vision.Inputs = []string{"text", "image"}

	textOnly := testkit.Spec("deepseek", model.WireAPIOpenAICompletions, "deepseek-chat")
	textOnly.Inputs = []string{"text"}

	stub := testkit.Spec("stub", model.WireAPIOpenAICompletions, "stub-model")

	orig := []model.Message{
		testkit.UserMsg(
			testkit.TextBlock("compare these"),
			testkit.MediaBlock("image/png", "eri-attachment://aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", nil),
		),
		testkit.UserMsg(
			testkit.MediaBlock("image/jpeg", "eri-attachment://bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", nil),
		),
		testkit.AssistantMsg(vision, model.StopReasonToolUse,
			testkit.ToolUseBlock("call_1", "capture", `{}`),
		),
		testkit.ToolResultMsg(
			testkit.ToolResultBlock("call_1", "capture", "screenshot taken"),
			testkit.MediaBlock("image/webp", "eri-attachment://cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc", nil),
		),
	}

	t.Run("text-only model downgrades user and tool_result media without mutating source", func(t *testing.T) {
		got := assertPureTransform(t, orig, textOnly)
		if len(got) != 4 {
			t.Fatalf("len(got) = %d, want 4", len(got))
		}
		if got[0].Content[0].Text != "compare these" ||
			got[0].Content[1].Type != model.BlockTypeText ||
			got[0].Content[1].Text != model.OmittedHistoryImagePlaceholder ||
			got[0].Content[1].Media != nil {
			t.Fatalf("user mixed blocks = %#v", got[0].Content)
		}
		if len(got[1].Content) != 1 ||
			got[1].Content[0].Type != model.BlockTypeText ||
			got[1].Content[0].Text != model.OmittedHistoryImagePlaceholder {
			t.Fatalf("pure-image user blocks = %#v", got[1].Content)
		}
		if len(got[3].Content) != 2 ||
			got[3].Content[0].Type != model.BlockTypeToolResult ||
			got[3].Content[1].Type != model.BlockTypeText ||
			got[3].Content[1].Text != model.OmittedHistoryImagePlaceholder {
			t.Fatalf("tool_result blocks = %#v", got[3].Content)
		}
	})

	t.Run("switching back to multimodal or empty-inputs stub preserves original media", func(t *testing.T) {
		for _, target := range []model.ModelSpec{vision, stub} {
			got := assertPureTransform(t, orig, target)
			if got[0].Content[1].Type != model.BlockTypeMedia || got[0].Content[1].Media == nil || got[0].Content[1].Media.MIME != "image/png" {
				t.Fatalf("target=%s user media = %#v", target.Model, got[0].Content[1])
			}
			if got[3].Content[1].Type != model.BlockTypeMedia || got[3].Content[1].Media == nil || got[3].Content[1].Media.MIME != "image/webp" {
				t.Fatalf("target=%s tool media = %#v", target.Model, got[3].Content[1])
			}
		}
	})
}
