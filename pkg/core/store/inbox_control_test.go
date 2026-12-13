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
	sess, err := legacy.CreateSession(ctx, Session{})
	if err != nil {
		t.Fatal(err)
	}
	ev, _, err := legacy.EnqueueEvent(ctx, InboxEvent{SessionID: sess.ID, IdempotencyKey: "old", Type: "steer"})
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
	run, err := reopened.CreateRun(ctx, Run{SessionID: sess.ID, Status: RunStatusRunning})
	if err != nil {
		t.Fatal(err)
	}
	retry, err := reopened.ExpediteInboxEvent(ctx, ExpediteInboxParams{EventID: ev.ID, ActiveRunID: run.ID})
	if err != nil || retry.InterruptRunID != "" || retry.Event.ID != ev.ID || retry.Event.Status != InboxEventStatusPending {
		t.Fatalf("retry after restart = %+v, %v", retry, err)
	}
}
