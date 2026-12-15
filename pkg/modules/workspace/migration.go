package workspace

import (
	"fmt"
	"slices"

	"github.com/wax0629/eri/pkg/core/store"
)

var workspaceMigrations = []string{
	`CREATE TABLE IF NOT EXISTS local_dir_bindings (
		scope_type TEXT NOT NULL CHECK (scope_type IN ('project', 'session')),
		scope_id   TEXT NOT NULL,
		project_id TEXT REFERENCES projects(id) ON DELETE CASCADE,
		session_id TEXT REFERENCES sessions(id) ON DELETE CASCADE,
		root_path  TEXT NOT NULL CHECK (length(trim(root_path)) > 0),
		trusted    INTEGER NOT NULL DEFAULT 0 CHECK (trusted IN (0, 1)),
		trusted_at TEXT,
		revoked_at TEXT,
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL,
		PRIMARY KEY (scope_type, scope_id),
		CHECK (
			(scope_type = 'project' AND project_id IS NOT NULL AND project_id = scope_id AND session_id IS NULL) OR
			(scope_type = 'session' AND session_id IS NOT NULL AND session_id = scope_id AND project_id IS NULL)
		),
		CHECK (
			(trusted = 1 AND trusted_at IS NOT NULL AND revoked_at IS NULL) OR
			(trusted = 0)
		)
	);
	CREATE UNIQUE INDEX IF NOT EXISTS idx_local_dir_bindings_project
		ON local_dir_bindings(project_id) WHERE project_id IS NOT NULL;
	CREATE UNIQUE INDEX IF NOT EXISTS idx_local_dir_bindings_session
		ON local_dir_bindings(session_id) WHERE session_id IS NOT NULL;`,
	`CREATE TABLE local_dir_bindings_v2 (
		scope_type TEXT NOT NULL CHECK (scope_type IN ('project', 'session')),
		scope_id   TEXT NOT NULL,
		project_id TEXT REFERENCES projects(id) ON DELETE CASCADE,
		session_id TEXT REFERENCES sessions(id) ON DELETE CASCADE,
		root_path  TEXT NOT NULL CHECK (length(trim(root_path)) > 0),
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL,
		PRIMARY KEY (scope_type, scope_id),
		CHECK (
			(scope_type = 'project' AND project_id IS NOT NULL AND project_id = scope_id AND session_id IS NULL) OR
			(scope_type = 'session' AND session_id IS NOT NULL AND session_id = scope_id AND project_id IS NULL)
		)
	);
	INSERT INTO local_dir_bindings_v2 (
		scope_type, scope_id, project_id, session_id, root_path, created_at, updated_at
	)
	SELECT scope_type, scope_id, project_id, session_id, root_path, created_at, updated_at
	FROM local_dir_bindings;
	DROP TABLE local_dir_bindings;
	ALTER TABLE local_dir_bindings_v2 RENAME TO local_dir_bindings;
	CREATE UNIQUE INDEX IF NOT EXISTS idx_local_dir_bindings_project
		ON local_dir_bindings(project_id) WHERE project_id IS NOT NULL;
	CREATE UNIQUE INDEX IF NOT EXISTS idx_local_dir_bindings_session
		ON local_dir_bindings(session_id) WHERE session_id IS NOT NULL;`,
}

// Migrations returns a defensive copy of the versioned SQLite migrations owned by workspace.
// The local_dir_bindings table lives strictly in the local state.db and is never synced.
func Migrations() []string {
	return slices.Clone(workspaceMigrations)
}

// RegisterMigrations idempotently applies workspace SQLite migrations to st.
func RegisterMigrations(st *store.Store) error {
	if st == nil {
		return fmt.Errorf("%w: store is nil", ErrInvalidConfig)
	}
	return st.RegisterMigration(MigrationNamespace, workspaceMigrations)
}
