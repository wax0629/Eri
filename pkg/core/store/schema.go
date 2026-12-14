package store

const coreMigrationNamespace = "core"

const schemaMigrationsTableSQL = `
CREATE TABLE IF NOT EXISTS schema_migrations (
	namespace  TEXT NOT NULL,
	version    INTEGER NOT NULL,
	checksum   TEXT NOT NULL,
	applied_at TEXT NOT NULL,
	PRIMARY KEY (namespace, version)
);`

var coreMigrations = []string{
	`CREATE TABLE IF NOT EXISTS projects (
		id TEXT PRIMARY KEY, name TEXT NOT NULL, repo_ref TEXT NOT NULL DEFAULT '',
		metadata_json TEXT NOT NULL DEFAULT '{}', created_at TEXT NOT NULL, updated_at TEXT NOT NULL
	);
	CREATE TABLE IF NOT EXISTS sessions (
		id TEXT PRIMARY KEY,
		project_id TEXT REFERENCES projects(id) ON DELETE SET NULL,
		parent_session_id TEXT REFERENCES sessions(id) ON DELETE SET NULL,
		forked_up_to_seq INTEGER NOT NULL DEFAULT 0 CHECK (forked_up_to_seq >= 0),
		title TEXT NOT NULL DEFAULT '', active_model TEXT NOT NULL DEFAULT '',
		paused INTEGER NOT NULL DEFAULT 0 CHECK (paused IN (0, 1)),
		archived_at TEXT,
		version INTEGER NOT NULL DEFAULT 1 CHECK (version >= 1),
		metadata_json TEXT NOT NULL DEFAULT '{}', created_at TEXT NOT NULL, updated_at TEXT NOT NULL
	);
	CREATE INDEX IF NOT EXISTS idx_sessions_project ON sessions(project_id, archived_at, updated_at);
	CREATE TABLE IF NOT EXISTS runs (
		id TEXT PRIMARY KEY,
		session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
		parent_run_id TEXT REFERENCES runs(id) ON DELETE SET NULL,
		tool_profile TEXT NOT NULL DEFAULT 'full',
		status TEXT NOT NULL CHECK (status IN ('queued', 'running', 'completed', 'aborted', 'failed')),
		current_step INTEGER NOT NULL DEFAULT 0 CHECK (current_step >= 0),
		epoch INTEGER NOT NULL DEFAULT 0 CHECK (epoch >= 0),
		stop_reason TEXT NOT NULL DEFAULT '', error_message TEXT NOT NULL DEFAULT '',
		usage_total_json TEXT NOT NULL DEFAULT '{}', metadata_json TEXT NOT NULL DEFAULT '{}',
		started_at TEXT, created_at TEXT NOT NULL, updated_at TEXT NOT NULL, finished_at TEXT
	);
	CREATE INDEX IF NOT EXISTS idx_runs_session_status ON runs(session_id, status, created_at);
	CREATE UNIQUE INDEX IF NOT EXISTS idx_runs_one_running_per_session ON runs(session_id) WHERE status = 'running';
	CREATE TRIGGER IF NOT EXISTS trg_runs_monotonic_epoch
	BEFORE UPDATE ON runs WHEN NEW.epoch < OLD.epoch
	BEGIN SELECT RAISE(ABORT, 'run epoch must be monotonic'); END;
	CREATE TABLE IF NOT EXISTS messages (
		id TEXT PRIMARY KEY,
		session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
		seq INTEGER NOT NULL CHECK (seq > 0),
		run_id TEXT REFERENCES runs(id) ON DELETE SET NULL,
		step_no INTEGER NOT NULL DEFAULT 0 CHECK (step_no >= 0),
		role TEXT NOT NULL CHECK (role IN ('user', 'assistant', 'tool_result')),
		content_json TEXT NOT NULL,
		provider TEXT NOT NULL DEFAULT '', wire_api TEXT NOT NULL DEFAULT '', model TEXT NOT NULL DEFAULT '',
		thinking_level TEXT NOT NULL DEFAULT '', stop_reason TEXT NOT NULL DEFAULT '', error_message TEXT NOT NULL DEFAULT '',
		usage_json TEXT, cost_usd REAL,
		cost_status TEXT NOT NULL DEFAULT 'unknown' CHECK (cost_status IN ('exact', 'estimated', 'unknown')),
		metadata_json TEXT NOT NULL DEFAULT '{}', created_at TEXT NOT NULL,
		UNIQUE (session_id, seq),
		CHECK ((cost_status = 'unknown' AND cost_usd IS NULL) OR (cost_status IN ('exact', 'estimated') AND cost_usd IS NOT NULL AND cost_usd >= 0))
	);
	CREATE INDEX IF NOT EXISTS idx_messages_session_run_step ON messages(session_id, run_id, step_no, seq);
	CREATE TRIGGER IF NOT EXISTS trg_messages_immutable
	BEFORE UPDATE ON messages BEGIN SELECT RAISE(ABORT, 'messages are immutable'); END;
	CREATE TABLE IF NOT EXISTS actions (
		id TEXT PRIMARY KEY,
		run_id TEXT NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
		session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
		message_id TEXT NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
		step_no INTEGER NOT NULL CHECK (step_no >= 0), action_index INTEGER NOT NULL CHECK (action_index >= 0),
		tool_use_id TEXT NOT NULL, tool_name TEXT NOT NULL, resolved_target TEXT NOT NULL DEFAULT '',
		args_json TEXT NOT NULL DEFAULT '{}', side_effect INTEGER NOT NULL CHECK (side_effect IN (0, 1)),
		state TEXT NOT NULL CHECK (state IN ('pending', 'running', 'ACCEPTED', 'BLOCKED', 'UNKNOWN')),
		result_summary TEXT NOT NULL DEFAULT '', error_message TEXT NOT NULL DEFAULT '',
		blob_path TEXT NOT NULL DEFAULT '', edit_diff_ref TEXT NOT NULL DEFAULT '',
		started_at TEXT, finished_at TEXT, created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
		UNIQUE (run_id, step_no, action_index),
		UNIQUE (message_id, tool_use_id)
	);
	CREATE TRIGGER IF NOT EXISTS trg_actions_immutable_snapshot
	BEFORE UPDATE ON actions
	WHEN NEW.run_id != OLD.run_id OR NEW.session_id != OLD.session_id OR NEW.message_id != OLD.message_id
		OR NEW.step_no != OLD.step_no OR NEW.action_index != OLD.action_index OR NEW.tool_use_id != OLD.tool_use_id
		OR NEW.tool_name != OLD.tool_name OR NEW.resolved_target != OLD.resolved_target
		OR NEW.args_json != OLD.args_json OR NEW.side_effect != OLD.side_effect
	BEGIN SELECT RAISE(ABORT, 'action execution snapshot is immutable'); END;
	CREATE TABLE IF NOT EXISTS event_inbox (
		id TEXT PRIMARY KEY, idempotency_key TEXT NOT NULL UNIQUE,
		session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
		type TEXT NOT NULL, payload_json TEXT NOT NULL DEFAULT '{}',
		run_id TEXT REFERENCES runs(id) ON DELETE SET NULL,
		claimed_at TEXT, created_at TEXT NOT NULL
	);
	CREATE INDEX IF NOT EXISTS idx_event_inbox_pending ON event_inbox(session_id, claimed_at, created_at);
	CREATE INDEX IF NOT EXISTS idx_event_inbox_unclaimed ON event_inbox(created_at) WHERE claimed_at IS NULL;`,
	`ALTER TABLE actions ADD COLUMN result_content TEXT NOT NULL DEFAULT '';
	ALTER TABLE actions ADD COLUMN result_is_error INTEGER NOT NULL DEFAULT 0 CHECK (result_is_error IN (0, 1));
	ALTER TABLE actions ADD COLUMN result_media_json TEXT;
	ALTER TABLE actions ADD COLUMN result_metadata_json TEXT NOT NULL DEFAULT '{}';
	ALTER TABLE event_inbox ADD COLUMN status TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'claimed', 'discarded'));
	ALTER TABLE event_inbox ADD COLUMN discarded_at TEXT;
	UPDATE event_inbox SET status = 'claimed' WHERE claimed_at IS NOT NULL;`,
	// Core v4 (v3 is pinned to event_inbox.expedited via init() in inbox_control.go).
	`ALTER TABLE sessions ADD COLUMN thinking_level TEXT NOT NULL DEFAULT '';`,
}
