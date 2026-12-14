package store_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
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
	if n := rawCount(t, db, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = 'idx_actions_run_step'`); n != 0 {
		t.Fatalf("redundant idx_actions_run_step exists (%d), want 0", n)
	}
	for _, idxName := range []string{"idx_runs_one_running_per_session", "idx_event_inbox_unclaimed"} {
		if n := rawCount(t, db, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = ?`, idxName); n != 1 {
			t.Fatalf("expected index %q count = %d, want 1", idxName, n)
		}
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

func TestCanceledReadDoesNotLeavePooledConnectionReadOnly(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "state.db"), store.WithMaxOpenConns(1))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	// Race cancellation with enabling query_only, then reuse the very same pool
	// for a shutdown write. A connection-local pragma survives transaction rollback.
	for i := range 200 {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			runtime.Gosched()
			cancel()
		}()
		_ = st.WithReadTx(ctx, func(*sql.Tx) error { return nil })
		<-done
		var readOnly int
		if err := st.DB().QueryRow("PRAGMA query_only").Scan(&readOnly); err != nil || readOnly != 0 {
			t.Fatalf("read %d left query_only=%d, err=%v", i, readOnly, err)
		}
	}
	if _, err := st.CreateSession(context.Background(), store.Session{Title: "after cancel"}); err != nil {
		t.Fatal(err)
	}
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

	st := openTestStore(t, store.WithMigration("modules/workspace", []string{codingV1}))
	if err := st.RegisterMigration("modules/telemetry", []string{telemetryV1}); err != nil {
		t.Fatalf("RegisterMigration(modules/telemetry v1) failed: %v", err)
	}

	// Idempotent re-registration succeeds with no duplicate version rows.
	if err := st.RegisterMigration("modules/workspace", []string{codingV1}); err != nil {
		t.Fatalf("idempotent RegisterMigration(modules/workspace v1) failed: %v", err)
	}

	// Upgrade modules/workspace from v1 -> [v1, v2] while preserving existing rows.
	prj, _ := seedProjectSession(t, st)
	if _, err := st.DB().Exec(`INSERT INTO local_dir_bindings (id, project_id, local_dir) VALUES ('b1', ?, '/tmp/repo')`, prj.ID); err != nil {
		t.Fatal(err)
	}
	if err := st.RegisterMigration("modules/workspace", []string{codingV1, codingV2}); err != nil {
		t.Fatalf("upgrade RegisterMigration(modules/workspace v1..v2) failed: %v", err)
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
			namespace: "modules/workspace",
			sqls:      []string{codingV1 + " -- modified", codingV2},
			wantErr:   store.ErrMigrationConflict,
		},
		{
			name:      "shrunk migration history",
			namespace: "modules/workspace",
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
			namespace: " modules/x ",
			sqls:      []string{"SELECT 1;"},
			wantErr:   store.ErrInvalidInput,
		},
		{
			name:      "empty sql statement",
			namespace: "modules/knowledge",
			sqls:      []string{"   "},
			wantErr:   store.ErrInvalidInput,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertErrIs(t, st.RegisterMigration(tc.namespace, tc.sqls), tc.wantErr)
		})
	}

	// Fault in modules/telemetry v2 rolls back without affecting modules/workspace or telemetry v1.
	err := st.RegisterMigration("modules/telemetry", []string{telemetryV1, "CREATE TABLE broken (;"})
	if err == nil {
		t.Fatal("broken telemetry v2 succeeded, want syntax error")
	}
	if n := rawCount(t, st.DB(), `SELECT COUNT(*) FROM schema_migrations WHERE namespace = 'modules/telemetry'`); n != 1 {
		t.Fatalf("modules/telemetry recorded versions = %d, want 1", n)
	}
	if n := rawCount(t, st.DB(), `SELECT COUNT(*) FROM schema_migrations WHERE namespace = 'modules/workspace'`); n != 2 {
		t.Fatalf("modules/workspace recorded versions = %d, want 2", n)
	}
}

func TestResourceIDGenerationAndStrictValidation(t *testing.T) {
	t.Parallel()

	// All core generators and extension NewID emit valid <prefix>_<24-lowercase-hex> IDs.
	samples := []struct {
		prefix string
		id     string
	}{
		{store.IDPrefixProject, store.NewProjectID()},
		{store.IDPrefixSession, store.NewSessionID()},
		{store.IDPrefixRun, store.NewRunID()},
		{store.IDPrefixMessage, store.NewMessageID()},
		{store.IDPrefixAction, store.NewActionID()},
		{store.IDPrefixEvent, store.NewEventID()},
	}
	extID, err := store.NewID("tmr")
	if err != nil {
		t.Fatalf("NewID(tmr) failed: %v", err)
	}
	samples = append(samples, struct {
		prefix string
		id     string
	}{"tmr", extID})
	for _, tc := range samples {
		if err := store.ValidateID(tc.id, tc.prefix); err != nil {
			t.Fatalf("ValidateID(%q, %q) unexpected error: %v", tc.id, tc.prefix, err)
		}
	}

	// Concurrent ID generation produces unique IDs with zero collisions.
	const workers, perWorker = 8, 64
	var mu sync.Mutex
	seen := make(map[string]struct{}, workers*perWorker)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			local := make([]string, 0, perWorker)
			for range perWorker {
				local = append(local, store.NewSessionID())
			}
			mu.Lock()
			for _, id := range local {
				if _, dup := seen[id]; dup {
					t.Errorf("duplicate generated ID %q", id)
				}
				seen[id] = struct{}{}
			}
			mu.Unlock()
		}()
	}
	wg.Wait()

	// Invalid prefixes and malformed resource IDs are strictly rejected.
	for _, badPrefix := range []string{"", "p", "PRJ", "1prj", "bad_pfx", "bad/pfx", "waytoolongprefix1"} {
		_, err := store.NewID(badPrefix)
		assertErrIs(t, err, store.ErrInvalidInput)
		assertErrIs(t, store.ValidateID(samples[0].id, badPrefix), store.ErrInvalidInput)
	}
	validHex := strings.TrimPrefix(store.NewProjectID(), store.IDPrefixProject+"_")
	for _, badID := range []string{
		"prj_fixed",
		"ses_" + validHex,
		"prj_" + strings.ToUpper(validHex),
		"prj_" + validHex[:23],
		"prj_" + validHex + "0",
		"prj_../etc/passwd000000000",
		" prj_" + validHex,
	} {
		assertErrIs(t, store.ValidateID(badID, store.IDPrefixProject), store.ErrInvalidInput)
	}

	// Store creation APIs enforce strict validation on explicit caller-supplied IDs.
	st := openTestStore(t)
	ctx := context.Background()
	_, err = st.CreateProject(ctx, store.Project{ID: store.NewSessionID(), Name: "WrongPrefix"})
	assertErrIs(t, err, store.ErrInvalidInput)
	_, err = st.CreateProject(ctx, store.Project{ID: "prj_manual", Name: "NonObjectID"})
	assertErrIs(t, err, store.ErrInvalidInput)
	_, err = st.CreateSession(ctx, store.Session{ID: "ses_bad", Title: "Bad"})
	assertErrIs(t, err, store.ErrInvalidInput)
}

func TestStoreWithTxRespectsContextWhileWaitingForWriteLock(t *testing.T) {
	t.Parallel()

	st := openTestStore(t)
	ctx := context.Background()

	// Already-canceled context fails immediately without running callback even when unlocked.
	canceledCtx, cancelNow := context.WithCancel(ctx)
	cancelNow()
	var ranCanceled atomic.Bool
	err := st.WithTx(canceledCtx, func(_ *sql.Tx) error {
		ranCanceled.Store(true)
		return nil
	})
	assertErrIs(t, err, context.Canceled)
	if ranCanceled.Load() {
		t.Fatal("WithTx callback executed for already-canceled context")
	}

	// While one transaction holds the write lock, a contending WithTx respects its context deadline
	// and never executes or commits in the background after returning.
	locked := make(chan struct{})
	release := make(chan struct{})
	holderErr := make(chan error, 1)
	go func() {
		holderErr <- st.WithTx(ctx, func(_ *sql.Tx) error {
			close(locked)
			<-release
			return nil
		})
	}()
	<-locked

	waitCtx, cancelWait := context.WithTimeout(ctx, 40*time.Millisecond)
	defer cancelWait()
	var ranTimedOut atomic.Bool
	start := time.Now()
	err = st.WithTx(waitCtx, func(_ *sql.Tx) error {
		ranTimedOut.Store(true)
		return nil
	})
	elapsed := time.Since(start)
	assertErrIs(t, err, context.DeadlineExceeded)
	if elapsed > 2*time.Second {
		t.Fatalf("WithTx wait took %v, expected prompt return on context deadline", elapsed)
	}
	if ranTimedOut.Load() {
		t.Fatal("timed-out WithTx callback must not run")
	}

	close(release)
	if err := <-holderErr; err != nil {
		t.Fatalf("holder WithTx failed: %v", err)
	}
	if ranTimedOut.Load() {
		t.Fatal("timed-out WithTx callback executed after holder released lock")
	}

	// Subsequent writes succeed normally after lock release.
	if _, err := st.CreateProject(ctx, store.Project{Name: "AfterContention"}); err != nil {
		t.Fatalf("CreateProject after lock release: %v", err)
	}
}
