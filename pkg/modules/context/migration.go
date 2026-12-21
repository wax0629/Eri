package context

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
)

const (
	// MigrationNamespace is the SQLite schema_migrations namespace owned by pkg/modules/context.
	MigrationNamespace = "context"
	// IDPrefixCompaction is the resource ID prefix for persisted compaction records ("cmp_<24hex>").
	IDPrefixCompaction = "cmp"

	fixedRFC3339NanoUTC = "2006-01-02T15:04:05.000000000Z"
	compactionCols      = `id, session_id, up_to_seq, parent_compaction_id, summary_text,
		summary_tokens, budget_tokens, source_estimated_tokens, provider, wire_api, model, metadata_json, created_at`
)

var contextMigrations = []string{
	`CREATE TABLE IF NOT EXISTS context_mask_state (
		session_id       TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
		masked_up_to_seq INTEGER NOT NULL DEFAULT 0 CHECK (masked_up_to_seq >= 0),
		updated_at       TEXT NOT NULL
	);
	CREATE TRIGGER IF NOT EXISTS trg_context_mask_state_monotonic
	BEFORE UPDATE ON context_mask_state
	WHEN NEW.masked_up_to_seq < OLD.masked_up_to_seq
	BEGIN SELECT RAISE(ABORT, 'context masked_up_to_seq must be monotonic'); END;

	CREATE TABLE IF NOT EXISTS context_compactions (
		id                      TEXT PRIMARY KEY,
		session_id              TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
		up_to_seq               INTEGER NOT NULL CHECK (up_to_seq > 0),
		parent_compaction_id    TEXT NOT NULL DEFAULT '',
		summary_text            TEXT NOT NULL,
		summary_tokens          INTEGER NOT NULL DEFAULT 0 CHECK (summary_tokens >= 0),
		budget_tokens           INTEGER NOT NULL DEFAULT 0 CHECK (budget_tokens >= 0),
		source_estimated_tokens INTEGER NOT NULL DEFAULT 0 CHECK (source_estimated_tokens >= 0),
		provider                TEXT NOT NULL DEFAULT '',
		wire_api                TEXT NOT NULL DEFAULT '',
		model                   TEXT NOT NULL DEFAULT '',
		metadata_json           TEXT NOT NULL DEFAULT '{}',
		created_at              TEXT NOT NULL
	);
	CREATE INDEX IF NOT EXISTS idx_context_compactions_session_seq
		ON context_compactions(session_id, up_to_seq, created_at, id);
	CREATE TRIGGER IF NOT EXISTS trg_context_compactions_immutable
	BEFORE UPDATE ON context_compactions
	BEGIN SELECT RAISE(ABORT, 'context compactions are immutable'); END;`,
}

// MaskState records the persisted monotonic Tier 1 observation masking watermark for a session.
type MaskState struct {
	SessionID     string
	MaskedUpToSeq int64
	UpdatedAt     time.Time
}

// CompactionRecord stores an immutable Tier 2 anchored compaction summary anchored at UpToSeq.
type CompactionRecord struct {
	ID, SessionID, ParentCompactionID, SummaryText, Provider, Model string
	UpToSeq, SummaryTokens, BudgetTokens, SourceEstimatedTokens     int64
	WireAPI                                                         model.WireAPI
	Metadata                                                        json.RawMessage
	CreatedAt                                                       time.Time
}

// Migrations returns a defensive copy of the versioned SQLite migrations owned by pkg/modules/context.
func Migrations() []string { return slices.Clone(contextMigrations) }

// RegisterMigrations idempotently applies pkg/modules/context SQLite migrations to st.
func RegisterMigrations(st *store.Store) error {
	if st == nil {
		return fmt.Errorf("%w: store is nil", ErrInvalidConfig)
	}
	return st.RegisterMigration(MigrationNamespace, contextMigrations)
}

func hasContextTables(ctx context.Context, st *store.Store) (bool, error) {
	var count int
	err := st.WithReadTx(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx,
			`SELECT COUNT(1) FROM sqlite_master WHERE type = 'table' AND name IN ('context_mask_state', 'context_compactions')`,
		).Scan(&count)
	})
	return count == 2, err
}

func loadMaskStateTx(ctx context.Context, tx *sql.Tx, sessionID string) (MaskState, error) {
	var (
		st         MaskState
		updatedRaw string
	)
	err := tx.QueryRowContext(ctx,
		`SELECT session_id, masked_up_to_seq, updated_at FROM context_mask_state WHERE session_id = ?`, sessionID,
	).Scan(&st.SessionID, &st.MaskedUpToSeq, &updatedRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return MaskState{SessionID: sessionID}, nil
	}
	if err != nil {
		return MaskState{}, err
	}
	t, err := time.Parse(time.RFC3339Nano, updatedRaw)
	if err != nil {
		return MaskState{}, fmt.Errorf("parse mask state updated_at %q: %w", updatedRaw, err)
	}
	st.UpdatedAt = t.UTC()
	return st, nil
}

func advanceMaskWatermarkTx(ctx context.Context, tx *sql.Tx, sessionID string, upToSeq int64, now time.Time) (MaskState, error) {
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO context_mask_state (session_id, masked_up_to_seq, updated_at) VALUES (?, ?, ?)
		 ON CONFLICT(session_id) DO UPDATE SET
		   masked_up_to_seq = excluded.masked_up_to_seq,
		   updated_at = excluded.updated_at
		 WHERE excluded.masked_up_to_seq > context_mask_state.masked_up_to_seq`,
		sessionID, upToSeq, now.UTC().Format(fixedRFC3339NanoUTC),
	); err != nil {
		return MaskState{}, err
	}
	return loadMaskStateTx(ctx, tx, sessionID)
}

func scanCompaction(scan func(dest ...any) error) (CompactionRecord, error) {
	var (
		rec                          CompactionRecord
		wireStr, metaRaw, createdRaw string
	)
	if err := scan(
		&rec.ID, &rec.SessionID, &rec.UpToSeq, &rec.ParentCompactionID, &rec.SummaryText,
		&rec.SummaryTokens, &rec.BudgetTokens, &rec.SourceEstimatedTokens,
		&rec.Provider, &wireStr, &rec.Model, &metaRaw, &createdRaw,
	); err != nil {
		return CompactionRecord{}, err
	}
	rec.WireAPI, rec.Metadata = model.WireAPI(wireStr), json.RawMessage(metaRaw)
	t, err := time.Parse(time.RFC3339Nano, createdRaw)
	if err != nil {
		return CompactionRecord{}, fmt.Errorf("parse compaction created_at %q: %w", createdRaw, err)
	}
	rec.CreatedAt = t.UTC()
	return rec, nil
}

func insertCompactionTx(ctx context.Context, tx *sql.Tx, rec CompactionRecord, now time.Time) (CompactionRecord, error) {
	rec.SessionID = strings.TrimSpace(rec.SessionID)
	if rec.SessionID == "" || rec.UpToSeq <= 0 || strings.TrimSpace(rec.SummaryText) == "" ||
		rec.SummaryTokens < 0 || rec.BudgetTokens < 0 || rec.SourceEstimatedTokens < 0 ||
		(rec.WireAPI != "" && !rec.WireAPI.IsValid()) {
		return CompactionRecord{}, fmt.Errorf("%w: invalid compaction record fields", ErrInvalidInput)
	}
	id := strings.TrimSpace(rec.ID)
	if id == "" {
		var err error
		if id, err = store.NewID(IDPrefixCompaction); err != nil {
			return CompactionRecord{}, err
		}
	} else if err := store.ValidateID(id, IDPrefixCompaction); err != nil {
		return CompactionRecord{}, fmt.Errorf("%w: %w", ErrInvalidInput, err)
	}
	metaStr := "{}"
	if trimmed := bytes.TrimSpace(rec.Metadata); len(trimmed) > 0 {
		if !json.Valid(trimmed) || trimmed[0] != '{' {
			return CompactionRecord{}, fmt.Errorf("%w: metadata must be a valid JSON object", ErrInvalidInput)
		}
		metaStr = string(trimmed)
	}
	created := rec.CreatedAt
	if created.IsZero() {
		created = now
	}
	created = created.UTC()
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO context_compactions (`+compactionCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, rec.SessionID, rec.UpToSeq, rec.ParentCompactionID, rec.SummaryText,
		rec.SummaryTokens, rec.BudgetTokens, rec.SourceEstimatedTokens,
		rec.Provider, string(rec.WireAPI), rec.Model, metaStr, created.Format(fixedRFC3339NanoUTC),
	); err != nil {
		return CompactionRecord{}, err
	}
	rec.ID, rec.Metadata, rec.CreatedAt = id, json.RawMessage(metaStr), created
	return rec, nil
}
