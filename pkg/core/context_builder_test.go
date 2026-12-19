package core_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wax0629/eri/internal/testkit"
	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
)

type cbHookFunc func(context.Context, core.ContextHookInput) (core.ContextContribution, error)

func (f cbHookFunc) BuildContext(ctx context.Context, in core.ContextHookInput) (core.ContextContribution, error) {
	return f(ctx, in)
}

func staticCBHook(c core.ContextContribution) core.ContextHook {
	return cbHookFunc(func(context.Context, core.ContextHookInput) (core.ContextContribution, error) { return c, nil })
}

type cbTypedNilHook struct{}

func (*cbTypedNilHook) BuildContext(context.Context, core.ContextHookInput) (core.ContextContribution, error) {
	return core.ContextContribution{}, errors.New("typed-nil hook must not be called")
}

type cbTool struct {
	name, desc, schema string
	sideEffect         core.SideEffect
}

func (c cbTool) Name() string                                            { return c.name }
func (c cbTool) Description() string                                     { return c.desc }
func (c cbTool) Schema() json.RawMessage                                 { return json.RawMessage(c.schema) }
func (c cbTool) SideEffect() core.SideEffect                             { return c.sideEffect }
func (c cbTool) Execute(context.Context, core.Call) (core.Result, error) { return core.Result{}, nil }

func openCBStore(t *testing.T) (*store.Store, store.Session, store.Run) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()
	sess, err := st.CreateSession(ctx, store.Session{Title: "CB Test", Metadata: json.RawMessage(`{"origin":"test"}`)})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	run, err := st.CreateRun(ctx, store.Run{
		SessionID: sess.ID, ToolProfile: string(core.ToolProfileFull),
		Status: store.RunStatusRunning, Metadata: json.RawMessage(`{"trace":"t1"}`),
	})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	return st, sess, run
}

func newCBToolRegistry(t *testing.T, tools ...core.Tool) *core.Registry {
	t.Helper()
	reg := core.NewRegistry()
	if err := reg.Register(tools...); err != nil {
		t.Fatalf("Registry.Register: %v", err)
	}
	return reg
}

func mustNewContextBuilder(t *testing.T, cfg core.ContextBuilderConfig) *core.ContextBuilder {
	t.Helper()
	cb, err := core.NewContextBuilder(cfg)
	if err != nil {
		t.Fatalf("NewContextBuilder: %v", err)
	}
	return cb
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("json.Marshal(%T): %v", v, err)
	}
	return raw
}

func cbToolNames(defs []model.ToolDefinition) []string {
	names := make([]string, len(defs))
	for i := range defs {
		names[i] = defs[i].Name
	}
	return names
}

func TestContextBuilderLayer1ByteStabilityInvariant(t *testing.T) {
	t.Parallel()

	st, sess, run := openCBStore(t)
	ctx := context.Background()
	prettySchema := "{\n  \"type\": \"object\",\n  \"properties\": {\n    \"path\": { \"type\": \"string\" }\n  }\n}"
	toolSet := []core.Tool{
		cbTool{name: "write", desc: "write file", schema: prettySchema, sideEffect: core.SideEffectMutating},
		cbTool{name: "read", desc: "read file", schema: prettySchema, sideEffect: core.SideEffectReadOnly},
		cbTool{name: "bash", desc: "run command", schema: prettySchema, sideEffect: core.SideEffectMutating},
		cbTool{name: "grep", desc: "search text", schema: prettySchema, sideEffect: core.SideEffectReadOnly},
	}
	regA := newCBToolRegistry(t, toolSet...)
	reversed := slices.Clone(toolSet)
	slices.Reverse(reversed)
	regB := newCBToolRegistry(t, reversed...)

	clockText, summaryText := "2026-12-10T10:00:00Z", ""
	staticHook := staticCBHook(core.ContextContribution{
		Layer1Segments: []string{"", "   \n\t ", "Skills:\n- go-test", "\nAGENTS.md:\nFollow SSOT.\n"},
	})
	dynamicHook := cbHookFunc(func(_ context.Context, in core.ContextHookInput) (core.ContextContribution, error) {
		return core.ContextContribution{
			Layer1Segments: []string{"MEMORY.md:\nPrefer pure Go."},
			Layer2Summary:  summaryText,
			Layer4Entries:  []string{fmt.Sprintf("clock=%s step=%d run=%s", clockText, in.StepNo, in.Run.ID)},
		}, nil
	})

	cbA := mustNewContextBuilder(t, core.ContextBuilderConfig{
		Store: st, Tools: regA, SystemPrompt: "  You are Eri.\n", Hooks: []core.ContextHook{staticHook, dynamicHook},
	})
	cbB := mustNewContextBuilder(t, core.ContextBuilderConfig{
		Store: st, Tools: regB, SystemPrompt: "You are Eri.", Hooks: []core.ContextHook{staticHook, dynamicHook},
	})

	spec := testkit.Spec("anthropic", model.WireAPIAnthropicMessages, "claude-sonnet-4-5")
	appendSessionMsg(t, st, store.StoredMessage{
		SessionID: sess.ID, RunID: run.ID, StepNo: 1, Role: model.RoleUser,
		Content: []model.ContentBlock{testkit.TextBlock("step 1 prompt")},
	})

	req1, err := cbA.Build(ctx, core.BuildRequestInput{
		Session: sess, Run: run, StepNo: 1, ModelSpec: spec, Layer4Prompts: []string{"soft reminder 1"},
	})
	if err != nil {
		t.Fatalf("Build(step 1): %v", err)
	}

	// Mutate session history, activate Layer 2 summary, advance StepNo, and change Layer 4 clock + prompts.
	appendSessionMsg(t, st, store.StoredMessage{
		SessionID: sess.ID, RunID: run.ID, StepNo: 1, Role: model.RoleAssistant,
		Provider: spec.Provider, WireAPI: spec.WireAPI, Model: spec.Model, StopReason: model.StopReasonStop,
		Content: []model.ContentBlock{testkit.TextBlock("step 1 answer")},
	})
	appendSessionMsg(t, st, store.StoredMessage{
		SessionID: sess.ID, RunID: run.ID, StepNo: 2, Role: model.RoleUser,
		Content: []model.ContentBlock{testkit.TextBlock("step 2 follow-up")},
	})
	clockText, summaryText = "2026-12-10T10:05:30Z", "Anchored summary of earlier turns."

	req2, err := cbA.Build(ctx, core.BuildRequestInput{
		Session: sess, Run: run, StepNo: 2, ModelSpec: spec, Layer4Prompts: []string{"soft reminder 2"},
	})
	if err != nil {
		t.Fatalf("Build(step 2): %v", err)
	}
	reqB, err := cbB.Build(ctx, core.BuildRequestInput{
		Session: sess, Run: run, StepNo: 3, ModelSpec: spec, Layer4Prompts: []string{"soft reminder 3"},
	})
	if err != nil {
		t.Fatalf("Build(reversed registry): %v", err)
	}

	wantSystem := "You are Eri.\n\nSkills:\n- go-test\n\nAGENTS.md:\nFollow SSOT.\n\nMEMORY.md:\nPrefer pure Go."
	if req1.System != wantSystem || req2.System != req1.System || reqB.System != req1.System {
		t.Fatalf("Layer 1 System drifted:\n req1=%q\n req2=%q\n reqB=%q\n want=%q", req1.System, req2.System, reqB.System, wantSystem)
	}
	for _, forbidden := range []string{clockText, run.ID, "step=", summaryText, "soft reminder"} {
		if strings.Contains(req2.System, forbidden) {
			t.Fatalf("Layer 1 System leaked dynamic token %q: %q", forbidden, req2.System)
		}
	}

	tools1, tools2, toolsB := mustJSON(t, req1.Tools), mustJSON(t, req2.Tools), mustJSON(t, reqB.Tools)
	if !bytes.Equal(tools1, tools2) || !bytes.Equal(tools1, toolsB) {
		t.Fatalf("Layer 1 Tools JSON bytes drifted:\n t1=%s\n t2=%s\n tB=%s", tools1, tools2, toolsB)
	}
	if got := cbToolNames(req1.Tools); !slices.Equal(got, []string{"bash", "grep", "read", "write"}) {
		t.Fatalf("Tools order = %v, want [bash grep read write]", got)
	}
	if len(req2.Messages) != 5 || req2.Messages[0].Content[0].Text != summaryText {
		t.Fatalf("req2.Messages = %+v, want L2 summary + 3 L3 + L4", req2.Messages)
	}
	if tail := req2.Messages[4].Content[0].Text; !strings.Contains(tail, clockText) || !strings.Contains(tail, "soft reminder 2") {
		t.Fatalf("Layer 4 tail = %q, want updated clock and prompt", tail)
	}
}

func TestContextBuilderHistoryImmutabilityAndCrossProviderTransform(t *testing.T) {
	t.Parallel()

	st, sess, run := openCBStore(t)
	ctx := context.Background()
	claude := testkit.Spec("anthropic", model.WireAPIAnthropicMessages, "claude-sonnet-4-5")
	gemini := testkit.Spec("google", model.WireAPIGoogleGemini, "gemini-2.5-pro")
	openai := testkit.Spec("openai", model.WireAPIOpenAICompletions, "gpt-4o")
	openai.Inputs = []string{"text"}

	for _, m := range []store.StoredMessage{
		{SessionID: sess.ID, RunID: run.ID, StepNo: 0, Role: model.RoleUser, Content: []model.ContentBlock{testkit.TextBlock("inspect repo")}},
		{
			SessionID: sess.ID, RunID: run.ID, StepNo: 1, Role: model.RoleAssistant,
			Provider: claude.Provider, WireAPI: claude.WireAPI, Model: claude.Model, StopReason: model.StopReasonToolUse,
			Content: []model.ContentBlock{
				testkit.ThinkingBlock("claude plan", "sig_ant_1"),
				testkit.RedactedThinkingBlock("opaque_redacted_blob"),
				testkit.ToolUseBlock("call|pipe/1", "read", `{"path":"a.go"}`),
			},
		},
		{SessionID: sess.ID, RunID: run.ID, StepNo: 1, Role: model.RoleToolResult, Content: []model.ContentBlock{testkit.ToolResultBlock("call|pipe/1", "read", strings.Repeat("huge-log-", 50))}},
		{
			SessionID: sess.ID, RunID: run.ID, StepNo: 2, Role: model.RoleAssistant,
			Provider: claude.Provider, WireAPI: claude.WireAPI, Model: claude.Model, StopReason: model.StopReasonAborted,
			Content: []model.ContentBlock{testkit.TextBlock("partial aborted output")},
		},
		{
			SessionID: sess.ID, RunID: run.ID, StepNo: 3, Role: model.RoleAssistant,
			Provider: gemini.Provider, WireAPI: gemini.WireAPI, Model: gemini.Model, StopReason: model.StopReasonToolUse,
			Content: []model.ContentBlock{
				testkit.GeminiThinkingBlock("gemini thought", "gem_thought_sig"),
				testkit.ToolUseBlock("orphan:call", "grep", `{"q":"todo"}`),
			},
		},
	} {
		appendSessionMsg(t, st, m)
	}

	beforeDB, err := st.ListMessages(ctx, sess.ID)
	if err != nil {
		t.Fatalf("ListMessages(before): %v", err)
	}
	beforeSnapshot := mustJSON(t, beforeDB)

	// Hook 1 mutates all mutable input fields in-place without returning Layer3Messages;
	// Hook 2 masks tool output and mutates its returned slice afterward to verify deep-copy isolation.
	mutatorHook := cbHookFunc(func(_ context.Context, in core.ContextHookInput) (core.ContextContribution, error) {
		in.Messages[0].Content[0].Text = "TAMPERED_IN_PLACE"
		in.ModelSpec.Inputs[0] = "TAMPERED_INPUT"
		in.Session.Metadata[0], in.Run.Metadata[0] = 'X', 'Y'
		return core.ContextContribution{}, nil
	})
	var retained []model.Message
	maskHook := cbHookFunc(func(_ context.Context, in core.ContextHookInput) (core.ContextContribution, error) {
		if in.Messages[0].Content[0].Text != "inspect repo" {
			return core.ContextContribution{}, fmt.Errorf("hook[0] mutation leaked into hook[1]: %q", in.Messages[0].Content[0].Text)
		}
		masked := model.CloneMessages(in.Messages)
		masked[2].Content[0].ToolOutput = "[masked: action_1]"
		retained = masked
		return core.ContextContribution{Layer3Messages: masked}, nil
	})

	cbMasked := mustNewContextBuilder(t, core.ContextBuilderConfig{Store: st, Hooks: []core.ContextHook{mutatorHook, maskHook}})
	reqOpenAI, err := cbMasked.Build(ctx, core.BuildRequestInput{Session: sess, Run: run, StepNo: 4, ModelSpec: openai})
	if err != nil {
		t.Fatalf("Build(openai): %v", err)
	}
	retained[0].Content[0].Text = "MUTATED_AFTER_RETURN"

	if openai.Inputs[0] != "text" || string(sess.Metadata) != `{"origin":"test"}` || string(run.Metadata) != `{"trace":"t1"}` {
		t.Fatalf("caller inputs mutated by hook: inputs=%v sess=%s run=%s", openai.Inputs, sess.Metadata, run.Metadata)
	}
	if len(reqOpenAI.Messages) != 5 || reqOpenAI.Messages[0].Content[0].Text != "inspect repo" {
		t.Fatalf("reqOpenAI.Messages = %+v, want 5 cleaned messages", reqOpenAI.Messages)
	}
	antBlocks := reqOpenAI.Messages[1].Content
	if len(antBlocks) != 2 || antBlocks[0].Type != model.BlockTypeText || antBlocks[0].Signature != "" {
		t.Fatalf("cross-provider anthropic blocks = %+v, want [text(no sig), tool_use]", antBlocks)
	}
	normID := antBlocks[1].ToolUseID
	if normID == "call|pipe/1" || strings.ContainsAny(normID, "|/") {
		t.Fatalf("tool_use_id not normalized for openai: %q", normID)
	}
	if res := reqOpenAI.Messages[2].Content[0]; res.ToolUseID != normID || res.ToolOutput != "[masked: action_1]" {
		t.Fatalf("masked tool_result = %+v, want id=%q and masked output", res, normID)
	}
	gemBlocks := reqOpenAI.Messages[3].Content
	if len(gemBlocks) != 2 || gemBlocks[0].Type != model.BlockTypeText || gemBlocks[0].ThoughtSignature != "" {
		t.Fatalf("cross-provider gemini blocks = %+v, want [text(no thought_sig), tool_use]", gemBlocks)
	}
	if orphan := reqOpenAI.Messages[4]; orphan.Role != model.RoleToolResult || !orphan.Content[0].IsError || orphan.Content[0].ToolUseID != gemBlocks[1].ToolUseID {
		t.Fatalf("synthetic orphan tool_result = %+v, want error matching %q", orphan, gemBlocks[1].ToolUseID)
	}

	// Same-model target preserves Claude native thinking signature & redacted_thinking while stripping Gemini's.
	reqClaude, err := mustNewContextBuilder(t, core.ContextBuilderConfig{Store: st}).Build(ctx, core.BuildRequestInput{
		Session: sess, Run: run, StepNo: 4, ModelSpec: claude,
	})
	if err != nil {
		t.Fatalf("Build(claude): %v", err)
	}
	if b := reqClaude.Messages[1].Content; len(b) != 3 ||
		b[0].Type != model.BlockTypeThinking || b[0].Signature != "sig_ant_1" ||
		b[1].Type != model.BlockTypeRedactedThinking || b[1].RedactedData != "opaque_redacted_blob" {
		t.Fatalf("same-model claude blocks = %+v, want preserved thinking+sig and redacted_thinking", b)
	}
	if gb := reqClaude.Messages[3].Content; gb[0].Type != model.BlockTypeText || gb[0].ThoughtSignature != "" {
		t.Fatalf("cross-provider gemini block under claude = %+v, want stripped text", gb)
	}

	// Issue #5 §3.2 Invariant #5: SQLite messages rows remain byte-for-byte untouched.
	afterDB, err := st.ListMessages(ctx, sess.ID)
	if err != nil {
		t.Fatalf("ListMessages(after): %v", err)
	}
	if afterSnapshot := mustJSON(t, afterDB); !bytes.Equal(beforeSnapshot, afterSnapshot) {
		t.Fatalf("persisted DB history modified!\nbefore=%s\nafter=%s", beforeSnapshot, afterSnapshot)
	}
}

func TestContextBuilderFourLayerOrderProfilesThinkingAndMetadata(t *testing.T) {
	t.Parallel()

	st, sess, run := openCBStore(t)
	ctx := context.Background()
	appendSessionMsg(t, st, store.StoredMessage{
		SessionID: sess.ID, RunID: run.ID, StepNo: 0, Role: model.RoleUser,
		Content: []model.ContentBlock{testkit.TextBlock("history msg")},
	})

	reg := newCBToolRegistry(t,
		cbTool{name: "bash", schema: `{"type":"object"}`, sideEffect: core.SideEffectMutating},
		cbTool{name: "call_mcp_tool", schema: `{"type":"object"}`, sideEffect: core.SideEffectUnknown},
		cbTool{name: "memory_write", schema: `{"type":"object"}`, sideEffect: core.SideEffectMutating},
		cbTool{name: "read", schema: `{"type":"object"}`, sideEffect: core.SideEffectReadOnly},
	)
	reasoningSpec := testkit.Spec("anthropic", model.WireAPIAnthropicMessages, "claude-sonnet-4-5")
	reasoningSpec.Reasoning = true
	reasoningSpec.DefaultThinking = model.ThinkingLevelMedium
	reasoningSpec.ThinkingLevelMap = testkit.ThinkingMap(map[model.ThinkingLevel]string{
		model.ThinkingLevelOff: "off", model.ThinkingLevelLow: "low",
		model.ThinkingLevelMedium: "medium", model.ThinkingLevelHigh: "high",
	}, model.ThinkingLevelXHigh, model.ThinkingLevelMax, model.ThinkingLevelUltra)
	nonReasoningSpec := testkit.Spec("openai", model.WireAPIOpenAICompletions, "gpt-4o")

	cb := mustNewContextBuilder(t, core.ContextBuilderConfig{
		Store: st, Tools: reg, SystemPrompt: "L1-base",
		Hooks: []core.ContextHook{
			staticCBHook(core.ContextContribution{Layer1Segments: []string{"L1-A"}, Layer2Summary: "L2-A", Layer4Entries: []string{"", "L4-hook-A"}}),
			staticCBHook(core.ContextContribution{Layer1Segments: []string{"L1-B"}, Layer2Summary: "L2-B", Layer4Entries: []string{"L4-hook-B"}}),
		},
	})
	req, err := cb.Build(ctx, core.BuildRequestInput{
		Session: sess, Run: run, StepNo: 1, ModelSpec: reasoningSpec,
		DesiredThinking: model.ThinkingLevelUltra, Layer4Prompts: []string{"  ", "L4-prompt-1", "L4-prompt-2"},
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	wantMsgs := []model.Message{
		testkit.UserText("L2-A\n\nL2-B"),
		testkit.UserText("history msg"),
		testkit.UserText("L4-hook-A\n\nL4-hook-B\n\nL4-prompt-1\n\nL4-prompt-2"),
	}
	if req.System != "L1-base\n\nL1-A\n\nL1-B" || !reflect.DeepEqual(req.Messages, wantMsgs) {
		t.Fatalf("4-layer assembly mismatch:\n sys=%q\n msgs=%+v\n want=%+v", req.System, req.Messages, wantMsgs)
	}
	if req.ThinkingLevel != model.ThinkingLevelHigh || req.Metadata[model.MetadataKeyPurpose] != string(model.UsagePurposeMain) {
		t.Fatalf("thinking/metadata = (%q, %v), want (high, purpose=main)", req.ThinkingLevel, req.Metadata)
	}
	req.Metadata[model.MetadataKeyPurpose] = "tampered"

	// Non-nil empty Layer3Messages clears compacted history while keeping Layer 2 and Layer 4.
	compactedReq, err := mustNewContextBuilder(t, core.ContextBuilderConfig{
		Store: st,
		Hooks: []core.ContextHook{staticCBHook(core.ContextContribution{
			Layer2Summary: "All turns compacted.", Layer3Messages: []model.Message{}, Layer4Entries: []string{"now=2026-12-10"},
		})},
	}).Build(ctx, core.BuildRequestInput{
		Session: sess, Run: run, StepNo: 2, ModelSpec: nonReasoningSpec, DesiredThinking: model.ThinkingLevelHigh,
	})
	if err != nil {
		t.Fatalf("Build(compacted): %v", err)
	}
	wantCompacted := []model.Message{testkit.UserText("All turns compacted."), testkit.UserText("now=2026-12-10")}
	if !reflect.DeepEqual(compactedReq.Messages, wantCompacted) || compactedReq.ThinkingLevel != model.ThinkingLevelOff ||
		compactedReq.Metadata[model.MetadataKeyPurpose] != string(model.UsagePurposeMain) {
		t.Fatalf("compacted req mismatch: msgs=%+v think=%q meta=%v", compactedReq.Messages, compactedReq.ThinkingLevel, compactedReq.Metadata)
	}

	cases := []struct {
		name         string
		tools        *core.Registry
		filterOpts   []core.FilterOption
		profile      core.ToolProfile
		spec         model.ModelSpec
		desiredThink model.ThinkingLevel
		wantTools    []string
		wantThink    model.ThinkingLevel
	}{
		{"full_default_thinking_fallback", reg, nil, core.ToolProfileFull, reasoningSpec, "", []string{"bash", "call_mcp_tool", "memory_write", "read"}, model.ThinkingLevelMedium},
		{"dream_readonly_plus_memory", reg, nil, core.ToolProfileDream, reasoningSpec, model.ThinkingLevelLow, []string{"memory_write", "read"}, model.ThinkingLevelLow},
		{"readonly_blocks_mutating_and_unknown", reg, nil, core.ToolProfileReadOnly, reasoningSpec, model.ThinkingLevelMax, []string{"read"}, model.ThinkingLevelHigh},
		{"readonly_allowlisted_mcp_and_deny", reg, []core.FilterOption{core.WithAllowReadOnlyUnknown("call_mcp_tool"), core.WithDenyTools("read")}, core.ToolProfileReadOnly, nonReasoningSpec, model.ThinkingLevelHigh, []string{"call_mcp_tool"}, model.ThinkingLevelOff},
		{"readonly_filtered_empty_nil_tools", reg, []core.FilterOption{core.WithDenyTools("read")}, core.ToolProfileReadOnly, nonReasoningSpec, model.ThinkingLevelOff, nil, model.ThinkingLevelOff},
		{"nil_registry_empty_profile", nil, nil, "", nonReasoningSpec, model.ThinkingLevelMedium, nil, model.ThinkingLevelOff},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			b := mustNewContextBuilder(t, core.ContextBuilderConfig{Store: st, Tools: tc.tools, FilterOpts: tc.filterOpts})
			r := run
			r.ToolProfile = string(tc.profile)
			got, err := b.Build(ctx, core.BuildRequestInput{Session: sess, Run: r, StepNo: 1, ModelSpec: tc.spec, DesiredThinking: tc.desiredThink})
			if err != nil {
				t.Fatalf("Build: %v", err)
			}
			if (tc.wantTools == nil && got.Tools != nil) || (tc.wantTools != nil && !slices.Equal(cbToolNames(got.Tools), tc.wantTools)) {
				t.Fatalf("Tools = %v, want %v", cbToolNames(got.Tools), tc.wantTools)
			}
			if got.ThinkingLevel != tc.wantThink {
				t.Fatalf("ThinkingLevel = %q, want %q", got.ThinkingLevel, tc.wantThink)
			}
		})
	}
}

func TestContextBuilderErrorsValidationAndIsolation(t *testing.T) {
	t.Parallel()

	if _, err := core.NewContextBuilder(core.ContextBuilderConfig{}); !errors.Is(err, core.ErrInvalidConfig) {
		t.Fatalf("NewContextBuilder(nil store) = %v, want ErrInvalidConfig", err)
	}
	var nilBuilder *core.ContextBuilder
	if _, err := nilBuilder.Build(context.Background(), core.BuildRequestInput{}); !errors.Is(err, core.ErrInvalidConfig) {
		t.Fatalf("nil.Build() = %v, want ErrInvalidConfig", err)
	}

	st, sess, run := openCBStore(t)
	reg := newCBToolRegistry(t, cbTool{name: "read", schema: `{"type":"object"}`, sideEffect: core.SideEffectReadOnly})

	// Nil/typed-nil hooks & options are ignored; mutating caller slices post-construction has no effect.
	var typedNil *cbTypedNilHook
	hooksSlice := []core.ContextHook{nil, typedNil, staticCBHook(core.ContextContribution{Layer1Segments: []string{"hook-ok"}})}
	filterSlice := []core.FilterOption{nil, core.WithAllowTools("read")}
	cb := mustNewContextBuilder(t, core.ContextBuilderConfig{Store: st, Tools: reg, FilterOpts: filterSlice, Hooks: hooksSlice})
	hooksSlice[2] = cbHookFunc(func(context.Context, core.ContextHookInput) (core.ContextContribution, error) {
		return core.ContextContribution{}, errors.New("mutated hook must not run")
	})
	filterSlice[1] = core.WithDenyTools("read")

	var nilCtx context.Context
	if req, err := cb.Build(nilCtx, core.BuildRequestInput{Session: sess, Run: run}); err != nil {
		t.Fatalf("Build(nil ctx): %v", err)
	} else if req.System != "hook-ok" || !slices.Equal(cbToolNames(req.Tools), []string{"read"}) {
		t.Fatalf("Build after slice mutation = (sys=%q, tools=%v)", req.System, cbToolNames(req.Tools))
	}

	// Hook error propagation & short-circuiting.
	sentinelErr := errors.New("compaction store unavailable")
	var skippedCalls atomic.Int32
	skippedHook := cbHookFunc(func(context.Context, core.ContextHookInput) (core.ContextContribution, error) {
		skippedCalls.Add(1)
		return core.ContextContribution{}, nil
	})
	failingCB := mustNewContextBuilder(t, core.ContextBuilderConfig{
		Store: st,
		Hooks: []core.ContextHook{
			cbHookFunc(func(context.Context, core.ContextHookInput) (core.ContextContribution, error) {
				return core.ContextContribution{}, sentinelErr
			}),
			skippedHook,
		},
	})
	if _, err := failingCB.Build(context.Background(), core.BuildRequestInput{Session: sess, Run: run}); !errors.Is(err, sentinelErr) {
		t.Fatalf("hook err = %v, want wrapped %v", err, sentinelErr)
	}

	// Mid-hook ctx cancellation stops before invoking subsequent hooks.
	midCtx, midCancel := context.WithCancel(context.Background())
	cancelMidCB := mustNewContextBuilder(t, core.ContextBuilderConfig{
		Store: st,
		Hooks: []core.ContextHook{
			cbHookFunc(func(context.Context, core.ContextHookInput) (core.ContextContribution, error) {
				midCancel()
				return core.ContextContribution{}, nil
			}),
			skippedHook,
		},
	})
	if _, err := cancelMidCB.Build(midCtx, core.BuildRequestInput{Session: sess, Run: run}); !errors.Is(err, context.Canceled) {
		t.Fatalf("mid-hook cancel err = %v, want context.Canceled", err)
	}
	if skippedCalls.Load() != 0 {
		t.Fatalf("subsequent hook called %d times after error/cancel, want 0", skippedCalls.Load())
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	closedStore, err := store.Open(filepath.Join(t.TempDir(), "closed.db"))
	if err != nil {
		t.Fatal(err)
	}
	_ = closedStore.Close()

	cbNoTools := mustNewContextBuilder(t, core.ContextBuilderConfig{Store: st})
	cbClosed := mustNewContextBuilder(t, core.ContextBuilderConfig{Store: closedStore})
	errCases := []struct {
		name    string
		builder *core.ContextBuilder
		ctx     context.Context
		in      core.BuildRequestInput
		wantErr error
	}{
		{"empty_session_id", cb, context.Background(), core.BuildRequestInput{Run: run}, store.ErrInvalidInput},
		{"negative_step_no", cb, context.Background(), core.BuildRequestInput{Session: sess, Run: run, StepNo: -1}, store.ErrInvalidInput},
		{"mismatched_run_session", cb, context.Background(), core.BuildRequestInput{Session: sess, Run: store.Run{SessionID: "other", ToolProfile: "full"}}, store.ErrInvalidInput},
		{"empty_profile_with_registry", cb, context.Background(), core.BuildRequestInput{Session: sess, Run: store.Run{SessionID: sess.ID}}, core.ErrInvalidProfile},
		{"invalid_profile_no_registry", cbNoTools, context.Background(), core.BuildRequestInput{Session: sess, Run: store.Run{SessionID: sess.ID, ToolProfile: "admin"}}, core.ErrInvalidProfile},
		{"pre_canceled_context", cb, canceledCtx, core.BuildRequestInput{Session: sess, Run: run}, context.Canceled},
		{"closed_store", cbClosed, context.Background(), core.BuildRequestInput{Session: sess, Run: run}, store.ErrClosed},
	}
	for _, tc := range errCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := tc.builder.Build(tc.ctx, tc.in); !errors.Is(err, tc.wantErr) {
				t.Fatalf("Build() err = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

func TestContextBuilderConcurrentBuildsRace(t *testing.T) {
	t.Parallel()

	st, sess, run := openCBStore(t)
	now := time.Now().UTC()
	sess.ArchivedAt, run.StartedAt, run.FinishedAt = &now, &now, &now
	ctx := context.Background()
	appendSessionMsg(t, st, store.StoredMessage{
		SessionID: sess.ID, RunID: run.ID, StepNo: 0, Role: model.RoleUser,
		Content: []model.ContentBlock{testkit.TextBlock("concurrent question")},
	})

	reg := newCBToolRegistry(t,
		cbTool{name: "read", schema: `{"type":"object"}`, sideEffect: core.SideEffectReadOnly},
		cbTool{name: "write", schema: `{"type":"object"}`, sideEffect: core.SideEffectMutating},
	)
	cb := mustNewContextBuilder(t, core.ContextBuilderConfig{
		Store: st, Tools: reg, SystemPrompt: "Base prompt",
		Hooks: []core.ContextHook{cbHookFunc(func(_ context.Context, in core.ContextHookInput) (core.ContextContribution, error) {
			return core.ContextContribution{Layer1Segments: []string{"Static hook"}, Layer4Entries: []string{fmt.Sprintf("step=%d", in.StepNo)}}, nil
		})},
	})

	const workers = 16
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	spec := testkit.Spec("anthropic", model.WireAPIAnthropicMessages, "claude-sonnet-4-5")

	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			r := run
			wantTools := 2
			if idx%2 == 1 {
				r.ToolProfile = string(core.ToolProfileReadOnly)
				wantTools = 1
			}
			req, err := cb.Build(ctx, core.BuildRequestInput{
				Session: sess, Run: r, StepNo: idx, ModelSpec: spec, Layer4Prompts: []string{fmt.Sprintf("prompt-%d", idx)},
			})
			if err != nil {
				errs <- err
				return
			}
			if req.System != "Base prompt\n\nStatic hook" || len(req.Tools) != wantTools {
				errs <- fmt.Errorf("worker %d: sys=%q len(tools)=%d want=%d", idx, req.System, len(req.Tools), wantTools)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

func TestContextBuilder_CompactionHookInputIsolationAndExtraUsage(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	st, sess, run := openCBStore(t)
	if _, err := st.AppendMessage(ctx, store.StoredMessage{
		SessionID: sess.ID, Role: model.RoleUser,
		Content: []model.ContentBlock{testkit.TextBlock("initial request")},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AppendMessage(ctx, store.StoredMessage{
		SessionID: sess.ID, Role: model.RoleAssistant,
		Provider: "anthropic", WireAPI: model.WireAPIAnthropicMessages, Model: "claude-sonnet-4-5",
		StopReason: model.StopReasonStop,
		Usage:      &model.Usage{UncachedInputTokens: 1000, CacheReadTokens: 2000, OutputTokens: 150, HasCacheBreakdown: true},
		Content:    []model.ContentBlock{testkit.TextBlock("reply")},
	}); err != nil {
		t.Fatal(err)
	}

	reg := newCBToolRegistry(t,
		cbTool{name: "read", schema: `{"type":"object","properties":{"path":{"type":"string"}}}`, sideEffect: core.SideEffectReadOnly},
		cbTool{name: "write", schema: `{"type":"object"}`, sideEffect: core.SideEffectMutating},
	)
	replayProv := model.NewReplayProvider(nil, model.WithReplayName("compaction-prov"))

	var hook2Input core.ContextHookInput
	compUsage := model.NewUsageRecord(
		model.UsagePurposeCompaction,
		&model.Usage{UncachedInputTokens: 500, OutputTokens: 120},
		&model.Pricing{Source: model.PricingSourceConfigured, InputUncachedPer1M: testkit.Ptr(3.0), OutputPer1M: testkit.Ptr(15.0)},
	)

	cb := mustNewContextBuilder(t, core.ContextBuilderConfig{
		Store: st, Tools: reg, SystemPrompt: "Base L1",
		Hooks: []core.ContextHook{
			cbHookFunc(func(_ context.Context, in core.ContextHookInput) (core.ContextContribution, error) {
				// Mutate every slice received by hook 0 to verify deep-copy isolation (#5 §3.2 #5).
				if len(in.StoredMessages) > 0 {
					in.StoredMessages[0].Model = "tampered-model"
					in.StoredMessages[0].Content[0].Text = "tampered-text"
				}
				if len(in.Tools) > 0 {
					in.Tools[0].Name = "tampered-tool"
					in.Tools[0].Parameters[0] = 'X'
				}
				if len(in.Layer4Prompts) > 0 {
					in.Layer4Prompts[0] = "tampered-l4"
				}
				return core.ContextContribution{
					Layer1Segments: []string{"Skills L0"},
					Layer4Entries:  []string{"Env snapshot"},
				}, nil
			}),
			cbHookFunc(func(_ context.Context, in core.ContextHookInput) (core.ContextContribution, error) {
				hook2Input = in
				return core.ContextContribution{
					Layer2Summary:     "Anchored 6-section summary",
					ExtraUsageRecords: []model.UsageRecord{compUsage},
				}, nil
			}),
		},
	})

	spec := testkit.Spec("anthropic", model.WireAPIAnthropicMessages, "claude-sonnet-4-5")
	buildRes, err := cb.BuildWithResult(ctx, core.BuildRequestInput{
		Session: sess, Run: run, StepNo: 2, ModelSpec: spec, Provider: replayProv,
		Layer4Prompts: []string{"Watchdog hint"},
	})
	if err != nil {
		t.Fatalf("BuildWithResult err = %v", err)
	}

	// Hook 1 must see clean, unmutated StoredMessages, accumulated Layer1System, sorted Tools, Layer4Prompts, and Provider.
	if hook2Input.Provider != replayProv {
		t.Fatalf("hook2 Provider = %v, want %v", hook2Input.Provider, replayProv)
	}
	if hook2Input.Layer1System != "Base L1\n\nSkills L0" {
		t.Fatalf("hook2 Layer1System = %q, want %q", hook2Input.Layer1System, "Base L1\n\nSkills L0")
	}
	if len(hook2Input.StoredMessages) != 2 || hook2Input.StoredMessages[0].Seq != 1 ||
		hook2Input.StoredMessages[0].Content[0].Text != "initial request" ||
		hook2Input.StoredMessages[1].Usage == nil || hook2Input.StoredMessages[1].Usage.CacheReadTokens != 2000 ||
		hook2Input.StoredMessages[1].Model != "claude-sonnet-4-5" {
		t.Fatalf("hook2 StoredMessages corrupted or incomplete: %+v", hook2Input.StoredMessages)
	}
	if len(hook2Input.Tools) != 2 || hook2Input.Tools[0].Name != "read" || hook2Input.Tools[0].Parameters[0] != '{' {
		t.Fatalf("hook2 Tools corrupted: %+v", hook2Input.Tools)
	}
	if !slices.Equal(hook2Input.Layer4Prompts, []string{"Env snapshot", "Watchdog hint"}) {
		t.Fatalf("hook2 Layer4Prompts = %v, want [Env snapshot, Watchdog hint]", hook2Input.Layer4Prompts)
	}
	if len(buildRes.ExtraUsageRecords) != 1 || buildRes.ExtraUsageRecords[0].Purpose != model.UsagePurposeCompaction {
		t.Fatalf("ExtraUsageRecords = %+v", buildRes.ExtraUsageRecords)
	}
	if buildRes.Request.Metadata[model.MetadataKeyPurpose] != string(model.UsagePurposeMain) ||
		buildRes.Request.Metadata[model.MetadataKeySessionID] != sess.ID ||
		buildRes.Request.Metadata[model.MetadataKeyRunID] != run.ID ||
		buildRes.Request.Metadata[model.MetadataKeyStepNo] != "2" {
		t.Fatalf("unexpected request metadata: %+v", buildRes.Request.Metadata)
	}
	if len(buildRes.MessageLayers) != 4 ||
		buildRes.MessageLayers[0].Layer != 2 || buildRes.MessageLayers[0].BlockCount != 1 ||
		buildRes.MessageLayers[1].Layer != 3 || buildRes.MessageLayers[2].Layer != 3 ||
		buildRes.MessageLayers[3].Layer != 4 || buildRes.MessageLayers[3].BlockCount != 1 {
		t.Fatalf("unexpected MessageLayers: %+v", buildRes.MessageLayers)
	}
	var decodedSpans []model.MessageLayerSpan
	if err := json.Unmarshal([]byte(buildRes.Request.Metadata[model.MetadataKeyLayerMap]), &decodedSpans); err != nil {
		t.Fatalf("unmarshal layer_map metadata %q: %v", buildRes.Request.Metadata[model.MetadataKeyLayerMap], err)
	}
	if !slices.Equal(decodedSpans, buildRes.MessageLayers) {
		t.Fatalf("decoded layer_map = %+v, want %+v", decodedSpans, buildRes.MessageLayers)
	}

	// Verify ExtraUsageRecords returned alongside ErrContextExhausted are preserved.
	exhaustedCB := mustNewContextBuilder(t, core.ContextBuilderConfig{
		Store: st,
		Hooks: []core.ContextHook{
			cbHookFunc(func(_ context.Context, _ core.ContextHookInput) (core.ContextContribution, error) {
				return core.ContextContribution{
					ExtraUsageRecords: []model.UsageRecord{compUsage},
				}, &core.ContextExhaustedError{Reason: "no net gain", EstimatedTokens: 280000, HardLimitTokens: 272000}
			}),
		},
	})
	failRes, err := exhaustedCB.BuildWithResult(ctx, core.BuildRequestInput{
		Session: sess, Run: run, StepNo: 2, ModelSpec: spec,
	})
	if !errors.Is(err, core.ErrContextExhausted) {
		t.Fatalf("BuildWithResult err = %v, want ErrContextExhausted", err)
	}
	if len(failRes.ExtraUsageRecords) != 1 {
		t.Fatalf("expected ExtraUsageRecords preserved on error, got %d", len(failRes.ExtraUsageRecords))
	}
}
