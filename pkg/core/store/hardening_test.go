package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/wax0629/eri/internal/testkit"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
)

func TestStoreOpenReadOnlyAndFixedNanoTimeOrderingIssue89(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "state.db")

	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	_, sess := seedProjectSession(t, st)

	// Verify fixed 9-digit nanosecond UTC timestamps sort chronologically within the same second.
	// Previously RFC3339Nano dropped trailing zeros (".51Z" < ".5Z" and ".1Z" < "00Z").
	base := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	offsets := []time.Duration{0, 100 * time.Millisecond, 500 * time.Millisecond, 510 * time.Millisecond}
	wantIDs := make([]string, len(offsets))
	for i, off := range offsets {
		created, err := st.CreateRun(ctx, store.Run{SessionID: sess.ID, Status: store.RunStatusQueued})
		if err != nil {
			t.Fatalf("CreateRun[%d]: %v", i, err)
		}
		wantIDs[i] = created.ID
		// Force exact sub-second timestamps via fixed 9-digit layout to mirror formatTime output.
		tsStr := base.Add(off).UTC().Format("2006-01-02T15:04:05.000000000Z")
		if _, err := st.DB().ExecContext(ctx, `UPDATE runs SET created_at = ?, updated_at = ? WHERE id = ?`, tsStr, tsStr, created.ID); err != nil {
			t.Fatalf("set timestamp %s: %v", created.ID, err)
		}
	}
	runs, err := st.ListRuns(ctx, sess.ID)
	if err != nil {
		t.Fatalf("ListRuns: %v", err)
	}
	if len(runs) != len(wantIDs) {
		t.Fatalf("len(runs) = %d, want %d", len(runs), len(wantIDs))
	}
	for i, wantID := range wantIDs {
		if runs[i].ID != wantID {
			t.Fatalf("runs[%d].ID = %q, want %q (same-second ordering broken)", i, runs[i].ID, wantID)
		}
	}

	// Verify newly inserted row uses fixed 9-digit nanosecond format in SQLite.
	var rawCreated string
	if err := st.DB().QueryRowContext(ctx, `SELECT created_at FROM sessions WHERE id = ?`, sess.ID).Scan(&rawCreated); err != nil {
		t.Fatal(err)
	}
	if len(rawCreated) != len("2006-01-02T15:04:05.000000000Z") {
		t.Fatalf("stored timestamp %q does not use fixed 9-digit nanosecond UTC format", rawCreated)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	// OpenReadOnly rejects migrations, rejects writes, and reads cleanly even from a read-only directory.
	if _, err := store.OpenReadOnly(dbPath, store.WithMigration("ext", []string{"SELECT 1;"})); !errors.Is(err, store.ErrReadOnly) {
		t.Fatalf("OpenReadOnly(WithMigration) = %v, want ErrReadOnly", err)
	}
	if _, err := store.OpenReadOnly(filepath.Join(dir, "missing.db")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("OpenReadOnly(missing) = %v, want os.ErrNotExist", err)
	}

	if runtime.GOOS != "windows" {
		if err := os.Chmod(dir, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	}

	ro, err := store.OpenReadOnly(dbPath)
	if err != nil {
		t.Fatalf("OpenReadOnly on read-only dir: %v", err)
	}
	defer func() { _ = ro.Close() }()
	if !ro.ReadOnly() {
		t.Fatal("ReadOnly() = false, want true")
	}
	gotRuns, err := ro.ListRuns(ctx, sess.ID)
	if err != nil || len(gotRuns) != len(wantIDs) {
		t.Fatalf("OpenReadOnly ListRuns = (%d, %v), want %d", len(gotRuns), err, len(wantIDs))
	}
	if _, err := ro.CreateProject(ctx, store.Project{Name: "blocked"}); !errors.Is(err, store.ErrReadOnly) {
		t.Fatalf("write on OpenReadOnly = %v, want ErrReadOnly", err)
	}
	if err := ro.RegisterMigration("ext", []string{"SELECT 1;"}); !errors.Is(err, store.ErrReadOnly) {
		t.Fatalf("RegisterMigration on OpenReadOnly = %v, want ErrReadOnly", err)
	}
}

func TestCommitRunStepFenceAndSteerDiscardOnAbortIssue89(t *testing.T) {
	t.Parallel()

	st := openTestStore(t)
	ctx := context.Background()
	_, sess := seedProjectSession(t, st)
	run := seedActiveRun(t, st, sess.ID)

	// Bare AppendMessage rejects run-scoped messages so callers cannot bypass epoch fencing.
	_, err := st.AppendMessage(ctx, store.StoredMessage{
		SessionID: sess.ID, RunID: run.ID, StepNo: 1, Role: model.RoleAssistant,
		Content: []model.ContentBlock{testkit.TextBlock("un-fenced")},
	})
	assertErrIs(t, err, store.ErrInvalidInput)

	// Advance lease epoch from 1 -> 2; stale executor (epoch=1) must be rejected without writing history.
	leased, err := st.AcquireRunLease(ctx, run.ID, run.Epoch)
	if err != nil || leased.Epoch != 2 {
		t.Fatalf("AcquireRunLease = (%+v, %v), want epoch 2", leased, err)
	}
	step1 := 1
	_, err = st.CommitRunStep(ctx, store.CommitRunStepParams{
		RunID:         run.ID,
		ExpectedEpoch: 1,
		StepNo:        &step1,
		Messages: []store.StoredMessage{{
			Role: model.RoleAssistant, Content: []model.ContentBlock{testkit.TextBlock("stale msg")},
		}},
	})
	assertErrIs(t, err, store.ErrStaleEpoch)
	if msgs, err := st.ListMessages(ctx, sess.ID); err != nil || len(msgs) != 0 {
		t.Fatalf("messages after stale CommitRunStep = (%d, %v), want 0", len(msgs), err)
	}

	// Enqueue two steers bound to run + one queued steer (RunID empty) for the next run,
	// and verify cross-session RunID binding is rejected.
	otherSess, err := st.CreateSession(ctx, store.Session{ProjectID: sess.ProjectID, Title: "OtherSession"})
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = st.EnqueueEvent(ctx, store.InboxEvent{
		IdempotencyKey: "cross-sess-run-bind", SessionID: otherSess.ID, Type: "steer", RunID: run.ID, Payload: []byte(`{"text":"bad"}`),
	})
	assertErrIs(t, err, store.ErrInvalidInput)

	steer1, _, err := st.EnqueueEvent(ctx, store.InboxEvent{
		IdempotencyKey: "steer-1", SessionID: sess.ID, Type: "steer", RunID: run.ID, Payload: []byte(`{"text":"keep tests"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	steer2, _, err := st.EnqueueEvent(ctx, store.InboxEvent{
		IdempotencyKey: "steer-2", SessionID: sess.ID, Type: "steer", RunID: run.ID, Payload: []byte(`{"text":"aborted steer"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	queuedNextSteer, _, err := st.EnqueueEvent(ctx, store.InboxEvent{
		IdempotencyKey: "steer-queued-next", SessionID: sess.ID, Type: "steer", Payload: []byte(`{"text":"for next run"}`),
	})
	if err != nil {
		t.Fatal(err)
	}

	res, err := st.CommitRunStep(ctx, store.CommitRunStepParams{
		RunID:           run.ID,
		ExpectedEpoch:   leased.Epoch,
		StepNo:          &step1,
		ConsumeEventIDs: []string{steer1.ID},
		Messages: []store.StoredMessage{
			{Role: model.RoleUser, Content: []model.ContentBlock{testkit.TextBlock("keep tests")}},
			{Role: model.RoleAssistant, Content: []model.ContentBlock{testkit.TextBlock("aborted reply")}, StopReason: model.StopReasonAborted},
		},
		ToStatus:   store.RunStatusAborted,
		StopReason: model.StopReasonAborted,
	})
	if err != nil {
		t.Fatalf("CommitRunStep(abort): %v", err)
	}
	if res.Run.Status != store.RunStatusAborted || res.Run.CurrentStep != 1 || len(res.Messages) != 2 || res.DiscardedSteerCount != 1 {
		t.Fatalf("CommitRunStep(abort) result = %+v", res)
	}
	if len(res.DiscardedSteerEventIDs) != 1 || res.DiscardedSteerEventIDs[0] != steer2.ID {
		t.Fatalf("CommitRunStep(abort) DiscardedSteerEventIDs = %v, want [%s]", res.DiscardedSteerEventIDs, steer2.ID)
	}

	// queuedNextSteer (RunID=NULL) must survive run's abort and be claimed cleanly by the next run!
	gotQueued, err := st.GetEvent(ctx, queuedNextSteer.IdempotencyKey)
	if err != nil || gotQueued.Status != store.InboxEventStatusPending || gotQueued.RunID != "" {
		t.Fatalf("queuedNextSteer after run abort = (%+v, %v), want pending with empty RunID", gotQueued, err)
	}
	claimedQueued, err := st.ClaimNextRunnableSession(ctx, "full")
	if err != nil || claimedQueued == nil || claimedQueued.Event.ID != queuedNextSteer.ID {
		t.Fatalf("ClaimNextRunnableSession for queuedNextSteer = (%+v, %v), want %s", claimedQueued, err, queuedNextSteer.ID)
	}
	if _, err := st.TransitionRunStatus(ctx, store.TransitionRunParams{
		RunID: claimedQueued.Run.ID, ExpectedEpoch: claimedQueued.Run.Epoch, ToStatus: store.RunStatusCompleted, StopReason: model.StopReasonStop,
	}); err != nil {
		t.Fatal(err)
	}

	// Verify TransitionRunStatusWithResult returns run-scoped discarded steer EventIDs in FIFO order.
	runDiscardTrans := seedActiveRun(t, st, sess.ID)
	trSteerA, _, err := st.EnqueueEvent(ctx, store.InboxEvent{
		IdempotencyKey: "trans-discard-a", SessionID: sess.ID, Type: "steer", RunID: runDiscardTrans.ID, Payload: []byte(`{"text":"a"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	trSteerB, _, err := st.EnqueueEvent(ctx, store.InboxEvent{
		IdempotencyKey: "trans-discard-b", SessionID: sess.ID, Type: "steer", RunID: runDiscardTrans.ID, Payload: []byte(`{"text":"b"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	trRes, err := st.TransitionRunStatusWithResult(ctx, store.TransitionRunParams{
		RunID: runDiscardTrans.ID, ExpectedEpoch: runDiscardTrans.Epoch, ToStatus: store.RunStatusFailed, StopReason: model.StopReasonError,
	})
	if err != nil {
		t.Fatalf("TransitionRunStatusWithResult(failed): %v", err)
	}
	if trRes.Run.Status != store.RunStatusFailed || len(trRes.DiscardedSteerEventIDs) != 2 ||
		trRes.DiscardedSteerEventIDs[0] != trSteerA.ID || trRes.DiscardedSteerEventIDs[1] != trSteerB.ID {
		t.Fatalf("TransitionRunStatusWithResult = %+v, want discarded [%s, %s]", trRes, trSteerA.ID, trSteerB.ID)
	}

	// steer1 is claimed, steer2 is discarded, and ClaimNextRunnableSession must NOT auto-start a new run.
	got1, err := st.GetEvent(ctx, steer1.IdempotencyKey)
	if err != nil || got1.Status != store.InboxEventStatusClaimed || got1.ClaimedAt == nil {
		t.Fatalf("steer1 = (%+v, %v), want claimed", got1, err)
	}
	got2, err := st.GetEvent(ctx, steer2.IdempotencyKey)
	if err != nil || got2.Status != store.InboxEventStatusDiscarded || got2.DiscardedAt == nil {
		t.Fatalf("steer2 = (%+v, %v), want discarded", got2, err)
	}
	claimed, err := st.ClaimNextRunnableSession(ctx, "full")
	if err != nil || claimed != nil {
		t.Fatalf("ClaimNextRunnableSession after aborted steer = (%+v, %v), want nil", claimed, err)
	}

	// Contrast: normal completed run leaves a boundary steer pending so the next run picks it up.
	run2 := seedActiveRun(t, st, sess.ID)
	if _, _, err := st.EnqueueEvent(ctx, store.InboxEvent{
		IdempotencyKey: "steer-after-complete", SessionID: sess.ID, Type: "steer", Payload: []byte(`{"text":"follow up"}`),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CommitRunStep(ctx, store.CommitRunStepParams{
		RunID: run2.ID, ExpectedEpoch: run2.Epoch, ToStatus: store.RunStatusCompleted, StopReason: model.StopReasonStop,
	}); err != nil {
		t.Fatal(err)
	}
	nextRun, err := st.ClaimNextRunnableSession(ctx, "full")
	if err != nil || nextRun == nil || nextRun.Event.IdempotencyKey != "steer-after-complete" {
		t.Fatalf("ClaimNextRunnableSession after completed run = (%+v, %v), want steer-after-complete", nextRun, err)
	}
}

func TestForkRejectsIncompleteStepAndSplitToolPairIssue89(t *testing.T) {
	t.Parallel()

	st := openTestStore(t)
	ctx := context.Background()
	_, sess := seedProjectSession(t, st)
	run := seedActiveRun(t, st, sess.ID)

	// Step 0 user prompt (seq 1) — clean complete boundary.
	if _, err := st.CommitRunStep(ctx, store.CommitRunStepParams{
		RunID: run.ID, ExpectedEpoch: run.Epoch,
		Messages: []store.StoredMessage{{
			StepNo: 0, Role: model.RoleUser, Content: []model.ContentBlock{testkit.TextBlock("run tools")},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	// Step 1 assistant(tool_use) + 2 pending actions (seq 2) — incomplete step!
	_, acts, err := st.CommitAssistantStepActions(ctx, store.CommitStepActionsParams{
		RunID: run.ID, ExpectedEpoch: run.Epoch, StepNo: 1,
		Message: store.StoredMessage{
			Role:       model.RoleAssistant,
			StopReason: model.StopReasonToolUse,
			Content: []model.ContentBlock{
				testkit.ToolUseBlock("call_a", "tool_a", `{}`),
				testkit.ToolUseBlock("call_b", "tool_b", `{}`),
			},
		},
		Actions: []store.Action{
			{ToolUseID: "call_a", ToolName: "tool_a", ArgsJSON: []byte(`{}`), SideEffect: true},
			{ToolUseID: "call_b", ToolName: "tool_b", ArgsJSON: []byte(`{}`), SideEffect: true},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Mark A accepted (with full result) and B running (simulating mid-step crash).
	if _, err := st.TransitionActionState(ctx, store.TransitionActionParams{
		ActionID: acts[0].ID, ExpectedEpoch: run.Epoch, ToState: store.ActionStateRunning,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.TransitionActionState(ctx, store.TransitionActionParams{
		ActionID: acts[0].ID, ExpectedEpoch: run.Epoch, ToState: store.ActionStateAccepted,
		ResultSummary: "summary", ResultContent: "full-payload",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.TransitionActionState(ctx, store.TransitionActionParams{
		ActionID: acts[1].ID, ExpectedEpoch: run.Epoch, ToState: store.ActionStateRunning,
	}); err != nil {
		t.Fatal(err)
	}

	// Forking at incomplete step 1 by (run_id, step_no) or explicit UpToSeq=2 must fail with ErrIncompleteStep.
	_, err = st.ResolveForkSeq(ctx, sess.ID, run.ID, 1)
	assertErrIs(t, err, store.ErrIncompleteStep)
	_, err = st.ForkSession(ctx, store.ForkSessionParams{SourceSessionID: sess.ID, RunID: run.ID, StepNo: 1})
	assertErrIs(t, err, store.ErrIncompleteStep)
	_, err = st.ForkSession(ctx, store.ForkSessionParams{SourceSessionID: sess.ID, UpToSeq: 2})
	assertErrIs(t, err, store.ErrIncompleteStep)

	// Forking at earlier complete step 0 (seq 1) still succeeds even while step 1 is incomplete!
	forkedPrev, err := st.ForkSession(ctx, store.ForkSessionParams{SourceSessionID: sess.ID, RunID: run.ID, StepNo: 0})
	if err != nil || forkedPrev.ForkedUpToSeq != 1 {
		t.Fatalf("ForkSession(step 0) = (%+v, %v), want upToSeq=1", forkedPrev, err)
	}

	// Complete B and commit paired tool_result (seq 3).
	if _, err := st.TransitionActionState(ctx, store.TransitionActionParams{
		ActionID: acts[1].ID, ExpectedEpoch: run.Epoch, ToState: store.ActionStateAccepted, ResultContent: "b-ok",
	}); err != nil {
		t.Fatal(err)
	}
	step1 := 1
	if _, err := st.CommitRunStep(ctx, store.CommitRunStepParams{
		RunID: run.ID, ExpectedEpoch: run.Epoch, StepNo: &step1,
		Messages: []store.StoredMessage{{
			StepNo: 1, Role: model.RoleToolResult,
			Content: []model.ContentBlock{
				testkit.ToolResultBlock("call_a", "tool_a", "full-payload"),
				testkit.ToolResultBlock("call_b", "tool_b", "b-ok"),
			},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	// Now (run, step 1) -> seq 3 succeeds, while explicit UpToSeq=2 (splitting the pair) is still rejected!
	forkedFull, err := st.ForkSession(ctx, store.ForkSessionParams{SourceSessionID: sess.ID, RunID: run.ID, StepNo: 1})
	if err != nil || forkedFull.ForkedUpToSeq != 3 {
		t.Fatalf("ForkSession(complete step 1) = (%+v, %v), want upToSeq=3", forkedFull, err)
	}
	_, err = st.ForkSession(ctx, store.ForkSessionParams{SourceSessionID: sess.ID, UpToSeq: 2})
	assertErrIs(t, err, store.ErrIncompleteStep)
}

func TestEnqueueEventCrossTypeIdempotencyConflict(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st := openTestStore(t)
	sess, err := st.CreateSession(ctx, store.Session{Title: "CrossTypeInbox"})
	if err != nil {
		t.Fatal(err)
	}

	ev1, ins1, err := st.EnqueueEvent(ctx, store.InboxEvent{
		IdempotencyKey: "k-steer-first", SessionID: sess.ID, Type: "steer", Payload: json.RawMessage(`{"text":"hi"}`),
	})
	if err != nil || !ins1 || ev1.Type != "steer" {
		t.Fatalf("EnqueueEvent(steer) = (%+v, %v, %v)", ev1, ins1, err)
	}
	// Same session + same type is idempotent.
	dup, insDup, err := st.EnqueueEvent(ctx, store.InboxEvent{
		IdempotencyKey: "k-steer-first", SessionID: sess.ID, Type: "steer", Payload: json.RawMessage(`{"text":"retry"}`),
	})
	if err != nil || insDup || dup.ID != ev1.ID {
		t.Fatalf("duplicate same-type EnqueueEvent = (%+v, %v, %v)", dup, insDup, err)
	}
	// Same session + different type must conflict in both orders.
	_, _, err = st.EnqueueEvent(ctx, store.InboxEvent{
		IdempotencyKey: "k-steer-first", SessionID: sess.ID, Type: "user_message", Payload: json.RawMessage(`{"text":"msg"}`),
	})
	assertErrIs(t, err, store.ErrConflict)

	if _, ins, err := st.EnqueueEvent(ctx, store.InboxEvent{
		IdempotencyKey: "k-msg-first", SessionID: sess.ID, Type: "user_message", Payload: json.RawMessage(`{"text":"msg"}`),
	}); err != nil || !ins {
		t.Fatalf("EnqueueEvent(user_message) = (%v, %v)", ins, err)
	}
	_, _, err = st.EnqueueEvent(ctx, store.InboxEvent{
		IdempotencyKey: "k-msg-first", SessionID: sess.ID, Type: "steer", Payload: json.RawMessage(`{"text":"steer"}`),
	})
	assertErrIs(t, err, store.ErrConflict)
}

func TestTransitionActionStateLeaseFencingAndManualUnknownResolution(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st := openTestStore(t)
	sess, err := st.CreateSession(ctx, store.Session{Title: "ActionLeaseFence"})
	if err != nil {
		t.Fatal(err)
	}
	run, err := st.CreateRun(ctx, store.Run{SessionID: sess.ID, Status: store.RunStatusRunning})
	if err != nil {
		t.Fatal(err)
	}
	_, acts, err := st.CommitAssistantStepActions(ctx, store.CommitStepActionsParams{
		RunID: run.ID, ExpectedEpoch: run.Epoch, StepNo: 1,
		Message: store.StoredMessage{
			Role: model.RoleAssistant, StopReason: model.StopReasonToolUse,
			Content: []model.ContentBlock{
				testkit.ToolUseBlock("call_ro", "read_file", `{}`),
				testkit.ToolUseBlock("call_se", "write_file", `{}`),
			},
		},
		Actions: []store.Action{
			{ToolUseID: "call_ro", ToolName: "read_file", ArgsJSON: []byte(`{}`)},
			{ToolUseID: "call_se", ToolName: "write_file", ArgsJSON: []byte(`{}`), SideEffect: true},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Omitted ExpectedEpoch (zero value) must NOT bypass lease fencing on active execution transitions.
	_, err = st.TransitionActionState(ctx, store.TransitionActionParams{
		ActionID: acts[0].ID, ToState: store.ActionStateRunning,
	})
	assertErrIs(t, err, store.ErrInvalidInput)

	// 2. Bump lease epoch -> stale epoch fails, zero epoch still fails, current epoch succeeds.
	leased, err := st.AcquireRunLease(ctx, run.ID, run.Epoch)
	if err != nil || leased.Epoch != 2 {
		t.Fatalf("AcquireRunLease = (%+v, %v)", leased, err)
	}
	_, err = st.TransitionActionState(ctx, store.TransitionActionParams{
		ActionID: acts[0].ID, ExpectedEpoch: 1, ToState: store.ActionStateRunning,
	})
	assertErrIs(t, err, store.ErrStaleEpoch)
	_, err = st.TransitionActionState(ctx, store.TransitionActionParams{
		ActionID: acts[0].ID, ExpectedEpoch: 0, ToState: store.ActionStateRunning,
	})
	assertErrIs(t, err, store.ErrInvalidInput)
	if _, err := st.TransitionActionState(ctx, store.TransitionActionParams{
		ActionID: acts[0].ID, ExpectedEpoch: leased.Epoch, ToState: store.ActionStateRunning,
	}); err != nil {
		t.Fatalf("TransitionActionState(valid epoch 2) = %v", err)
	}

	// Move side-effect action to UNKNOWN, then terminate Run as failed.
	if _, err := st.TransitionActionState(ctx, store.TransitionActionParams{
		ActionID: acts[1].ID, ExpectedEpoch: leased.Epoch, ToState: store.ActionStateRunning,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.TransitionActionState(ctx, store.TransitionActionParams{
		ActionID: acts[1].ID, ExpectedEpoch: leased.Epoch, ToState: store.ActionStateUnknown, ErrorMessage: "crashed",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.TransitionRunStatus(ctx, store.TransitionRunParams{
		RunID: run.ID, ExpectedEpoch: leased.Epoch, ToStatus: store.RunStatusFailed, StopReason: model.StopReasonError,
	}); err != nil {
		t.Fatal(err)
	}

	// 3. Execution transitions on a non-running Run are rejected even with matching epoch.
	_, err = st.TransitionActionState(ctx, store.TransitionActionParams{
		ActionID: acts[0].ID, ExpectedEpoch: leased.Epoch, ToState: store.ActionStateAccepted,
	})
	assertErrIs(t, err, store.ErrInvalidTransition)

	// 4. Post-crash manual resolution UNKNOWN -> ACCEPTED/BLOCKED succeeds on a failed Run
	//    without requiring an active lease, while still checking an explicitly provided wrong epoch.
	_, err = st.TransitionActionState(ctx, store.TransitionActionParams{
		ActionID: acts[1].ID, ExpectedEpoch: 1, ToState: store.ActionStateAccepted,
	})
	assertErrIs(t, err, store.ErrStaleEpoch)
	resolved, err := st.TransitionActionState(ctx, store.TransitionActionParams{
		ActionID: acts[1].ID, ToState: store.ActionStateAccepted, ResultSummary: "manually verified",
	})
	if err != nil || resolved.State != store.ActionStateAccepted {
		t.Fatalf("manual UNKNOWN -> ACCEPTED on failed run = (%+v, %v)", resolved, err)
	}
}

func TestValidateForkBoundaryScopedByRunAndStep(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st := openTestStore(t)
	sess, err := st.CreateSession(ctx, store.Session{Title: "ForkScopedToolUse"})
	if err != nil {
		t.Fatal(err)
	}

	// Run 1 Step 1 has an unpaired call_1 (no tool_result).
	run1, err := st.CreateRun(ctx, store.Run{SessionID: sess.ID, Status: store.RunStatusRunning})
	if err != nil {
		t.Fatal(err)
	}
	step1 := 1
	if _, err := st.CommitRunStep(ctx, store.CommitRunStepParams{
		RunID: run1.ID, ExpectedEpoch: run1.Epoch, StepNo: &step1,
		Messages: []store.StoredMessage{{
			StepNo: 1, Role: model.RoleAssistant,
			Content: []model.ContentBlock{testkit.ToolUseBlock("call_1", "read_file", `{}`)},
		}},
		ToStatus: store.RunStatusFailed, StopReason: model.StopReasonError,
	}); err != nil {
		t.Fatal(err)
	}

	// Run 2 Step 1 reuses call_1 and pairs it properly.
	run2, err := st.CreateRun(ctx, store.Run{SessionID: sess.ID, Status: store.RunStatusRunning})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CommitRunStep(ctx, store.CommitRunStepParams{
		RunID: run2.ID, ExpectedEpoch: run2.Epoch, StepNo: &step1,
		Messages: []store.StoredMessage{
			{StepNo: 1, Role: model.RoleAssistant, Content: []model.ContentBlock{testkit.ToolUseBlock("call_1", "read_file", `{}`)}},
			{StepNo: 1, Role: model.RoleToolResult, Content: []model.ContentBlock{testkit.ToolResultBlock("call_1", "read_file", "run2-ok")}},
		},
		ToStatus: store.RunStatusCompleted, StopReason: model.StopReasonStop,
	}); err != nil {
		t.Fatal(err)
	}
	// Run 2's tool_result for call_1 must NOT mask Run 1's unpaired call_1.
	_, err = st.ResolveForkSeq(ctx, sess.ID, run2.ID, 1)
	assertErrIs(t, err, store.ErrIncompleteStep)

	// Same-run multi-step reuse: Step 1 paired, Step 2 unpaired -> must be rejected.
	sess2, err := st.CreateSession(ctx, store.Session{Title: "ForkScopedMultiStep"})
	if err != nil {
		t.Fatal(err)
	}
	run3, err := st.CreateRun(ctx, store.Run{SessionID: sess2.ID, Status: store.RunStatusRunning})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CommitRunStep(ctx, store.CommitRunStepParams{
		RunID: run3.ID, ExpectedEpoch: run3.Epoch, StepNo: &step1,
		Messages: []store.StoredMessage{
			{StepNo: 1, Role: model.RoleAssistant, Content: []model.ContentBlock{testkit.ToolUseBlock("call_1", "read_file", `{}`)}},
			{StepNo: 1, Role: model.RoleToolResult, Content: []model.ContentBlock{testkit.ToolResultBlock("call_1", "read_file", "ok")}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	step2 := 2
	if _, err := st.CommitRunStep(ctx, store.CommitRunStepParams{
		RunID: run3.ID, ExpectedEpoch: run3.Epoch, StepNo: &step2,
		Messages: []store.StoredMessage{
			{StepNo: 2, Role: model.RoleAssistant, Content: []model.ContentBlock{testkit.ToolUseBlock("call_1", "read_file", `{}`)}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ResolveForkSeq(ctx, sess2.ID, run3.ID, 1); err != nil {
		t.Fatalf("ResolveForkSeq(step 1) unexpected error: %v", err)
	}
	_, err = st.ResolveForkSeq(ctx, sess2.ID, run3.ID, 2)
	assertErrIs(t, err, store.ErrIncompleteStep)
}
