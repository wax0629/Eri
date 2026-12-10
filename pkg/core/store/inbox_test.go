package store_test

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
)

func TestEventInboxIdempotentDedup(t *testing.T) {
	t.Parallel()

	st := openTestStore(t)
	ctx := context.Background()
	_, sess1 := seedProjectSession(t, st)
	sess2, err := st.CreateSession(ctx, store.Session{Title: "Session 2"})
	if err != nil {
		t.Fatal(err)
	}

	// Concurrent 16 goroutines enqueueing identical IdempotencyKey: exactly 1 inserts, 15 deduplicate.
	const racers = 16
	var insertedCount atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range racers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			ev, inserted, err := st.EnqueueEvent(ctx, store.InboxEvent{
				IdempotencyKey: "github:pr46:review:1", SessionID: sess1.ID, Type: "user_message",
				Payload: json.RawMessage(`{"text":"hello"}`),
			})
			if err != nil {
				t.Errorf("EnqueueEvent() failed: %v", err)
				return
			}
			if ev.IdempotencyKey != "github:pr46:review:1" {
				t.Errorf("got IdempotencyKey %q, want github:pr46:review:1", ev.IdempotencyKey)
			}
			if inserted {
				insertedCount.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()

	if insertedCount.Load() != 1 {
		t.Fatalf("insertedCount = %d, want 1", insertedCount.Load())
	}
	if n := rawCount(t, st.DB(), `SELECT COUNT(*) FROM event_inbox WHERE idempotency_key = 'github:pr46:review:1'`); n != 1 {
		t.Fatalf("db row count = %d, want 1", n)
	}
	gotEv, err := st.GetEvent(ctx, "github:pr46:review:1")
	if err != nil || gotEv.SessionID != sess1.ID {
		t.Fatalf("GetEvent() = (%+v, %v)", gotEv, err)
	}
	_, missingEvErr := st.GetEvent(ctx, "missing_evt")
	assertErrIs(t, missingEvErr, store.ErrNotFound)

	// Reusing the same IdempotencyKey across a different session fails with ErrConflict.
	_, _, err = st.EnqueueEvent(ctx, store.InboxEvent{
		IdempotencyKey: "github:pr46:review:1", SessionID: sess2.ID, Type: "user_message",
	})
	assertErrIs(t, err, store.ErrConflict)
	_, _, err = st.EnqueueEvent(ctx, store.InboxEvent{IdempotencyKey: "", SessionID: sess1.ID, Type: "user_message"})
	assertErrIs(t, err, store.ErrInvalidInput)
	_, _, err = st.EnqueueEvent(ctx, store.InboxEvent{
		IdempotencyKey: "bad_payload", SessionID: sess1.ID, Type: "user_message", Payload: json.RawMessage("{bad"),
	})
	assertErrIs(t, err, store.ErrInvalidInput)
}

func TestClaimNextRunnableSessionSerialPerSessionAndPausedQueue(t *testing.T) {
	t.Parallel()

	st := openTestStore(t)
	ctx := context.Background()

	sessA, err := st.CreateSession(ctx, store.Session{Title: "A"})
	if err != nil {
		t.Fatal(err)
	}
	sessB, err := st.CreateSession(ctx, store.Session{Title: "B"})
	if err != nil {
		t.Fatal(err)
	}
	sessC, err := st.CreateSession(ctx, store.Session{Title: "C-Paused", Paused: true})
	if err != nil {
		t.Fatal(err)
	}
	archAt := time.Now().UTC()
	sessD, err := st.CreateSession(ctx, store.Session{Title: "D-Archived", ArchivedAt: &archAt})
	if err != nil {
		t.Fatal(err)
	}

	enqueue := func(sessID, key string) {
		if _, _, err := st.EnqueueEvent(ctx, store.InboxEvent{IdempotencyKey: key, SessionID: sessID, Type: "user_message"}); err != nil {
			t.Fatal(err)
		}
	}
	enqueue(sessA.ID, "a1")
	enqueue(sessA.ID, "a2")
	enqueue(sessB.ID, "b1")
	enqueue(sessC.ID, "c1")
	enqueue(sessD.ID, "d1")

	// 12 workers concurrently race ClaimNextRunnableSession:
	// at most 1 run for A (a1), 1 run for B (b1), and 0 for paused C or archived D.
	const workers = 12
	var mu sync.Mutex
	var claimed []*store.ClaimedSessionRun
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			got, err := st.ClaimNextRunnableSession(ctx, "full")
			if err != nil {
				t.Errorf("ClaimNextRunnableSession() error: %v", err)
				return
			}
			if got != nil {
				mu.Lock()
				claimed = append(claimed, got)
				mu.Unlock()
			}
		}()
	}
	close(start)
	wg.Wait()

	if len(claimed) != 2 {
		t.Fatalf("claimed count = %d, want 2 (1 for A, 1 for B)", len(claimed))
	}
	seenSessions := map[string]string{}
	for _, c := range claimed {
		seenSessions[c.Event.SessionID] = c.Event.IdempotencyKey
		if c.Run.Epoch != 1 || c.Run.Status != store.RunStatusRunning || c.Run.StartedAt == nil {
			t.Fatalf("claimed run invalid: %+v", c.Run)
		}
	}
	if seenSessions[sessA.ID] != "a1" || seenSessions[sessB.ID] != "b1" {
		t.Fatalf("unexpected claimed events: %+v", seenSessions)
	}

	// Completing A's first run unlocks A's queued second event a2.
	var runAID string
	for _, c := range claimed {
		if c.Event.SessionID == sessA.ID {
			runAID = c.Run.ID
		}
	}
	if _, err := st.TransitionRunStatus(ctx, store.TransitionRunParams{
		RunID: runAID, ExpectedEpoch: 1, ToStatus: store.RunStatusCompleted, StopReason: model.StopReasonStop,
	}); err != nil {
		t.Fatal(err)
	}
	nextA, err := st.ClaimNextRunnableSession(ctx, "readonly")
	if err != nil || nextA == nil || nextA.Event.IdempotencyKey != "a2" || nextA.Run.ToolProfile != "readonly" {
		t.Fatalf("next claim after A completed = (%+v, %v), want a2", nextA, err)
	}

	// Paused C remains pending until unpaused via optimistic UpdateSession.
	pendingC, err := st.ListPendingEvents(ctx, sessC.ID)
	if err != nil || len(pendingC) != 1 || pendingC[0].IdempotencyKey != "c1" {
		t.Fatalf("pendingC = (%+v, %v), want [c1]", pendingC, err)
	}
	sessC.Paused = false
	if _, err := st.UpdateSession(ctx, sessC); err != nil {
		t.Fatal(err)
	}
	nextC, err := st.ClaimNextRunnableSession(ctx, "full")
	if err != nil || nextC == nil || nextC.Event.IdempotencyKey != "c1" {
		t.Fatalf("next claim after unpausing C = (%+v, %v), want c1", nextC, err)
	}

	// Archived D remains skipped until unarchived (ArchivedAt = nil).
	if none, err := st.ClaimNextRunnableSession(ctx, "full"); err != nil || none != nil {
		t.Fatalf("archived session claimed = (%+v, %v), want nil", none, err)
	}
	sessD.ArchivedAt = nil
	if _, err := st.UpdateSession(ctx, sessD); err != nil {
		t.Fatal(err)
	}
	nextD, err := st.ClaimNextRunnableSession(ctx, "full")
	if err != nil || nextD == nil || nextD.Event.IdempotencyKey != "d1" {
		t.Fatalf("next claim after unarchiving D = (%+v, %v), want d1", nextD, err)
	}
}

func TestClaimSessionEventsCoalescingAndMultiHandleWAL(t *testing.T) {
	t.Parallel()

	st1 := openTestStore(t)
	ctx := context.Background()
	_, sess := seedProjectSession(t, st1)
	run := seedActiveRun(t, st1, sess.ID)

	for i := range 3 {
		if _, _, err := st1.EnqueueEvent(ctx, store.InboxEvent{
			IdempotencyKey: fmt.Sprintf("batch_%d", i), SessionID: sess.ID, Type: "user_message",
		}); err != nil {
			t.Fatal(err)
		}
	}
	claimed, err := st1.ClaimSessionEvents(ctx, sess.ID, run.ID, 2)
	if err != nil || len(claimed) != 2 || claimed[0].IdempotencyKey != "batch_0" || claimed[1].IdempotencyKey != "batch_1" {
		t.Fatalf("ClaimSessionEvents(limit=2) = (%+v, %v)", claimed, err)
	}

	// Open a second *Store handle to the same WAL state.db and write/read concurrently.
	st2, err := store.Open(st1.Path())
	if err != nil {
		t.Fatalf("second Open(%q) failed: %v", st1.Path(), err)
	}
	t.Cleanup(func() { _ = st2.Close() })

	var wg sync.WaitGroup
	for i := range 10 {
		wg.Add(2)
		go func(n int) {
			defer wg.Done()
			if _, err := st1.AppendMessage(ctx, store.StoredMessage{
				SessionID: sess.ID, Role: model.RoleUser, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: fmt.Sprintf("h1-%d", n)}},
			}); err != nil {
				t.Errorf("st1 AppendMessage: %v", err)
			}
		}(i)
		go func(n int) {
			defer wg.Done()
			if _, _, err := st2.EnqueueEvent(ctx, store.InboxEvent{
				IdempotencyKey: fmt.Sprintf("cross_%d", n), SessionID: sess.ID, Type: "timer_cron",
			}); err != nil {
				t.Errorf("st2 EnqueueEvent: %v", err)
			}
		}(i)
	}
	wg.Wait()

	msgs, err := st2.ListMessages(ctx, sess.ID)
	if err != nil || len(msgs) != 10 {
		t.Fatalf("ListMessages from st2 = (len=%d, %v), want 10", len(msgs), err)
	}
	pending, err := st1.ListPendingEvents(ctx, sess.ID)
	if err != nil || len(pending) != 11 {
		t.Fatalf("ListPendingEvents from st1 = (len=%d, %v), want 11", len(pending), err)
	}
	allPending, err := st1.ListPendingEvents(ctx, "")
	if err != nil || len(allPending) != 11 {
		t.Fatalf("ListPendingEvents(all) = (len=%d, %v), want 11", len(allPending), err)
	}

	// ClaimSessionEvents rejects paused sessions, archived sessions, and cross-session runs.
	sess.Paused = true
	if sess, err = st1.UpdateSession(ctx, sess); err != nil {
		t.Fatal(err)
	}
	_, pausedClaimErr := st1.ClaimSessionEvents(ctx, sess.ID, run.ID, 1)
	assertErrIs(t, pausedClaimErr, store.ErrConflict)

	nowArch := time.Now().UTC()
	sess.Paused = false
	sess.ArchivedAt = &nowArch
	if sess, err = st1.UpdateSession(ctx, sess); err != nil {
		t.Fatal(err)
	}
	_, archivedClaimErr := st1.ClaimSessionEvents(ctx, sess.ID, run.ID, 1)
	assertErrIs(t, archivedClaimErr, store.ErrConflict)

	otherSess, err := st1.CreateSession(ctx, store.Session{Title: "Other"})
	if err != nil {
		t.Fatal(err)
	}
	_, crossClaimErr := st1.ClaimSessionEvents(ctx, otherSess.ID, run.ID, 1)
	assertErrIs(t, crossClaimErr, store.ErrInvalidInput)
}
