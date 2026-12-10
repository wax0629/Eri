package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/wax0629/eri/pkg/core/model"
)

const inboxCols = `id, event_id, session_id, type, payload_json, run_id, claimed_at, created_at`

// EnqueueEvent idempotently inserts an inbox event keyed by EventID.
// Returns (event, true, nil) on insert, (existing, false, nil) on duplicate EventID within the same
// session, or ErrConflict if EventID collides across sessions.
func (s *Store) EnqueueEvent(ctx context.Context, ev InboxEvent) (InboxEvent, bool, error) {
	if ev.EventID == "" || ev.SessionID == "" || ev.Type == "" {
		return InboxEvent{}, false, fmt.Errorf("%w: event_id, session_id, and type are required", ErrInvalidInput)
	}
	id, err := resolveID(ev.ID, "evt")
	if err != nil {
		return InboxEvent{}, false, err
	}
	payloadRaw, err := normalizeJSON(ev.Payload, "{}", false)
	if err != nil {
		return InboxEvent{}, false, err
	}
	type enqueueOut struct {
		ev       InboxEvent
		inserted bool
	}
	res, err := withTxVal(ctx, s, func(c context.Context, tx *sql.Tx) (enqueueOut, error) {
		now := nowUTC()
		r, err := tx.ExecContext(c,
			`INSERT INTO event_inbox (`+inboxCols+`) VALUES (?, ?, ?, ?, ?, NULL, NULL, ?) ON CONFLICT(event_id) DO NOTHING`,
			id, ev.EventID, ev.SessionID, ev.Type, payloadRaw, formatTime(now),
		)
		if err != nil {
			return enqueueOut{}, mapSQLiteErr(err)
		}
		n, err := r.RowsAffected()
		if err != nil {
			return enqueueOut{}, err
		}
		if n == 1 {
			return enqueueOut{
				ev: InboxEvent{
					ID: id, EventID: ev.EventID, SessionID: ev.SessionID, Type: ev.Type,
					Payload: json.RawMessage(payloadRaw), CreatedAt: now,
				},
				inserted: true,
			}, nil
		}
		stored, err := queryOne(c, tx, `SELECT `+inboxCols+` FROM event_inbox WHERE event_id = ?`, scanInboxEvent, ev.EventID)
		if err != nil {
			return enqueueOut{}, err
		}
		if stored.SessionID != ev.SessionID {
			return enqueueOut{}, fmt.Errorf("%w: event_id %q already bound to session %s", ErrConflict, ev.EventID, stored.SessionID)
		}
		return enqueueOut{ev: stored, inserted: false}, nil
	})
	return res.ev, res.inserted, err
}

// GetEvent loads an InboxEvent by its idempotency EventID, returning ErrNotFound when absent.
func (s *Store) GetEvent(ctx context.Context, eventID string) (InboxEvent, error) {
	return readOne(ctx, s, `SELECT `+inboxCols+` FROM event_inbox WHERE event_id = ?`, scanInboxEvent, eventID)
}

// ListPendingEvents returns unclaimed events in FIFO order, optionally filtered by sessionID.
func (s *Store) ListPendingEvents(ctx context.Context, sessionID string) ([]InboxEvent, error) {
	if sessionID == "" {
		return readList(ctx, s, `SELECT `+inboxCols+` FROM event_inbox WHERE claimed_at IS NULL ORDER BY created_at ASC, rowid ASC`, scanInboxEvent)
	}
	return readList(ctx, s, `SELECT `+inboxCols+` FROM event_inbox WHERE session_id = ? AND claimed_at IS NULL ORDER BY created_at ASC, rowid ASC`, scanInboxEvent, sessionID)
}

// ClaimSessionEvents atomically claims up to limit unclaimed events for sessionID onto runID.
func (s *Store) ClaimSessionEvents(ctx context.Context, sessionID, runID string, limit int) ([]InboxEvent, error) {
	if sessionID == "" || runID == "" || limit < 1 {
		return nil, fmt.Errorf("%w: session_id, run_id, and positive limit are required", ErrInvalidInput)
	}
	return withTxVal(ctx, s, func(c context.Context, tx *sql.Tx) ([]InboxEvent, error) {
		sess, err := queryOne(c, tx, `SELECT `+sessionCols+` FROM sessions WHERE id = ?`, scanSession, sessionID)
		if err != nil {
			return nil, err
		}
		if sess.Paused {
			return nil, fmt.Errorf("%w: session %s is paused", ErrConflict, sessionID)
		}
		run, err := queryOne(c, tx, `SELECT `+runCols+` FROM runs WHERE id = ?`, scanRun, runID)
		if err != nil {
			return nil, err
		}
		if run.SessionID != sessionID {
			return nil, fmt.Errorf("%w: run %s does not belong to session %s", ErrInvalidInput, runID, sessionID)
		}
		if run.Status.IsTerminal() {
			return nil, fmt.Errorf("%w: run %s is terminal (%s)", ErrInvalidTransition, runID, run.Status)
		}
		pending, err := listRows(c, tx,
			`SELECT `+inboxCols+` FROM event_inbox WHERE session_id = ? AND claimed_at IS NULL ORDER BY created_at ASC, rowid ASC LIMIT ?`,
			scanInboxEvent, sessionID, limit,
		)
		if err != nil {
			return nil, err
		}
		now := nowUTC()
		nowStr := formatTime(now)
		claimed := make([]InboxEvent, 0, len(pending))
		for _, ev := range pending {
			if err := execAffected(c, tx, `UPDATE event_inbox SET run_id = ?, claimed_at = ? WHERE id = ? AND claimed_at IS NULL`, runID, nowStr, ev.ID); err != nil {
				return nil, err
			}
			ev.RunID, ev.ClaimedAt = runID, &now
			claimed = append(claimed, ev)
		}
		return claimed, nil
	})
}

// ClaimNextRunnableSession atomically picks the oldest unclaimed event whose session is unpaused
// and has no active run, creates a running Run (epoch 1), and claims that event.
func (s *Store) ClaimNextRunnableSession(ctx context.Context, toolProfile string) (*ClaimedSessionRun, error) {
	if toolProfile == "" {
		toolProfile = "full"
	}
	return withTxVal(ctx, s, func(c context.Context, tx *sql.Tx) (*ClaimedSessionRun, error) {
		ev, err := queryOne(c, tx,
			`SELECT e.id, e.event_id, e.session_id, e.type, e.payload_json, e.run_id, e.claimed_at, e.created_at
			 FROM event_inbox e JOIN sessions s ON s.id = e.session_id
			 WHERE e.claimed_at IS NULL AND s.paused = 0
			   AND NOT EXISTS (SELECT 1 FROM runs r WHERE r.session_id = e.session_id AND r.status IN ('queued', 'running'))
			 ORDER BY e.created_at ASC, e.rowid ASC LIMIT 1`,
			scanInboxEvent,
		)
		if errors.Is(err, ErrNotFound) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		runID, err := resolveID("", "run")
		if err != nil {
			return nil, err
		}
		now := nowUTC()
		nowStr := formatTime(now)
		usage := model.NewUsageSummary()
		usageRaw, err := marshalJSONField("usage_total", usage)
		if err != nil {
			return nil, err
		}
		if err := execSQL(c, tx,
			`INSERT INTO runs (`+runCols+`) VALUES (?, ?, NULL, ?, 'running', 0, 1, '', '', ?, '{}', ?, ?, NULL)`,
			runID, ev.SessionID, toolProfile, usageRaw, nowStr, nowStr,
		); err != nil {
			return nil, err
		}
		if err := execAffected(c, tx, `UPDATE event_inbox SET run_id = ?, claimed_at = ? WHERE id = ? AND claimed_at IS NULL`, runID, nowStr, ev.ID); err != nil {
			return nil, err
		}
		ev.RunID, ev.ClaimedAt = runID, &now
		return &ClaimedSessionRun{
			Run: Run{
				ID: runID, SessionID: ev.SessionID, ToolProfile: toolProfile, Status: RunStatusRunning,
				Epoch: 1, UsageTotal: usage, Metadata: json.RawMessage("{}"), CreatedAt: now, UpdatedAt: now,
			},
			Event: ev,
		}, nil
	})
}

func scanInboxEvent(s rowScanner) (InboxEvent, error) {
	var ev InboxEvent
	var payloadRaw, created string
	var runID, claimedAt sql.NullString
	if err := s.Scan(&ev.ID, &ev.EventID, &ev.SessionID, &ev.Type, &payloadRaw, &runID, &claimedAt, &created); err != nil {
		return InboxEvent{}, err
	}
	ev.Payload, ev.RunID = json.RawMessage(payloadRaw), runID.String
	var err error
	if ev.ClaimedAt, err = parseTimePtr(claimedAt); err != nil {
		return InboxEvent{}, err
	}
	ev.CreatedAt, err = parseTime(created)
	return ev, err
}
