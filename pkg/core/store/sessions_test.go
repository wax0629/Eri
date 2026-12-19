package store_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wax0629/eri/internal/testkit"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
)

func TestProjectAndSessionCRUDAndForeignKeys(t *testing.T) {
	t.Parallel()

	st := openTestStore(t)
	ctx := context.Background()

	// Invalid project inputs and not-found checks.
	_, err := st.CreateProject(ctx, store.Project{Name: "  "})
	assertErrIs(t, err, store.ErrInvalidInput)
	_, err = st.CreateProject(ctx, store.Project{Name: "BadJSON", Metadata: json.RawMessage("[1]")})
	assertErrIs(t, err, store.ErrInvalidInput)
	_, err = st.CreateProject(ctx, store.Project{Name: "BrokenJSON", Metadata: json.RawMessage("{")})
	assertErrIs(t, err, store.ErrInvalidInput)
	_, err = st.GetProject(ctx, "missing")
	assertErrIs(t, err, store.ErrNotFound)

	fixedPrjID := store.NewProjectID()
	prj, err := st.CreateProject(ctx, store.Project{
		ID: fixedPrjID, Name: "Eri", RepoRef: "wax0629/Eri", Metadata: json.RawMessage(`{"lang":"go"}`),
	})
	if err != nil {
		t.Fatalf("CreateProject() failed: %v", err)
	}
	_, dupErr := st.CreateProject(ctx, store.Project{ID: fixedPrjID, Name: "Dup"})
	assertErrIs(t, dupErr, store.ErrConflict)

	prj.Name = "Eri Updated"
	updatedPrj, err := st.UpdateProject(ctx, prj)
	if err != nil || updatedPrj.Name != "Eri Updated" {
		t.Fatalf("UpdateProject() = (%+v, %v), want updated name", updatedPrj, err)
	}
	prjs, err := st.ListProjects(ctx)
	if err != nil || len(prjs) != 1 || prjs[0].ID != prj.ID {
		t.Fatalf("ListProjects() = (%+v, %v), want [%s]", prjs, err, fixedPrjID)
	}
	_, updMissingErr := st.UpdateProject(ctx, store.Project{ID: "missing", Name: "X"})
	assertErrIs(t, updMissingErr, store.ErrNotFound)
	assertErrIs(t, st.DeleteProject(ctx, "missing"), store.ErrNotFound)

	// Session with empty ProjectID stores SQL NULL cleanly; invalid ProjectID fails FK.
	standalone, err := st.CreateSession(ctx, store.Session{Title: "Standalone"})
	if err != nil || standalone.ProjectID != "" || standalone.Version != 1 || standalone.ArchivedAt != nil {
		t.Fatalf("CreateSession(standalone) = (%+v, %v)", standalone, err)
	}
	_, fkErr := st.CreateSession(ctx, store.Session{ProjectID: store.NewProjectID()})
	assertErrIs(t, fkErr, store.ErrInvalidInput)

	linked, err := st.CreateSession(ctx, store.Session{ProjectID: prj.ID, Title: "Linked"})
	if err != nil {
		t.Fatalf("CreateSession(linked) failed: %v", err)
	}
	// ListSessions orders by updated_at DESC, id DESC (most recently updated first).
	standalone.Title = "Standalone Touched"
	standalone, err = st.UpdateSession(ctx, standalone)
	if err != nil {
		t.Fatal(err)
	}
	byPrj, err := st.ListSessions(ctx, store.ListSessionsFilter{ProjectID: prj.ID})
	if err != nil || len(byPrj) != 1 || byPrj[0].ID != linked.ID {
		t.Fatalf("ListSessions(prj) = (%+v, %v), want [%s]", byPrj, err, linked.ID)
	}
	allSess, err := st.ListSessions(ctx, store.ListSessionsFilter{})
	if err != nil || len(allSess) != 2 || allSess[0].ID != standalone.ID || allSess[1].ID != linked.ID {
		t.Fatalf("ListSessions(active) = (%+v, %v), want [standalone, linked] by updated_at DESC", allSess, err)
	}

	// Archiving hides a session from default ListSessions but exposes it with IncludeArchived.
	archTime := time.Now().UTC()
	linked.ArchivedAt = &archTime
	linked, err = st.UpdateSession(ctx, linked)
	if err != nil || linked.ArchivedAt == nil {
		t.Fatalf("UpdateSession(archive) = (%+v, %v)", linked, err)
	}
	activeByPrj, err := st.ListSessions(ctx, store.ListSessionsFilter{ProjectID: prj.ID})
	if err != nil || len(activeByPrj) != 0 {
		t.Fatalf("ListSessions(prj, active) = (%+v, %v), want empty", activeByPrj, err)
	}
	withArchByPrj, err := st.ListSessions(ctx, store.ListSessionsFilter{ProjectID: prj.ID, IncludeArchived: true})
	if err != nil || len(withArchByPrj) != 1 || withArchByPrj[0].ID != linked.ID {
		t.Fatalf("ListSessions(prj, includeArchived) = (%+v, %v), want [%s]", withArchByPrj, err, linked.ID)
	}
	allWithArch, err := st.ListSessions(ctx, store.ListSessionsFilter{IncludeArchived: true})
	if err != nil || len(allWithArch) != 2 {
		t.Fatalf("ListSessions(all, includeArchived) = (len=%d, %v), want 2", len(allWithArch), err)
	}

	// Deleting project clears ProjectID via ON DELETE SET NULL without deleting session.
	if err := st.DeleteProject(ctx, prj.ID); err != nil {
		t.Fatalf("DeleteProject() failed: %v", err)
	}
	reloaded, err := st.GetSession(ctx, linked.ID)
	if err != nil || reloaded.ProjectID != "" {
		t.Fatalf("GetSession after project delete = (%+v, %v), want empty ProjectID", reloaded, err)
	}

	// DeleteSession cascades to child runs/messages/inbox while keeping forked child sessions.
	run := seedActiveRun(t, st, standalone.ID)
	if _, err := st.CommitRunStep(ctx, store.CommitRunStepParams{
		RunID:         run.ID,
		ExpectedEpoch: run.Epoch,
		Messages: []store.StoredMessage{{
			SessionID: standalone.ID, RunID: run.ID, Role: model.RoleUser,
			Content: []model.ContentBlock{testkit.TextBlock("hi")},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.EnqueueEvent(ctx, store.InboxEvent{
		IdempotencyKey: "del-sess-ev", SessionID: standalone.ID, Type: "user_message",
	}); err != nil {
		t.Fatal(err)
	}
	child, err := st.ForkSession(ctx, store.ForkSessionParams{SourceSessionID: standalone.ID, UpToSeq: 1})
	if err != nil {
		t.Fatal(err)
	}
	assertErrIs(t, st.DeleteSession(ctx, ""), store.ErrInvalidInput)
	assertErrIs(t, st.DeleteSession(ctx, store.NewSessionID()), store.ErrNotFound)
	if err := st.DeleteSession(ctx, standalone.ID); err != nil {
		t.Fatalf("DeleteSession() failed: %v", err)
	}
	_, err = st.GetSession(ctx, standalone.ID)
	assertErrIs(t, err, store.ErrNotFound)
	if n := rawCount(t, st.DB(), `SELECT COUNT(*) FROM runs WHERE session_id = ?`, standalone.ID); n != 0 {
		t.Fatalf("runs count after DeleteSession = %d, want 0", n)
	}
	if n := rawCount(t, st.DB(), `SELECT COUNT(*) FROM messages WHERE session_id = ?`, standalone.ID); n != 0 {
		t.Fatalf("messages count after DeleteSession = %d, want 0", n)
	}
	if n := rawCount(t, st.DB(), `SELECT COUNT(*) FROM event_inbox WHERE session_id = ?`, standalone.ID); n != 0 {
		t.Fatalf("event_inbox count after DeleteSession = %d, want 0", n)
	}
	survivingChild, err := st.GetSession(ctx, child.ID)
	if err != nil || survivingChild.ParentSessionID != "" {
		t.Fatalf("forked child after parent delete = (%+v, %v), want surviving root session", survivingChild, err)
	}
}

func TestSessionOptimisticConcurrencyInvariant8(t *testing.T) {
	t.Parallel()

	st := openTestStore(t)
	ctx := context.Background()
	_, sess := seedProjectSession(t, st)

	// Sequential stale update is rejected without clobbering newer fields.
	v2Input := sess
	v2Input.Title = "Winner"
	v2Input.Paused = true
	v2, err := st.UpdateSession(ctx, v2Input)
	if err != nil || v2.Version != 2 || !v2.Paused {
		t.Fatalf("UpdateSession(v1->v2) = (%+v, %v)", v2, err)
	}

	staleInput := sess
	staleInput.Title = "SilentOverwriteAttempt"
	staleInput.Paused = false
	_, err = st.UpdateSession(ctx, staleInput)
	assertErrIs(t, err, store.ErrConflict)

	persisted, err := st.GetSession(ctx, sess.ID)
	if err != nil || persisted.Title != "Winner" || !persisted.Paused || persisted.Version != 2 {
		t.Fatalf("persisted session = (%+v, %v), want Winner/paused/v2", persisted, err)
	}

	// 12 goroutines concurrently race to update Version 2 -> exactly 1 wins.
	const workers = 12
	var wins, conflicts atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			cand := persisted
			cand.Title = "Contender-" + string(rune('A'+idx))
			_, err := st.UpdateSession(ctx, cand)
			switch {
			case err == nil:
				wins.Add(1)
			case errors.Is(err, store.ErrConflict):
				conflicts.Add(1)
			default:
				t.Errorf("unexpected error from UpdateSession: %v", err)
			}
		}(i)
	}
	close(start)
	wg.Wait()

	if wins.Load() != 1 || conflicts.Load() != workers-1 {
		t.Fatalf("concurrent wins=%d conflicts=%d, want 1 win and %d conflicts", wins.Load(), conflicts.Load(), workers-1)
	}
}

func TestForkSessionByRunAndStepBoundary(t *testing.T) {
	t.Parallel()

	st := openTestStore(t)
	ctx := context.Background()
	_, sess := seedProjectSession(t, st)
	// Pause parent session to verify forked child starts unpaused.
	sess.Paused = true
	var err error
	if sess, err = st.UpdateSession(ctx, sess); err != nil {
		t.Fatal(err)
	}

	run1 := seedActiveRun(t, st, sess.ID)
	spec := testkit.Spec("anthropic", model.WireAPIAnthropicMessages, "claude-sonnet-4-5")

	// Append Run 1 step 0 and Run 1 step 1, complete Run 1, then run Run 2 step 0.
	res1, err := st.CommitRunStep(ctx, store.CommitRunStepParams{
		RunID:         run1.ID,
		ExpectedEpoch: run1.Epoch,
		Messages: []store.StoredMessage{
			{
				SessionID: sess.ID, RunID: run1.ID, StepNo: 0,
				Role: model.RoleUser, Content: []model.ContentBlock{testkit.TextBlock("step0 prompt")},
			},
			{
				SessionID: sess.ID, RunID: run1.ID, StepNo: 1,
				Role: model.RoleAssistant, Provider: spec.Provider, WireAPI: spec.WireAPI, Model: spec.Model,
				StopReason: model.StopReasonStop,
				Content:    []model.ContentBlock{testkit.ThinkingBlock("think", "sig_1"), testkit.TextBlock("step1 answer")},
				Usage:      testkit.UsageWithCache(100, 200, 0, 50, 10),
				Cost:       model.Cost{Status: model.CostStatusUnknown},
			},
		},
		ToStatus:   store.RunStatusCompleted,
		StopReason: model.StopReasonStop,
	})
	if err != nil {
		t.Fatal(err)
	}
	m1 := res1.Messages[0]
	run2 := seedActiveRun(t, st, sess.ID)
	if _, err := st.CommitRunStep(ctx, store.CommitRunStepParams{
		RunID:         run2.ID,
		ExpectedEpoch: run2.Epoch,
		Messages: []store.StoredMessage{{
			SessionID: sess.ID, RunID: run2.ID, StepNo: 0,
			Role: model.RoleUser, Content: []model.ContentBlock{testkit.TextBlock("run2 later msg")},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	// Fork at (run1, step 1) -> includes seq 1..2, excludes run2 (seq 3).
	forked, err := st.ForkSession(ctx, store.ForkSessionParams{
		SourceSessionID: sess.ID,
		RunID:           run1.ID,
		StepNo:          1,
		Title:           "Forked Branch",
	})
	if err != nil {
		t.Fatalf("ForkSession() failed: %v", err)
	}
	if forked.ParentSessionID != sess.ID || forked.ForkedUpToSeq != 2 || forked.Paused || forked.ArchivedAt != nil || forked.Version != 1 {
		t.Fatalf("unexpected forked metadata: %+v", forked)
	}

	forkedMsgs, err := st.ListMessages(ctx, forked.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(forkedMsgs) != 2 || forkedMsgs[0].Seq != 1 || forkedMsgs[1].Seq != 2 {
		t.Fatalf("forked messages len/seq = %+v, want 2 contiguous msgs", forkedMsgs)
	}
	if forkedMsgs[0].ID == m1.ID || forkedMsgs[1].Cost.CostUSD != nil || forkedMsgs[1].Cost.Status != model.CostStatusUnknown {
		t.Fatalf("forked message invariance check failed: %+v", forkedMsgs[1])
	}
	if forkedMsgs[1].Provider != spec.Provider || forkedMsgs[1].Content[0].Signature != "sig_1" {
		t.Fatalf("forked assistant provenance lost: %+v", forkedMsgs[1])
	}

	// Cross-session ResolveForkSeq fails with ErrNotFound; invalid ForkSession inputs fail cleanly.
	_, err = st.ResolveForkSeq(ctx, forked.ID, run1.ID, 1)
	assertErrIs(t, err, store.ErrNotFound)
	_, err = st.ForkSession(ctx, store.ForkSessionParams{})
	assertErrIs(t, err, store.ErrInvalidInput)
	_, err = st.ForkSession(ctx, store.ForkSessionParams{SourceSessionID: "missing", UpToSeq: 1})
	assertErrIs(t, err, store.ErrNotFound)

	// Explicit UpToSeq fork overrides ActiveModel cleanly.
	explicitFork, err := st.ForkSession(ctx, store.ForkSessionParams{
		SourceSessionID: sess.ID, UpToSeq: 1, ActiveModel: "openai/gpt-5",
	})
	if err != nil || explicitFork.ForkedUpToSeq != 1 || explicitFork.ActiveModel != "openai/gpt-5" {
		t.Fatalf("explicit ForkSession = (%+v, %v)", explicitFork, err)
	}
}

func TestSessionThinkingLevelPersistenceForkAndValidation(t *testing.T) {
	t.Parallel()

	st := openTestStore(t)
	ctx := context.Background()

	// Invalid thinking_level is rejected on CreateSession.
	_, err := st.CreateSession(ctx, store.Session{Title: "Bad", ThinkingLevel: model.ThinkingLevel("turbo")})
	assertErrIs(t, err, store.ErrInvalidInput)

	// Empty thinking_level defaults to "" (follow model default).
	defSess, err := st.CreateSession(ctx, store.Session{Title: "Default"})
	if err != nil || defSess.ThinkingLevel != "" {
		t.Fatalf("CreateSession(default) = (%+v, %v)", defSess, err)
	}

	// Valid thinking_level persists through CreateSession, GetSession, and UpdateSession.
	sess, err := st.CreateSession(ctx, store.Session{Title: "Reasoning", ThinkingLevel: model.ThinkingLevelHigh})
	if err != nil || sess.ThinkingLevel != model.ThinkingLevelHigh {
		t.Fatalf("CreateSession(high) = (%+v, %v)", sess, err)
	}
	got, err := st.GetSession(ctx, sess.ID)
	if err != nil || got.ThinkingLevel != model.ThinkingLevelHigh {
		t.Fatalf("GetSession() = (%+v, %v)", got, err)
	}

	// UpdateSession rejects invalid thinking_level without mutating version.
	badUpd := got
	badUpd.ThinkingLevel = model.ThinkingLevel("invalid")
	_, err = st.UpdateSession(ctx, badUpd)
	assertErrIs(t, err, store.ErrInvalidInput)

	// UpdateSession updates and clears thinking_level cleanly under optimistic lock.
	got.ThinkingLevel = model.ThinkingLevelLow
	updated, err := st.UpdateSession(ctx, got)
	if err != nil || updated.ThinkingLevel != model.ThinkingLevelLow || updated.Version != 2 {
		t.Fatalf("UpdateSession(low) = (%+v, %v)", updated, err)
	}

	// ForkSession inherits thinking_level when nil, overrides when set, clears when &"", rejects invalid.
	inheritedFork, err := st.ForkSession(ctx, store.ForkSessionParams{SourceSessionID: updated.ID, UpToSeq: 0})
	if err != nil || inheritedFork.ThinkingLevel != model.ThinkingLevelLow {
		t.Fatalf("ForkSession(inherit) = (%+v, %v)", inheritedFork, err)
	}
	overrideLvl := model.ThinkingLevelMax
	overrideFork, err := st.ForkSession(ctx, store.ForkSessionParams{
		SourceSessionID: updated.ID, UpToSeq: 0, ThinkingLevel: &overrideLvl,
	})
	if err != nil || overrideFork.ThinkingLevel != model.ThinkingLevelMax {
		t.Fatalf("ForkSession(override) = (%+v, %v)", overrideFork, err)
	}
	emptyLvl := model.ThinkingLevel("")
	clearedFork, err := st.ForkSession(ctx, store.ForkSessionParams{
		SourceSessionID: updated.ID, UpToSeq: 0, ThinkingLevel: &emptyLvl,
	})
	if err != nil || clearedFork.ThinkingLevel != "" {
		t.Fatalf("ForkSession(clear) = (%+v, %v)", clearedFork, err)
	}
	invalidLvl := model.ThinkingLevel("bogus")
	_, err = st.ForkSession(ctx, store.ForkSessionParams{
		SourceSessionID: updated.ID, UpToSeq: 0, ThinkingLevel: &invalidLvl,
	})
	assertErrIs(t, err, store.ErrInvalidInput)

	// Clear thinking_level back to "".
	updated.ThinkingLevel = ""
	cleared, err := st.UpdateSession(ctx, updated)
	if err != nil || cleared.ThinkingLevel != "" || cleared.Version != 3 {
		t.Fatalf("UpdateSession(clear) = (%+v, %v)", cleared, err)
	}
}

func TestForkSession_WithForkHookAtomicCommitAndRollback(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	dbPath := filepath.Join(t.TempDir(), "fork_hooks.db")
	migrationSQL := []string{`
		CREATE TABLE IF NOT EXISTS test_compactions (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
			up_to_seq INTEGER NOT NULL,
			summary TEXT NOT NULL
		);
	`}

	var shouldFailHook2 bool
	var hookOrder []string
	var capturedEvent store.ForkSessionEvent
	hook2Err := errors.New("simulated hook failure")

	st, err := store.Open(
		dbPath,
		store.WithMigration("test_context", migrationSQL),
		store.WithForkHook(func(c context.Context, tx *sql.Tx, ev store.ForkSessionEvent) error {
			hookOrder = append(hookOrder, "hook1")
			capturedEvent = ev
			// Copy only summaries anchored at or before ev.UpToSeq (zero leakage of later summaries).
			_, execErr := tx.ExecContext(c,
				`INSERT INTO test_compactions (session_id, up_to_seq, summary)
				 SELECT ?, up_to_seq, summary FROM test_compactions
				 WHERE session_id = ? AND up_to_seq <= ?`,
				ev.NewSessionID, ev.SourceSessionID, ev.UpToSeq,
			)
			return execErr
		}),
	)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	unregisterHook2, err := st.RegisterForkHook(func(_ context.Context, _ *sql.Tx, _ store.ForkSessionEvent) error {
		hookOrder = append(hookOrder, "hook2")
		if shouldFailHook2 {
			return hook2Err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("RegisterForkHook: %v", err)
	}
	defer unregisterHook2()

	// Reject nil hook registration & read-only store fork hooks.
	if _, err := store.Open(filepath.Join(t.TempDir(), "bad.db"), store.WithForkHook(nil)); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("WithForkHook(nil) err = %v, want ErrInvalidInput", err)
	}
	if _, err := store.OpenReadOnly(dbPath, store.WithForkHook(func(context.Context, *sql.Tx, store.ForkSessionEvent) error { return nil })); !errors.Is(err, store.ErrReadOnly) {
		t.Fatalf("OpenReadOnly(WithForkHook) err = %v, want ErrReadOnly", err)
	}

	// Seed source session with 3 messages and 2 compaction snapshots (seq 2 and seq 3).
	src, err := st.CreateSession(ctx, store.Session{Title: "Source", ActiveModel: "openai/gpt-5"})
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 3; i++ {
		if _, err := st.AppendMessage(ctx, store.StoredMessage{
			SessionID: src.ID, Role: model.RoleUser,
			Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "msg"}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO test_compactions (session_id, up_to_seq, summary) VALUES (?, 2, 'before-fork'), (?, 3, 'after-fork-secret')`, src.ID, src.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Atomic commit path: fork at seq=2 inherits only <= 2 summary and zero > 2 leakage.
	child, err := st.ForkSession(ctx, store.ForkSessionParams{
		SourceSessionID: src.ID,
		UpToSeq:         2,
		Title:           "ForkedAt2",
	})
	if err != nil {
		t.Fatalf("ForkSession(commit): %v", err)
	}
	if len(hookOrder) != 2 || hookOrder[0] != "hook1" || hookOrder[1] != "hook2" {
		t.Fatalf("hook execution order = %v, want [hook1 hook2]", hookOrder)
	}
	if capturedEvent.SourceSessionID != src.ID || capturedEvent.NewSessionID != child.ID || capturedEvent.UpToSeq != 2 ||
		capturedEvent.SourceSession.ID != src.ID || capturedEvent.NewSession.Title != "ForkedAt2" {
		t.Fatalf("unexpected ForkSessionEvent: %+v", capturedEvent)
	}
	var summaries []string
	rows, err := st.DB().QueryContext(ctx, `SELECT summary FROM test_compactions WHERE session_id = ? ORDER BY up_to_seq ASC`, child.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		summaries = append(summaries, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(summaries) != 1 || summaries[0] != "before-fork" {
		t.Fatalf("forked summaries = %v, want [before-fork]", summaries)
	}

	// 2. Atomic rollback path: hook2 fails after hook1 inserted rows -> child session, messages, and hook1 rows all roll back.
	shouldFailHook2 = true
	hookOrder = nil
	rolledBackID := store.NewSessionID()
	_, err = st.ForkSession(ctx, store.ForkSessionParams{
		SourceSessionID: src.ID,
		NewSessionID:    rolledBackID,
		UpToSeq:         2,
	})
	if !errors.Is(err, hook2Err) {
		t.Fatalf("ForkSession(rollback) err = %v, want %v", err, hook2Err)
	}
	if _, err := st.GetSession(ctx, rolledBackID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("rolled-back session still exists: err=%v", err)
	}
	if msgs, err := st.ListMessages(ctx, rolledBackID); err != nil || len(msgs) != 0 {
		t.Fatalf("rolled-back messages = (%d, %v), want 0", len(msgs), err)
	}
	var leakedCount int
	if err := st.DB().QueryRowContext(ctx, `SELECT COUNT(1) FROM test_compactions WHERE session_id = ?`, rolledBackID).Scan(&leakedCount); err != nil {
		t.Fatal(err)
	}
	if leakedCount != 0 {
		t.Fatalf("hook1 writes were not rolled back: count=%d", leakedCount)
	}
}

func TestStoreForkHook_UnregisterAndEventIsolation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	st, err := store.Open(filepath.Join(t.TempDir(), "fork-iso.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	archivedAt := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	src, err := st.CreateSession(ctx, store.Session{
		Title:      "Source",
		ArchivedAt: &archivedAt,
		Metadata:   json.RawMessage(`{"origin":"original"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AppendMessage(ctx, store.StoredMessage{
		SessionID: src.ID, Role: model.RoleUser,
		Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "hi"}},
	}); err != nil {
		t.Fatal(err)
	}

	var hook1Calls, hook2Calls int
	var hook2SawSrcMeta, hook2SawNewMeta string
	var hook2SawArchivedBefore time.Time

	unreg1, err := st.RegisterForkHook(func(_ context.Context, _ *sql.Tx, ev store.ForkSessionEvent) error {
		hook1Calls++
		// Deliberately mutate slice backing bytes and pointer targets to verify isolation.
		if len(ev.SourceSession.Metadata) > 0 {
			ev.SourceSession.Metadata[0] = 'X'
		}
		if len(ev.NewSession.Metadata) > 0 {
			ev.NewSession.Metadata[0] = 'Y'
		}
		if ev.SourceSession.ArchivedAt != nil {
			*ev.SourceSession.ArchivedAt = time.Date(1999, 1, 1, 0, 0, 0, 0, time.UTC)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("RegisterForkHook 1: %v", err)
	}
	unreg2, err := st.RegisterForkHook(func(_ context.Context, _ *sql.Tx, ev store.ForkSessionEvent) error {
		hook2Calls++
		hook2SawSrcMeta = string(ev.SourceSession.Metadata)
		hook2SawNewMeta = string(ev.NewSession.Metadata)
		if ev.SourceSession.ArchivedAt != nil {
			hook2SawArchivedBefore = *ev.SourceSession.ArchivedAt
		}
		return nil
	})
	if err != nil {
		t.Fatalf("RegisterForkHook 2: %v", err)
	}
	defer unreg2()

	if _, err := st.ForkSession(ctx, store.ForkSessionParams{SourceSessionID: src.ID, UpToSeq: 1}); err != nil {
		t.Fatalf("ForkSession 1: %v", err)
	}
	if hook1Calls != 1 || hook2Calls != 1 {
		t.Fatalf("calls = (%d, %d), want (1, 1)", hook1Calls, hook2Calls)
	}
	if hook2SawSrcMeta != `{"origin":"original"}` || hook2SawNewMeta != `{"origin":"original"}` {
		t.Fatalf("hook2 saw mutated metadata: src=%q new=%q", hook2SawSrcMeta, hook2SawNewMeta)
	}
	if hook2SawArchivedBefore.Year() == 1999 || hook2SawArchivedBefore.IsZero() {
		t.Fatalf("hook2 saw mutated ArchivedAt: %v", hook2SawArchivedBefore)
	}

	// Unregistering hook1 is idempotent and must not affect hook2.
	unreg1()
	unreg1()
	if _, err := st.ForkSession(ctx, store.ForkSessionParams{SourceSessionID: src.ID, UpToSeq: 1}); err != nil {
		t.Fatalf("ForkSession 2: %v", err)
	}
	if hook1Calls != 1 || hook2Calls != 2 {
		t.Fatalf("after unregister hook1, calls = (%d, %d), want (1, 2)", hook1Calls, hook2Calls)
	}
}
