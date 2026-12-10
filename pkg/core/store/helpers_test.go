package store_test

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	"github.com/wax0629/eri/pkg/core/store"
)

func openTestStore(t *testing.T, opts ...store.Option) *store.Store {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "state.db")
	st, err := store.Open(dbPath, opts...)
	if err != nil {
		t.Fatalf("store.Open(%q) failed: %v", dbPath, err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func seedProjectSession(t *testing.T, st *store.Store) (store.Project, store.Session) {
	t.Helper()
	ctx := context.Background()
	prj, err := st.CreateProject(ctx, store.Project{Name: "Eri Core", RepoRef: "github.com/wax0629/eri"})
	if err != nil {
		t.Fatalf("CreateProject() failed: %v", err)
	}
	sess, err := st.CreateSession(ctx, store.Session{
		ProjectID:   prj.ID,
		Title:       "Test Session",
		ActiveModel: "anthropic/claude-sonnet-4-5",
	})
	if err != nil {
		t.Fatalf("CreateSession() failed: %v", err)
	}
	return prj, sess
}

func seedActiveRun(t *testing.T, st *store.Store, sessionID string) store.Run {
	t.Helper()
	run, err := st.CreateRun(context.Background(), store.Run{
		SessionID: sessionID,
		Status:    store.RunStatusRunning,
	})
	if err != nil {
		t.Fatalf("CreateRun() failed: %v", err)
	}
	return run
}

func assertErrIs(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("err = %v, want errors.Is(..., %v)", err, want)
	}
}

func rawCount(t *testing.T, db *sql.DB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("rawCount(%q) failed: %v", query, err)
	}
	return n
}

func rawQueryNullFloat(t *testing.T, db *sql.DB, query string, args ...any) (sql.NullString, sql.NullFloat64, string) {
	t.Helper()
	var usage sql.NullString
	var costUSD sql.NullFloat64
	var status string
	if err := db.QueryRow(query, args...).Scan(&usage, &costUSD, &status); err != nil {
		t.Fatalf("rawQueryNullFloat(%q) failed: %v", query, err)
	}
	return usage, costUSD, status
}
