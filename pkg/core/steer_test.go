package core_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wax0629/eri/internal/testkit"
	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
	"github.com/wax0629/eri/pkg/core/tool"
)

func waitForChan(t *testing.T, ch <-chan struct{}, label string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", label)
	}
}

func waitForAllRunsSettled(t *testing.T, rt *core.Runtime, sessionID string) []store.Run {
	t.Helper()
	ctx := context.Background()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		pending, err := rt.Store().ListPendingEvents(ctx, sessionID)
		if err != nil {
			t.Fatalf("ListPendingEvents(%s): %v", sessionID, err)
		}
		runs, err := rt.Store().ListRuns(ctx, sessionID)
		if err != nil {
			t.Fatalf("ListRuns(%s): %v", sessionID, err)
		}
		if len(pending) == 0 && len(runs) > 0 {
			allTerminal := true
			for _, r := range runs {
				if !r.Status.IsTerminal() {
					allTerminal = false
					break
				}
			}
			if allTerminal {
				return runs
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	pending, _ := rt.Store().ListPendingEvents(ctx, sessionID)
	runs, _ := rt.Store().ListRuns(ctx, sessionID)
	t.Fatalf("timed out waiting for session %s to drain (pending=%d, runs=%+v)", sessionID, len(pending), runs)
	return nil
}

func TestSteerAndAbortGuardsValidationAndIdempotency(t *testing.T) {
	t.Parallel()

	t.Run("nil zero and closed runtime guards and disposition enum", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		if !core.SteerMergedActiveRun.IsValid() || !core.SteerQueuedNextRun.IsValid() || !core.SteerDiscarded.IsValid() || core.SteerDisposition("other").IsValid() {
			t.Fatal("SteerDisposition.IsValid mismatch")
		}

		var nilRT *core.Runtime
		var zeroRT core.Runtime
		closedRT := newSchedulerTestRuntime(t, nil)
		if err := closedRT.Close(); err != nil {
			t.Fatal(err)
		}

		for _, rt := range []*core.Runtime{nilRT, &zeroRT, closedRT} {
			if _, err := rt.Steer(ctx, core.SteerRequest{IdempotencyKey: "k", SessionID: "s", Text: "hi"}); !errors.Is(err, core.ErrRuntimeClosed) {
				t.Fatalf("Steer() = %v, want ErrRuntimeClosed", err)
			}
			if ok, err := rt.AbortSession(ctx, "s"); !errors.Is(err, core.ErrRuntimeClosed) || ok {
				t.Fatalf("AbortSession() = (%v, %v), want (false, ErrRuntimeClosed)", ok, err)
			}
			if ok, err := rt.AbortRun(ctx, "r"); !errors.Is(err, core.ErrRuntimeClosed) || ok {
				t.Fatalf("AbortRun() = (%v, %v), want (false, ErrRuntimeClosed)", ok, err)
			}
		}
	})

	t.Run("input validation, idle steer blocks, paused steer, and idempotency", func(t *testing.T) {
		t.Parallel()
		prov := model.NewReplayProvider([]model.ReplayTurn{
			turnEvents(model.StopReasonStop, nil, testkit.TextBlock("idle-blocks-ok")),
			turnEvents(model.StopReasonStop, nil, testkit.TextBlock("resumed-steer-ok")),
		})
		rt := newSchedulerTestRuntime(t, prov, core.WithWorkerCount(2))
		ctx := context.Background()
		sess := mustCreateSession(t, rt, store.Session{Title: "SteerBasics"})
		other := mustCreateSession(t, rt, store.Session{Title: "SteerOther"})
		mustStartScheduler(t, rt)

		for i, err := range []error{
			func() error { _, e := rt.Steer(ctx, core.SteerRequest{SessionID: sess.ID, Text: "hi"}); return e }(),
			func() error { _, e := rt.Steer(ctx, core.SteerRequest{IdempotencyKey: "k", Text: "hi"}); return e }(),
			func() error {
				_, e := rt.Steer(ctx, core.SteerRequest{IdempotencyKey: "k", SessionID: sess.ID, Text: "  "})
				return e
			}(),
			func() error {
				_, e := rt.Steer(ctx, core.SteerRequest{IdempotencyKey: "k", SessionID: sess.ID, Blocks: []model.ContentBlock{{Type: "bogus"}}})
				return e
			}(),
			func() error { _, e := rt.AbortSession(ctx, "  "); return e }(),
			func() error { _, e := rt.AbortRun(ctx, ""); return e }(),
		} {
			if !errors.Is(err, store.ErrInvalidInput) {
				t.Fatalf("invalidCase[%d] err = %v, want ErrInvalidInput", i, err)
			}
		}

		canceledCtx, cancel := context.WithCancel(ctx)
		cancel()
		if ok, err := rt.AbortSession(canceledCtx, sess.ID); !errors.Is(err, context.Canceled) || ok {
			t.Fatalf("AbortSession(canceled) = (%v, %v), want (false, context.Canceled)", ok, err)
		}
		if ok, err := rt.AbortSession(ctx, sess.ID); err != nil || ok {
			t.Fatalf("AbortSession(idle) = (%v, %v), want (false, nil)", ok, err)
		}
		if ok, err := rt.AbortRun(ctx, "run_missing"); err != nil || ok {
			t.Fatalf("AbortRun(missing) = (%v, %v), want (false, nil)", ok, err)
		}

		// Idle Steer with Blocks takes precedence over Text and persists type="steer" before wakeup.
		res1, err := rt.Steer(ctx, core.SteerRequest{
			IdempotencyKey: "idle-blocks-1",
			SessionID:      sess.ID,
			Text:           "ignored-text",
			Blocks:         []model.ContentBlock{testkit.TextBlock("block-steer")},
		})
		if err != nil || res1.Disposition != core.SteerQueuedNextRun || res1.EventID == "" || res1.Duplicate || res1.EventStatus != store.InboxEventStatusPending {
			t.Fatalf("idle Steer = (%+v, %v), want fresh pending SteerQueuedNextRun", res1, err)
		}
		// Duplicate same-session IdempotencyKey & cross-session ErrConflict.
		dupRes, err := rt.Steer(ctx, core.SteerRequest{
			IdempotencyKey: "idle-blocks-1",
			SessionID:      sess.ID,
			Text:           "duplicate ignored",
		})
		if err != nil || dupRes.EventID != res1.EventID || !dupRes.Duplicate {
			t.Fatalf("duplicate Steer = (%+v, %v), want Duplicate=true EventID %q", dupRes, err, res1.EventID)
		}
		if _, err := rt.Steer(ctx, core.SteerRequest{
			IdempotencyKey: "idle-blocks-1",
			SessionID:      other.ID,
			Text:           "cross-session",
		}); !errors.Is(err, store.ErrConflict) {
			t.Fatalf("cross-session Steer err = %v, want ErrConflict", err)
		}

		runs := waitForRunCount(t, rt, sess.ID, store.RunStatusCompleted, 1)
		ev, err := rt.Store().GetEvent(ctx, "idle-blocks-1")
		if err != nil || ev.Type != core.InboxEventTypeSteer || ev.Status != store.InboxEventStatusClaimed || ev.RunID != runs[0].ID {
			t.Fatalf("persisted idle steer event = (%+v, %v), want claimed steer on %s", ev, err, runs[0].ID)
		}
		// Retrying an already-claimed steer reports SteerMergedActiveRun + Duplicate=true + EventStatus=claimed without relaunching.
		replayedClaimed, err := rt.Steer(ctx, core.SteerRequest{
			IdempotencyKey: "idle-blocks-1",
			SessionID:      sess.ID,
			Text:           "late retry after completion",
		})
		if err != nil || replayedClaimed.Disposition != core.SteerMergedActiveRun || !replayedClaimed.Duplicate || replayedClaimed.EventStatus != store.InboxEventStatusClaimed || replayedClaimed.RunID != runs[0].ID {
			t.Fatalf("replayed claimed Steer = (%+v, %v), want SteerMergedActiveRun+Duplicate+claimed on %s", replayedClaimed, err, runs[0].ID)
		}
		msgs, err := rt.Store().ListMessages(ctx, sess.ID)
		if err != nil || len(msgs) != 2 || msgs[0].Content[0].Text != "block-steer" {
			t.Fatalf("messages after idle block steer = (%+v, %v)", msgs, err)
		}

		// Same-session IdempotencyKey already used by a user_message must fail with ErrConflict (not silently drop steer).
		if _, err := rt.PauseSession(ctx, sess.ID); err != nil {
			t.Fatal(err)
		}
		mustSendMsg(t, rt, sess.ID, "user-msg-collision-key", "normal user message")
		if _, err := rt.Steer(ctx, core.SteerRequest{
			IdempotencyKey: "user-msg-collision-key",
			SessionID:      sess.ID,
			Text:           "must conflict instead of silently dropping",
		}); !errors.Is(err, store.ErrConflict) {
			t.Fatalf("idle Steer colliding with user_message key err = %v, want ErrConflict", err)
		}
		pausedRes, err := rt.Steer(ctx, core.SteerRequest{
			IdempotencyKey: "paused-steer-1",
			SessionID:      sess.ID,
			Text:           "after-resume",
		})
		if err != nil || pausedRes.Disposition != core.SteerQueuedNextRun || pausedRes.Duplicate {
			t.Fatalf("paused Steer = (%+v, %v)", pausedRes, err)
		}
		if pending, err := rt.Store().ListPendingEvents(ctx, sess.ID); err != nil || len(pending) != 2 || pending[1].Type != core.InboxEventTypeSteer {
			t.Fatalf("pending while paused = (%+v, %v), want user_message + steer", pending, err)
		}
		if _, err := rt.ResumeSession(ctx, sess.ID); err != nil {
			t.Fatal(err)
		}
		waitForRunCount(t, rt, sess.ID, store.RunStatusCompleted, 2)
		if len(prov.Calls()) != 2 {
			t.Fatalf("provider calls = %d, want 2", len(prov.Calls()))
		}
	})
}

func TestSteerBoundaryExactOnceHighConcurrencyInvariant7(t *testing.T) {
	t.Parallel()

	const (
		uniqueSteers = 24
		dupSteers    = 12
		totalRacers  = uniqueSteers + dupSteers
	)

	inBeforeEnd := make(chan struct{})
	releaseBeforeEnd := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-releaseBeforeEnd:
		default:
			close(releaseBeforeEnd)
		}
	})
	var hookOnce sync.Once
	var hookCalls atomic.Int32

	prov := model.NewReplayProvider([]model.ReplayTurn{{
		InitialDelay: 2 * time.Millisecond,
		Events: []model.StreamEvent{
			{Type: model.StreamEventTextDelta, Delta: "boundary-ack"},
			{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
		},
	}}, model.WithReplayLoop(true))

	var origRunID atomic.Value
	hook := beforeRunEndHook(func(ctx context.Context, info core.RunEndHookContext) (core.LoopDecision, error) {
		n := hookCalls.Add(1)
		if n == 1 {
			origRunID.Store(info.Run.ID)
			hookOnce.Do(func() { close(inBeforeEnd) })
			select {
			case <-releaseBeforeEnd:
			case <-ctx.Done():
				return core.LoopDecision{}, ctx.Err()
			}
		} else if n <= 3 {
			// Keep early subsequent stop -> BeforeRunEnd boundaries open briefly so wave-2 steers race TryBeginFinalize.
			timer := time.NewTimer(3 * time.Millisecond)
			defer timer.Stop()
			select {
			case <-timer.C:
			case <-ctx.Done():
				return core.LoopDecision{}, ctx.Err()
			}
		}
		return core.ProceedDecision(), nil
	})

	rt := newSchedulerTestRuntime(t, prov,
		core.WithWorkerCount(4),
		core.WithPollInterval(10*time.Second),
		core.WithCoalesceLimit(8),
		core.WithMaxSteps(64),
		core.WithLoopHooks(hook),
	)
	ctx := context.Background()
	sess := mustCreateSession(t, rt, store.Session{Title: "BoundaryRace"})
	sub, err := rt.Events().Subscribe(ctx, core.SubscribeOptions{SessionID: sess.ID, BufferSize: 2048})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sub.Close() })
	mustStartScheduler(t, rt)

	mustSendMsg(t, rt, sess.ID, "seed-0", "seed-prompt")
	waitForChan(t, inBeforeEnd, "BeforeRunEnd boundary entry")

	results := make([]core.SteerResult, totalRacers)
	var mergedOrigCount atomic.Int32
	firstMergedOrigCh := make(chan struct{}, 1)
	var wg sync.WaitGroup
	wave1Start := make(chan struct{})
	wave2Start := make(chan struct{})
	run1ID, _ := origRunID.Load().(string)
	if run1ID == "" {
		t.Fatal("failed to capture initial Run ID in BeforeRunEnd")
	}

	for i := range totalRacers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			keyIdx := idx
			if idx >= uniqueSteers {
				keyIdx = idx - uniqueSteers // duplicate IdempotencyKey racers
			}
			// Half collide inside BeforeRunEnd, half collide right across TryBeginFinalize release.
			if idx%2 == 0 {
				<-wave1Start
			} else {
				<-wave2Start
			}
			res, err := rt.Steer(ctx, core.SteerRequest{
				IdempotencyKey: fmt.Sprintf("boundary-steer-%02d", keyIdx),
				SessionID:      sess.ID,
				Text:           fmt.Sprintf("steer-msg-%02d", keyIdx),
			})
			if err != nil {
				t.Errorf("Steer[%d]: %v", idx, err)
				return
			}
			if !res.Disposition.IsValid() || res.EventID == "" {
				t.Errorf("Steer[%d] invalid result: %+v", idx, res)
				return
			}
			results[idx] = res
			if res.Disposition == core.SteerMergedActiveRun && res.RunID == run1ID {
				mergedOrigCount.Add(1)
				select {
				case firstMergedOrigCh <- struct{}{}:
				default:
				}
			}
		}(i)
	}

	close(wave1Start)
	waitForChan(t, firstMergedOrigCh, "first SteerMergedActiveRun into original Run")
	close(wave2Start)
	close(releaseBeforeEnd)
	wg.Wait()

	runs := waitForAllRunsSettled(t, rt, sess.ID)
	for _, r := range runs {
		if r.Status != store.RunStatusCompleted {
			t.Fatalf("derived run %s ended with status %s (err=%q), want completed", r.ID, r.Status, r.ErrorMessage)
		}
	}
	if mergedOrigCount.Load() == 0 {
		t.Fatalf("expected at least one SteerMergedActiveRun targeting original Run %s", run1ID)
	}

	// Verify exact-once appearance in SQLite messages for seed + every unique steer.
	msgs, err := rt.Store().ListMessages(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	seenCounts := make(map[string]int, uniqueSteers+1)
	for _, m := range msgs {
		if m.Role != model.RoleUser || len(m.Content) != 1 {
			continue
		}
		seenCounts[m.Content[0].Text]++
	}
	if seenCounts["seed-prompt"] != 1 {
		t.Fatalf("seed-prompt count = %d, want 1", seenCounts["seed-prompt"])
	}
	for i := range uniqueSteers {
		text := fmt.Sprintf("steer-msg-%02d", i)
		if seenCounts[text] != 1 {
			t.Fatalf("%s message count = %d, want strictly 1 (zero loss, zero duplicate)", text, seenCounts[text])
		}
		ev, err := rt.Store().GetEvent(ctx, fmt.Sprintf("boundary-steer-%02d", i))
		if err != nil || ev.Status != store.InboxEventStatusClaimed || ev.RunID == "" {
			t.Fatalf("event boundary-steer-%02d = (%+v, %v), want claimed", i, ev, err)
		}
	}
	if len(seenCounts) != uniqueSteers+1 {
		t.Fatalf("unexpected user message set len=%d, want %d", len(seenCounts), uniqueSteers+1)
	}
	for i := range dupSteers {
		if results[uniqueSteers+i].EventID != results[i].EventID {
			t.Fatalf("duplicate key[%d] EventID = %q, want %q", i, results[uniqueSteers+i].EventID, results[i].EventID)
		}
	}

	// Verify EventInboxUpdated pending always precedes claimed per event.
	events := drainSubEvents(sub)
	pendingSeq := make(map[string]uint64)
	claimedSeq := make(map[string]uint64)
	for _, ev := range events {
		if ev.Type != core.EventInboxUpdated {
			continue
		}
		var d core.InboxEventData
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			t.Fatal(err)
		}
		switch d.Status {
		case store.InboxEventStatusPending:
			pendingSeq[d.EventID] = ev.Seq
		case store.InboxEventStatusClaimed:
			claimedSeq[d.EventID] = ev.Seq
		}
	}
	for i := range uniqueSteers {
		evID := results[i].EventID
		pSeq, pOK := pendingSeq[evID]
		cSeq, cOK := claimedSeq[evID]
		if !pOK || !cOK || pSeq >= cSeq {
			t.Fatalf("event %s order violation: pending=(%d,%v) claimed=(%d,%v)", evID, pSeq, pOK, cSeq, cOK)
		}
	}
}

func TestSteerDiscardedOnAbortAndFailureWithoutRelaunchingRun(t *testing.T) {
	t.Parallel()

	t.Run("abort discards unconsumed merged steer and never launches new run", func(t *testing.T) {
		t.Parallel()
		started := make(chan struct{})
		release := make(chan struct{})
		t.Cleanup(func() {
			select {
			case <-release:
			default:
				close(release)
			}
		})
		var callIdx atomic.Int32
		prov := &funcStreamProvider{
			name: "abort-discard-probe",
			streamFn: func(ctx context.Context, _ *model.GenerateRequest) (<-chan model.StreamEvent, error) {
				idx := callIdx.Add(1)
				ch := make(chan model.StreamEvent, 2)
				go func() {
					defer close(ch)
					if idx == 1 {
						close(started)
						select {
						case <-ctx.Done():
							return
						case <-release:
						}
					}
					ch <- model.StreamEvent{Type: model.StreamEventTextDelta, Delta: "ok"}
					ch <- model.StreamEvent{Type: model.StreamEventDone, StopReason: model.StopReasonStop}
				}()
				return ch, nil
			},
		}
		rt := newSchedulerTestRuntime(t, prov, core.WithWorkerCount(1))
		ctx := context.Background()
		sess := mustCreateSession(t, rt, store.Session{Title: "AbortDiscard"})
		probe := mustCreateSession(t, rt, store.Session{Title: "WorkerProbe"})
		sub, err := rt.Events().Subscribe(ctx, core.SubscribeOptions{SessionID: sess.ID, BufferSize: 256})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = sub.Close() })
		mustStartScheduler(t, rt)

		mustSendMsg(t, rt, sess.ID, "abort-seed", "initial run")
		waitForChan(t, started, "Run 1 stream start")

		// Active-Run branch: reusing a user_message IdempotencyKey on the same session must return ErrConflict.
		if _, err := rt.Steer(ctx, core.SteerRequest{
			IdempotencyKey: "abort-seed",
			SessionID:      sess.ID,
			Text:           "must reject cross-type collision",
		}); !errors.Is(err, store.ErrConflict) {
			t.Fatalf("active Steer colliding with user_message key err = %v, want ErrConflict", err)
		}

		steerRes, err := rt.Steer(ctx, core.SteerRequest{
			IdempotencyKey: "steer-before-abort",
			SessionID:      sess.ID,
			Text:           "must not trigger run 2",
		})
		if err != nil || steerRes.Disposition != core.SteerMergedActiveRun || steerRes.RunID == "" || steerRes.Duplicate {
			t.Fatalf("Steer = (%+v, %v), want fresh SteerMergedActiveRun", steerRes, err)
		}
		// Persistence-first check while Run 1 is still blocked in Stream.
		persistedBeforeAbort, err := rt.Store().GetEvent(ctx, "steer-before-abort")
		if err != nil || persistedBeforeAbort.ID != steerRes.EventID || persistedBeforeAbort.Status != store.InboxEventStatusPending {
			t.Fatalf("event_inbox before abort = (%+v, %v), want persisted pending", persistedBeforeAbort, err)
		}

		aborted, err := rt.AbortSession(ctx, sess.ID)
		if err != nil || !aborted {
			t.Fatalf("AbortSession = (%v, %v), want (true, nil)", aborted, err)
		}
		runs := waitForRunCount(t, rt, sess.ID, store.RunStatusAborted, 1)
		if len(runs) != 1 || runs[0].StopReason != model.StopReasonAborted {
			t.Fatalf("runs after abort = %+v", runs)
		}

		// Force the single worker through a fresh claim cycle on probe to prove discarded steer does not trigger Run 2.
		mustSendMsg(t, rt, probe.ID, "probe-after-abort", "probe")
		waitForRunCount(t, rt, probe.ID, store.RunStatusCompleted, 1)

		ev, err := rt.Store().GetEvent(ctx, "steer-before-abort")
		if err != nil || ev.Status != store.InboxEventStatusDiscarded || ev.DiscardedAt == nil {
			t.Fatalf("steer after abort = (%+v, %v), want discarded", ev, err)
		}
		assertDiscardedInboxEvent(t, sub, steerRes.EventID, runs[0].ID)

		// Retrying the discarded Steer must report SteerDiscarded + Duplicate=true + EventStatus=discarded without relaunching a Run.
		retryDiscarded, err := rt.Steer(ctx, core.SteerRequest{
			IdempotencyKey: "steer-before-abort",
			SessionID:      sess.ID,
			Text:           "retry discarded steer",
		})
		if err != nil || retryDiscarded.Disposition != core.SteerDiscarded || !retryDiscarded.Duplicate || retryDiscarded.EventStatus != store.InboxEventStatusDiscarded || retryDiscarded.EventID != steerRes.EventID {
			t.Fatalf("retry discarded Steer = (%+v, %v), want SteerDiscarded+Duplicate+discarded", retryDiscarded, err)
		}
		if runs, err := rt.Store().ListRuns(ctx, sess.ID); err != nil || len(runs) != 1 {
			t.Fatalf("session runs after abort = (%+v, %v), want strictly 1 (no auto-relaunch)", runs, err)
		}
		msgs, err := rt.Store().ListMessages(ctx, sess.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range msgs {
			if len(m.Content) > 0 && m.Content[0].Text == "must not trigger run 2" {
				t.Fatalf("discarded steer unexpectedly persisted into messages: %+v", msgs)
			}
		}

		// A brand-new Steer after abort completes must cleanly start Run 2.
		afterRes, err := rt.Steer(ctx, core.SteerRequest{
			IdempotencyKey: "steer-after-abort",
			SessionID:      sess.ID,
			Text:           "fresh post-abort run",
		})
		if err != nil || afterRes.Disposition != core.SteerQueuedNextRun {
			t.Fatalf("post-abort Steer = (%+v, %v), want SteerQueuedNextRun", afterRes, err)
		}
		waitForRunCount(t, rt, sess.ID, store.RunStatusCompleted, 1)
	})

	t.Run("failed run via StopReasonError and BeforeRunEnd Halt discards pending steer", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name string
			mode string
		}{
			{name: "stop_reason_error", mode: "stream_error"},
			{name: "before_run_end_halt", mode: "hook_halt"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				ctx := context.Background()
				started := make(chan struct{})
				releaseErr := make(chan struct{})
				t.Cleanup(func() {
					select {
					case <-releaseErr:
					default:
						close(releaseErr)
					}
				})

				var rt *core.Runtime
				var prov model.Provider
				var opts []core.Option
				if tc.mode == "stream_error" {
					var callIdx atomic.Int32
					prov = &funcStreamProvider{
						name: "err-prov",
						streamFn: func(sCtx context.Context, _ *model.GenerateRequest) (<-chan model.StreamEvent, error) {
							idx := callIdx.Add(1)
							ch := make(chan model.StreamEvent, 2)
							go func() {
								defer close(ch)
								if idx == 1 {
									close(started)
									select {
									case <-releaseErr:
									case <-sCtx.Done():
										return
									}
									ch <- model.StreamEvent{Type: model.StreamEventDone, StopReason: model.StopReasonError, Error: "upstream 500"}
									return
								}
								ch <- model.StreamEvent{Type: model.StreamEventTextDelta, Delta: "probe-ok"}
								ch <- model.StreamEvent{Type: model.StreamEventDone, StopReason: model.StopReasonStop}
							}()
							return ch, nil
						},
					}
				} else {
					prov = model.NewReplayProvider([]model.ReplayTurn{
						turnEvents(model.StopReasonStop, nil, testkit.TextBlock("step1")),
						turnEvents(model.StopReasonStop, nil, testkit.TextBlock("probe")),
					})
					opts = append(opts, core.WithLoopHooks(beforeRunEndHook(func(hCtx context.Context, info core.RunEndHookContext) (core.LoopDecision, error) {
						if info.Session.Title == "FailDiscard-"+tc.name {
							res, err := rt.Steer(hCtx, core.SteerRequest{
								IdempotencyKey: "fail-steer-" + tc.name,
								SessionID:      info.Session.ID,
								Text:           "discard me on halt",
							})
							if err != nil || res.Disposition != core.SteerMergedActiveRun {
								return core.LoopDecision{}, fmt.Errorf("unexpected Steer during BeforeRunEnd: (%+v, %w)", res, err)
							}
							return core.HaltDecision("circuit breaker"), nil
						}
						return core.ProceedDecision(), nil
					})))
				}

				opts = append(opts, core.WithWorkerCount(1))
				rt = newSchedulerTestRuntime(t, prov, opts...)
				sess := mustCreateSession(t, rt, store.Session{Title: "FailDiscard-" + tc.name})
				probe := mustCreateSession(t, rt, store.Session{Title: "Probe-" + tc.name})
				sub, err := rt.Events().Subscribe(ctx, core.SubscribeOptions{SessionID: sess.ID, BufferSize: 256})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = sub.Close() })
				mustStartScheduler(t, rt)
				mustSendMsg(t, rt, sess.ID, "fail-seed-"+tc.name, "start")

				if tc.mode == "stream_error" {
					waitForChan(t, started, "stream_error Run 1 start")
					res, err := rt.Steer(ctx, core.SteerRequest{
						IdempotencyKey: "fail-steer-" + tc.name,
						SessionID:      sess.ID,
						Text:           "discard me on error",
					})
					if err != nil || res.Disposition != core.SteerMergedActiveRun {
						t.Fatalf("Steer during stream_error = (%+v, %v), want SteerMergedActiveRun", res, err)
					}
					close(releaseErr)
				}

				failedRuns := waitForRunCount(t, rt, sess.ID, store.RunStatusFailed, 1)
				if tc.mode == "hook_halt" && failedRuns[0].ErrorMessage != "circuit breaker" {
					t.Fatalf("hook_halt ErrorMessage = %q, want %q", failedRuns[0].ErrorMessage, "circuit breaker")
				}
				mustSendMsg(t, rt, probe.ID, "probe-"+tc.name, "probe")
				waitForRunCount(t, rt, probe.ID, store.RunStatusCompleted, 1)

				ev, err := rt.Store().GetEvent(ctx, "fail-steer-"+tc.name)
				if err != nil || ev.Status != store.InboxEventStatusDiscarded || ev.DiscardedAt == nil {
					t.Fatalf("steer after failure = (%+v, %v), want discarded", ev, err)
				}
				assertDiscardedInboxEvent(t, sub, ev.ID, failedRuns[0].ID)
				if runs, err := rt.Store().ListRuns(ctx, sess.ID); err != nil || len(runs) != 1 {
					t.Fatalf("runs after failure = (%+v, %v), want strictly 1", runs, err)
				}
			})
		}
	})
}

func TestAbortRunIsolationAndSlowToolCancellation(t *testing.T) {
	t.Parallel()

	t.Run("AbortRun mid-stream cancels active run and stale runID never cancels newer run", func(t *testing.T) {
		t.Parallel()
		started1 := make(chan struct{})
		started2 := make(chan struct{})
		release2 := make(chan struct{})
		t.Cleanup(func() {
			select {
			case <-release2:
			default:
				close(release2)
			}
		})

		var turn atomic.Int32
		prov := &funcStreamProvider{
			name: "abort-run-iso",
			streamFn: func(ctx context.Context, _ *model.GenerateRequest) (<-chan model.StreamEvent, error) {
				n := turn.Add(1)
				ch := make(chan model.StreamEvent, 3)
				go func() {
					defer close(ch)
					if n == 1 {
						ch <- model.StreamEvent{Type: model.StreamEventTextDelta, Delta: "partial-1"}
						close(started1)
						<-ctx.Done()
						return
					}
					close(started2)
					select {
					case <-ctx.Done():
						return
					case <-release2:
					}
					ch <- model.StreamEvent{Type: model.StreamEventTextDelta, Delta: "run2-done"}
					ch <- model.StreamEvent{Type: model.StreamEventDone, StopReason: model.StopReasonStop}
				}()
				return ch, nil
			},
		}

		rt := newSchedulerTestRuntime(t, prov, core.WithWorkerCount(1))
		ctx := context.Background()
		sess := mustCreateSession(t, rt, store.Session{Title: "AbortRunPrecision"})
		sub := mustSubscribeSession(t, rt, sess.ID)
		mustStartScheduler(t, rt)

		mustSendMsg(t, rt, sess.ID, "r1", "first")
		waitForChan(t, started1, "Run 1 stream")
		runs1 := waitForRunCount(t, rt, sess.ID, store.RunStatusRunning, 1)
		run1ID := runs1[0].ID

		if ok, err := rt.AbortRun(ctx, run1ID); err != nil || !ok {
			t.Fatalf("AbortRun(%s) = (%v, %v), want (true, nil)", run1ID, ok, err)
		}
		waitForRunCount(t, rt, sess.ID, store.RunStatusAborted, 1)

		// Start Run 2 in the SAME session; AbortRun(run1ID) must return false and not affect Run 2.
		mustSendMsg(t, rt, sess.ID, "r2", "second")
		waitForChan(t, started2, "Run 2 stream")

		if ok, err := rt.AbortRun(ctx, run1ID); err != nil || ok {
			t.Fatalf("stale AbortRun(%s) = (%v, %v), want (false, nil)", run1ID, ok, err)
		}
		close(release2)
		runsAll := waitForRunCount(t, rt, sess.ID, store.RunStatusCompleted, 1)
		if len(runsAll) != 2 || runsAll[0].Status != store.RunStatusAborted || runsAll[1].Status != store.RunStatusCompleted {
			t.Fatalf("runsAll = %+v, want [aborted, completed]", runsAll)
		}

		events := waitForEvents(t, sub, func(evs []core.Event) bool {
			finished := 0
			for _, ev := range evs {
				if ev.Type == core.EventRunFinished {
					finished++
				}
			}
			return finished >= 2
		})
		var sawRun1Aborted bool
		for _, ev := range events {
			if ev.Type == core.EventRunFinished && ev.RunID == run1ID {
				assertRunEventPayload(t, ev, core.EventRunFinished, store.RunStatusAborted)
				sawRun1Aborted = true
			}
		}
		if !sawRun1Aborted {
			t.Fatal("missing EventRunFinished(aborted) for run1")
		}
	})

	t.Run("AbortSession mid-slow-tool aborts cleanly and Steer during tool injects into next step", func(t *testing.T) {
		t.Parallel()

		// Part A: slow tool aborted mid-execution keeps history forkable and discards queued steer.
		slowStarted := make(chan struct{})
		slowTool := &countTool{
			name:       "slow_read",
			sideEffect: tool.SideEffectReadOnly,
			execFn: func(ctx context.Context, _ tool.Call) (tool.Result, error) {
				close(slowStarted)
				<-ctx.Done()
				return tool.Result{}, ctx.Err()
			},
		}
		provA := model.NewReplayProvider([]model.ReplayTurn{
			turnEvents(model.StopReasonToolUse, nil, testkit.ToolUseBlock("tu_slow", "slow_read", `{}`)),
		})
		rtA := newSchedulerTestRuntime(t, provA, core.WithWorkerCount(1), core.WithTools(slowTool))
		ctx := context.Background()
		sessA := mustCreateSession(t, rtA, store.Session{Title: "SlowToolAbort"})
		subA := mustSubscribeSession(t, rtA, sessA.ID)
		mustStartScheduler(t, rtA)

		mustSendMsg(t, rtA, sessA.ID, "tool-abort-1", "run slow tool")
		waitForChan(t, slowStarted, "slow_read tool start")

		if res, err := rtA.Steer(ctx, core.SteerRequest{
			IdempotencyKey: "tool-abort-steer",
			SessionID:      sessA.ID,
			Text:           "abandoned steer",
		}); err != nil || res.Disposition != core.SteerMergedActiveRun {
			t.Fatalf("Steer during tool = (%+v, %v), want SteerMergedActiveRun", res, err)
		}
		if ok, err := rtA.AbortSession(ctx, sessA.ID); err != nil || !ok {
			t.Fatalf("AbortSession(slow tool) = (%v, %v), want (true, nil)", ok, err)
		}
		runsA := waitForRunCount(t, rtA, sessA.ID, store.RunStatusAborted, 1)
		if runsA[0].StopReason != model.StopReasonAborted {
			t.Fatalf("slow tool aborted run = %+v", runsA[0])
		}
		eventsA := waitForEvents(t, subA, func(evs []core.Event) bool {
			return len(evs) > 0 && evs[len(evs)-1].Type == core.EventRunFinished
		})
		assertRunEventPayload(t, eventsA[len(eventsA)-1], core.EventRunFinished, store.RunStatusAborted)

		if _, err := rtA.ForkSession(ctx, core.ForkRequest{SourceSessionID: sessA.ID, RunID: runsA[0].ID, StepNo: 1}); err != nil {
			t.Fatalf("ForkSession after slow-tool abort failed: %v", err)
		}
		if ev, err := rtA.Store().GetEvent(ctx, "tool-abort-steer"); err != nil || ev.Status != store.InboxEventStatusDiscarded {
			t.Fatalf("steer after slow-tool abort = (%+v, %v), want discarded", ev, err)
		}

		// Part B: Steer arriving during healthy tool execution injects before step 2 within same Run.
		toolBStarted := make(chan struct{})
		releaseToolB := make(chan struct{})
		t.Cleanup(func() {
			select {
			case <-releaseToolB:
			default:
				close(releaseToolB)
			}
		})
		quickTool := &countTool{
			name:       "gated_read",
			sideEffect: tool.SideEffectReadOnly,
			execFn: func(ctx context.Context, _ tool.Call) (tool.Result, error) {
				close(toolBStarted)
				select {
				case <-releaseToolB:
					return tool.Result{Output: "file-content"}, nil
				case <-ctx.Done():
					return tool.Result{}, ctx.Err()
				}
			},
		}
		provB := model.NewReplayProvider([]model.ReplayTurn{
			turnEvents(model.StopReasonToolUse, nil, testkit.ToolUseBlock("tu_q", "gated_read", `{}`)),
			turnEvents(model.StopReasonStop, nil, testkit.TextBlock("followed steer")),
		})
		rtB := newSchedulerTestRuntime(t, provB, core.WithWorkerCount(1), core.WithTools(quickTool))
		sessB := mustCreateSession(t, rtB, store.Session{Title: "ToolEntrySteer"})
		mustStartScheduler(t, rtB)

		mustSendMsg(t, rtB, sessB.ID, "tool-steer-seed", "inspect")
		waitForChan(t, toolBStarted, "gated_read start")

		resB, err := rtB.Steer(ctx, core.SteerRequest{
			IdempotencyKey: "tool-entry-steer",
			SessionID:      sessB.ID,
			Text:           "adjust step 2",
		})
		if err != nil || resB.Disposition != core.SteerMergedActiveRun {
			t.Fatalf("Steer during gated_read = (%+v, %v), want SteerMergedActiveRun", resB, err)
		}
		close(releaseToolB)

		runsB := waitForRunCount(t, rtB, sessB.ID, store.RunStatusCompleted, 1)
		if len(runsB) != 1 || runsB[0].ID != resB.RunID || runsB[0].CurrentStep != 2 {
			t.Fatalf("runsB = %+v, want single Run %s at step 2", runsB, resB.RunID)
		}
		calls := provB.Calls()
		if len(calls) != 2 {
			t.Fatalf("provB calls = %d, want 2", len(calls))
		}
		lastInStep2 := calls[1].Request.Messages[len(calls[1].Request.Messages)-1]
		if lastInStep2.Role != model.RoleUser || lastInStep2.Content[0].Text != "adjust step 2" {
			t.Fatalf("step 2 tail message = %+v, want steer 'adjust step 2'", lastInStep2)
		}
	})
}

func TestSteerCoalesceBacklogIsolatedFromPriorRunFailureAndMaxStepsBoundary(t *testing.T) {
	t.Parallel()

	t.Run("backlog SteerQueuedNextRun survives prior run failure while in-run SteerMergedActiveRun is discarded", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		run1Started := make(chan struct{})
		releaseRun1Fail := make(chan struct{})
		t.Cleanup(func() {
			select {
			case <-releaseRun1Fail:
			default:
				close(releaseRun1Fail)
			}
		})
		var calls atomic.Int32
		prov := &funcStreamProvider{
			name: "coalesce-isolation",
			streamFn: func(sCtx context.Context, _ *model.GenerateRequest) (<-chan model.StreamEvent, error) {
				n := calls.Add(1)
				ch := make(chan model.StreamEvent, 4)
				go func() {
					defer close(ch)
					if n == 1 {
						close(run1Started)
						select {
						case <-releaseRun1Fail:
							ch <- model.StreamEvent{Type: model.StreamEventError, Error: "upstream 500"}
							ch <- model.StreamEvent{Type: model.StreamEventDone, StopReason: model.StopReasonError}
						case <-sCtx.Done():
						}
						return
					}
					ch <- model.StreamEvent{Type: model.StreamEventTextDelta, Delta: "run2-handled-backlog-steer"}
					ch <- model.StreamEvent{Type: model.StreamEventDone, StopReason: model.StopReasonStop}
				}()
				return ch, nil
			},
		}

		rt := newSchedulerTestRuntime(t, prov, core.WithWorkerCount(1), core.WithCoalesceLimit(1))
		sess := mustCreateSession(t, rt, store.Session{Title: "CoalesceIsolation"})
		sub, err := rt.Events().Subscribe(ctx, core.SubscribeOptions{SessionID: sess.ID, BufferSize: 256})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = sub.Close() })
		if _, err := rt.PauseSession(ctx, sess.ID); err != nil {
			t.Fatal(err)
		}
		mustStartScheduler(t, rt)

		// Enqueue m1 (claimed by Run 1 under CoalesceLimit=1) followed by s2 (queued for Run 2).
		mustSendMsg(t, rt, sess.ID, "coalesce-m1", "m1")
		s2Res, err := rt.Steer(ctx, core.SteerRequest{
			IdempotencyKey: "coalesce-s2",
			SessionID:      sess.ID,
			Text:           "s2-for-run-2",
		})
		if err != nil || s2Res.Disposition != core.SteerQueuedNextRun || s2Res.RunID != "" {
			t.Fatalf("paused Steer s2 = (%+v, %v), want SteerQueuedNextRun with empty RunID", s2Res, err)
		}
		if _, err := rt.ResumeSession(ctx, sess.ID); err != nil {
			t.Fatal(err)
		}

		waitForChan(t, run1Started, "Run 1 start")
		mergedRes, err := rt.Steer(ctx, core.SteerRequest{
			IdempotencyKey: "coalesce-merged-in-run1",
			SessionID:      sess.ID,
			Text:           "discard-with-run-1",
		})
		if err != nil || mergedRes.Disposition != core.SteerMergedActiveRun || mergedRes.RunID == "" {
			t.Fatalf("in-run Steer = (%+v, %v), want SteerMergedActiveRun", mergedRes, err)
		}
		close(releaseRun1Fail)

		// Run 1 fails (discarding only mergedRes), while s2 remains pending and launches Run 2 -> completed!
		waitForRunCount(t, rt, sess.ID, store.RunStatusFailed, 1)
		waitForRunCount(t, rt, sess.ID, store.RunStatusCompleted, 1)

		runs, err := rt.Store().ListRuns(ctx, sess.ID)
		if err != nil || len(runs) != 2 || runs[0].Status != store.RunStatusFailed || runs[1].Status != store.RunStatusCompleted {
			t.Fatalf("runs = (%+v, %v), want [failed, completed]", runs, err)
		}
		evMerged, err := rt.Store().GetEvent(ctx, "coalesce-merged-in-run1")
		if err != nil || evMerged.Status != store.InboxEventStatusDiscarded || evMerged.RunID != runs[0].ID {
			t.Fatalf("merged steer = (%+v, %v), want discarded by Run 1 %s", evMerged, err, runs[0].ID)
		}
		assertDiscardedInboxEvent(t, sub, mergedRes.EventID, runs[0].ID)

		evS2, err := rt.Store().GetEvent(ctx, "coalesce-s2")
		if err != nil || evS2.Status != store.InboxEventStatusClaimed || evS2.RunID != runs[1].ID {
			t.Fatalf("backlog steer s2 = (%+v, %v), want claimed by Run 2 %s", evS2, err, runs[1].ID)
		}
	})

	t.Run("steer arriving at stepNo==maxSteps natural StopReasonStop completes Run 1 and executes cleanly in Run 2", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		inBeforeEnd := make(chan struct{})
		releaseBeforeEnd := make(chan struct{})
		t.Cleanup(func() {
			select {
			case <-releaseBeforeEnd:
			default:
				close(releaseBeforeEnd)
			}
		})
		var hookOnce sync.Once
		prov := model.NewReplayProvider([]model.ReplayTurn{
			turnEvents(model.StopReasonStop, nil, testkit.TextBlock("run1-final-answer")),
			turnEvents(model.StopReasonStop, nil, testkit.TextBlock("run2-steer-answer")),
		})
		rt := newSchedulerTestRuntime(t, prov,
			core.WithWorkerCount(1),
			core.WithMaxSteps(1),
			core.WithPollInterval(10*time.Second),
			core.WithLoopHooks(beforeRunEndHook(func(hCtx context.Context, _ core.RunEndHookContext) (core.LoopDecision, error) {
				hookOnce.Do(func() {
					close(inBeforeEnd)
					select {
					case <-releaseBeforeEnd:
					case <-hCtx.Done():
					}
				})
				return core.ProceedDecision(), nil
			})),
		)
		sess := mustCreateSession(t, rt, store.Session{Title: "MaxStepsNaturalStop"})
		mustStartScheduler(t, rt)
		mustSendMsg(t, rt, sess.ID, "maxsteps-seed", "initial")
		waitForChan(t, inBeforeEnd, "Run 1 BeforeRunEnd at maxSteps")

		steerRes, err := rt.Steer(ctx, core.SteerRequest{
			IdempotencyKey: "maxsteps-boundary-steer",
			SessionID:      sess.ID,
			Text:           "follow-up-in-run-2",
		})
		if err != nil || steerRes.EventID == "" {
			t.Fatalf("Steer at maxSteps boundary = (%+v, %v)", steerRes, err)
		}
		close(releaseBeforeEnd)

		runs := waitForRunCount(t, rt, sess.ID, store.RunStatusCompleted, 2)
		if len(runs) != 2 || runs[0].Status != store.RunStatusCompleted || runs[1].Status != store.RunStatusCompleted {
			t.Fatalf("runs = %+v, want 2 completed runs (no max steps failure)", runs)
		}
		ev, err := rt.Store().GetEvent(ctx, "maxsteps-boundary-steer")
		if err != nil || ev.Status != store.InboxEventStatusClaimed || ev.RunID != runs[1].ID {
			t.Fatalf("maxSteps steer event = (%+v, %v), want claimed by Run 2 %s", ev, err, runs[1].ID)
		}
		msgs, err := rt.Store().ListMessages(ctx, sess.ID)
		if err != nil || len(msgs) != 4 {
			t.Fatalf("messages = (%+v, %v), want 4 messages (user1, asst1, user2, asst2)", msgs, err)
		}
		if msgs[2].RunID != runs[1].ID || msgs[2].Content[0].Text != "follow-up-in-run-2" || msgs[3].Content[0].Text != "run2-steer-answer" {
			t.Fatalf("Run 2 messages = %+v", msgs[2:])
		}
	})
}

func assertDiscardedInboxEvent(t *testing.T, sub *core.Subscription, eventID, wantRunID string) {
	t.Helper()
	var pendingSeq, discardedSeq uint64
	var discardedRunID string
	for {
		select {
		case ev := <-sub.Events():
			if ev.Type != core.EventInboxUpdated {
				continue
			}
			var d core.InboxEventData
			if err := json.Unmarshal(ev.Data, &d); err != nil {
				t.Fatalf("unmarshal EventInboxUpdated: %v", err)
			}
			if d.EventID != eventID {
				continue
			}
			switch d.Status {
			case store.InboxEventStatusPending:
				pendingSeq = ev.Seq
			case store.InboxEventStatusDiscarded:
				discardedSeq = ev.Seq
				discardedRunID = d.RunID
			}
		default:
			if pendingSeq == 0 || discardedSeq == 0 || pendingSeq >= discardedSeq {
				t.Fatalf("EventInboxUpdated for %s: pendingSeq=%d discardedSeq=%d, want 0 < pending < discarded", eventID, pendingSeq, discardedSeq)
			}
			if discardedRunID != wantRunID {
				t.Fatalf("EventInboxUpdated(discarded) RunID = %q, want %q", discardedRunID, wantRunID)
			}
			return
		}
	}
}
