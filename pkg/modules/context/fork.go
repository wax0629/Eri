package context

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/store"
)

// CapabilityModule is the canonical module capability identifier declared in Runtime.Capabilities.
const CapabilityModule = "pkg/modules/context"

// ModuleOption returns a core.Option that registers context SQLite migrations (for writable stores),
// transactional ForkHook, Engine as a core.ContextHook, and the "pkg/modules/context" capability.
func ModuleOption(eng *Engine) core.Option {
	return func(cfg *core.Config) error {
		if eng == nil || eng.store == nil {
			return fmt.Errorf("%w: context engine is nil", ErrInvalidConfig)
		}
		opts := make([]core.Option, 0, 4)
		if !eng.store.ReadOnly() {
			opts = append(opts,
				core.WithStoreMigration(MigrationNamespace, Migrations()),
				core.WithForkHook(eng.ForkHook()),
			)
		}
		opts = append(opts,
			core.WithContextHooks(eng),
			core.WithCapability(core.CapabilityRegistration{Module: CapabilityModule, Close: eng.Close}),
		)
		for _, opt := range opts {
			if err := opt(cfg); err != nil {
				return err
			}
		}
		return nil
	}
}

// ForkHook returns a store.ForkHook that atomically copies bounded Tier 1 masking state
// (masked_up_to_seq = min(parent, ev.UpToSeq)) and anchored Tier 2 compaction summaries
// (up_to_seq <= ev.UpToSeq) inside Store.ForkSession's SQLite transaction.
func (e *Engine) ForkHook() store.ForkHook {
	return func(ctx context.Context, tx *sql.Tx, ev store.ForkSessionEvent) error {
		if ev.UpToSeq <= 0 || ev.SourceSessionID == "" || ev.NewSessionID == "" {
			return nil
		}
		c := ctxOrBG(ctx)
		if err := copyForkMaskStateTx(c, tx, ev, e.clock()); err != nil {
			return err
		}
		return copyForkCompactionsTx(c, tx, ev)
	}
}

func copyForkMaskStateTx(ctx context.Context, tx *sql.Tx, ev store.ForkSessionEvent, now string) error {
	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM context_mask_state WHERE session_id = ?`, ev.NewSessionID).Scan(&exists); err != nil || exists > 0 {
		return err
	}
	srcMask, err := loadMaskStateTx(ctx, tx, ev.SourceSessionID)
	if err != nil {
		return err
	}
	childWatermark := min(srcMask.MaskedUpToSeq, ev.UpToSeq)

	var lastL1Hash string
	if qErr := tx.QueryRowContext(ctx,
		`SELECT layer1_hash FROM context_layer1_events WHERE session_id = ? AND at_session_seq <= ?
		 ORDER BY at_session_seq DESC, id DESC LIMIT 1`, ev.SourceSessionID, ev.UpToSeq,
	).Scan(&lastL1Hash); qErr != nil && !errors.Is(qErr, sql.ErrNoRows) {
		return qErr
	}
	if childWatermark > 0 || lastL1Hash != "" {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO context_mask_state (session_id, masked_up_to_seq, last_layer1_hash, updated_at) VALUES (?, ?, ?, ?)`,
			ev.NewSessionID, childWatermark, lastL1Hash, now,
		); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO context_layer1_events (session_id, layer1_hash, layer1_tokens, at_session_seq, created_at)
		 SELECT ?, layer1_hash, layer1_tokens, at_session_seq, created_at
		 FROM context_layer1_events WHERE session_id = ? AND at_session_seq <= ?
		 ORDER BY at_session_seq ASC, id ASC`,
		ev.NewSessionID, ev.SourceSessionID, ev.UpToSeq,
	); err != nil {
		return err
	}
	if childWatermark <= 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO context_mask_events (session_id, masked_up_to_seq, at_session_seq, created_at)
		 SELECT ?, MIN(masked_up_to_seq, ?), at_session_seq, created_at
		 FROM context_mask_events WHERE session_id = ? AND at_session_seq <= ? AND MIN(masked_up_to_seq, ?) > 0
		 ORDER BY at_session_seq ASC, id ASC`,
		ev.NewSessionID, childWatermark, ev.SourceSessionID, ev.UpToSeq, childWatermark,
	); err != nil {
		return err
	}
	var maxCopiedMask int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(masked_up_to_seq), 0) FROM context_mask_events WHERE session_id = ?`, ev.NewSessionID).Scan(&maxCopiedMask); err != nil {
		return err
	}
	// If parent masked seq <= ev.UpToSeq only after ev.UpToSeq, anchor the synthetic event at ev.UpToSeq
	// so inherited anchors with seq <= ev.UpToSeq do not treat that masking as pre-anchor.
	if maxCopiedMask < childWatermark {
		_, err = tx.ExecContext(ctx,
			`INSERT INTO context_mask_events (session_id, masked_up_to_seq, at_session_seq, created_at) VALUES (?, ?, ?, ?)`,
			ev.NewSessionID, childWatermark, ev.UpToSeq, now,
		)
	}
	return err
}

func copyForkCompactionsTx(ctx context.Context, tx *sql.Tx, ev store.ForkSessionEvent) error {
	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM context_compactions WHERE session_id = ?`, ev.NewSessionID).Scan(&exists); err != nil || exists > 0 {
		return err
	}
	records, err := loadCompactionsUpToTx(ctx, tx, ev.SourceSessionID, ev.UpToSeq)
	if err != nil {
		return err
	}
	idMap := make(map[string]string, len(records))
	for _, src := range records {
		child := src
		child.ID, child.SessionID, child.ParentCompactionID = "", ev.NewSessionID, idMap[src.ParentCompactionID]
		// Clamp or backfill at_session_seq <= ev.UpToSeq so ForkSession's rewritten message timestamps
		// neither resurrect pre-compaction anchors in the protected tail nor invalidate new child messages.
		atSeq := parseCompactionMetadata(src.Metadata).AtSessionSeq
		if atSeq <= 0 && !src.CreatedAt.IsZero() {
			if err := tx.QueryRowContext(ctx,
				`SELECT COALESCE(MAX(seq), 0) FROM messages WHERE session_id = ? AND seq <= ? AND created_at <= ?`,
				ev.SourceSessionID, ev.UpToSeq, src.CreatedAt.UTC().Format(fixedRFC3339NanoUTC),
			).Scan(&atSeq); err != nil {
				return err
			}
		}
		if atSeq > 0 {
			meta, err := withCompactionAtSessionSeq(src.Metadata, min(atSeq, ev.UpToSeq))
			if err != nil {
				return err
			}
			child.Metadata = meta
		}
		saved, err := insertCompactionTx(ctx, tx, child, src.CreatedAt)
		if err != nil {
			return err
		}
		idMap[src.ID] = saved.ID
	}
	return nil
}

func withCompactionAtSessionSeq(raw json.RawMessage, atSeq int64) (json.RawMessage, error) {
	m := map[string]any{}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &m); err != nil {
			return raw, err
		}
	}
	m["at_session_seq"] = atSeq
	return json.Marshal(m)
}

func loadCompactionsUpToTx(ctx context.Context, tx *sql.Tx, sessionID string, upToSeq int64) ([]CompactionRecord, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT `+compactionCols+` FROM context_compactions WHERE session_id = ? AND up_to_seq <= ?
		 ORDER BY up_to_seq ASC, created_at ASC, id ASC`, sessionID, upToSeq,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var records []CompactionRecord
	for rows.Next() {
		rec, sErr := scanCompaction(rows.Scan)
		if sErr != nil {
			return nil, sErr
		}
		records = append(records, rec)
	}
	return records, rows.Err()
}
