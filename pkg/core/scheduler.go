package core

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
)

// InboxEventTypeUserMessage is the canonical event_inbox type for user-submitted messages.
const InboxEventTypeUserMessage = "user_message"

// SubmitEventRequest describes an idempotent event submitted to event_inbox.
type SubmitEventRequest struct {
	IdempotencyKey string          `json:"idempotency_key"`
	SessionID      string          `json:"session_id"`
	Type           string          `json:"type"`
	Payload        json.RawMessage `json:"payload,omitempty"`
}

// SendUserMessageRequest describes a user message submitted through event_inbox.
// When Blocks is non-empty it takes precedence over Text.
type SendUserMessageRequest struct {
	IdempotencyKey string               `json:"idempotency_key"`
	SessionID      string               `json:"session_id"`
	Text           string               `json:"text,omitempty"`
	Blocks         []model.ContentBlock `json:"blocks,omitempty"`
	ThinkingLevel  model.ThinkingLevel  `json:"thinking_level,omitempty"`
}

type inboxUserPayload struct {
	Text          string               `json:"text,omitempty"`
	Blocks        []model.ContentBlock `json:"blocks,omitempty"`
	ThinkingLevel model.ThinkingLevel  `json:"thinking_level,omitempty"`
}

type slotPhase uint8

const (
	slotPhaseActive slotPhase = iota
	slotPhaseCompleting
	slotPhaseAborting
	slotPhaseCommitted
)

type activeSessionSlot struct {
	sessionID  string
	runID      string
	runCancel  context.CancelFunc
	releasedCh chan struct{}

	mu         sync.Mutex
	phase      slotPhase
	steerQueue []SteerInput
}

type sessionLifecycleEventData struct {
	Action          string              `json:"action"`
	SessionID       string              `json:"session_id"`
	ProjectID       string              `json:"project_id"`
	ParentSessionID string              `json:"parent_session_id"`
	ForkedUpToSeq   int64               `json:"forked_up_to_seq"`
	Title           string              `json:"title"`
	ActiveModel     string              `json:"active_model"`
	ThinkingLevel   model.ThinkingLevel `json:"thinking_level"`
	Paused          bool                `json:"paused"`
	ArchivedAt      *time.Time          `json:"archived_at"`
	Version         int64               `json:"version"`
	UpdatedAt       time.Time           `json:"updated_at"`
}

// Start idempotently starts the bounded event_inbox worker pool after ensuring
// exclusive single-scheduler ownership of <HomeDir>/runtime.lock (unless an active
// lock was pre-injected via WithSchedulerLock). Calling Start after Close or
// Shutdown returns ErrRuntimeClosed.
func (r *Runtime) Start(ctx context.Context) error {
	if r == nil || r.store == nil {
		return ErrRuntimeClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}

	r.closeMu.Lock()
	defer r.closeMu.Unlock()

	if r.closed.Load() {
		return ErrRuntimeClosed
	}
	if r.schedStarted {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	var (
		acquiredOwnedLock *SchedulerLock
		acquiredExtBorrow bool
	)
	if r.extSchedLock != nil {
		if err := r.extSchedLock.borrow(); err != nil {
			return err
		}
		acquiredExtBorrow = true
	} else {
		lock, err := AcquireSchedulerLock(r.homeDir)
		if err != nil {
			return err
		}
		acquiredOwnedLock = lock
	}

	if err := r.recoverOrphanActiveRuns(ctx); err != nil {
		if acquiredOwnedLock != nil {
			_ = acquiredOwnedLock.Release()
		}
		if acquiredExtBorrow {
			r.extSchedLock.releaseBorrow()
		}
		return err
	}

	r.ownedSchedLock = acquiredOwnedLock
	r.borrowedExtLock = acquiredExtBorrow

	r.workerRunCtx = context.WithoutCancel(ctx)
	r.intakeCtx, r.stopIntake = context.WithCancel(r.workerRunCtx)
	r.schedStarted = true

	for range r.workerCount {
		r.workerWG.Add(1)
		go r.workerLoop()
	}
	return nil
}

// SubmitInboxEvent idempotently persists req into event_inbox. On a newly inserted
// event it emits EventInboxUpdated and wakes the worker pool; duplicate
// IdempotencyKey values within the same session return (existing, false, nil)
// without emitting duplicate events or wakeups, and cross-session reuse returns
// store.ErrConflict.
func (r *Runtime) SubmitInboxEvent(ctx context.Context, req SubmitEventRequest) (store.InboxEvent, bool, error) {
	if err := r.beginOp(); err != nil {
		return store.InboxEvent{}, false, err
	}
	defer r.opWG.Done()

	if ctx == nil {
		ctx = context.Background()
	}
	req.IdempotencyKey = strings.TrimSpace(req.IdempotencyKey)
	req.SessionID = strings.TrimSpace(req.SessionID)
	req.Type = strings.TrimSpace(req.Type)
	if req.IdempotencyKey == "" || req.SessionID == "" || req.Type == "" {
		return store.InboxEvent{}, false, fmt.Errorf("%w: idempotency_key, session_id, and type are required", store.ErrInvalidInput)
	}
	if err := validateInboxEventPayload(req.Type, req.Payload); err != nil {
		return store.InboxEvent{}, false, err
	}

	ev, inserted, err := r.enqueueInboxEvent(ctx, store.InboxEvent{
		IdempotencyKey: req.IdempotencyKey,
		SessionID:      req.SessionID,
		Type:           req.Type,
		Payload:        req.Payload,
	})
	if err != nil {
		return store.InboxEvent{}, false, err
	}
	if inserted {
		r.signalWakeup()
	}
	return ev, inserted, nil
}

func (r *Runtime) enqueueInboxEvent(ctx context.Context, in store.InboxEvent) (store.InboxEvent, bool, error) {
	// Keep EnqueueEvent and pending notification inside inboxOrderMu.RLock so any worker that
	// claims this event will drain this read lock before emitting EventInboxUpdated(claimed).
	r.inboxOrderMu.RLock()
	ev, inserted, err := r.store.EnqueueEvent(ctx, in)
	if err == nil && inserted {
		r.publishJSON(EventInboxUpdated, ev.SessionID, ev.RunID, 0, InboxEventData{
			EventID:   ev.ID,
			SessionID: ev.SessionID,
			RunID:     ev.RunID,
			Status:    ev.Status,
		})
	}
	r.inboxOrderMu.RUnlock()
	return ev, inserted, err
}

// SendUserMessage encodes a user message payload and idempotently submits it as
// an InboxEventTypeUserMessage event via SubmitInboxEvent.
func (r *Runtime) SendUserMessage(ctx context.Context, req SendUserMessageRequest) (store.InboxEvent, bool, error) {
	if r == nil || r.store == nil || r.IsClosed() {
		return store.InboxEvent{}, false, ErrRuntimeClosed
	}

	raw, _, err := marshalUserPayload(req.Text, req.Blocks, req.ThinkingLevel, "user message")
	if err != nil {
		return store.InboxEvent{}, false, err
	}
	return r.SubmitInboxEvent(ctx, SubmitEventRequest{
		IdempotencyKey: req.IdempotencyKey,
		SessionID:      req.SessionID,
		Type:           InboxEventTypeUserMessage,
		Payload:        raw,
	})
}

// PauseSession marks sessionID as paused via optimistic locking and publishes
// EventSessionUpdated. Events submitted while paused remain queued in event_inbox
// without launching new Runs until ResumeSession is called.
func (r *Runtime) PauseSession(ctx context.Context, sessionID string) (store.Session, error) {
	return r.setSessionPaused(ctx, sessionID, true, "paused")
}

// ResumeSession clears the paused flag on sessionID via optimistic locking,
// publishes EventSessionUpdated, and wakes the worker pool to claim queued events.
func (r *Runtime) ResumeSession(ctx context.Context, sessionID string) (store.Session, error) {
	return r.setSessionPaused(ctx, sessionID, false, "resumed")
}

func (r *Runtime) setSessionPaused(ctx context.Context, sessionID string, paused bool, action string) (store.Session, error) {
	if err := r.beginOp(); err != nil {
		return store.Session{}, err
	}
	defer r.opWG.Done()

	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(sessionID) == "" {
		return store.Session{}, fmt.Errorf("%w: session_id is required", store.ErrInvalidInput)
	}

	sess, err := r.store.GetSession(ctx, sessionID)
	if err != nil {
		return store.Session{}, err
	}
	if sess.Paused == paused {
		if !paused {
			r.signalWakeup()
		}
		return sess, nil
	}

	if r.beforeSessionUpdate != nil {
		r.beforeSessionUpdate()
	}

	sess.Paused = paused
	updated, err := r.store.UpdateSession(ctx, sess)
	if err != nil {
		return store.Session{}, err
	}
	r.publishSessionLifecycleEvent(action, updated)
	if !paused {
		r.signalWakeup()
	}
	return updated, nil
}

func (r *Runtime) publishSessionLifecycleEvent(action string, sess store.Session) {
	var archivedAt *time.Time
	if sess.ArchivedAt != nil {
		t := sess.ArchivedAt.UTC()
		archivedAt = &t
	}
	r.publishJSON(EventSessionUpdated, sess.ID, "", 0, sessionLifecycleEventData{
		Action:          action,
		SessionID:       sess.ID,
		ProjectID:       sess.ProjectID,
		ParentSessionID: sess.ParentSessionID,
		ForkedUpToSeq:   sess.ForkedUpToSeq,
		Title:           sess.Title,
		ActiveModel:     sess.ActiveModel,
		ThinkingLevel:   sess.ThinkingLevel,
		Paused:          sess.Paused,
		ArchivedAt:      archivedAt,
		Version:         sess.Version,
		UpdatedAt:       sess.UpdatedAt.UTC(),
	})
}

func (r *Runtime) workerLoop() {
	defer r.workerWG.Done()

	if r.schedulerReady != nil {
		select {
		case <-r.schedulerReady:
		case <-r.intakeCtx.Done():
			return
		}
	}

	poll := r.pollInterval
	timer := time.NewTimer(poll)
	defer timer.Stop()

	for {
		if r.IsClosed() {
			return
		}

		claimedMore, err := r.claimAndExecuteOne()
		if r.IsClosed() || errors.Is(err, store.ErrClosed) {
			return
		}
		if claimedMore {
			continue
		}

		timer.Reset(poll)
		if r.onWorkerIdle != nil {
			r.onWorkerIdle()
		}
		select {
		case <-r.intakeCtx.Done():
			return
		case <-r.wakeupCh:
		case <-timer.C:
		}
	}
}

func (r *Runtime) claimAndExecuteOne() (bool, error) {
	if err := r.beginOp(); err != nil {
		return false, err
	}
	defer r.opWG.Done()

	if r.IsClosed() {
		return false, ErrRuntimeClosed
	}

	claimCtx, claimCancel := context.WithTimeout(r.intakeCtx, r.abortPersistTimeout())
	defer claimCancel()

	// Hold claimMu exclusively across ClaimNextRunnableSessionBatch + registerActiveSlot so
	// concurrent Steer calls see an atomic handoff: steers enqueued before claim join this
	// batch, and steers arriving after claim observe the newly registered active slot.
	r.claimMu.Lock()
	if r.IsClosed() {
		r.claimMu.Unlock()
		return false, ErrRuntimeClosed
	}
	claimed, err := r.store.ClaimNextRunnableSessionBatch(claimCtx, store.ClaimSessionBatchParams{
		SessionID:     r.schedulerSessionID,
		ToolProfile:   string(r.defaultToolProfile),
		CoalesceLimit: r.coalesceLimit,
		BuildMessage:  inboxEventToStoredMessage,
	})
	if err != nil {
		r.claimMu.Unlock()
		return false, err
	}
	if claimed == nil {
		r.claimMu.Unlock()
		return false, nil
	}
	if r.afterClaimBeforeSlot != nil {
		r.afterClaimBeforeSlot()
	}

	runCtx, runCancel := context.WithCancel(r.workerRunCtx)
	slot := &activeSessionSlot{
		sessionID:  claimed.Run.SessionID,
		runID:      claimed.Run.ID,
		runCancel:  runCancel,
		releasedCh: make(chan struct{}),
	}
	r.registerActiveSlot(slot)
	r.claimMu.Unlock()

	r.executeClaimedSessionBatch(runCtx, claimed, runCancel, slot)
	return true, nil
}

func (r *Runtime) executeClaimedSessionBatch(
	runCtx context.Context,
	claimed *store.ClaimedSessionBatch,
	runCancel context.CancelFunc,
	slot *activeSessionSlot,
) {
	run := claimed.Run
	sessionID := run.SessionID

	defer func() {
		runCancel()
		r.unregisterActiveSlot(sessionID, slot)
		r.signalWakeup()
	}()

	// Kick an idle peer worker so runnable events for other sessions start without waiting for PollInterval.
	r.signalWakeup()

	// Hold inboxOrderMu exclusively while emitting claimed notifications so any in-flight
	// SubmitInboxEvent that committed before our claim finishes emitting pending first.
	r.inboxOrderMu.Lock()
	for _, ev := range claimed.Events {
		r.publishJSON(EventInboxUpdated, sessionID, run.ID, 0, InboxEventData{
			EventID:   ev.ID,
			SessionID: sessionID,
			RunID:     run.ID,
			Status:    store.InboxEventStatusClaimed,
		})
	}
	r.inboxOrderMu.Unlock()
	for i := range claimed.Messages {
		r.publishMessageAppended(claimed.Messages[i])
	}
	r.publishRunEvent(EventRunStarted, run)

	execOpts := RunExecOptions{
		DesiredThinking:  extractBatchDesiredThinking(claimed.Events),
		DrainSteers:      slot.drainSteers,
		TryBeginFinalize: slot.tryBeginFinalize,
	}
	if _, err := r.executeRun(runCtx, run, execOpts); err != nil {
		if persistErr := r.finalizeStrandedRun(runCtx, run, err); persistErr != nil {
			r.recordDrainError(run.ID, persistErr)
		}
	}
}

func (r *Runtime) finalizeStrandedRun(runCtx context.Context, run store.Run, runErr error) error {
	if errors.Is(runErr, store.ErrStaleEpoch) ||
		errors.Is(runErr, store.ErrNotFound) {
		return nil
	}
	isAbort := runCtx.Err() != nil || isContextErr(runErr)
	toStatus := store.RunStatusFailed
	stopReason := model.StopReasonError
	errMsg := cmp.Or(errString(runErr), "run execution failed")
	if isAbort {
		toStatus = store.RunStatusAborted
		stopReason = model.StopReasonAborted
		errMsg = cmp.Or(errString(runCtx.Err()), errString(runErr), context.Canceled.Error())
	}

	const maxAttempts = 2
	var lastErr error
	for attempt := range maxAttempts {
		writeCtx, cancel := context.WithTimeout(context.Background(), r.abortPersistTimeout())
		current, err := r.store.GetRun(writeCtx, run.ID)
		if err == nil {
			if current.Status != store.RunStatusRunning || current.Epoch != run.Epoch {
				cancel()
				return nil
			}
			_, err = r.reconcileAndFinalizeRun(writeCtx, current, isAbort, toStatus, stopReason, errMsg)
		}
		cancel()
		if err == nil || errors.Is(err, store.ErrStaleEpoch) || errors.Is(err, store.ErrNotFound) {
			return nil
		}
		lastErr = err
		if errors.Is(err, store.ErrClosed) {
			break
		}
		if attempt+1 < maxAttempts {
			time.Sleep(20 * time.Millisecond)
		}
	}
	return lastErr
}

const orphanCrashErrMsg = "run interrupted by unexpected process termination before completion"

// recoverOrphanActiveRuns runs after acquiring exclusive scheduler ownership and before
// starting workers. It safely finalizes any left-over queued or running Runs from a prior
// crashed process, reconciling tool-step actions and pairing any unpaired tool_use blocks
// without replaying old Runs or re-executing unknown side-effect actions.
func (r *Runtime) recoverOrphanActiveRuns(ctx context.Context) error {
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
		return fmt.Errorf("list orphan active runs: %w", err)
	}
	for _, run := range orphans {
		if run.Status == store.RunStatusQueued {
			if _, err := r.transitionRunAndPublish(ctx, store.TransitionRunParams{
				RunID:         run.ID,
				ExpectedEpoch: run.Epoch,
				ToStatus:      store.RunStatusFailed,
				StopReason:    model.StopReasonError,
				ErrorMessage:  orphanCrashErrMsg,
			}); err != nil {
				if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidTransition) || errors.Is(err, store.ErrStaleEpoch) {
					continue
				}
				return fmt.Errorf("finalize orphan queued run %s: %w", run.ID, err)
			}
			continue
		}

		leased, err := r.store.AcquireRunLease(ctx, run.ID, run.Epoch)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidTransition) || errors.Is(err, store.ErrStaleEpoch) {
				continue
			}
			return fmt.Errorf("take over orphan run %s: %w", run.ID, err)
		}
		if _, err := r.reconcileAndFinalizeRun(ctx, leased, false, store.RunStatusFailed, model.StopReasonError, orphanCrashErrMsg); err != nil {
			if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidTransition) || errors.Is(err, store.ErrStaleEpoch) {
				continue
			}
			return fmt.Errorf("finalize orphan run %s: %w", leased.ID, err)
		}
	}
	return nil
}

type runToolUseKey struct {
	stepNo    int
	toolUseID string
}

type unpairedToolUse struct {
	stepNo    int
	toolUseID string
	toolName  string
}

// reconcileAndFinalizeRun reconciles unfinished step actions under the loop's action state
// contract (Pending/read-only Running -> BLOCKED, side-effect Running -> UNKNOWN, completed
// actions rebuilt via RebuildToolResultBlock), appends paired RoleToolResult messages for any
// unpaired tool_use blocks in run, discards pending steers, and transitions run to toStatus.
func (r *Runtime) reconcileAndFinalizeRun(
	ctx context.Context,
	run store.Run,
	isAbort bool,
	toStatus store.RunStatus,
	stopReason model.StopReason,
	errMsg string,
) (store.Run, error) {
	msgs, err := r.store.ListMessages(ctx, run.SessionID)
	if err != nil {
		return run, fmt.Errorf("list session messages for run %s: %w", run.ID, err)
	}
	actions, err := r.store.ListActionsByRun(ctx, run.ID)
	if err != nil {
		return run, fmt.Errorf("list actions for run %s: %w", run.ID, err)
	}

	pairedToolUses := make(map[runToolUseKey]struct{})
	for _, m := range msgs {
		if m.RunID != run.ID {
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
		if m.RunID != run.ID || m.Role != model.RoleAssistant {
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

	stepBlocks := make(map[int][]model.ContentBlock)
	matchedUnpaired := make(map[runToolUseKey]struct{})
	for _, act := range actions {
		key := runToolUseKey{stepNo: act.StepNo, toolUseID: act.ToolUseID}
		u, needsResult := unpairedByKey[key]
		needsTransition := act.State == store.ActionStatePending || act.State == store.ActionStateRunning
		if !needsResult && !needsTransition {
			continue
		}
		blk, err := r.reconcileOneAction(ctx, run, act, isAbort, errMsg)
		if err != nil {
			return run, fmt.Errorf("reconcile action %s: %w", act.ID, err)
		}
		if needsResult {
			stepNo := act.StepNo
			if stepNo <= 0 {
				stepNo = u.stepNo
			}
			stepBlocks[stepNo] = append(stepBlocks[stepNo], blk)
			matchedUnpaired[key] = struct{}{}
		}
	}

	// Ensure any unpaired tool_use lacking a matching actions row still gets a paired error tool_result.
	for _, u := range unpairedOrder {
		if _, ok := matchedUnpaired[runToolUseKey{stepNo: u.stepNo, toolUseID: u.toolUseID}]; ok {
			continue
		}
		stepBlocks[u.stepNo] = append(stepBlocks[u.stepNo], model.ContentBlock{
			Type:       model.BlockTypeToolResult,
			ToolUseID:  u.toolUseID,
			ToolName:   u.toolName,
			ToolOutput: interruptedActionReason("before completion", false, isAbort, errMsg),
			IsError:    true,
		})
	}

	var toolResultMsgs []store.StoredMessage
	finalStep := run.CurrentStep
	if len(stepBlocks) > 0 {
		stepNos := make([]int, 0, len(stepBlocks))
		for stepNo := range stepBlocks {
			stepNos = append(stepNos, stepNo)
		}
		slices.Sort(stepNos)
		toolResultMsgs = make([]store.StoredMessage, 0, len(stepNos))
		for _, stepNo := range stepNos {
			toolResultMsgs = append(toolResultMsgs, store.StoredMessage{
				StepNo:  stepNo,
				Role:    model.RoleToolResult,
				Content: stepBlocks[stepNo],
			})
			if stepNo > finalStep {
				finalStep = stepNo
			}
		}
	}

	var stepPtr *int
	if finalStep > run.CurrentStep {
		stepPtr = &finalStep
	}
	res, err := r.commitRunStepAndPublish(ctx, store.CommitRunStepParams{
		RunID:               run.ID,
		ExpectedEpoch:       run.Epoch,
		StepNo:              stepPtr,
		UsageTotal:          &run.UsageTotal,
		Messages:            toolResultMsgs,
		ToStatus:            toStatus,
		StopReason:          stopReason,
		ErrorMessage:        errMsg,
		DiscardPendingSteer: true,
	})
	if err != nil {
		return run, err
	}
	return res.Run, nil
}

func marshalUserPayload(text string, blocks []model.ContentBlock, thinkingLevel model.ThinkingLevel, kind string) (json.RawMessage, []model.ContentBlock, error) {
	if thinkingLevel != "" && !thinkingLevel.IsValid() {
		return nil, nil, fmt.Errorf("%w: invalid thinking_level %q", store.ErrInvalidInput, thinkingLevel)
	}
	var payload inboxUserPayload
	payload.ThinkingLevel = thinkingLevel
	var cloned []model.ContentBlock
	if len(blocks) > 0 {
		if err := validateUserBlocks(blocks); err != nil {
			return nil, nil, err
		}
		cloned = make([]model.ContentBlock, len(blocks))
		for i, blk := range blocks {
			cloned[i] = blk.Clone()
		}
		payload.Blocks = cloned
	} else {
		if strings.TrimSpace(text) == "" {
			return nil, nil, fmt.Errorf("%w: %s requires non-empty text or blocks", store.ErrInvalidInput, kind)
		}
		payload.Text = text
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: marshal %s payload: %w", store.ErrInvalidInput, kind, err)
	}
	return raw, cloned, nil
}

func extractBatchDesiredThinking(events []store.InboxEvent) model.ThinkingLevel {
	var desired model.ThinkingLevel
	for _, ev := range events {
		trimmed := bytes.TrimSpace(ev.Payload)
		if len(trimmed) == 0 {
			continue
		}
		var p inboxUserPayload
		if json.Unmarshal(trimmed, &p) == nil && p.ThinkingLevel != "" && p.ThinkingLevel.IsValid() {
			desired = p.ThinkingLevel
		}
	}
	return desired
}

func validateUserBlocks(blocks []model.ContentBlock) error {
	for _, blk := range blocks {
		if !blk.Type.IsValid() {
			return fmt.Errorf("%w: invalid content block type %q", store.ErrInvalidInput, blk.Type)
		}
	}
	return nil
}

func validateInboxEventPayload(evType string, payload json.RawMessage) error {
	if evType != InboxEventTypeUserMessage && evType != InboxEventTypeSteer {
		return nil
	}
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) == 0 {
		return fmt.Errorf("%w: %s requires non-empty JSON payload", store.ErrInvalidInput, evType)
	}
	var p inboxUserPayload
	if err := json.Unmarshal(trimmed, &p); err != nil {
		return fmt.Errorf("%w: decode %s payload: %w", store.ErrInvalidInput, evType, err)
	}
	if p.ThinkingLevel != "" && !p.ThinkingLevel.IsValid() {
		return fmt.Errorf("%w: invalid thinking_level %q", store.ErrInvalidInput, p.ThinkingLevel)
	}
	if len(p.Blocks) > 0 {
		return validateUserBlocks(p.Blocks)
	}
	if strings.TrimSpace(p.Text) == "" {
		return fmt.Errorf("%w: %s requires non-empty text or blocks", store.ErrInvalidInput, evType)
	}
	return nil
}

// inboxEventToStoredMessage converts a persisted event_inbox row into a non-empty user message.
// Persisted events are never rejected with an error so a legacy or directly-inserted malformed row
// in one session cannot poison-pill the global FIFO scheduler and starve other sessions.
func inboxEventToStoredMessage(ev store.InboxEvent) (store.StoredMessage, error) {
	evType := strings.TrimSpace(ev.Type)
	trimmed := bytes.TrimSpace(ev.Payload)
	var p inboxUserPayload
	if len(trimmed) > 0 && json.Unmarshal(trimmed, &p) == nil {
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
			return store.StoredMessage{StepNo: 0, Role: model.RoleUser, Content: blocks}, nil
		}
		if p.Text != "" {
			return store.StoredMessage{
				StepNo:  0,
				Role:    model.RoleUser,
				Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: p.Text}},
			}, nil
		}
	}

	if evType == InboxEventTypeUserMessage || evType == InboxEventTypeSteer {
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("{}")) || bytes.Equal(trimmed, []byte("null")) {
			return store.StoredMessage{
				StepNo:  0,
				Role:    model.RoleUser,
				Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: fmt.Sprintf("[empty:%s]", evType)}},
			}, nil
		}
		return store.StoredMessage{
			StepNo:  0,
			Role:    model.RoleUser,
			Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: string(trimmed)}},
		}, nil
	}

	label := fmt.Sprintf("[event:%s]", evType)
	if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("{}")) && !bytes.Equal(trimmed, []byte("null")) {
		label = fmt.Sprintf("[event:%s] %s", evType, string(trimmed))
	}
	return store.StoredMessage{
		StepNo:  0,
		Role:    model.RoleUser,
		Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: label}},
	}, nil
}

func (r *Runtime) registerActiveSlot(slot *activeSessionSlot) {
	for {
		r.activeMu.Lock()
		prev := r.activeRuns[slot.sessionID]
		if prev == nil {
			r.activeRuns[slot.sessionID] = slot
			r.activeMu.Unlock()
			return
		}
		waitCh := prev.releasedCh
		onWait := r.onActiveSlotWait
		r.activeMu.Unlock()
		if onWait != nil {
			onWait()
		}
		<-waitCh
	}
}

func (r *Runtime) unregisterActiveSlot(sessionID string, slot *activeSessionSlot) {
	r.activeMu.Lock()
	if r.activeRuns[sessionID] == slot {
		delete(r.activeRuns, sessionID)
	}
	r.activeMu.Unlock()
	close(slot.releasedCh)
}

func (r *Runtime) signalWakeup() {
	if r == nil || r.wakeupCh == nil {
		return
	}
	select {
	case r.wakeupCh <- struct{}{}:
	default:
	}
}

func validateInjectedSchedulerLock(homeDir string, lock *SchedulerLock) error {
	if lock == nil {
		return nil
	}
	return lock.matchesHomeDir(homeDir)
}
