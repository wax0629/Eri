package core

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
)

const orphanCrashErrMsg = "run interrupted by unexpected process termination before completion"

// UnknownActionDecision represents the user's manual verification decision for an UNKNOWN action.
type UnknownActionDecision = store.UnknownActionDecision

const (
	// UnknownActionDecisionAccepted confirms an interrupted side-effect action succeeded or is acceptable (UNKNOWN -> ACCEPTED).
	UnknownActionDecisionAccepted = store.UnknownActionDecisionAccepted
	// UnknownActionDecisionDiscarded rejects and skips an interrupted side-effect action (UNKNOWN -> BLOCKED).
	UnknownActionDecisionDiscarded = store.UnknownActionDecisionDiscarded
)

// ResolveUnknownActionParams configures a manual verification decision for an ActionStateUnknown action.
type ResolveUnknownActionParams = store.ResolveUnknownActionParams

// ResolveUnknownAction persists an explicit user decision ("accepted" -> ACCEPTED or
// "discarded" -> BLOCKED) for a single ActionStateUnknown action and publishes
// EventActionUpdated via EventBus. Non-UNKNOWN actions fail with store.ErrInvalidTransition.
func (r *Runtime) ResolveUnknownAction(ctx context.Context, params ResolveUnknownActionParams) (store.Action, error) {
	if err := r.beginOp(); err != nil {
		return store.Action{}, err
	}
	defer r.opWG.Done()

	if ctx == nil {
		ctx = context.Background()
	}
	updated, err := r.store.ResolveUnknownAction(ctx, params)
	if err != nil {
		return store.Action{}, err
	}
	if r.executor != nil {
		r.executor.publishActionUpdated(updated)
	}
	return updated, nil
}

type recoveredStep struct {
	stepNo    int
	actions   []store.Action
	unmatched []unpairedToolUse
}

type recoveredRun struct {
	run             store.Run
	steps           []recoveredStep
	stepCommitted   bool
	pendingSteers   []SteerInput
	desiredThinking model.ThinkingLevel
}

type resumableRunTask struct {
	rec       recoveredRun
	runCtx    context.Context
	runCancel context.CancelFunc
	slot      *activeSessionSlot
}

type orphanRecoveryPlan struct {
	resumable      bool
	needsExecution bool
	steps          []recoveredStep
}

// recoverOrphanActiveRuns runs after acquiring exclusive scheduler ownership and before
// starting workers. User-aborted and terminal Runs are never touched.
//
// For each left-over active Run:
//   - queued Runs transition to failed (never leased before crash).
//   - running Runs are leased and inspected per action under #5 M2 & §3.2 #2:
//   - If any action is side_effect=true and running (or already UNKNOWN), or no
//     unpaired tool step with persisted actions exists, no tools are re-executed:
//     side-effect running actions become UNKNOWN, ACCEPTED/BLOCKED results are reused,
//     pending/read-only running actions become BLOCKED, paired tool_results are written,
//     and the Run transitions to failed awaiting manual verification.
//   - Otherwise (only ACCEPTED, BLOCKED, pending, and read-only running actions),
//     the Run is scheduled for seamless per-action recovery and continuation. If all
//     actions in the unpaired step are already terminal (ACCEPTED/BLOCKED), the paired
//     tool_result message is committed synchronously before Start returns.
func (r *Runtime) recoverOrphanActiveRuns(ctx context.Context) ([]recoveredRun, error) {
	var (
		orphans []store.Run
		err     error
	)
	if r.schedulerSessionID != "" {
		orphans, err = r.store.ListActiveRunsBySession(ctx, r.schedulerSessionID)
	} else {
		orphans, err = r.store.ListActiveRuns(ctx)
	}
	if err != nil {
		return nil, fmt.Errorf("list orphan active runs: %w", err)
	}

	var resumable []recoveredRun
	for _, run := range orphans {
		if run.Status == store.RunStatusQueued {
			if _, err := r.transitionRunAndPublish(ctx, store.TransitionRunParams{
				RunID:         run.ID,
				ExpectedEpoch: run.Epoch,
				ToStatus:      store.RunStatusFailed,
				StopReason:    model.StopReasonError,
				ErrorMessage:  orphanCrashErrMsg,
			}); err != nil {
				if isIgnorableRecoveryErr(err) {
					continue
				}
				return nil, fmt.Errorf("finalize orphan queued run %s: %w", run.ID, err)
			}
			continue
		}

		leased, err := r.store.AcquireRunLease(ctx, run.ID, run.Epoch)
		if err != nil {
			if isIgnorableRecoveryErr(err) {
				continue
			}
			return nil, fmt.Errorf("take over orphan run %s: %w", run.ID, err)
		}

		plan, err := r.planOrphanRunRecovery(ctx, leased)
		if err != nil {
			return nil, fmt.Errorf("inspect orphan run %s: %w", leased.ID, err)
		}
		if !plan.resumable {
			if _, err := r.reconcileAndFinalizeRun(ctx, leased, false, store.RunStatusFailed, model.StopReasonError, orphanCrashErrMsg); err != nil {
				if isIgnorableRecoveryErr(err) {
					continue
				}
				return nil, fmt.Errorf("finalize orphan run %s: %w", leased.ID, err)
			}
			continue
		}

		pendingSteers, err := r.loadPendingSteersForRun(ctx, leased.SessionID, leased.ID)
		if err != nil {
			return nil, fmt.Errorf("load pending steers for orphan run %s: %w", leased.ID, err)
		}
		desiredThinking, err := r.loadDesiredThinkingForRun(ctx, leased.SessionID, leased.ID)
		if err != nil {
			return nil, fmt.Errorf("load claimed events for orphan run %s: %w", leased.ID, err)
		}

		if !plan.needsExecution {
			committed, err := r.commitTerminalRecoveredSteps(ctx, leased, plan.steps)
			if err != nil {
				if isIgnorableRecoveryErr(err) {
					continue
				}
				return nil, fmt.Errorf("commit recovered tool results for run %s: %w", leased.ID, err)
			}
			resumable = append(resumable, recoveredRun{
				run:             committed,
				stepCommitted:   true,
				pendingSteers:   pendingSteers,
				desiredThinking: desiredThinking,
			})
			continue
		}

		resumable = append(resumable, recoveredRun{
			run:             leased,
			steps:           plan.steps,
			stepCommitted:   false,
			pendingSteers:   pendingSteers,
			desiredThinking: desiredThinking,
		})
	}
	return resumable, nil
}

func isIgnorableRecoveryErr(err error) bool {
	return errors.Is(err, store.ErrNotFound) ||
		errors.Is(err, store.ErrInvalidTransition) ||
		errors.Is(err, store.ErrStaleEpoch)
}

func (r *Runtime) planOrphanRunRecovery(ctx context.Context, run store.Run) (orphanRecoveryPlan, error) {
	msgs, err := r.store.ListMessages(ctx, run.SessionID)
	if err != nil {
		return orphanRecoveryPlan{}, fmt.Errorf("list session messages for run %s: %w", run.ID, err)
	}
	actions, err := r.store.ListActionsByRun(ctx, run.ID)
	if err != nil {
		return orphanRecoveryPlan{}, fmt.Errorf("list actions for run %s: %w", run.ID, err)
	}

	// Invariant #5 §3.2 #2: any side-effect running or UNKNOWN action forbids auto-resume.
	for _, act := range actions {
		if act.State == store.ActionStateUnknown || (act.SideEffect && act.State == store.ActionStateRunning) {
			return orphanRecoveryPlan{resumable: false}, nil
		}
	}

	unpairedByKey, unpairedOrder := findUnpairedToolUses(run.ID, msgs)
	if len(unpairedOrder) == 0 {
		return orphanRecoveryPlan{resumable: false}, nil
	}

	stepActions := make(map[int][]store.Action)
	matchedUnpaired := make(map[runToolUseKey]struct{})
	needsExecution := false

	for _, act := range actions {
		key := runToolUseKey{stepNo: act.StepNo, toolUseID: act.ToolUseID}
		if _, inUnpaired := unpairedByKey[key]; !inUnpaired {
			if act.State == store.ActionStatePending || act.State == store.ActionStateRunning {
				// Defensive fallback: unfinished action outside an unpaired step fails safely.
				return orphanRecoveryPlan{resumable: false}, nil
			}
			continue
		}
		stepActions[act.StepNo] = append(stepActions[act.StepNo], act)
		matchedUnpaired[key] = struct{}{}
		if act.State == store.ActionStatePending || act.State == store.ActionStateRunning {
			needsExecution = true
		}
	}
	if len(matchedUnpaired) == 0 {
		return orphanRecoveryPlan{resumable: false}, nil
	}

	stepUnmatched := make(map[int][]unpairedToolUse)
	for _, u := range unpairedOrder {
		if _, ok := matchedUnpaired[runToolUseKey{stepNo: u.stepNo, toolUseID: u.toolUseID}]; ok {
			continue
		}
		stepUnmatched[u.stepNo] = append(stepUnmatched[u.stepNo], u)
	}

	stepSet := make(map[int]struct{}, len(stepActions)+len(stepUnmatched))
	for stepNo := range stepActions {
		stepSet[stepNo] = struct{}{}
	}
	for stepNo := range stepUnmatched {
		stepSet[stepNo] = struct{}{}
	}
	stepNos := make([]int, 0, len(stepSet))
	for stepNo := range stepSet {
		stepNos = append(stepNos, stepNo)
	}
	slices.Sort(stepNos)

	steps := make([]recoveredStep, 0, len(stepNos))
	for _, stepNo := range stepNos {
		acts := slices.Clone(stepActions[stepNo])
		slices.SortFunc(acts, func(a, b store.Action) int {
			return cmp.Compare(a.ActionIndex, b.ActionIndex)
		})
		steps = append(steps, recoveredStep{
			stepNo:    stepNo,
			actions:   acts,
			unmatched: stepUnmatched[stepNo],
		})
	}
	return orphanRecoveryPlan{
		resumable:      true,
		needsExecution: needsExecution,
		steps:          steps,
	}, nil
}

func findUnpairedToolUses(runID string, msgs []store.StoredMessage) (map[runToolUseKey]unpairedToolUse, []unpairedToolUse) {
	pairedToolUses := make(map[runToolUseKey]struct{})
	for _, m := range msgs {
		if m.RunID != runID {
			continue
		}
		for _, blk := range m.Content {
			if blk.Type == model.BlockTypeToolResult && blk.ToolUseID != "" {
				pairedToolUses[runToolUseKey{stepNo: m.StepNo, toolUseID: blk.ToolUseID}] = struct{}{}
			}
		}
	}

	unpairedByKey := make(map[runToolUseKey]unpairedToolUse)
	var unpairedOrder []unpairedToolUse
	for _, m := range msgs {
		if m.RunID != runID || m.Role != model.RoleAssistant {
			continue
		}
		for _, blk := range m.Content {
			if blk.Type != model.BlockTypeToolUse || blk.ToolUseID == "" {
				continue
			}
			key := runToolUseKey{stepNo: m.StepNo, toolUseID: blk.ToolUseID}
			if _, ok := pairedToolUses[key]; ok {
				continue
			}
			if _, seen := unpairedByKey[key]; seen {
				continue
			}
			u := unpairedToolUse{stepNo: m.StepNo, toolUseID: blk.ToolUseID, toolName: blk.ToolName}
			unpairedByKey[key] = u
			unpairedOrder = append(unpairedOrder, u)
		}
	}
	return unpairedByKey, unpairedOrder
}

func (r *Runtime) commitTerminalRecoveredSteps(ctx context.Context, run store.Run, steps []recoveredStep) (store.Run, error) {
	toolResultMsgs := make([]store.StoredMessage, 0, len(steps))
	finalStep := run.CurrentStep
	for _, step := range steps {
		blocks := make([]model.ContentBlock, 0, len(step.actions)+len(step.unmatched))
		for _, act := range step.actions {
			blocks = append(blocks, rebuildOrFallbackToolResult(act, r.executor.blobsDir))
		}
		for _, u := range step.unmatched {
			blocks = append(blocks, model.ContentBlock{
				Type:       model.BlockTypeToolResult,
				ToolUseID:  u.toolUseID,
				ToolName:   u.toolName,
				ToolOutput: interruptedActionReason("before completion", false, false, orphanCrashErrMsg),
				IsError:    true,
			})
		}
		toolResultMsgs = append(toolResultMsgs, store.StoredMessage{
			StepNo:  step.stepNo,
			Role:    model.RoleToolResult,
			Content: blocks,
		})
		if step.stepNo > finalStep {
			finalStep = step.stepNo
		}
	}

	var stepPtr *int
	if finalStep > run.CurrentStep {
		stepPtr = &finalStep
	}
	res, err := r.commitRunStepAndPublish(ctx, store.CommitRunStepParams{
		RunID:         run.ID,
		ExpectedEpoch: run.Epoch,
		StepNo:        stepPtr,
		UsageTotal:    &run.UsageTotal,
		Messages:      toolResultMsgs,
	})
	if err != nil {
		return run, err
	}
	return res.Run, nil
}

// enqueueRecoveredRuns registers activeSessionSlots for all resumable orphan Runs before
// Start returns so AbortRun, AbortSession, Steer, and Shutdown immediately observe them,
// then returns a closed buffered channel drained by scheduler workers.
func (r *Runtime) enqueueRecoveredRuns(resumable []recoveredRun) <-chan resumableRunTask {
	if len(resumable) == 0 {
		return nil
	}
	ch := make(chan resumableRunTask, len(resumable))
	for _, rec := range resumable {
		runCtx, baseCancel := context.WithCancel(r.workerRunCtx)
		runCancel := func() {
			baseCancel()
			r.signalWakeup()
		}
		slot := &activeSessionSlot{
			sessionID:  rec.run.SessionID,
			runID:      rec.run.ID,
			runCancel:  runCancel,
			steerQueue: slices.Clone(rec.pendingSteers),
			releasedCh: make(chan struct{}),
		}
		r.registerActiveSlot(slot)
		ch <- resumableRunTask{
			rec:       rec,
			runCtx:    runCtx,
			runCancel: runCancel,
			slot:      slot,
		}
	}
	close(ch)
	return ch
}

func nextRecoveredRun(ch *<-chan resumableRunTask) (resumableRunTask, bool) {
	if ch == nil || *ch == nil {
		return resumableRunTask{}, false
	}
	task, ok := <-*ch
	if !ok {
		*ch = nil
		return resumableRunTask{}, false
	}
	return task, true
}

func (r *Runtime) drainRecoveredRuns(resumeCh <-chan resumableRunTask) {
	if resumeCh == nil {
		return
	}
	for task := range resumeCh {
		task.slot.abort()
		r.executeRecoveredRun(task)
	}
}

func (r *Runtime) executeRecoveredRun(task resumableRunTask) {
	run := task.rec.run
	sessionID := run.SessionID

	keepSlot := false
	defer func() {
		if !keepSlot {
			task.runCancel()
			r.unregisterActiveSlot(sessionID, task.slot)
		}
		r.signalWakeup()
	}()

	r.signalWakeup()

	if r.IsClosed() {
		task.slot.abort()
	}
	if err := task.runCtx.Err(); err != nil {
		if persistErr := r.finalizeStrandedRun(task.runCtx, run, err); persistErr != nil {
			r.recordDrainError(run.ID, persistErr)
		}
		return
	}

	r.publishRunEvent(EventRunStarted, run)

	if !task.rec.stepCommitted {
		var err error
		run, err = r.recoverUnpairedSteps(task.runCtx, run, task.rec.steps)
		if err != nil {
			if persistErr := r.finalizeStrandedRun(task.runCtx, run, err); persistErr != nil {
				r.recordDrainError(run.ID, persistErr)
			}
			return
		}
	}

	var suspendedWait *suspendedRunState
	execOpts := RunExecOptions{
		DesiredThinking:  task.rec.desiredThinking,
		DrainSteers:      task.slot.drainSteers,
		TryBeginFinalize: task.slot.tryBeginFinalize,
		onSuspend: func(sRun store.Run, sWait store.RunTaskWait, sThinking model.ThinkingLevel) {
			suspendedWait = &suspendedRunState{
				run:             sRun,
				wait:            sWait,
				runCtx:          task.runCtx,
				runCancel:       task.runCancel,
				desiredThinking: sThinking,
			}
		},
	}
	if _, err := r.executeRun(task.runCtx, run, execOpts); err != nil {
		if persistErr := r.finalizeStrandedRun(task.runCtx, run, err); persistErr != nil {
			r.recordDrainError(run.ID, persistErr)
		}
		return
	}
	if suspendedWait != nil {
		if task.slot.enterWaiting(suspendedWait) {
			keepSlot = true
			return
		}
		if persistErr := r.finalizeStrandedRun(task.runCtx, suspendedWait.run, cmp.Or(task.runCtx.Err(), context.Canceled)); persistErr != nil {
			r.recordDrainError(suspendedWait.run.ID, persistErr)
		}
	}
}

func (r *Runtime) recoverUnpairedSteps(ctx context.Context, run store.Run, steps []recoveredStep) (store.Run, error) {
	toolResultMsgs := make([]store.StoredMessage, 0, len(steps))
	finalStep := run.CurrentStep

	for _, step := range steps {
		blocks, err := r.recoverOneStepActions(ctx, run, step)
		if err != nil {
			return run, err
		}
		toolResultMsgs = append(toolResultMsgs, store.StoredMessage{
			StepNo:  step.stepNo,
			Role:    model.RoleToolResult,
			Content: blocks,
		})
		if step.stepNo > finalStep {
			finalStep = step.stepNo
		}
	}

	var stepPtr *int
	if finalStep > run.CurrentStep {
		stepPtr = &finalStep
	}
	res, err := r.commitRunStepAndPublish(ctx, store.CommitRunStepParams{
		RunID:         run.ID,
		ExpectedEpoch: run.Epoch,
		StepNo:        stepPtr,
		UsageTotal:    &run.UsageTotal,
		Messages:      toolResultMsgs,
	})
	if err != nil {
		return run, err
	}
	return res.Run, nil
}

func (r *Runtime) recoverOneStepActions(ctx context.Context, run store.Run, step recoveredStep) ([]model.ContentBlock, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	results := make([]model.ContentBlock, len(step.actions))
	planned := make([]plannedAction, 0, len(step.actions))
	anySideEffect := false

	for slot, act := range step.actions {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		switch act.State {
		case store.ActionStateAccepted, store.ActionStateBlocked:
			results[slot] = rebuildOrFallbackToolResult(act, r.executor.blobsDir)
		case store.ActionStatePending, store.ActionStateRunning:
			// Defense-in-depth for Invariant #5 §3.2 #2: never auto-rerun a side-effect running action.
			if act.State == store.ActionStateRunning && act.SideEffect {
				return nil, fmt.Errorf("%w: refusing to auto-rerun side-effect running action %s", store.ErrInvalidTransition, act.ID)
			}
			item, blockReason, evalErr := r.executor.evaluateAction(ctx, run, slot, act)
			if evalErr != nil {
				return nil, evalErr
			}
			if blockReason != "" {
				blk, err := r.executor.blockAction(ctx, run, act, blockReason)
				if err != nil {
					return nil, err
				}
				results[slot] = blk
				continue
			}
			if item.sideEffect {
				anySideEffect = true
			}
			planned = append(planned, item)
		default:
			return nil, fmt.Errorf("%w: unexpected action %s state %q during recovery", store.ErrInvalidTransition, act.ID, act.State)
		}
	}

	if len(planned) > 0 {
		if !anySideEffect && len(planned) > 1 {
			if err := r.executor.executeConcurrentActions(ctx, run, planned, results, nil, waitExecDisallowRecovery); err != nil {
				return nil, err
			}
		} else {
			for _, item := range planned {
				blk, _, err := r.executor.executeOneAction(ctx, run, item, waitExecDisallowRecovery)
				if err != nil {
					return nil, err
				}
				results[item.slot] = blk
			}
		}
	}

	for _, u := range step.unmatched {
		results = append(results, model.ContentBlock{
			Type:       model.BlockTypeToolResult,
			ToolUseID:  u.toolUseID,
			ToolName:   u.toolName,
			ToolOutput: interruptedActionReason("before completion", false, false, orphanCrashErrMsg),
			IsError:    true,
		})
	}
	return results, nil
}

func rebuildOrFallbackToolResult(act store.Action, blobsDir string) model.ContentBlock {
	blk, err := RebuildToolResultBlock(act, blobsDir)
	if err != nil {
		fallback := cmp.Or(act.ErrorMessage, act.ResultSummary, "action result unavailable after recovery")
		return model.ContentBlock{
			Type:       model.BlockTypeToolResult,
			ToolUseID:  act.ToolUseID,
			ToolName:   act.ToolName,
			ToolOutput: fallback,
			IsError:    true,
		}
	}
	return blk
}

func (r *Runtime) loadPendingSteersForRun(ctx context.Context, sessionID, runID string) ([]SteerInput, error) {
	pending, err := r.store.ListPendingEvents(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	var steers []SteerInput
	for _, ev := range pending {
		if ev.RunID == runID && ev.Type == InboxEventTypeSteer {
			steers = append(steers, inboxEventToSteerInput(ev))
		}
	}
	return steers, nil
}

func (r *Runtime) loadDesiredThinkingForRun(ctx context.Context, sessionID, runID string) (model.ThinkingLevel, error) {
	claimed, err := r.store.ListClaimedEventsByRun(ctx, sessionID, runID)
	if err != nil {
		return "", err
	}
	return extractBatchDesiredThinking(claimed), nil
}

// inboxEventToSteerInput decodes a persisted steer event back into a SteerInput for
// activeSessionSlot.steerQueue so watchSteerCommit observes len(steerQueue) == PendingSteerCount.
func inboxEventToSteerInput(ev store.InboxEvent) SteerInput {
	in := SteerInput{EventID: ev.ID}
	trimmed := bytes.TrimSpace(ev.Payload)
	var p inboxUserPayload
	if len(trimmed) > 0 && json.Unmarshal(trimmed, &p) == nil {
		if p.ThinkingLevel != "" && p.ThinkingLevel.IsValid() {
			in.ThinkingLevel = p.ThinkingLevel
		}
		if len(p.Blocks) > 0 {
			blocks := make([]model.ContentBlock, len(p.Blocks))
			for i, blk := range p.Blocks {
				if blk.Type.IsValid() {
					blocks[i] = blk.Clone()
				} else {
					blocks[i] = model.ContentBlock{
						Type: model.BlockTypeText,
						Text: fmt.Sprintf("[unsupported_block:%s]", blk.Type),
					}
				}
			}
			in.Blocks = blocks
			return in
		}
		if p.Text != "" {
			in.Text = p.Text
			return in
		}
	}
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("{}")) || bytes.Equal(trimmed, []byte("null")) {
		in.Text = fmt.Sprintf("[empty:%s]", InboxEventTypeSteer)
		return in
	}
	in.Text = string(trimmed)
	return in
}
