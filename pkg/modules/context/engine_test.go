package context_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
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

type filterHook struct{ dropSubstr string }

func (h filterHook) BuildContext(_ context.Context, in core.ContextHookInput) (core.ContextContribution, error) {
	out := make([]model.Message, 0, len(in.Messages))
	for _, m := range in.Messages {
		drop := false
		for _, blk := range m.Content {
			if strings.Contains(blk.Text, h.dropSubstr) {
				drop = true
				break
			}
		}
		if !drop {
			out = append(out, m)
		}
	}
	return core.ContextContribution{Layer3Messages: out}, nil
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

func finishRun(t *testing.T, st *store.Store, run store.Run) {
	t.Helper()
	_, err := st.CommitRunStep(t.Context(), store.CommitRunStepParams{RunID: run.ID, ExpectedEpoch: run.Epoch, ToStatus: store.RunStatusCompleted})
	noErr(t, err)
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
	if gotMask, err := roEng.MaskState(ctx, sess.ID); err != nil || gotMask.MaskedUpToSeq != 12 {
		t.Fatalf("read-only MaskState = (%+v, %v)", gotMask, err)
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

func TestBuildContext_FullClearRestartAndSteerFloor(t *testing.T) {
	ctx := t.Context()
	st, dbPath := openTestStore(t)
	eng, err := ctxmod.NewEngine(ctxmod.Config{Store: st})
	noErr(t, err)
	spec := model.ModelSpec{Provider: "openai", WireAPI: model.WireAPIOpenAIResponses, Model: "gpt-32k", ContextWindow: 32000, MaxOutput: 8192}
	sess, run := createSessionAndRun(t, st)

	var acts [4]store.Action
	for i := range 3 {
		payload := fmt.Sprintf("SECRET_%d\n", i) + strings.Repeat("payload-chunk-0123456789abcdef\n", 400)
		run, acts[i] = appendToolStep(t, st, run, i+1, fmt.Sprintf("call_%d", i), "bash", payload, store.ActionStateAccepted, false, spec, 6000+int64(i)*4000)
	}
	freshPayload := "FRESH_UNCONSUMED\n" + strings.Repeat("fresh-chunk-0123456789abcdef\n", 1000)
	run, acts[3] = appendToolStep(t, st, run, 4, "call_3", "bash", freshPayload, store.ActionStateAccepted, false, spec, 21000)
	// Inject steer -> aborted stream -> user retry after unconsumed tool_result (P1-1 regression).
	run = commitMsgs(t, st, run, 4,
		store.StoredMessage{Role: model.RoleUser, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "steer: focus on errors"}}},
		store.StoredMessage{Role: model.RoleAssistant, StopReason: model.StopReasonAborted, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "interrupted"}}},
		store.StoredMessage{Role: model.RoleUser, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "retry please"}}},
	)

	stored, err := st.ListMessages(ctx, sess.ID)
	noErr(t, err)
	contrib1, err := eng.BuildContext(ctx, core.ContextHookInput{Session: sess, Run: run, StepNo: 5, ModelSpec: spec, StoredMessages: stored})
	noErr(t, err)
	ms1, err := eng.MaskState(ctx, sess.ID)
	noErr(t, err)
	if ms1.MaskedUpToSeq != 6 ||
		!strings.Contains(findToolResult(contrib1.Layer3Messages, "call_0"), "blob://"+acts[0].ID) ||
		!strings.Contains(findToolResult(contrib1.Layer3Messages, "call_1"), "blob://"+acts[1].ID) ||
		!strings.Contains(findToolResult(contrib1.Layer3Messages, "call_2"), "blob://"+acts[2].ID) ||
		findToolResult(contrib1.Layer3Messages, "call_3") != freshPayload {
		t.Fatalf("unexpected full-clear / steer-floor state: watermark=%d call3Len=%d", ms1.MaskedUpToSeq, len(findToolResult(contrib1.Layer3Messages, "call_3")))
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
		if id := fmt.Sprintf("call_%d", i); findToolResult(contrib2.Layer3Messages, id) != findToolResult(contrib1.Layer3Messages, id) {
			t.Fatalf("placeholder bytes for %s changed across restart", id)
		}
	}
}

func TestBuildContext_MaskMinBytesErrorStatusUnreadableAndOrphanReuse(t *testing.T) {
	ctx := t.Context()
	st, _ := openTestStore(t)
	spec := model.ModelSpec{Provider: "openai", WireAPI: model.WireAPIOpenAICompletions, Model: "gpt-32k", ContextWindow: 32000, MaxOutput: 8192}
	sess, run := createSessionAndRun(t, st)

	longOK := "OK_SECRET\n" + strings.Repeat("a", 3000)
	longErr := "ERR_TRACE\n" + strings.Repeat("e", 3000)
	exact2KiBErr := strings.Repeat("s", ctxmod.DefaultMaskMinBytes)
	blockedBody := "BLOCKED_SECRET\n" + strings.Repeat("b", 3000)
	manualBody := "MANUAL_NOTE\n" + strings.Repeat("m", 3000)
	orphanReuseBody := "ORPHAN_REUSE\n" + strings.Repeat("o", 3000)

	run, okAct := appendToolStep(t, st, run, 1, "tu_ok", "bash", longOK, store.ActionStateAccepted, false, spec, 4000)
	run, errAct := appendToolStep(t, st, run, 2, "tu_err_long", "bash", longErr, store.ActionStateAccepted, true, spec, 6000)
	run, _ = appendToolStep(t, st, run, 3, "tu_err_short", "bash", exact2KiBErr, store.ActionStateAccepted, true, spec, 8000)
	run, _ = appendToolStep(t, st, run, 4, "tu_blocked", "bash", blockedBody, store.ActionStateBlocked, true, spec, 10000)
	run, manualAct := appendToolStep(t, st, run, 5, "tu_manual", "bash", manualBody, store.ActionStateAccepted, false, spec, 12000)
	_, err := st.DB().Exec(`UPDATE actions SET result_metadata_json = '{"resolution_decision":"manual_accept"}' WHERE id = ?`, manualAct.ID)
	noErr(t, err)

	// New Run orphan tool_result reusing historical ToolUseID "tu_ok" (P2-2 regression).
	finishRun(t, st, run)
	run2, err := st.CreateRun(ctx, store.Run{SessionID: sess.ID, Status: store.RunStatusRunning})
	noErr(t, err)
	run2 = commitMsgs(t, st, run2, 1,
		store.StoredMessage{Role: model.RoleToolResult, Content: []model.ContentBlock{{Type: model.BlockTypeToolResult, ToolUseID: "tu_ok", ToolName: "bash", ToolOutput: orphanReuseBody}}},
	)
	run2 = appendTextTurn(t, st, run2, 2, "tail-user", strings.Repeat("tail-content-0123456789\n", 1000), spec, 22000)
	stored, err := st.ListMessages(ctx, sess.ID)
	noErr(t, err)

	eng, err := ctxmod.NewEngine(ctxmod.Config{Store: st})
	noErr(t, err)
	contrib, err := eng.BuildContext(ctx, core.ContextHookInput{Session: sess, Run: run2, ModelSpec: spec, StoredMessages: stored})
	noErr(t, err)

	if got := contrib.Layer3Messages[1].Content[0].ToolOutput; !strings.Contains(got, "status=ok") || !strings.Contains(got, "blob://"+okAct.ID) || strings.Contains(got, "OK_SECRET") {
		t.Fatalf("long ACCEPTED ok should be masked with status=ok: %q", got)
	}
	if got := findToolResult(contrib.Layer3Messages, "tu_err_long"); !strings.Contains(got, "status=error") || !strings.Contains(got, "blob://"+errAct.ID) || strings.Contains(got, "ERR_TRACE") {
		t.Fatalf("long ACCEPTED error (>2 KiB) should be masked with status=error: %q", got)
	}
	if got := findToolResult(contrib.Layer3Messages, "tu_err_short"); got != exact2KiBErr {
		t.Fatalf("short error (<=2 KiB) must stay verbatim, got len=%d", len(got))
	}
	if got := findToolResult(contrib.Layer3Messages, "tu_blocked"); got != blockedBody {
		t.Fatalf("BLOCKED action must be skipped verbatim, got: %q", got)
	}
	if got := findToolResult(contrib.Layer3Messages, "tu_manual"); got != manualBody {
		t.Fatalf("manually resolved action must be skipped verbatim, got: %q", got)
	}
	if got := contrib.Layer3Messages[10].Content[0].ToolOutput; got != orphanReuseBody {
		t.Fatalf("orphan tool_result reusing old ToolUseID must not match old action: %q", got)
	}
}

func TestBuildContext_EarlyTriggerRatioDebounceAndRelaxationNearT2(t *testing.T) {
	ctx := t.Context()
	st, _ := openTestStore(t)
	spec := model.ModelSpec{Provider: "openai", WireAPI: model.WireAPIOpenAIResponses, Model: "gpt-100k", ContextWindow: 100000, MaxOutput: 4096}
	eng, err := ctxmod.NewEngine(ctxmod.Config{Store: st, Tier1TriggerRatio: 0.80, Tier1ProtectedTailTokens: 2000})
	noErr(t, err)
	th := eng.Thresholds(spec)
	sess, run := createSessionAndRun(t, st)

	run, act := appendToolStep(t, st, run, 1, "tu_modest", "bash", strings.Repeat("m", 6000), store.ActionStateAccepted, false, spec, 20000)
	run = appendTextTurn(t, st, run, 2, "mid", strings.Repeat("t", 10000), spec, 68000)

	stored, err := st.ListMessages(ctx, sess.ID)
	noErr(t, err)
	contrib, err := eng.BuildContext(ctx, core.ContextHookInput{Session: sess, Run: run, ModelSpec: spec, StoredMessages: stored})
	noErr(t, err)
	if ms, err := eng.MaskState(ctx, sess.ID); err != nil || ms.MaskedUpToSeq != 0 || contrib.Layer3Messages != nil {
		t.Fatalf("debounce should skip small reclaim far from T2: watermark=%d err=%v", ms.MaskedUpToSeq, err)
	}

	// Strictly below T2 (80000 + ~2508 = ~82508 < 83404) so near-T2 relaxation is genuinely exercised (P3-2).
	run = appendTextTurn(t, st, run, 3, "near-t2", strings.Repeat("z", 10000), spec, 80000)
	stored2, err := st.ListMessages(ctx, sess.ID)
	noErr(t, err)
	estCheck := ctxmod.EstimateInputTokens(ctxmod.EstimateInput{ModelSpec: spec, StoredMessages: stored2})
	if estCheck.Tokens < th.T1Mask || estCheck.Tokens >= th.T2Compact {
		t.Fatalf("fixture must sit strictly in [T1, T2): est=%d T1=%d T2=%d", estCheck.Tokens, th.T1Mask, th.T2Compact)
	}
	contrib2, err := eng.BuildContext(ctx, core.ContextHookInput{Session: sess, Run: run, ModelSpec: spec, StoredMessages: stored2})
	noErr(t, err)
	if ms, err := eng.MaskState(ctx, sess.ID); err != nil || ms.MaskedUpToSeq == 0 ||
		!strings.Contains(findToolResult(contrib2.Layer3Messages, "tu_modest"), "blob://"+act.ID) {
		t.Fatalf("debounce should relax near T2 and mask tu_modest: watermark=%d err=%v", ms.MaskedUpToSeq, err)
	}
}

func TestBuildContext_ForkLineageOwnershipAndCompactionProjection(t *testing.T) {
	ctx := t.Context()
	st, _ := openTestStore(t)
	eng, err := ctxmod.NewEngine(ctxmod.Config{Store: st, Tier1ProtectedTailTokens: 1000, MaskMinBytes: 32})
	noErr(t, err)
	spec := model.ModelSpec{Provider: "openai", WireAPI: model.WireAPIOpenAIResponses, Model: "gpt-32k", ContextWindow: 32000, MaxOutput: 8192}
	parentSess, parentRun := createSessionAndRun(t, st)
	parentRun, parentAct := appendToolStep(t, st, parentRun, 1, "call_p1", "read", strings.Repeat("parent-secret\n", 250), store.ActionStateAccepted, false, spec, 10000)

	// Fork with inflated UpToSeq=4 while parent only has seq 1..2 (P1-2 regression).
	childSess, err := st.ForkSession(ctx, store.ForkSessionParams{SourceSessionID: parentSess.ID, UpToSeq: 4})
	noErr(t, err)
	// Parent later produces seq 3..4 with an ACCEPTED action under "call_post".
	_, parentPostAct := appendToolStep(t, st, parentRun, 2, "call_post", "bash", strings.Repeat("PARENT_POST_SECRET\n", 40), store.ActionStateAccepted, false, spec, 12000)

	// Child independently produces seq 3..4 with same ToolUseID "call_post" but truncated/no action.
	childRun, err := st.CreateRun(ctx, store.Run{SessionID: childSess.ID, Status: store.RunStatusRunning})
	noErr(t, err)
	childTruncOut := strings.Repeat("CHILD_TRUNCATED_ERR\n", 10)
	childRun = commitMsgs(t, st, childRun, 2,
		store.StoredMessage{Role: model.RoleAssistant, Content: []model.ContentBlock{{Type: model.BlockTypeToolUse, ToolUseID: "call_post", ToolName: "bash", ToolInput: json.RawMessage(`{"cmd":"ls"}`)}}},
		store.StoredMessage{Role: model.RoleToolResult, Content: []model.ContentBlock{{Type: model.BlockTypeToolResult, ToolUseID: "call_post", ToolName: "bash", ToolOutput: childTruncOut, IsError: true}}},
	)
	childRun = appendTextTurn(t, st, childRun, 3, "child tail", strings.Repeat("tail\n", 600), spec, 21000)
	childMsgs, err := st.ListMessages(ctx, childSess.ID)
	noErr(t, err)

	contrib, err := eng.BuildContext(ctx, core.ContextHookInput{Session: childSess, Run: childRun, ModelSpec: spec, StoredMessages: childMsgs})
	noErr(t, err)
	if !strings.Contains(findToolResult(contrib.Layer3Messages, "call_p1"), "blob://"+parentAct.ID) {
		t.Fatalf("child failed to resolve legitimate inherited blob://%s", parentAct.ID)
	}
	if got := findToolResult(contrib.Layer3Messages, "call_post"); got != childTruncOut || strings.Contains(got, parentPostAct.ID) {
		t.Fatalf("child leaked post-fork parent action pointer %s: %q", parentPostAct.ID, got)
	}

	// Grandchild forked from child must likewise never claim parentPostAct.
	grandSess, err := st.ForkSession(ctx, store.ForkSessionParams{SourceSessionID: childSess.ID, UpToSeq: 4})
	noErr(t, err)
	grandRun, err := st.CreateRun(ctx, store.Run{SessionID: grandSess.ID, Status: store.RunStatusRunning})
	noErr(t, err)
	grandRun = appendTextTurn(t, st, grandRun, 1, "grand tail", strings.Repeat("grand\n", 600), spec, 21000)
	grandMsgs, err := st.ListMessages(ctx, grandSess.ID)
	noErr(t, err)
	grandContrib, err := eng.BuildContext(ctx, core.ContextHookInput{Session: grandSess, Run: grandRun, ModelSpec: spec, StoredMessages: grandMsgs})
	noErr(t, err)
	if !strings.Contains(findToolResult(grandContrib.Layer3Messages, "call_p1"), "blob://"+parentAct.ID) {
		t.Fatalf("grandchild failed to resolve legitimate inherited blob://%s", parentAct.ID)
	}
	if got := findToolResult(grandContrib.Layer3Messages, "call_post"); got != childTruncOut || strings.Contains(got, parentPostAct.ID) {
		t.Fatalf("grandchild leaked post-fork parent action pointer %s: %q", parentPostAct.ID, got)
	}

	_, err = eng.RecordCompaction(ctx, ctxmod.CompactionRecord{SessionID: childSess.ID, UpToSeq: 4, SummaryText: "## Goal\nAnchored summary up to seq 4"})
	noErr(t, err)
	compContrib, err := eng.BuildContext(ctx, core.ContextHookInput{Session: childSess, Run: childRun, ModelSpec: spec, StoredMessages: childMsgs})
	noErr(t, err)
	if compContrib.Layer2Summary != "## Goal\nAnchored summary up to seq 4" || len(compContrib.Layer3Messages) != 2 {
		t.Fatalf("unexpected compaction projection: summary=%q layer3Len=%d", compContrib.Layer2Summary, len(compContrib.Layer3Messages))
	}
}

func TestBuildContext_UpstreamHookMultiAdvanceLayer1ConcurrencyAndIdempotency(t *testing.T) {
	ctx := t.Context()
	spec32 := model.ModelSpec{Provider: "openai", WireAPI: model.WireAPIOpenAIResponses, Model: "gpt-32k", ContextWindow: 32000, MaxOutput: 8192}

	t.Run("upstream_filtered_messages_returns_error", func(t *testing.T) {
		st, _ := openTestStore(t)
		eng, err := ctxmod.NewEngine(ctxmod.Config{Store: st})
		noErr(t, err)
		sess, run := createSessionAndRun(t, st)
		run = commitMsgs(t, st, run, 1, store.StoredMessage{Role: model.RoleUser, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "MUST_BE_FILTERED"}}})
		run = appendTextTurn(t, st, run, 2, "keep", "ok", spec32, 21000)
		builder, err := core.NewContextBuilder(core.ContextBuilderConfig{Store: st, Hooks: []core.ContextHook{filterHook{dropSubstr: "MUST_BE_FILTERED"}, eng}})
		noErr(t, err)
		if _, err := builder.BuildWithResult(ctx, core.BuildRequestInput{Session: sess, Run: run, StepNo: 3, ModelSpec: spec32}); !errors.Is(err, ctxmod.ErrInvalidInput) {
			t.Fatalf("expected ErrInvalidInput on length-changing upstream hook, got %v", err)
		}
	})

	t.Run("multi_advance_watermark_does_not_double_subtract_after_reopen", func(t *testing.T) {
		st, dbPath := openTestStore(t)
		eng, err := ctxmod.NewEngine(ctxmod.Config{Store: st, Tier1ProtectedTailTokens: 200})
		noErr(t, err)
		sess, run := createSessionAndRun(t, st)
		run, _ = appendToolStep(t, st, run, 1, "c1", "bash", strings.Repeat("1", 12000), store.ActionStateAccepted, false, spec32, 20500)
		run = appendTextTurn(t, st, run, 2, "u1", strings.Repeat("a", 1200), spec32, 20500)
		stored, err := st.ListMessages(ctx, sess.ID)
		noErr(t, err)
		_, err = eng.BuildContext(ctx, core.ContextHookInput{Session: sess, Run: run, ModelSpec: spec32, StoredMessages: stored})
		noErr(t, err)
		// Anchor at seq 10 already reflects c1 (3000 tok) masked; advancing watermark to 6 masks c2 (~980 tok).
		// With 1500 tok post-anchor delta, true est is ~20728 >= 20000 (old bug double-subtracted c1 -> ~17748).
		run, _ = appendToolStep(t, st, run, 3, "c2", "bash", strings.Repeat("2", 4096), store.ActionStateAccepted, false, spec32, 20200)
		run, act3 := appendToolStep(t, st, run, 4, "c3", "bash", strings.Repeat("3", 4096), store.ActionStateAccepted, false, spec32, 20200)
		run = appendTextTurn(t, st, run, 5, "u2", strings.Repeat("b", 6000), spec32, 20200)
		_, err = eng.AdvanceMaskWatermark(ctx, sess.ID, 6)
		noErr(t, err)
		noErr(t, st.Close())

		st2, err := store.Open(dbPath)
		noErr(t, err)
		t.Cleanup(func() { _ = st2.Close() })
		eng2, err := ctxmod.NewEngine(ctxmod.Config{Store: st2, Tier1ProtectedTailTokens: 200})
		noErr(t, err)
		stored2, err := st2.ListMessages(ctx, sess.ID)
		noErr(t, err)
		contrib, err := eng2.BuildContext(ctx, core.ContextHookInput{Session: sess, Run: run, ModelSpec: spec32, StoredMessages: stored2})
		noErr(t, err)
		if !strings.Contains(findToolResult(contrib.Layer3Messages, "c3"), "blob://"+act3.ID) {
			t.Fatalf("third tool result missed due to double subtraction: %q", findToolResult(contrib.Layer3Messages, "c3"))
		}
	})

	t.Run("same_model_tool_profile_switch_accounts_layer1_delta", func(t *testing.T) {
		st, _ := openTestStore(t)
		spec100 := model.ModelSpec{Provider: "openai", WireAPI: model.WireAPIOpenAIResponses, Model: "gpt-100k", ContextWindow: 100000, MaxOutput: 4096}
		eng, err := ctxmod.NewEngine(ctxmod.Config{Store: st, Tier1ProtectedTailTokens: 500})
		noErr(t, err)
		sess, err := st.CreateSession(ctx, store.Session{Title: "prof", ActiveModel: "openai/gpt-100k"})
		noErr(t, err)
		runRO, err := st.CreateRun(ctx, store.Run{SessionID: sess.ID, ToolProfile: "readonly", Status: store.RunStatusRunning})
		noErr(t, err)
		roTools := []model.ToolDefinition{{Name: "read", Description: "read file", Parameters: json.RawMessage(`{}`)}}
		runRO = commitMsgs(t, st, runRO, 1, store.StoredMessage{Role: model.RoleUser, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "inspect"}}})
		stored1, err := st.ListMessages(ctx, sess.ID)
		noErr(t, err)
		_, err = eng.BuildContext(ctx, core.ContextHookInput{Session: sess, Run: runRO, ModelSpec: spec100, Tools: roTools, StoredMessages: stored1})
		noErr(t, err)
		runRO, act1 := appendToolStep(t, st, runRO, 1, "c_ro", "read", strings.Repeat("r", 4000), store.ActionStateAccepted, false, spec100, 79500)
		runRO = appendTextTurn(t, st, runRO, 2, "u", strings.Repeat("t", 2400), spec100, 80000)
		finishRun(t, st, runRO)

		runFull, err := st.CreateRun(ctx, store.Run{SessionID: sess.ID, ToolProfile: "full", Status: store.RunStatusRunning})
		noErr(t, err)
		fullTools := []model.ToolDefinition{roTools[0], {Name: "bash", Description: strings.Repeat("tool-schema-doc ", 1200), Parameters: json.RawMessage(`{"type":"object"}`)}}
		stored2, err := st.ListMessages(ctx, sess.ID)
		noErr(t, err)
		contrib, err := eng.BuildContext(ctx, core.ContextHookInput{Session: sess, Run: runFull, ModelSpec: spec100, Tools: fullTools, StoredMessages: stored2})
		noErr(t, err)
		if !strings.Contains(findToolResult(contrib.Layer3Messages, "c_ro"), "blob://"+act1.ID) {
			t.Fatalf("Layer 1 tool growth (+19KB) should cross T1=83404 and mask c_ro")
		}
	})

	t.Run("concurrent_snapshots_honor_persisted_watermark_and_idempotency", func(t *testing.T) {
		st, _ := openTestStore(t)
		eng, err := ctxmod.NewEngine(ctxmod.Config{Store: st, Tier1ProtectedTailTokens: 200, MaskMinBytes: 32})
		noErr(t, err)
		sess, run := createSessionAndRun(t, st)
		var acts [2]store.Action
		run, acts[0] = appendToolStep(t, st, run, 1, "cc1", "bash", strings.Repeat("x", 4096), store.ActionStateAccepted, false, spec32, 12000)
		run, acts[1] = appendToolStep(t, st, run, 2, "cc2", "bash", strings.Repeat("y", 4096), store.ActionStateAccepted, false, spec32, 21000)
		snapOld, err := st.ListMessages(ctx, sess.ID)
		noErr(t, err)
		run = appendTextTurn(t, st, run, 3, "next", strings.Repeat("z", 1200), spec32, 21000)
		snapNew, err := st.ListMessages(ctx, sess.ID)
		noErr(t, err)

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _ = eng.BuildContext(ctx, core.ContextHookInput{Session: sess, Run: run, ModelSpec: spec32, StoredMessages: snapNew})
		}()
		go func() {
			defer wg.Done()
			_, _ = eng.BuildContext(ctx, core.ContextHookInput{Session: sess, Run: run, ModelSpec: spec32, StoredMessages: snapOld})
		}()
		wg.Wait()
		if ms, err := eng.MaskState(ctx, sess.ID); err != nil || ms.MaskedUpToSeq != 4 {
			t.Fatalf("expected persisted watermark 4, got (%d, %v)", ms.MaskedUpToSeq, err)
		}

		// Stale snapshot run after watermark=4 must project cc2 masked, and repeating projection stays idempotent (P2-3, P2-4).
		first, err := eng.BuildContext(ctx, core.ContextHookInput{Session: sess, Run: run, ModelSpec: spec32, StoredMessages: snapOld})
		noErr(t, err)
		wantPlaceholder := findToolResult(first.Layer3Messages, "cc1")
		if !strings.Contains(wantPlaceholder, "original_bytes=4096") || !strings.Contains(findToolResult(first.Layer3Messages, "cc2"), "blob://"+acts[1].ID) {
			t.Fatalf("unexpected projection after persisted watermark=4: cc1=%q cc2=%q", wantPlaceholder, findToolResult(first.Layer3Messages, "cc2"))
		}
		second, err := eng.BuildContext(ctx, core.ContextHookInput{Session: sess, Run: run, ModelSpec: spec32, StoredMessages: snapOld, Messages: first.Layer3Messages})
		noErr(t, err)
		if second.Layer3Messages != nil {
			if got := findToolResult(second.Layer3Messages, "cc1"); got != wantPlaceholder {
				t.Fatalf("repeated projection mutated placeholder: got %q want %q", got, wantPlaceholder)
			}
		}
	})

	t.Run("forked_child_inherits_ancestor_layer1_and_mask_baselines", func(t *testing.T) {
		st, _ := openTestStore(t)
		spec100 := model.ModelSpec{Provider: "openai", WireAPI: model.WireAPIOpenAIResponses, Model: "gpt-100k", ContextWindow: 100000, MaxOutput: 4096}
		eng, err := ctxmod.NewEngine(ctxmod.Config{Store: st, Tier1ProtectedTailTokens: 200})
		noErr(t, err)

		// Fork Layer 1 delta: parent runs readonly, child switches to full (+19KB tools) on first step.
		pSess, err := st.CreateSession(ctx, store.Session{Title: "p-l1", ActiveModel: "openai/gpt-100k"})
		noErr(t, err)
		pRun, err := st.CreateRun(ctx, store.Run{SessionID: pSess.ID, ToolProfile: "readonly", Status: store.RunStatusRunning})
		noErr(t, err)
		roTools := []model.ToolDefinition{{Name: "read", Description: "read file", Parameters: json.RawMessage(`{}`)}}
		pRun = commitMsgs(t, st, pRun, 1, store.StoredMessage{Role: model.RoleUser, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "inspect"}}})
		pStored1, err := st.ListMessages(ctx, pSess.ID)
		noErr(t, err)
		_, err = eng.BuildContext(ctx, core.ContextHookInput{Session: pSess, Run: pRun, ModelSpec: spec100, Tools: roTools, StoredMessages: pStored1})
		noErr(t, err)
		pRun, pAct := appendToolStep(t, st, pRun, 1, "c_fork_ro", "read", strings.Repeat("r", 4000), store.ActionStateAccepted, false, spec100, 79500)
		pRun = appendTextTurn(t, st, pRun, 2, "u", strings.Repeat("t", 2400), spec100, 80000)
		finishRun(t, st, pRun)

		cSess, err := st.ForkSession(ctx, store.ForkSessionParams{SourceSessionID: pSess.ID, UpToSeq: 5})
		noErr(t, err)
		cRun, err := st.CreateRun(ctx, store.Run{SessionID: cSess.ID, ToolProfile: "full", Status: store.RunStatusRunning})
		noErr(t, err)
		fullTools := []model.ToolDefinition{roTools[0], {Name: "bash", Description: strings.Repeat("tool-schema-doc ", 1200), Parameters: json.RawMessage(`{"type":"object"}`)}}
		cMsgs, err := st.ListMessages(ctx, cSess.ID)
		noErr(t, err)
		contribL1, err := eng.BuildContext(ctx, core.ContextHookInput{Session: cSess, Run: cRun, ModelSpec: spec100, Tools: fullTools, StoredMessages: cMsgs})
		noErr(t, err)
		if !strings.Contains(findToolResult(contribL1.Layer3Messages, "c_fork_ro"), "blob://"+pAct.ID) {
			t.Fatalf("forked child missed parent Layer 1 delta (+19KB tools)")
		}

		// Fork mask baseline: parent masked c1 before anchor; child advancing watermark must not double-subtract c1.
		pmSess, pmRun := createSessionAndRun(t, st)
		pmRun, _ = appendToolStep(t, st, pmRun, 1, "fc1", "bash", strings.Repeat("1", 12000), store.ActionStateAccepted, false, spec32, 20500)
		pmRun = appendTextTurn(t, st, pmRun, 2, "u1", strings.Repeat("a", 1200), spec32, 20500)
		pmStored, err := st.ListMessages(ctx, pmSess.ID)
		noErr(t, err)
		_, err = eng.BuildContext(ctx, core.ContextHookInput{Session: pmSess, Run: pmRun, ModelSpec: spec32, StoredMessages: pmStored})
		noErr(t, err)
		pmRun, _ = appendToolStep(t, st, pmRun, 3, "fc2", "bash", strings.Repeat("2", 4096), store.ActionStateAccepted, false, spec32, 20200)
		pmRun, actFC3 := appendToolStep(t, st, pmRun, 4, "fc3", "bash", strings.Repeat("3", 4096), store.ActionStateAccepted, false, spec32, 20200)
		pmRun = appendTextTurn(t, st, pmRun, 5, "u2", strings.Repeat("b", 6000), spec32, 20200)
		finishRun(t, st, pmRun)

		cmSess, err := st.ForkSession(ctx, store.ForkSessionParams{SourceSessionID: pmSess.ID, UpToSeq: 10})
		noErr(t, err)
		cmRun, err := st.CreateRun(ctx, store.Run{SessionID: cmSess.ID, Status: store.RunStatusRunning})
		noErr(t, err)
		_, err = eng.AdvanceMaskWatermark(ctx, cmSess.ID, 6)
		noErr(t, err)
		cmMsgs, err := st.ListMessages(ctx, cmSess.ID)
		noErr(t, err)
		contribMask, err := eng.BuildContext(ctx, core.ContextHookInput{Session: cmSess, Run: cmRun, ModelSpec: spec32, StoredMessages: cmMsgs})
		noErr(t, err)
		if !strings.Contains(findToolResult(contribMask.Layer3Messages, "fc3"), "blob://"+actFC3.ID) {
			t.Fatalf("forked child double-subtracted parent mask savings and missed fc3: %q", findToolResult(contribMask.Layer3Messages, "fc3"))
		}

		// Deleted parent session makes fork lineage untraceable -> conservative (must not double-subtract).
		cmSess2, err := st.ForkSession(ctx, store.ForkSessionParams{SourceSessionID: pmSess.ID, UpToSeq: 10})
		noErr(t, err)
		noErr(t, st.DeleteSession(ctx, pmSess.ID))
		cmRun2, err := st.CreateRun(ctx, store.Run{SessionID: cmSess2.ID, Status: store.RunStatusRunning})
		noErr(t, err)
		_, err = eng.AdvanceMaskWatermark(ctx, cmSess2.ID, 6)
		noErr(t, err)
		cmMsgs2, err := st.ListMessages(ctx, cmSess2.ID)
		noErr(t, err)
		if _, err := eng.BuildContext(ctx, core.ContextHookInput{Session: cmSess2, Run: cmRun2, ModelSpec: spec32, StoredMessages: cmMsgs2}); err != nil {
			t.Fatalf("orphaned fork BuildContext unexpected err: %v", err)
		}
	})
}
