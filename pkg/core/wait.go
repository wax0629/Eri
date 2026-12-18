package core

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
)

const (
	// InboxEventTypeTaskCompleted is the canonical non-user event_inbox type for
	// targeted background task completion wakeups.
	InboxEventTypeTaskCompleted = store.InboxEventTypeTaskCompleted

	// MessageSourceTaskCompleted marks a tool_result or event payload injected from
	// a background task completion notification (never disguised as user_message).
	MessageSourceTaskCompleted = "task_completed"

	// MessageSourceWaitInterrupted marks a wait tool_result resolved early because
	// user steering interrupted the waiting Run before the task finished.
	MessageSourceWaitInterrupted = "wait_interrupted"
)

// TaskCompletedIdempotencyKey returns the deterministic event_inbox idempotency key
// ("task_completed:<task_id>:<run_id>") for a background task completion event.
func TaskCompletedIdempotencyKey(taskID, runID string) string {
	return store.TaskCompletedIdempotencyKey(taskID, runID)
}

// TaskCompletionEvent describes a terminal background task outcome delivered to
// Runtime.NotifyTaskCompleted for targeted idempotent wakeup of a waiting Run.
type TaskCompletionEvent struct {
	TaskID      string     `json:"task_id"`
	SessionID   string     `json:"session_id"`
	RunID       string     `json:"run_id,omitempty"`
	Status      string     `json:"status"`
	ExitCode    *int       `json:"exit_code,omitempty"`
	DurationMs  int64      `json:"duration_ms,omitempty"`
	OutputBytes int64      `json:"output_bytes,omitempty"`
	Summary     string     `json:"summary,omitempty"`
	Command     string     `json:"command,omitempty"`
	Error       string     `json:"error,omitempty"`
	FinishedAt  *time.Time `json:"finished_at,omitempty"`
}

// TaskCompletionNotifyResult reports the idempotent persistence and wakeup result
// of Runtime.NotifyTaskCompleted.
type TaskCompletionNotifyResult struct {
	Event     store.InboxEvent `json:"event"`
	Inserted  bool             `json:"inserted"`
	Duplicate bool             `json:"duplicate"`
	TargetRun string           `json:"target_run_id,omitempty"`
	Woken     bool             `json:"woken"`
}

type suspendedRunState struct {
	run             store.Run
	wait            store.RunTaskWait
	runCtx          context.Context
	runCancel       context.CancelFunc
	desiredThinking model.ThinkingLevel
}

type waitActionSignal struct {
	slot          int
	action        store.Action
	taskID        string
	initialResult Result
	leftRunning   bool
}

type loopStepExecResult struct {
	blocks []model.ContentBlock
	wait   *waitActionSignal
}

// NotifyTaskCompleted idempotently persists a non-user InboxEventTypeTaskCompleted
// event keyed by "task_completed:<task_id>:<run_id>" and wakes the scheduler so the
// waiting Run re-acquires its lease and continues inference exactly once.
//
// Duplicate notifications for the same (task_id, run_id) return Duplicate=true and
// Woken=false without triggering a second wakeup. Notifications arriving before the
// Run suspends remain persisted in event_inbox so SuspendRunForTaskWait consumes them
// immediately without deadlocking.
func (r *Runtime) NotifyTaskCompleted(ctx context.Context, ev TaskCompletionEvent) (TaskCompletionNotifyResult, error) {
	if err := r.beginOp(); err != nil {
		return TaskCompletionNotifyResult{}, err
	}
	defer r.opWG.Done()

	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return TaskCompletionNotifyResult{}, err
	}

	ev, err := normalizeTaskCompletionEvent(ev)
	if err != nil {
		return TaskCompletionNotifyResult{}, err
	}

	targetRun, hasTarget, err := r.resolveTaskCompletionTarget(ctx, ev)
	if err != nil {
		return TaskCompletionNotifyResult{}, err
	}
	if !hasTarget {
		return TaskCompletionNotifyResult{}, nil
	}

	ev.SessionID = targetRun.SessionID
	ev.RunID = targetRun.ID
	idemKey := TaskCompletedIdempotencyKey(ev.TaskID, targetRun.ID)

	if targetRun.Status.IsTerminal() {
		existing, getErr := r.store.GetEvent(ctx, idemKey)
		if getErr == nil {
			return TaskCompletionNotifyResult{
				Event:     existing,
				Inserted:  false,
				Duplicate: true,
				TargetRun: targetRun.ID,
				Woken:     false,
			}, nil
		}
		if !errors.Is(getErr, store.ErrNotFound) {
			return TaskCompletionNotifyResult{}, getErr
		}
		return TaskCompletionNotifyResult{
			TargetRun: targetRun.ID,
			Woken:     false,
		}, nil
	}

	payload, err := json.Marshal(ev)
	if err != nil {
		return TaskCompletionNotifyResult{}, fmt.Errorf("%w: marshal task_completed payload: %w", store.ErrInvalidInput, err)
	}

	inboxEv, inserted, err := r.enqueueInboxEvent(ctx, store.InboxEvent{
		IdempotencyKey: idemKey,
		SessionID:      targetRun.SessionID,
		Type:           InboxEventTypeTaskCompleted,
		Payload:        payload,
		RunID:          targetRun.ID,
	})
	if err != nil {
		return TaskCompletionNotifyResult{}, err
	}

	woken := false
	if inserted {
		if slot := r.getActiveSlot(targetRun.SessionID); slot != nil {
			slot.mu.Lock()
			if slot.runID == targetRun.ID && slot.waiting && slot.suspended != nil && slot.suspended.wait.TaskID == ev.TaskID {
				slot.waitSignaled = true
				woken = true
			}
			slot.mu.Unlock()
		}
		r.signalWakeup()
	}

	return TaskCompletionNotifyResult{
		Event:     inboxEv,
		Inserted:  inserted,
		Duplicate: !inserted,
		TargetRun: targetRun.ID,
		Woken:     woken,
	}, nil
}

func normalizeTaskCompletionEvent(ev TaskCompletionEvent) (TaskCompletionEvent, error) {
	ev.TaskID = strings.TrimSpace(ev.TaskID)
	ev.SessionID = strings.TrimSpace(ev.SessionID)
	ev.RunID = strings.TrimSpace(ev.RunID)
	ev.Status = strings.TrimSpace(ev.Status)
	if err := validateWaitTaskID(ev.TaskID); err != nil {
		return TaskCompletionEvent{}, err
	}
	if ev.SessionID == "" && ev.RunID == "" {
		return TaskCompletionEvent{}, fmt.Errorf("%w: session_id or run_id is required for task_completed", store.ErrInvalidInput)
	}
	if ev.Status == "" {
		ev.Status = "exited"
	} else if strings.EqualFold(ev.Status, "running") {
		return TaskCompletionEvent{}, fmt.Errorf("%w: task_completed status must be terminal, got %q", store.ErrInvalidInput, ev.Status)
	}
	if ev.ExitCode != nil {
		code := *ev.ExitCode
		ev.ExitCode = &code
	}
	if ev.FinishedAt != nil {
		ts := ev.FinishedAt.UTC()
		ev.FinishedAt = &ts
	}
	return ev, nil
}

func validateWaitTaskID(taskID string) error {
	if taskID == "" {
		return fmt.Errorf("%w: task_id is required", store.ErrInvalidInput)
	}
	if !utf8.ValidString(taskID) {
		return fmt.Errorf("%w: task_id must be valid UTF-8", store.ErrInvalidInput)
	}
	for _, ch := range taskID {
		if unicode.IsControl(ch) || unicode.IsSpace(ch) {
			return fmt.Errorf("%w: task_id %q must not contain whitespace or control characters", store.ErrInvalidInput, taskID)
		}
	}
	return nil
}

func validateTaskCompletedPayload(payload json.RawMessage) error {
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) == 0 {
		return fmt.Errorf("%w: %s requires non-empty JSON payload", store.ErrInvalidInput, InboxEventTypeTaskCompleted)
	}
	var ev TaskCompletionEvent
	if err := json.Unmarshal(trimmed, &ev); err != nil {
		return fmt.Errorf("%w: decode %s payload: %w", store.ErrInvalidInput, InboxEventTypeTaskCompleted, err)
	}
	if err := validateWaitTaskID(strings.TrimSpace(ev.TaskID)); err != nil {
		return err
	}
	if strings.EqualFold(strings.TrimSpace(ev.Status), "running") {
		return fmt.Errorf("%w: task_completed status must be terminal, got %q", store.ErrInvalidInput, ev.Status)
	}
	return nil
}

func (r *Runtime) resolveTaskCompletionTarget(ctx context.Context, ev TaskCompletionEvent) (store.Run, bool, error) {
	if ev.RunID != "" {
		run, err := r.store.GetRun(ctx, ev.RunID)
		if err != nil {
			return store.Run{}, false, err
		}
		if ev.SessionID != "" && run.SessionID != ev.SessionID {
			return store.Run{}, false, fmt.Errorf("%w: run %s belongs to session %s, not %s", store.ErrInvalidInput, run.ID, run.SessionID, ev.SessionID)
		}
		if !run.Status.IsTerminal() {
			return run, true, nil
		}
		// If the originating Run already finished, check whether a newer active Run
		// in the same session is explicitly waiting on this task_id.
		activeRuns, err := r.store.ListActiveRunsBySession(ctx, run.SessionID)
		if err != nil {
			return store.Run{}, false, err
		}
		for _, ar := range activeRuns {
			if w, ok := store.ParseRunTaskWait(ar); ok && w.TaskID == ev.TaskID {
				return ar, true, nil
			}
		}
		return run, true, nil
	}

	if _, err := r.store.GetSession(ctx, ev.SessionID); err != nil {
		return store.Run{}, false, err
	}
	activeRuns, err := r.store.ListActiveRunsBySession(ctx, ev.SessionID)
	if err != nil {
		return store.Run{}, false, err
	}
	var fallback *store.Run
	for i := range activeRuns {
		ar := activeRuns[i]
		if w, ok := store.ParseRunTaskWait(ar); ok && w.TaskID == ev.TaskID {
			return ar, true, nil
		}
		if fallback == nil && ar.Status == store.RunStatusRunning {
			cp := ar
			fallback = &cp
		}
	}
	if fallback != nil {
		return *fallback, true, nil
	}
	return store.Run{}, false, nil
}

func (s *activeSessionSlot) enterWaiting(state *suspendedRunState) bool {
	if s == nil || state == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.phase != slotPhaseActive || state.runCtx.Err() != nil {
		return false
	}
	s.waiting = true
	s.waitSignaled = false
	s.suspended = state
	s.waitingFlag.Store(true)
	return true
}

func (r *Runtime) snapshotWaitingSlots() []*activeSessionSlot {
	r.activeMu.Lock()
	var slots []*activeSessionSlot
	for _, slot := range r.activeRuns {
		if slot != nil && slot.waitingFlag.Load() {
			slots = append(slots, slot)
		}
	}
	r.activeMu.Unlock()
	return slots
}

func (r *Runtime) claimAndResumeWaitingRun() (bool, error) {
	if err := r.beginOp(); err != nil {
		return false, err
	}
	defer r.opWG.Done()

	if r.IsClosed() {
		return false, ErrRuntimeClosed
	}

	candidates := r.snapshotWaitingSlots()
	if len(candidates) == 0 {
		return false, nil
	}

	type waitProbe struct {
		slot      *activeSessionSlot
		waitingAt time.Time
		runID     string
		taskID    string
		isAbort   bool
		hasSteer  bool
	}
	probes := make([]waitProbe, 0, len(candidates))
	for _, slot := range candidates {
		slot.mu.Lock()
		if slot.waiting && slot.suspended != nil {
			probes = append(probes, waitProbe{
				slot:      slot,
				waitingAt: slot.suspended.wait.WaitingAt,
				runID:     slot.suspended.run.ID,
				taskID:    slot.suspended.wait.TaskID,
				isAbort:   slot.phase == slotPhaseAborting || slot.suspended.runCtx.Err() != nil || r.IsClosed(),
				hasSteer:  slot.phase == slotPhaseActive && len(slot.steerQueue) > 0,
			})
		}
		slot.mu.Unlock()
	}
	if len(probes) == 0 {
		return false, nil
	}
	slices.SortFunc(probes, func(a, b waitProbe) int {
		if d := a.waitingAt.Compare(b.waitingAt); d != 0 {
			return d
		}
		return cmp.Compare(a.runID, b.runID)
	})

	checkCtx, checkCancel := context.WithTimeout(r.intakeCtx, r.abortPersistTimeout())
	defer checkCancel()

	for _, p := range probes {
		ready := p.isAbort || p.hasSteer
		if !ready {
			ev, err := r.store.GetEvent(checkCtx, TaskCompletedIdempotencyKey(p.taskID, p.runID))
			if err != nil {
				if errors.Is(err, store.ErrNotFound) {
					continue
				}
				return false, err
			}
			if ev.Status != store.InboxEventStatusPending {
				continue
			}
			ready = true
		}
		if !ready {
			continue
		}

		// Atomically claim ownership of this suspended slot under slot.mu so at most
		// one scheduler worker resumes or aborts it.
		p.slot.mu.Lock()
		if !p.slot.waiting || p.slot.suspended == nil {
			p.slot.mu.Unlock()
			continue
		}
		suspended := p.slot.suspended
		p.slot.waiting = false
		p.slot.waitSignaled = false
		p.slot.suspended = nil
		p.slot.waitingFlag.Store(false)
		isAbort := p.slot.phase == slotPhaseAborting || suspended.runCtx.Err() != nil || r.IsClosed()
		p.slot.mu.Unlock()

		r.resumeSuspendedRun(p.slot, suspended, isAbort)
		return true, nil
	}
	return false, nil
}

// drainSuspendedRuns finalizes any remaining suspended Runs as aborted during Shutdown
// before workers exit and before EventBus/Store are closed.
func (r *Runtime) drainSuspendedRuns() {
	for {
		candidates := r.snapshotWaitingSlots()
		if len(candidates) == 0 {
			return
		}
		claimedAny := false
		for _, slot := range candidates {
			slot.mu.Lock()
			if !slot.waiting || slot.suspended == nil {
				slot.mu.Unlock()
				continue
			}
			suspended := slot.suspended
			slot.waiting = false
			slot.waitSignaled = false
			slot.suspended = nil
			slot.waitingFlag.Store(false)
			slot.abortLocked()
			slot.mu.Unlock()

			claimedAny = true
			r.resumeSuspendedRun(slot, suspended, true)
		}
		if !claimedAny {
			return
		}
	}
}

func (r *Runtime) resumeSuspendedRun(slot *activeSessionSlot, suspended *suspendedRunState, isAbort bool) {
	run := suspended.run
	runCtx := suspended.runCtx
	runCancel := suspended.runCancel
	desiredThinking := suspended.desiredThinking

	keepSlot := false
	defer func() {
		if !keepSlot {
			runCancel()
			r.unregisterActiveSlot(run.SessionID, slot)
		}
		r.signalWakeup()
	}()

	// Kick an idle peer worker so other sessions or wakeups do not wait for PollInterval.
	r.signalWakeup()

	if isAbort || r.IsClosed() || runCtx.Err() != nil {
		if persistErr := r.finalizeStrandedRun(runCtx, run, cmp.Or(runCtx.Err(), context.Canceled)); persistErr != nil {
			r.recordDrainError(run.ID, persistErr)
		}
		return
	}

	wakeup, err := r.store.ClaimWaitingRunWakeup(runCtx, store.ClaimWaitingRunWakeupParams{
		RunID:         run.ID,
		ExpectedEpoch: run.Epoch,
	})
	if err != nil {
		if persistErr := r.finalizeStrandedRun(runCtx, run, err); persistErr != nil {
			r.recordDrainError(run.ID, persistErr)
		}
		return
	}
	run = wakeup.Run

	var (
		resumedRun  store.Run
		reSuspended bool
	)
	if wakeup.CompletionEvent != nil {
		resumedRun, desiredThinking, err = r.commitWakeupCompletionStep(runCtx, run, wakeup.Wait, *wakeup.CompletionEvent, slot.drainSteers(), desiredThinking)
	} else {
		steers := slot.drainSteers()
		if len(steers) == 0 && runCtx.Err() == nil && !r.IsClosed() {
			// A steer may have been canceled via CancelInboxEvent between probe and claim.
			// Re-suspend cleanly without dropping the wait target.
			reRes, reErr := r.store.SuspendRunForTaskWait(runCtx, store.SuspendRunTaskWaitParams{
				RunID:         run.ID,
				ExpectedEpoch: run.Epoch,
				Wait:          wakeup.Wait,
			})
			if reErr != nil {
				if persistErr := r.finalizeStrandedRun(runCtx, run, reErr); persistErr != nil {
					r.recordDrainError(run.ID, persistErr)
				}
				return
			}
			if reRes.AlreadyCompleted && reRes.CompletionEvent != nil {
				resumedRun, desiredThinking, err = r.commitWakeupCompletionStep(runCtx, reRes.Run, wakeup.Wait, *reRes.CompletionEvent, slot.drainSteers(), desiredThinking)
			} else {
				nextState := &suspendedRunState{
					run:             reRes.Run,
					wait:            wakeup.Wait,
					runCtx:          runCtx,
					runCancel:       runCancel,
					desiredThinking: desiredThinking,
				}
				if slot.enterWaiting(nextState) {
					keepSlot = true
					reSuspended = true
				} else {
					if persistErr := r.finalizeStrandedRun(runCtx, reRes.Run, cmp.Or(runCtx.Err(), context.Canceled)); persistErr != nil {
						r.recordDrainError(reRes.Run.ID, persistErr)
					}
					return
				}
			}
		} else {
			resumedRun, desiredThinking, err = r.commitWakeupSteerInterruptStep(runCtx, run, wakeup.Wait, steers, desiredThinking)
		}
	}
	if reSuspended {
		return
	}
	if err != nil {
		if persistErr := r.finalizeStrandedRun(runCtx, run, err); persistErr != nil {
			r.recordDrainError(run.ID, persistErr)
		}
		return
	}
	run = resumedRun

	var nextSuspended *suspendedRunState
	execOpts := RunExecOptions{
		DesiredThinking:  desiredThinking,
		DrainSteers:      slot.drainSteers,
		TryBeginFinalize: slot.tryBeginFinalize,
		onSuspend: func(sRun store.Run, sWait store.RunTaskWait, sThinking model.ThinkingLevel) {
			nextSuspended = &suspendedRunState{
				run:             sRun,
				wait:            sWait,
				runCtx:          runCtx,
				runCancel:       runCancel,
				desiredThinking: sThinking,
			}
		},
	}
	if _, err := r.executeRun(runCtx, run, execOpts); err != nil {
		if persistErr := r.finalizeStrandedRun(runCtx, run, err); persistErr != nil {
			r.recordDrainError(run.ID, persistErr)
		}
		return
	}
	if nextSuspended != nil {
		if slot.enterWaiting(nextSuspended) {
			keepSlot = true
			return
		}
		if persistErr := r.finalizeStrandedRun(runCtx, nextSuspended.run, cmp.Or(runCtx.Err(), context.Canceled)); persistErr != nil {
			r.recordDrainError(nextSuspended.run.ID, persistErr)
		}
	}
}

func (r *Runtime) executeStepActionsForLoop(ctx context.Context, run store.Run, actions []store.Action, allowWait bool) (loopStepExecResult, error) {
	e := r.executor
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return loopStepExecResult{}, err
	}
	if len(actions) == 0 {
		return loopStepExecResult{blocks: []model.ContentBlock{}}, nil
	}
	ordered, err := orderAndValidateActions(run, actions)
	if err != nil {
		return loopStepExecResult{}, err
	}

	results := make([]model.ContentBlock, len(ordered))
	waits := make([]*waitActionSignal, len(ordered))
	planned := make([]plannedAction, 0, len(ordered))
	anySideEffect := false

	for slotIdx, act := range ordered {
		if err := ctx.Err(); err != nil {
			return loopStepExecResult{}, err
		}
		item, blockReason, evalErr := e.evaluateAction(ctx, run, slotIdx, act)
		if evalErr != nil {
			return loopStepExecResult{}, evalErr
		}
		if blockReason != "" {
			blk, err := e.blockAction(ctx, run, act, blockReason)
			if err != nil {
				return loopStepExecResult{}, err
			}
			results[slotIdx] = blk
			continue
		}
		if item.sideEffect {
			anySideEffect = true
		}
		planned = append(planned, item)
	}
	if len(planned) == 0 {
		return loopStepExecResult{blocks: results}, nil
	}

	if !anySideEffect && len(planned) > 1 {
		if err := e.executeConcurrentForLoop(ctx, run, planned, results, waits, allowWait); err != nil {
			return loopStepExecResult{}, err
		}
	} else {
		for _, item := range planned {
			blk, sig, err := e.executeOneForLoop(ctx, run, item, allowWait)
			if err != nil {
				return loopStepExecResult{}, err
			}
			results[item.slot] = blk
			waits[item.slot] = sig
		}
	}

	var primary *waitActionSignal
	for i := range waits {
		sig := waits[i]
		if sig == nil {
			continue
		}
		if primary == nil {
			primary = sig
			continue
		}
		// Only one wait action per step remains suspended; finalize any additional wait action.
		if sig.leftRunning {
			blk, err := e.acceptActionResult(ctx, run, sig.action, sig.initialResult)
			if err != nil {
				return loopStepExecResult{}, err
			}
			results[sig.slot] = blk
		}
	}
	return loopStepExecResult{blocks: results, wait: primary}, nil
}

func (e *ActionExecutor) executeConcurrentForLoop(
	ctx context.Context,
	run store.Run,
	planned []plannedAction,
	results []model.ContentBlock,
	waits []*waitActionSignal,
	allowWait bool,
) error {
	execCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		wg       sync.WaitGroup
		errMu    sync.Mutex
		firstErr error
	)
	recordErr := func(err error) {
		errMu.Lock()
		if firstErr == nil || (ctx.Err() == nil && isContextErr(firstErr) && !isContextErr(err)) {
			firstErr = err
		}
		errMu.Unlock()
		cancel()
	}

	for _, item := range planned {
		wg.Add(1)
		go func(it plannedAction) {
			defer wg.Done()
			blk, sig, err := e.executeOneForLoop(execCtx, run, it, allowWait)
			if err != nil {
				recordErr(err)
				return
			}
			results[it.slot] = blk
			waits[it.slot] = sig
		}(item)
	}
	wg.Wait()
	return firstErr
}

func (e *ActionExecutor) executeOneForLoop(ctx context.Context, run store.Run, item plannedAction, allowWait bool) (model.ContentBlock, *waitActionSignal, error) {
	if err := ctx.Err(); err != nil {
		return model.ContentBlock{}, nil, err
	}
	runningAct, err := e.store.TransitionActionState(ctx, store.TransitionActionParams{
		ActionID: item.action.ID, ExpectedEpoch: run.Epoch, ToState: store.ActionStateRunning,
	})
	if err != nil {
		return model.ContentBlock{}, nil, err
	}
	e.publishActionUpdated(runningAct)

	res, execErr := item.tool.Execute(ctx, item.call.Clone())
	if ctxErr := ctx.Err(); ctxErr != nil {
		return model.ContentBlock{}, nil, ctxErr
	}
	if execErr != nil {
		res = Result{Output: execErr.Error(), IsError: true}
	}

	waitTaskID := res.ResolvedWaitForTaskID()
	if waitTaskID != "" && allowWait {
		resCopy := res.Clone()
		if resCopy.Metadata == nil {
			resCopy.Metadata = make(map[string]string, 1)
		}
		resCopy.Metadata[MetadataKeyWaitForTaskID] = waitTaskID

		// Keep read-only wait actions (such as task(action="wait")) in ActionStateRunning
		// while suspended so they transition to ACCEPTED with the real completion outcome.
		// Mutating tools that declare WaitForTaskID transition to ACCEPTED immediately so
		// an abort or crash never misclassifies their already-completed side effect as UNKNOWN.
		if !item.sideEffect {
			return resCopy.ToContentBlock(item.action.ToolUseID, item.action.ToolName), &waitActionSignal{
				slot:          item.slot,
				action:        runningAct,
				taskID:        waitTaskID,
				initialResult: resCopy,
				leftRunning:   true,
			}, nil
		}
		blk, accAct, err := e.acceptActionResultWithAction(ctx, run, runningAct, resCopy)
		if err != nil {
			return model.ContentBlock{}, nil, err
		}
		return blk, &waitActionSignal{
			slot:          item.slot,
			action:        accAct,
			taskID:        waitTaskID,
			initialResult: resCopy,
			leftRunning:   false,
		}, nil
	}

	if waitTaskID != "" {
		if res.Metadata == nil {
			res.Metadata = make(map[string]string, 1)
		}
		res.Metadata[MetadataKeyWaitForTaskID] = waitTaskID
	}
	blk, err := e.acceptActionResult(ctx, run, runningAct, res)
	if err != nil {
		return model.ContentBlock{}, nil, err
	}
	return blk, nil, nil
}

func (e *ActionExecutor) acceptActionResult(ctx context.Context, run store.Run, act store.Action, res Result) (model.ContentBlock, error) {
	blk, _, err := e.acceptActionResultWithAction(ctx, run, act, res)
	return blk, err
}

func (e *ActionExecutor) acceptActionResultWithAction(ctx context.Context, run store.Run, act store.Action, res Result) (model.ContentBlock, store.Action, error) {
	params := store.TransitionActionParams{
		ActionID: act.ID, ExpectedEpoch: run.Epoch, ToState: store.ActionStateAccepted,
		ResultIsError: res.IsError, ResultMedia: res.Media.Clone(),
		ResultMetadata: maps.Clone(res.Metadata), EditDiffRef: res.EditDiffRef,
	}
	if res.IsError {
		params.ErrorMessage = cmp.Or(summarizeOutput(res.Output), "tool returned error")
	} else {
		params.ResultSummary = summarizeOutput(res.Output)
	}
	if err := e.attachRecoverableResult(&params, act.ID, res.Output); err != nil {
		return model.ContentBlock{}, store.Action{}, err
	}
	acceptedAct, err := e.store.TransitionActionState(ctx, params)
	if err != nil {
		return model.ContentBlock{}, store.Action{}, err
	}
	e.publishActionUpdated(acceptedAct)
	return res.ToContentBlock(act.ToolUseID, act.ToolName), acceptedAct, nil
}

func (r *Runtime) handleToolUseWait(
	ctx context.Context,
	run store.Run,
	stepNo int,
	execRes loopStepExecResult,
	opts *RunExecOptions,
) (store.Run, bool, error) {
	sig := execRes.wait
	if ctx.Err() != nil {
		out, ferr := r.reconcileCommittedToolStepAndTerminate(ctx, run, stepNo, nil, ctx.Err())
		return out, false, ferr
	}

	// If user steering already arrived before suspending, resolve the wait immediately
	// without parking the Run.
	if steers := drainSteers(opts.DrainSteers); len(steers) > 0 {
		applySteerThinking(opts, steers)
		blocks := slices.Clone(execRes.blocks)
		interruptedRes := buildWaitInterruptedResult(sig.taskID, sig.initialResult, !sig.leftRunning)
		if sig.leftRunning {
			blk, err := r.executor.acceptActionResult(ctx, run, sig.action, interruptedRes)
			if err != nil {
				out, cerr := r.reconcileCommittedToolStepAndTerminate(ctx, run, stepNo, nil, err)
				return out, false, cerr
			}
			blocks[sig.slot] = blk
		} else {
			blocks[sig.slot] = interruptedRes.ToContentBlock(sig.action.ToolUseID, sig.action.ToolName)
		}
		msgs, consumeIDs := buildStepAndSteerMessages(stepNo, blocks, waitInterruptedMessageMetadata(sig.taskID), steers)
		commitRes, err := r.commitRunStepAndPublish(ctx, store.CommitRunStepParams{
			RunID: run.ID, ExpectedEpoch: run.Epoch, StepNo: &stepNo, UsageTotal: &run.UsageTotal,
			ConsumeEventIDs: consumeIDs, Messages: msgs,
		})
		if err != nil {
			out, cerr := r.reconcileCommittedToolStepAndTerminate(ctx, run, stepNo, blocks, err)
			return out, false, cerr
		}
		return commitRes.Run, true, nil
	}

	waitRecord := store.RunTaskWait{
		TaskID:    sig.taskID,
		StepNo:    stepNo,
		ActionID:  sig.action.ID,
		ToolUseID: sig.action.ToolUseID,
		ToolName:  sig.action.ToolName,
	}
	suspendRes, err := r.store.SuspendRunForTaskWait(ctx, store.SuspendRunTaskWaitParams{
		RunID:         run.ID,
		ExpectedEpoch: run.Epoch,
		Wait:          waitRecord,
	})
	if err != nil {
		out, cerr := r.reconcileCommittedToolStepAndTerminate(ctx, run, stepNo, nil, err)
		return out, false, cerr
	}

	// Lost-wakeup guard: if task_completed is already persisted in event_inbox, consume it
	// immediately and continue running without suspending or releasing the worker.
	if suspendRes.AlreadyCompleted && suspendRes.CompletionEvent != nil {
		compEv := decodeTaskCompletionPayload(sig.taskID, *suspendRes.CompletionEvent)
		compRes := buildTaskCompletionResult(compEv, *suspendRes.CompletionEvent, sig.initialResult, !sig.leftRunning)
		blocks := slices.Clone(execRes.blocks)
		if sig.leftRunning {
			blk, err := r.executor.acceptActionResult(ctx, run, sig.action, compRes)
			if err != nil {
				out, cerr := r.reconcileCommittedToolStepAndTerminate(ctx, run, stepNo, nil, err)
				return out, false, cerr
			}
			blocks[sig.slot] = blk
		} else {
			blocks[sig.slot] = compRes.ToContentBlock(sig.action.ToolUseID, sig.action.ToolName)
		}
		var consumeIDs []string
		if suspendRes.CompletionEvent.Status == store.InboxEventStatusPending {
			consumeIDs = []string{suspendRes.CompletionEvent.ID}
		}
		commitRes, err := r.commitRunStepAndPublish(ctx, store.CommitRunStepParams{
			RunID: run.ID, ExpectedEpoch: run.Epoch, StepNo: &stepNo, UsageTotal: &run.UsageTotal,
			ConsumeEventIDs: consumeIDs,
			Messages: []store.StoredMessage{{
				StepNo:   stepNo,
				Role:     model.RoleToolResult,
				Content:  blocks,
				Metadata: taskCompletedMessageMetadata(compEv, *suspendRes.CompletionEvent),
			}},
		})
		if err != nil {
			out, cerr := r.reconcileCommittedToolStepAndTerminate(ctx, run, stepNo, blocks, err)
			return out, false, cerr
		}
		return commitRes.Run, true, nil
	}

	if parsedWait, ok := store.ParseRunTaskWait(suspendRes.Run); ok {
		waitRecord = *parsedWait
	}
	if opts != nil && opts.onSuspend != nil {
		opts.onSuspend(suspendRes.Run, waitRecord, opts.DesiredThinking)
	}
	return suspendRes.Run, false, nil
}

func (r *Runtime) commitWakeupCompletionStep(
	ctx context.Context,
	run store.Run,
	wait store.RunTaskWait,
	inboxEv store.InboxEvent,
	steers []SteerInput,
	desiredThinking model.ThinkingLevel,
) (store.Run, model.ThinkingLevel, error) {
	compEv := decodeTaskCompletionPayload(wait.TaskID, inboxEv)
	blocks, err := r.buildResumedStepBlocks(ctx, run, wait, func(_ store.Action, alreadyAccepted bool, prev model.ContentBlock) Result {
		initial := Result{Output: prev.ToolOutput, IsError: prev.IsError, Media: prev.Media.Clone()}
		return buildTaskCompletionResult(compEv, inboxEv, initial, alreadyAccepted)
	})
	if err != nil {
		return run, desiredThinking, err
	}

	nextThinking := mergeSteerThinking(desiredThinking, steers)
	msgs, steerConsumeIDs := buildStepAndSteerMessages(wait.StepNo, blocks, taskCompletedMessageMetadata(compEv, inboxEv), steers)
	consumeIDs := make([]string, 0, 1+len(steerConsumeIDs))
	if inboxEv.Status == store.InboxEventStatusPending {
		consumeIDs = append(consumeIDs, inboxEv.ID)
	}
	consumeIDs = append(consumeIDs, steerConsumeIDs...)

	stepNo := wait.StepNo
	commitRes, err := r.commitRunStepAndPublish(ctx, store.CommitRunStepParams{
		RunID:           run.ID,
		ExpectedEpoch:   run.Epoch,
		StepNo:          &stepNo,
		UsageTotal:      &run.UsageTotal,
		ConsumeEventIDs: consumeIDs,
		Messages:        msgs,
	})
	if err != nil {
		return run, nextThinking, err
	}
	return commitRes.Run, nextThinking, nil
}

func (r *Runtime) commitWakeupSteerInterruptStep(
	ctx context.Context,
	run store.Run,
	wait store.RunTaskWait,
	steers []SteerInput,
	desiredThinking model.ThinkingLevel,
) (store.Run, model.ThinkingLevel, error) {
	blocks, err := r.buildResumedStepBlocks(ctx, run, wait, func(_ store.Action, alreadyAccepted bool, prev model.ContentBlock) Result {
		initial := Result{Output: prev.ToolOutput, IsError: prev.IsError, Media: prev.Media.Clone()}
		return buildWaitInterruptedResult(wait.TaskID, initial, alreadyAccepted)
	})
	if err != nil {
		return run, desiredThinking, err
	}

	nextThinking := mergeSteerThinking(desiredThinking, steers)
	msgs, consumeIDs := buildStepAndSteerMessages(wait.StepNo, blocks, waitInterruptedMessageMetadata(wait.TaskID), steers)
	stepNo := wait.StepNo
	commitRes, err := r.commitRunStepAndPublish(ctx, store.CommitRunStepParams{
		RunID:           run.ID,
		ExpectedEpoch:   run.Epoch,
		StepNo:          &stepNo,
		UsageTotal:      &run.UsageTotal,
		ConsumeEventIDs: consumeIDs,
		Messages:        msgs,
	})
	if err != nil {
		return run, nextThinking, err
	}
	return commitRes.Run, nextThinking, nil
}

func (r *Runtime) buildResumedStepBlocks(
	ctx context.Context,
	run store.Run,
	wait store.RunTaskWait,
	buildWaitResult func(act store.Action, alreadyAccepted bool, prev model.ContentBlock) Result,
) ([]model.ContentBlock, error) {
	allActions, err := r.store.ListActionsByRun(ctx, run.ID)
	if err != nil {
		return nil, fmt.Errorf("list actions for suspended run %s: %w", run.ID, err)
	}
	var stepActions []store.Action
	for _, act := range allActions {
		if act.StepNo == wait.StepNo {
			stepActions = append(stepActions, act)
		}
	}
	if len(stepActions) == 0 {
		return nil, fmt.Errorf("%w: no actions found for suspended step %d of run %s", store.ErrNotFound, wait.StepNo, run.ID)
	}
	slices.SortFunc(stepActions, func(a, b store.Action) int {
		return cmp.Compare(a.ActionIndex, b.ActionIndex)
	})

	blocks := make([]model.ContentBlock, 0, len(stepActions))
	for _, act := range stepActions {
		if act.ID == wait.ActionID {
			if act.State == store.ActionStateRunning {
				res := buildWaitResult(act, false, model.ContentBlock{})
				blk, err := r.executor.acceptActionResult(ctx, run, act, res)
				if err != nil {
					return nil, err
				}
				blocks = append(blocks, blk)
				continue
			}
			prev := rebuildOrFallbackToolResult(act, r.executor.blobsDir)
			res := buildWaitResult(act, true, prev)
			blocks = append(blocks, res.ToContentBlock(act.ToolUseID, act.ToolName))
			continue
		}
		blocks = append(blocks, rebuildOrFallbackToolResult(act, r.executor.blobsDir))
	}
	return blocks, nil
}

func buildStepAndSteerMessages(stepNo int, toolResultBlocks []model.ContentBlock, toolResultMeta json.RawMessage, steers []SteerInput) ([]store.StoredMessage, []string) {
	msgs := make([]store.StoredMessage, 0, 1+len(steers))
	msgs = append(msgs, store.StoredMessage{
		StepNo:   stepNo,
		Role:     model.RoleToolResult,
		Content:  toolResultBlocks,
		Metadata: toolResultMeta,
	})
	var consumeIDs []string
	for _, s := range steers {
		if s.EventID != "" {
			consumeIDs = append(consumeIDs, s.EventID)
		}
		if blocks := steerContentBlocks(s); len(blocks) > 0 {
			msgs = append(msgs, store.StoredMessage{
				StepNo:  stepNo + 1,
				Role:    model.RoleUser,
				Content: blocks,
			})
		}
	}
	return msgs, consumeIDs
}

func mergeSteerThinking(current model.ThinkingLevel, steers []SteerInput) model.ThinkingLevel {
	out := current
	for _, s := range steers {
		if s.ThinkingLevel != "" && s.ThinkingLevel.IsValid() {
			out = s.ThinkingLevel
		}
	}
	return out
}

func decodeTaskCompletionPayload(fallbackTaskID string, inboxEv store.InboxEvent) TaskCompletionEvent {
	var ev TaskCompletionEvent
	if trimmed := bytes.TrimSpace(inboxEv.Payload); len(trimmed) > 0 {
		_ = json.Unmarshal(trimmed, &ev)
	}
	if strings.TrimSpace(ev.TaskID) == "" {
		ev.TaskID = fallbackTaskID
	}
	if strings.TrimSpace(ev.SessionID) == "" {
		ev.SessionID = inboxEv.SessionID
	}
	if strings.TrimSpace(ev.RunID) == "" {
		ev.RunID = inboxEv.RunID
	}
	if strings.TrimSpace(ev.Status) == "" {
		ev.Status = "exited"
	}
	return ev
}

func buildTaskCompletionResult(ev TaskCompletionEvent, inboxEv store.InboxEvent, initial Result, combineInitial bool) Result {
	meta := map[string]string{
		"source":      MessageSourceTaskCompleted,
		"event_type":  InboxEventTypeTaskCompleted,
		"task_id":     ev.TaskID,
		"task_status": ev.Status,
		"waiting":     "false",
	}
	if inboxEv.ID != "" {
		meta["event_id"] = inboxEv.ID
	}
	if ev.ExitCode != nil {
		meta["exit_code"] = strconv.Itoa(*ev.ExitCode)
	}
	if ev.DurationMs > 0 {
		meta["duration_ms"] = strconv.FormatInt(ev.DurationMs, 10)
	}
	if ev.OutputBytes > 0 {
		meta["output_bytes"] = strconv.FormatInt(ev.OutputBytes, 10)
	}
	if ev.Error != "" {
		meta["error"] = ev.Error
	}

	var b strings.Builder
	if combineInitial && strings.TrimSpace(initial.Output) != "" {
		b.WriteString(strings.TrimRight(initial.Output, "\n"))
		b.WriteString("\n---\n")
	}
	b.WriteString("source: " + MessageSourceTaskCompleted + "\n")
	b.WriteString("event_type: " + InboxEventTypeTaskCompleted + "\n")
	fmt.Fprintf(&b, "task_id: %s\n", ev.TaskID)
	fmt.Fprintf(&b, "status: %s", ev.Status)
	if ev.ExitCode != nil {
		fmt.Fprintf(&b, "\nexit_code: %d", *ev.ExitCode)
	}
	if ev.DurationMs > 0 {
		fmt.Fprintf(&b, "\nduration_ms: %d", ev.DurationMs)
	}
	if ev.OutputBytes > 0 {
		fmt.Fprintf(&b, "\noutput_bytes: %d", ev.OutputBytes)
	}
	if ev.Command != "" {
		fmt.Fprintf(&b, "\ncommand: %s", ev.Command)
	}
	if ev.FinishedAt != nil && !ev.FinishedAt.IsZero() {
		fmt.Fprintf(&b, "\nfinished_at: %s", ev.FinishedAt.UTC().Format(time.RFC3339))
	}
	if ev.Error != "" {
		fmt.Fprintf(&b, "\nerror: %s", ev.Error)
	}
	if strings.TrimSpace(ev.Summary) != "" {
		fmt.Fprintf(&b, "\nsummary: %s", strings.TrimSpace(ev.Summary))
	}
	return Result{
		Output:   b.String(),
		IsError:  false,
		Media:    initial.Media.Clone(),
		Metadata: meta,
	}
}

func buildWaitInterruptedResult(taskID string, initial Result, combineInitial bool) Result {
	meta := map[string]string{
		"source":  MessageSourceWaitInterrupted,
		"task_id": taskID,
		"waiting": "false",
	}
	var b strings.Builder
	if combineInitial && strings.TrimSpace(initial.Output) != "" {
		b.WriteString(strings.TrimRight(initial.Output, "\n"))
		b.WriteString("\n---\n")
	}
	b.WriteString("source: " + MessageSourceWaitInterrupted + "\n")
	fmt.Fprintf(&b, "task_id: %s\n", taskID)
	b.WriteString("status: interrupted\n")
	b.WriteString("waiting: false\n")
	b.WriteString("reason: wait interrupted by user steer; background task may still be running")
	return Result{
		Output:   b.String(),
		IsError:  false,
		Media:    initial.Media.Clone(),
		Metadata: meta,
	}
}

func taskCompletedMessageMetadata(ev TaskCompletionEvent, inboxEv store.InboxEvent) json.RawMessage {
	payload := map[string]any{
		"source":      MessageSourceTaskCompleted,
		"event_type":  InboxEventTypeTaskCompleted,
		"task_id":     ev.TaskID,
		"task_status": ev.Status,
	}
	if inboxEv.ID != "" {
		payload["event_id"] = inboxEv.ID
	}
	if inboxEv.IdempotencyKey != "" {
		payload["idempotency_key"] = inboxEv.IdempotencyKey
	}
	if ev.ExitCode != nil {
		payload["exit_code"] = *ev.ExitCode
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil
	}
	return raw
}

func waitInterruptedMessageMetadata(taskID string) json.RawMessage {
	raw, err := json.Marshal(map[string]string{
		"source":  MessageSourceWaitInterrupted,
		"task_id": taskID,
	})
	if err != nil {
		return nil
	}
	return raw
}
