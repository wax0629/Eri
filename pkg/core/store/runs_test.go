package store_test

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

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
