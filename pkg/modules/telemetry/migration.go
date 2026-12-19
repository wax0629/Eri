package telemetry

import (
	"fmt"
	"slices"

	"github.com/wax0629/eri/pkg/core/store"
)

var telemetryMigrations = []string{
	`CREATE TABLE IF NOT EXISTS telemetry_settings (
		key        TEXT PRIMARY KEY,
		value      TEXT NOT NULL,
		updated_at TEXT NOT NULL
	);

	CREATE TABLE IF NOT EXISTS telemetry_content_chunks (
		sha256           TEXT PRIMARY KEY CHECK (length(sha256) = 64),
		content_type     TEXT NOT NULL DEFAULT 'application/json',
		body             BLOB NOT NULL,
		byte_size        INTEGER NOT NULL CHECK (byte_size >= 0),
		estimated_tokens INTEGER NOT NULL CHECK (estimated_tokens >= 0),
		created_at       TEXT NOT NULL
	);
	CREATE TRIGGER IF NOT EXISTS trg_telemetry_content_chunks_immutable
	BEFORE UPDATE ON telemetry_content_chunks
	BEGIN SELECT RAISE(ABORT, 'telemetry content chunks are immutable'); END;

	CREATE TABLE IF NOT EXISTS telemetry_wire_calls (
		id                     TEXT PRIMARY KEY,
		capture_seq            INTEGER NOT NULL UNIQUE CHECK (capture_seq >= 1),
		session_id             TEXT NOT NULL DEFAULT '',
		run_id                 TEXT NOT NULL DEFAULT '',
		step_no                INTEGER NOT NULL DEFAULT 0 CHECK (step_no >= 0),
		purpose                TEXT NOT NULL DEFAULT 'main',
		attempt                INTEGER NOT NULL DEFAULT 1 CHECK (attempt >= 1),
		provider               TEXT NOT NULL DEFAULT '',
		wire_api               TEXT NOT NULL DEFAULT '',
		model                  TEXT NOT NULL DEFAULT '',
		method                 TEXT NOT NULL DEFAULT 'POST',
		url                    TEXT NOT NULL DEFAULT '',
		headers_json           TEXT NOT NULL DEFAULT '{}',
		redaction_notes_json   TEXT NOT NULL DEFAULT '[]',
		body_format            TEXT NOT NULL DEFAULT 'json_object',
		body_suffix            BLOB NOT NULL DEFAULT X'',
		body_sha256            TEXT NOT NULL DEFAULT '',
		body_bytes             INTEGER NOT NULL DEFAULT 0 CHECK (body_bytes >= 0),
		estimated_input_tokens INTEGER NOT NULL DEFAULT 0 CHECK (estimated_input_tokens >= 0),
		dedup_reused_blocks    INTEGER NOT NULL DEFAULT 0 CHECK (dedup_reused_blocks >= 0),
		dedup_total_blocks     INTEGER NOT NULL DEFAULT 0 CHECK (dedup_total_blocks >= 0),
		dedup_reused_bytes     INTEGER NOT NULL DEFAULT 0 CHECK (dedup_reused_bytes >= 0),
		manifest_version       INTEGER NOT NULL DEFAULT 1 CHECK (manifest_version >= 1),
		request_diff_json      TEXT NOT NULL DEFAULT '{}',
		metadata_json          TEXT NOT NULL DEFAULT '{}',
		created_at             TEXT NOT NULL
	);
	CREATE INDEX IF NOT EXISTS idx_telemetry_wire_calls_session
		ON telemetry_wire_calls(session_id, capture_seq);
	CREATE INDEX IF NOT EXISTS idx_telemetry_wire_calls_run_step
		ON telemetry_wire_calls(run_id, step_no, attempt, capture_seq);
	CREATE TRIGGER IF NOT EXISTS trg_telemetry_wire_calls_immutable
	BEFORE UPDATE ON telemetry_wire_calls
	BEGIN SELECT RAISE(ABORT, 'telemetry wire calls are immutable'); END;

	CREATE TABLE IF NOT EXISTS telemetry_manifest_blocks (
		call_id          TEXT NOT NULL REFERENCES telemetry_wire_calls(id) ON DELETE CASCADE,
		ordinal          INTEGER NOT NULL CHECK (ordinal >= 0),
		layer            INTEGER NOT NULL DEFAULT 0 CHECK (layer >= 0),
		kind             TEXT NOT NULL,
		field_path       TEXT NOT NULL DEFAULT '',
		label            TEXT NOT NULL DEFAULT '',
		version          INTEGER NOT NULL DEFAULT 1 CHECK (version >= 1),
		content_hash     TEXT NOT NULL REFERENCES telemetry_content_chunks(sha256) ON DELETE RESTRICT,
		byte_size        INTEGER NOT NULL CHECK (byte_size >= 0),
		estimated_tokens INTEGER NOT NULL CHECK (estimated_tokens >= 0),
		reused           INTEGER NOT NULL DEFAULT 0 CHECK (reused IN (0, 1)),
		prefix_bytes     BLOB NOT NULL DEFAULT X'',
		PRIMARY KEY (call_id, ordinal)
	);
	CREATE INDEX IF NOT EXISTS idx_telemetry_manifest_blocks_hash
		ON telemetry_manifest_blocks(content_hash);
	CREATE TRIGGER IF NOT EXISTS trg_telemetry_manifest_blocks_immutable
	BEFORE UPDATE ON telemetry_manifest_blocks
	BEGIN SELECT RAISE(ABORT, 'telemetry manifest blocks are immutable'); END;`,
}

// Migrations returns a defensive copy of the versioned SQLite migrations owned by telemetry.
// Callers may pass it directly to store.WithMigration(telemetry.MigrationNamespace, telemetry.Migrations()).
func Migrations() []string {
	return slices.Clone(telemetryMigrations)
}

// RegisterMigrations idempotently applies telemetry SQLite migrations to st.
func RegisterMigrations(st *store.Store) error {
	if st == nil {
		return fmt.Errorf("%w: store is nil", ErrInvalidConfig)
	}
	return st.RegisterMigration(MigrationNamespace, telemetryMigrations)
}
