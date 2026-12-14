package store

import (
	"database/sql"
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
