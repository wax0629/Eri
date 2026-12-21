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
	toolUseID, toolName, output string, state store.ActionState, isError bool, spec model.ModelSpec, promptTokens int64,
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
		ActionID: act.ID, ExpectedEpoch: run.Epoch, ToState: state, ResultContent: output, ResultIsError: isError,
	})
	noErr(t, err)
	run = commitMsgs(t, st, run, stepNo, store.StoredMessage{
		Role: model.RoleToolResult,
		Content: []model.ContentBlock{{
			Type: model.BlockTypeToolResult, ToolUseID: toolUseID, ToolName: toolName, ToolOutput: output, IsError: isError,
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

func findToolResult(msgs []model.Message, toolUseID string) string {
	for _, m := range msgs {
		for _, blk := range m.Content {
			if blk.Type == model.BlockTypeToolResult && blk.ToolUseID == toolUseID {
				return blk.ToolOutput
			}
		}
	}
	return ""
}

func TestMigrationsAndStatePersistence(t *testing.T) {
	ctx := t.Context()
	st, dbPath := openTestStore(t)
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)

	if _, err := ctxmod.NewEngine(ctxmod.Config{}); !errors.Is(err, ctxmod.ErrInvalidConfig) {
		t.Fatalf("nil store err = %v", err)
	}
	if _, err := ctxmod.NewEngine(ctxmod.Config{Store: st, Tier1TriggerRatio: 1.5}); !errors.Is(err, ctxmod.ErrInvalidConfig) {
		t.Fatalf("bad ratio err = %v", err)
	}

	eng, err := ctxmod.NewEngine(ctxmod.Config{Store: st, Clock: func() time.Time { return now }})
	noErr(t, err)
	if th := eng.Thresholds(model.ModelSpec{ContextWindow: 100000, MaxOutput: 4096}); th.T1Mask != 83404 || th.T2Compact != 83404 || th.Tier1ProtectedTailTokens != 20851 {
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
		SourceEstimatedTokens: 86000, Provider: "openai", WireAPI: model.WireAPIOpenAIResponses, Model: "gpt-test",
		Metadata: json.RawMessage(`{"modified_files":["a.go"],"read_files":["b.go"]}`),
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

func TestBuildContext_Tier1UnifiedTriggerAndTokenProtectedTail(t *testing.T) {
	ctx := t.Context()
	st, _ := openTestStore(t)
	eng, err := ctxmod.NewEngine(ctxmod.Config{Store: st})
	noErr(t, err)
	spec := model.ModelSpec{Provider: "openai", WireAPI: model.WireAPIOpenAICompletions, Model: "gpt-100k", ContextWindow: 100000, MaxOutput: 4096}
	sess, run := createSessionAndRun(t, st)

	run = commitMsgs(t, st, run, 1, store.StoredMessage{Role: model.RoleUser, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "Honor CONSTRAINT_KEEP_ALPHA_01"}}})
	earlyPayload := "EARLY_ALPHA_START\n" + strings.Repeat("alpha-evidence-line-0123456789abcdef\n", 140) + "EARLY_ALPHA_END\n"
	run, act1 := appendToolStep(t, st, run, 1, "call_early_alpha", "bash", earlyPayload, store.ActionStateAccepted, false, spec, 18000)
	run = appendTextTurn(t, st, run, 2, "turn 2", strings.Repeat("recent-context-block-0123456789abcdef\n", 1200), spec, 55000)
	run = appendTextTurn(t, st, run, 3, "turn 3", strings.Repeat("latest-reasoning-block-0123456789abcdef\n", 1200), spec, 84000)
	run = commitMsgs(t, st, run, 4, store.StoredMessage{Role: model.RoleUser, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "Verify Tier 1 masking"}}})

	beforeDB := snapshotRawMessages(t, st, sess.ID)
	spy := &spyProvider{}
	builder, err := core.NewContextBuilder(core.ContextBuilderConfig{Store: st, SystemPrompt: "base system", Hooks: []core.ContextHook{eng}})
	noErr(t, err)
	built, err := builder.BuildWithResult(ctx, core.BuildRequestInput{Session: sess, Run: run, StepNo: 4, ModelSpec: spec, Provider: spy})
	noErr(t, err)
	if spy.calls.Load() != 0 || len(built.ExtraUsageRecords) != 0 {
		t.Fatalf("Tier 1 triggered model/usage calls: calls=%d extra=%d", spy.calls.Load(), len(built.ExtraUsageRecords))
	}

	toolOut := findToolResult(built.Request.Messages, "call_early_alpha")
	if !strings.Contains(toolOut, "blob://"+act1.ID) || !strings.Contains(toolOut, "tool=bash") ||
		!strings.Contains(toolOut, "status=ok") || !strings.Contains(toolOut, fmt.Sprintf("original_bytes=%d", len(earlyPayload))) ||
		strings.Contains(toolOut, "EARLY_ALPHA_START") || strings.Contains(toolOut, "EARLY_ALPHA_END") {
		t.Fatalf("unexpected placeholder: %q", toolOut)
	}
	if !reflect.DeepEqual(beforeDB, snapshotRawMessages(t, st, sess.ID)) {
		t.Fatalf("messages table mutated during Tier 1 masking")
	}
}

func TestBuildContext_FullClearRestartAndLatestTurnFloor(t *testing.T) {
	ctx := t.Context()
	st, dbPath := openTestStore(t)
	eng, err := ctxmod.NewEngine(ctxmod.Config{Store: st})
	noErr(t, err)
	// 32K window: R_out=8000, B_safe=4000, T2=T1=20000, Tier1ProtectedTailTokens=5000.
	spec := model.ModelSpec{Provider: "openai", WireAPI: model.WireAPIOpenAIResponses, Model: "gpt-32k", ContextWindow: 32000, MaxOutput: 8192}
	sess, run := createSessionAndRun(t, st)

	var acts [4]store.Action
	for i := range 3 {
		payload := fmt.Sprintf("SECRET_%d\n", i) + strings.Repeat("payload-chunk-0123456789abcdef\n", 400)
		run, acts[i] = appendToolStep(t, st, run, i+1, fmt.Sprintf("call_%d", i), "bash", payload, store.ActionStateAccepted, false, spec, 6000+int64(i)*4000)
	}
	// Latest unconsumed tool result alone exceeds the 5000-token protected tail (~7750 tokens).
	freshPayload := "FRESH_UNCONSUMED\n" + strings.Repeat("fresh-chunk-0123456789abcdef\n", 1000)
	run, acts[3] = appendToolStep(t, st, run, 4, "call_3", "bash", freshPayload, store.ActionStateAccepted, false, spec, 21000)

	stored, err := st.ListMessages(ctx, sess.ID)
	noErr(t, err)
	contrib1, err := eng.BuildContext(ctx, core.ContextHookInput{Session: sess, Run: run, StepNo: 5, ModelSpec: spec, StoredMessages: stored})
	noErr(t, err)
	ms1, err := eng.MaskState(ctx, sess.ID)
	noErr(t, err)
	// One-shot full clear masks ALL 3 earlier tool outputs up to seq 6, while keeping latest [seq 7, seq 8] untouched.
	if ms1.MaskedUpToSeq != 6 ||
		!strings.Contains(findToolResult(contrib1.Layer3Messages, "call_0"), "blob://"+acts[0].ID) ||
		!strings.Contains(findToolResult(contrib1.Layer3Messages, "call_1"), "blob://"+acts[1].ID) ||
		!strings.Contains(findToolResult(contrib1.Layer3Messages, "call_2"), "blob://"+acts[2].ID) ||
		!strings.Contains(findToolResult(contrib1.Layer3Messages, "call_3"), "FRESH_UNCONSUMED") {
		t.Fatalf("unexpected full-clear / floor state: watermark=%d call3=%q", ms1.MaskedUpToSeq, findToolResult(contrib1.Layer3Messages, "call_3")[:min(80, len(findToolResult(contrib1.Layer3Messages, "call_3")))])
	}

	run = appendTextTurn(t, st, run, 5, "follow-up", "still below T1", spec, 12000)
	noErr(t, st.Close())
	st2, err := store.Open(dbPath)
	noErr(t, err)
	t.Cleanup(func() { _ = st2.Close() })
	eng2, err := ctxmod.NewEngine(ctxmod.Config{Store: st2})
	noErr(t, err)
	stored2, err := st2.ListMessages(ctx, sess.ID)
	noErr(t, err)
	contrib2, err := eng2.BuildContext(ctx, core.ContextHookInput{Session: sess, Run: run, StepNo: 6, ModelSpec: spec, StoredMessages: stored2})
	noErr(t, err)
	if ms2, err := eng2.MaskState(ctx, sess.ID); err != nil || ms2.MaskedUpToSeq != ms1.MaskedUpToSeq {
		t.Fatalf("watermark drifted below T1 after restart: got %d want %d (err=%v)", ms2.MaskedUpToSeq, ms1.MaskedUpToSeq, err)
	}
	for i := range 3 {
		id := fmt.Sprintf("call_%d", i)
		if findToolResult(contrib2.Layer3Messages, id) != findToolResult(contrib1.Layer3Messages, id) {
			t.Fatalf("placeholder bytes for %s changed across restart", id)
		}
	}
}

func TestBuildContext_MaskMinBytesErrorStatusAndUnreadableSkip(t *testing.T) {
	ctx := t.Context()
	st, _ := openTestStore(t)
	spec := model.ModelSpec{Provider: "openai", WireAPI: model.WireAPIOpenAICompletions, Model: "gpt-32k", ContextWindow: 32000, MaxOutput: 8192}
	sess, run := createSessionAndRun(t, st)

	longOK := "OK_SECRET\n" + strings.Repeat("a", 3000)
	longErr := "ERR_TRACE\n" + strings.Repeat("e", 3000)
	exact2KiBErr := strings.Repeat("s", ctxmod.DefaultMaskMinBytes)
	blockedBody := "BLOCKED_SECRET\n" + strings.Repeat("b", 3000)
	manualBody := "MANUAL_NOTE\n" + strings.Repeat("m", 3000)
	orphanBody := "ORPHAN_OUTPUT\n" + strings.Repeat("o", 3000)

	run, okAct := appendToolStep(t, st, run, 1, "tu_ok", "bash", longOK, store.ActionStateAccepted, false, spec, 4000)
	run, errAct := appendToolStep(t, st, run, 2, "tu_err_long", "bash", longErr, store.ActionStateAccepted, true, spec, 6000)
	run, _ = appendToolStep(t, st, run, 3, "tu_err_short", "bash", exact2KiBErr, store.ActionStateAccepted, true, spec, 8000)
	run, _ = appendToolStep(t, st, run, 4, "tu_blocked", "bash", blockedBody, store.ActionStateBlocked, true, spec, 10000)
	run, manualAct := appendToolStep(t, st, run, 5, "tu_manual", "bash", manualBody, store.ActionStateAccepted, false, spec, 12000)
	_, err := st.DB().Exec(`UPDATE actions SET result_metadata_json = '{"resolution_decision":"manual_accept"}' WHERE id = ?`, manualAct.ID)
	noErr(t, err)
	run = commitMsgs(t, st, run, 6,
		store.StoredMessage{Role: model.RoleToolResult, Content: []model.ContentBlock{{Type: model.BlockTypeToolResult, ToolUseID: "tu_orphan", ToolName: "bash", ToolOutput: orphanBody}}},
	)
	// Exceed 5000-token protected tail so all earlier steps fall before maxSafeSeq.
	run = appendTextTurn(t, st, run, 7, "tail-user", strings.Repeat("tail-content-0123456789\n", 1000), spec, 22000)
	stored, err := st.ListMessages(ctx, sess.ID)
	noErr(t, err)

	eng, err := ctxmod.NewEngine(ctxmod.Config{Store: st})
	noErr(t, err)
	contrib, err := eng.BuildContext(ctx, core.ContextHookInput{Session: sess, Run: run, ModelSpec: spec, StoredMessages: stored})
	noErr(t, err)

	if got := findToolResult(contrib.Layer3Messages, "tu_ok"); !strings.Contains(got, "status=ok") || !strings.Contains(got, "blob://"+okAct.ID) || strings.Contains(got, "OK_SECRET") {
		t.Fatalf("long ACCEPTED ok should be masked with status=ok: %q", got)
	}
	if got := findToolResult(contrib.Layer3Messages, "tu_err_long"); !strings.Contains(got, "status=error") || !strings.Contains(got, "blob://"+errAct.ID) || strings.Contains(got, "ERR_TRACE") {
		t.Fatalf("long ACCEPTED error (>2 KiB) should be masked with status=error: %q", got)
	}
	if got := findToolResult(contrib.Layer3Messages, "tu_err_short"); got != exact2KiBErr {
		t.Fatalf("short error (<=2 KiB) must stay verbatim, got len=%d", len(got))
	}
	if got := findToolResult(contrib.Layer3Messages, "tu_blocked"); got != blockedBody {
		t.Fatalf("BLOCKED action must be skipped verbatim (no masking), got: %q", got)
	}
	if got := findToolResult(contrib.Layer3Messages, "tu_manual"); got != manualBody {
		t.Fatalf("manually resolved action must be skipped verbatim, got: %q", got)
	}
	if got := findToolResult(contrib.Layer3Messages, "tu_orphan"); got != orphanBody {
		t.Fatalf("orphan tool_result without action must be skipped verbatim, got: %q", got)
	}
}

func TestBuildContext_EarlyTriggerRatioDebounceAndRelaxationNearT2(t *testing.T) {
	ctx := t.Context()
	st, _ := openTestStore(t)
	// 100K, MaxOutput=4096 -> T2=83404; ratio=0.80 -> T1=66723, MinReclaimTokens=5337.
	spec := model.ModelSpec{Provider: "openai", WireAPI: model.WireAPIOpenAIResponses, Model: "gpt-100k", ContextWindow: 100000, MaxOutput: 4096}
	eng, err := ctxmod.NewEngine(ctxmod.Config{Store: st, Tier1TriggerRatio: 0.80, Tier1ProtectedTailTokens: 2000})
	noErr(t, err)
	sess, run := createSessionAndRun(t, st)

	// ~1500 reclaimable tokens (< MinReclaimTokens 5337).
	run, act := appendToolStep(t, st, run, 1, "tu_modest", "bash", strings.Repeat("m", 6000), store.ActionStateAccepted, false, spec, 20000)
	run = appendTextTurn(t, st, run, 2, "mid", strings.Repeat("t", 10000), spec, 68000)

	stored, err := st.ListMessages(ctx, sess.ID)
	noErr(t, err)
	contrib, err := eng.BuildContext(ctx, core.ContextHookInput{Session: sess, Run: run, ModelSpec: spec, StoredMessages: stored})
	noErr(t, err)
	if ms, err := eng.MaskState(ctx, sess.ID); err != nil || ms.MaskedUpToSeq != 0 || contrib.Layer3Messages != nil {
		t.Fatalf("debounce should skip small reclaim far from T2: watermark=%d err=%v", ms.MaskedUpToSeq, err)
	}

	// Now approach T2 (gap < 1500 reclaimable): debounce relaxes and triggers full clear-out.
	run = appendTextTurn(t, st, run, 3, "near-t2", strings.Repeat("z", 10000), spec, 82500)
	stored2, err := st.ListMessages(ctx, sess.ID)
	noErr(t, err)
	contrib2, err := eng.BuildContext(ctx, core.ContextHookInput{Session: sess, Run: run, ModelSpec: spec, StoredMessages: stored2})
	noErr(t, err)
	if ms, err := eng.MaskState(ctx, sess.ID); err != nil || ms.MaskedUpToSeq == 0 ||
		!strings.Contains(findToolResult(contrib2.Layer3Messages, "tu_modest"), "blob://"+act.ID) {
		t.Fatalf("debounce should relax near T2 and mask tu_modest: watermark=%d err=%v", ms.MaskedUpToSeq, err)
	}
}

func TestBuildContext_ForkedSessionAndPersistedCompactionProjection(t *testing.T) {
	ctx := t.Context()
	st, _ := openTestStore(t)
	eng, err := ctxmod.NewEngine(ctxmod.Config{Store: st, Tier1ProtectedTailTokens: 1000})
	noErr(t, err)
	spec := model.ModelSpec{Provider: "openai", WireAPI: model.WireAPIOpenAIResponses, Model: "gpt-32k", ContextWindow: 32000, MaxOutput: 8192}
	parentSess, parentRun := createSessionAndRun(t, st)
	parentRun, parentAct := appendToolStep(t, st, parentRun, 1, "call_p1", "read", strings.Repeat("parent-secret\n", 250), store.ActionStateAccepted, false, spec, 10000)
	_ = appendTextTurn(t, st, parentRun, 2, "u2", "a2", spec, 14000)

	childSess, err := st.ForkSession(ctx, store.ForkSessionParams{SourceSessionID: parentSess.ID, UpToSeq: 4})
	noErr(t, err)
	childRun, err := st.CreateRun(ctx, store.Run{SessionID: childSess.ID, Status: store.RunStatusRunning})
	noErr(t, err)
	childRun = appendTextTurn(t, st, childRun, 1, "child turn", strings.Repeat("child-tail\n", 600), spec, 21000)
	childMsgs, err := st.ListMessages(ctx, childSess.ID)
	noErr(t, err)

	contrib, err := eng.BuildContext(ctx, core.ContextHookInput{Session: childSess, Run: childRun, ModelSpec: spec, StoredMessages: childMsgs})
	noErr(t, err)
	if !strings.Contains(findToolResult(contrib.Layer3Messages, "call_p1"), "blob://"+parentAct.ID) {
		t.Fatalf("forked child failed to resolve ancestor blob://%s, got %q", parentAct.ID, findToolResult(contrib.Layer3Messages, "call_p1"))
	}
	_, err = eng.RecordCompaction(ctx, ctxmod.CompactionRecord{SessionID: childSess.ID, UpToSeq: 4, SummaryText: "## Goal\nAnchored summary up to seq 4"})
	noErr(t, err)
	compContrib, err := eng.BuildContext(ctx, core.ContextHookInput{Session: childSess, Run: childRun, ModelSpec: spec, StoredMessages: childMsgs})
	noErr(t, err)
	if compContrib.Layer2Summary != "## Goal\nAnchored summary up to seq 4" || len(compContrib.Layer3Messages) != 2 {
		t.Fatalf("unexpected compaction projection: summary=%q layer3Len=%d", compContrib.Layer2Summary, len(compContrib.Layer3Messages))
	}
}
