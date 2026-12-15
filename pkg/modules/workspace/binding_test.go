package workspace_test

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wax0629/eri/pkg/core/store"
	"github.com/wax0629/eri/pkg/modules/workspace"
)

func TestMigrations_IdempotentAndConfigValidation(t *testing.T) {
	t.Parallel()

	if err := workspace.RegisterMigrations(nil); !errors.Is(err, workspace.ErrInvalidConfig) {
		t.Fatalf("RegisterMigrations(nil) = %v, want ErrInvalidConfig", err)
	}
	if _, err := workspace.NewManager(nil); !errors.Is(err, workspace.ErrInvalidConfig) {
		t.Fatalf("NewManager(nil) = %v, want ErrInvalidConfig", err)
	}

	env := openTestEnv(t)

	// Re-applying migrations must be strictly idempotent.
	if err := workspace.RegisterMigrations(env.store); err != nil {
		t.Fatalf("second RegisterMigrations failed: %v", err)
	}

	// Migrations() must return a defensive copy of v1 and v2.
	m1 := workspace.Migrations()
	if len(m1) != 2 {
		t.Fatalf("len(Migrations()) = %d, want 2", len(m1))
	}
	m1[0] = "MUTATED"
	m2 := workspace.Migrations()
	if m2[0] == "MUTATED" {
		t.Fatal("Migrations() did not return a defensive copy")
	}

	// Verify ManagerOption validation.
	for _, tc := range []struct {
		name string
		opt  workspace.ManagerOption
	}{
		{name: "maxReadBytes<=0", opt: workspace.WithMaxReadBytes(0)},
		{name: "maxReadBytes==MaxInt64", opt: workspace.WithMaxReadBytes(math.MaxInt64)},
		{name: "maxWriteBytes<=0", opt: workspace.WithMaxWriteBytes(-1)},
		{name: "defaultReadLineLimit<=0", opt: workspace.WithDefaultReadLineLimit(0)},
		{name: "defaultReadMaxBytes<=0", opt: workspace.WithDefaultReadMaxBytes(0)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := workspace.NewManager(env.store, tc.opt); !errors.Is(err, workspace.ErrInvalidConfig) {
				t.Fatalf("NewManager(%s) = %v, want ErrInvalidConfig", tc.name, err)
			}
		})
	}
}

// legacyWorkspaceV1SQL is the frozen pre-#149 v1 schema (verbatim from main@4f00277).
// Keeping this constant independent from workspace.Migrations()[0] ensures that any accidental
// whitespace or text mutation of workspaceMigrations[0] trips Store.RegisterMigration's real
// cross-version SHA-256 check instead of passing identically.
const legacyWorkspaceV1SQL = `CREATE TABLE IF NOT EXISTS local_dir_bindings (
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
		ON local_dir_bindings(session_id) WHERE session_id IS NOT NULL;`

// TestMigrationV1ToV2_PreservesBindingsAndForeignKeyCascade is a named regression test for #149:
// upgrading an existing frozen v1 database containing live project and session bindings stays
// readable via OpenReadOnly before upgrade, applies v2 without checksum conflict, detects mutated
// v1 SQL via ErrMigrationConflict, removes legacy columns while preserving every binding row,
// recreates both partial unique indexes, preserves ON DELETE CASCADE foreign keys, and stays
// idempotent.
func TestMigrationV1ToV2_PreservesBindingsAndForeignKeyCascade(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	dbPath := filepath.Join(t.TempDir(), "legacy-v1.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	// Seed the database with the frozen legacy v1 SQL rather than workspace.Migrations()[:1].
	if err := st.RegisterMigration(workspace.MigrationNamespace, []string{legacyWorkspaceV1SQL}); err != nil {
		t.Fatalf("RegisterMigration(frozen v1): %v", err)
	}

	proj, sess := createProjectAndSession(t, st)
	projDir := filepath.Clean(t.TempDir())
	wtDir := filepath.Clean(t.TempDir())

	const (
		projCreated = "2026-12-14T09:00:00.000000000Z"
		projUpdated = "2026-12-14T10:00:00.000000000Z"
		sessCreated = "2026-12-14T09:30:00.000000000Z"
		sessUpdated = "2026-12-14T11:00:00.000000000Z"
	)
	err = st.WithTx(ctx, func(tx *sql.Tx) error {
		// Seed v1 rows across all 10 positional columns (including legacy state columns 6..8).
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO local_dir_bindings VALUES ('project', ?, ?, NULL, ?, 1, ?, NULL, ?, ?)`,
			proj.ID, proj.ID, projDir, projUpdated, projCreated, projUpdated,
		); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO local_dir_bindings VALUES ('session', ?, NULL, ?, ?, 0, NULL, ?, ?, ?)`,
			sess.ID, sess.ID, wtDir, sessUpdated, sessCreated, sessUpdated,
		); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed v1 bindings: %v", err)
	}

	// Before v2 runs, a read-only manager must still query the un-upgraded 10-column v1 table.
	roStore, err := store.OpenReadOnly(dbPath)
	if err != nil {
		t.Fatalf("store.OpenReadOnly(v1): %v", err)
	}
	roMgr, err := workspace.NewManager(roStore)
	if err != nil {
		_ = roStore.Close()
		t.Fatalf("NewManager(read-only v1): %v", err)
	}
	roProj, err := roMgr.GetProjectBinding(ctx, proj.ID)
	if err != nil || roProj.RootPath != projDir {
		_ = roStore.Close()
		t.Fatalf("read-only GetProjectBinding on v1 = (%+v, %v), want root=%q", roProj, err, projDir)
	}
	roSessSt, err := roMgr.InspectSessionWorkspace(ctx, sess.ID)
	if err != nil || !roSessSt.Bound || !roSessSt.Dedicated || !roSessSt.DirReady || roSessSt.RootPath != wtDir || roSessSt.BlockingReason != "" {
		_ = roStore.Close()
		t.Fatalf("read-only InspectSessionWorkspace on v1 = (%+v, %v)", roSessSt, err)
	}
	if err := roStore.Close(); err != nil {
		t.Fatalf("roStore.Close: %v", err)
	}

	// Upgrading via NewManager verifies live workspaceMigrations[0] matches the frozen v1 SHA-256
	// checksum in schema_migrations and applies v2.
	mgr, err := workspace.NewManager(st)
	if err != nil {
		t.Fatalf("NewManager upgrade v1->v2: %v", err)
	}
	// Re-applying full migrations must be strictly idempotent.
	if err := workspace.RegisterMigrations(st); err != nil {
		t.Fatalf("idempotent RegisterMigrations after v2: %v", err)
	}
	// Mutating even a single space in v1 SQL must trip store.ErrMigrationConflict.
	mutated := workspace.Migrations()
	mutated[0] = strings.Replace(mutated[0], "scope_type TEXT", "scope_type  TEXT", 1)
	if err := st.RegisterMigration(workspace.MigrationNamespace, mutated); !errors.Is(err, store.ErrMigrationConflict) {
		t.Fatalf("RegisterMigration(mutated v1) = %v, want store.ErrMigrationConflict", err)
	}

	// Verify exact v2 column set and recreated partial unique indexes.
	var cols []string
	rows, err := st.DB().QueryContext(ctx, `PRAGMA table_info(local_dir_bindings)`)
	if err != nil {
		t.Fatalf("PRAGMA table_info: %v", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var (
			cid     int
			name    string
			colType string
			notNull int
			dflt    sql.NullString
			pk      int
		)
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); err != nil {
			t.Fatalf("scan table_info: %v", err)
		}
		cols = append(cols, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("table_info rows.Err: %v", err)
	}
	wantCols := []string{"scope_type", "scope_id", "project_id", "session_id", "root_path", "created_at", "updated_at"}
	if !slices.Equal(cols, wantCols) {
		t.Fatalf("v2 columns = %v, want %v", cols, wantCols)
	}

	uniqueIndexes := make(map[string]bool)
	idxRows, err := st.DB().QueryContext(ctx, `PRAGMA index_list(local_dir_bindings)`)
	if err != nil {
		t.Fatalf("PRAGMA index_list: %v", err)
	}
	defer func() { _ = idxRows.Close() }()
	for idxRows.Next() {
		var (
			seq     int
			name    string
			unique  int
			origin  string
			partial int
		)
		if err := idxRows.Scan(&seq, &name, &unique, &origin, &partial); err != nil {
			t.Fatalf("scan index_list: %v", err)
		}
		if unique == 1 {
			uniqueIndexes[name] = true
		}
	}
	if err := idxRows.Err(); err != nil {
		t.Fatalf("index_list rows.Err: %v", err)
	}
	for _, wantIdx := range []string{"idx_local_dir_bindings_project", "idx_local_dir_bindings_session"} {
		if !uniqueIndexes[wantIdx] {
			t.Fatalf("missing unique index %q after v2 rebuild (found=%v)", wantIdx, uniqueIndexes)
		}
	}

	fkRows, err := st.DB().QueryContext(ctx, `PRAGMA foreign_key_check`)
	if err != nil {
		t.Fatalf("PRAGMA foreign_key_check: %v", err)
	}
	defer func() { _ = fkRows.Close() }()
	if fkRows.Next() {
		t.Fatal("PRAGMA foreign_key_check reported foreign key violation after v2 rebuild")
	}
	if err := fkRows.Err(); err != nil {
		t.Fatalf("foreign_key_check rows.Err: %v", err)
	}

	// Verify both migrated bindings were preserved losslessly.
	wantProjCreated, _ := time.Parse(time.RFC3339Nano, projCreated)
	wantProjUpdated, _ := time.Parse(time.RFC3339Nano, projUpdated)
	gotProj, err := mgr.GetProjectBinding(ctx, proj.ID)
	if err != nil {
		t.Fatalf("GetProjectBinding after v2: %v", err)
	}
	if gotProj.Scope != workspace.ScopeProject || gotProj.ProjectID != proj.ID || gotProj.SessionID != "" ||
		gotProj.RootPath != projDir || !gotProj.CreatedAt.Equal(wantProjCreated) || !gotProj.UpdatedAt.Equal(wantProjUpdated) {
		t.Fatalf("migrated project binding = %+v", gotProj)
	}

	wantSessCreated, _ := time.Parse(time.RFC3339Nano, sessCreated)
	wantSessUpdated, _ := time.Parse(time.RFC3339Nano, sessUpdated)
	gotSess, err := mgr.GetSessionBinding(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetSessionBinding after v2: %v", err)
	}
	if gotSess.Scope != workspace.ScopeSession || gotSess.SessionID != sess.ID || gotSess.ProjectID != "" ||
		gotSess.RootPath != wtDir || !gotSess.CreatedAt.Equal(wantSessCreated) || !gotSess.UpdatedAt.Equal(wantSessUpdated) {
		t.Fatalf("migrated session binding = %+v", gotSess)
	}

	// Verify ON DELETE CASCADE still deletes migrated bindings when session/project are deleted.
	if err := st.DeleteSession(ctx, sess.ID); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	if _, err := mgr.GetSessionBinding(ctx, sess.ID); !errors.Is(err, workspace.ErrBindingNotFound) {
		t.Fatalf("migrated session binding survived DeleteSession: %v", err)
	}
	if _, err := mgr.GetProjectBinding(ctx, proj.ID); err != nil {
		t.Fatalf("project binding unexpectedly removed by DeleteSession: %v", err)
	}
	if err := st.DeleteProject(ctx, proj.ID); err != nil {
		t.Fatalf("DeleteProject: %v", err)
	}
	if _, err := mgr.GetProjectBinding(ctx, proj.ID); !errors.Is(err, workspace.ErrBindingNotFound) {
		t.Fatalf("migrated project binding survived DeleteProject: %v", err)
	}
}

func TestBindings_ProjectAndSessionCRUDAndCascade(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := openTestEnv(t)
	proj, sess := createProjectAndSession(t, env.store)

	dirA := t.TempDir()
	dirB := t.TempDir()
	dirWT := t.TempDir()

	// Unbound lookups return ErrBindingNotFound (wrapping store.ErrNotFound).
	if _, err := env.mgr.GetProjectBinding(ctx, proj.ID); !errors.Is(err, workspace.ErrBindingNotFound) || !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("GetProjectBinding unbound = %v, want ErrBindingNotFound", err)
	}
	if err := env.mgr.UnbindProjectDir(ctx, proj.ID); !errors.Is(err, workspace.ErrBindingNotFound) {
		t.Fatalf("UnbindProjectDir unbound = %v, want ErrBindingNotFound", err)
	}

	// Validation errors on bind inputs.
	if _, err := env.mgr.BindProjectDir(ctx, "missing_proj", dirA); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("BindProjectDir missing project = %v, want store.ErrNotFound", err)
	}
	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, "relative/path"); !errors.Is(err, workspace.ErrInvalidInput) {
		t.Fatalf("BindProjectDir relative path = %v, want ErrInvalidInput", err)
	}
	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, filepath.Join(dirA, "does-not-exist")); !errors.Is(err, workspace.ErrWorkspaceMissing) {
		t.Fatalf("BindProjectDir missing dir = %v, want ErrWorkspaceMissing", err)
	}
	notADir := writeDiskFile(t, dirA, "plain.txt", "hello")
	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, notADir); !errors.Is(err, workspace.ErrNotDirectory) {
		t.Fatalf("BindProjectDir regular file = %v, want ErrNotDirectory", err)
	}

	// Bind project to dirA.
	bA, err := env.mgr.BindProjectDir(ctx, proj.ID, dirA)
	if err != nil {
		t.Fatalf("BindProjectDir(dirA): %v", err)
	}
	if bA.Scope != workspace.ScopeProject || bA.ScopeID != proj.ID || bA.ProjectID != proj.ID || bA.SessionID != "" {
		t.Fatalf("unexpected project binding identity: %+v", bA)
	}
	if bA.RootPath != filepath.Clean(dirA) || bA.CreatedAt.IsZero() || bA.UpdatedAt.IsZero() {
		t.Fatalf("unexpected initial project binding state: %+v", bA)
	}
	if bA.Clone() != bA {
		t.Fatalf("Binding.Clone() = %+v, want %+v", bA.Clone(), bA)
	}

	// Re-binding preserves CreatedAt and updates RootPath/UpdatedAt.
	reboundSame, err := env.mgr.BindProjectDir(ctx, proj.ID, dirA)
	if err != nil {
		t.Fatalf("rebind same dir: %v", err)
	}
	if !reboundSame.CreatedAt.Equal(bA.CreatedAt) || reboundSame.RootPath != filepath.Clean(dirA) {
		t.Fatalf("rebind same dir = %+v, want CreatedAt=%v", reboundSame, bA.CreatedAt)
	}

	reboundB, err := env.mgr.BindProjectDir(ctx, proj.ID, dirB)
	if err != nil {
		t.Fatalf("rebind to dirB: %v", err)
	}
	if reboundB.RootPath != filepath.Clean(dirB) || !reboundB.CreatedAt.Equal(bA.CreatedAt) {
		t.Fatalf("rebind to dirB = %+v, want RootPath=%s CreatedAt=%v", reboundB, dirB, bA.CreatedAt)
	}
	persistedB, err := env.mgr.GetProjectBinding(ctx, proj.ID)
	if err != nil || persistedB.RootPath != filepath.Clean(dirB) {
		t.Fatalf("GetProjectBinding after rebind = (%+v, %v), want %s", persistedB, err, dirB)
	}

	// Session dedicated binding CRUD.
	bSess, err := env.mgr.BindSessionDir(ctx, sess.ID, dirWT)
	if err != nil {
		t.Fatalf("BindSessionDir: %v", err)
	}
	if bSess.Scope != workspace.ScopeSession || bSess.SessionID != sess.ID || bSess.ProjectID != "" {
		t.Fatalf("unexpected session binding: %+v", bSess)
	}
	gotSess, err := env.mgr.GetSessionBinding(ctx, sess.ID)
	if err != nil || gotSess.RootPath != filepath.Clean(dirWT) {
		t.Fatalf("GetSessionBinding = (%+v, %v), want %s", gotSess, err, dirWT)
	}

	// Read-only store supports reading/inspecting bindings and blocks mutations.
	roStore, err := store.OpenReadOnly(env.db)
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	t.Cleanup(func() { _ = roStore.Close() })
	roMgr, err := workspace.NewManager(roStore)
	if err != nil {
		t.Fatalf("NewManager(roStore): %v", err)
	}
	if gotRO, err := roMgr.GetSessionBinding(ctx, sess.ID); err != nil || gotRO.RootPath != filepath.Clean(dirWT) {
		t.Fatalf("roMgr.GetSessionBinding = (%+v, %v)", gotRO, err)
	}
	if err := roMgr.UnbindSessionDir(ctx, sess.ID); !errors.Is(err, store.ErrReadOnly) {
		t.Fatalf("roMgr.UnbindSessionDir = %v, want store.ErrReadOnly", err)
	}
	if _, err := roMgr.BindProjectDir(ctx, proj.ID, dirA); !errors.Is(err, store.ErrReadOnly) {
		t.Fatalf("roMgr.BindProjectDir = %v, want store.ErrReadOnly", err)
	}

	// Unbind session binding.
	if err := env.mgr.UnbindSessionDir(ctx, sess.ID); err != nil {
		t.Fatalf("UnbindSessionDir: %v", err)
	}
	if _, err := env.mgr.GetSessionBinding(ctx, sess.ID); !errors.Is(err, workspace.ErrBindingNotFound) {
		t.Fatalf("GetSessionBinding after unbind = %v, want ErrBindingNotFound", err)
	}

	// FK cascade: deleting session/project automatically deletes local_dir_bindings rows.
	if _, err := env.mgr.BindSessionDir(ctx, sess.ID, dirWT); err != nil {
		t.Fatalf("rebind session for cascade test: %v", err)
	}
	if err := env.store.DeleteSession(ctx, sess.ID); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	if _, err := env.mgr.GetSessionBinding(ctx, sess.ID); !errors.Is(err, workspace.ErrBindingNotFound) {
		t.Fatalf("session binding survived DeleteSession: %v", err)
	}
	if err := env.store.DeleteProject(ctx, proj.ID); err != nil {
		t.Fatalf("DeleteProject: %v", err)
	}
	if _, err := env.mgr.GetProjectBinding(ctx, proj.ID); !errors.Is(err, workspace.ErrBindingNotFound) {
		t.Fatalf("project binding survived DeleteProject: %v", err)
	}
}

// TestBindings_BoundDirImmediatelyAccessible verifies #149: binding a local directory makes it
// immediately usable for both confined Files APIs and unfenced tool path APIs without any extra step.
func TestBindings_BoundDirImmediatelyAccessible(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := openTestEnv(t)
	proj, sess := createProjectAndSession(t, env.store)

	wsDir := t.TempDir()
	writeDiskFile(t, wsDir, "hello.txt", "hello world\n")

	// Without scratch support configured, an unbound session has no working directory.
	if _, err := env.mgr.ReadFile(ctx, workspace.ReadFileRequest{SessionID: sess.ID, Path: "hello.txt"}); !errors.Is(err, workspace.ErrWorkspaceUnbound) {
		t.Fatalf("ReadFile unbound = %v, want ErrWorkspaceUnbound", err)
	}

	// Binding immediately enables read, write, edit, list, and tool path operations.
	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, wsDir); err != nil {
		t.Fatalf("BindProjectDir: %v", err)
	}
	if res, err := env.mgr.ReadFile(ctx, workspace.ReadFileRequest{SessionID: sess.ID, Path: "hello.txt"}); err != nil || res.Content != "hello world\n" {
		t.Fatalf("ReadFile bound = (%+v, %v), want hello world", res, err)
	}
	if _, err := env.mgr.WriteFile(ctx, workspace.WriteFileRequest{SessionID: sess.ID, Path: "new.txt", Content: "x"}); err != nil {
		t.Fatalf("WriteFile bound: %v", err)
	}
	if _, err := env.mgr.ListDir(ctx, workspace.ListDirRequest{SessionID: sess.ID}); err != nil {
		t.Fatalf("ListDir bound: %v", err)
	}
	if _, err := env.mgr.EditFile(ctx, workspace.EditFileRequest{SessionID: sess.ID, Path: "hello.txt", OldText: "hello", NewText: "hi"}); err != nil {
		t.Fatalf("EditFile bound: %v", err)
	}
	if res, err := env.mgr.ReadPath(ctx, workspace.ReadFileRequest{SessionID: sess.ID, Path: "hello.txt"}); err != nil || res.Content != "hi world\n" {
		t.Fatalf("ReadPath bound = (%+v, %v), want hi world", res, err)
	}
	if _, err := env.mgr.WritePath(ctx, workspace.WriteFileRequest{SessionID: sess.ID, Path: "tool-write.txt", Content: "ok\n"}); err != nil {
		t.Fatalf("WritePath bound: %v", err)
	}
	st, err := env.mgr.InspectProjectWorkspace(ctx, proj.ID)
	if err != nil || !st.Bound || !st.DirReady || st.BlockingReason != "" {
		t.Fatalf("InspectProjectWorkspace bound = (%+v, %v), want ready without blocking reason", st, err)
	}
}

func TestInspectWorkspace_ProjectAndSessionStatuses(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := openTestEnv(t)
	proj, sess := createProjectAndSession(t, env.store)
	standaloneSess, err := env.store.CreateSession(ctx, store.Session{Title: "pure-chat"})
	if err != nil {
		t.Fatalf("CreateSession standalone: %v", err)
	}

	// Missing entities return store.ErrNotFound.
	if _, err := env.mgr.InspectProjectWorkspace(ctx, "no-such-proj"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("InspectProjectWorkspace missing = %v, want store.ErrNotFound", err)
	}
	if _, err := env.mgr.InspectSessionWorkspace(ctx, "no-such-sess"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("InspectSessionWorkspace missing = %v, want store.ErrNotFound", err)
	}

	// Standalone pure-chat session has unbound status.
	stStandalone, err := env.mgr.InspectSessionWorkspace(ctx, standaloneSess.ID)
	if err != nil {
		t.Fatalf("InspectSessionWorkspace standalone: %v", err)
	}
	if stStandalone.Bound || stStandalone.BlockingReason != workspace.ReasonWorkspaceUnbound {
		t.Fatalf("unexpected standalone status: %+v", stStandalone)
	}

	// Project unbound initially.
	stProj, err := env.mgr.InspectProjectWorkspace(ctx, proj.ID)
	if err != nil {
		t.Fatalf("InspectProjectWorkspace unbound: %v", err)
	}
	if stProj.Bound || stProj.BlockingReason != workspace.ReasonWorkspaceUnbound {
		t.Fatalf("unexpected unbound project status: %+v", stProj)
	}

	// Bind project -> session inherits project binding status immediately.
	projDir := t.TempDir()
	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, projDir); err != nil {
		t.Fatalf("BindProjectDir: %v", err)
	}
	stSess, err := env.mgr.InspectSessionWorkspace(ctx, sess.ID)
	if err != nil {
		t.Fatalf("InspectSessionWorkspace inherited: %v", err)
	}
	if !stSess.Bound || stSess.Source != workspace.ScopeProject || stSess.Dedicated || !stSess.DirReady || stSess.BlockingReason != "" {
		t.Fatalf("unexpected inherited status: %+v", stSess)
	}

	stProj, err = env.mgr.InspectProjectWorkspace(ctx, proj.ID)
	if err != nil {
		t.Fatalf("InspectProjectWorkspace bound: %v", err)
	}
	if !stProj.Bound || !stProj.DirReady || stProj.BlockingReason != "" {
		t.Fatalf("unexpected bound project status: %+v", stProj)
	}

	// Delete project dir -> DirReady false, BlockingReason workspace_missing.
	if err := os.RemoveAll(projDir); err != nil {
		t.Fatalf("RemoveAll(projDir): %v", err)
	}
	stProj, err = env.mgr.InspectProjectWorkspace(ctx, proj.ID)
	if err != nil {
		t.Fatalf("InspectProjectWorkspace missing dir: %v", err)
	}
	if !stProj.Bound || stProj.DirReady || stProj.BlockingReason != workspace.ReasonWorkspaceMissing {
		t.Fatalf("unexpected missing project status: %+v", stProj)
	}
}

// TestInvariant3_DedicatedWorkspaceMissingNeverFallsBack is a named regression test for Issue #5 §3.2 #3
// (narrowed by #148 to "relative path base never falls back"): when a session has a dedicated
// directory/worktree binding whose directory is removed/inaccessible on disk, every resolution and every
// relative-path read, write, edit, and directory listing MUST fail explicitly with
// ErrDedicatedWorkspaceMissing and NEVER silently fall back to the project default directory, the scratch
// directory, or the process working directory (os.Getwd()). Absolute tool paths remain usable.
func TestInvariant3_DedicatedWorkspaceMissingNeverFallsBack(t *testing.T) {
	ctx := context.Background()
	scratchRoot := filepath.Join(t.TempDir(), "scratch")
	env := openTestEnv(t, workspace.WithScratchRoot(scratchRoot))
	proj, sess := createProjectAndSession(t, env.store)

	// Prepare a project default directory containing a decoy file.
	projDir := t.TempDir()
	projFile := writeDiskFile(t, projDir, "sentinel.txt", "PROJECT_DEFAULT_CONTENT\n")
	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, projDir); err != nil {
		t.Fatalf("BindProjectDir: %v", err)
	}

	// Prepare a decoy process CWD containing the same filename.
	cwdDir := t.TempDir()
	cwdFile := writeDiskFile(t, cwdDir, "sentinel.txt", "PROCESS_CWD_CONTENT\n")
	t.Chdir(cwdDir)

	// Bind a dedicated worktree directory for the session.
	wtDir := filepath.Join(t.TempDir(), "session-worktree")
	if err := os.MkdirAll(wtDir, 0o750); err != nil {
		t.Fatalf("MkdirAll(wtDir): %v", err)
	}
	writeDiskFile(t, wtDir, "sentinel.txt", "DEDICATED_WT_CONTENT\n")
	if _, err := env.mgr.BindSessionDir(ctx, sess.ID, wtDir); err != nil {
		t.Fatalf("BindSessionDir: %v", err)
	}

	// Sanity check: while dedicated worktree exists, reads hit the dedicated worktree.
	before, err := env.mgr.ReadFile(ctx, workspace.ReadFileRequest{SessionID: sess.ID, Path: "sentinel.txt"})
	if err != nil || before.Content != "DEDICATED_WT_CONTENT\n" {
		t.Fatalf("ReadFile while worktree exists = (%+v, %v), want DEDICATED_WT_CONTENT", before, err)
	}

	// Remove the dedicated worktree directory from disk.
	if err := os.RemoveAll(wtDir); err != nil {
		t.Fatalf("RemoveAll(wtDir): %v", err)
	}

	// 1. ResolveSessionWorkspace must fail with ErrDedicatedWorkspaceMissing (and wrap ErrWorkspaceMissing).
	if _, err := env.mgr.ResolveSessionWorkspace(ctx, sess.ID); !errors.Is(err, workspace.ErrDedicatedWorkspaceMissing) || !errors.Is(err, workspace.ErrWorkspaceMissing) {
		t.Fatalf("ResolveSessionWorkspace = %v, want ErrDedicatedWorkspaceMissing", err)
	}

	// 2. ReadFile (both SessionID-only and SessionID+ProjectID) must NOT read project default or CWD.
	for _, req := range []workspace.ReadFileRequest{
		{SessionID: sess.ID, Path: "sentinel.txt"},
		{SessionID: sess.ID, ProjectID: proj.ID, Path: "sentinel.txt"},
	} {
		if res, err := env.mgr.ReadFile(ctx, req); !errors.Is(err, workspace.ErrDedicatedWorkspaceMissing) {
			t.Fatalf("ReadFile(%+v) = (%+v, %v), want ErrDedicatedWorkspaceMissing", req, res, err)
		}
	}

	// 3. WriteFile must fail with ErrDedicatedWorkspaceMissing and leave project/CWD untouched.
	if _, err := env.mgr.WriteFile(ctx, workspace.WriteFileRequest{
		SessionID: sess.ID,
		ProjectID: proj.ID,
		Path:      "sentinel.txt",
		Content:   "SHOULD_NOT_WRITE\n",
	}); !errors.Is(err, workspace.ErrDedicatedWorkspaceMissing) {
		t.Fatalf("WriteFile = %v, want ErrDedicatedWorkspaceMissing", err)
	}

	// 4. EditFile must fail with ErrDedicatedWorkspaceMissing and leave project/CWD untouched.
	if _, err := env.mgr.EditFile(ctx, workspace.EditFileRequest{
		SessionID: sess.ID,
		Path:      "sentinel.txt",
		OldText:   "PROJECT_DEFAULT_CONTENT",
		NewText:   "CORRUPTED",
	}); !errors.Is(err, workspace.ErrDedicatedWorkspaceMissing) {
		t.Fatalf("EditFile = %v, want ErrDedicatedWorkspaceMissing", err)
	}

	// 5. ListDir must fail with ErrDedicatedWorkspaceMissing.
	if _, err := env.mgr.ListDir(ctx, workspace.ListDirRequest{SessionID: sess.ID, ProjectID: proj.ID}); !errors.Is(err, workspace.ErrDedicatedWorkspaceMissing) {
		t.Fatalf("ListDir = %v, want ErrDedicatedWorkspaceMissing", err)
	}

	// 6. Tool path operations with relative paths must fail with ErrDedicatedWorkspaceMissing without
	// touching the project, scratch, or CWD directories; absolute paths keep working (#148).
	if _, err := env.mgr.ReadPath(ctx, workspace.ReadFileRequest{SessionID: sess.ID, Path: "sentinel.txt"}); !errors.Is(err, workspace.ErrDedicatedWorkspaceMissing) {
		t.Fatalf("ReadPath relative = %v, want ErrDedicatedWorkspaceMissing", err)
	}
	if _, err := env.mgr.WritePath(ctx, workspace.WriteFileRequest{SessionID: sess.ID, Path: "sentinel.txt", Content: "SHOULD_NOT_WRITE\n"}); !errors.Is(err, workspace.ErrDedicatedWorkspaceMissing) {
		t.Fatalf("WritePath relative = %v, want ErrDedicatedWorkspaceMissing", err)
	}
	if _, err := env.mgr.EditPath(ctx, workspace.EditFileRequest{SessionID: sess.ID, Path: "sentinel.txt", OldText: "PROJECT_DEFAULT_CONTENT", NewText: "CORRUPTED"}); !errors.Is(err, workspace.ErrDedicatedWorkspaceMissing) {
		t.Fatalf("EditPath relative = %v, want ErrDedicatedWorkspaceMissing", err)
	}
	if _, err := os.Stat(filepath.Join(scratchRoot, sess.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("scratch directory must not be created as a fallback (err=%v)", err)
	}
	if res, err := env.mgr.ReadPath(ctx, workspace.ReadFileRequest{SessionID: sess.ID, Path: projFile}); err != nil || res.Content != "PROJECT_DEFAULT_CONTENT\n" {
		t.Fatalf("ReadPath absolute with missing dedicated dir = (%+v, %v), want project content", res, err)
	}

	// 7. InspectSessionWorkspace reports dedicated missing without falling back to project.
	status, err := env.mgr.InspectSessionWorkspace(ctx, sess.ID)
	if err != nil {
		t.Fatalf("InspectSessionWorkspace: %v", err)
	}
	if !status.Bound || !status.Dedicated || status.Source != workspace.ScopeSession || status.DirReady || status.BlockingReason != workspace.ReasonDedicatedWorkspaceMissing {
		t.Fatalf("unexpected InspectSessionWorkspace status: %+v", status)
	}

	// 8. Verify neither project default nor process CWD files were ever modified.
	if got := readDiskFile(t, projFile); got != "PROJECT_DEFAULT_CONTENT\n" {
		t.Fatalf("project default file was modified: %q", got)
	}
	if got := readDiskFile(t, cwdFile); got != "PROCESS_CWD_CONTENT\n" {
		t.Fatalf("process CWD file was modified: %q", got)
	}
}

// TestInvariant3_DedicatedBindingTakesPrecedenceOverProject verifies that a dedicated session
// binding takes precedence over the project default directory until explicitly unbound.
func TestInvariant3_DedicatedBindingTakesPrecedenceOverProject(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := openTestEnv(t)
	proj, sess := createProjectAndSession(t, env.store)

	projDir := t.TempDir()
	writeDiskFile(t, projDir, "info.txt", "from-project\n")
	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, projDir); err != nil {
		t.Fatalf("BindProjectDir: %v", err)
	}

	wtDir := t.TempDir()
	writeDiskFile(t, wtDir, "info.txt", "from-worktree\n")
	if _, err := env.mgr.BindSessionDir(ctx, sess.ID, wtDir); err != nil {
		t.Fatalf("BindSessionDir: %v", err)
	}

	if res, err := env.mgr.ReadFile(ctx, workspace.ReadFileRequest{SessionID: sess.ID, Path: "info.txt"}); err != nil || res.Content != "from-worktree\n" {
		t.Fatalf("ReadFile with dedicated binding = (%+v, %v), want from-worktree", res, err)
	}
	if res, err := env.mgr.ReadPath(ctx, workspace.ReadFileRequest{SessionID: sess.ID, Path: "info.txt"}); err != nil || res.Content != "from-worktree\n" {
		t.Fatalf("ReadPath with dedicated binding = (%+v, %v), want from-worktree", res, err)
	}

	// Once the dedicated binding is explicitly unbound, session uses the project default again.
	if err := env.mgr.UnbindSessionDir(ctx, sess.ID); err != nil {
		t.Fatalf("UnbindSessionDir: %v", err)
	}
	res, err := env.mgr.ReadFile(ctx, workspace.ReadFileRequest{SessionID: sess.ID, Path: "info.txt"})
	if err != nil || res.Content != "from-project\n" {
		t.Fatalf("ReadFile after unbinding dedicated worktree = (%+v, %v), want from-project", res, err)
	}
}

func TestResolve_MissingEntitiesReturnStoreNotFound(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := openTestEnv(t)

	if _, err := env.mgr.ResolveProjectWorkspace(ctx, "no-such-proj"); !errors.Is(err, store.ErrNotFound) || errors.Is(err, workspace.ErrWorkspaceUnbound) {
		t.Fatalf("ResolveProjectWorkspace missing = %v, want store.ErrNotFound (not ErrWorkspaceUnbound)", err)
	}
	if _, err := env.mgr.ResolveSessionWorkspace(ctx, "no-such-sess"); !errors.Is(err, store.ErrNotFound) || errors.Is(err, workspace.ErrWorkspaceUnbound) {
		t.Fatalf("ResolveSessionWorkspace missing = %v, want store.ErrNotFound (not ErrWorkspaceUnbound)", err)
	}
	if _, err := env.mgr.ListDir(ctx, workspace.ListDirRequest{ProjectID: "no-such-proj"}); !errors.Is(err, store.ErrNotFound) || errors.Is(err, workspace.ErrWorkspaceUnbound) {
		t.Fatalf("ListDir missing project = %v, want store.ErrNotFound", err)
	}
	if _, err := env.mgr.ReadFile(ctx, workspace.ReadFileRequest{SessionID: "no-such-sess", Path: "a.txt"}); !errors.Is(err, store.ErrNotFound) || errors.Is(err, workspace.ErrWorkspaceUnbound) {
		t.Fatalf("ReadFile missing session = %v, want store.ErrNotFound", err)
	}
	if _, err := env.mgr.ReadFile(ctx, workspace.ReadFileRequest{SessionID: "no-such-sess", ProjectID: "no-such-proj", Path: "a.txt"}); !errors.Is(err, store.ErrNotFound) || errors.Is(err, workspace.ErrWorkspaceUnbound) {
		t.Fatalf("ReadFile missing session+project = %v, want store.ErrNotFound", err)
	}
	if _, err := env.mgr.ReadPath(ctx, workspace.ReadFileRequest{SessionID: "no-such-sess", Path: "a.txt"}); !errors.Is(err, store.ErrNotFound) || errors.Is(err, workspace.ErrWorkspaceUnbound) {
		t.Fatalf("ReadPath relative missing session = %v, want store.ErrNotFound", err)
	}
}

func TestBindings_TrailingSpaceDirPreservedAndSchemaCheckRejectsNullFKs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := openTestEnv(t)
	proj, sess := createProjectAndSession(t, env.store)

	// Verify SQLite CHECK enforces non-null scope foreign keys (preventing NULL=scope_id bypass).
	err := env.store.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO local_dir_bindings (scope_type, scope_id, project_id, session_id, root_path, created_at, updated_at)
			 VALUES ('project', ?, NULL, NULL, '/tmp', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`,
			proj.ID,
		)
		return err
	})
	if err == nil {
		t.Fatal("expected CHECK constraint failure for project binding with NULL project_id")
	}
	err = env.store.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO local_dir_bindings (scope_type, scope_id, project_id, session_id, root_path, created_at, updated_at)
			 VALUES ('session', ?, NULL, NULL, '/tmp', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`,
			sess.ID,
		)
		return err
	})
	if err == nil {
		t.Fatal("expected CHECK constraint failure for session binding with NULL session_id")
	}

	if runtime.GOOS == "windows" {
		return
	}

	// Distinct sibling directories differing only by a trailing space.
	parent := t.TempDir()
	trimmedDir := filepath.Join(parent, "project")
	spacedDir := filepath.Join(parent, "project ")
	if err := os.MkdirAll(trimmedDir, 0o750); err != nil {
		t.Fatalf("MkdirAll trimmedDir: %v", err)
	}
	if err := os.MkdirAll(spacedDir, 0o750); err != nil {
		t.Fatalf("MkdirAll spacedDir: %v", err)
	}
	writeDiskFile(t, trimmedDir, "marker.txt", "TRIMMED_DIR\n")
	writeDiskFile(t, spacedDir, "marker.txt", "SPACED_DIR\n")

	b, err := env.mgr.BindProjectDir(ctx, proj.ID, spacedDir)
	if err != nil {
		t.Fatalf("BindProjectDir spacedDir: %v", err)
	}
	if b.RootPath != spacedDir {
		t.Fatalf("RootPath = %q, want %q (trailing space lost)", b.RootPath, spacedDir)
	}
	res, err := env.mgr.ReadFile(ctx, workspace.ReadFileRequest{SessionID: sess.ID, Path: "marker.txt"})
	if err != nil || res.Content != "SPACED_DIR\n" {
		t.Fatalf("ReadFile from spacedDir = (%+v, %v), want SPACED_DIR", res, err)
	}
}

func TestInspect_Unopenable000DirectoryBlocked(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("000 directory permission enforcement requires non-root Unix")
	}
	t.Parallel()
	ctx := context.Background()
	env := openTestEnv(t)
	proj, sess := createProjectAndSession(t, env.store)

	projDir := filepath.Join(t.TempDir(), "locked-proj")
	if err := os.MkdirAll(projDir, 0o750); err != nil {
		t.Fatalf("MkdirAll projDir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(projDir, 0o750) })

	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, projDir); err != nil {
		t.Fatalf("BindProjectDir: %v", err)
	}
	if err := os.Chmod(projDir, 0o000); err != nil {
		t.Fatalf("Chmod 0000: %v", err)
	}

	if _, err := env.mgr.ResolveProjectWorkspace(ctx, proj.ID); !errors.Is(err, workspace.ErrWorkspaceMissing) {
		t.Fatalf("ResolveProjectWorkspace on 000 dir = %v, want ErrWorkspaceMissing", err)
	}
	stProj, err := env.mgr.InspectProjectWorkspace(ctx, proj.ID)
	if err != nil {
		t.Fatalf("InspectProjectWorkspace: %v", err)
	}
	if stProj.DirReady || stProj.BlockingReason != workspace.ReasonWorkspaceMissing {
		t.Fatalf("expected DirReady=false workspace_missing for 000 dir, got %+v", stProj)
	}

	// Same check for a dedicated session directory: must report ErrDedicatedWorkspaceMissing.
	wtDir := filepath.Join(t.TempDir(), "locked-wt")
	if err := os.MkdirAll(wtDir, 0o750); err != nil {
		t.Fatalf("MkdirAll wtDir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(wtDir, 0o750) })

	if _, err := env.mgr.BindSessionDir(ctx, sess.ID, wtDir); err != nil {
		t.Fatalf("BindSessionDir: %v", err)
	}
	if err := os.Chmod(wtDir, 0o000); err != nil {
		t.Fatalf("Chmod wtDir 0000: %v", err)
	}
	if _, err := env.mgr.ResolveSessionWorkspace(ctx, sess.ID); !errors.Is(err, workspace.ErrDedicatedWorkspaceMissing) {
		t.Fatalf("ResolveSessionWorkspace on 000 dedicated dir = %v, want ErrDedicatedWorkspaceMissing", err)
	}
	stSess, err := env.mgr.InspectSessionWorkspace(ctx, sess.ID)
	if err != nil {
		t.Fatalf("InspectSessionWorkspace: %v", err)
	}
	if stSess.DirReady || stSess.BlockingReason != workspace.ReasonDedicatedWorkspaceMissing {
		t.Fatalf("unexpected 000 dedicated status: %+v", stSess)
	}
}
