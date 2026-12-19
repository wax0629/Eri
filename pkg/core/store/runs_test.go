package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wax0629/eri/internal/testkit"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
)

func TestRunLifecycleAndMonotonicEpoch(t *testing.T) {
	t.Parallel()

	st := openTestStore(t)
	ctx := context.Background()
	_, sess := seedProjectSession(t, st)

	run, err := st.CreateRun(ctx, store.Run{SessionID: sess.ID, Status: store.RunStatusQueued})
	if err != nil || run.Epoch != 0 || run.Status != store.RunStatusQueued || run.ToolProfile != "full" || run.StartedAt != nil {
		t.Fatalf("CreateRun(queued) = (%+v, %v)", run, err)
	}

	// AcquireRunLease increments epoch monotonically, sets StartedAt once, and rejects stale epochs.
	run, err = st.AcquireRunLease(ctx, run.ID, 0)
	if err != nil || run.Epoch != 1 || run.Status != store.RunStatusRunning || run.StartedAt == nil {
		t.Fatalf("AcquireRunLease(0->1) = (%+v, %v)", run, err)
	}
	firstStartedAt := *run.StartedAt
	_, err = st.AcquireRunLease(ctx, run.ID, 0)
	assertErrIs(t, err, store.ErrStaleEpoch)
	assertErrIs(t, err, store.ErrConflict)

	// DB partial unique index enforces at most 1 running Run per session while allowing parallel child sessions.
	_, dupRunningErr := st.CreateRun(ctx, store.Run{SessionID: sess.ID, Status: store.RunStatusRunning})
	assertErrIs(t, dupRunningErr, store.ErrConflict)
	queuedSibling, err := st.CreateRun(ctx, store.Run{SessionID: sess.ID, Status: store.RunStatusQueued})
	if err != nil {
		t.Fatal(err)
	}
	_, dupLeaseErr := st.AcquireRunLease(ctx, queuedSibling.ID, 0)
	assertErrIs(t, dupLeaseErr, store.ErrConflict)
	if _, err := st.TransitionRunStatus(ctx, store.TransitionRunParams{
		RunID: queuedSibling.ID, ExpectedEpoch: 0, ToStatus: store.RunStatusAborted,
	}); err != nil {
		t.Fatal(err)
	}
	subSess, err := st.CreateSession(ctx, store.Session{Title: "Subagent Session"})
	if err != nil {
		t.Fatal(err)
	}
	subRun, err := st.CreateRun(ctx, store.Run{SessionID: subSess.ID, ParentRunID: run.ID, Status: store.RunStatusRunning})
	if err != nil || subRun.StartedAt == nil || subRun.ParentRunID != run.ID {
		t.Fatalf("parallel child session run = (%+v, %v)", subRun, err)
	}

	// Re-acquiring lease during recovery bumps epoch 1 -> 2 and preserves original StartedAt.
	run, err = st.AcquireRunLease(ctx, run.ID, 1)
	if err != nil || run.Epoch != 2 || run.StartedAt == nil || !run.StartedAt.Equal(firstStartedAt) {
		t.Fatalf("AcquireRunLease(1->2) = (%+v, %v), want StartedAt=%v", run, err, firstStartedAt)
	}

	// UpdateRunProgress respects epoch fencing and monotonic step numbers.
	summary := model.SummarizeUsage([]model.UsageRecord{
		model.NewUsageRecord(model.UsagePurposeMain, testkit.UsageNoCache(1000, 200, 0), testkit.Pricing(model.PricingSourceConfigured, 3, 0.3, 3.75, 15)),
	})
	run, err = st.UpdateRunProgress(ctx, run.ID, 2, 1, summary)
	if err != nil || run.CurrentStep != 1 || run.UsageTotal.CallCount != 1 {
		t.Fatalf("UpdateRunProgress() = (%+v, %v)", run, err)
	}
	_, err = st.UpdateRunProgress(ctx, run.ID, 1, 2, summary)
	assertErrIs(t, err, store.ErrStaleEpoch)
	_, err = st.UpdateRunProgress(ctx, run.ID, 2, 0, summary)
	assertErrIs(t, err, store.ErrInvalidInput)

	// Direct SQL attempting to decrease epoch is blocked by trigger.
	if _, err := st.DB().Exec(`UPDATE runs SET epoch = 1 WHERE id = ?`, run.ID); err == nil {
		t.Fatal("decreasing run epoch via SQL succeeded, want trigger abort")
	}

	// Stale epoch transition fails; valid epoch reaches terminal completed state.
	_, err = st.TransitionRunStatus(ctx, store.TransitionRunParams{
		RunID: run.ID, ExpectedEpoch: 1, ToStatus: store.RunStatusCompleted, StopReason: model.StopReasonStop,
	})
	assertErrIs(t, err, store.ErrStaleEpoch)

	done, err := st.TransitionRunStatus(ctx, store.TransitionRunParams{
		RunID: run.ID, ExpectedEpoch: 2, ToStatus: store.RunStatusCompleted, StopReason: model.StopReasonStop,
	})
	if err != nil || done.Status != store.RunStatusCompleted || done.FinishedAt == nil {
		t.Fatalf("TransitionRunStatus(completed) = (%+v, %v)", done, err)
	}

	// Terminal runs cannot transition or re-acquire lease.
	_, err = st.AcquireRunLease(ctx, run.ID, 2)
	assertErrIs(t, err, store.ErrInvalidTransition)
	_, err = st.TransitionRunStatus(ctx, store.TransitionRunParams{
		RunID: run.ID, ExpectedEpoch: 2, ToStatus: store.RunStatusFailed,
	})
	assertErrIs(t, err, store.ErrInvalidTransition)
	_, err = st.TransitionRunStatus(ctx, store.TransitionRunParams{
		RunID: run.ID, ExpectedEpoch: 2, ToStatus: store.RunStatus("bogus"),
	})
	assertErrIs(t, err, store.ErrInvalidInput)
	_, err = st.TransitionRunStatus(ctx, store.TransitionRunParams{
		RunID: run.ID, ExpectedEpoch: 2, ToStatus: store.RunStatusCompleted, StopReason: model.StopReason("bogus"),
	})
	assertErrIs(t, err, store.ErrInvalidInput)
	_, err = st.UpdateRunProgress(ctx, run.ID, 2, 2, summary)
	assertErrIs(t, err, store.ErrInvalidTransition)

	// Verify queued -> aborted and running -> aborted/failed transitions, plus ListRuns ordering.
	for _, target := range []store.RunStatus{store.RunStatusAborted, store.RunStatusFailed} {
		qRun, err := st.CreateRun(ctx, store.Run{SessionID: sess.ID, Status: store.RunStatusQueued})
		if err != nil {
			t.Fatal(err)
		}
		term, err := st.TransitionRunStatus(ctx, store.TransitionRunParams{RunID: qRun.ID, ExpectedEpoch: 0, ToStatus: target})
		if err != nil || term.Status != target {
			t.Fatalf("TransitionRunStatus(queued->%s) = (%+v, %v)", target, term, err)
		}
	}
	runs, err := st.ListRuns(ctx, sess.ID)
	if err != nil || len(runs) != 4 || runs[0].ID != run.ID {
		t.Fatalf("ListRuns() = (len=%d, %v), want 4", len(runs), err)
	}
	_, invalidRunErr := st.CreateRun(ctx, store.Run{SessionID: sess.ID, Status: store.RunStatusCompleted})
	assertErrIs(t, invalidRunErr, store.ErrInvalidInput)
}

func TestMessagesLinearSeqImmutabilityAndUnknownCostNullInvariant5And6(t *testing.T) {
	t.Parallel()

	st := openTestStore(t)
	ctx := context.Background()
	_, sess := seedProjectSession(t, st)

	// Concurrent message appends produce strictly linear contiguous seq 1..N.
	const writers = 16
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range writers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			_, err := st.AppendMessage(ctx, store.StoredMessage{
				SessionID: sess.ID,
				Role:      model.RoleUser,
				Content:   []model.ContentBlock{testkit.TextBlock("msg")},
				StepNo:    idx,
			})
			if err != nil {
				t.Errorf("AppendMessage(%d) failed: %v", idx, err)
			}
		}(i)
	}
	close(start)
	wg.Wait()

	msgs, err := st.ListMessages(ctx, sess.ID)
	if err != nil || len(msgs) != writers {
		t.Fatalf("ListMessages len = %d (err=%v), want %d", len(msgs), err, writers)
	}
	for i, m := range msgs {
		if m.Seq != int64(i+1) {
			t.Fatalf("msg[%d].Seq = %d, want %d", i, m.Seq, i+1)
		}
	}

	// Unknown cost is persisted as SQL NULL (never 0.0); explicit $0.00 exact is persisted as 0.0.
	spec := testkit.Spec("openai", model.WireAPIOpenAIResponses, "gpt-5")
	unknownNoUsage, err := st.AppendMessage(ctx, store.StoredMessage{
		SessionID: sess.ID, Role: model.RoleAssistant,
		Provider: spec.Provider, WireAPI: spec.WireAPI, Model: spec.Model,
		StopReason: model.StopReasonStop,
		Content:    []model.ContentBlock{testkit.TextBlock("no usage")},
	})
	if err != nil {
		t.Fatal(err)
	}
	usageNS, costNF, status := rawQueryNullFloat(t, st.DB(), `SELECT usage_json, cost_usd, cost_status FROM messages WHERE id = ?`, unknownNoUsage.ID)
	if usageNS.Valid || costNF.Valid || status != string(model.CostStatusUnknown) {
		t.Fatalf("unknownNoUsage raw = (usage=%v, cost=%v, status=%q), want NULL/NULL/unknown", usageNS.Valid, costNF.Valid, status)
	}

	unknownWithUsage, err := st.AppendMessage(ctx, store.StoredMessage{
		SessionID: sess.ID, Role: model.RoleAssistant,
		Provider: spec.Provider, WireAPI: spec.WireAPI, Model: spec.Model,
		StopReason: model.StopReasonStop,
		Content:    []model.ContentBlock{testkit.TextBlock("missing pricing")},
		Usage:      testkit.UsageNoCache(500, 100, 0),
		Cost:       model.Cost{Status: model.CostStatusUnknown},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, costNF2, status2 := rawQueryNullFloat(t, st.DB(), `SELECT usage_json, cost_usd, cost_status FROM messages WHERE id = ?`, unknownWithUsage.ID)
	if costNF2.Valid || status2 != string(model.CostStatusUnknown) {
		t.Fatalf("unknownWithUsage raw = (cost=%v, status=%q), want NULL/unknown", costNF2.Valid, status2)
	}

	exactZero, err := st.AppendMessage(ctx, store.StoredMessage{
		SessionID: sess.ID, Role: model.RoleAssistant,
		Provider: spec.Provider, WireAPI: spec.WireAPI, Model: spec.Model,
		StopReason: model.StopReasonStop,
		Content:    []model.ContentBlock{testkit.TextBlock("free tier")},
		Usage:      testkit.UsageNoCache(500, 100, 0),
		Cost:       model.Cost{CostUSD: testkit.Ptr(0.0), Status: model.CostStatusExact},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, costNF3, status3 := rawQueryNullFloat(t, st.DB(), `SELECT usage_json, cost_usd, cost_status FROM messages WHERE id = ?`, exactZero.ID)
	if !costNF3.Valid || costNF3.Float64 != 0 || status3 != string(model.CostStatusExact) {
		t.Fatalf("exactZero raw = (valid=%v, val=%v, status=%q), want 0.0/exact", costNF3.Valid, costNF3.Float64, status3)
	}

	// Corrupt Cost(unknown + non-nil USD) is rejected at store boundary.
	_, badCostErr := st.AppendMessage(ctx, store.StoredMessage{
		SessionID: sess.ID, Role: model.RoleAssistant,
		Content: []model.ContentBlock{testkit.TextBlock("bad")},
		Cost:    model.Cost{CostUSD: testkit.Ptr(0.0), Status: model.CostStatusUnknown},
	})
	assertErrIs(t, badCostErr, store.ErrInvalidInput)

	// Immutability trigger prevents updating persisted messages and ToModelMessage preserves provenance.
	if _, err := st.DB().Exec(`UPDATE messages SET content_json = '[]' WHERE id = ?`, exactZero.ID); err == nil {
		t.Fatal("updating persisted message succeeded, want immutability trigger error")
	}
	gotByID, err := st.GetMessage(ctx, exactZero.ID)
	if err != nil || gotByID.Seq != exactZero.Seq {
		t.Fatalf("GetMessage() = (%+v, %v)", gotByID, err)
	}
	gotModelMsg := gotByID.ToModelMessage()
	testkit.AssertJSONRoundtrip(t, gotModelMsg)
}

func TestCommitStepActionsAtomicityAndActionStateMachineInvariant2(t *testing.T) {
	t.Parallel()

	st := openTestStore(t)
	ctx := context.Background()
	_, sess := seedProjectSession(t, st)
	run := seedActiveRun(t, st, sess.ID)
	spec := testkit.Spec("anthropic", model.WireAPIAnthropicMessages, "claude-sonnet-4-5")

	assistantMsg := store.StoredMessage{
		Role: model.RoleAssistant, Provider: spec.Provider, WireAPI: spec.WireAPI, Model: spec.Model,
		StopReason: model.StopReasonToolUse,
		Content: []model.ContentBlock{
			testkit.ToolUseBlock("call_read", "read", `{"path":"README.md"}`),
			testkit.ToolUseBlock("call_mcp", "call_mcp_tool", `{"server":"github","tool":"create_issue"}`),
		},
	}

	// Fault injection: duplicate tool_use_id in step 1 rolls back BOTH assistant message and first action.
	_, _, err := st.CommitAssistantStepActions(ctx, store.CommitStepActionsParams{
		RunID: run.ID, ExpectedEpoch: run.Epoch, StepNo: 1, Message: assistantMsg,
		Actions: []store.Action{
			{ToolUseID: "dup_id", ToolName: "read", ArgsJSON: json.RawMessage(`{"path":"a.go"}`), SideEffect: false},
			{ToolUseID: "dup_id", ToolName: "write", ArgsJSON: json.RawMessage(`{"path":"b.go"}`), SideEffect: true},
		},
	})
	assertErrIs(t, err, store.ErrConflict)
	if n := rawCount(t, st.DB(), `SELECT COUNT(*) FROM messages WHERE session_id = ?`, sess.ID); n != 0 {
		t.Fatalf("messages count after atomic rollback = %d, want 0", n)
	}
	if n := rawCount(t, st.DB(), `SELECT COUNT(*) FROM actions WHERE run_id = ?`, run.ID); n != 0 {
		t.Fatalf("actions count after atomic rollback = %d, want 0", n)
	}

	// Happy atomic commit persists assistant + 2 pending actions and advances run.CurrentStep.
	msg, actions, err := st.CommitAssistantStepActions(ctx, store.CommitStepActionsParams{
		RunID: run.ID, ExpectedEpoch: run.Epoch, StepNo: 1, Message: assistantMsg,
		Actions: []store.Action{
			{ToolUseID: "call_read", ToolName: "read", ResolvedTarget: "README.md", ArgsJSON: json.RawMessage(`{"path":"README.md"}`), SideEffect: false},
			{ToolUseID: "call_mcp", ToolName: "call_mcp_tool", ResolvedTarget: "github/create_issue", ArgsJSON: json.RawMessage(`{"server":"github","tool":"create_issue"}`), SideEffect: true},
		},
	})
	if err != nil || msg.Seq != 1 || len(actions) != 2 {
		t.Fatalf("CommitAssistantStepActions() = (%+v, len=%d, %v)", msg, len(actions), err)
	}
	if actions[0].State != store.ActionStatePending || actions[1].State != store.ActionStatePending || actions[1].ResolvedTarget != "github/create_issue" {
		t.Fatalf("unexpected committed actions: %+v", actions)
	}
	reloadedRun, err := st.GetRun(ctx, run.ID)
	if err != nil || reloadedRun.CurrentStep != 1 {
		t.Fatalf("run after commit = (%+v, %v), want CurrentStep=1", reloadedRun, err)
	}
	listedActions, err := st.ListActionsByRun(ctx, run.ID)
	if err != nil || len(listedActions) != 2 || listedActions[0].ID != actions[0].ID {
		t.Fatalf("ListActionsByRun() = (len=%d, %v), want 2", len(listedActions), err)
	}
	fetchedAct, err := st.GetAction(ctx, actions[0].ID)
	if err != nil || fetchedAct.ToolUseID != actions[0].ToolUseID {
		t.Fatalf("GetAction() = (%+v, %v)", fetchedAct, err)
	}
	_, _, staleCommitErr := st.CommitAssistantStepActions(ctx, store.CommitStepActionsParams{
		RunID: run.ID, ExpectedEpoch: run.Epoch + 1, StepNo: 2, Message: assistantMsg, Actions: actions[:1],
	})
	assertErrIs(t, staleCommitErr, store.ErrStaleEpoch)
	_, _, badCommitErr := st.CommitAssistantStepActions(ctx, store.CommitStepActionsParams{
		RunID: run.ID, ExpectedEpoch: run.Epoch, StepNo: 2, Message: store.StoredMessage{Role: model.RoleUser}, Actions: actions[:1],
	})
	assertErrIs(t, badCommitErr, store.ErrInvalidInput)
	_, _, emptyActsErr := st.CommitAssistantStepActions(ctx, store.CommitStepActionsParams{
		RunID: run.ID, ExpectedEpoch: run.Epoch, StepNo: 2, Message: assistantMsg,
	})
	assertErrIs(t, emptyActsErr, store.ErrInvalidInput)
	_, _, emptyToolErr := st.CommitAssistantStepActions(ctx, store.CommitStepActionsParams{
		RunID: run.ID, ExpectedEpoch: run.Epoch, StepNo: 2, Message: assistantMsg,
		Actions: []store.Action{{ToolUseID: "id1"}},
	})
	assertErrIs(t, emptyToolErr, store.ErrInvalidInput)
	_, badActStateErr := st.TransitionActionState(ctx, store.TransitionActionParams{
		ActionID: actions[0].ID, ToState: store.ActionState("bogus"),
	})
	assertErrIs(t, badActStateErr, store.ErrInvalidInput)

	// Read-only action: pending -> running -> running (auto-rerun allowed) -> ACCEPTED.
	roAct, err := st.TransitionActionState(ctx, store.TransitionActionParams{ActionID: actions[0].ID, ExpectedEpoch: run.Epoch, ToState: store.ActionStateRunning})
	if err != nil || roAct.StartedAt == nil {
		t.Fatalf("read_only pending->running = (%+v, %v)", roAct, err)
	}
	if _, err := st.TransitionActionState(ctx, store.TransitionActionParams{ActionID: roAct.ID, ExpectedEpoch: run.Epoch, ToState: store.ActionStateRunning}); err != nil {
		t.Fatalf("read_only running->running rerun failed: %v", err)
	}
	roDone, err := st.TransitionActionState(ctx, store.TransitionActionParams{
		ActionID: roAct.ID, ExpectedEpoch: run.Epoch, ToState: store.ActionStateAccepted,
		ResultSummary: "read 120 bytes", BlobPath: "blobs/act_1.txt",
	})
	if err != nil || roDone.State != store.ActionStateAccepted || roDone.FinishedAt == nil || roDone.BlobPath != "blobs/act_1.txt" {
		t.Fatalf("read_only -> ACCEPTED = (%+v, %v)", roDone, err)
	}
	// Terminal ACCEPTED cannot transition further.
	_, err = st.TransitionActionState(ctx, store.TransitionActionParams{ActionID: roDone.ID, ToState: store.ActionStateBlocked})
	assertErrIs(t, err, store.ErrInvalidTransition)

	// Side-effect action: pending -> running -> NEVER re-runs -> UNKNOWN -> manual BLOCKED.
	seAct, err := st.TransitionActionState(ctx, store.TransitionActionParams{ActionID: actions[1].ID, ExpectedEpoch: run.Epoch, ToState: store.ActionStateRunning})
	if err != nil {
		t.Fatal(err)
	}
	_, rerunErr := st.TransitionActionState(ctx, store.TransitionActionParams{ActionID: seAct.ID, ExpectedEpoch: run.Epoch, ToState: store.ActionStateRunning})
	assertErrIs(t, rerunErr, store.ErrInvalidTransition)

	seUnknown, err := st.TransitionActionState(ctx, store.TransitionActionParams{
		ActionID: seAct.ID, ExpectedEpoch: run.Epoch, ToState: store.ActionStateUnknown, ErrorMessage: "process killed mid-call",
	})
	if err != nil || seUnknown.State != store.ActionStateUnknown {
		t.Fatalf("side_effect -> UNKNOWN = (%+v, %v)", seUnknown, err)
	}
	// UNKNOWN cannot auto-rerun back to pending or running, only explicit human ACCEPTED/BLOCKED.
	_, err = st.TransitionActionState(ctx, store.TransitionActionParams{ActionID: seUnknown.ID, ToState: store.ActionStatePending})
	assertErrIs(t, err, store.ErrInvalidTransition)
	_, err = st.TransitionActionState(ctx, store.TransitionActionParams{ActionID: seUnknown.ID, ToState: store.ActionStateRunning})
	assertErrIs(t, err, store.ErrInvalidTransition)

	seResolved, err := st.TransitionActionState(ctx, store.TransitionActionParams{
		ActionID: seUnknown.ID, ToState: store.ActionStateBlocked, ErrorMessage: "user discarded uncertain call",
	})
	if err != nil || seResolved.State != store.ActionStateBlocked {
		t.Fatalf("UNKNOWN -> BLOCKED = (%+v, %v)", seResolved, err)
	}

	// Immutable snapshot trigger rejects mutating tool_name/side_effect via raw SQL.
	if _, err := st.DB().Exec(`UPDATE actions SET side_effect = 0 WHERE id = ?`, seResolved.ID); err == nil {
		t.Fatal("mutating action immutable snapshot succeeded, want trigger error")
	}
}

func TestStoreResolveUnknownAction(t *testing.T) {
	t.Parallel()

	st := openTestStore(t)
	ctx := context.Background()
	_, sess := seedProjectSession(t, st)
	run, err := st.CreateRun(ctx, store.Run{SessionID: sess.ID, Status: store.RunStatusRunning})
	if err != nil {
		t.Fatal(err)
	}

	toolUses := []model.ContentBlock{
		testkit.ToolUseBlock("call_acc", "write_file", `{"path":"a.txt"}`),
		testkit.ToolUseBlock("call_disc", "write_file", `{"path":"b.txt"}`),
		testkit.ToolUseBlock("call_def", "write_file", `{"path":"c.txt"}`),
		testkit.ToolUseBlock("call_pend", "write_file", `{"path":"d.txt"}`),
		testkit.ToolUseBlock("call_run", "read_file", `{"path":"e.txt"}`),
	}
	_, acts, err := st.CommitAssistantStepActions(ctx, store.CommitStepActionsParams{
		RunID: run.ID, ExpectedEpoch: run.Epoch, StepNo: 1,
		Message: store.StoredMessage{
			Role: model.RoleAssistant, StopReason: model.StopReasonToolUse, Content: toolUses,
		},
		Actions: []store.Action{
			{ToolUseID: "call_acc", ToolName: "write_file", ResolvedTarget: "a.txt", ArgsJSON: json.RawMessage(`{"path":"a.txt"}`), SideEffect: true},
			{ToolUseID: "call_disc", ToolName: "write_file", ResolvedTarget: "b.txt", ArgsJSON: json.RawMessage(`{"path":"b.txt"}`), SideEffect: true},
			{ToolUseID: "call_def", ToolName: "write_file", ResolvedTarget: "c.txt", ArgsJSON: json.RawMessage(`{"path":"c.txt"}`), SideEffect: true},
			{ToolUseID: "call_pend", ToolName: "write_file", ResolvedTarget: "d.txt", ArgsJSON: json.RawMessage(`{"path":"d.txt"}`), SideEffect: true},
			{ToolUseID: "call_run", ToolName: "read_file", ResolvedTarget: "e.txt", ArgsJSON: json.RawMessage(`{"path":"e.txt"}`), SideEffect: false},
		},
	})
	if err != nil || len(acts) != 5 {
		t.Fatalf("CommitAssistantStepActions = (len=%d, %v)", len(acts), err)
	}

	// Move acts[0..2] -> running -> UNKNOWN; leave acts[3] pending; move acts[4] -> running.
	for i := range 3 {
		if _, err := st.TransitionActionState(ctx, store.TransitionActionParams{
			ActionID: acts[i].ID, ExpectedEpoch: run.Epoch, ToState: store.ActionStateRunning,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := st.TransitionActionState(ctx, store.TransitionActionParams{
			ActionID: acts[i].ID, ExpectedEpoch: run.Epoch, ToState: store.ActionStateUnknown,
			ErrorMessage: "crashed mid-call", ResultContent: "crashed mid-call", ResultIsError: true,
			ResultMetadata: map[string]string{"origin": "crash_recovery"},
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.TransitionActionState(ctx, store.TransitionActionParams{
		ActionID: acts[4].ID, ExpectedEpoch: run.Epoch, ToState: store.ActionStateRunning,
	}); err != nil {
		t.Fatal(err)
	}

	// Validation & error paths.
	if store.UnknownActionDecision("invalid").IsValid() {
		t.Fatal("invalid decision reported IsValid=true")
	}
	if !store.UnknownActionDecisionAccepted.IsValid() || !store.UnknownActionDecisionDiscarded.IsValid() {
		t.Fatal("valid decisions reported IsValid=false")
	}
	_, err = st.ResolveUnknownAction(ctx, store.ResolveUnknownActionParams{ActionID: "", Decision: store.UnknownActionDecisionAccepted})
	assertErrIs(t, err, store.ErrInvalidInput)
	_, err = st.ResolveUnknownAction(ctx, store.ResolveUnknownActionParams{ActionID: acts[0].ID, Decision: "retry"})
	assertErrIs(t, err, store.ErrInvalidInput)
	_, err = st.ResolveUnknownAction(ctx, store.ResolveUnknownActionParams{ActionID: "act_missing", Decision: store.UnknownActionDecisionAccepted})
	assertErrIs(t, err, store.ErrNotFound)

	// Non-UNKNOWN states (pending, running) must reject with ErrInvalidTransition.
	_, err = st.ResolveUnknownAction(ctx, store.ResolveUnknownActionParams{ActionID: acts[3].ID, Decision: store.UnknownActionDecisionAccepted})
	assertErrIs(t, err, store.ErrInvalidTransition)
	_, err = st.ResolveUnknownAction(ctx, store.ResolveUnknownActionParams{ActionID: acts[4].ID, Decision: store.UnknownActionDecisionDiscarded})
	assertErrIs(t, err, store.ErrInvalidTransition)

	// Transition pending/running to BLOCKED and finalize run as failed with paired tool_result
	// so we can also assert ForkSession unblocking after resolving UNKNOWN actions.
	for _, idx := range []int{3, 4} {
		if _, err := st.TransitionActionState(ctx, store.TransitionActionParams{
			ActionID: acts[idx].ID, ExpectedEpoch: run.Epoch, ToState: store.ActionStateBlocked,
			ErrorMessage: "halted", ResultContent: "halted", ResultIsError: true,
		}); err != nil {
			t.Fatal(err)
		}
	}
	step1 := 1
	if _, err := st.CommitRunStep(ctx, store.CommitRunStepParams{
		RunID: run.ID, ExpectedEpoch: run.Epoch, StepNo: &step1,
		Messages: []store.StoredMessage{{
			StepNo: 1, Role: model.RoleToolResult,
			Content: []model.ContentBlock{
				testkit.ToolResultBlock("call_acc", "write_file", "unknown"),
				testkit.ToolResultBlock("call_disc", "write_file", "unknown"),
				testkit.ToolResultBlock("call_def", "write_file", "unknown"),
				testkit.ToolResultBlock("call_pend", "write_file", "halted"),
				testkit.ToolResultBlock("call_run", "read_file", "halted"),
			},
		}},
		ToStatus: store.RunStatusFailed, StopReason: model.StopReasonError, ErrorMessage: "crashed",
	}); err != nil {
		t.Fatal(err)
	}

	// While UNKNOWN actions remain, ForkSession at step 1 is blocked.
	if _, err := st.ForkSession(ctx, store.ForkSessionParams{
		SourceSessionID: sess.ID, RunID: run.ID, StepNo: 1,
	}); !errors.Is(err, store.ErrIncompleteStep) {
		t.Fatalf("ForkSession with UNKNOWN actions = %v, want ErrIncompleteStep", err)
	}

	// Path 1: Decision="accepted" with long Note (> 512 bytes) -> ACCEPTED, preserves existing metadata, records timestamps.
	longNote := strings.Repeat("ok-", 220) + "verified"
	accepted, err := st.ResolveUnknownAction(ctx, store.ResolveUnknownActionParams{
		ActionID: acts[0].ID,
		Decision: store.UnknownActionDecisionAccepted,
		Note:     "  " + longNote + "  ",
	})
	if err != nil {
		t.Fatalf("ResolveUnknownAction(accepted): %v", err)
	}
	if accepted.State != store.ActionStateAccepted || accepted.ResultIsError || accepted.ErrorMessage != "" || accepted.FinishedAt == nil {
		t.Fatalf("accepted action = %+v", accepted)
	}
	if accepted.ResultContent != longNote || !strings.HasSuffix(accepted.ResultSummary, "...") || len(accepted.ResultSummary) > 512 {
		t.Fatalf("accepted summary/content mismatch: summaryLen=%d contentLen=%d", len(accepted.ResultSummary), len(accepted.ResultContent))
	}
	if accepted.ResultMetadata["origin"] != "crash_recovery" ||
		accepted.ResultMetadata["resolution_decision"] != "accepted" ||
		accepted.ResultMetadata["resolution_note"] != longNote {
		t.Fatalf("accepted metadata = %+v", accepted.ResultMetadata)
	}
	if _, err := time.Parse(time.RFC3339Nano, accepted.ResultMetadata["resolved_at"]); err != nil {
		t.Fatalf("invalid resolved_at timestamp %q: %v", accepted.ResultMetadata["resolved_at"], err)
	}

	// Re-resolving ACCEPTED must fail with ErrInvalidTransition.
	_, err = st.ResolveUnknownAction(ctx, store.ResolveUnknownActionParams{
		ActionID: acts[0].ID, Decision: store.UnknownActionDecisionDiscarded,
	})
	assertErrIs(t, err, store.ErrInvalidTransition)

	// Path 2: Decision="discarded" with Note -> BLOCKED.
	discarded, err := st.ResolveUnknownAction(ctx, store.ResolveUnknownActionParams{
		ActionID: acts[1].ID,
		Decision: store.UnknownActionDecisionDiscarded,
		Note:     "file not written; skip",
	})
	if err != nil {
		t.Fatalf("ResolveUnknownAction(discarded): %v", err)
	}
	if discarded.State != store.ActionStateBlocked || !discarded.ResultIsError ||
		discarded.ResultSummary != "" || discarded.ErrorMessage != "file not written; skip" ||
		discarded.ResultContent != "file not written; skip" || discarded.FinishedAt == nil {
		t.Fatalf("discarded action = %+v", discarded)
	}
	if discarded.ResultMetadata["resolution_decision"] != "discarded" ||
		discarded.ResultMetadata["resolution_note"] != "file not written; skip" {
		t.Fatalf("discarded metadata = %+v", discarded.ResultMetadata)
	}
	if _, err := time.Parse(time.RFC3339Nano, discarded.ResultMetadata["resolved_at"]); err != nil {
		t.Fatalf("invalid resolved_at timestamp %q: %v", discarded.ResultMetadata["resolved_at"], err)
	}

	// Re-resolving BLOCKED must fail with ErrInvalidTransition.
	_, err = st.ResolveUnknownAction(ctx, store.ResolveUnknownActionParams{
		ActionID: acts[1].ID, Decision: store.UnknownActionDecisionAccepted,
	})
	assertErrIs(t, err, store.ErrInvalidTransition)

	// Path 3: Concurrent resolution race on acts[2] without Note — exactly one winner.
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		wins     int
		invTrans int
	)
	for i := range 4 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			dec := store.UnknownActionDecisionAccepted
			if idx%2 == 1 {
				dec = store.UnknownActionDecisionDiscarded
			}
			_, rerr := st.ResolveUnknownAction(ctx, store.ResolveUnknownActionParams{
				ActionID: acts[2].ID, Decision: dec,
			})
			mu.Lock()
			defer mu.Unlock()
			switch {
			case rerr == nil:
				wins++
			case errors.Is(rerr, store.ErrInvalidTransition):
				invTrans++
			default:
				t.Errorf("unexpected concurrent resolve error: %v", rerr)
			}
		}(i)
	}
	wg.Wait()
	if wins != 1 || invTrans != 3 {
		t.Fatalf("concurrent resolve results: wins=%d invalidTransition=%d, want (1, 3)", wins, invTrans)
	}
	resolvedDefault, err := st.GetAction(ctx, acts[2].ID)
	if err != nil || !resolvedDefault.State.IsTerminal() {
		t.Fatalf("acts[2] after concurrent resolve = (%+v, %v)", resolvedDefault, err)
	}
	if _, hasNote := resolvedDefault.ResultMetadata["resolution_note"]; hasNote {
		t.Fatalf("empty note should omit resolution_note key: %+v", resolvedDefault.ResultMetadata)
	}

	// Once all UNKNOWN actions are resolved, ForkSession at step 1 succeeds!
	forked, err := st.ForkSession(ctx, store.ForkSessionParams{
		SourceSessionID: sess.ID, RunID: run.ID, StepNo: 1,
	})
	if err != nil || forked.ParentSessionID != sess.ID {
		t.Fatalf("ForkSession after resolving all UNKNOWN actions = (%+v, %v), want success", forked, err)
	}
}

func TestStoreListClaimedEventsByRun(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := openTestStore(t)

	if _, err := st.ListClaimedEventsByRun(ctx, "", "run_1"); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("missing session_id err = %v, want ErrInvalidInput", err)
	}
	if _, err := st.ListClaimedEventsByRun(ctx, "sess_1", ""); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("missing run_id err = %v, want ErrInvalidInput", err)
	}

	_, sess := seedProjectSession(t, st)
	ev1, _, err := st.EnqueueEvent(ctx, store.InboxEvent{
		IdempotencyKey: "k-init",
		SessionID:      sess.ID,
		Type:           "user_message",
		Payload:        json.RawMessage(`{"text":"hello","thinking_level":"low"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	batch1, err := st.ClaimNextRunnableSessionBatch(ctx, store.ClaimSessionBatchParams{
		SessionID: sess.ID, CoalesceLimit: 1,
	})
	if err != nil || batch1 == nil {
		t.Fatalf("ClaimNextRunnableSessionBatch(1) = (%+v, %v)", batch1, err)
	}
	run1 := batch1.Run

	// Enqueue and consume a steer onto run1; enqueue another steer that remains pending, plus a discarded steer.
	steerClaimed, _, err := st.EnqueueEvent(ctx, store.InboxEvent{
		IdempotencyKey: "k-steer-claimed",
		SessionID:      sess.ID,
		Type:           "steer",
		RunID:          run1.ID,
		Payload:        json.RawMessage(`{"text":"go deeper","thinking_level":"high"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	steerPending, _, err := st.EnqueueEvent(ctx, store.InboxEvent{
		IdempotencyKey: "k-steer-pending",
		SessionID:      sess.ID,
		Type:           "steer",
		RunID:          run1.ID,
		Payload:        json.RawMessage(`{"text":"still pending"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	steerDiscarded, _, err := st.EnqueueEvent(ctx, store.InboxEvent{
		IdempotencyKey: "k-steer-discarded",
		SessionID:      sess.ID,
		Type:           "steer",
		RunID:          run1.ID,
		Payload:        json.RawMessage(`{"text":"cancel me"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, canceled, err := st.CancelInboxEvent(ctx, steerDiscarded.ID); err != nil || !canceled {
		t.Fatalf("CancelInboxEvent = (%v, %v)", canceled, err)
	}
	if _, err := st.CommitRunStep(ctx, store.CommitRunStepParams{
		RunID:           run1.ID,
		ExpectedEpoch:   run1.Epoch,
		ConsumeEventIDs: []string{steerClaimed.ID},
	}); err != nil {
		t.Fatalf("CommitRunStep(consume steer): %v", err)
	}

	got, err := st.ListClaimedEventsByRun(ctx, sess.ID, run1.ID)
	if err != nil {
		t.Fatalf("ListClaimedEventsByRun: %v", err)
	}
	if len(got) != 2 || got[0].ID != ev1.ID || got[1].ID != steerClaimed.ID {
		t.Fatalf("ListClaimedEventsByRun = %+v, want [%s, %s] (excluding pending %s and discarded %s)",
			got, ev1.ID, steerClaimed.ID, steerPending.ID, steerDiscarded.ID)
	}
}

func TestSuspendRunForTaskWaitAndClaimWaitingRunWakeup(t *testing.T) {
	t.Parallel()

	st := openTestStore(t)
	ctx := context.Background()

	sess, err := st.CreateSession(ctx, store.Session{Title: "WaitStore"})
	if err != nil {
		t.Fatal(err)
	}
	run, err := st.CreateRun(ctx, store.Run{
		SessionID: sess.ID,
		Status:    store.RunStatusRunning,
		Metadata:  json.RawMessage(`{"trace":"keep-me"}`),
	})
	if err != nil {
		t.Fatal(err)
	}

	// Normal suspend: persists task_wait inside metadata_json while preserving RunStatusRunning
	// and unrelated metadata keys.
	susRes, err := st.SuspendRunForTaskWait(ctx, store.SuspendRunTaskWaitParams{
		RunID:         run.ID,
		ExpectedEpoch: run.Epoch,
		Wait: store.RunTaskWait{
			TaskID:    "tsk_100",
			StepNo:    1,
			ActionID:  "act_1",
			ToolUseID: "tu_1",
			ToolName:  "task",
		},
	})
	if err != nil || susRes.AlreadyCompleted || susRes.CompletionEvent != nil {
		t.Fatalf("SuspendRunForTaskWait = (%+v, %v), want suspended", susRes, err)
	}
	if susRes.Run.Status != store.RunStatusRunning {
		t.Fatalf("suspended Run status = %q, want running (5-state contract)", susRes.Run.Status)
	}
	waitMeta, ok := store.ParseRunTaskWait(susRes.Run)
	if !ok || waitMeta.TaskID != "tsk_100" || waitMeta.ActionID != "act_1" || waitMeta.WaitingAt.IsZero() {
		t.Fatalf("ParseRunTaskWait = (%+v, %v)", waitMeta, ok)
	}
	var rawMeta map[string]json.RawMessage
	if err := json.Unmarshal(susRes.Run.Metadata, &rawMeta); err != nil || string(rawMeta["trace"]) != `"keep-me"` {
		t.Fatalf("unrelated run metadata not preserved: %s (err=%v)", susRes.Run.Metadata, err)
	}

	// Enqueue task_completed event for (tsk_100, run.ID), then claim wakeup.
	idemKey := store.TaskCompletedIdempotencyKey("tsk_100", run.ID)
	compEv, inserted, err := st.EnqueueEvent(ctx, store.InboxEvent{
		IdempotencyKey: idemKey,
		SessionID:      sess.ID,
		Type:           store.InboxEventTypeTaskCompleted,
		RunID:          run.ID,
		Payload:        json.RawMessage(`{"task_id":"tsk_100","status":"exited"}`),
	})
	if err != nil || !inserted {
		t.Fatalf("EnqueueEvent = (%+v, %v, %v)", compEv, inserted, err)
	}

	// Stale epoch must be rejected.
	if _, err := st.ClaimWaitingRunWakeup(ctx, store.ClaimWaitingRunWakeupParams{
		RunID:         run.ID,
		ExpectedEpoch: run.Epoch + 5,
	}); !errors.Is(err, store.ErrStaleEpoch) {
		t.Fatalf("ClaimWaitingRunWakeup stale epoch err = %v, want ErrStaleEpoch", err)
	}

	wakeup, err := st.ClaimWaitingRunWakeup(ctx, store.ClaimWaitingRunWakeupParams{
		RunID:         run.ID,
		ExpectedEpoch: susRes.Run.Epoch,
	})
	if err != nil {
		t.Fatalf("ClaimWaitingRunWakeup: %v", err)
	}
	if wakeup.Run.Epoch != susRes.Run.Epoch+1 || wakeup.Run.Status != store.RunStatusRunning {
		t.Fatalf("wakeup Run = (epoch=%d, status=%q), want (epoch=%d, running)", wakeup.Run.Epoch, wakeup.Run.Status, susRes.Run.Epoch+1)
	}
	if _, stillWaiting := store.ParseRunTaskWait(wakeup.Run); stillWaiting {
		t.Fatalf("task_wait metadata leaked after wakeup: %s", wakeup.Run.Metadata)
	}
	if wakeup.CompletionEvent == nil || wakeup.CompletionEvent.ID != compEv.ID {
		t.Fatalf("wakeup CompletionEvent = %+v, want %s", wakeup.CompletionEvent, compEv.ID)
	}
	if err := json.Unmarshal(wakeup.Run.Metadata, &rawMeta); err != nil || string(rawMeta["trace"]) != `"keep-me"` {
		t.Fatalf("unrelated run metadata lost after wakeup: %s (err=%v)", wakeup.Run.Metadata, err)
	}

	// Second wakeup attempt on non-waiting Run must fail with ErrInvalidTransition.
	if _, err := st.ClaimWaitingRunWakeup(ctx, store.ClaimWaitingRunWakeupParams{
		RunID:         run.ID,
		ExpectedEpoch: wakeup.Run.Epoch,
	}); !errors.Is(err, store.ErrInvalidTransition) {
		t.Fatalf("second ClaimWaitingRunWakeup err = %v, want ErrInvalidTransition", err)
	}

	// Lost-wakeup guard: if task_completed already arrived in event_inbox before suspend,
	// SuspendRunForTaskWait immediately returns AlreadyCompleted=true without persisting task_wait.
	earlyKey := store.TaskCompletedIdempotencyKey("tsk_early", run.ID)
	earlyEv, inserted, err := st.EnqueueEvent(ctx, store.InboxEvent{
		IdempotencyKey: earlyKey,
		SessionID:      sess.ID,
		Type:           store.InboxEventTypeTaskCompleted,
		RunID:          run.ID,
		Payload:        json.RawMessage(`{"task_id":"tsk_early","status":"exited"}`),
	})
	if err != nil || !inserted {
		t.Fatalf("EnqueueEvent(early) = (%+v, %v, %v)", earlyEv, inserted, err)
	}
	earlySus, err := st.SuspendRunForTaskWait(ctx, store.SuspendRunTaskWaitParams{
		RunID:         run.ID,
		ExpectedEpoch: wakeup.Run.Epoch,
		Wait: store.RunTaskWait{
			TaskID:    "tsk_early",
			StepNo:    2,
			ActionID:  "act_2",
			ToolUseID: "tu_2",
			ToolName:  "task",
		},
	})
	if err != nil || !earlySus.AlreadyCompleted || earlySus.CompletionEvent == nil || earlySus.CompletionEvent.ID != earlyEv.ID {
		t.Fatalf("SuspendRunForTaskWait(early) = (%+v, %v), want AlreadyCompleted with %s", earlySus, err, earlyEv.ID)
	}
	if _, waiting := store.ParseRunTaskWait(earlySus.Run); waiting {
		t.Fatalf("early completion must not persist task_wait: %s", earlySus.Run.Metadata)
	}

	// Terminal CommitRunStep strips task_wait metadata and discards pending task_completed events.
	sus2, err := st.SuspendRunForTaskWait(ctx, store.SuspendRunTaskWaitParams{
		RunID:         run.ID,
		ExpectedEpoch: wakeup.Run.Epoch,
		Wait: store.RunTaskWait{
			TaskID:    "tsk_abort",
			StepNo:    3,
			ActionID:  "act_3",
			ToolUseID: "tu_3",
			ToolName:  "task",
		},
	})
	if err != nil || sus2.AlreadyCompleted {
		t.Fatalf("SuspendRunForTaskWait(tsk_abort) = (%+v, %v)", sus2, err)
	}
	aborted, err := st.CommitRunStep(ctx, store.CommitRunStepParams{
		RunID:               run.ID,
		ExpectedEpoch:       sus2.Run.Epoch,
		ToStatus:            store.RunStatusAborted,
		StopReason:          model.StopReasonAborted,
		ErrorMessage:        "user aborted",
		DiscardPendingSteer: true,
	})
	if err != nil {
		t.Fatalf("CommitRunStep(aborted): %v", err)
	}
	if _, stillWaiting := store.ParseRunTaskWait(aborted.Run); stillWaiting {
		t.Fatalf("terminal CommitRunStep leaked task_wait metadata: %s", aborted.Run.Metadata)
	}
	if len(aborted.DiscardedTaskEventIDs) != 2 || aborted.DiscardedTaskEventIDs[0] != compEv.ID || aborted.DiscardedTaskEventIDs[1] != earlyEv.ID {
		t.Fatalf("terminal CommitRunStep DiscardedTaskEventIDs = %v, want [%s %s]", aborted.DiscardedTaskEventIDs, compEv.ID, earlyEv.ID)
	}
	gotEarly, err := st.GetEvent(ctx, earlyKey)
	if err != nil || gotEarly.Status != store.InboxEventStatusDiscarded {
		t.Fatalf("unconsumed task_completed after abort = (%+v, %v), want discarded", gotEarly, err)
	}
}

func TestRunTaskWaitClearedByAcquireLeaseAndNonTerminalCommit(t *testing.T) {
	t.Parallel()

	st := openTestStore(t)
	ctx := context.Background()

	sess, err := st.CreateSession(ctx, store.Session{Title: "WaitLeaseClear"})
	if err != nil {
		t.Fatal(err)
	}
	run, err := st.CreateRun(ctx, store.Run{
		SessionID: sess.ID,
		Status:    store.RunStatusRunning,
		Metadata:  json.RawMessage(`{"trace":"preserve-me"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	sus, err := st.SuspendRunForTaskWait(ctx, store.SuspendRunTaskWaitParams{
		RunID:         run.ID,
		ExpectedEpoch: run.Epoch,
		Wait: store.RunTaskWait{
			TaskID:    "tsk_crash",
			StepNo:    1,
			ActionID:  "act_crash",
			ToolUseID: "tu_crash",
			ToolName:  "task",
		},
	})
	if err != nil || sus.AlreadyCompleted {
		t.Fatalf("SuspendRunForTaskWait = (%+v, %v)", sus, err)
	}

	// AcquireRunLease (used by crash recovery) must strip stale task_wait while keeping other metadata.
	leased, err := st.AcquireRunLease(ctx, run.ID, sus.Run.Epoch)
	if err != nil {
		t.Fatalf("AcquireRunLease: %v", err)
	}
	if leased.Epoch != sus.Run.Epoch+1 {
		t.Fatalf("leased epoch = %d, want %d", leased.Epoch, sus.Run.Epoch+1)
	}
	if _, stillWaiting := store.ParseRunTaskWait(leased); stillWaiting {
		t.Fatalf("AcquireRunLease leaked task_wait metadata: %s", leased.Metadata)
	}
	var meta map[string]json.RawMessage
	if err := json.Unmarshal(leased.Metadata, &meta); err != nil || string(meta["trace"]) != `"preserve-me"` {
		t.Fatalf("AcquireRunLease lost unrelated metadata: %s (err=%v)", leased.Metadata, err)
	}

	// Non-terminal CommitRunStep must also clear any task_wait metadata while keeping other metadata.
	sus2, err := st.SuspendRunForTaskWait(ctx, store.SuspendRunTaskWaitParams{
		RunID:         run.ID,
		ExpectedEpoch: leased.Epoch,
		Wait: store.RunTaskWait{
			TaskID:    "tsk_step",
			StepNo:    2,
			ActionID:  "act_step",
			ToolUseID: "tu_step",
			ToolName:  "task",
		},
	})
	if err != nil || sus2.AlreadyCompleted {
		t.Fatalf("second SuspendRunForTaskWait = (%+v, %v)", sus2, err)
	}
	stepNo := 2
	committed, err := st.CommitRunStep(ctx, store.CommitRunStepParams{
		RunID:         run.ID,
		ExpectedEpoch: sus2.Run.Epoch,
		StepNo:        &stepNo,
		Messages: []store.StoredMessage{{
			StepNo:  stepNo,
			Role:    model.RoleToolResult,
			Content: []model.ContentBlock{{Type: model.BlockTypeToolResult, ToolUseID: "tu_step", ToolName: "task", ToolOutput: "done"}},
		}},
	})
	if err != nil {
		t.Fatalf("non-terminal CommitRunStep: %v", err)
	}
	if committed.Run.Status != store.RunStatusRunning {
		t.Fatalf("non-terminal CommitRunStep status = %q, want running", committed.Run.Status)
	}
	if _, stillWaiting := store.ParseRunTaskWait(committed.Run); stillWaiting {
		t.Fatalf("non-terminal CommitRunStep leaked task_wait metadata: %s", committed.Run.Metadata)
	}
	meta = nil
	if err := json.Unmarshal(committed.Run.Metadata, &meta); err != nil || string(meta["trace"]) != `"preserve-me"` {
		t.Fatalf("non-terminal CommitRunStep lost unrelated metadata: %s (err=%v)", committed.Run.Metadata, err)
	}
}

func TestSafeMessageBoundaryPrimitives(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	msgs := []store.StoredMessage{
		{Seq: 1, RunID: "run_1", StepNo: 1, Role: model.RoleUser, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "start"}}},
		{Seq: 2, RunID: "run_1", StepNo: 1, Role: model.RoleAssistant, Content: []model.ContentBlock{
			{Type: model.BlockTypeToolUse, ToolUseID: "tu_1", ToolName: "read"},
			{Type: model.BlockTypeToolUse, ToolUseID: "tu_2", ToolName: "search"},
		}},
		{Seq: 3, RunID: "run_1", StepNo: 1, Role: model.RoleToolResult, Content: []model.ContentBlock{
			{Type: model.BlockTypeToolResult, ToolUseID: "tu_1", ToolOutput: "out1"},
		}},
		{Seq: 4, RunID: "run_1", StepNo: 1, Role: model.RoleToolResult, Content: []model.ContentBlock{
			{Type: model.BlockTypeToolResult, ToolUseID: "tu_2", ToolOutput: "out2"},
		}},
		{Seq: 5, RunID: "run_1", StepNo: 2, Role: model.RoleAssistant, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "done"}}},
	}

	// Safe cuts: 0, 1, 4, 5. Unsafe cuts: 2 (both unpaired), 3 (tu_2 still unpaired).
	for _, seq := range []int64{0, 1, 4, 5} {
		if err := store.ValidateSafeMessageBoundary(msgs, seq); err != nil {
			t.Fatalf("ValidateSafeMessageBoundary(seq=%d) unexpected err = %v", seq, err)
		}
	}
	for _, seq := range []int64{2, 3} {
		err := store.ValidateSafeMessageBoundary(msgs, seq)
		assertErrIs(t, err, store.ErrIncompleteStep)
	}

	// FindSafeBoundarySeq never splits a tool_use/tool_result group and handles unsorted input.
	unsorted := []store.StoredMessage{msgs[4], msgs[2], msgs[0], msgs[3], msgs[1]}
	findCases := []struct {
		maxSeq    int64
		wantSeq   int64
		wantFound bool
	}{
		{maxSeq: 0, wantSeq: 0, wantFound: false},
		{maxSeq: 1, wantSeq: 1, wantFound: true},
		{maxSeq: 2, wantSeq: 1, wantFound: true},
		{maxSeq: 3, wantSeq: 1, wantFound: true},
		{maxSeq: 4, wantSeq: 4, wantFound: true},
		{maxSeq: 5, wantSeq: 5, wantFound: true},
		{maxSeq: 99, wantSeq: 5, wantFound: true},
	}
	for _, tc := range findCases {
		got, ok := store.FindSafeBoundarySeq(unsorted, tc.maxSeq)
		if got != tc.wantSeq || ok != tc.wantFound {
			t.Fatalf("FindSafeBoundarySeq(maxSeq=%d) = (%d, %v), want (%d, %v)", tc.maxSeq, got, ok, tc.wantSeq, tc.wantFound)
		}
	}
	// Verify caller slice was not mutated in place.
	if unsorted[0].Seq != 5 {
		t.Fatalf("FindSafeBoundarySeq mutated caller slice order: first seq=%d", unsorted[0].Seq)
	}

	// No safe cut when the very first message is an unpaired tool_use.
	if seq, ok := store.FindSafeBoundarySeq(msgs[1:], 3); ok || seq != 0 {
		t.Fatalf("FindSafeBoundarySeq(no safe cut) = (%d, %v), want (0, false)", seq, ok)
	}

	// Store.ValidateForkBoundary enforces both DB unfinished-action check and shared safe boundary check.
	st := openTestStore(t)
	sess, err := st.CreateSession(ctx, store.Session{Title: "BoundaryCheck"})
	if err != nil {
		t.Fatal(err)
	}
	run, err := st.CreateRun(ctx, store.Run{SessionID: sess.ID, Status: store.RunStatusQueued})
	if err != nil {
		t.Fatal(err)
	}
	run, err = st.AcquireRunLease(ctx, run.ID, run.Epoch)
	if err != nil {
		t.Fatal(err)
	}
	uMsg, err := st.AppendMessage(ctx, store.StoredMessage{
		SessionID: sess.ID, Role: model.RoleUser,
		Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "go"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	aMsg, _, err := st.CommitAssistantStepActions(ctx, store.CommitStepActionsParams{
		RunID: run.ID, ExpectedEpoch: run.Epoch, StepNo: 1,
		Message: store.StoredMessage{
			Role: model.RoleAssistant, StopReason: model.StopReasonToolUse,
			Content: []model.ContentBlock{{Type: model.BlockTypeToolUse, ToolUseID: "tu_db", ToolName: "read"}},
		},
		Actions: []store.Action{{ToolUseID: "tu_db", ToolName: "read"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.ValidateForkBoundary(ctx, sess.ID, uMsg.Seq); err != nil {
		t.Fatalf("ValidateForkBoundary(user seq) err = %v", err)
	}
	assertErrIs(t, st.ValidateForkBoundary(ctx, sess.ID, aMsg.Seq), store.ErrIncompleteStep)
	assertErrIs(t, st.ValidateForkBoundary(ctx, "", 1), store.ErrInvalidInput)
}

func TestSafeMessageBoundaryAndFork_SkipsAbortedAndErroredPartialToolUse(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	st := openTestStore(t)
	sess, err := st.CreateSession(ctx, store.Session{Title: "AbortedStreamCutPoint"})
	if err != nil {
		t.Fatal(err)
	}

	// seq=1: user prompt
	if _, err := st.AppendMessage(ctx, store.StoredMessage{
		SessionID: sess.ID, Role: model.RoleUser,
		Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "turn 1"}},
	}); err != nil {
		t.Fatal(err)
	}
	// seq=2: aborted mid-stream assistant message carrying an incomplete tool_use (no actions, no tool_result).
	if _, err := st.AppendMessage(ctx, store.StoredMessage{
		SessionID: sess.ID, Role: model.RoleAssistant, StopReason: model.StopReasonAborted,
		Content: []model.ContentBlock{{Type: model.BlockTypeToolUse, ToolUseID: "call_aborted", ToolName: "bash"}},
	}); err != nil {
		t.Fatal(err)
	}
	// seq=3: stream-errored assistant message carrying an incomplete tool_use (no actions, no tool_result).
	if _, err := st.AppendMessage(ctx, store.StoredMessage{
		SessionID: sess.ID, Role: model.RoleAssistant, StopReason: model.StopReasonError,
		Content: []model.ContentBlock{{Type: model.BlockTypeToolUse, ToolUseID: "call_errored", ToolName: "read"}},
	}); err != nil {
		t.Fatal(err)
	}
	// seq=4: next turn user prompt
	if _, err := st.AppendMessage(ctx, store.StoredMessage{
		SessionID: sess.ID, Role: model.RoleUser,
		Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "turn 2"}},
	}); err != nil {
		t.Fatal(err)
	}
	// seq=5..6: real tool_use + paired tool_result
	if _, err := st.AppendMessage(ctx, store.StoredMessage{
		SessionID: sess.ID, Role: model.RoleAssistant, StopReason: model.StopReasonToolUse, StepNo: 2,
		Content: []model.ContentBlock{{Type: model.BlockTypeToolUse, ToolUseID: "call_ok", ToolName: "read"}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AppendMessage(ctx, store.StoredMessage{
		SessionID: sess.ID, Role: model.RoleToolResult, StepNo: 2,
		Content: []model.ContentBlock{{Type: model.BlockTypeToolResult, ToolUseID: "call_ok", ToolName: "read", ToolOutput: "ok"}},
	}); err != nil {
		t.Fatal(err)
	}

	msgs, err := st.ListMessages(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	// Slicing at seq=5 splits a real tool_use/tool_result pair -> MUST still fail.
	assertErrIs(t, store.ValidateSafeMessageBoundary(msgs, 5), store.ErrIncompleteStep)
	// Slicing at seq=6 includes the complete turn after aborted/errored turns -> MUST succeed.
	if err := store.ValidateSafeMessageBoundary(msgs, 6); err != nil {
		t.Fatalf("ValidateSafeMessageBoundary(6) err = %v, want nil", err)
	}
	gotSeq, ok := store.FindSafeBoundarySeq(msgs, 6)
	if !ok || gotSeq != 6 {
		t.Fatalf("FindSafeBoundarySeq(6) = (%d, %v), want (6, true)", gotSeq, ok)
	}
	// ForkSession at seq=6 must succeed rather than being permanently stuck at seq=1.
	child, err := st.ForkSession(ctx, store.ForkSessionParams{SourceSessionID: sess.ID, UpToSeq: 6})
	if err != nil {
		t.Fatalf("ForkSession(UpToSeq: 6) err = %v, want nil", err)
	}
	if child.ForkedUpToSeq != 6 {
		t.Fatalf("child.ForkedUpToSeq = %d, want 6", child.ForkedUpToSeq)
	}
}
