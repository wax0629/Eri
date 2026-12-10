package store_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wax0629/eri/pkg/core/store"
)

func TestOpenPragmasAndLifecycle(t *testing.T) {
	t.Parallel()

	dbPath := filepath.Join(t.TempDir(), "nested", "state.db")
	st, err := store.Open(dbPath, store.WithBusyTimeout(2500*time.Millisecond), store.WithMaxOpenConns(2))
	if err != nil {
		t.Fatalf("Open() failed: %v", err)
	}

	if st.Path() != dbPath {
		t.Fatalf("Path() = %q, want %q", st.Path(), dbPath)
	}
	db := st.DB()
	if db == nil {
		t.Fatal("DB() = nil on open store")
	}

	var mode string
	if err := db.QueryRow("PRAGMA journal_mode;").Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if !strings.EqualFold(mode, "wal") {
		t.Fatalf("journal_mode = %q, want wal", mode)
	}
	var fk, busy int
	if err := db.QueryRow("PRAGMA foreign_keys;").Scan(&fk); err != nil || fk != 1 {
		t.Fatalf("foreign_keys = %d (err=%v), want 1", fk, err)
	}
	if err := db.QueryRow("PRAGMA busy_timeout;").Scan(&busy); err != nil || busy != 2500 {
		t.Fatalf("busy_timeout = %d (err=%v), want 2500", busy, err)
	}

	// Close is idempotent and subsequent operations return ErrClosed.
	if err := st.Close(); err != nil {
		t.Fatalf("first Close() error: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("second Close() error: %v", err)
	}
	if st.DB() != nil {
		t.Fatal("DB() after Close() must be nil")
	}
	assertErrIs(t, st.WithTx(context.Background(), func(*sql.Tx) error { return nil }), store.ErrClosed)
	assertErrIs(t, st.WithReadTx(context.Background(), func(*sql.Tx) error { return nil }), store.ErrClosed)
	_, err = st.GetProject(context.Background(), "missing")
	assertErrIs(t, err, store.ErrClosed)
	assertErrIs(t, st.RegisterMigration("ext/x", []string{"CREATE TABLE x(id TEXT);"}), store.ErrClosed)
}

func TestOpenValidationErrors(t *testing.T) {
	t.Parallel()

	tmp := filepath.Join(t.TempDir(), "bad.db")
	tests := []struct {
		name    string
		path    string
		opts    []store.Option
		wantErr error
	}{
		{name: "empty path", path: "   ", wantErr: store.ErrInvalidInput},
		{name: "zero busy timeout", path: tmp, opts: []store.Option{store.WithBusyTimeout(0)}, wantErr: store.ErrInvalidInput},
		{name: "zero max open conns", path: tmp, opts: []store.Option{store.WithMaxOpenConns(0)}, wantErr: store.ErrInvalidInput},
		{name: "reserved core migration", path: tmp, opts: []store.Option{store.WithMigration("core", []string{"SELECT 1;"})}, wantErr: store.ErrMigrationConflict},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			st, err := store.Open(tc.path, tc.opts...)
			if st != nil {
				_ = st.Close()
			}
			assertErrIs(t, err, tc.wantErr)
		})
	}
}

func TestTransactionsRollbackAndReadIsolation(t *testing.T) {
	t.Parallel()

	st := openTestStore(t)
	ctx := context.Background()

	// Callback error rolls back writes cleanly.
	assertErrIs(t, st.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO projects (id, name, repo_ref, metadata_json, created_at, updated_at) VALUES ('p1', 'Tmp', '', '{}', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`); err != nil {
			return err
		}
		return store.ErrInvalidInput
	}), store.ErrInvalidInput)

	if n := rawCount(t, st.DB(), `SELECT COUNT(*) FROM projects`); n != 0 {
		t.Fatalf("projects count after rollback = %d, want 0", n)
	}

	// Panic inside WithTx must roll back and release write lock.
	func() {
		defer func() {
			if r := recover(); r == nil {
				t.Fatal("expected panic to propagate")
			}
		}()
		_ = st.WithTx(ctx, func(tx *sql.Tx) error {
			_, _ = tx.ExecContext(ctx, `INSERT INTO projects (id, name, repo_ref, metadata_json, created_at, updated_at) VALUES ('p2', 'Panic', '', '{}', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`)
			panic("boom")
		})
	}()

	if n := rawCount(t, st.DB(), `SELECT COUNT(*) FROM projects`); n != 0 {
		t.Fatalf("projects count after panic rollback = %d, want 0", n)
	}

	// Read-only transaction reads committed data, rejects writes, and restores connection writability.
	roStore := openTestStore(t, store.WithMaxOpenConns(1))
	prj, err := roStore.CreateProject(ctx, store.Project{Name: "Visible"})
	if err != nil {
		t.Fatal(err)
	}
	if err := roStore.WithReadTx(ctx, func(tx *sql.Tx) error {
		var name string
		if err := tx.QueryRowContext(ctx, `SELECT name FROM projects WHERE id = ?`, prj.ID).Scan(&name); err != nil {
			return err
		}
		if name != "Visible" {
			t.Fatalf("read name = %q, want Visible", name)
		}
		_, writeErr := tx.ExecContext(ctx, `INSERT INTO projects (id, name, repo_ref, metadata_json, created_at, updated_at) VALUES ('p3', 'RO', '', '{}', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`)
		if writeErr == nil {
			t.Fatal("WithReadTx write succeeded, want readonly error")
		}
		return nil
	}); err != nil {
		t.Fatalf("WithReadTx failed: %v", err)
	}
	if _, err := roStore.CreateProject(ctx, store.Project{Name: "After ReadTx"}); err != nil {
		t.Fatalf("CreateProject after WithReadTx on single-conn pool failed: %v", err)
	}

	assertErrIs(t, st.WithTx(ctx, nil), store.ErrInvalidInput)
	assertErrIs(t, st.WithReadTx(ctx, nil), store.ErrInvalidInput)
	if _, err := st.CreateProject(ctx, store.Project{Name: "After Panic"}); err != nil {
		t.Fatalf("CreateProject after panic failed: %v", err)
	}
}

func TestRegisterMigrationMultiNamespaceIdempotencyAndIsolation(t *testing.T) {
	t.Parallel()

	codingV1 := `CREATE TABLE IF NOT EXISTS local_dir_bindings (
		id TEXT PRIMARY KEY,
		project_id TEXT REFERENCES projects(id) ON DELETE CASCADE,
		local_dir TEXT NOT NULL
	);`
	codingV2 := `ALTER TABLE local_dir_bindings ADD COLUMN trusted INTEGER NOT NULL DEFAULT 0;`
	telemetryV1 := `CREATE TABLE IF NOT EXISTS spans (
		id TEXT PRIMARY KEY,
		run_id TEXT NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
		purpose TEXT NOT NULL
	);`

	st := openTestStore(t, store.WithMigration("ext/coding", []string{codingV1}))
	if err := st.RegisterMigration("ext/telemetry", []string{telemetryV1}); err != nil {
		t.Fatalf("RegisterMigration(ext/telemetry v1) failed: %v", err)
	}

	// Idempotent re-registration succeeds with no duplicate version rows.
	if err := st.RegisterMigration("ext/coding", []string{codingV1}); err != nil {
		t.Fatalf("idempotent RegisterMigration(ext/coding v1) failed: %v", err)
	}

	// Upgrade ext/coding from v1 -> [v1, v2] while preserving existing rows.
	prj, _ := seedProjectSession(t, st)
	if _, err := st.DB().Exec(`INSERT INTO local_dir_bindings (id, project_id, local_dir) VALUES ('b1', ?, '/tmp/repo')`, prj.ID); err != nil {
		t.Fatal(err)
	}
	if err := st.RegisterMigration("ext/coding", []string{codingV1, codingV2}); err != nil {
		t.Fatalf("upgrade RegisterMigration(ext/coding v1..v2) failed: %v", err)
	}

	var trusted int
	if err := st.DB().QueryRow(`SELECT trusted FROM local_dir_bindings WHERE id = 'b1'`).Scan(&trusted); err != nil || trusted != 0 {
		t.Fatalf("upgraded column value = %d (err=%v), want 0", trusted, err)
	}

	// Conflict and validation cases leave existing namespaces untouched.
	cases := []struct {
		name      string
		namespace string
		sqls      []string
		wantErr   error
	}{
		{
			name:      "altered applied sql",
			namespace: "ext/coding",
			sqls:      []string{codingV1 + " -- modified", codingV2},
			wantErr:   store.ErrMigrationConflict,
		},
		{
			name:      "shrunk migration history",
			namespace: "ext/coding",
			sqls:      []string{codingV1},
			wantErr:   store.ErrMigrationConflict,
		},
		{
			name:      "reserved core namespace",
			namespace: "core",
			sqls:      []string{"SELECT 1;"},
			wantErr:   store.ErrMigrationConflict,
		},
		{
			name:      "empty namespace",
			namespace: "",
			sqls:      []string{"SELECT 1;"},
			wantErr:   store.ErrInvalidInput,
		},
		{
			name:      "whitespace padded namespace",
			namespace: " ext/x ",
			sqls:      []string{"SELECT 1;"},
			wantErr:   store.ErrInvalidInput,
		},
		{
			name:      "empty sql statement",
			namespace: "ext/knowledge",
			sqls:      []string{"   "},
			wantErr:   store.ErrInvalidInput,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertErrIs(t, st.RegisterMigration(tc.namespace, tc.sqls), tc.wantErr)
		})
	}

	// Fault in ext/telemetry v2 rolls back without affecting ext/coding or telemetry v1.
	err := st.RegisterMigration("ext/telemetry", []string{telemetryV1, "CREATE TABLE broken (;"})
	if err == nil {
		t.Fatal("broken telemetry v2 succeeded, want syntax error")
	}
	if n := rawCount(t, st.DB(), `SELECT COUNT(*) FROM schema_migrations WHERE namespace = 'ext/telemetry'`); n != 1 {
		t.Fatalf("ext/telemetry recorded versions = %d, want 1", n)
	}
	if n := rawCount(t, st.DB(), `SELECT COUNT(*) FROM schema_migrations WHERE namespace = 'ext/coding'`); n != 2 {
		t.Fatalf("ext/coding recorded versions = %d, want 2", n)
	}
}
