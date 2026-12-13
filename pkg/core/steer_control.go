package core

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/wax0629/eri/pkg/core/store"
)

// CancelInboxEvent discards a pending event. The boolean is true only for
// the request that discarded it. Already claimed events cannot be withdrawn.
func (r *Runtime) CancelInboxEvent(ctx context.Context, eventID string) (store.InboxEvent, bool, error) {
	var ev store.InboxEvent
	var canceled bool
	err := r.controlInboxEvent(ctx, eventID, func(ctx context.Context, slot *activeSessionSlot) error {
		var err error
		ev, canceled, err = r.store.CancelInboxEvent(ctx, eventID)
		if err != nil || !canceled {
			return err
		}
		if slot != nil {
			slot.steerQueue = slices.DeleteFunc(slot.steerQueue, func(s SteerInput) bool { return s.EventID == ev.ID })
		}
		r.publishJSON(EventInboxUpdated, ev.SessionID, ev.RunID, 0, InboxEventData{
			EventID: ev.ID, SessionID: ev.SessionID, RunID: ev.RunID, Status: ev.Status,
		})
		return nil
	})
	return ev, canceled, err
}

// ExpediteDisposition describes the effect of a request to interrupt a Run.
type ExpediteDisposition string

// Outcomes distinguish a new interruption from a committed claim or a queue wakeup.
const (
	ExpediteInterrupted    ExpediteDisposition = "expedited"
	ExpediteAlreadyClaimed ExpediteDisposition = "already_claimed"
	ExpediteQueued         ExpediteDisposition = "queued"
)

// ExpediteResult is the committed inbox snapshot before any subsequent claim.
type ExpediteResult struct {
	Disposition  ExpediteDisposition
	AbortedRunID string
	Event        store.InboxEvent
}

// ExpediteInboxEvent transfers pending steers to the worker queue and
// interrupts only the active Run observed before the transfer.
func (r *Runtime) ExpediteInboxEvent(ctx context.Context, eventID string) (ExpediteResult, error) {
	var res ExpediteResult
	err := r.controlInboxEvent(ctx, eventID, func(ctx context.Context, slot *activeSessionSlot) error {
		p := store.ExpediteInboxParams{EventID: eventID}
		if slot != nil {
			switch slot.phase {
			case slotPhaseActive:
				p.ActiveRunID = slot.runID
			case slotPhaseAborting:
				p.AbortingRunID = slot.runID
			}
		}
		out, err := r.store.ExpediteInboxEvent(ctx, p)
		if err != nil {
			return err
		}
		res.Event = out.Event
		if out.Event.Status == store.InboxEventStatusClaimed {
			res.Disposition = ExpediteAlreadyClaimed
			return nil
		}
		for _, id := range out.DetachedIDs {
			r.publishJSON(EventInboxUpdated, out.Event.SessionID, "", 0, InboxEventData{
				EventID: id, SessionID: out.Event.SessionID, Status: store.InboxEventStatusPending,
			})
		}
		if out.InterruptRunID != "" {
			slot.abortLocked()
			res.Disposition = ExpediteInterrupted
			res.AbortedRunID = out.InterruptRunID
		} else {
			res.Disposition = ExpediteQueued
			r.signalWakeup()
		}
		return nil
	})
	return res, err
}

// controlInboxEvent serializes queue changes with Steer and the worker handoff.
// The first read locates the session only. Both actions recheck state inside
// their write transaction and change memory only after it commits.
func (r *Runtime) controlInboxEvent(ctx context.Context, eventID string, apply func(context.Context, *activeSessionSlot) error) error {
	if err := r.beginOp(); err != nil {
		return err
	}
	defer r.opWG.Done()
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(eventID) == "" {
		return fmt.Errorf("%w: event_id is required", store.ErrInvalidInput)
	}
	ev, err := r.store.GetEventByID(ctx, eventID)
	if err != nil {
		return err
	}

	for {
		r.claimMu.RLock()
		slot := r.getActiveSlot(ev.SessionID)
		if slot != nil {
			r.claimMu.RUnlock()
			slot.mu.Lock()
		}
		r.inboxOrderMu.Lock()
		sub, err := r.watchSteerCommit(ctx, slot)
		if err == nil && sub == nil {
			err = apply(ctx, slot)
		}
		r.inboxOrderMu.Unlock()
		if slot != nil {
			slot.mu.Unlock()
		} else {
			// Block new claims until the idle-session transaction commits.
			r.claimMu.RUnlock()
		}
		if err != nil || sub == nil {
			return err
		}

		// Never wait for a commit or slot release while holding a lock.
		select {
		case <-sub.Events():
		case <-slot.releasedCh:
		case <-ctx.Done():
		}
		_ = sub.Close()
	}
}

// DrainSteers and TryBeginFinalize take the queue before CommitRunStep
// atomically claims it with the messages. While slot.mu excludes new drains,
// extra bound rows identify that gap. Subscribe under inboxOrderMu so the
// commit notification cannot slip past us. Any wakeup causes a fresh read.
func (r *Runtime) watchSteerCommit(ctx context.Context, slot *activeSessionSlot) (*Subscription, error) {
	if r.IsClosed() {
		return nil, ErrRuntimeClosed
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if slot == nil || slot.phase != slotPhaseActive {
		return nil, nil
	}
	n, err := r.store.PendingSteerCount(ctx, slot.sessionID, slot.runID)
	if err != nil || n <= len(slot.steerQueue) {
		return nil, err
	}
	return r.events.Subscribe(ctx, SubscribeOptions{SessionID: slot.sessionID, BufferSize: 1})
}
