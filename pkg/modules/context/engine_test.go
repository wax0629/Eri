package context_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
	ctxmod "github.com/wax0629/eri/pkg/modules/context"
)

type spyProvider struct{ calls atomic.Int64 }

func (p *spyProvider) Name() string { return "spy" }

func (p *spyProvider) Stream(context.Context, *model.GenerateRequest) (<-chan model.StreamEvent, error) {
	p.calls.Add(1)
	return nil, errors.New("unexpected model call during Tier 1 masking")
}

func noErr(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func openTestStore(t *testing.T) (*store.Store, string) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "state.db")
	st, err := store.Open(dbPath, store.WithMigration(ctxmod.MigrationNamespace, ctxmod.Migrations()))
	noErr(t, err)
	t.Cleanup(func() { _ = st.Close() })
	return st, dbPath
}

func createSessionAndRun(t *testing.T, st *store.Store) (store.Session, store.Run) {
	t.Helper()
	sess, err := st.CreateSession(t.Context(), store.Session{Title: "s1", ActiveModel: "openai/gpt-test"})
	noErr(t, err)
	run, err := st.CreateRun(t.Context(), store.Run{SessionID: sess.ID, Status: store.RunStatusRunning})
	noErr(t, err)
	return sess, run
}

func commitMsgs(t *testing.T, st *store.Store, run store.Run, stepNo int, msgs ...store.StoredMessage) store.Run {
	t.Helper()
	res, err := st.CommitRunStep(t.Context(), store.CommitRunStepParams{
		RunID: run.ID, ExpectedEpoch: run.Epoch, StepNo: &stepNo, Messages: msgs,
	})
	noErr(t, err)
	return res.Run
}

func appendToolStep(
	t *testing.T, st *store.Store, run store.Run, stepNo int,
	toolUseID, toolName, output string, state store.ActionState, spec model.ModelSpec, promptTokens int64,
) (store.Run, store.Action) {
	t.Helper()
	ctx := t.Context()
	_, acts, err := st.CommitAssistantStepActions(ctx, store.CommitStepActionsParams{
		RunID: run.ID, ExpectedEpoch: run.Epoch, StepNo: stepNo,
		Message: store.StoredMessage{
			Role: model.RoleAssistant, Provider: spec.Provider, WireAPI: spec.WireAPI, Model: spec.Model,
			Content: []model.ContentBlock{{Type: model.BlockTypeToolUse, ToolUseID: toolUseID, ToolName: toolName, ToolInput: json.RawMessage(`{"cmd":"cat"}`)}},
			Usage:   &model.Usage{UncachedInputTokens: promptTokens},
		},
		Actions: []store.Action{{ToolUseID: toolUseID, ToolName: toolName, ArgsJSON: json.RawMessage(`{"cmd":"cat"}`)}},
	})
	noErr(t, err)
	act := acts[0]
	if state == store.ActionStateAccepted {
		_, err = st.TransitionActionState(ctx, store.TransitionActionParams{ActionID: act.ID, ExpectedEpoch: run.Epoch, ToState: store.ActionStateRunning})
		noErr(t, err)
	}
	_, err = st.TransitionActionState(ctx, store.TransitionActionParams{
		ActionID: act.ID, ExpectedEpoch: run.Epoch, ToState: state, ResultContent: output, ResultIsError: state != store.ActionStateAccepted,
	})
	noErr(t, err)
	run = commitMsgs(t, st, run, stepNo, store.StoredMessage{
		Role: model.RoleToolResult,
		Content: []model.ContentBlock{{
			Type: model.BlockTypeToolResult, ToolUseID: toolUseID, ToolName: toolName, ToolOutput: output, IsError: state != store.ActionStateAccepted,
		}},
	})
	return run, act
}

func appendTextTurn(t *testing.T, st *store.Store, run store.Run, stepNo int, userText, asstText string, spec model.ModelSpec, promptTokens int64) store.Run {
	t.Helper()
	return commitMsgs(t, st, run, stepNo,
		store.StoredMessage{Role: model.RoleUser, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: userText}}},
		store.StoredMessage{
			Role: model.RoleAssistant, Provider: spec.Provider, WireAPI: spec.WireAPI, Model: spec.Model,
			Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: asstText}},
			Usage:   &model.Usage{UncachedInputTokens: promptTokens},
		},
	)
}

func snapshotRawMessages(t *testing.T, st *store.Store, sessionID string) []string {
	t.Helper()
	rows, err := st.DB().Query(
		`SELECT id || '|' || session_id || '|' || seq || '|' || COALESCE(run_id,'') || '|' || step_no || '|' ||
		        role || '|' || content_json || '|' || provider || '|' || wire_api || '|' || model || '|' ||
		        thinking_level || '|' || stop_reason || '|' || error_message || '|' || COALESCE(usage_json,'') || '|' ||
		        COALESCE(CAST(cost_usd AS TEXT),'NULL') || '|' || cost_status || '|' || metadata_json || '|' || created_at
		 FROM messages WHERE session_id = ? ORDER BY seq ASC`, sessionID,
	)
	noErr(t, err)
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var row string
		noErr(t, rows.Scan(&row))
		out = append(out, row)
	}
	noErr(t, rows.Err())
	return out
}

func TestMigrationsAndStatePersistence(t *testing.T) {
	ctx := t.Context()
	st, dbPath := openTestStore(t)
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)

	if _, err := ctxmod.NewEngine(ctxmod.Config{}); !errors.Is(err, ctxmod.ErrInvalidConfig) {
		t.Fatalf("nil store err = %v", err)
	}
	if _, err := ctxmod.NewEngine(ctxmod.Config{Store: st, MaskHysteresisRatio: 1.5}); !errors.Is(err, ctxmod.ErrInvalidConfig) {
		t.Fatalf("bad ratio err = %v", err)
	}

	eng, err := ctxmod.NewEngine(ctxmod.Config{Store: st, Clock: func() time.Time { return now }})
	noErr(t, err)
	if th := eng.Thresholds(model.ModelSpec{ContextWindow: 100000, MaxOutput: 4096}); th.T1Mask != 60000 || th.T2Compact != 75000 {
		t.Fatalf("Engine.Thresholds() = %+v", th)
	}
	sess, _ := createSessionAndRun(t, st)

	ms, err := eng.MaskState(ctx, sess.ID)
	noErr(t, err)
	if ms.MaskedUpToSeq != 0 {
		t.Fatalf("initial watermark = %d", ms.MaskedUpToSeq)
	}
	ms, err = eng.AdvanceMaskWatermark(ctx, sess.ID, 12)
	noErr(t, err)
	if ms.MaskedUpToSeq != 12 {
		t.Fatalf("advance(12) = %d", ms.MaskedUpToSeq)
	}
	ms, err = eng.AdvanceMaskWatermark(ctx, sess.ID, 6)
	noErr(t, err)
	if ms.MaskedUpToSeq != 12 {
		t.Fatalf("regression(6) = %d, want 12", ms.MaskedUpToSeq)
	}
	if _, err := st.DB().Exec(`UPDATE context_mask_state SET masked_up_to_seq = 5 WHERE session_id = ?`, sess.ID); err == nil {
		t.Fatalf("expected trigger to reject masked_up_to_seq decrement")
	}

	c1, err := eng.RecordCompaction(ctx, ctxmod.CompactionRecord{
		SessionID: sess.ID, UpToSeq: 10, SummaryText: "summary-v1", SummaryTokens: 120, BudgetTokens: 4096,
		SourceEstimatedTokens: 78000, Provider: "openai", WireAPI: model.WireAPIOpenAIResponses, Model: "gpt-test",
		Metadata: json.RawMessage(`{"trigger":"auto"}`),
	})
	noErr(t, err)
	now = now.Add(time.Minute)
	c2, err := eng.RecordCompaction(ctx, ctxmod.CompactionRecord{
		SessionID: sess.ID, UpToSeq: 20, ParentCompactionID: c1.ID, SummaryText: "summary-v2",
		SummaryTokens: 150, Provider: "openai", WireAPI: model.WireAPIOpenAIResponses, Model: "gpt-test",
	})
	noErr(t, err)
	if !strings.HasPrefix(c1.ID, ctxmod.IDPrefixCompaction+"_") {
		t.Fatalf("bad compaction id %q", c1.ID)
	}
	if _, err := st.DB().Exec(`UPDATE context_compactions SET summary_text = 'mutated' WHERE id = ?`, c1.ID); err == nil {
		t.Fatalf("expected trigger to reject compaction update")
	}
	latest, err := eng.LatestCompaction(ctx, sess.ID)
	noErr(t, err)
	if latest == nil || latest.ID != c2.ID || latest.ParentCompactionID != c1.ID {
		t.Fatalf("LatestCompaction = %+v, want %s", latest, c2.ID)
	}
	all, err := eng.ListCompactions(ctx, sess.ID)
	noErr(t, err)
	if len(all) != 2 || all[0].ID != c1.ID || all[1].ID != c2.ID {
		t.Fatalf("ListCompactions = %+v", all)
	}
	bounded, err := eng.ListCompactionsUpTo(ctx, sess.ID, 15)
	noErr(t, err)
	if len(bounded) != 1 || bounded[0].ID != c1.ID {
		t.Fatalf("ListCompactionsUpTo(15) = %+v", bounded)
	}

	roStore, err := store.OpenReadOnly(dbPath)
	noErr(t, err)
	t.Cleanup(func() { _ = roStore.Close() })
	roEng, err := ctxmod.NewEngine(ctxmod.Config{Store: roStore})
	noErr(t, err)
	gotMask, err := roEng.MaskState(ctx, sess.ID)
	noErr(t, err)
	if gotMask.MaskedUpToSeq != 12 {
		t.Fatalf("read-only MaskState = %+v", gotMask)
	}
	if _, err := roEng.AdvanceMaskWatermark(ctx, sess.ID, 15); !errors.Is(err, store.ErrReadOnly) {
		t.Fatalf("read-only write err = %v", err)
	}

	coreOnlyPath := filepath.Join(t.TempDir(), "core_only.db")
	coreOnly, err := store.Open(coreOnlyPath)
	noErr(t, err)
	noErr(t, coreOnly.Close())
	roUnmig, err := store.OpenReadOnly(coreOnlyPath)
	noErr(t, err)
	t.Cleanup(func() { _ = roUnmig.Close() })
	unmigEng, err := ctxmod.NewEngine(ctxmod.Config{Store: roUnmig})
	noErr(t, err)
	if got, err := unmigEng.MaskState(ctx, sess.ID); err != nil || got.MaskedUpToSeq != 0 {
		t.Fatalf("unmigrated read-only MaskState = (%+v, %v)", got, err)
	}
	if got, err := unmigEng.LatestCompaction(ctx, sess.ID); err != nil || got != nil {
		t.Fatalf("unmigrated read-only LatestCompaction = (%+v, %v)", got, err)
	}

	noErr(t, st.DeleteSession(ctx, sess.ID))
	if list, err := eng.ListCompactions(ctx, sess.ID); err != nil || len(list) != 0 {
		t.Fatalf("expected cascaded delete, got (%+v, %v)", list, err)
	}
}

func TestBuildContext_Tier1MaskingAcceptanceScenario(t *testing.T) {
	ctx := t.Context()
	st, _ := openTestStore(t)
	eng, err := ctxmod.NewEngine(ctxmod.Config{Store: st})
	noErr(t, err)
	spec := model.ModelSpec{Provider: "openai", WireAPI: model.WireAPIOpenAICompletions, Model: "gpt-100k", ContextWindow: 100000, MaxOutput: 4096}
	sess, run := createSessionAndRun(t, st)

	run = commitMsgs(t, st, run, 1, store.StoredMessage{Role: model.RoleUser, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "Honor CONSTRAINT_KEEP_ALPHA_01"}}})
	earlyPayload := "EARLY_ALPHA_START\n" + strings.Repeat("alpha-evidence-line-0123456789abcdef\n", 140) + "EARLY_ALPHA_END\n"
	run, act1 := appendToolStep(t, st, run, 1, "call_early_alpha", "bash", earlyPayload, store.ActionStateAccepted, spec, 12000)
	run = commitMsgs(t, st, run, 2, store.StoredMessage{
		Role: model.RoleAssistant, Provider: spec.Provider, WireAPI: spec.WireAPI, Model: spec.Model,
		Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "Recorded early alpha."}}, Usage: &model.Usage{UncachedInputTokens: 16000},
	})
	run = appendTextTurn(t, st, run, 3, "beta turn", "beta reply", spec, 32000)
	run = appendTextTurn(t, st, run, 4, "buffer 1", "ack 1", spec, 48000)
	run = appendTextTurn(t, st, run, 5, "buffer 2", "ack 2", spec, 66000)
	run = commitMsgs(t, st, run, 6, store.StoredMessage{Role: model.RoleUser, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "Verify Level 1 masking active"}}})

	beforeDB := snapshotRawMessages(t, st, sess.ID)
	spy := &spyProvider{}
	builder, err := core.NewContextBuilder(core.ContextBuilderConfig{Store: st, SystemPrompt: "base system", Hooks: []core.ContextHook{eng}})
	noErr(t, err)
	built, err := builder.BuildWithResult(ctx, core.BuildRequestInput{Session: sess, Run: run, StepNo: 6, ModelSpec: spec, Provider: spy})
	noErr(t, err)
	if spy.calls.Load() != 0 || len(built.ExtraUsageRecords) != 0 {
		t.Fatalf("Tier 1 triggered model/usage calls: calls=%d extra=%d", spy.calls.Load(), len(built.ExtraUsageRecords))
	}

	var toolOut string
	for _, m := range built.Request.Messages {
		for _, blk := range m.Content {
			if blk.Type == model.BlockTypeToolResult && blk.ToolUseID == "call_early_alpha" {
				toolOut = blk.ToolOutput
			}
		}
	}
	if !strings.Contains(toolOut, "blob://"+act1.ID) || !strings.Contains(toolOut, "tool=bash") ||
		!strings.Contains(toolOut, fmt.Sprintf("original_bytes=%d", len(earlyPayload))) ||
		strings.Contains(toolOut, "EARLY_ALPHA_START") || strings.Contains(toolOut, "EARLY_ALPHA_END") {
		t.Fatalf("unexpected placeholder: %q", toolOut)
	}
	if !reflect.DeepEqual(beforeDB, snapshotRawMessages(t, st, sess.ID)) {
		t.Fatalf("messages table mutated during Tier 1 masking")
	}
}

func TestBuildContext_HysteresisBatchRestartAndCacheStability(t *testing.T) {
	ctx := t.Context()
	st, dbPath := openTestStore(t)
	eng, err := ctxmod.NewEngine(ctxmod.Config{Store: st, ProtectedTailMessages: 2, MaskHysteresisRatio: 0.85})
	noErr(t, err)
	spec := model.ModelSpec{Provider: "openai", WireAPI: model.WireAPIOpenAIResponses, Model: "gpt-100k", ContextWindow: 100000, MaxOutput: 4096}
	sess, run := createSessionAndRun(t, st)

	var acts [4]store.Action
	for i := range 4 {
		payload := fmt.Sprintf("SECRET_%d\n", i) + strings.Repeat("payload-chunk-0123456789abcdef\n", 800)
		run, acts[i] = appendToolStep(t, st, run, i+1, fmt.Sprintf("call_%d", i), "bash", payload, store.ActionStateAccepted, spec, 10000+int64(i)*10000)
	}
	run = appendTextTurn(t, st, run, 5, "trigger", "anchor-high", spec, 61000)

	stored, err := st.ListMessages(ctx, sess.ID)
	noErr(t, err)
	contrib1, err := eng.BuildContext(ctx, core.ContextHookInput{Session: sess, Run: run, StepNo: 6, ModelSpec: spec, StoredMessages: stored})
	noErr(t, err)
	ms1, err := eng.MaskState(ctx, sess.ID)
	noErr(t, err)
	if ms1.MaskedUpToSeq != 4 ||
		!strings.Contains(contrib1.Layer3Messages[1].Content[0].ToolOutput, "blob://"+acts[0].ID) ||
		!strings.Contains(contrib1.Layer3Messages[3].Content[0].ToolOutput, "blob://"+acts[1].ID) ||
		!strings.Contains(contrib1.Layer3Messages[5].Content[0].ToolOutput, "SECRET_2") {
		t.Fatalf("unexpected hysteresis batch state: watermark=%d", ms1.MaskedUpToSeq)
	}

	run = appendTextTurn(t, st, run, 6, "follow-up", "still below T1", spec, 54000)
	noErr(t, st.Close())
	st2, err := store.Open(dbPath)
	noErr(t, err)
	t.Cleanup(func() { _ = st2.Close() })
	eng2, err := ctxmod.NewEngine(ctxmod.Config{Store: st2, ProtectedTailMessages: 2, MaskHysteresisRatio: 0.85})
	noErr(t, err)
	stored2, err := st2.ListMessages(ctx, sess.ID)
	noErr(t, err)
	contrib2, err := eng2.BuildContext(ctx, core.ContextHookInput{Session: sess, Run: run, StepNo: 7, ModelSpec: spec, StoredMessages: stored2})
	noErr(t, err)
	if ms2, err := eng2.MaskState(ctx, sess.ID); err != nil || ms2.MaskedUpToSeq != ms1.MaskedUpToSeq {
		t.Fatalf("watermark drifted below T1 after restart: got %d want %d (err=%v)", ms2.MaskedUpToSeq, ms1.MaskedUpToSeq, err)
	}
	if contrib2.Layer3Messages[1].Content[0].ToolOutput != contrib1.Layer3Messages[1].Content[0].ToolOutput ||
		contrib2.Layer3Messages[3].Content[0].ToolOutput != contrib1.Layer3Messages[3].Content[0].ToolOutput {
		t.Fatalf("placeholder bytes changed across restart")
	}
}

func TestBuildContext_SafeBoundaryAndUnavailableBlobHandling(t *testing.T) {
	ctx := t.Context()
	st, _ := openTestStore(t)
	spec := model.ModelSpec{Provider: "openai", WireAPI: model.WireAPIOpenAICompletions, Model: "gpt-100k", ContextWindow: 100000, MaxOutput: 4096}
	sess, run := createSessionAndRun(t, st)

	_, acts, err := st.CommitAssistantStepActions(ctx, store.CommitStepActionsParams{
		RunID: run.ID, ExpectedEpoch: run.Epoch, StepNo: 1,
		Message: store.StoredMessage{
			Role: model.RoleAssistant, Provider: spec.Provider, WireAPI: spec.WireAPI, Model: spec.Model,
			Content: []model.ContentBlock{
				{Type: model.BlockTypeToolUse, ToolUseID: "tu_1", ToolName: "bash", ToolInput: json.RawMessage(`{}`)},
				{Type: model.BlockTypeToolUse, ToolUseID: "tu_2", ToolName: "bash", ToolInput: json.RawMessage(`{}`)},
			},
			Usage: &model.Usage{UncachedInputTokens: 20000},
		},
		Actions: []store.Action{{ToolUseID: "tu_1", ToolName: "bash", ArgsJSON: json.RawMessage(`{}`)}, {ToolUseID: "tu_2", ToolName: "bash", ArgsJSON: json.RawMessage(`{}`)}},
	})
	noErr(t, err)
	_, err = st.TransitionActionState(ctx, store.TransitionActionParams{ActionID: acts[0].ID, ExpectedEpoch: run.Epoch, ToState: store.ActionStateRunning})
	noErr(t, err)
	_, err = st.TransitionActionState(ctx, store.TransitionActionParams{ActionID: acts[0].ID, ExpectedEpoch: run.Epoch, ToState: store.ActionStateAccepted, ResultContent: strings.Repeat("a", 50000)})
	noErr(t, err)
	_, err = st.TransitionActionState(ctx, store.TransitionActionParams{ActionID: acts[1].ID, ExpectedEpoch: run.Epoch, ToState: store.ActionStateBlocked, ErrorMessage: "denied", ResultContent: strings.Repeat("b", 2000), ResultIsError: true})
	noErr(t, err)

	run = commitMsgs(t, st, run, 1,
		store.StoredMessage{Role: model.RoleToolResult, Content: []model.ContentBlock{{Type: model.BlockTypeToolResult, ToolUseID: "tu_1", ToolName: "bash", ToolOutput: strings.Repeat("a", 50000)}}},
		store.StoredMessage{Role: model.RoleToolResult, Content: []model.ContentBlock{{Type: model.BlockTypeToolResult, ToolUseID: "tu_2", ToolName: "bash", ToolOutput: strings.Repeat("b", 2000), IsError: true}}},
	)
	run = appendTextTurn(t, st, run, 2, "next", "done", spec, 62000)
	stored, err := st.ListMessages(ctx, sess.ID)
	noErr(t, err)

	engBlocked, err := ctxmod.NewEngine(ctxmod.Config{Store: st, ProtectedTailMessages: 3})
	noErr(t, err)
	if contrib, err := engBlocked.BuildContext(ctx, core.ContextHookInput{Session: sess, Run: run, ModelSpec: spec, StoredMessages: stored}); err != nil || contrib.Layer3Messages != nil {
		t.Fatalf("mid-pair cutoff should not mask: contrib=%+v err=%v", contrib, err)
	}

	engSafe, err := ctxmod.NewEngine(ctxmod.Config{Store: st, ProtectedTailMessages: 2})
	noErr(t, err)
	contrib, err := engSafe.BuildContext(ctx, core.ContextHookInput{Session: sess, Run: run, ModelSpec: spec, StoredMessages: stored})
	noErr(t, err)
	if ms, err := engSafe.MaskState(ctx, sess.ID); err != nil || ms.MaskedUpToSeq != 3 {
		t.Fatalf("safe watermark = (%d, %v), want 3", ms.MaskedUpToSeq, err)
	}
	if !strings.Contains(contrib.Layer3Messages[1].Content[0].ToolOutput, "blob://"+acts[0].ID) {
		t.Fatalf("ACCEPTED action missing blob ref: %q", contrib.Layer3Messages[1].Content[0].ToolOutput)
	}
	if blockedOut := contrib.Layer3Messages[2].Content[0].ToolOutput; strings.Contains(blockedOut, "blob://") || !strings.Contains(blockedOut, "ref=unavailable") {
		t.Fatalf("BLOCKED action must not emit blob:// pointer, got: %q", blockedOut)
	}
}

func TestBuildContext_ForkedSessionAndPersistedCompactionProjection(t *testing.T) {
	ctx := t.Context()
	st, _ := openTestStore(t)
	eng, err := ctxmod.NewEngine(ctxmod.Config{Store: st, ProtectedTailMessages: 2})
	noErr(t, err)
	spec := model.ModelSpec{Provider: "openai", WireAPI: model.WireAPIOpenAIResponses, Model: "gpt-100k", ContextWindow: 100000, MaxOutput: 4096}
	parentSess, parentRun := createSessionAndRun(t, st)
	parentRun, parentAct := appendToolStep(t, st, parentRun, 1, "call_p1", "read", strings.Repeat("parent-secret\n", 150), store.ActionStateAccepted, spec, 15000)
	_ = appendTextTurn(t, st, parentRun, 2, "u2", "a2", spec, 30000)

	childSess, err := st.ForkSession(ctx, store.ForkSessionParams{SourceSessionID: parentSess.ID, UpToSeq: 4})
	noErr(t, err)
	childRun, err := st.CreateRun(ctx, store.Run{SessionID: childSess.ID, Status: store.RunStatusRunning})
	noErr(t, err)
	childRun = appendTextTurn(t, st, childRun, 1, "child turn", "child high", spec, 65000)
	childMsgs, err := st.ListMessages(ctx, childSess.ID)
	noErr(t, err)

	contrib, err := eng.BuildContext(ctx, core.ContextHookInput{Session: childSess, Run: childRun, ModelSpec: spec, StoredMessages: childMsgs})
	noErr(t, err)
	if !strings.Contains(contrib.Layer3Messages[1].Content[0].ToolOutput, "blob://"+parentAct.ID) {
		t.Fatalf("forked child failed to resolve ancestor blob://%s, got %q", parentAct.ID, contrib.Layer3Messages[1].Content[0].ToolOutput)
	}
	_, err = eng.RecordCompaction(ctx, ctxmod.CompactionRecord{SessionID: childSess.ID, UpToSeq: 4, SummaryText: "## Goal\nAnchored summary up to seq 4"})
	noErr(t, err)
	compContrib, err := eng.BuildContext(ctx, core.ContextHookInput{Session: childSess, Run: childRun, ModelSpec: spec, StoredMessages: childMsgs})
	noErr(t, err)
	if compContrib.Layer2Summary != "## Goal\nAnchored summary up to seq 4" || len(compContrib.Layer3Messages) != 2 {
		t.Fatalf("unexpected compaction projection: summary=%q layer3Len=%d", compContrib.Layer2Summary, len(compContrib.Layer3Messages))
	}
}
