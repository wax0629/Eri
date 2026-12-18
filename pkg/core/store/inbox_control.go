package store

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
)

// Pin the inbox migration to core v3, including when later migrations are added.
// A pending event may span several Runs when the FIFO batch limit is small.
// Remember an expedite across those Runs without changing its payload or key.
func init() {
	coreMigrations = slices.Insert(coreMigrations, 2,
		`ALTER TABLE event_inbox ADD COLUMN expedited INTEGER NOT NULL DEFAULT 0 CHECK (expedited IN (0, 1));`)
}

// PendingSteerCount includes steers handed to a step but not yet committed.
func (s *Store) PendingSteerCount(ctx context.Context, sessionID, runID string) (int, error) {
	return readOne(ctx, s, `SELECT count(*) FROM event_inbox
		WHERE session_id = ? AND claimed_at IS NULL AND run_id = ? AND type = 'steer' AND status = 'pending'`,
		func(row rowScanner) (int, error) {
			var n int
			err := row.Scan(&n)
			return n, err
		}, sessionID, runID)
}

// CancelInboxEvent discards a pending event, returning false on a discarded retry.
// Live schedulers must coordinate the corresponding queue via Runtime.CancelInboxEvent.
func (s *Store) CancelInboxEvent(ctx context.Context, eventID string) (InboxEvent, bool, error) {
	var canceled bool
	ev, err := withTxVal(ctx, s, func(c context.Context, tx *sql.Tx) (InboxEvent, error) {
		ev, err := queryOne(c, tx, `SELECT `+inboxCols+` FROM event_inbox WHERE id = ?`, scanInboxEvent, eventID)
		if err != nil {
			return InboxEvent{}, err
		}
		if ev.Type == InboxEventTypeTaskCompleted {
			return InboxEvent{}, fmt.Errorf("%w: cannot cancel internal %s inbox event", ErrInvalidTransition, InboxEventTypeTaskCompleted)
		}
		if ev.Status == InboxEventStatusDiscarded {
			return ev, nil
		}
		if ev.Status != InboxEventStatusPending {
			return InboxEvent{}, ErrInvalidTransition
		}
		now := nowUTC()
		if err := execAffected(c, tx, `UPDATE event_inbox SET status = 'discarded', discarded_at = ?
			WHERE id = ? AND status = 'pending'`, formatTime(now), ev.ID); err != nil {
			return InboxEvent{}, err
		}
		ev.Status, ev.DiscardedAt = InboxEventStatusDiscarded, &now
		canceled = true
		return ev, nil
	})
	if err != nil {
		return InboxEvent{}, false, err
	}
	return ev, canceled, nil
}

// InboxExpediteResult identifies the active Run to interrupt after commit and
// the events whose run bindings changed in the transaction.
type InboxExpediteResult struct {
	Event          InboxEvent
	InterruptRunID string
	DetachedIDs    []string
}

// ExpediteInboxParams captures the slot state under the Runtime lock. Only
// ActiveRunID can be interrupted. AbortingRunID retains its pending steers
// for terminal cleanup. Both IDs are empty for an idle or completing slot.
type ExpediteInboxParams struct {
	EventID       string
	ActiveRunID   string
	AbortingRunID string
}

// ExpediteInboxEvent preserves FIFO order and detaches pending steers before
// Runtime cancels the active Run.
func (s *Store) ExpediteInboxEvent(ctx context.Context, p ExpediteInboxParams) (InboxExpediteResult, error) {
	return withTxVal(ctx, s, func(c context.Context, tx *sql.Tx) (InboxExpediteResult, error) {
		ev, err := queryOne(c, tx, `SELECT `+inboxCols+` FROM event_inbox WHERE id = ?`, scanInboxEvent, p.EventID)
		if err != nil {
			return InboxExpediteResult{}, err
		}
		if ev.Type == InboxEventTypeTaskCompleted {
			return InboxExpediteResult{}, fmt.Errorf("%w: cannot expedite internal %s inbox event", ErrInvalidTransition, InboxEventTypeTaskCompleted)
		}
		if ev.Status == InboxEventStatusDiscarded ||
			(ev.Status == InboxEventStatusPending && p.AbortingRunID != "" && ev.RunID == p.AbortingRunID) {
			return InboxExpediteResult{}, ErrInvalidTransition
		}
		var paused, archived, expedited bool
		if err := tx.QueryRowContext(c, `SELECT s.paused, s.archived_at IS NOT NULL, e.expedited FROM sessions s
			JOIN event_inbox e ON e.session_id = s.id WHERE e.id = ?`, ev.ID).Scan(&paused, &archived, &expedited); err != nil {
			return InboxExpediteResult{}, err
		}
		if paused {
			return InboxExpediteResult{}, fmt.Errorf("%w: session %s is paused", ErrConflict, ev.SessionID)
		}
		if archived && ev.Status == InboxEventStatusPending {
			return InboxExpediteResult{}, fmt.Errorf("%w: session %s is archived", ErrConflict, ev.SessionID)
		}
		out := InboxExpediteResult{Event: ev}
		if ev.Status == InboxEventStatusClaimed || expedited {
			return out, nil
		}
		if err := execAffected(c, tx, `UPDATE event_inbox SET expedited = 1 WHERE id = ? AND status = 'pending'`, ev.ID); err != nil {
			return InboxExpediteResult{}, err
		}
		out.InterruptRunID = p.ActiveRunID
		out.DetachedIDs, err = listRows(c, tx, `UPDATE event_inbox SET run_id = NULL
			WHERE session_id = ? AND claimed_at IS NULL AND status = 'pending' AND run_id IS NOT NULL
			AND (id = ? OR (type = 'steer' AND run_id = ?)) RETURNING id`,
			func(row rowScanner) (string, error) {
				var id string
				err := row.Scan(&id)
				return id, err
			}, ev.SessionID, ev.ID, p.ActiveRunID)
		if err != nil {
			return InboxExpediteResult{}, err
		}
		out.Event.RunID = ""
		return out, nil
	})
}
