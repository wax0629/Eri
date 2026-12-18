package store_test

import (
	"context"
	"encoding/json"
	"errors"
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
	gotByID, err := st.GetEventByID(ctx, gotEv.ID)
	if err != nil || gotByID.ID != gotEv.ID || gotByID.IdempotencyKey != gotEv.IdempotencyKey || gotByID.SessionID != sess1.ID || gotByID.Status != store.InboxEventStatusPending {
		t.Fatalf("GetEventByID() = (%+v, %v)", gotByID, err)
	}
	_, missingEvErr := st.GetEvent(ctx, "missing_evt")
	assertErrIs(t, missingEvErr, store.ErrNotFound)
	_, missingByIDErr := st.GetEventByID(ctx, "evt_missing")
	assertErrIs(t, missingByIDErr, store.ErrNotFound)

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

func TestClaimNextRunnableSessionBatchAtomicityPausedBacklogAndRunningList(t *testing.T) {
	t.Parallel()

	st := openTestStore(t)
	ctx := context.Background()
	_, pausedSess := seedProjectSession(t, st)
	pausedSess.Paused = true
	if _, err := st.UpdateSession(ctx, pausedSess); err != nil {
		t.Fatal(err)
	}
	runSessA, err := st.CreateSession(ctx, store.Session{Title: "RunnableA"})
	if err != nil {
		t.Fatal(err)
	}
	runSessB, err := st.CreateSession(ctx, store.Session{Title: "RunnableB"})
	if err != nil {
		t.Fatal(err)
	}

	// Empty queue returns (nil, nil) via read-only precheck.
	if empty, err := st.ClaimNextRunnableSessionBatch(ctx, store.ClaimSessionBatchParams{CoalesceLimit: 4}); err != nil || empty != nil {
		t.Fatalf("empty ClaimNextRunnableSessionBatch = (%+v, %v), want nil", empty, err)
	}

	// Seed a large backlog on the paused session before any runnable events exist.
	for i := range 200 {
		if _, _, err := st.EnqueueEvent(ctx, store.InboxEvent{
			IdempotencyKey: fmt.Sprintf("paused_%03d", i),
			SessionID:      pausedSess.ID,
			Type:           "user_message",
			Payload:        json.RawMessage(`{"text":"paused"}`),
		}); err != nil {
			t.Fatal(err)
		}
	}
	if none, err := st.ClaimNextRunnableSessionBatch(ctx, store.ClaimSessionBatchParams{CoalesceLimit: 4}); err != nil || none != nil {
		t.Fatalf("paused-only ClaimNextRunnableSessionBatch = (%+v, %v), want nil", none, err)
	}

	// Enqueue runnable events across A and B (A is oldest globally).
	for _, ev := range []store.InboxEvent{
		{IdempotencyKey: "a-1", SessionID: runSessA.ID, Type: "user_message", Payload: json.RawMessage(`{"text":"a1"}`)},
		{IdempotencyKey: "b-1", SessionID: runSessB.ID, Type: "user_message", Payload: json.RawMessage(`{"text":"b1"}`)},
		{IdempotencyKey: "a-2", SessionID: runSessA.ID, Type: "user_message", Payload: json.RawMessage(`{"text":"a2"}`)},
		{IdempotencyKey: "a-3", SessionID: runSessA.ID, Type: "user_message", Payload: json.RawMessage(`{"text":"a3"}`)},
	} {
		if _, _, err := st.EnqueueEvent(ctx, ev); err != nil {
			t.Fatal(err)
		}
	}

	// Failure inside BuildMessage must roll back the entire claim transaction cleanly.
	boom := errors.New("simulated message build failure")
	failedBatch, err := st.ClaimNextRunnableSessionBatch(ctx, store.ClaimSessionBatchParams{
		ToolProfile:   "readonly",
		CoalesceLimit: 2,
		BuildMessage: func(ev store.InboxEvent) (store.StoredMessage, error) {
			if ev.IdempotencyKey == "a-2" {
				return store.StoredMessage{}, boom
			}
			return store.StoredMessage{
				StepNo:  0,
				Role:    model.RoleUser,
				Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: ev.IdempotencyKey}},
			}, nil
		},
	})
	if !errors.Is(err, boom) || failedBatch != nil {
		t.Fatalf("failed ClaimNextRunnableSessionBatch = (%+v, %v), want boom", failedBatch, err)
	}
	if runs, err := st.ListRuns(ctx, runSessA.ID); err != nil || len(runs) != 0 {
		t.Fatalf("runs after rollback = (%+v, %v), want 0", runs, err)
	}
	if msgs, err := st.ListMessages(ctx, runSessA.ID); err != nil || len(msgs) != 0 {
		t.Fatalf("messages after rollback = (%+v, %v), want 0", msgs, err)
	}
	if pending, err := st.ListPendingEvents(ctx, runSessA.ID); err != nil || len(pending) != 3 {
		t.Fatalf("pending events after rollback = (%d, %v), want 3", len(pending), err)
	}

	// Successful atomic batch claim picks A (oldest globally), coalesces [a-1, a-2], and persists both messages.
	batchA, err := st.ClaimNextRunnableSessionBatch(ctx, store.ClaimSessionBatchParams{
		ToolProfile:   "readonly",
		CoalesceLimit: 2,
		BuildMessage: func(ev store.InboxEvent) (store.StoredMessage, error) {
			return store.StoredMessage{
				StepNo:  0,
				Role:    model.RoleUser,
				Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: ev.IdempotencyKey}},
			}, nil
		},
	})
	if err != nil || batchA == nil {
		t.Fatalf("ClaimNextRunnableSessionBatch(A) = (%+v, %v)", batchA, err)
	}
	if batchA.Run.SessionID != runSessA.ID || batchA.Run.ToolProfile != "readonly" || batchA.Run.Epoch != 1 {
		t.Fatalf("batchA.Run = %+v", batchA.Run)
	}
	if len(batchA.Events) != 2 || batchA.Events[0].IdempotencyKey != "a-1" || batchA.Events[1].IdempotencyKey != "a-2" {
		t.Fatalf("batchA.Events = %+v, want [a-1, a-2]", batchA.Events)
	}
	if len(batchA.Messages) != 2 || batchA.Messages[0].RunID != batchA.Run.ID || batchA.Messages[0].Content[0].Text != "a-1" || batchA.Messages[1].Content[0].Text != "a-2" {
		t.Fatalf("batchA.Messages = %+v", batchA.Messages)
	}

	// Next claim skips running A and picks B.
	batchB, err := st.ClaimNextRunnableSessionBatch(ctx, store.ClaimSessionBatchParams{CoalesceLimit: 4})
	if err != nil || batchB == nil || batchB.Run.SessionID != runSessB.ID || len(batchB.Events) != 1 || batchB.Events[0].IdempotencyKey != "b-1" {
		t.Fatalf("ClaimNextRunnableSessionBatch(B) = (%+v, %v)", batchB, err)
	}

	// ListActiveRuns returns both queued and running runs across all sessions, excluding terminal runs.
	queuedRun, err := st.CreateRun(ctx, store.Run{SessionID: pausedSess.ID, Status: store.RunStatusQueued})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.TransitionRunStatus(ctx, store.TransitionRunParams{
		RunID: batchB.Run.ID, ExpectedEpoch: batchB.Run.Epoch, ToStatus: store.RunStatusCompleted, StopReason: model.StopReasonStop,
	}); err != nil {
		t.Fatal(err)
	}
	active, err := st.ListActiveRuns(ctx)
	if err != nil || len(active) != 2 {
		t.Fatalf("ListActiveRuns = (%+v, %v), want 2 active runs", active, err)
	}
	activeIDs := map[string]store.RunStatus{active[0].ID: active[0].Status, active[1].ID: active[1].Status}
	if activeIDs[batchA.Run.ID] != store.RunStatusRunning || activeIDs[queuedRun.ID] != store.RunStatusQueued {
		t.Fatalf("ListActiveRuns statuses = %+v, want %s=running and %s=queued", activeIDs, batchA.Run.ID, queuedRun.ID)
	}
}

func TestClaimNextRunnableSessionBatchScopedToSessionAndListActiveRunsBySession(t *testing.T) {
	t.Parallel()

	st := openTestStore(t)
	ctx := context.Background()

	sessA, err := st.CreateSession(ctx, store.Session{Title: "ScopedA"})
	if err != nil {
		t.Fatal(err)
	}
	sessB, err := st.CreateSession(ctx, store.Session{Title: "ScopedB"})
	if err != nil {
		t.Fatal(err)
	}

	// Enqueue B first (older) and A second (newer), plus an active run on B.
	if _, _, err := st.EnqueueEvent(ctx, store.InboxEvent{
		IdempotencyKey: "scoped-b-1", SessionID: sessB.ID, Type: "user_message",
		Payload: json.RawMessage(`{"text":"do not touch B"}`),
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.EnqueueEvent(ctx, store.InboxEvent{
		IdempotencyKey: "scoped-a-1", SessionID: sessA.ID, Type: "user_message",
		Payload: json.RawMessage(`{"text":"run A"}`),
	}); err != nil {
		t.Fatal(err)
	}

	// Whitespace SessionID must fail validation.
	if _, err := st.ClaimNextRunnableSessionBatch(ctx, store.ClaimSessionBatchParams{SessionID: "  "}); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("whitespace SessionID err = %v, want ErrInvalidInput", err)
	}
	if _, err := st.ListActiveRunsBySession(ctx, "  "); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("ListActiveRunsBySession whitespace err = %v, want ErrInvalidInput", err)
	}

	// Scoped claim on A must skip older runnable B and claim only A.
	batchA, err := st.ClaimNextRunnableSessionBatch(ctx, store.ClaimSessionBatchParams{
		SessionID:     sessA.ID,
		CoalesceLimit: 4,
	})
	if err != nil || batchA == nil || batchA.Run.SessionID != sessA.ID || len(batchA.Events) != 1 || batchA.Events[0].IdempotencyKey != "scoped-a-1" {
		t.Fatalf("scoped claim(A) = (%+v, %v), want scoped-a-1", batchA, err)
	}

	// While A is running and B is still runnable, a second scoped claim on A returns nil without claiming B.
	againA, err := st.ClaimNextRunnableSessionBatch(ctx, store.ClaimSessionBatchParams{SessionID: sessA.ID, CoalesceLimit: 4})
	if err != nil || againA != nil {
		t.Fatalf("second scoped claim(A) while running = (%+v, %v), want (nil, nil)", againA, err)
	}

	// B's event must remain untouched and pending.
	evB, err := st.GetEvent(ctx, "scoped-b-1")
	if err != nil || evB.Status != store.InboxEventStatusPending || evB.RunID != "" || evB.ClaimedAt != nil {
		t.Fatalf("session B event mutated: (%+v, %v)", evB, err)
	}

	// Create an active run on B after claim assertions to verify ListActiveRunsBySession isolation.
	runB, err := st.CreateRun(ctx, store.Run{SessionID: sessB.ID, Status: store.RunStatusQueued})
	if err != nil {
		t.Fatal(err)
	}

	// ListActiveRunsBySession returns only the requested session's active runs.
	activeA, err := st.ListActiveRunsBySession(ctx, sessA.ID)
	if err != nil || len(activeA) != 1 || activeA[0].ID != batchA.Run.ID {
		t.Fatalf("ListActiveRunsBySession(A) = (%+v, %v), want [%s]", activeA, err, batchA.Run.ID)
	}
	activeB, err := st.ListActiveRunsBySession(ctx, sessB.ID)
	if err != nil || len(activeB) != 1 || activeB[0].ID != runB.ID {
		t.Fatalf("ListActiveRunsBySession(B) = (%+v, %v), want [%s]", activeB, err, runB.ID)
	}
}

func TestTaskCompletedInboxEventsExcludedFromNewRunClaims(t *testing.T) {
	t.Parallel()

	st := openTestStore(t)
	ctx := context.Background()

	sess, err := st.CreateSession(ctx, store.Session{Title: "TaskWakeupInbox"})
	if err != nil {
		t.Fatal(err)
	}
	run, err := st.CreateRun(ctx, store.Run{SessionID: sess.ID, Status: store.RunStatusRunning})
	if err != nil {
		t.Fatal(err)
	}

	idemKey := store.TaskCompletedIdempotencyKey("tsk_1", run.ID)
	if idemKey != "task_completed:tsk_1:"+run.ID {
		t.Fatalf("TaskCompletedIdempotencyKey = %q", idemKey)
	}
	ev, inserted, err := st.EnqueueEvent(ctx, store.InboxEvent{
		IdempotencyKey: idemKey,
		SessionID:      sess.ID,
		Type:           store.InboxEventTypeTaskCompleted,
		RunID:          run.ID,
		Payload:        json.RawMessage(`{"task_id":"tsk_1","status":"exited"}`),
	})
	if err != nil || !inserted {
		t.Fatalf("EnqueueEvent(task_completed) = (%+v, %v, %v)", ev, inserted, err)
	}

	// ClaimSessionEvents must not sweep targeted task_completed events into user batches.
	claimed, err := st.ClaimSessionEvents(ctx, sess.ID, run.ID, 10)
	if err != nil || len(claimed) != 0 {
		t.Fatalf("ClaimSessionEvents swept task_completed: (%+v, %v)", claimed, err)
	}

	// Even if a stray task_completed event exists without an active Run, ClaimNextRunnableSessionBatch
	// must never launch a new Run or disguise it as a user message.
	if _, err := st.TransitionRunStatus(ctx, store.TransitionRunParams{
		RunID:         run.ID,
		ExpectedEpoch: run.Epoch,
		ToStatus:      store.RunStatusCompleted,
		StopReason:    model.StopReasonStop,
	}); err != nil {
		t.Fatal(err)
	}
	// Terminal transition discards unconsumed task_completed events bound to the Run.
	afterTerm, err := st.GetEvent(ctx, idemKey)
	if err != nil || afterTerm.Status != store.InboxEventStatusDiscarded {
		t.Fatalf("task_completed status after terminal run = (%+v, %v), want discarded", afterTerm, err)
	}

	// Enqueue an unbound task_completed event and verify neither global nor scoped claims pick it up.
	if _, _, err := st.EnqueueEvent(ctx, store.InboxEvent{
		IdempotencyKey: "task_completed:tsk_stray:run_other",
		SessionID:      sess.ID,
		Type:           store.InboxEventTypeTaskCompleted,
		Payload:        json.RawMessage(`{"task_id":"tsk_stray","status":"exited"}`),
	}); err != nil {
		t.Fatal(err)
	}
	if batch, err := st.ClaimNextRunnableSessionBatch(ctx, store.ClaimSessionBatchParams{}); err != nil || batch != nil {
		t.Fatalf("global ClaimNextRunnableSessionBatch picked up task_completed: (%+v, %v)", batch, err)
	}
	if batch, err := st.ClaimNextRunnableSessionBatch(ctx, store.ClaimSessionBatchParams{SessionID: sess.ID}); err != nil || batch != nil {
		t.Fatalf("scoped ClaimNextRunnableSessionBatch picked up task_completed: (%+v, %v)", batch, err)
	}
}

func TestTaskCompletedControlGuardsAndTerminalEnqueue(t *testing.T) {
	t.Parallel()

	st := openTestStore(t)
	ctx := context.Background()

	sess, err := st.CreateSession(ctx, store.Session{Title: "TaskControlGuards"})
	if err != nil {
		t.Fatal(err)
	}
	otherSess, err := st.CreateSession(ctx, store.Session{Title: "TaskControlGuardsOther"})
	if err != nil {
		t.Fatal(err)
	}
	run, err := st.CreateRun(ctx, store.Run{SessionID: sess.ID, Status: store.RunStatusRunning})
	if err != nil {
		t.Fatal(err)
	}

	idemKey := store.TaskCompletedIdempotencyKey("tsk_guard", run.ID)
	ev, inserted, err := st.EnqueueEvent(ctx, store.InboxEvent{
		IdempotencyKey: idemKey,
		SessionID:      sess.ID,
		Type:           store.InboxEventTypeTaskCompleted,
		RunID:          run.ID,
		Payload:        json.RawMessage(`{"task_id":"tsk_guard","status":"exited"}`),
	})
	if err != nil || !inserted {
		t.Fatalf("EnqueueEvent(task_completed) = (%+v, %v, %v)", ev, inserted, err)
	}

	// CancelInboxEvent and ExpediteInboxEvent must reject internal task_completed events.
	if _, _, err := st.CancelInboxEvent(ctx, ev.ID); !errors.Is(err, store.ErrInvalidTransition) {
		t.Fatalf("CancelInboxEvent(task_completed) err = %v, want ErrInvalidTransition", err)
	}
	if _, err := st.ExpediteInboxEvent(ctx, store.ExpediteInboxParams{
		EventID:     ev.ID,
		ActiveRunID: run.ID,
	}); !errors.Is(err, store.ErrInvalidTransition) {
		t.Fatalf("ExpediteInboxEvent(task_completed) err = %v, want ErrInvalidTransition", err)
	}
	stillPending, err := st.GetEventByID(ctx, ev.ID)
	if err != nil || stillPending.Status != store.InboxEventStatusPending || stillPending.RunID != run.ID {
		t.Fatalf("task_completed mutated after rejected control ops: (%+v, %v)", stillPending, err)
	}

	// Terminal TransitionRunStatusWithResult discards pending task_completed and reports its ID.
	trRes, err := st.TransitionRunStatusWithResult(ctx, store.TransitionRunParams{
		RunID:         run.ID,
		ExpectedEpoch: run.Epoch,
		ToStatus:      store.RunStatusCompleted,
		StopReason:    model.StopReasonStop,
	})
	if err != nil {
		t.Fatalf("TransitionRunStatusWithResult(completed): %v", err)
	}
	if len(trRes.DiscardedSteerEventIDs) != 0 {
		t.Fatalf("DiscardedSteerEventIDs = %v, want empty", trRes.DiscardedSteerEventIDs)
	}
	if len(trRes.DiscardedTaskEventIDs) != 1 || trRes.DiscardedTaskEventIDs[0] != ev.ID {
		t.Fatalf("DiscardedTaskEventIDs = %v, want [%s]", trRes.DiscardedTaskEventIDs, ev.ID)
	}

	// Even after discarded, CancelInboxEvent must still reject internal task_completed events.
	if _, _, err := st.CancelInboxEvent(ctx, ev.ID); !errors.Is(err, store.ErrInvalidTransition) {
		t.Fatalf("CancelInboxEvent(discarded task_completed) err = %v, want ErrInvalidTransition", err)
	}

	// EnqueueEvent must refuse to insert a new pending task_completed onto a terminal Run.
	lateKey := store.TaskCompletedIdempotencyKey("tsk_late", run.ID)
	if _, _, err := st.EnqueueEvent(ctx, store.InboxEvent{
		IdempotencyKey: lateKey,
		SessionID:      sess.ID,
		Type:           store.InboxEventTypeTaskCompleted,
		RunID:          run.ID,
		Payload:        json.RawMessage(`{"task_id":"tsk_late","status":"exited"}`),
	}); !errors.Is(err, store.ErrInvalidTransition) {
		t.Fatalf("EnqueueEvent(terminal run, new task_completed) err = %v, want ErrInvalidTransition", err)
	}
	if _, err := st.GetEvent(ctx, lateKey); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("terminal task_completed should not persist row, GetEvent err = %v", err)
	}

	// Duplicate idempotency_key against the terminal Run returns the existing record cleanly.
	dupEv, dupInserted, err := st.EnqueueEvent(ctx, store.InboxEvent{
		IdempotencyKey: idemKey,
		SessionID:      sess.ID,
		Type:           store.InboxEventTypeTaskCompleted,
		RunID:          run.ID,
		Payload:        json.RawMessage(`{"task_id":"tsk_guard","status":"exited"}`),
	})
	if err != nil || dupInserted || dupEv.ID != ev.ID {
		t.Fatalf("duplicate EnqueueEvent(terminal run) = (%+v, %v, %v), want existing %s", dupEv, dupInserted, err, ev.ID)
	}
	// Cross-session/type collision still returns ErrConflict.
	if _, _, err := st.EnqueueEvent(ctx, store.InboxEvent{
		IdempotencyKey: idemKey,
		SessionID:      otherSess.ID,
		Type:           store.InboxEventTypeTaskCompleted,
		Payload:        json.RawMessage(`{"task_id":"tsk_guard","status":"exited"}`),
	}); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("cross-session duplicate err = %v, want ErrConflict", err)
	}
}
