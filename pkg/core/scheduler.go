package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
}

type inboxUserPayload struct {
	Text   string               `json:"text,omitempty"`
	Blocks []model.ContentBlock `json:"blocks,omitempty"`
}

type activeSessionSlot struct {
	sessionID  string
	runID      string
	runCancel  context.CancelFunc
	releasedCh chan struct{}
}

type sessionLifecycleEventData struct {
	Action          string     `json:"action"`
	SessionID       string     `json:"session_id"`
	ProjectID       string     `json:"project_id"`
	ParentSessionID string     `json:"parent_session_id"`
	ForkedUpToSeq   int64      `json:"forked_up_to_seq"`
	Title           string     `json:"title"`
	ActiveModel     string     `json:"active_model"`
	Paused          bool       `json:"paused"`
	ArchivedAt      *time.Time `json:"archived_at"`
	Version         int64      `json:"version"`
	UpdatedAt       time.Time  `json:"updated_at"`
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

	if err := r.recoverOrphanRunningRuns(ctx); err != nil {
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

	if r.wakeupCh == nil {
		r.wakeupCh = make(chan struct{}, 1)
	}
	if r.activeRuns == nil {
		r.activeRuns = make(map[string]*activeSessionSlot)
	}
	r.stopIntakeOnce = sync.Once{}
	r.stopIntakeCh = make(chan struct{})
	r.workerRunCtx, r.workerRunCancel = context.WithCancel(context.WithoutCancel(ctx))
	r.schedStarted = true

	workers := r.workerCount
	if workers <= 0 {
		workers = DefaultWorkerCount
	}
	for range workers {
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
	if strings.TrimSpace(req.IdempotencyKey) == "" ||
		strings.TrimSpace(req.SessionID) == "" ||
		strings.TrimSpace(req.Type) == "" {
		return store.InboxEvent{}, false, fmt.Errorf("%w: idempotency_key, session_id, and type are required", store.ErrInvalidInput)
	}
	if err := validateInboxEventPayload(req.Type, req.Payload); err != nil {
		return store.InboxEvent{}, false, err
	}

	// Keep EnqueueEvent and pending notification inside inboxOrderMu.RLock so any worker that
	// claims this event will drain this read lock before emitting EventInboxUpdated(claimed).
	r.inboxOrderMu.RLock()
	ev, inserted, err := r.store.EnqueueEvent(ctx, store.InboxEvent{
		IdempotencyKey: req.IdempotencyKey,
		SessionID:      req.SessionID,
		Type:           req.Type,
		Payload:        req.Payload,
	})
	if err == nil && inserted {
		r.publishJSON(EventInboxUpdated, ev.SessionID, "", 0, InboxEventData{
			EventID:   ev.ID,
			SessionID: ev.SessionID,
			Status:    ev.Status,
		})
	}
	r.inboxOrderMu.RUnlock()
	if err != nil {
		return store.InboxEvent{}, false, err
	}
	if inserted {
		r.signalWakeup()
	}
	return ev, inserted, nil
}

// SendUserMessage encodes a user message payload and idempotently submits it as
// an InboxEventTypeUserMessage event via SubmitInboxEvent.
func (r *Runtime) SendUserMessage(ctx context.Context, req SendUserMessageRequest) (store.InboxEvent, bool, error) {
	if r == nil || r.store == nil || r.IsClosed() {
		return store.InboxEvent{}, false, ErrRuntimeClosed
	}

	var payload inboxUserPayload
	if len(req.Blocks) > 0 {
		if err := validateUserBlocks(req.Blocks); err != nil {
			return store.InboxEvent{}, false, err
		}
		blocks := make([]model.ContentBlock, len(req.Blocks))
		for i, blk := range req.Blocks {
			blocks[i] = blk.Clone()
		}
		payload.Blocks = blocks
	} else {
		if strings.TrimSpace(req.Text) == "" {
			return store.InboxEvent{}, false, fmt.Errorf("%w: user message requires non-empty text or blocks", store.ErrInvalidInput)
		}
		payload.Text = req.Text
	}

	raw, err := json.Marshal(payload)
	if err != nil {
		return store.InboxEvent{}, false, fmt.Errorf("%w: marshal user message payload: %w", store.ErrInvalidInput, err)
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
		Paused:          sess.Paused,
		ArchivedAt:      archivedAt,
		Version:         sess.Version,
		UpdatedAt:       sess.UpdatedAt.UTC(),
	})
}

func (r *Runtime) workerLoop() {
	defer r.workerWG.Done()

	poll := r.pollInterval
	if poll <= 0 {
		poll = DefaultPollInterval
	}
	timer := time.NewTimer(poll)
	defer timer.Stop()

	for {
		if r.isIntakeStopped() {
			return
		}

		claimedMore, err := r.claimAndExecuteOne()
		if r.isIntakeStopped() || errors.Is(err, store.ErrClosed) {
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
		case <-r.stopIntakeCh:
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

	if r.isIntakeStopped() {
		return false, ErrRuntimeClosed
	}

	claimCtx, claimCancel := context.WithTimeout(context.Background(), r.abortPersistTimeout())
	defer claimCancel()

	claimed, err := r.store.ClaimNextRunnableSessionBatch(claimCtx, store.ClaimSessionBatchParams{
		ToolProfile:   string(r.defaultToolProfile),
		CoalesceLimit: r.coalesceLimit,
		BuildMessage:  inboxEventToStoredMessage,
	})
	if err != nil {
		return false, err
	}
	if claimed == nil {
		return false, nil
	}

	r.executeClaimedSessionBatch(claimed)
	return true, nil
}

func (r *Runtime) executeClaimedSessionBatch(claimed *store.ClaimedSessionBatch) {
	run := claimed.Run
	sessionID := run.SessionID

	runCtx, runCancel := context.WithCancel(r.workerRunCtx)
	slot := &activeSessionSlot{
		sessionID:  sessionID,
		runID:      run.ID,
		runCancel:  runCancel,
		releasedCh: make(chan struct{}),
	}
	r.registerActiveSlot(slot)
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

	if _, err := r.executeRun(runCtx, run, RunExecOptions{}); err != nil {
		r.finalizeStrandedRun(runCtx, run, err)
	}
}

func (r *Runtime) finalizeStrandedRun(runCtx context.Context, run store.Run, runErr error) {
	if errors.Is(runErr, store.ErrStaleEpoch) ||
		errors.Is(runErr, store.ErrInvalidTransition) ||
		errors.Is(runErr, store.ErrNotFound) ||
		errors.Is(runErr, store.ErrClosed) {
		return
	}
	const maxAttempts = 2
	for attempt := range maxAttempts {
		checkCtx, cancel := context.WithTimeout(context.Background(), r.abortPersistTimeout())
		current, err := r.store.GetRun(checkCtx, run.ID)
		cancel()
		if err != nil {
			if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrClosed) {
				return
			}
			if attempt+1 < maxAttempts {
				time.Sleep(20 * time.Millisecond)
			}
			continue
		}
		if current.Status != store.RunStatusRunning || current.Epoch != run.Epoch {
			return
		}
		if _, ferr := r.abortOrFail(runCtx, current, "", nil, nil, runErr); ferr == nil ||
			errors.Is(ferr, store.ErrStaleEpoch) ||
			errors.Is(ferr, store.ErrInvalidTransition) ||
			errors.Is(ferr, store.ErrNotFound) ||
			errors.Is(ferr, store.ErrClosed) {
			return
		}
		if attempt+1 < maxAttempts {
			time.Sleep(20 * time.Millisecond)
		}
	}
}

// recoverOrphanRunningRuns runs after acquiring exclusive scheduler ownership and before
// starting workers. It safely finalizes any left-over running Runs from a prior crashed
// process without replaying old Runs or re-executing unknown side-effect actions.
func (r *Runtime) recoverOrphanRunningRuns(ctx context.Context) error {
	orphans, err := r.store.ListRunningRuns(ctx)
	if err != nil {
		return fmt.Errorf("list orphan running runs: %w", err)
	}
	for _, run := range orphans {
		leased, err := r.store.AcquireRunLease(ctx, run.ID, run.Epoch)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidTransition) || errors.Is(err, store.ErrStaleEpoch) {
				continue
			}
			return fmt.Errorf("take over orphan run %s: %w", run.ID, err)
		}
		actions, err := r.store.ListActionsByRun(ctx, leased.ID)
		if err != nil {
			return fmt.Errorf("list actions for orphan run %s: %w", leased.ID, err)
		}
		for _, act := range actions {
			if act.State != store.ActionStateRunning {
				continue
			}
			errMsg := "action interrupted by unexpected process termination; outcome unknown"
			if act.SideEffect {
				errMsg = "side-effect action interrupted by unexpected process termination; outcome unknown and not re-executed"
			}
			if _, err := r.store.TransitionActionState(ctx, store.TransitionActionParams{
				ActionID:      act.ID,
				ExpectedEpoch: leased.Epoch,
				ToState:       store.ActionStateUnknown,
				ErrorMessage:  errMsg,
			}); err != nil && !errors.Is(err, store.ErrInvalidTransition) {
				return fmt.Errorf("mark orphan action %s unknown: %w", act.ID, err)
			}
		}
		failed, err := r.store.TransitionRunStatus(ctx, store.TransitionRunParams{
			RunID:         leased.ID,
			ExpectedEpoch: leased.Epoch,
			ToStatus:      store.RunStatusFailed,
			StopReason:    model.StopReasonError,
			ErrorMessage:  "run interrupted by unexpected process termination before completion",
		})
		if err != nil {
			if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidTransition) || errors.Is(err, store.ErrStaleEpoch) {
				continue
			}
			return fmt.Errorf("finalize orphan run %s: %w", leased.ID, err)
		}
		r.publishRunEvent(EventRunFinished, failed)
	}
	return nil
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
	if evType != InboxEventTypeUserMessage && evType != "steer" {
		return nil
	}
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("{}")) || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	if !json.Valid(trimmed) {
		return fmt.Errorf("%w: invalid JSON payload", store.ErrInvalidInput)
	}
	var p inboxUserPayload
	if json.Unmarshal(trimmed, &p) == nil && len(p.Blocks) > 0 {
		return validateUserBlocks(p.Blocks)
	}
	return nil
}

func inboxEventToStoredMessage(ev store.InboxEvent) (store.StoredMessage, error) {
	if err := validateInboxEventPayload(ev.Type, ev.Payload); err != nil {
		return store.StoredMessage{}, err
	}
	var p inboxUserPayload
	trimmed := bytes.TrimSpace(ev.Payload)
	if len(trimmed) > 0 && json.Unmarshal(trimmed, &p) == nil {
		if len(p.Blocks) > 0 {
			blocks := make([]model.ContentBlock, len(p.Blocks))
			for i := range p.Blocks {
				blocks[i] = p.Blocks[i].Clone()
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

	if ev.Type == InboxEventTypeUserMessage || ev.Type == "steer" {
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("{}")) || bytes.Equal(trimmed, []byte("null")) {
			return store.StoredMessage{StepNo: 0, Role: model.RoleUser, Content: []model.ContentBlock{}}, nil
		}
		return store.StoredMessage{
			StepNo:  0,
			Role:    model.RoleUser,
			Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: string(trimmed)}},
		}, nil
	}

	label := fmt.Sprintf("[event:%s]", ev.Type)
	if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("{}")) && !bytes.Equal(trimmed, []byte("null")) {
		label = fmt.Sprintf("[event:%s] %s", ev.Type, string(trimmed))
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

func (r *Runtime) isIntakeStopped() bool {
	if r.closed.Load() {
		return true
	}
	if r.stopIntakeCh == nil {
		return false
	}
	select {
	case <-r.stopIntakeCh:
		return true
	default:
		return false
	}
}

// stopSchedulerLocked must be called while holding r.closeMu.
func (r *Runtime) stopSchedulerLocked() {
	if r.stopIntakeCh != nil {
		r.stopIntakeOnce.Do(func() {
			close(r.stopIntakeCh)
		})
	}
	if r.workerRunCancel != nil {
		r.workerRunCancel()
	}
	r.activeMu.Lock()
	for _, slot := range r.activeRuns {
		if slot != nil && slot.runCancel != nil {
			slot.runCancel()
		}
	}
	r.activeMu.Unlock()
}

func validateInjectedSchedulerLock(homeDir string, lock *SchedulerLock) error {
	if lock == nil {
		return nil
	}
	return lock.matchesHomeDir(homeDir)
}
