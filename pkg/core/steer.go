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
	// SteerMergedActiveRun indicates the steer was queued into the currently active Run
	// before finalization and will be consumed atomically inside that Run.
	SteerMergedActiveRun SteerDisposition = "merged_active_run"
	// SteerQueuedNextRun indicates no non-closing active Run could merge the steer, so it
	// remains persisted in event_inbox to start or coalesce into the next Run.
	SteerQueuedNextRun SteerDisposition = "queued_next_run"
)

// IsValid reports whether d is a supported SteerDisposition.
func (d SteerDisposition) IsValid() bool {
	return d == SteerMergedActiveRun || d == SteerQueuedNextRun
}

// SteerRequest describes an idempotent steering input targeting a session.
// When Blocks is non-empty it takes precedence over Text.
type SteerRequest struct {
	IdempotencyKey string               `json:"idempotency_key"`
	SessionID      string               `json:"session_id"`
	Text           string               `json:"text,omitempty"`
	Blocks         []model.ContentBlock `json:"blocks,omitempty"`
}

// SteerResult describes the persistence and routing outcome of Runtime.Steer.
type SteerResult struct {
	Disposition SteerDisposition `json:"disposition"`
	EventID     string           `json:"event_id"`
	RunID       string           `json:"run_id,omitempty"`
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
	raw, blocks, err := marshalUserPayload(req.Text, req.Blocks, "steer")
	if err != nil {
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

		slot := r.getActiveSlot(req.SessionID)
		if slot == nil {
			return r.submitQueuedSteer(ctx, inboxIn)
		}

		slot.mu.Lock()
		if !slot.closing {
			// Hold slot.mu across EnqueueEvent so the active Run cannot enter finalization
			// or commit terminal state while this steer is persisted and queued.
			ev, inserted, err := r.enqueueInboxEvent(ctx, inboxIn)
			if err != nil {
				slot.mu.Unlock()
				return SteerResult{}, err
			}
			if !inserted {
				res := duplicateSteerResult(ev, slot)
				slot.mu.Unlock()
				return res, nil
			}
			steerText := req.Text
			if len(blocks) > 0 {
				steerText = ""
			}
			slot.steerQueue = append(slot.steerQueue, SteerInput{
				EventID: ev.ID,
				Text:    steerText,
				Blocks:  blocks,
			})
			runID := slot.runID
			slot.mu.Unlock()
			return SteerResult{
				Disposition: SteerMergedActiveRun,
				EventID:     ev.ID,
				RunID:       runID,
			}, nil
		}

		if slot.abortedOrFailed {
			// Wait until the aborting/failing Run finishes its terminal SQLite transaction
			// (discardPendingSteersTx) and releases the slot so a subsequent Steer is not
			// immediately discarded after returning SteerQueuedNextRun.
			waitCh := slot.releasedCh
			slot.mu.Unlock()
			select {
			case <-waitCh:
				continue
			case <-ctx.Done():
				return SteerResult{}, ctx.Err()
			}
		}

		// Current Run has already passed TryBeginFinalize and is committing completed;
		// persist to event_inbox so the next Run claims it seamlessly on slot release.
		slot.mu.Unlock()
		return r.submitQueuedSteer(ctx, inboxIn)
	}
}

func (r *Runtime) submitQueuedSteer(ctx context.Context, inboxIn store.InboxEvent) (SteerResult, error) {
	ev, inserted, err := r.enqueueInboxEvent(ctx, inboxIn)
	if err != nil {
		return SteerResult{}, err
	}
	if inserted {
		r.signalWakeup()
	}
	return SteerResult{
		Disposition: SteerQueuedNextRun,
		EventID:     ev.ID,
		RunID:       ev.RunID,
	}, nil
}

func duplicateSteerResult(ev store.InboxEvent, slot *activeSessionSlot) SteerResult {
	if slot != nil && (slot.hasSteerLocked(ev.ID) || (ev.Status == store.InboxEventStatusClaimed && ev.RunID == slot.runID)) {
		return SteerResult{
			Disposition: SteerMergedActiveRun,
			EventID:     ev.ID,
			RunID:       slot.runID,
		}
	}
	return SteerResult{
		Disposition: SteerQueuedNextRun,
		EventID:     ev.ID,
		RunID:       ev.RunID,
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

	r.activeMu.Lock()
	var slot *activeSessionSlot
	for _, candidate := range r.activeRuns {
		if candidate != nil && match(candidate) {
			slot = candidate
			break
		}
	}
	r.activeMu.Unlock()
	if slot == nil {
		return false, nil
	}

	slot.mu.Lock()
	if slot.terminalCommitted {
		slot.mu.Unlock()
		return false, nil
	}
	slot.closing = true
	slot.abortedOrFailed = true
	slot.steerQueue = nil
	cancel := slot.runCancel
	slot.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	return true, nil
}

func (s *activeSessionSlot) drainSteers() []SteerInput {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.steerQueue) == 0 {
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
	if len(s.steerQueue) > 0 {
		steers := s.steerQueue
		s.steerQueue = nil
		return steers, false
	}
	s.closing = true
	return nil, true
}

func (s *activeSessionSlot) hasSteerLocked(eventID string) bool {
	for i := range s.steerQueue {
		if s.steerQueue[i].EventID == eventID {
			return true
		}
	}
	return false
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

func (r *Runtime) markActiveSlotClosing(runID string, abortedOrFailed bool) {
	slot := r.findActiveSlotByRun(runID)
	if slot == nil {
		return
	}
	slot.mu.Lock()
	slot.closing = true
	if abortedOrFailed {
		slot.abortedOrFailed = true
		slot.steerQueue = nil
	}
	slot.mu.Unlock()
}

func (r *Runtime) markActiveSlotCommitted(runID string) {
	slot := r.findActiveSlotByRun(runID)
	if slot == nil {
		return
	}
	slot.mu.Lock()
	slot.closing = true
	slot.terminalCommitted = true
	slot.mu.Unlock()
}
