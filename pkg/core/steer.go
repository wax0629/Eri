package core

import (
	"context"
	"fmt"
	"strings"

	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
)

// InboxEventTypeSteer is the canonical event_inbox type for boundary steering inputs.
const InboxEventTypeSteer = "steer"

// SteerDisposition reports how a Steer call routed a steering input relative to active Runs.
type SteerDisposition string

const (
	// SteerMergedActiveRun indicates the steer was queued into (or already claimed by) an active/prior Run.
	SteerMergedActiveRun SteerDisposition = "merged_active_run"
	// SteerQueuedNextRun indicates no non-closing active Run could merge the steer, so it
	// remains persisted in event_inbox to start or coalesce into the next Run.
	SteerQueuedNextRun SteerDisposition = "queued_next_run"
	// SteerDiscarded indicates a retry matched a withdrawn steer or one discarded
	// when its target Run aborted or failed. It will not launch a new Run.
	SteerDiscarded SteerDisposition = "discarded"
)

// IsValid reports whether d is a supported SteerDisposition.
func (d SteerDisposition) IsValid() bool {
	return d == SteerMergedActiveRun || d == SteerQueuedNextRun || d == SteerDiscarded
}

// SteerRequest describes an idempotent steering input targeting a session.
// When Blocks is non-empty it takes precedence over Text.
type SteerRequest struct {
	IdempotencyKey string               `json:"idempotency_key"`
	SessionID      string               `json:"session_id"`
	Text           string               `json:"text,omitempty"`
	Blocks         []model.ContentBlock `json:"blocks,omitempty"`
	ThinkingLevel  model.ThinkingLevel  `json:"thinking_level,omitempty"`
}

// SteerResult describes the persistence and routing outcome of Runtime.Steer.
// Duplicate is true when IdempotencyKey matched an existing steer event; EventStatus reports
// the persisted inbox event status (pending, claimed, or discarded) so callers retrying after
// timeouts can distinguish newly queued work from already claimed or discarded history.
type SteerResult struct {
	Disposition SteerDisposition       `json:"disposition"`
	EventID     string                 `json:"event_id"`
	RunID       string                 `json:"run_id,omitempty"`
	Duplicate   bool                   `json:"duplicate,omitempty"`
	EventStatus store.InboxEventStatus `json:"event_status,omitempty"`
}

// Steer idempotently persists a type="steer" event into event_inbox before returning and
// atomically routes it either into the currently active Run (SteerMergedActiveRun) or into
// event_inbox to trigger the next Run (SteerQueuedNextRun).
//
// Under concurrent stop / BeforeRunEnd boundaries, slot.mu serializes active-Run pickup
// against Run finalization so every unique steer is executed at most and at least once
// across normal completion, and discarded atomically without relaunching if the Run aborts or fails.
func (r *Runtime) Steer(ctx context.Context, req SteerRequest) (SteerResult, error) {
	if err := r.beginOp(); err != nil {
		return SteerResult{}, err
	}
	defer r.opWG.Done()

	if ctx == nil {
		ctx = context.Background()
	}
	req.IdempotencyKey = strings.TrimSpace(req.IdempotencyKey)
	req.SessionID = strings.TrimSpace(req.SessionID)
	if req.IdempotencyKey == "" || req.SessionID == "" {
		return SteerResult{}, fmt.Errorf("%w: idempotency_key and session_id are required", store.ErrInvalidInput)
	}
	raw, blocks, err := marshalUserPayload(req.Text, req.Blocks, req.ThinkingLevel, "steer")
	if err != nil {
		return SteerResult{}, err
	}
	if err := r.validateUserMediaInput(ctx, req.SessionID, blocks); err != nil {
		return SteerResult{}, err
	}

	inboxIn := store.InboxEvent{
		IdempotencyKey: req.IdempotencyKey,
		SessionID:      req.SessionID,
		Type:           InboxEventTypeSteer,
		Payload:        raw,
	}

	for {
		if r.IsClosed() {
			return SteerResult{}, ErrRuntimeClosed
		}
		if err := ctx.Err(); err != nil {
			return SteerResult{}, err
		}

		// Synchronize idle-session routing against worker ClaimNextRunnableSessionBatch +
		// registerActiveSlot so a Steer arriving right after batch claim sees the new slot
		// instead of being stranded in event_inbox behind the active Run.
		r.claimMu.RLock()
		if r.IsClosed() {
			r.claimMu.RUnlock()
			return SteerResult{}, ErrRuntimeClosed
		}
		slot := r.getActiveSlot(req.SessionID)
		if slot == nil {
			res, err := r.submitQueuedSteer(ctx, inboxIn)
			r.claimMu.RUnlock()
			return res, err
		}
		r.claimMu.RUnlock()

		slot.mu.Lock()
		if r.IsClosed() {
			slot.mu.Unlock()
			return SteerResult{}, ErrRuntimeClosed
		}
		if slot.phase == slotPhaseActive {
			// Hold slot.mu across EnqueueEvent so the active Run cannot enter finalization
			// or commit terminal state while this steer is persisted and queued.
			// Binding RunID = slot.runID scopes abort/fail steer discard strictly to this Run
			// so unrelated SteerQueuedNextRun backlog events (RunID = NULL) are never discarded.
			activeInbox := inboxIn
			activeInbox.RunID = slot.runID
			ev, inserted, err := r.enqueueInboxEvent(ctx, activeInbox)
			if err != nil {
				slot.mu.Unlock()
				return SteerResult{}, err
			}
			if !inserted {
				res := duplicateSteerResult(ev)
				slot.mu.Unlock()
				return res, nil
			}
			steerText := req.Text
			if len(blocks) > 0 {
				steerText = ""
			}
			slot.steerQueue = append(slot.steerQueue, SteerInput{
				EventID:       ev.ID,
				Text:          steerText,
				Blocks:        blocks,
				ThinkingLevel: req.ThinkingLevel,
			})
			runID := slot.runID
			slot.mu.Unlock()
			return SteerResult{
				Disposition: SteerMergedActiveRun,
				EventID:     ev.ID,
				RunID:       runID,
				Duplicate:   false,
				EventStatus: ev.Status,
			}, nil
		}

		// The current Run has already entered terminal finalization (completing, aborting,
		// or committed). Wait for its terminal SQLite transaction and slot release before
		// persisting/routing so a failed completion, abort, or crash recovery of the old Run
		// can never discard a Steer already promised for the next Run.
		waitCh := slot.releasedCh
		slot.mu.Unlock()
		if r.onSteerSlotWait != nil {
			r.onSteerSlotWait()
		}
		select {
		case <-waitCh:
			continue
		case <-ctx.Done():
			return SteerResult{}, ctx.Err()
		}
	}
}

func (r *Runtime) submitQueuedSteer(ctx context.Context, inboxIn store.InboxEvent) (SteerResult, error) {
	ev, inserted, err := r.enqueueInboxEvent(ctx, inboxIn)
	if err != nil {
		return SteerResult{}, err
	}
	if !inserted {
		return duplicateSteerResult(ev), nil
	}
	r.signalWakeup()
	return SteerResult{
		Disposition: SteerQueuedNextRun,
		EventID:     ev.ID,
		RunID:       ev.RunID,
		Duplicate:   false,
		EventStatus: ev.Status,
	}, nil
}

func duplicateSteerResult(ev store.InboxEvent) SteerResult {
	switch ev.Status {
	case store.InboxEventStatusDiscarded:
		return SteerResult{
			Disposition: SteerDiscarded,
			EventID:     ev.ID,
			RunID:       ev.RunID,
			Duplicate:   true,
			EventStatus: ev.Status,
		}
	case store.InboxEventStatusClaimed:
		return SteerResult{
			Disposition: SteerMergedActiveRun,
			EventID:     ev.ID,
			RunID:       ev.RunID,
			Duplicate:   true,
			EventStatus: ev.Status,
		}
	default:
		if ev.RunID != "" {
			return SteerResult{
				Disposition: SteerMergedActiveRun,
				EventID:     ev.ID,
				RunID:       ev.RunID,
				Duplicate:   true,
				EventStatus: ev.Status,
			}
		}
		return SteerResult{
			Disposition: SteerQueuedNextRun,
			EventID:     ev.ID,
			RunID:       ev.RunID,
			Duplicate:   true,
			EventStatus: ev.Status,
		}
	}
}

// AbortSession cancels the currently active Run for sessionID, if one exists.
// Returns (true, nil) when an active Run is found and canceled, or (false, nil) otherwise.
func (r *Runtime) AbortSession(ctx context.Context, sessionID string) (bool, error) {
	if err := r.beginOp(); err != nil {
		return false, err
	}
	defer r.opWG.Done()

	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return false, fmt.Errorf("%w: session_id is required", store.ErrInvalidInput)
	}
	return r.abortMatchingSlot(ctx, func(slot *activeSessionSlot) bool {
		return slot.sessionID == sessionID
	})
}

// AbortRun cancels the currently active Run matching runID, if it is still active.
// Matching slot.runID strictly prevents a stale AbortRun call from canceling a newer Run
// started later in the same session.
func (r *Runtime) AbortRun(ctx context.Context, runID string) (bool, error) {
	if err := r.beginOp(); err != nil {
		return false, err
	}
	defer r.opWG.Done()

	runID = strings.TrimSpace(runID)
	if runID == "" {
		return false, fmt.Errorf("%w: run_id is required", store.ErrInvalidInput)
	}
	return r.abortMatchingSlot(ctx, func(slot *activeSessionSlot) bool {
		return slot.runID == runID
	})
}

func (r *Runtime) abortMatchingSlot(ctx context.Context, match func(*activeSessionSlot) bool) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}

	// A committed claim is visible to readers before its slot is registered.
	// Wait for that handoff, then release claimMu before locking the slot.
	r.claimMu.RLock()
	r.activeMu.Lock()
	var slot *activeSessionSlot
	for _, candidate := range r.activeRuns {
		if candidate != nil && match(candidate) {
			slot = candidate
			break
		}
	}
	r.activeMu.Unlock()
	r.claimMu.RUnlock()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if slot == nil {
		return false, nil
	}

	return slot.abort(), nil
}

func (s *activeSessionSlot) abort() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.abortLocked()
}

func (s *activeSessionSlot) abortLocked() bool {
	if s.phase == slotPhaseCompleting || s.phase == slotPhaseCommitted {
		return false
	}
	s.phase = slotPhaseAborting
	s.steerQueue = nil
	// A finalizer observing aborting must also see the canceled context.
	if s.runCancel != nil {
		s.runCancel()
	}
	return true
}

func (s *activeSessionSlot) drainSteers() []SteerInput {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.phase != slotPhaseActive || len(s.steerQueue) == 0 {
		return nil
	}
	steers := s.steerQueue
	s.steerQueue = nil
	return steers
}

func (s *activeSessionSlot) tryBeginFinalize() ([]SteerInput, bool) {
	if s == nil {
		return nil, true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.phase == slotPhaseAborting || s.phase == slotPhaseCommitted {
		return nil, false
	}
	if len(s.steerQueue) > 0 {
		steers := s.steerQueue
		s.steerQueue = nil
		return steers, false
	}
	s.phase = slotPhaseCompleting
	return nil, true
}

func (r *Runtime) getActiveSlot(sessionID string) *activeSessionSlot {
	r.activeMu.Lock()
	defer r.activeMu.Unlock()
	return r.activeRuns[sessionID]
}

func (r *Runtime) findActiveSlotByRun(runID string) *activeSessionSlot {
	if runID == "" {
		return nil
	}
	r.activeMu.Lock()
	defer r.activeMu.Unlock()
	for _, slot := range r.activeRuns {
		if slot != nil && slot.runID == runID {
			return slot
		}
	}
	return nil
}

func (r *Runtime) tryFinalizeAtMaxSteps(runID string) bool {
	slot := r.findActiveSlotByRun(runID)
	if slot == nil {
		return true
	}
	slot.mu.Lock()
	defer slot.mu.Unlock()
	if slot.phase == slotPhaseAborting || slot.phase == slotPhaseCommitted {
		return false
	}
	slot.steerQueue = nil
	slot.phase = slotPhaseCompleting
	return true
}

func (r *Runtime) markActiveSlotClosing(runID string, abortedOrFailed bool) {
	slot := r.findActiveSlotByRun(runID)
	if slot == nil {
		return
	}
	slot.mu.Lock()
	if abortedOrFailed {
		if slot.phase != slotPhaseCommitted {
			slot.phase = slotPhaseAborting
		}
		slot.steerQueue = nil
	} else if slot.phase == slotPhaseActive {
		slot.phase = slotPhaseCompleting
	}
	slot.mu.Unlock()
}

func (r *Runtime) markActiveSlotCommitted(runID string) {
	slot := r.findActiveSlotByRun(runID)
	if slot == nil {
		return
	}
	slot.mu.Lock()
	slot.phase = slotPhaseCommitted
	slot.steerQueue = nil
	slot.mu.Unlock()
}
