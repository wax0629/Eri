package core_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/wax0629/eri/internal/testkit"
	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
)

type forkEventPayload struct {
	Action          string `json:"action"`
	SessionID       string `json:"session_id"`
	ParentSessionID string `json:"parent_session_id"`
	ProjectID       string `json:"project_id"`
	ForkedUpToSeq   int64  `json:"forked_up_to_seq"`
	Title           string `json:"title"`
	ActiveModel     string `json:"active_model"`
	SourceRunID     string `json:"source_run_id"`
	SourceStepNo    *int   `json:"source_step_no"`
}

func readForkEvent(t *testing.T, sub *core.Subscription) (core.Event, forkEventPayload) {
	t.Helper()
	select {
	case ev, ok := <-sub.Events():
		if !ok {
			t.Fatal("subscription closed unexpectedly before receiving event")
		}
		var data forkEventPayload
		if err := json.Unmarshal(ev.Data, &data); err != nil {
			t.Fatalf("unmarshal EventSessionUpdated data error: %v (raw=%s)", err, string(ev.Data))
		}
		return ev, data
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for EventSessionUpdated")
		return core.Event{}, forkEventPayload{}
	}
}

func appendSessionMsg(t *testing.T, st *store.Store, msg store.StoredMessage) {
	t.Helper()
	ctx := context.Background()
	if msg.RunID != "" {
		run, err := st.GetRun(ctx, msg.RunID)
		if err != nil {
			t.Fatalf("GetRun(%s) error: %v", msg.RunID, err)
		}
		if _, err := st.CommitRunStep(ctx, store.CommitRunStepParams{
			RunID:         run.ID,
			ExpectedEpoch: run.Epoch,
			Messages:      []store.StoredMessage{msg},
		}); err != nil {
			t.Fatalf("CommitRunStep(%s step=%d) error: %v", msg.Role, msg.StepNo, err)
		}
		return
	}
	if _, err := st.AppendMessage(ctx, msg); err != nil {
		t.Fatalf("AppendMessage(%s step=%d) error: %v", msg.Role, msg.StepNo, err)
	}
}

func TestRuntimeForkSessionMultiRunAndWorkspaceUntouched(t *testing.T) {
	t.Parallel()

	rt := newTestRuntime(t)
	ctx := context.Background()

	// Sentinel files in a temp workspace assert ForkSession never touches local files or Git state.
	workspaceDir := filepath.Join(t.TempDir(), "workspace")
	gitDir := filepath.Join(workspaceDir, ".git")
	if err := os.MkdirAll(gitDir, 0o700); err != nil {
		t.Fatal(err)
	}
	sentinels := map[string]string{
		filepath.Join(workspaceDir, "main.go"): "package main\nfunc main() {}\n",
		filepath.Join(gitDir, "HEAD"):          "ref: refs/heads/main\n",
	}
	for path, content := range sentinels {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	proj, err := rt.Store().CreateProject(ctx, store.Project{Name: "Eri"})
	if err != nil {
		t.Fatal(err)
	}
	sess, err := rt.Store().CreateSession(ctx, store.Session{
		ProjectID:   proj.ID,
		Title:       "Original Thread",
		ActiveModel: "anthropic/claude-sonnet-4-5",
		Paused:      true,
	})
	if err != nil {
		t.Fatal(err)
	}
	otherSess, err := rt.Store().CreateSession(ctx, store.Session{Title: "Other Thread"})
	if err != nil {
		t.Fatal(err)
	}

	spec := testkit.Spec("anthropic", model.WireAPIAnthropicMessages, "claude-sonnet-4-5")
	run1, err := rt.Store().CreateRun(ctx, store.Run{SessionID: sess.ID, Status: store.RunStatusRunning})
	if err != nil {
		t.Fatal(err)
	}
	appendSessionMsg(t, rt.Store(), store.StoredMessage{
		SessionID: sess.ID, RunID: run1.ID, StepNo: 0, Role: model.RoleUser,
		Content: []model.ContentBlock{testkit.TextBlock("run1 step0 prompt")},
	})
	appendSessionMsg(t, rt.Store(), store.StoredMessage{
		SessionID: sess.ID, RunID: run1.ID, StepNo: 1, Role: model.RoleAssistant,
		Provider: spec.Provider, WireAPI: spec.WireAPI, Model: spec.Model, StopReason: model.StopReasonStop,
		Content: []model.ContentBlock{testkit.ThinkingBlock("plan", "sig_r1"), testkit.TextBlock("run1 step1 answer")},
		Usage:   testkit.UsageWithCache(100, 50, 0, 40, 10),
		Cost:    model.Cost{Status: model.CostStatusUnknown},
	})
	if _, err := rt.Store().TransitionRunStatus(ctx, store.TransitionRunParams{
		RunID: run1.ID, ExpectedEpoch: run1.Epoch, ToStatus: store.RunStatusCompleted, StopReason: model.StopReasonStop,
	}); err != nil {
		t.Fatal(err)
	}

	run2, err := rt.Store().CreateRun(ctx, store.Run{SessionID: sess.ID, Status: store.RunStatusRunning})
	if err != nil {
		t.Fatal(err)
	}
	appendSessionMsg(t, rt.Store(), store.StoredMessage{
		SessionID: sess.ID, RunID: run2.ID, StepNo: 0, Role: model.RoleUser,
		Content: []model.ContentBlock{testkit.TextBlock("run2 step0 prompt")},
	})
	appendSessionMsg(t, rt.Store(), store.StoredMessage{
		SessionID: sess.ID, RunID: run2.ID, StepNo: 1, Role: model.RoleAssistant,
		Provider: spec.Provider, WireAPI: spec.WireAPI, Model: spec.Model, StopReason: model.StopReasonStop,
		Content: []model.ContentBlock{testkit.TextBlock("run2 step1 answer")},
	})

	sub, err := rt.Events().Subscribe(ctx, core.SubscribeOptions{})
	if err != nil {
		t.Fatalf("Events().Subscribe() error: %v", err)
	}
	t.Cleanup(func() { _ = sub.Close() })

	// 1. Fork by (RunID, StepNo=1) copies seq 1..2 only and excludes Run 2.
	forkedByRun, err := rt.ForkSession(ctx, core.ForkRequest{
		SourceSessionID: sess.ID, RunID: run1.ID, StepNo: 1, Title: "Fork at Run1 Step1",
	})
	if err != nil {
		t.Fatalf("ForkSession(run1, step1) error: %v", err)
	}
	if forkedByRun.ParentSessionID != sess.ID || forkedByRun.ProjectID != proj.ID ||
		forkedByRun.ForkedUpToSeq != 2 || forkedByRun.Title != "Fork at Run1 Step1" ||
		forkedByRun.ActiveModel != sess.ActiveModel || forkedByRun.Paused || forkedByRun.Version != 1 {
		t.Fatalf("unexpected forkedByRun metadata: %+v", forkedByRun)
	}
	msgs1, err := rt.Store().ListMessages(ctx, forkedByRun.ID)
	if err != nil || len(msgs1) != 2 || msgs1[0].Seq != 1 || msgs1[1].Seq != 2 {
		t.Fatalf("forkedByRun messages = (%d, %v), want 2 (seq 1..2)", len(msgs1), err)
	}
	if msgs1[1].Content[0].Signature != "sig_r1" || msgs1[1].Cost.Status != model.CostStatusUnknown || msgs1[1].Cost.CostUSD != nil {
		t.Fatalf("forkedByRun assistant provenance/cost mismatch: %+v", msgs1[1])
	}
	ev1, data1 := readForkEvent(t, sub)
	if ev1.Type != core.EventSessionUpdated || ev1.SessionID != forkedByRun.ID || ev1.StepNo != 0 || ev1.Seq == 0 ||
		data1.Action != "forked" || data1.SessionID != forkedByRun.ID || data1.ParentSessionID != sess.ID ||
		data1.ForkedUpToSeq != 2 || data1.SourceRunID != run1.ID || data1.SourceStepNo == nil || *data1.SourceStepNo != 1 {
		t.Fatalf("unexpected fork event: ev=%+v data=%+v", ev1, data1)
	}

	// 2. Fork by (RunID, StepNo=0) verifies step 0 boundary and explicit source_step_no=0 metadata.
	forkedStep0, err := rt.ForkSession(ctx, core.ForkRequest{SourceSessionID: sess.ID, RunID: run1.ID, StepNo: 0})
	if err != nil || forkedStep0.ForkedUpToSeq != 1 {
		t.Fatalf("ForkSession(run1, step0) = (%+v, %v), want ForkedUpToSeq=1", forkedStep0, err)
	}
	_, data2 := readForkEvent(t, sub)
	if data2.SourceStepNo == nil || *data2.SourceStepNo != 0 || data2.SourceRunID != run1.ID {
		t.Fatalf("expected source_step_no=0 in event data, got %+v", data2)
	}

	// 3. Fork by explicit UpToSeq=3 with custom NewSessionID and ActiveModel override.
	customID := store.NewSessionID()
	forkedBySeq, err := rt.ForkSession(ctx, core.ForkRequest{
		SourceSessionID: sess.ID, NewSessionID: customID, UpToSeq: 3, ActiveModel: "openai/gpt-5",
	})
	if err != nil || forkedBySeq.ID != customID || forkedBySeq.ForkedUpToSeq != 3 || forkedBySeq.ActiveModel != "openai/gpt-5" {
		t.Fatalf("ForkSession(UpToSeq=3) = (%+v, %v)", forkedBySeq, err)
	}
	if msgs3, err := rt.Store().ListMessages(ctx, forkedBySeq.ID); err != nil || len(msgs3) != 3 || msgs3[2].Content[0].Text != "run2 step0 prompt" {
		t.Fatalf("forkedBySeq messages = (%+v, %v), want 3 msgs up to run2 step0", msgs3, err)
	}
	ev3, data3 := readForkEvent(t, sub)
	if ev3.Type != core.EventSessionUpdated || ev3.SessionID != customID || data3.SourceRunID != "" || data3.SourceStepNo != nil || data3.ForkedUpToSeq != 3 {
		t.Fatalf("unexpected explicit UpToSeq event: ev=%+v data=%+v", ev3, data3)
	}

	// Original session history and workspace sentinel files remain untouched.
	if origMsgs, err := rt.Store().ListMessages(ctx, sess.ID); err != nil || len(origMsgs) != 4 {
		t.Fatalf("original session messages = (%d, %v), want 4", len(origMsgs), err)
	}
	for path, want := range sentinels {
		if got, err := os.ReadFile(path); err != nil || string(got) != want {
			t.Fatalf("sentinel file %q changed: got=(%q, %v), want %q", path, string(got), err, want)
		}
	}

	// 4. Error boundaries (table-driven).
	errCases := []struct {
		name    string
		req     core.ForkRequest
		wantErr error
	}{
		{name: "empty request", req: core.ForkRequest{}, wantErr: store.ErrInvalidInput},
		{name: "negative up_to_seq", req: core.ForkRequest{SourceSessionID: sess.ID, UpToSeq: -1}, wantErr: store.ErrInvalidInput},
		{name: "negative step_no with up_to_seq", req: core.ForkRequest{SourceSessionID: sess.ID, UpToSeq: 2, StepNo: -1}, wantErr: store.ErrInvalidInput},
		{name: "negative up_to_seq with run_id", req: core.ForkRequest{SourceSessionID: sess.ID, RunID: run1.ID, StepNo: 1, UpToSeq: -1}, wantErr: store.ErrInvalidInput},
		{name: "negative step_no with run_id", req: core.ForkRequest{SourceSessionID: sess.ID, RunID: run1.ID, StepNo: -1}, wantErr: store.ErrInvalidInput},
		{name: "ambiguous up_to_seq and run_id", req: core.ForkRequest{SourceSessionID: sess.ID, RunID: run1.ID, UpToSeq: 1}, wantErr: store.ErrInvalidInput},
		{name: "step_no without run_id", req: core.ForkRequest{SourceSessionID: sess.ID, StepNo: 1}, wantErr: store.ErrInvalidInput},
		{name: "missing source session", req: core.ForkRequest{SourceSessionID: "missing", UpToSeq: 1}, wantErr: store.ErrNotFound},
		{name: "cross-session run_id", req: core.ForkRequest{SourceSessionID: otherSess.ID, RunID: run1.ID, StepNo: 1}, wantErr: store.ErrNotFound},
	}
	for _, tc := range errCases {
		if _, err := rt.ForkSession(ctx, tc.req); !errors.Is(err, tc.wantErr) {
			t.Fatalf("ForkSession(%s) err = %v, want %v", tc.name, err, tc.wantErr)
		}
	}

	var nilRT *core.Runtime
	if _, err := nilRT.ForkSession(ctx, core.ForkRequest{SourceSessionID: sess.ID, UpToSeq: 1}); !errors.Is(err, core.ErrRuntimeClosed) {
		t.Fatalf("nil ForkSession err = %v, want %v", err, core.ErrRuntimeClosed)
	}
	if err := rt.Close(); err != nil {
		t.Fatalf("rt.Close() error: %v", err)
	}
	if _, err := rt.ForkSession(ctx, core.ForkRequest{SourceSessionID: sess.ID, UpToSeq: 1}); !errors.Is(err, core.ErrRuntimeClosed) {
		t.Fatalf("ForkSession(after Close) err = %v, want %v", err, core.ErrRuntimeClosed)
	}
}

func TestRuntimeForkSessionClosedExternalEventBusReportsError(t *testing.T) {
	t.Parallel()

	extBus := core.NewEventBus()
	rt := newTestRuntime(t, core.WithEventBus(extBus))
	ctx := context.Background()

	sess, err := rt.Store().CreateSession(ctx, store.Session{Title: "Source"})
	if err != nil {
		t.Fatal(err)
	}
	appendSessionMsg(t, rt.Store(), store.StoredMessage{
		SessionID: sess.ID, Role: model.RoleUser,
		Content: []model.ContentBlock{testkit.TextBlock("hello")},
	})

	if err := extBus.Close(); err != nil {
		t.Fatalf("extBus.Close() error: %v", err)
	}

	forked, err := rt.ForkSession(ctx, core.ForkRequest{SourceSessionID: sess.ID, UpToSeq: 1})
	if !errors.Is(err, core.ErrEventBusClosed) {
		t.Fatalf("ForkSession with closed external EventBus err = %v, want %v", err, core.ErrEventBusClosed)
	}
	if forked.ID == "" || forked.ParentSessionID != sess.ID || forked.ForkedUpToSeq != 1 {
		t.Fatalf("expected committed forked session to be returned alongside publish error, got %+v", forked)
	}
	persisted, getErr := rt.Store().GetSession(ctx, forked.ID)
	if getErr != nil || persisted.ID != forked.ID {
		t.Fatalf("expected forked session to be persisted in store, got (%+v, %v)", persisted, getErr)
	}
}

func TestRuntimeForkSessionConcurrentShutdown(t *testing.T) {
	t.Parallel()

	rt := newTestRuntime(t)
	ctx := context.Background()
	sess, err := rt.Store().CreateSession(ctx, store.Session{Title: "RaceSource"})
	if err != nil {
		t.Fatal(err)
	}
	appendSessionMsg(t, rt.Store(), store.StoredMessage{
		SessionID: sess.ID, Role: model.RoleUser,
		Content: []model.ContentBlock{testkit.TextBlock("hello")},
	})

	sub, err := rt.Events().Subscribe(ctx, core.SubscribeOptions{BufferSize: 64})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sub.Close() })

	const workers = 16
	var mu sync.Mutex
	forkedIDs := make(map[string]struct{})
	start := make(chan struct{})
	var wg sync.WaitGroup

	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			forked, err := rt.ForkSession(ctx, core.ForkRequest{SourceSessionID: sess.ID, UpToSeq: 1})
			switch {
			case err == nil:
				mu.Lock()
				forkedIDs[forked.ID] = struct{}{}
				mu.Unlock()
			case errors.Is(err, core.ErrRuntimeClosed):
			default:
				t.Errorf("ForkSession during Shutdown returned unexpected error: %v", err)
			}
		}()
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		if err := rt.Shutdown(ctx); err != nil {
			t.Errorf("Shutdown() unexpected error: %v", err)
		}
	}()

	close(start)
	wg.Wait()

	// Every committed fork must have delivered its EventSessionUpdated before EventBus closed.
	seenEvents := make(map[string]struct{})
	for ev := range sub.Events() {
		if ev.Type == core.EventSessionUpdated {
			seenEvents[ev.SessionID] = struct{}{}
		}
	}
	for id := range forkedIDs {
		if _, ok := seenEvents[id]; !ok {
			t.Fatalf("committed fork %s missed EventSessionUpdated during concurrent Shutdown", id)
		}
	}
}
