package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/wax0629/eri/pkg/core/model"
)

const inboxCols = `id, idempotency_key, session_id, type, payload_json, status, run_id, claimed_at, discarded_at, created_at`

// EnqueueEvent idempotently inserts an inbox event keyed by IdempotencyKey.
// Returns (event, true, nil) on insert, (existing, false, nil) on duplicate IdempotencyKey within
// the same session, or ErrConflict if IdempotencyKey collides across sessions.
func (s *Store) EnqueueEvent(ctx context.Context, ev InboxEvent) (InboxEvent, bool, error) {
	if ev.IdempotencyKey == "" || ev.SessionID == "" || ev.Type == "" {
		return InboxEvent{}, false, fmt.Errorf("%w: idempotency_key, session_id, and type are required", ErrInvalidInput)
	}
	id, err := resolveID(ev.ID, IDPrefixEvent)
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
			`INSERT INTO event_inbox (`+inboxCols+`) VALUES (?, ?, ?, ?, ?, 'pending', NULL, NULL, NULL, ?) ON CONFLICT(idempotency_key) DO NOTHING`,
			id, ev.IdempotencyKey, ev.SessionID, ev.Type, payloadRaw, formatTime(now),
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
					ID: id, IdempotencyKey: ev.IdempotencyKey, SessionID: ev.SessionID, Type: ev.Type,
					Payload: json.RawMessage(payloadRaw), Status: InboxEventStatusPending, CreatedAt: now,
				},
				inserted: true,
			}, nil
		}
		stored, err := queryOne(c, tx, `SELECT `+inboxCols+` FROM event_inbox WHERE idempotency_key = ?`, scanInboxEvent, ev.IdempotencyKey)
		if err != nil {
			return enqueueOut{}, err
		}
		if stored.SessionID != ev.SessionID {
			return enqueueOut{}, fmt.Errorf("%w: idempotency_key %q already bound to session %s", ErrConflict, ev.IdempotencyKey, stored.SessionID)
		}
		return enqueueOut{ev: stored, inserted: false}, nil
	})
	return res.ev, res.inserted, err
}

// GetEvent loads an InboxEvent by its IdempotencyKey, returning ErrNotFound when absent.
func (s *Store) GetEvent(ctx context.Context, idempotencyKey string) (InboxEvent, error) {
	return readOne(ctx, s, `SELECT `+inboxCols+` FROM event_inbox WHERE idempotency_key = ?`, scanInboxEvent, idempotencyKey)
}

// ListPendingEvents returns unclaimed, undiscarded events in FIFO order, optionally filtered by sessionID.
func (s *Store) ListPendingEvents(ctx context.Context, sessionID string) ([]InboxEvent, error) {
	if sessionID == "" {
		return readList(ctx, s, `SELECT `+inboxCols+` FROM event_inbox WHERE status = 'pending' AND claimed_at IS NULL ORDER BY created_at ASC, rowid ASC`, scanInboxEvent)
	}
	return readList(ctx, s, `SELECT `+inboxCols+` FROM event_inbox WHERE session_id = ? AND status = 'pending' AND claimed_at IS NULL ORDER BY created_at ASC, rowid ASC`, scanInboxEvent, sessionID)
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
		if sess.ArchivedAt != nil {
			return nil, fmt.Errorf("%w: session %s is archived", ErrConflict, sessionID)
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
			`SELECT `+inboxCols+` FROM event_inbox WHERE session_id = ? AND status = 'pending' AND claimed_at IS NULL ORDER BY created_at ASC, rowid ASC LIMIT ?`,
			scanInboxEvent, sessionID, limit,
		)
		if err != nil {
			return nil, err
		}
		now := nowUTC()
		nowStr := formatTime(now)
		claimed := make([]InboxEvent, 0, len(pending))
		for _, ev := range pending {
			if err := execAffected(c, tx, `UPDATE event_inbox SET status = 'claimed', run_id = ?, claimed_at = ? WHERE id = ? AND status = 'pending' AND claimed_at IS NULL`, runID, nowStr, ev.ID); err != nil {
				return nil, err
			}
			ev.Status, ev.RunID, ev.ClaimedAt = InboxEventStatusClaimed, runID, &now
			claimed = append(claimed, ev)
		}
		return claimed, nil
	})
}

// ClaimNextRunnableSession atomically picks the oldest unclaimed event whose session is active
// (unpaused, unarchived) and has no active run, creates a running Run (epoch 1), and claims that event.
func (s *Store) ClaimNextRunnableSession(ctx context.Context, toolProfile string) (*ClaimedSessionRun, error) {
	batch, err := s.ClaimNextRunnableSessionBatch(ctx, ClaimSessionBatchParams{
		ToolProfile:   toolProfile,
		CoalesceLimit: 1,
	})
	if err != nil || batch == nil {
		return nil, err
	}
	return &ClaimedSessionRun{
		Run:   batch.Run,
		Event: batch.Events[0],
	}, nil
}

// ClaimNextRunnableSessionBatch atomically selects the runnable session with the globally oldest
// pending inbox event (preserving global FIFO without scanning paused session backlogs), creates a
// running Run (epoch 1), claims up to CoalesceLimit pending events for that session, and—when
// BuildMessage is provided—persists the initial run-scoped messages in the same SQLite transaction.
//
// When no runnable event exists, it returns (nil, nil) after a read-only check without acquiring
// the store write lock.
func (s *Store) ClaimNextRunnableSessionBatch(ctx context.Context, p ClaimSessionBatchParams) (*ClaimedSessionBatch, error) {
	toolProfile := p.ToolProfile
	if toolProfile == "" {
		toolProfile = "full"
	}
	limit := p.CoalesceLimit
	if limit < 1 {
		limit = 1
	}

	c := ctxOrBG(ctx)
	var hasCandidate bool
	if err := s.WithReadTx(c, func(tx *sql.Tx) error {
		_, found, err := findOldestRunnableEventTx(c, tx)
		hasCandidate = found
		return err
	}); err != nil {
		return nil, err
	}
	if !hasCandidate {
		return nil, nil
	}

	return withTxVal(c, s, func(c context.Context, tx *sql.Tx) (*ClaimedSessionBatch, error) {
		head, found, err := findOldestRunnableEventTx(c, tx)
		if err != nil {
			return nil, err
		}
		if !found {
			return nil, nil
		}

		pending, err := listRows(c, tx,
			`SELECT `+inboxCols+` FROM event_inbox
			 WHERE session_id = ? AND claimed_at IS NULL AND status = 'pending'
			 ORDER BY created_at ASC, rowid ASC LIMIT ?`,
			scanInboxEvent, head.SessionID, limit,
		)
		if err != nil {
			return nil, err
		}
		if len(pending) == 0 {
			return nil, nil
		}

		runID, err := resolveID("", IDPrefixRun)
		if err != nil {
			return nil, err
		}
		now := nowUTC()
		nowStr := formatTime(now)
		startedAt := now
		usage := model.NewUsageSummary()
		usageRaw, err := marshalJSONField("usage_total", usage)
		if err != nil {
			return nil, err
		}
		if err := execSQL(c, tx,
			`INSERT INTO runs (`+runCols+`) VALUES (?, ?, NULL, ?, 'running', 0, 1, '', '', ?, '{}', ?, ?, ?, NULL)`,
			runID, head.SessionID, toolProfile, usageRaw, nowStr, nowStr, nowStr,
		); err != nil {
			return nil, err
		}

		claimed := make([]InboxEvent, 0, len(pending))
		for _, ev := range pending {
			if err := execAffected(c, tx,
				`UPDATE event_inbox SET status = 'claimed', run_id = ?, claimed_at = ?
				 WHERE id = ? AND status = 'pending' AND claimed_at IS NULL`,
				runID, nowStr, ev.ID,
			); err != nil {
				return nil, err
			}
			ev.Status, ev.RunID, ev.ClaimedAt = InboxEventStatusClaimed, runID, &now
			claimed = append(claimed, ev)
		}

		var persisted []StoredMessage
		if p.BuildMessage != nil {
			persisted = make([]StoredMessage, 0, len(claimed))
			for _, ev := range claimed {
				msg, err := p.BuildMessage(ev)
				if err != nil {
					return nil, err
				}
				if msg.SessionID != "" && msg.SessionID != head.SessionID {
					return nil, fmt.Errorf("%w: message session %s does not match run session %s", ErrInvalidInput, msg.SessionID, head.SessionID)
				}
				if msg.RunID != "" && msg.RunID != runID {
					return nil, fmt.Errorf("%w: message run %s does not match run %s", ErrInvalidInput, msg.RunID, runID)
				}
				msg.SessionID = head.SessionID
				msg.RunID = runID
				stored, err := appendMessageTx(c, tx, msg)
				if err != nil {
					return nil, err
				}
				persisted = append(persisted, stored)
			}
		}

		return &ClaimedSessionBatch{
			Run: Run{
				ID: runID, SessionID: head.SessionID, ToolProfile: toolProfile, Status: RunStatusRunning,
				Epoch: 1, UsageTotal: usage, Metadata: json.RawMessage("{}"),
				StartedAt: &startedAt, CreatedAt: now, UpdatedAt: now,
			},
			Events:   claimed,
			Messages: persisted,
		}, nil
	})
}

type runnableEventCandidate struct {
	event      InboxEvent
	createdRaw string
	rowID      int64
}

// findOldestRunnableEventTx selects runnable sessions first and inspects only each session's
// head pending event via idx_event_inbox_pending(session_id, claimed_at, created_at), avoiding
// scans over large paused-session backlogs while preserving exact global FIFO ordering.
func findOldestRunnableEventTx(ctx context.Context, tx *sql.Tx) (InboxEvent, bool, error) {
	sessionIDs, err := listRows(ctx, tx,
		`SELECT s.id FROM sessions s
		 WHERE s.paused = 0 AND s.archived_at IS NULL
		   AND NOT EXISTS (SELECT 1 FROM runs r WHERE r.session_id = s.id AND r.status IN ('queued', 'running'))`,
		func(s rowScanner) (string, error) {
			var id string
			return id, s.Scan(&id)
		},
	)
	if err != nil {
		return InboxEvent{}, false, err
	}
	var best *runnableEventCandidate
	for _, sid := range sessionIDs {
		cand, err := queryOne(ctx, tx,
			`SELECT rowid, created_at, `+inboxCols+` FROM event_inbox
			 WHERE session_id = ? AND claimed_at IS NULL AND status = 'pending'
			 ORDER BY created_at ASC, rowid ASC LIMIT 1`,
			scanRunnableCandidate, sid,
		)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return InboxEvent{}, false, err
		}
		if best == nil || cand.createdRaw < best.createdRaw || (cand.createdRaw == best.createdRaw && cand.rowID < best.rowID) {
			c := cand
			best = &c
		}
	}
	if best == nil {
		return InboxEvent{}, false, nil
	}
	return best.event, true, nil
}

func scanRunnableCandidate(s rowScanner) (runnableEventCandidate, error) {
	var cand runnableEventCandidate
	var ev InboxEvent
	var payloadRaw, statusStr, created string
	var runID, claimedAt, discardedAt sql.NullString
	if err := s.Scan(
		&cand.rowID, &cand.createdRaw,
		&ev.ID, &ev.IdempotencyKey, &ev.SessionID, &ev.Type, &payloadRaw, &statusStr, &runID, &claimedAt, &discardedAt, &created,
	); err != nil {
		return runnableEventCandidate{}, err
	}
	ev.Payload, ev.Status, ev.RunID = json.RawMessage(payloadRaw), InboxEventStatus(statusStr), runID.String
	var err error
	if ev.ClaimedAt, err = parseTimePtr(claimedAt); err != nil {
		return runnableEventCandidate{}, err
	}
	if ev.DiscardedAt, err = parseTimePtr(discardedAt); err != nil {
		return runnableEventCandidate{}, err
	}
	if ev.CreatedAt, err = parseTime(created); err != nil {
		return runnableEventCandidate{}, err
	}
	cand.event = ev
	return cand, nil
}

func discardPendingSteersTx(ctx context.Context, tx *sql.Tx, sessionID, runID, nowStr string) (int64, error) {
	res, err := tx.ExecContext(ctx,
		`UPDATE event_inbox SET status = 'discarded', discarded_at = ?, run_id = ?
		 WHERE session_id = ? AND type = 'steer' AND status = 'pending' AND claimed_at IS NULL`,
		nowStr, nullString(runID), sessionID,
	)
	if err != nil {
		return 0, mapSQLiteErr(err)
	}
	return res.RowsAffected()
}

func scanInboxEvent(s rowScanner) (InboxEvent, error) {
	var ev InboxEvent
	var payloadRaw, statusStr, created string
	var runID, claimedAt, discardedAt sql.NullString
	if err := s.Scan(&ev.ID, &ev.IdempotencyKey, &ev.SessionID, &ev.Type, &payloadRaw, &statusStr, &runID, &claimedAt, &discardedAt, &created); err != nil {
		return InboxEvent{}, err
	}
	ev.Payload, ev.Status, ev.RunID = json.RawMessage(payloadRaw), InboxEventStatus(statusStr), runID.String
	var err error
	if ev.ClaimedAt, err = parseTimePtr(claimedAt); err != nil {
		return InboxEvent{}, err
	}
	if ev.DiscardedAt, err = parseTimePtr(discardedAt); err != nil {
		return InboxEvent{}, err
	}
	ev.CreatedAt, err = parseTime(created)
	return ev, err
}
