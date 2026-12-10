package model_test

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/wax0629/eri/internal/testkit"
	"github.com/wax0629/eri/pkg/core/model"
)

func assertEnumValidity[E ~string](t *testing.T, name string, valid []E, invalid []E, isValid func(E) bool) {
	t.Helper()
	t.Run(name, func(t *testing.T) {
		t.Parallel()
		for _, v := range valid {
			if !isValid(v) {
				t.Errorf("%s(%q).IsValid() = false, want true", name, v)
			}
		}
		for _, v := range invalid {
			if isValid(v) {
				t.Errorf("%s(%q).IsValid() = true, want false", name, v)
			}
		}
	})
}

func TestEnumIsValid(t *testing.T) {
	t.Parallel()

	assertEnumValidity(t, "Role",
		[]model.Role{model.RoleUser, model.RoleAssistant, model.RoleToolResult},
		[]model.Role{"", "system", "USER", "tool"},
		model.Role.IsValid,
	)
	assertEnumValidity(t, "BlockType",
		[]model.BlockType{model.BlockTypeText, model.BlockTypeThinking, model.BlockTypeRedactedThinking, model.BlockTypeToolUse, model.BlockTypeToolResult, model.BlockTypeMedia},
		[]model.BlockType{"", "image", "TEXT"},
		model.BlockType.IsValid,
	)
	assertEnumValidity(t, "StopReason",
		[]model.StopReason{model.StopReasonStop, model.StopReasonToolUse, model.StopReasonLength, model.StopReasonAborted, model.StopReasonError},
		[]model.StopReason{"", "tool_use", "done", "STOP"},
		model.StopReason.IsValid,
	)
	assertEnumValidity(t, "WireAPI",
		[]model.WireAPI{model.WireAPIOpenAICompletions, model.WireAPIAnthropicMessages, model.WireAPIGoogleGemini, model.WireAPIOpenAIResponses},
		[]model.WireAPI{"", "openai", "gemini"},
		model.WireAPI.IsValid,
	)
	assertEnumValidity(t, "PricingSource",
		[]model.PricingSource{model.PricingSourceConfigured, model.PricingSourceEstimated},
		[]model.PricingSource{"", "unknown", "CONFIGURED"},
		model.PricingSource.IsValid,
	)
	assertEnumValidity(t, "ThinkingLevel",
		[]model.ThinkingLevel{
			model.ThinkingLevelOff, model.ThinkingLevelLow, model.ThinkingLevelMedium,
			model.ThinkingLevelHigh, model.ThinkingLevelXHigh, model.ThinkingLevelMax, model.ThinkingLevelUltra,
		},
		[]model.ThinkingLevel{"", "minimal", "extra_high", "HIGH"},
		model.ThinkingLevel.IsValid,
	)
	assertEnumValidity(t, "ThinkingMapSource",
		[]model.ThinkingMapSource{model.ThinkingMapSourceAuto, model.ThinkingMapSourceUser},
		[]model.ThinkingMapSource{"", "request-probe", "USER"},
		model.ThinkingMapSource.IsValid,
	)
	assertEnumValidity(t, "AuthType",
		[]model.AuthType{model.AuthTypeAPIKey, model.AuthTypeBearer},
		[]model.AuthType{"", "oauth", "API_KEY"},
		model.AuthType.IsValid,
	)
	assertEnumValidity(t, "StreamEventType",
		[]model.StreamEventType{
			model.StreamEventTextDelta, model.StreamEventThinkingDelta, model.StreamEventThinkingSignature,
			model.StreamEventRedactedThinking,
			model.StreamEventToolUseStart, model.StreamEventToolUseDelta, model.StreamEventToolUseEnd,
			model.StreamEventUsage, model.StreamEventDone, model.StreamEventError,
		},
		[]model.StreamEventType{"", "tool_call", "DONE"},
		model.StreamEventType.IsValid,
	)
}

func TestJSONRoundtrip(t *testing.T) {
	t.Parallel()

	claudeSpec := testkit.Spec("anthropic", model.WireAPIAnthropicMessages, "claude-sonnet-4-5")

	t.Run("ContentBlock", func(t *testing.T) {
		t.Parallel()
		blocks := []model.ContentBlock{
			testkit.TextBlock("hello eri"),
			testkit.ThinkingBlock("step 1: check invariants", "sig_anthropic_abc"),
			testkit.RedactedThinkingBlock("EmwK_opaque_redacted_abc"),
			testkit.WithSignatures(testkit.ToolUseBlock("call_001", "read", `{"path":"pkg/core/model/ir.go"}`), "", "gemini_sig_xyz"),
			testkit.ToolErrorBlock("call_001", "read", "file not found"),
			testkit.MediaBlock("image/png", "https://example.invalid/chart.png", []byte{0x89, 0x50, 0x4e, 0x47}),
		}
		for _, b := range blocks {
			testkit.AssertJSONRoundtrip(t, b)
		}
	})

	t.Run("Usage and Message", func(t *testing.T) {
		t.Parallel()
		withCache := model.Usage{
			UncachedInputTokens: 2000,
			CacheReadTokens:     80000,
			CacheWriteTokens:    10000,
			OutputTokens:        1000,
			ReasoningTokens:     2000,
			HasCacheBreakdown:   true,
		}
		testkit.AssertJSONRoundtrip(t, withCache)
		testkit.AssertJSONRoundtrip(t, model.Usage{UncachedInputTokens: 10000})

		asstWithUsage := testkit.AssistantMsg(claudeSpec, model.StopReasonToolUse,
			testkit.ThinkingBlock("thinking...", "sig1"),
			testkit.RedactedThinkingBlock("EmwK_opaque_msg"),
			testkit.ToolUseBlock("t1", "bash", `{"cmd":"go test ./..."}`),
		)
		asstWithUsage.ThinkingLevel = model.ThinkingLevelMedium
		asstWithUsage.Usage = &withCache

		asstErr := testkit.AssistantMsg(testkit.Spec("openai", model.WireAPIOpenAICompletions, "gpt-4.1"), model.StopReasonError)
		asstErr.Content = []model.ContentBlock{}
		asstErr.ErrorMessage = "upstream 502 bad gateway"

		for _, m := range []model.Message{
			testkit.UserText("inspect repo"),
			asstWithUsage,
			asstErr,
			testkit.ToolResultMsg(testkit.ToolResultBlock("t1", "bash", "PASS")),
		} {
			testkit.AssertJSONRoundtrip(t, m)
		}
	})

	t.Run("StreamEvent", func(t *testing.T) {
		t.Parallel()
		events := []model.StreamEvent{
			{Type: model.StreamEventTextDelta, Delta: "hello "},
			{Type: model.StreamEventThinkingDelta, Delta: "analyzing"},
			{Type: model.StreamEventThinkingSignature, Signature: "sig_v1"},
			{Type: model.StreamEventRedactedThinking, RedactedData: "EmwK_opaque_ev"},
			{Type: model.StreamEventToolUseStart, ToolUseID: "call_1", ToolName: "read", ThoughtSignature: "gem_sig"},
			{Type: model.StreamEventToolUseDelta, ToolUseID: "call_1", Delta: `{"path":`},
			{Type: model.StreamEventToolUseEnd, ToolUseID: "call_1", ToolName: "read", ToolInput: json.RawMessage(`{"path":"go.mod"}`)},
			{Type: model.StreamEventUsage, Usage: &model.Usage{UncachedInputTokens: 100, OutputTokens: 25}},
			{Type: model.StreamEventDone, StopReason: model.StopReasonStop, Usage: &model.Usage{UncachedInputTokens: 100, CacheReadTokens: 500, OutputTokens: 40, HasCacheBreakdown: true}},
			{Type: model.StreamEventError, Error: "stream aborted unexpectedly"},
		}
		for _, ev := range events {
			testkit.AssertJSONRoundtrip(t, ev)
		}
	})

	t.Run("GenerateRequest", func(t *testing.T) {
		t.Parallel()
		fullSpec := claudeSpec
		fullSpec.BaseURL = "https://api.anthropic.com"
		fullSpec.DisplayName = "Claude Sonnet 4.5"
		fullSpec.ContextWindow = 200000
		fullSpec.MaxOutput = 16384
		fullSpec.SupportsTools = true
		fullSpec.Inputs = []string{"text", "image"}
		fullSpec.Reasoning = true
		fullSpec.DefaultThinking = model.ThinkingLevelMedium
		fullSpec.ThinkingLevelMap = map[model.ThinkingLevel]*string{
			model.ThinkingLevelOff:   testkit.Ptr("none"),
			model.ThinkingLevelLow:   testkit.Ptr("low"),
			model.ThinkingLevelHigh:  testkit.Ptr("high"),
			model.ThinkingLevelXHigh: testkit.Ptr("extra_high"),
			model.ThinkingLevelMax:   testkit.Ptr("max"),
			model.ThinkingLevelUltra: nil,
		}
		fullSpec.ThinkingMapSource = model.ThinkingMapSourceUser
		fullSpec.Pricing = &model.Pricing{
			Source:             model.PricingSourceConfigured,
			InputUncachedPer1M: testkit.Ptr(3.0),
			CacheReadPer1M:     testkit.Ptr(0.30),
			CacheWritePer1M:    testkit.Ptr(3.75),
			OutputPer1M:        testkit.Ptr(15.0),
		}
		fullSpec.Compat = &model.CompatConfig{
			SupportsStore:            testkit.Ptr(false),
			SupportsDeveloperRole:    testkit.Ptr(true),
			SupportsUsageInStreaming: testkit.Ptr(true),
			SupportsReasoningEffort:  testkit.Ptr(false),
			MaxTokensField:           "max_completion_tokens",
			ReasoningEffortField:     "reasoning_effort",
			ThinkingFormat:           "anthropic",
			Headers:                  map[string]string{"X-Relay": "v1"},
		}

		testkit.AssertJSONRoundtrip(t, model.GenerateRequest{
			Model:    fullSpec,
			System:   "You are Eri.",
			Messages: []model.Message{testkit.UserText("hello")},
			Tools: []model.ToolDefinition{{
				Name:        "read",
				Description: "Read file contents",
				Parameters:  json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`),
			}},
			ThinkingLevel: model.ThinkingLevelLow,
			MaxTokens:     4096,
			Temperature:   testkit.Ptr(0.0),
			StopSequences: []string{"</done>"},
			Metadata:      map[string]string{"purpose": "main", "run_id": "run_1"},
		})

		testkit.AssertJSONRoundtrip(t, model.GenerateRequest{
			Model:    testkit.Spec("openai", model.WireAPIOpenAICompletions, "gpt-4.1"),
			Messages: []model.Message{},
		})
	})
}

func TestCloneDeepImmutability(t *testing.T) {
	t.Parallel()

	// Nil receivers and nil/empty slices must preserve nil vs empty semantics.
	if model.CloneMessages(nil) != nil {
		t.Fatal("CloneMessages(nil) != nil")
	}
	if empty := model.CloneMessages([]model.Message{}); empty == nil || len(empty) != 0 {
		t.Fatalf("CloneMessages(empty) = %#v, want non-nil empty slice", empty)
	}
	if (*model.Usage)(nil).Clone() != nil || (*model.Media)(nil).Clone() != nil ||
		(*model.Pricing)(nil).Clone() != nil || (*model.CompatConfig)(nil).Clone() != nil ||
		(*model.GenerateRequest)(nil).Clone() != nil {
		t.Fatal("expected nil receiver Clone() calls to return nil")
	}
	if (model.Message{Role: model.RoleUser}).Clone().Content != nil {
		t.Fatal("Message.Clone() did not preserve nil Content slice")
	}

	// Minimal GenerateRequest preserves all nil collections/maps.
	minReq := &model.GenerateRequest{
		Model: model.ModelSpec{
			Provider: "openai",
			Model:    "gpt-4.1",
			WireAPI:  model.WireAPIOpenAICompletions,
			Compat:   &model.CompatConfig{},
		},
	}
	minClone := minReq.Clone()
	if minClone.Messages != nil || minClone.Tools != nil || minClone.StopSequences != nil ||
		minClone.Metadata != nil || minClone.Model.Inputs != nil ||
		minClone.Model.ThinkingLevelMap != nil || minClone.Model.Compat.Headers != nil {
		t.Fatalf("GenerateRequest.Clone() did not preserve nil collections: %#v", minClone)
	}

	// Deep mutation of cloned GenerateRequest, Messages, and StreamEvent must never affect originals.
	origInput := json.RawMessage(`{"path":"main.go"}`)
	origMedia := []byte{1, 2, 3, 4}
	asst := testkit.AssistantMsg(
		testkit.Spec("anthropic", model.WireAPIAnthropicMessages, "claude-sonnet-4-5"),
		model.StopReasonToolUse,
		testkit.ThinkingBlock("plan", "sig_orig"),
		testkit.WithSignatures(model.ContentBlock{
			Type:      model.BlockTypeToolUse,
			ToolUseID: "id_1",
			ToolName:  "read",
			ToolInput: origInput,
		}, "", "thought_1"),
		testkit.MediaBlock("image/png", "https://example.invalid/a.png", origMedia),
		model.ContentBlock{Type: model.BlockTypeMedia, Media: &model.Media{MIME: "image/gif"}},
		testkit.RedactedThinkingBlock("EmwK_opaque_orig"),
	)
	asst.Usage = &model.Usage{UncachedInputTokens: 100, OutputTokens: 50, HasCacheBreakdown: true}

	req := &model.GenerateRequest{
		Model: model.ModelSpec{
			Provider:  "openai",
			Model:     "gpt-5.6-sol",
			WireAPI:   model.WireAPIOpenAIResponses,
			Inputs:    []string{"text", "image"},
			Reasoning: true,
			ThinkingLevelMap: map[model.ThinkingLevel]*string{
				model.ThinkingLevelOff:   testkit.Ptr("none"),
				model.ThinkingLevelXHigh: testkit.Ptr("extra_high"),
				model.ThinkingLevelUltra: nil,
			},
			ThinkingMapSource: model.ThinkingMapSourceAuto,
			Pricing: &model.Pricing{
				Source:             model.PricingSourceEstimated,
				InputUncachedPer1M: testkit.Ptr(2.5),
				OutputPer1M:        testkit.Ptr(10.0),
			},
			Compat: &model.CompatConfig{
				SupportsStore: testkit.Ptr(true),
				Headers:       map[string]string{"X-Test": "1"},
			},
		},
		Messages:      []model.Message{asst},
		Tools:         []model.ToolDefinition{{Name: "read", Parameters: json.RawMessage(`{"type":"object"}`)}},
		Temperature:   testkit.Ptr(0.2),
		StopSequences: []string{"STOP"},
		Metadata:      map[string]string{"purpose": "main"},
	}

	beforeJSON, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("json.Marshal(req) error: %v", err)
	}

	cp := req.Clone()
	if !reflect.DeepEqual(cp, req) {
		t.Fatalf("GenerateRequest.Clone() mismatch:\n got: %#v\nwant: %#v", cp, req)
	}

	// Mutate every nested slice, map, pointer, and byte buffer in cp.
	cp.Model.Inputs[0] = "audio"
	*cp.Model.ThinkingLevelMap[model.ThinkingLevelXHigh] = "tampered"
	cp.Model.ThinkingLevelMap[model.ThinkingLevelUltra] = testkit.Ptr("ultra")
	*cp.Model.Pricing.InputUncachedPer1M = 999.0
	*cp.Model.Compat.SupportsStore = false
	cp.Model.Compat.Headers["X-Test"] = "2"
	cp.Messages[0].Provider = "tampered"
	cp.Messages[0].Content[0].Text = "tampered"
	cp.Messages[0].Content[1].ToolInput[2] = 'X'
	cp.Messages[0].Content[2].Media.MIME = "image/jpeg"
	cp.Messages[0].Content[2].Media.Data[0] = 0xff
	cp.Messages[0].Content[4].RedactedData = "tampered"
	cp.Messages[0].Usage.OutputTokens = 9999
	cp.Messages[0].Content = append(cp.Messages[0].Content, testkit.TextBlock("extra"))
	cp.Tools[0].Parameters[0] = '['
	*cp.Temperature = 0.9
	cp.StopSequences[0] = "MUTATED"
	cp.Metadata["purpose"] = "compaction"

	afterJSON, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("json.Marshal(req) after clone mutation error: %v", err)
	}
	if string(afterJSON) != string(beforeJSON) {
		t.Fatalf("original GenerateRequest mutated through clone:\nbefore: %s\n after: %s", beforeJSON, afterJSON)
	}
	if string(origInput) != `{"path":"main.go"}` || !reflect.DeepEqual(origMedia, []byte{1, 2, 3, 4}) {
		t.Fatalf("original backing byte slices mutated: input=%q media=%v", string(origInput), origMedia)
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

	origRedactedBlock := testkit.RedactedThinkingBlock("EmwK_opaque_block")
	clonedRedactedBlock := origRedactedBlock.Clone()
	clonedRedactedBlock.RedactedData = "tampered"
	if origRedactedBlock.RedactedData != "EmwK_opaque_block" {
		t.Fatalf("original redacted ContentBlock mutated: %#v", origRedactedBlock)
	}

	origRedactedEv := model.StreamEvent{Type: model.StreamEventRedactedThinking, RedactedData: "EmwK_opaque_ev"}
	clonedRedactedEv := origRedactedEv.Clone()
	clonedRedactedEv.RedactedData = "tampered"
	if origRedactedEv.RedactedData != "EmwK_opaque_ev" {
		t.Fatalf("original redacted StreamEvent mutated: %#v", origRedactedEv)
	}
}
