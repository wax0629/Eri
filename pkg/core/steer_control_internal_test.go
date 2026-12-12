package core

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/wax0629/eri/pkg/core/store"
)

func activeControlSlot(t *testing.T) (*Runtime, *activeSessionSlot, store.Run, context.Context) {
	t.Helper()
	rt, err := New(WithHome(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	sess, err := rt.Store().CreateSession(t.Context(), store.Session{})
	if err != nil {
		t.Fatal(err)
	}
	run, err := rt.Store().CreateRun(t.Context(), store.Run{SessionID: sess.ID, Status: store.RunStatusRunning})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	slot := &activeSessionSlot{sessionID: sess.ID, runID: run.ID, releasedCh: make(chan struct{}), runCancel: cancel}
	rt.registerActiveSlot(slot)
	t.Cleanup(func() { rt.unregisterActiveSlot(sess.ID, slot) })
	for _, key := range []string{"a", "b"} {
		if _, err := rt.Steer(ctx, SteerRequest{SessionID: sess.ID, IdempotencyKey: key, Text: key}); err != nil {
			t.Fatal(err)
		}
	}
	return rt, slot, run, ctx
}

func TestInboxControlRollbackKeepsActiveQueueInvariant7(t *testing.T) {
	t.Parallel()
	rt, slot, run, ctx := activeControlSlot(t)
	ids := []string{slot.steerQueue[0].EventID, slot.steerQueue[1].EventID}
	seq := rt.events.SnapshotSeq()
	// Fail the second row of the transfer, after writing its retry marker.
	if _, err := rt.Store().DB().ExecContext(ctx, `CREATE TRIGGER reject_control
		BEFORE UPDATE OF status, run_id ON event_inbox WHEN OLD.idempotency_key = 'b'
		BEGIN SELECT RAISE(ABORT, 'injected failure'); END`); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := rt.CancelInboxEvent(ctx, ids[1]); err == nil || ok {
		t.Fatalf("cancel = %v, %v", ok, err)
	}
	if _, err := rt.ExpediteInboxEvent(ctx, ids[1]); err == nil {
		t.Fatal("expedite unexpectedly succeeded")
	}
	if ctx.Err() != nil || slot.phase != slotPhaseActive || len(slot.steerQueue) != 2 || rt.events.SnapshotSeq() != seq {
		t.Fatalf("failed controls changed slot, context or event stream: %+v", slot)
	}
	for i, id := range ids {
		ev, err := rt.Store().GetEventByID(ctx, id)
		if err != nil || ev.Status != store.InboxEventStatusPending || ev.RunID != run.ID || slot.steerQueue[i].EventID != id {
			t.Fatalf("rollback event = %+v, %v", ev, err)
		}
	}
	if _, err := rt.Store().DB().ExecContext(ctx, "DROP TRIGGER reject_control"); err != nil {
		t.Fatal(err)
	}
	res, err := rt.ExpediteInboxEvent(ctx, ids[1])
	if err != nil || res.AbortedRunID != run.ID || ctx.Err() == nil || len(slot.steerQueue) != 0 {
		t.Fatalf("retry failed to interrupt: %+v, %v", res, err)
	}
}

func TestInboxControlWaitsForDrainedBatchCommitInvariant7(t *testing.T) {
	t.Parallel()
	rt, slot, run, runCtx := activeControlSlot(t)
	drained := slot.drainSteers()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cancelDone, expediteDone := make(chan error, 1), make(chan error, 1)
	go func() {
		_, _, err := rt.CancelInboxEvent(ctx, drained[0].EventID)
		cancelDone <- err
	}()
	go func() {
		res, err := rt.ExpediteInboxEvent(ctx, drained[1].EventID)
		if err == nil && (res.Disposition != ExpediteAlreadyClaimed || res.Event.RunID != run.ID || res.AbortedRunID != "") {
			err = errors.New("expedite did not observe the committed claim")
		}
		expediteDone <- err
	}()
	// Hold the real CommitRunStep until both controls observe the drain gap.
	for {
		rt.events.mu.Lock()
		n := len(rt.events.subs)
		rt.events.mu.Unlock()
		if n == 2 {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("controls did not wait for commit")
		case <-time.After(time.Millisecond):
		}
	}
	if _, ok, err := rt.commitSteerMessages(runCtx, run, 1, drained); err != nil || !ok {
		t.Fatalf("commit = %v, %v", ok, err)
	}
	if err := <-cancelDone; !errors.Is(err, store.ErrInvalidTransition) {
		t.Fatalf("cancel error = %v", err)
	}
	if err := <-expediteDone; err != nil || runCtx.Err() != nil {
		t.Fatalf("expedite error = %v, run = %v", err, runCtx.Err())
	}
}
