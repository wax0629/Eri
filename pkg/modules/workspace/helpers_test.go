package workspace_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/wax0629/eri/pkg/core/store"
	"github.com/wax0629/eri/pkg/modules/workspace"
)

type testEnv struct {
	store *store.Store
	mgr   *workspace.Manager
	db    string
}

func openTestEnv(t *testing.T, opts ...workspace.ManagerOption) *testEnv {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "state.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open(%s): %v", dbPath, err)
	}
	t.Cleanup(func() { _ = st.Close() })

	mgr, err := workspace.NewManager(st, opts...)
	if err != nil {
		t.Fatalf("workspace.NewManager: %v", err)
	}
	return &testEnv{store: st, mgr: mgr, db: dbPath}
}

func createProjectAndSession(t *testing.T, st *store.Store) (store.Project, store.Session) {
	t.Helper()
	ctx := context.Background()
	proj, err := st.CreateProject(ctx, store.Project{Name: "test-project"})
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	sess, err := st.CreateSession(ctx, store.Session{ProjectID: proj.ID, Title: "test-session"})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	return proj, sess
}

func writeDiskFile(t *testing.T, rootDir, relSlash, content string) string {
	t.Helper()
	full := filepath.Join(rootDir, filepath.FromSlash(relSlash))
	if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
		t.Fatalf("MkdirAll(%s): %v", full, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
		t.Fatalf("WriteFile(%s): %v", full, err)
	}
	return full
}

func readDiskFile(t *testing.T, fullPath string) string {
	t.Helper()
	raw, err := os.ReadFile(fullPath)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", fullPath, err)
	}
	return string(raw)
}
