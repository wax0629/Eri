package core

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wax0629/eri/internal/testkit"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
)

// TestForkSessionDeterministicShutdownInterleaving deterministically verifies that:
//  1. First Shutdown(ctx) obeys ctx.DeadlineExceeded while an in-flight ForkSession is blocked,
//     without prematurely closing owned EventBus/Store or running capability closers.
//  2. New operations are rejected immediately once Shutdown begins.
//  3. Once the in-flight ForkSession is released, it commits, publishes EventSessionUpdated,
//     and the background shutdown worker completes cleanup and closes owned EventBus/Store.
func TestForkSessionDeterministicShutdownInterleaving(t *testing.T) {
	t.Parallel()

	var closerRan atomic.Bool
	rt, err := New(
		WithHome(t.TempDir()),
		WithCapability(CapabilityRegistration{
			Module: "ext",
			Close: func(context.Context) error {
				closerRan.Store(true)
				return nil
			},
		}),
	)
	if err != nil {
		t.Fatalf("New() unexpected error: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	ctx := context.Background()
	sess, err := rt.Store().CreateSession(ctx, store.Session{Title: "DeterministicSource"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Store().AppendMessage(ctx, store.StoredMessage{
		SessionID: sess.ID,
		Role:      model.RoleUser,
		Content:   []model.ContentBlock{testkit.TextBlock("seed")},
	}); err != nil {
		t.Fatal(err)
	}

	sub, err := rt.Events().Subscribe(ctx, SubscribeOptions{BufferSize: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sub.Close() })

	inFork := make(chan struct{})
	releaseFork := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-releaseFork:
		default:
			close(releaseFork)
		}
	})
	rt.beforeForkStore = func() {
		close(inFork)
		<-releaseFork
	}

	type forkResult struct {
		sess store.Session
		err  error
	}
	forkDone := make(chan forkResult, 1)
	go func() {
		forked, forkErr := rt.ForkSession(ctx, ForkRequest{SourceSessionID: sess.ID, UpToSeq: 1})
		forkDone <- forkResult{sess: forked, err: forkErr}
	}()

	// Wait until ForkSession is guaranteed to have registered in opWG.
	<-inFork

	// First Shutdown(shortCtx) must honor its deadline instead of hanging forever.
	shortCtx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if err := rt.Shutdown(shortCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("first Shutdown(shortCtx) = %v, want %v", err, context.DeadlineExceeded)
	}

	// While in-flight ForkSession is still paused:
	// - new ops must already be rejected,
	// - capability closers must not have run yet,
	// - owned EventBus and Store must remain open.
	if _, err := rt.ForkSession(ctx, ForkRequest{SourceSessionID: sess.ID, UpToSeq: 1}); !errors.Is(err, ErrRuntimeClosed) {
		t.Fatalf("new ForkSession during Shutdown = %v, want %v", err, ErrRuntimeClosed)
	}
	if closerRan.Load() {
		t.Fatal("capability closer ran before in-flight ForkSession finished")
	}
	if _, err := rt.Store().GetSession(ctx, sess.ID); err != nil {
		t.Fatalf("owned Store closed while ForkSession still in flight: %v", err)
	}

	// Start a waiter for full shutdown completion and confirm it does not finish before release.
	shutdownDone := make(chan error, 1)
	go func() {
		shutdownDone <- rt.Shutdown(context.Background())
	}()
	select {
	case err := <-shutdownDone:
		t.Fatalf("Shutdown completed before in-flight ForkSession released (err=%v)", err)
	case <-time.After(20 * time.Millisecond):
	}

	// Release in-flight ForkSession and verify end-to-end commit, event delivery, and cleanup.
	close(releaseFork)

	res := <-forkDone
	if res.err != nil {
		t.Fatalf("in-flight ForkSession failed: %v", res.err)
	}
	if err := <-shutdownDone; err != nil {
		t.Fatalf("Shutdown completion error: %v", err)
	}
	if !closerRan.Load() {
		t.Fatal("capability closer did not run after in-flight ForkSession finished")
	}

	sawEvent := false
	for ev := range sub.Events() {
		if ev.Type == EventSessionUpdated && ev.SessionID == res.sess.ID {
			sawEvent = true
		}
	}
	if !sawEvent {
		t.Fatalf("in-flight ForkSession %s missed EventSessionUpdated before EventBus closed", res.sess.ID)
	}
	if _, err := rt.Events().Publish(Event{Type: EventSessionUpdated, SessionID: "after"}); !errors.Is(err, ErrEventBusClosed) {
		t.Fatalf("owned EventBus not closed after Shutdown completed: %v", err)
	}
	if _, err := rt.Store().GetSession(ctx, sess.ID); !errors.Is(err, store.ErrClosed) {
		t.Fatalf("owned Store not closed after Shutdown completed: %v", err)
	}
}

func TestExecuteRunTerminalPersistRespectsWriteLockDeadline(t *testing.T) {
	t.Parallel()

	rt, err := New(WithHome(t.TempDir()), WithDefaultModel("p/m"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	rt.terminalPersistTimeout = 40 * time.Millisecond
	t.Cleanup(func() { _ = rt.Close() })

	ctx := context.Background()
	sess, err := rt.Store().CreateSession(ctx, store.Session{Title: "LockContention"})
	if err != nil {
		t.Fatal(err)
	}
	run, err := rt.Store().CreateRun(ctx, store.Run{
		SessionID: sess.ID, ToolProfile: "full", Status: store.RunStatusRunning,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Hold the Store write lock longer than terminalPersistTimeout.
	locked := make(chan struct{})
	release := make(chan struct{})
	holderDone := make(chan error, 1)
	go func() {
		holderDone <- rt.Store().WithTx(ctx, func(_ *sql.Tx) error {
			close(locked)
			<-release
			return nil
		})
	}()
	<-locked

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	start := time.Now()
	_, execErr := rt.ExecuteRun(canceledCtx, run, RunExecOptions{})
	elapsed := time.Since(start)
	if !errors.Is(execErr, context.DeadlineExceeded) {
		t.Fatalf("ExecuteRun under held write lock = %v, want context.DeadlineExceeded", execErr)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("ExecuteRun blocked %v waiting for write lock, want prompt timeout", elapsed)
	}

	// Release lock and verify no background transaction committed aborted after timeout.
	close(release)
	if err := <-holderDone; err != nil {
		t.Fatalf("holder WithTx failed: %v", err)
	}
	persisted, err := rt.Store().GetRun(ctx, run.ID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if persisted.Status != store.RunStatusRunning {
		t.Fatalf("run status after timed-out abort = %s, want running (no background commit)", persisted.Status)
	}
}

func TestReconcileCommittedToolStepPreservesAcceptedResultsOnCancel(t *testing.T) {
	t.Parallel()

	rt, err := New(WithHome(t.TempDir()), WithDefaultModel("p/m"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	ctx := context.Background()
	sess, err := rt.Store().CreateSession(ctx, store.Session{Title: "AcceptedThenCanceled"})
	if err != nil {
		t.Fatal(err)
	}
	run, err := rt.Store().CreateRun(ctx, store.Run{
		SessionID: sess.ID, ToolProfile: "full", Status: store.RunStatusRunning,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, actions, err := rt.Store().CommitAssistantStepActions(ctx, store.CommitStepActionsParams{
		RunID: run.ID, ExpectedEpoch: run.Epoch, StepNo: 1,
		Message: store.StoredMessage{
			SessionID: sess.ID, RunID: run.ID, StepNo: 1, Role: model.RoleAssistant,
			Content:    []model.ContentBlock{testkit.ToolUseBlock("tu1", "echo", `{}`)},
			StopReason: model.StopReasonToolUse,
		},
		Actions: []store.Action{{
			RunID: run.ID, SessionID: sess.ID, StepNo: 1, ActionIndex: 0,
			ToolUseID: "tu1", ToolName: "echo", ArgsJSON: []byte(`{}`),
			SideEffect: false, State: store.ActionStatePending,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Store().TransitionActionState(ctx, store.TransitionActionParams{
		ActionID: actions[0].ID, ExpectedEpoch: run.Epoch, ToState: store.ActionStateRunning,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Store().TransitionActionState(ctx, store.TransitionActionParams{
		ActionID: actions[0].ID, ExpectedEpoch: run.Epoch, ToState: store.ActionStateAccepted,
		ResultSummary: "done", ResultContent: "accepted-full-output",
	}); err != nil {
		t.Fatal(err)
	}
	run.CurrentStep = 1

	// Simulate ctx cancellation right when persisting the RoleToolResult message after all actions ACCEPTED.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	completedBlocks := []model.ContentBlock{{
		Type: model.BlockTypeToolResult, ToolUseID: "tu1", ToolName: "echo", ToolOutput: "accepted-full-output",
	}}
	out, err := rt.reconcileCommittedToolStepAndTerminate(canceledCtx, run, 1, completedBlocks, context.Canceled)
	if err != nil {
		t.Fatalf("reconcileCommittedToolStepAndTerminate: %v", err)
	}
	if out.Status != store.RunStatusAborted || out.StopReason != model.StopReasonAborted {
		t.Fatalf("reconciled run = %+v, want aborted", out)
	}

	// ForkSession across step 1 must succeed because both ACCEPTED action and paired tool_result were durably saved.
	forked, err := rt.ForkSession(ctx, ForkRequest{SourceSessionID: sess.ID, RunID: run.ID, StepNo: 1})
	if err != nil {
		t.Fatalf("ForkSession after accepted-then-canceled tool_result commit: %v", err)
	}
	forkMsgs, err := rt.Store().ListMessages(ctx, forked.ID)
	if err != nil || len(forkMsgs) != 2 || forkMsgs[1].Role != model.RoleToolResult || forkMsgs[1].Content[0].ToolOutput != "accepted-full-output" {
		t.Fatalf("forked messages = (%+v, %v), want assistant + accepted tool_result", forkMsgs, err)
	}
}

func TestPauseSessionOptimisticConflictAndSlotHandoff(t *testing.T) {
	t.Parallel()

	rt, err := New(WithHome(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	ctx := context.Background()
	sess, err := rt.Store().CreateSession(ctx, store.Session{Title: "RacePause"})
	if err != nil {
		t.Fatal(err)
	}
	sub, err := rt.Events().Subscribe(ctx, SubscribeOptions{SessionID: sess.ID, BufferSize: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sub.Close() })

	// Simulate another writer bumping Session.Version between GetSession and UpdateSession.
	rt.beforeSessionUpdate = func() {
		latest, getErr := rt.Store().GetSession(ctx, sess.ID)
		if getErr != nil {
			t.Errorf("GetSession in hook: %v", getErr)
			return
		}
		latest.Title = "UpdatedConcurrently"
		if _, upErr := rt.Store().UpdateSession(ctx, latest); upErr != nil {
			t.Errorf("UpdateSession in hook: %v", upErr)
		}
	}

	if _, err := rt.PauseSession(ctx, sess.ID); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("PauseSession under concurrent update = %v, want store.ErrConflict", err)
	}
	select {
	case ev := <-sub.Events():
		t.Fatalf("unexpected event published on optimistic conflict: %+v", ev)
	default:
	}

	// Verify registerActiveSlot waits cleanly for previous slot release instead of overwriting.
	slot1 := &activeSessionSlot{sessionID: sess.ID, runID: "run_1", releasedCh: make(chan struct{})}
	slot2 := &activeSessionSlot{sessionID: sess.ID, runID: "run_2", releasedCh: make(chan struct{})}
	rt.registerActiveSlot(slot1)

	waitingForSlot1 := make(chan struct{}, 1)
	rt.onActiveSlotWait = func() {
		select {
		case waitingForSlot1 <- struct{}{}:
		default:
		}
	}

	registered2 := make(chan struct{})
	go func() {
		rt.registerActiveSlot(slot2)
		close(registered2)
	}()

	select {
	case <-waitingForSlot1:
	case <-registered2:
		t.Fatal("slot2 registered before observing slot1")
	case <-time.After(2 * time.Second):
		t.Fatal("slot2 did not enter wait branch for slot1")
	}
	select {
	case <-registered2:
		t.Fatal("slot2 registered before slot1 released")
	default:
	}

	rt.unregisterActiveSlot(sess.ID, slot1)
	select {
	case <-registered2:
	case <-time.After(2 * time.Second):
		t.Fatal("slot2 did not register after slot1 released")
	}
	rt.unregisterActiveSlot(sess.ID, slot2)
}

func TestSchedulerInternalResumeWakeupAndStrandedRunFinalizer(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	prov := model.NewReplayProvider([]model.ReplayTurn{
		{Events: []model.StreamEvent{
			{Type: model.StreamEventTextDelta, Delta: "woken"},
			{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
		}},
	})
	rt, err := New(
		WithHome(t.TempDir()),
		WithDefaultModel("anthropic/claude-sonnet-4-5"),
		WithModelSpec("anthropic/claude-sonnet-4-5", model.ModelSpec{
			Provider: "anthropic", WireAPI: model.WireAPIAnthropicMessages, Model: "claude-sonnet-4-5", ContextWindow: 128000,
		}),
		WithProvider("anthropic", prov),
		WithWorkerCount(1),
		WithPollInterval(30*time.Second),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	idleCh := make(chan struct{}, 8)
	rt.onWorkerIdle = func() {
		select {
		case idleCh <- struct{}{}:
		default:
		}
	}

	sess, err := rt.Store().CreateSession(ctx, store.Session{Title: "DeterministicWakeup", Paused: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, inserted, err := rt.SendUserMessage(ctx, SendUserMessageRequest{
		IdempotencyKey: "wake-1", SessionID: sess.ID, Text: "wake me immediately",
	}); err != nil || !inserted {
		t.Fatalf("SendUserMessage = (%v, %v)", inserted, err)
	}
	// Consume the pre-start enqueue signal so only Resume can wake the idle worker.
	select {
	case <-rt.wakeupCh:
	default:
		t.Fatal("missing enqueue signal")
	}
	if err := rt.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}

	// Confirm the single worker observed the paused queue and entered idle sleep (30s poll).
	select {
	case <-idleCh:
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not enter idle wait state")
	}

	// Single ResumeSession must wake the sleeping worker well below the 30s PollInterval.
	resumed, err := rt.ResumeSession(ctx, sess.ID)
	if err != nil || resumed.Paused {
		t.Fatalf("ResumeSession = (%+v, %v)", resumed, err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		runs, err := rt.Store().ListRuns(ctx, sess.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(runs) == 1 && runs[0].Status == store.RunStatusCompleted {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("ResumeSession did not wake worker before poll interval; runs=%+v", runs)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Verify finalizeStrandedRun: closes a still-owned running Run, but never overwrites
	// a run taken over by a newer epoch or an already terminal run.
	strandedSess, err := rt.Store().CreateSession(ctx, store.Session{Title: "Stranded"})
	if err != nil {
		t.Fatal(err)
	}
	ownedRun, err := rt.Store().CreateRun(ctx, store.Run{SessionID: strandedSess.ID, Status: store.RunStatusRunning})
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.finalizeStrandedRun(ctx, ownedRun, errors.New("transient verifyRunningLease error")); err != nil {
		t.Fatal(err)
	}
	afterOwned, err := rt.Store().GetRun(ctx, ownedRun.ID)
	if err != nil || afterOwned.Status != store.RunStatusFailed {
		t.Fatalf("stranded owned run = (%+v, %v), want failed", afterOwned, err)
	}

	// Already terminal run must remain completed.
	if err := rt.finalizeStrandedRun(ctx, afterOwned, errors.New("should not overwrite terminal")); err != nil {
		t.Fatal(err)
	}
	if stillFailed, err := rt.Store().GetRun(ctx, ownedRun.ID); err != nil || stillFailed.Status != store.RunStatusFailed || stillFailed.ErrorMessage != afterOwned.ErrorMessage {
		t.Fatalf("terminal run overwritten: %+v (err=%v)", stillFailed, err)
	}

	// Run whose epoch was incremented by a newer owner must not be touched by stale worker.
	stolenRun, err := rt.Store().CreateRun(ctx, store.Run{SessionID: strandedSess.ID, Status: store.RunStatusRunning})
	if err != nil {
		t.Fatal(err)
	}
	newerOwner, err := rt.Store().AcquireRunLease(ctx, stolenRun.ID, stolenRun.Epoch)
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.finalizeStrandedRun(ctx, stolenRun, errors.New("stale worker error")); err != nil {
		t.Fatal(err)
	}
	currentStolen, err := rt.Store().GetRun(ctx, stolenRun.ID)
	if err != nil || currentStolen.Status != store.RunStatusRunning || currentStolen.Epoch != newerOwner.Epoch {
		t.Fatalf("stale finalizer touched newer epoch run: %+v (err=%v)", currentStolen, err)
	}
}

func TestSteerClosingSlotFallbackAndAbortReleaseHandoff(t *testing.T) {
	t.Parallel()

	prov := model.NewReplayProvider([]model.ReplayTurn{
		{Events: []model.StreamEvent{
			{Type: model.StreamEventTextDelta, Delta: "closing-next-ok"},
			{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
		}},
		{Events: []model.StreamEvent{
			{Type: model.StreamEventTextDelta, Delta: "after-abort-ok"},
			{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
		}},
	})
	rt, err := New(
		WithHome(t.TempDir()),
		WithDefaultModel("anthropic/claude-sonnet-4-5"),
		WithModelSpec("anthropic/claude-sonnet-4-5", testkit.Spec("anthropic", model.WireAPIAnthropicMessages, "claude-sonnet-4-5")),
		WithProvider("anthropic", prov),
		WithWorkerCount(1),
		// Long poll interval ensures only explicit slot-release wakeup can start the next Run quickly.
		WithPollInterval(30*time.Second),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	ctx := context.Background()
	if err := rt.Start(ctx); err != nil {
		t.Fatal(err)
	}

	sess, err := rt.Store().CreateSession(ctx, store.Session{Title: "ClosingFallback"})
	if err != nil {
		t.Fatal(err)
	}

	// 1. slotPhaseCompleting: Steer waits deterministically for slot release before persisting
	//    so a failed completion/crash cannot discard a Steer already promised to the next Run,
	//    and AbortSession returns (false, nil) once completion has won arbitration.
	run1, err := rt.Store().CreateRun(ctx, store.Run{SessionID: sess.ID, Status: store.RunStatusRunning})
	if err != nil {
		t.Fatal(err)
	}
	var cancel1Called atomic.Bool
	slot1 := &activeSessionSlot{
		sessionID:  sess.ID,
		runID:      run1.ID,
		runCancel:  func() { cancel1Called.Store(true) },
		releasedCh: make(chan struct{}),
		phase:      slotPhaseCompleting,
	}
	rt.registerActiveSlot(slot1)

	if ok, err := rt.AbortSession(ctx, sess.ID); err != nil || ok || cancel1Called.Load() {
		t.Fatalf("AbortSession on completing slot = (%v, %v, canceled=%v), want (false, nil, false)", ok, err, cancel1Called.Load())
	}

	type steerOut struct {
		res SteerResult
		err error
	}
	waitEntered := make(chan struct{}, 4)
	rt.onSteerSlotWait = func() {
		select {
		case waitEntered <- struct{}{}:
		default:
		}
	}

	completingCtx, cancelCompleting := context.WithTimeout(ctx, 2*time.Second)
	defer cancelCompleting()
	out1Ch := make(chan steerOut, 1)
	go func() {
		r, sErr := rt.Steer(completingCtx, SteerRequest{
			IdempotencyKey: "closing-fallback-1",
			SessionID:      sess.ID,
			Text:           "run after completed",
		})
		out1Ch <- steerOut{res: r, err: sErr}
	}()

	select {
	case <-waitEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("Steer did not enter wait branch for completing slot")
	}
	select {
	case got := <-out1Ch:
		t.Fatalf("Steer returned prematurely before completing slot released: %+v", got)
	default:
	}

	if _, err := rt.Store().TransitionRunStatus(ctx, store.TransitionRunParams{
		RunID: run1.ID, ExpectedEpoch: run1.Epoch, ToStatus: store.RunStatusCompleted, StopReason: model.StopReasonStop,
	}); err != nil {
		t.Fatal(err)
	}
	rt.unregisterActiveSlot(sess.ID, slot1)
	rt.signalWakeup()

	select {
	case got := <-out1Ch:
		if got.err != nil || got.res.Disposition != SteerQueuedNextRun || got.res.EventID == "" || got.res.Duplicate {
			t.Fatalf("Steer after completing slot release = (%+v, %v), want fresh SteerQueuedNextRun", got.res, got.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Steer after completing slot release")
	}

	deadline := time.Now().Add(2 * time.Second)
	for {
		runs, err := rt.Store().ListRuns(ctx, sess.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(runs) == 2 && runs[1].Status == store.RunStatusCompleted {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("next Run did not wake up before 30s poll interval; runs=%+v", runs)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// 2. slotPhaseAborting: Steer waits deterministically for slot release so
	//    the aborting Run's discardPendingSteersTx cannot swallow a newly queued Steer,
	//    and respects caller ctx cancellation while waiting.
	runAborted, err := rt.Store().CreateRun(ctx, store.Run{SessionID: sess.ID, Status: store.RunStatusRunning})
	if err != nil {
		t.Fatal(err)
	}
	slot2 := &activeSessionSlot{
		sessionID:  sess.ID,
		runID:      runAborted.ID,
		releasedCh: make(chan struct{}),
		phase:      slotPhaseAborting,
	}
	rt.registerActiveSlot(slot2)

	shortCtx, cancelShort := context.WithTimeout(ctx, 25*time.Millisecond)
	defer cancelShort()
	if _, err := rt.Steer(shortCtx, SteerRequest{
		IdempotencyKey: "canceled-while-aborting",
		SessionID:      sess.ID,
		Text:           "should cancel cleanly",
	}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Steer with short ctx on aborting slot = %v, want DeadlineExceeded", err)
	}
	// Drain any hook token emitted by the short-ctx wait above.
	for len(waitEntered) > 0 {
		<-waitEntered
	}

	// AbortSession on an already committed slot returns (false, nil).
	slot2.mu.Lock()
	slot2.phase = slotPhaseCommitted
	slot2.mu.Unlock()
	if ok, err := rt.AbortSession(ctx, sess.ID); err != nil || ok {
		t.Fatalf("AbortSession on committed slot = (%v, %v), want (false, nil)", ok, err)
	}
	slot2.mu.Lock()
	slot2.phase = slotPhaseAborting
	slot2.mu.Unlock()

	abortWaitCtx, cancelAbortWait := context.WithTimeout(ctx, 2*time.Second)
	defer cancelAbortWait()
	outCh := make(chan steerOut, 1)
	go func() {
		r, sErr := rt.Steer(abortWaitCtx, SteerRequest{
			IdempotencyKey: "after-abort-release-1",
			SessionID:      sess.ID,
			Text:           "queued cleanly after abort commit",
		})
		outCh <- steerOut{res: r, err: sErr}
	}()

	select {
	case <-waitEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("Steer did not enter wait branch for aborting slot")
	}
	select {
	case got := <-outCh:
		t.Fatalf("Steer returned prematurely before aborting slot released: %+v", got)
	default:
	}

	if _, err := rt.Store().TransitionRunStatus(ctx, store.TransitionRunParams{
		RunID: runAborted.ID, ExpectedEpoch: runAborted.Epoch, ToStatus: store.RunStatusAborted, StopReason: model.StopReasonAborted,
	}); err != nil {
		t.Fatal(err)
	}
	rt.unregisterActiveSlot(sess.ID, slot2)
	rt.signalWakeup()

	select {
	case got := <-outCh:
		if got.err != nil || got.res.Disposition != SteerQueuedNextRun || got.res.EventID == "" || got.res.Duplicate {
			t.Fatalf("Steer after aborting slot release = (%+v, %v), want fresh SteerQueuedNextRun", got.res, got.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Steer after aborting slot release")
	}
	deadline = time.Now().Add(2 * time.Second)
	for {
		runs, err := rt.Store().ListRuns(ctx, sess.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(runs) == 4 && runs[3].Status == store.RunStatusCompleted {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("Run after abort handoff did not complete; runs=%+v", runs)
		}
		time.Sleep(10 * time.Millisecond)
	}
	rt.onSteerSlotWait = nil

	// 3. In-flight steer retry (drained from queue, before CommitRunStep marks claimed)
	//    must still report SteerMergedActiveRun + Duplicate=true without re-enqueuing,
	//    and Abort winning arbitration must cancel runCtx before tryBeginFinalize sees it.
	run3, err := rt.Store().CreateRun(ctx, store.Run{SessionID: sess.ID, Status: store.RunStatusRunning})
	if err != nil {
		t.Fatal(err)
	}
	run3Ctx, run3Cancel := context.WithCancel(ctx)
	defer run3Cancel()
	slot3 := &activeSessionSlot{
		sessionID:  sess.ID,
		runID:      run3.ID,
		runCancel:  run3Cancel,
		releasedCh: make(chan struct{}),
		phase:      slotPhaseActive,
	}
	rt.registerActiveSlot(slot3)
	resInFlight, err := rt.Steer(ctx, SteerRequest{
		IdempotencyKey: "in-flight-dup-1",
		SessionID:      sess.ID,
		Text:           "in-flight steer",
	})
	if err != nil || resInFlight.Disposition != SteerMergedActiveRun || resInFlight.RunID != run3.ID || resInFlight.Duplicate {
		t.Fatalf("initial active Steer = (%+v, %v)", resInFlight, err)
	}
	drained := slot3.drainSteers()
	if len(drained) != 1 || drained[0].EventID != resInFlight.EventID {
		t.Fatalf("drainSteers = %+v, want event %s", drained, resInFlight.EventID)
	}
	dupInFlight, err := rt.Steer(ctx, SteerRequest{
		IdempotencyKey: "in-flight-dup-1",
		SessionID:      sess.ID,
		Text:           "retry before commit",
	})
	if err != nil || dupInFlight.Disposition != SteerMergedActiveRun || dupInFlight.RunID != run3.ID ||
		!dupInFlight.Duplicate || dupInFlight.EventStatus != store.InboxEventStatusPending {
		t.Fatalf("in-flight duplicate Steer = (%+v, %v), want SteerMergedActiveRun+Duplicate+pending", dupInFlight, err)
	}
	if len(slot3.steerQueue) != 0 {
		t.Fatalf("duplicate retry must not re-enqueue steerQueue: %+v", slot3.steerQueue)
	}
	// Abort wins arbitration -> run3Ctx is canceled immediately under slot.mu and tryBeginFinalize refuses completion.
	if ok, err := rt.AbortSession(ctx, sess.ID); err != nil || !ok {
		t.Fatalf("AbortSession(active slot3) = (%v, %v), want (true, nil)", ok, err)
	}
	if run3Ctx.Err() == nil {
		t.Fatal("AbortSession did not cancel runCtx before releasing slot.mu")
	}
	if steers, ok := slot3.tryBeginFinalize(); ok || len(steers) != 0 {
		t.Fatalf("tryBeginFinalize after Abort = (%+v, %v), want (nil, false)", steers, ok)
	}
	if _, err := rt.Store().TransitionRunStatus(ctx, store.TransitionRunParams{
		RunID: run3.ID, ExpectedEpoch: run3.Epoch, ToStatus: store.RunStatusAborted, StopReason: model.StopReasonAborted,
	}); err != nil {
		t.Fatal(err)
	}
	rt.unregisterActiveSlot(sess.ID, slot3)
}

func TestSteerAtomicClaimToSlotHandoff(t *testing.T) {
	t.Parallel()

	prov := model.NewReplayProvider([]model.ReplayTurn{{
		Events: []model.StreamEvent{
			{Type: model.StreamEventTextDelta, Delta: "ack"},
			{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
		},
	}}, model.WithReplayLoop(true))
	rt, err := New(
		WithHome(t.TempDir()),
		WithDefaultModel("anthropic/claude-sonnet-4-5"),
		WithModelSpec("anthropic/claude-sonnet-4-5", testkit.Spec("anthropic", model.WireAPIAnthropicMessages, "claude-sonnet-4-5")),
		WithProvider("anthropic", prov),
		WithWorkerCount(1),
		WithPollInterval(30*time.Second),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	ctx := context.Background()
	sess, err := rt.Store().CreateSession(ctx, store.Session{Title: "ClaimHandoff"})
	if err != nil {
		t.Fatal(err)
	}

	claimPaused := make(chan struct{})
	releaseSlotReg := make(chan struct{})
	var hookOnce sync.Once
	rt.afterClaimBeforeSlot = func() {
		hookOnce.Do(func() {
			close(claimPaused)
			<-releaseSlotReg
		})
	}
	if err := rt.Start(ctx); err != nil {
		t.Fatal(err)
	}

	if _, _, err := rt.SendUserMessage(ctx, SendUserMessageRequest{
		IdempotencyKey: "handoff-seed-1",
		SessionID:      sess.ID,
		Text:           "seed",
	}); err != nil {
		t.Fatal(err)
	}

	select {
	case <-claimPaused:
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not reach afterClaimBeforeSlot")
	}

	// Launch a Steer while the worker has already committed Run B in SQLite but has not yet
	// registered activeRuns[sess.ID]. claimMu must hold off Steer until slot registration
	// completes, routing it directly into Run B as SteerMergedActiveRun.
	type steerOut struct {
		res SteerResult
		err error
	}
	outCh := make(chan steerOut, 1)
	steerCtx, cancelSteer := context.WithTimeout(ctx, 2*time.Second)
	defer cancelSteer()
	go func() {
		res, sErr := rt.Steer(steerCtx, SteerRequest{
			IdempotencyKey: "handoff-steer-1",
			SessionID:      sess.ID,
			Text:           "must merge into Run B",
		})
		outCh <- steerOut{res: res, err: sErr}
	}()

	time.Sleep(15 * time.Millisecond)
	close(releaseSlotReg)

	var got steerOut
	select {
	case got = <-outCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Steer after claim handoff")
	}
	if got.err != nil || got.res.Disposition != SteerMergedActiveRun || got.res.RunID == "" {
		t.Fatalf("Steer during claim->slot handoff = (%+v, %v), want SteerMergedActiveRun into claimed Run", got.res, got.err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for {
		runs, err := rt.Store().ListRuns(ctx, sess.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(runs) == 1 && runs[0].Status == store.RunStatusCompleted {
			if runs[0].ID != got.res.RunID {
				t.Fatalf("Run ID = %s, want merged RunID %s", runs[0].ID, got.res.RunID)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected single completed Run merging handoff steer; runs=%+v", runs)
		}
		time.Sleep(10 * time.Millisecond)
	}
	ev, err := rt.Store().GetEvent(ctx, "handoff-steer-1")
	if err != nil || ev.Status != store.InboxEventStatusClaimed || ev.RunID != got.res.RunID {
		t.Fatalf("handoff steer event = (%+v, %v), want claimed by %s", ev, err, got.res.RunID)
	}
}

func TestFinishTerminalCompletedSurvivesCanceledRunCtx(t *testing.T) {
	t.Parallel()

	rt, err := New(WithHome(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	ctx := context.Background()
	sess, err := rt.Store().CreateSession(ctx, store.Session{Title: "CompletedWithoutCancel"})
	if err != nil {
		t.Fatal(err)
	}
	run, err := rt.Store().CreateRun(ctx, store.Run{SessionID: sess.ID, Status: store.RunStatusRunning})
	if err != nil {
		t.Fatal(err)
	}
	// Simulate Runtime.Shutdown canceling workerRunCtx right after TryBeginFinalize approved completion.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	done, err := rt.finishTerminal(canceledCtx, run, store.RunStatusCompleted, model.StopReasonStop, "", &run.CurrentStep, nil)
	if err != nil || done.Status != store.RunStatusCompleted || done.StopReason != model.StopReasonStop {
		t.Fatalf("finishTerminal(completed, canceledCtx) = (%+v, %v), want completed", done, err)
	}
}

func TestAbortDuringClaimToSlotHandoff(t *testing.T) {
	t.Parallel()
	for _, by := range []string{"run", "session"} {
		t.Run(by, func(t *testing.T) {
			ctx := context.Background()
			rt, err := New(WithHome(t.TempDir()), WithWorkerCount(1), WithPollInterval(time.Minute))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = rt.Close() })
			sess, err := rt.Store().CreateSession(ctx, store.Session{Title: "abort handoff"})
			if err != nil {
				t.Fatal(err)
			}
			ev, _, err := rt.SendUserMessage(ctx, SendUserMessageRequest{SessionID: sess.ID, IdempotencyKey: "claim", Text: "cancel me"})
			if err != nil {
				t.Fatal(err)
			}

			claimed, release := make(chan struct{}), make(chan struct{})
			resume := sync.OnceFunc(func() { close(release) })
			defer resume()
			rt.afterClaimBeforeSlot = func() { close(claimed); <-release }
			if err := rt.Start(ctx); err != nil {
				t.Fatal(err)
			}
			select {
			case <-claimed:
			case <-time.After(3 * time.Second):
				t.Fatal("claim timed out")
			}
			event, err := rt.Store().GetEventByID(ctx, ev.ID)
			if err != nil || event.RunID == "" {
				t.Fatalf("claimed event = %+v, %v", event, err)
			}

			// Let the worker register the slot but hold it before execution.
			rt.inboxOrderMu.RLock()
			unblock := sync.OnceFunc(rt.inboxOrderMu.RUnlock)
			defer unblock()
			abort, id := rt.AbortRun, event.RunID
			if by == "session" {
				abort, id = rt.AbortSession, sess.ID
			}
			started, done := make(chan struct{}), make(chan struct{})
			var aborted bool
			var abortErr error
			go func() {
				defer close(done)
				close(started)
				aborted, abortErr = abort(ctx, id)
			}()
			<-started
			select {
			case <-done:
				t.Fatalf("abort returned before registration: %v, %v", aborted, abortErr)
			case <-time.After(20 * time.Millisecond):
			}
			resume()
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("abort timed out")
			}
			if !aborted || abortErr != nil {
				t.Fatalf("abort = %v, %v", aborted, abortErr)
			}
			slot := rt.getActiveSlot(sess.ID)
			if slot == nil || slot.runID != event.RunID {
				t.Fatal("missing claimed slot")
			}
			unblock()
			select {
			case <-slot.releasedCh:
			case <-time.After(3 * time.Second):
				t.Fatal("slot not released")
			}
			run, err := rt.Store().GetRun(ctx, event.RunID)
			if err != nil || run.Status != store.RunStatusAborted {
				t.Fatalf("final run = %+v, %v", run, err)
			}
		})
	}
}
