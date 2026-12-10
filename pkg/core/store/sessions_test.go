package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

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

	prj, err := st.CreateProject(ctx, store.Project{
		ID: "prj_fixed", Name: "Eri", RepoRef: "wax0629/Eri", Metadata: json.RawMessage(`{"lang":"go"}`),
	})
	if err != nil {
		t.Fatalf("CreateProject() failed: %v", err)
	}
	_, dupErr := st.CreateProject(ctx, store.Project{ID: "prj_fixed", Name: "Dup"})
	assertErrIs(t, dupErr, store.ErrConflict)

	prj.Name = "Eri Updated"
	updatedPrj, err := st.UpdateProject(ctx, prj)
	if err != nil || updatedPrj.Name != "Eri Updated" {
		t.Fatalf("UpdateProject() = (%+v, %v), want updated name", updatedPrj, err)
	}
	prjs, err := st.ListProjects(ctx)
	if err != nil || len(prjs) != 1 || prjs[0].ID != prj.ID {
		t.Fatalf("ListProjects() = (%+v, %v), want [prj_fixed]", prjs, err)
	}
	_, updMissingErr := st.UpdateProject(ctx, store.Project{ID: "missing", Name: "X"})
	assertErrIs(t, updMissingErr, store.ErrNotFound)
	assertErrIs(t, st.DeleteProject(ctx, "missing"), store.ErrNotFound)

	// Session with empty ProjectID stores SQL NULL cleanly; invalid ProjectID fails FK.
	standalone, err := st.CreateSession(ctx, store.Session{Title: "Standalone"})
	if err != nil || standalone.ProjectID != "" || standalone.Version != 1 {
		t.Fatalf("CreateSession(standalone) = (%+v, %v)", standalone, err)
	}
	_, fkErr := st.CreateSession(ctx, store.Session{ProjectID: "nonexistent"})
	assertErrIs(t, fkErr, store.ErrInvalidInput)

	linked, err := st.CreateSession(ctx, store.Session{ProjectID: prj.ID, Title: "Linked"})
	if err != nil {
		t.Fatalf("CreateSession(linked) failed: %v", err)
	}
	byPrj, err := st.ListSessions(ctx, prj.ID)
	if err != nil || len(byPrj) != 1 || byPrj[0].ID != linked.ID {
		t.Fatalf("ListSessions(prj) = (%+v, %v), want [%s]", byPrj, err, linked.ID)
	}
	allSess, err := st.ListSessions(ctx, "")
	if err != nil || len(allSess) != 2 {
		t.Fatalf("ListSessions(all) = (%+v, %v), want 2", allSess, err)
	}

	// Deleting project clears ProjectID via ON DELETE SET NULL without deleting session.
	if err := st.DeleteProject(ctx, prj.ID); err != nil {
		t.Fatalf("DeleteProject() failed: %v", err)
	}
	reloaded, err := st.GetSession(ctx, linked.ID)
	if err != nil || reloaded.ProjectID != "" {
		t.Fatalf("GetSession after project delete = (%+v, %v), want empty ProjectID", reloaded, err)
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
	run2 := seedActiveRun(t, st, sess.ID)
	spec := testkit.Spec("anthropic", model.WireAPIAnthropicMessages, "claude-sonnet-4-5")

	// Append Run 1 step 0, Run 1 step 1, and Run 2 step 0.
	m1, err := st.AppendMessage(ctx, store.StoredMessage{
		SessionID: sess.ID, RunID: run1.ID, StepNo: 0,
		Role: model.RoleUser, Content: []model.ContentBlock{testkit.TextBlock("step0 prompt")},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = st.AppendMessage(ctx, store.StoredMessage{
		SessionID: sess.ID, RunID: run1.ID, StepNo: 1,
		Role: model.RoleAssistant, Provider: spec.Provider, WireAPI: spec.WireAPI, Model: spec.Model,
		StopReason: model.StopReasonStop,
		Content:    []model.ContentBlock{testkit.ThinkingBlock("think", "sig_1"), testkit.TextBlock("step1 answer")},
		Usage:      testkit.UsageWithCache(100, 200, 0, 50, 10),
		Cost:       model.Cost{Status: model.CostStatusUnknown},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = st.AppendMessage(ctx, store.StoredMessage{
		SessionID: sess.ID, RunID: run2.ID, StepNo: 0,
		Role: model.RoleUser, Content: []model.ContentBlock{testkit.TextBlock("run2 later msg")},
	})
	if err != nil {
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
	if forked.ParentSessionID != sess.ID || forked.ForkedFromRunID != run1.ID || forked.ForkedUpToSeq != 2 || forked.Paused || forked.Version != 1 {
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
