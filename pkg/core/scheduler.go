package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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

	if r.extSchedLock != nil {
		if !schedulerLockActive(r.extSchedLock) {
			return fmt.Errorf("%w: injected scheduler lock has been released", ErrSchedulerLocked)
		}
	} else {
		lock, err := AcquireSchedulerLock(r.homeDir)
		if err != nil {
			return err
		}
		r.ownedSchedLock = lock
	}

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

	ev, inserted, err := r.store.EnqueueEvent(ctx, store.InboxEvent{
		IdempotencyKey: req.IdempotencyKey,
		SessionID:      req.SessionID,
		Type:           req.Type,
		Payload:        req.Payload,
	})
	if err != nil {
		return store.InboxEvent{}, false, err
	}
	if inserted {
		r.publishJSON(EventInboxUpdated, ev.SessionID, "", 0, InboxEventData{
			EventID:   ev.ID,
			SessionID: ev.SessionID,
			Status:    ev.Status,
		})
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
		blocks := make([]model.ContentBlock, len(req.Blocks))
		for i, blk := range req.Blocks {
			if !blk.Type.IsValid() {
				return store.InboxEvent{}, false, fmt.Errorf("%w: invalid content block type %q", store.ErrInvalidInput, blk.Type)
			}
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

	claimed, err := r.store.ClaimNextRunnableSession(claimCtx, string(r.defaultToolProfile))
	if err != nil {
		return false, err
	}
	if claimed == nil {
		return false, nil
	}

	r.executeClaimedSessionRun(claimed)
	return true, nil
}

func (r *Runtime) executeClaimedSessionRun(claimed *store.ClaimedSessionRun) {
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

	persistCtx, persistCancel := context.WithTimeout(context.Background(), r.abortPersistTimeout())
	defer persistCancel()

	claimedEvents, ok, err := r.claimCoalescedSessionEvents(persistCtx, claimed)
	if err != nil {
		_, _ = r.abortOrFail(runCtx, run, "", nil, nil, err)
		return
	}
	if !ok {
		return
	}

	msgs := make([]store.StoredMessage, len(claimedEvents))
	for i := range claimedEvents {
		msgs[i] = inboxEventToStoredMessage(claimedEvents[i])
	}
	commitRes, err := r.store.CommitRunStep(persistCtx, store.CommitRunStepParams{
		RunID:         run.ID,
		ExpectedEpoch: run.Epoch,
		Messages:      msgs,
	})
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return
		}
		_, _ = r.abortOrFail(runCtx, run, "", nil, nil, fmt.Errorf("commit initial inbox messages: %w", err))
		return
	}
	run = commitRes.Run

	for _, ev := range claimedEvents {
		r.publishJSON(EventInboxUpdated, sessionID, run.ID, 0, InboxEventData{
			EventID:   ev.ID,
			SessionID: sessionID,
			RunID:     run.ID,
			Status:    store.InboxEventStatusClaimed,
		})
	}
	for i := range commitRes.Messages {
		r.publishMessageAppended(commitRes.Messages[i])
	}
	r.publishRunEvent(EventRunStarted, run)

	_, _ = r.executeRun(runCtx, run, RunExecOptions{})
}

func (r *Runtime) claimCoalescedSessionEvents(ctx context.Context, claimed *store.ClaimedSessionRun) ([]store.InboxEvent, bool, error) {
	events := []store.InboxEvent{claimed.Event}
	if r.coalesceLimit <= 1 {
		return events, true, nil
	}
	extra, err := r.store.ClaimSessionEvents(ctx, claimed.Run.SessionID, claimed.Run.ID, r.coalesceLimit-1)
	switch {
	case err == nil:
		return append(events, extra...), true, nil
	case errors.Is(err, store.ErrConflict):
		// Session was concurrently paused/archived right after ClaimNextRunnableSession;
		// still execute the already-claimed initial event bound to this Run.
		return events, true, nil
	case errors.Is(err, store.ErrNotFound):
		return nil, false, nil
	default:
		return nil, false, fmt.Errorf("claim coalesced session events: %w", err)
	}
}

func inboxEventToStoredMessage(ev store.InboxEvent) store.StoredMessage {
	var p inboxUserPayload
	trimmed := bytes.TrimSpace(ev.Payload)
	if len(trimmed) > 0 && json.Unmarshal(trimmed, &p) == nil {
		if len(p.Blocks) > 0 {
			blocks := make([]model.ContentBlock, len(p.Blocks))
			for i := range p.Blocks {
				blocks[i] = p.Blocks[i].Clone()
			}
			return store.StoredMessage{StepNo: 0, Role: model.RoleUser, Content: blocks}
		}
		if p.Text != "" {
			return store.StoredMessage{
				StepNo:  0,
				Role:    model.RoleUser,
				Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: p.Text}},
			}
		}
	}

	if ev.Type == InboxEventTypeUserMessage || ev.Type == "steer" {
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("{}")) || bytes.Equal(trimmed, []byte("null")) {
			return store.StoredMessage{StepNo: 0, Role: model.RoleUser, Content: []model.ContentBlock{}}
		}
		return store.StoredMessage{
			StepNo:  0,
			Role:    model.RoleUser,
			Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: string(trimmed)}},
		}
	}

	label := fmt.Sprintf("[event:%s]", ev.Type)
	if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("{}")) && !bytes.Equal(trimmed, []byte("null")) {
		label = fmt.Sprintf("[event:%s] %s", ev.Type, string(trimmed))
	}
	return store.StoredMessage{
		StepNo:  0,
		Role:    model.RoleUser,
		Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: label}},
	}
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
		r.activeMu.Unlock()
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

func schedulerLockActive(l *SchedulerLock) bool {
	if l == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return !l.released && l.file != nil
}

func validateInjectedSchedulerLock(homeDir string, lock *SchedulerLock) error {
	if lock == nil {
		return nil
	}
	if !schedulerLockActive(lock) {
		return fmt.Errorf("%w: injected scheduler lock has already been released", ErrInvalidConfig)
	}
	expectedPath := filepath.Join(homeDir, SchedulerLockFileName)
	absLock, err := filepath.Abs(lock.Path())
	if err != nil {
		return fmt.Errorf("%w: resolve scheduler lock path: %w", ErrInvalidConfig, err)
	}
	absExpected, err := filepath.Abs(expectedPath)
	if err != nil {
		return fmt.Errorf("%w: resolve expected lock path: %w", ErrInvalidConfig, err)
	}
	if absLock == absExpected {
		return nil
	}
	if fiLock, err1 := os.Stat(absLock); err1 == nil {
		if fiExp, err2 := os.Stat(absExpected); err2 == nil && os.SameFile(fiLock, fiExp) {
			return nil
		}
	}
	return fmt.Errorf("%w: scheduler lock path %q does not belong to home %q", ErrInvalidConfig, lock.Path(), homeDir)
}
