package store

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
)

func TestInboxControlUpgradePreservesPendingAndExpediteRetry(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "state.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	legacy := &Store{db: db, path: path, writeSem: make(chan struct{}, 1)}
	t.Cleanup(func() { _ = legacy.Close() })
	if err := legacy.applyMigrations(ctx, coreMigrationNamespace, coreMigrations[:2]); err != nil {
		t.Fatal(err)
	}
	sessID := NewSessionID()
	nowStr := formatTime(nowUTC())
	if _, err := db.ExecContext(ctx, `INSERT INTO sessions (id, created_at, updated_at) VALUES (?, ?, ?)`, sessID, nowStr, nowStr); err != nil {
		t.Fatal(err)
	}
	ev, _, err := legacy.EnqueueEvent(ctx, InboxEvent{SessionID: sessID, IdempotencyKey: "old", Type: "steer"})
	if err != nil {
		t.Fatal(err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	upgradedSess, err := st.GetSession(ctx, sessID)
	if err != nil || upgradedSess.ThinkingLevel != "" {
		t.Fatalf("upgraded session = %+v, %v", upgradedSess, err)
	}
	out, err := st.ExpediteInboxEvent(ctx, ExpediteInboxParams{EventID: ev.ID})
	if err != nil || out.Event.Status != InboxEventStatusPending || out.Event.IdempotencyKey != ev.IdempotencyKey {
		t.Fatalf("upgraded event = %+v, %v", out, err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	run, err := reopened.CreateRun(ctx, Run{SessionID: sessID, Status: RunStatusRunning})
	if err != nil {
		t.Fatal(err)
	}
	retry, err := reopened.ExpediteInboxEvent(ctx, ExpediteInboxParams{EventID: ev.ID, ActiveRunID: run.ID})
	if err != nil || retry.InterruptRunID != "" || retry.Event.ID != ev.ID || retry.Event.Status != InboxEventStatusPending {
		t.Fatalf("retry after restart = %+v, %v", retry, err)
	}
}

func TestSessionThinkingLevelUpgradeFromV3(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "state-v3.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	legacy := &Store{db: db, path: path, writeSem: make(chan struct{}, 1)}
	t.Cleanup(func() { _ = legacy.Close() })
	if err := legacy.applyMigrations(ctx, coreMigrationNamespace, coreMigrations[:3]); err != nil {
		t.Fatal(err)
	}
	sessID := NewSessionID()
	nowStr := formatTime(nowUTC())
	if _, err := db.ExecContext(ctx, `INSERT INTO sessions (id, title, active_model, created_at, updated_at) VALUES (?, ?, ?, ?, ?)`,
		sessID, "Legacy V3", "openai/gpt-5", nowStr, nowStr); err != nil {
		t.Fatal(err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}

	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	got, err := st.GetSession(ctx, sessID)
	if err != nil {
		t.Fatalf("GetSession after v3->v4 upgrade: %v", err)
	}
	if got.Title != "Legacy V3" || got.ActiveModel != "openai/gpt-5" || got.ThinkingLevel != "" {
		t.Fatalf("upgraded session = %+v, want empty ThinkingLevel", got)
	}
	got.ThinkingLevel = "high"
	updated, err := st.UpdateSession(ctx, got)
	if err != nil || updated.ThinkingLevel != "high" || updated.Version != 2 {
		t.Fatalf("UpdateSession after v3->v4 upgrade = %+v, %v", updated, err)
	}
}

func TestOpenReadOnlyLegacyV3SessionsCompatible(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "state-v3-ro.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	legacy := &Store{db: db, path: path, writeSem: make(chan struct{}, 1)}
	t.Cleanup(func() { _ = legacy.Close() })
	if err := legacy.applyMigrations(ctx, coreMigrationNamespace, coreMigrations[:3]); err != nil {
		t.Fatal(err)
	}
	sessID := NewSessionID()
	nowStr := formatTime(nowUTC())
	if _, err := db.ExecContext(ctx, `INSERT INTO sessions (id, title, active_model, created_at, updated_at) VALUES (?, ?, ?, ?, ?)`,
		sessID, "ReadOnly V3", "openai/gpt-5", nowStr, nowStr); err != nil {
		t.Fatal(err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}

	ro, err := OpenReadOnly(path)
	if err != nil {
		t.Fatalf("OpenReadOnly(v3 db): %v", err)
	}
	t.Cleanup(func() { _ = ro.Close() })

	list, err := ro.ListSessions(ctx, ListSessionsFilter{IncludeArchived: true})
	if err != nil {
		t.Fatalf("ListSessions on v3 read-only db: %v", err)
	}
	if len(list) != 1 || list[0].ID != sessID || list[0].Title != "ReadOnly V3" || list[0].ThinkingLevel != "" {
		t.Fatalf("ListSessions = %+v", list)
	}

	got, err := ro.GetSession(ctx, sessID)
	if err != nil {
		t.Fatalf("GetSession on v3 read-only db: %v", err)
	}
	if got.ID != sessID || got.ThinkingLevel != "" {
		t.Fatalf("GetSession = %+v", got)
	}

	page, err := ro.ListSessionsPage(ctx, ListSessionsFilter{IncludeArchived: true}, PageParams{Limit: 10})
	if err != nil {
		t.Fatalf("ListSessionsPage on v3 read-only db: %v", err)
	}
	if len(page.Items) != 1 || page.Items[0].ID != sessID || page.Items[0].ThinkingLevel != "" {
		t.Fatalf("ListSessionsPage = %+v", page)
	}

	// Verify read-only guarantee: no migration ran and writes are rejected.
	if _, err := ro.CreateSession(ctx, Session{Title: "should fail"}); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("CreateSession on read-only v3 db err = %v, want ErrReadOnly", err)
	}
	var maxVersion int
	if err := ro.db.QueryRowContext(ctx, `SELECT MAX(version) FROM schema_migrations WHERE namespace = ?`, coreMigrationNamespace).Scan(&maxVersion); err != nil {
		t.Fatalf("query schema_migrations: %v", err)
	}
	if maxVersion != 3 {
		t.Fatalf("schema version after OpenReadOnly = %d, want 3 (unmodified)", maxVersion)
	}
}
