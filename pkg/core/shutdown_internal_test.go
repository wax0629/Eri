package core

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wax0629/eri/internal/testkit"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
)

type shutdownBarrierProvider struct {
	name          string
	streamStarted chan context.Context
	reapRelease   <-chan struct{}
	exited        chan struct{}
}

func (p *shutdownBarrierProvider) Name() string { return p.name }

func (p *shutdownBarrierProvider) Stream(ctx context.Context, _ *model.GenerateRequest) (<-chan model.StreamEvent, error) {
	p.streamStarted <- ctx
	ch := make(chan model.StreamEvent, 2)
	go func() {
		defer close(p.exited)
		defer close(ch)
		ch <- model.StreamEvent{Type: model.StreamEventTextDelta, Delta: "partial-before-shutdown"}
		<-p.reapRelease
		<-ctx.Done()
		ch <- model.StreamEvent{Type: model.StreamEventError, Err: ctx.Err()}
	}()
	return ch, nil
}

type shutdownStageBarrier struct {
	reached map[shutdownStage]chan struct{}
	release map[shutdownStage]chan struct{}
}

func newShutdownStageBarrier(t *testing.T, stages ...shutdownStage) *shutdownStageBarrier {
	t.Helper()
	b := &shutdownStageBarrier{
		reached: make(map[shutdownStage]chan struct{}, len(stages)),
		release: make(map[shutdownStage]chan struct{}, len(stages)),
	}
	for _, st := range stages {
		b.reached[st] = make(chan struct{})
		b.release[st] = make(chan struct{})
	}
	t.Cleanup(func() {
		for _, ch := range b.release {
			select {
			case <-ch:
			default:
				close(ch)
			}
		}
	})
	return b
}

func (b *shutdownStageBarrier) hook(stage shutdownStage) {
	if rCh, ok := b.reached[stage]; ok {
		close(rCh)
	}
	if relCh, ok := b.release[stage]; ok {
		<-relCh
	}
}

func (b *shutdownStageBarrier) waitAndAssert(t *testing.T, stage shutdownStage, assertFn func()) {
	t.Helper()
	select {
	case <-b.reached[stage]:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for shutdown stage %d", stage)
	}
	assertFn()
	close(b.release[stage])
}

func TestShutdownStrictFourStepSequenceWithBarrier(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	reapPipeClosed := make(chan struct{})
	prov := &shutdownBarrierProvider{
		name:          "anthropic",
		streamStarted: make(chan context.Context, 1),
		reapRelease:   reapPipeClosed,
		exited:        make(chan struct{}),
	}
	releasePipe := sync.OnceFunc(func() { close(reapPipeClosed) })

	var mu sync.Mutex
	var trace []string
	appendTrace := func(entry string) {
		mu.Lock()
		trace = append(trace, entry)
		mu.Unlock()
	}
	snapshotTrace := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(trace)
	}

	var activeRunCtx context.Context
	var activeRunCtxErrInReaper error

	rt, err := New(
		WithHome(home),
		WithDefaultModel("anthropic/claude-sonnet-4-5"),
		WithModelSpec("anthropic/claude-sonnet-4-5", testkit.Spec("anthropic", model.WireAPIAnthropicMessages, "claude-sonnet-4-5")),
		WithProvider("anthropic", prov),
		WithWorkerCount(1),
		WithPollInterval(10*time.Millisecond),
		WithSubprocessReaper(nil),
		WithSubprocessReaper(func(cbCtx context.Context) error {
			if err := cbCtx.Err(); err != nil {
				return err
			}
			activeRunCtxErrInReaper = activeRunCtx.Err()
			appendTrace("reaper-1")
			releasePipe()
			select {
			case <-prov.exited:
			case <-cbCtx.Done():
				return cbCtx.Err()
			}
			return nil
		}),
		WithSubprocessReaper(func(cbCtx context.Context) error {
			if err := cbCtx.Err(); err != nil {
				return err
			}
			appendTrace("reaper-2")
			return nil
		}),
		WithCapability(CapabilityRegistration{
			Module: "mod-a",
			Close: func(cbCtx context.Context) error {
				if err := cbCtx.Err(); err != nil {
					return err
				}
				appendTrace("cap-1")
				return nil
			},
		}),
		WithCapability(CapabilityRegistration{
			Module: "mod-b",
			Close: func(cbCtx context.Context) error {
				if err := cbCtx.Err(); err != nil {
					return err
				}
				appendTrace("cap-2")
				return nil
			},
		}),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		releasePipe()
		_ = rt.Close()
		if activeRunCtx != nil {
			select {
			case <-prov.exited:
			case <-time.After(5 * time.Second):
				t.Error("simulated subprocess did not exit")
			}
		}
	})

	ctx := context.Background()
	sess1, err := rt.Store().CreateSession(ctx, store.Session{Title: "ActiveRun"})
	if err != nil {
		t.Fatal(err)
	}
	sess2, err := rt.Store().CreateSession(ctx, store.Session{Title: "QueuedDuringShutdown"})
	if err != nil {
		t.Fatal(err)
	}
	sub, err := rt.Events().Subscribe(ctx, SubscribeOptions{SessionID: sess1.ID, BufferSize: 64})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sub.Close() })

	if err := rt.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if _, _, err := rt.SendUserMessage(ctx, SendUserMessageRequest{
		IdempotencyKey: "msg-active-1",
		SessionID:      sess1.ID,
		Text:           "run until shutdown",
	}); err != nil {
		t.Fatalf("SendUserMessage(sess1): %v", err)
	}

	select {
	case activeRunCtx = <-prov.streamStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for active Run stream to start")
	}

	// Enqueue an event in sess2 while the single worker is busy on sess1.
	// Step 1 (Stop Intake) must prevent the worker from claiming sess2 after sess1 aborts.
	if _, _, err := rt.SendUserMessage(ctx, SendUserMessageRequest{
		IdempotencyKey: "msg-queued-2",
		SessionID:      sess2.ID,
		Text:           "must not be claimed during shutdown",
	}); err != nil {
		t.Fatalf("SendUserMessage(sess2): %v", err)
	}

	stages := []shutdownStage{
		shutdownStageAfterStopIntake,
		shutdownStageAfterCancelRuns,
		shutdownStageAfterReapSubprocesses,
		shutdownStageAfterWorkersDrained,
		shutdownStageAfterCloseCapabilities,
		shutdownStageAfterCloseEventBus,
		shutdownStageAfterCloseStore,
		shutdownStageAfterReleaseLock,
	}
	barrier := newShutdownStageBarrier(t, stages...)
	rt.onShutdownStage = func(stage shutdownStage) {
		appendTrace("stage:" + stageLabel(stage))
		barrier.hook(stage)
	}

	shutdownDone := make(chan error, 1)
	go func() {
		shutdownDone <- rt.Shutdown(ctx)
	}()

	// Step 1: Stop Intake.
	barrier.waitAndAssert(t, shutdownStageAfterStopIntake, func() {
		if !rt.IsClosed() {
			t.Fatal("expected IsClosed() == true after Step 1")
		}
		if err := rt.Start(ctx); !errors.Is(err, ErrRuntimeClosed) {
			t.Fatalf("Start after Step 1 = %v, want ErrRuntimeClosed", err)
		}
		if _, _, err := rt.SubmitInboxEvent(ctx, SubmitEventRequest{
			IdempotencyKey: "reject-1", SessionID: sess1.ID, Type: InboxEventTypeUserMessage, Payload: []byte(`{"text":"x"}`),
		}); !errors.Is(err, ErrRuntimeClosed) {
			t.Fatalf("SubmitInboxEvent after Step 1 = %v, want ErrRuntimeClosed", err)
		}
		if _, _, err := rt.SendUserMessage(ctx, SendUserMessageRequest{
			IdempotencyKey: "reject-2", SessionID: sess1.ID, Text: "x",
		}); !errors.Is(err, ErrRuntimeClosed) {
			t.Fatalf("SendUserMessage after Step 1 = %v, want ErrRuntimeClosed", err)
		}
		if _, err := rt.Steer(ctx, SteerRequest{IdempotencyKey: "reject-3", SessionID: sess1.ID, Text: "x"}); !errors.Is(err, ErrRuntimeClosed) {
			t.Fatalf("Steer after Step 1 = %v, want ErrRuntimeClosed", err)
		}
		if _, err := rt.ForkSession(ctx, ForkRequest{SourceSessionID: sess1.ID, UpToSeq: 0}); !errors.Is(err, ErrRuntimeClosed) {
			t.Fatalf("ForkSession after Step 1 = %v, want ErrRuntimeClosed", err)
		}
		if _, err := rt.PauseSession(ctx, sess1.ID); !errors.Is(err, ErrRuntimeClosed) {
			t.Fatalf("PauseSession after Step 1 = %v, want ErrRuntimeClosed", err)
		}
		if _, err := rt.ResumeSession(ctx, sess1.ID); !errors.Is(err, ErrRuntimeClosed) {
			t.Fatalf("ResumeSession after Step 1 = %v, want ErrRuntimeClosed", err)
		}
		if _, err := rt.AbortSession(ctx, sess1.ID); !errors.Is(err, ErrRuntimeClosed) {
			t.Fatalf("AbortSession after Step 1 = %v, want ErrRuntimeClosed", err)
		}
		if _, err := rt.AbortRun(ctx, "run_any"); !errors.Is(err, ErrRuntimeClosed) {
			t.Fatalf("AbortRun after Step 1 = %v, want ErrRuntimeClosed", err)
		}
		if _, err := rt.ExecuteRun(ctx, store.Run{ID: "run_x", SessionID: sess1.ID, Status: store.RunStatusQueued}, RunExecOptions{}); !errors.Is(err, ErrRuntimeClosed) {
			t.Fatalf("ExecuteRun after Step 1 = %v, want ErrRuntimeClosed", err)
		}
		if activeRunCtx.Err() != nil {
			t.Fatalf("active runCtx canceled prematurely in Step 1: %v", activeRunCtx.Err())
		}
		if got := snapshotTrace(); len(got) != 1 {
			t.Fatalf("unexpected callbacks ran during Step 1: %v", got)
		}
		if _, err := AcquireSchedulerLock(home); !errors.Is(err, ErrSchedulerLocked) {
			t.Fatalf("SchedulerLock released prematurely in Step 1: %v", err)
		}
	})

	// Step 2a: Cancel Runs.
	barrier.waitAndAssert(t, shutdownStageAfterCancelRuns, func() {
		if activeRunCtx.Err() == nil {
			t.Fatal("active runCtx was not canceled in Step 2a")
		}
		if _, err := rt.Events().Publish(Event{Type: EventSessionUpdated, SessionID: sess1.ID}); err != nil {
			t.Fatalf("EventBus closed prematurely in Step 2a: %v", err)
		}
		if _, err := rt.Store().GetSession(ctx, sess1.ID); err != nil {
			t.Fatalf("Store closed prematurely in Step 2a: %v", err)
		}
	})

	// Step 2b: Reap Subprocesses.
	barrier.waitAndAssert(t, shutdownStageAfterReapSubprocesses, func() {
		select {
		case <-prov.exited:
		default:
			t.Fatal("reaping completed before simulated subprocess exited")
		}
		if activeRunCtxErrInReaper == nil {
			t.Fatal("reaper ran before active runCtx was canceled")
		}
		want := []string{"stage:stop_intake", "stage:cancel_runs", "reaper-1", "reaper-2", "stage:reap"}
		if got := snapshotTrace(); !reflect.DeepEqual(got, want) {
			t.Fatalf("trace after Step 2b = %v, want %v", got, want)
		}
	})

	// Step 2c: Workers Drained & Terminal State (aborted) Persisted.
	barrier.waitAndAssert(t, shutdownStageAfterWorkersDrained, func() {
		runs1, err := rt.Store().ListRuns(ctx, sess1.ID)
		if err != nil || len(runs1) != 1 || runs1[0].Status != store.RunStatusAborted || runs1[0].StopReason != model.StopReasonAborted {
			t.Fatalf("sess1 runs after workers drained = (%+v, %v), want 1 aborted", runs1, err)
		}
		runs2, err := rt.Store().ListRuns(ctx, sess2.ID)
		if err != nil || len(runs2) != 0 {
			t.Fatalf("sess2 runs = (%+v, %v), want 0 (Step 1 must prevent new claim)", runs2, err)
		}
		pending2, err := rt.Store().ListPendingEvents(ctx, sess2.ID)
		if err != nil || len(pending2) != 1 || pending2[0].IdempotencyKey != "msg-queued-2" {
			t.Fatalf("sess2 pending = (%+v, %v), want [msg-queued-2]", pending2, err)
		}
		if _, err := rt.Events().Publish(Event{Type: EventSessionUpdated, SessionID: sess1.ID}); err != nil {
			t.Fatalf("EventBus closed before Step 3: %v", err)
		}
	})

	// Step 3a: Close Capabilities.
	barrier.waitAndAssert(t, shutdownStageAfterCloseCapabilities, func() {
		if _, err := rt.Events().Publish(Event{Type: EventSessionUpdated, SessionID: sess1.ID}); err != nil {
			t.Fatalf("EventBus closed before capability closers finished: %v", err)
		}
		if _, err := rt.Store().GetSession(ctx, sess1.ID); err != nil {
			t.Fatalf("Store closed in Step 3a: %v", err)
		}
	})

	// Step 3b: Close Owned EventBus (Store and Lock still open/held).
	barrier.waitAndAssert(t, shutdownStageAfterCloseEventBus, func() {
		if _, err := rt.Events().Publish(Event{Type: EventSessionUpdated, SessionID: sess1.ID}); !errors.Is(err, ErrEventBusClosed) {
			t.Fatalf("EventBus not closed after Step 3b: %v", err)
		}
		var sawFinished bool
		for ev := range sub.Events() {
			if ev.Type == EventRunFinished {
				sawFinished = true
			}
		}
		if !sawFinished {
			t.Fatal("subscriber missed EventRunFinished(aborted) before EventBus closed")
		}
		if _, err := rt.Store().ListRuns(ctx, sess1.ID); err != nil {
			t.Fatalf("Store closed prematurely before Step 4: %v", err)
		}
		if _, err := AcquireSchedulerLock(home); !errors.Is(err, ErrSchedulerLocked) {
			t.Fatalf("SchedulerLock released prematurely before Step 4b: %v", err)
		}
	})

	// Step 4a: Close Owned Store (Lock still held until Step 4b).
	barrier.waitAndAssert(t, shutdownStageAfterCloseStore, func() {
		if _, err := rt.Store().GetSession(ctx, sess1.ID); !errors.Is(err, store.ErrClosed) {
			t.Fatalf("Store not closed after Step 4a: %v", err)
		}
		if _, err := AcquireSchedulerLock(home); !errors.Is(err, ErrSchedulerLocked) {
			t.Fatalf("SchedulerLock released prematurely before Step 4b: %v", err)
		}
	})

	// Step 4b: Release Scheduler Lock.
	barrier.waitAndAssert(t, shutdownStageAfterReleaseLock, func() {
		lock, err := AcquireSchedulerLock(home)
		if err != nil {
			t.Fatalf("AcquireSchedulerLock after Step 4b = %v, want success", err)
		}
		_ = lock.Release()
	})

	if err := <-shutdownDone; err != nil {
		t.Fatalf("Shutdown() = %v", err)
	}

	wantTrace := []string{
		"stage:stop_intake",
		"stage:cancel_runs",
		"reaper-1",
		"reaper-2",
		"stage:reap",
		"stage:workers_drained",
		"cap-1",
		"cap-2",
		"stage:close_capabilities",
		"stage:close_event_bus",
		"stage:close_store",
		"stage:release_lock",
	}
	if got := snapshotTrace(); !reflect.DeepEqual(got, wantTrace) {
		t.Fatalf("full shutdown trace = %v\nwant: %v", got, wantTrace)
	}
}

func stageLabel(s shutdownStage) string {
	switch s {
	case shutdownStageAfterStopIntake:
		return "stop_intake"
	case shutdownStageAfterCancelRuns:
		return "cancel_runs"
	case shutdownStageAfterReapSubprocesses:
		return "reap"
	case shutdownStageAfterWorkersDrained:
		return "workers_drained"
	case shutdownStageAfterCloseCapabilities:
		return "close_capabilities"
	case shutdownStageAfterCloseEventBus:
		return "close_event_bus"
	case shutdownStageAfterCloseStore:
		return "close_store"
	case shutdownStageAfterReleaseLock:
		return "release_lock"
	default:
		return "unknown"
	}
}

// Pause a real Steer after admission and before taking claimMu.
type pausedSteerContext struct {
	context.Context
	pause func()
}

func (c pausedSteerContext) Err() error {
	c.pause()
	return c.Context.Err()
}

func TestShutdownFencesClaimHandoffSteerAndFinalize(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	rt, err := New(WithHome(t.TempDir()), WithWorkerCount(1))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	sess, err := rt.Store().CreateSession(ctx, store.Session{Title: "handoff"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := rt.SendUserMessage(ctx, SendUserMessageRequest{
		SessionID: sess.ID, IdempotencyKey: "seed", Text: "start",
	}); err != nil {
		t.Fatal(err)
	}
	claimed, register := make(chan struct{}), make(chan struct{})
	allowRegister := sync.OnceFunc(func() { close(register) })
	t.Cleanup(allowRegister)
	rt.afterClaimBeforeSlot = func() {
		close(claimed)
		<-register
	}
	b := newShutdownStageBarrier(t, shutdownStageAfterStopIntake, shutdownStageAfterCancelRuns, shutdownStageAfterWorkersDrained)
	rt.onShutdownStage = b.hook
	// Block publication of the claim so worker finalization cannot hide a missing slot transition.
	rt.inboxOrderMu.Lock()
	publish := sync.OnceFunc(rt.inboxOrderMu.Unlock)
	t.Cleanup(publish)
	if err := rt.Start(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-claimed:
	case <-time.After(5 * time.Second):
		t.Fatal("claim did not commit")
	}
	entered, resume := make(chan struct{}), make(chan struct{})
	allowSteer := sync.OnceFunc(func() { close(resume) })
	t.Cleanup(allowSteer)
	steerCtx := pausedSteerContext{ctx, sync.OnceFunc(func() { close(entered); <-resume })}
	steered := make(chan error, 1)
	go func() {
		_, err := rt.Steer(steerCtx, SteerRequest{SessionID: sess.ID, IdempotencyKey: "late", Text: "late"})
		steered <- err
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("steer did not reach routing")
	}
	expired, cancel := context.WithCancel(ctx)
	cancel()
	if err := rt.Shutdown(expired); !errors.Is(err, context.Canceled) {
		t.Fatalf("shutdown waiting on claim returned %v", err)
	}
	if rt.intakeCtx.Err() == nil {
		t.Fatal("shutdown did not interrupt outstanding claims")
	}
	allowRegister()
	b.waitAndAssert(t, shutdownStageAfterStopIntake, func() {
		if rt.getActiveSlot(sess.ID) == nil {
			t.Fatal("stop intake overtook registration of a committed claim")
		}
	})
	b.waitAndAssert(t, shutdownStageAfterCancelRuns, func() {
		slot := rt.getActiveSlot(sess.ID)
		if _, ok := slot.tryBeginFinalize(); ok || rt.tryFinalizeAtMaxSteps(slot.runID) {
			t.Fatal("canceled slot still allowed completion")
		}
		allowSteer()
		select {
		case err := <-steered:
			if !errors.Is(err, ErrRuntimeClosed) {
				t.Fatalf("late Steer = %v, want ErrRuntimeClosed", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("late Steer was not rejected")
		}
		publish()
	})
	b.waitAndAssert(t, shutdownStageAfterWorkersDrained, func() {
		if _, err := rt.Store().GetEvent(ctx, "late"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("late Steer persisted: %v", err)
		}
		runs, err := rt.Store().ListRuns(ctx, sess.ID)
		if err != nil || len(runs) != 1 || runs[0].Status != store.RunStatusAborted {
			t.Fatalf("runs = (%v, %v), want aborted", runs, err)
		}
	})
	if err := rt.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestShutdownCleanupBoundedWindowOnExpiredAndHungCallbacks(t *testing.T) {
	t.Parallel()

	t.Run("expired caller ctx still provides independent bounded window with values preserved", func(t *testing.T) {
		t.Parallel()
		type ctxKey string
		const traceKey ctxKey = "shutdown-trace-id"

		var (
			reaperErr      error
			reaperHasDL    bool
			reaperVal      any
			closerErr      error
			closerHasDL    bool
			closerVal      any
			callbacksDone  atomic.Int32
			inFork         = make(chan struct{})
			releaseFork    = make(chan struct{})
			reaperCtxCheck = make(chan struct{})
		)

		home := t.TempDir()
		rt, err := New(
			WithHome(home),
			WithSubprocessReaper(func(cbCtx context.Context) error {
				reaperErr = cbCtx.Err()
				_, reaperHasDL = cbCtx.Deadline()
				reaperVal = cbCtx.Value(traceKey)
				callbacksDone.Add(1)
				close(reaperCtxCheck)
				return nil
			}),
			WithCapability(CapabilityRegistration{
				Module: "cleanup-mod",
				Close: func(cbCtx context.Context) error {
					closerErr = cbCtx.Err()
					_, closerHasDL = cbCtx.Deadline()
					closerVal = cbCtx.Value(traceKey)
					callbacksDone.Add(1)
					return nil
				},
			}),
		)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			select {
			case <-releaseFork:
			default:
				close(releaseFork)
			}
			_ = rt.Close()
		})

		sess, err := rt.Store().CreateSession(context.Background(), store.Session{Title: "CleanupWindow"})
		if err != nil {
			t.Fatal(err)
		}
		rt.beforeForkStore = func() {
			close(inFork)
			<-releaseFork
		}
		forkDone := make(chan error, 1)
		go func() {
			_, ferr := rt.ForkSession(context.Background(), ForkRequest{SourceSessionID: sess.ID, UpToSeq: 0})
			forkDone <- ferr
		}()
		<-inFork

		// Both callbacks must start after the caller's deadline.
		baseCtx := context.WithValue(context.Background(), traceKey, "req-42")
		shortCtx, cancel := context.WithTimeout(baseCtx, 20*time.Millisecond)
		defer cancel()
		rt.onShutdownStage = func(stage shutdownStage) {
			if stage == shutdownStageAfterCancelRuns {
				<-shortCtx.Done()
			}
		}

		if err := rt.Shutdown(shortCtx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Shutdown(shortCtx) = %v, want DeadlineExceeded", err)
		}
		<-reaperCtxCheck
		close(releaseFork)
		if err := <-forkDone; err != nil {
			t.Fatalf("ForkSession: %v", err)
		}
		if err := rt.Shutdown(context.Background()); err != nil {
			t.Fatalf("follow-up Shutdown() = %v", err)
		}

		if callbacksDone.Load() != 2 {
			t.Fatalf("callbacksDone = %d, want 2", callbacksDone.Load())
		}
		if reaperErr != nil || !reaperHasDL || reaperVal != "req-42" {
			t.Fatalf("reaper ctx = (err=%v, hasDL=%v, val=%v), want (nil, true, req-42)", reaperErr, reaperHasDL, reaperVal)
		}
		if closerErr != nil || !closerHasDL || closerVal != "req-42" {
			t.Fatalf("closer ctx = (err=%v, hasDL=%v, val=%v), want (nil, true, req-42)", closerErr, closerHasDL, closerVal)
		}
		if _, err := rt.Store().GetSession(context.Background(), sess.ID); !errors.Is(err, store.ErrClosed) {
			t.Fatalf("Store not closed after follow-up Shutdown: %v", err)
		}
	})

	t.Run("hung reaper and closer cancel promptly at bounded cleanup deadline and release resources", func(t *testing.T) {
		t.Parallel()

		home := filepath.Join(t.TempDir(), "hung-callbacks")
		checkDeadline := func(cbCtx context.Context) error {
			if err := cbCtx.Err(); err != nil {
				t.Errorf("cleanup started with canceled context: %v", err)
			}
			<-cbCtx.Done()
			if !errors.Is(cbCtx.Err(), context.DeadlineExceeded) {
				t.Errorf("cleanup ended with %v, want its own deadline", cbCtx.Err())
			}
			return cbCtx.Err()
		}
		var reaperFinished, closerFinished atomic.Bool
		rt, err := New(
			WithHome(home),
			WithSubprocessReaper(func(cbCtx context.Context) error {
				err := checkDeadline(cbCtx)
				reaperFinished.Store(true)
				return err
			}),
			WithCapability(CapabilityRegistration{
				Module: "hung-mod",
				Close: func(cbCtx context.Context) error {
					err := checkDeadline(cbCtx)
					closerFinished.Store(true)
					return err
				},
			}),
		)
		if err != nil {
			t.Fatal(err)
		}
		rt.shutdownCleanupTimeout = 35 * time.Millisecond

		if err := rt.Start(context.Background()); err != nil {
			t.Fatal(err)
		}

		// Even with an already-canceled caller ctx, each callback gets its own bounded window and finishes.
		alreadyCanceled, cancel := context.WithCancel(context.Background())
		cancel()

		start := time.Now()
		err = rt.Shutdown(alreadyCanceled)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Shutdown(alreadyCanceled) = %v, want context.Canceled", err)
		}

		// Wait for background shutdown worker to finish both 35ms bounded windows.
		waitDeadline, cancelWait := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancelWait()
		if err := rt.Shutdown(waitDeadline); err != nil {
			t.Fatalf("follow-up Shutdown() = %v, want nil", err)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("bounded shutdown took too long: %v", elapsed)
		}
		if !reaperFinished.Load() || !closerFinished.Load() {
			t.Fatalf("callbacks did not finish via bounded ctx: reaper=%v closer=%v", reaperFinished.Load(), closerFinished.Load())
		}
		if _, err := rt.Events().Publish(Event{Type: EventSessionUpdated, SessionID: "s1"}); !errors.Is(err, ErrEventBusClosed) {
			t.Fatalf("EventBus not closed: %v", err)
		}
		if _, err := rt.Store().CreateSession(context.Background(), store.Session{Title: "after"}); !errors.Is(err, store.ErrClosed) {
			t.Fatalf("Store not closed: %v", err)
		}
		lock, err := AcquireSchedulerLock(home)
		if err != nil {
			t.Fatalf("SchedulerLock not released: %v", err)
		}
		_ = lock.Release()
	})
}
