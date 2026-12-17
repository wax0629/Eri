package core_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wax0629/eri/internal/testkit"
	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
)

type funcStreamProvider struct {
	name     string
	streamFn func(ctx context.Context, req *model.GenerateRequest) (<-chan model.StreamEvent, error)
}

func (p *funcStreamProvider) Name() string { return p.name }

func (p *funcStreamProvider) Stream(ctx context.Context, req *model.GenerateRequest) (<-chan model.StreamEvent, error) {
	return p.streamFn(ctx, req)
}

func newSchedulerTestRuntime(t *testing.T, prov model.Provider, opts ...core.Option) *core.Runtime {
	t.Helper()
	spec := testkit.Spec("anthropic", model.WireAPIAnthropicMessages, "claude-sonnet-4-5")
	base := []core.Option{
		core.WithDefaultModel("anthropic/claude-sonnet-4-5"),
		core.WithModelSpec("anthropic/claude-sonnet-4-5", spec),
		core.WithPollInterval(20 * time.Millisecond),
	}
	if prov != nil {
		base = append(base, core.WithProvider("anthropic", prov))
	}
	return newTestRuntime(t, append(base, opts...)...)
}

func mustCreateSession(t *testing.T, rt *core.Runtime, sess store.Session) store.Session {
	t.Helper()
	out, err := rt.Store().CreateSession(context.Background(), sess)
	if err != nil {
		t.Fatalf("CreateSession(%q): %v", sess.Title, err)
	}
	return out
}

func mustSubscribeSession(t *testing.T, rt *core.Runtime, sessionID string) *core.Subscription {
	t.Helper()
	sub, err := rt.Events().Subscribe(context.Background(), core.SubscribeOptions{SessionID: sessionID, BufferSize: 64})
	if err != nil {
		t.Fatalf("Subscribe(%s): %v", sessionID, err)
	}
	t.Cleanup(func() { _ = sub.Close() })
	return sub
}

func mustSendMsg(t *testing.T, rt *core.Runtime, sessionID, key, text string) store.InboxEvent {
	t.Helper()
	ev, inserted, err := rt.SendUserMessage(context.Background(), core.SendUserMessageRequest{
		IdempotencyKey: key, SessionID: sessionID, Text: text,
	})
	if err != nil || !inserted {
		t.Fatalf("SendUserMessage(%s): inserted=%v err=%v", key, inserted, err)
	}
	return ev
}

func mustStartScheduler(t *testing.T, rt *core.Runtime) {
	t.Helper()
	if err := rt.Start(context.Background()); err != nil {
		t.Fatalf("Start(): %v", err)
	}
}

func recordAtomicMax(dst *atomic.Int32, cur int32) {
	for {
		prev := dst.Load()
		if cur <= prev || dst.CompareAndSwap(prev, cur) {
			return
		}
	}
}

func waitForRunCount(t *testing.T, rt *core.Runtime, sessionID string, wantStatus store.RunStatus, wantCount int) []store.Run {
	t.Helper()
	ctx := context.Background()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		runs, err := rt.Store().ListRuns(ctx, sessionID)
		if err != nil {
			t.Fatalf("ListRuns(%s): %v", sessionID, err)
		}
		var matched int
		for _, r := range runs {
			if wantStatus == "" || r.Status == wantStatus {
				matched++
			}
		}
		if matched >= wantCount {
			return runs
		}
		time.Sleep(10 * time.Millisecond)
	}
	runs, _ := rt.Store().ListRuns(ctx, sessionID)
	t.Fatalf("timed out waiting for %d run(s) with status %q in session %s (got %+v)", wantCount, wantStatus, sessionID, runs)
	return nil
}

func waitForEvents(t *testing.T, sub *core.Subscription, pred func([]core.Event) bool) []core.Event {
	t.Helper()
	var collected []core.Event
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for !pred(collected) {
		select {
		case ev, ok := <-sub.Events():
			if !ok {
				t.Fatalf("subscription closed before predicate satisfied (collected=%d)", len(collected))
			}
			collected = append(collected, ev)
		case <-deadline.C:
			t.Fatalf("timed out waiting for expected events (collected=%d)", len(collected))
		}
	}
	return collected
}

func userMessageTexts(msgs []model.Message) []string {
	var texts []string
	for _, m := range msgs {
		if m.Role != model.RoleUser {
			continue
		}
		for _, b := range m.Content {
			if b.Type == model.BlockTypeText {
				texts = append(texts, b.Text)
			}
		}
	}
	return texts
}

func TestSchedulerOptionsLockAndLifecycle(t *testing.T) {
	t.Parallel()

	t.Run("invalid scheduler options fail before touching disk", func(t *testing.T) {
		t.Parallel()
		releasedLock, err := core.AcquireSchedulerLock(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if err := releasedLock.Release(); err != nil {
			t.Fatal(err)
		}
		otherHomeLock, err := core.AcquireSchedulerLock(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = otherHomeLock.Release() })

		cases := []struct {
			name    string
			opt     core.Option
			wantErr error
		}{
			{name: "zero worker count", opt: core.WithWorkerCount(0), wantErr: core.ErrInvalidConfig},
			{name: "negative worker count", opt: core.WithWorkerCount(-2), wantErr: core.ErrInvalidConfig},
			{name: "zero poll interval", opt: core.WithPollInterval(0), wantErr: core.ErrInvalidConfig},
			{name: "negative poll interval", opt: core.WithPollInterval(-time.Millisecond), wantErr: core.ErrInvalidConfig},
			{name: "zero coalesce limit", opt: core.WithCoalesceLimit(0), wantErr: core.ErrInvalidConfig},
			{name: "negative coalesce limit", opt: core.WithCoalesceLimit(-1), wantErr: core.ErrInvalidConfig},
			{name: "invalid tool profile", opt: core.WithDefaultToolProfile(core.ToolProfile("admin")), wantErr: core.ErrInvalidConfig},
			{name: "empty tool profile", opt: core.WithDefaultToolProfile(core.ToolProfile("")), wantErr: core.ErrInvalidProfile},
			{name: "nil scheduler lock", opt: core.WithSchedulerLock(nil), wantErr: core.ErrInvalidConfig},
			{name: "released scheduler lock", opt: core.WithSchedulerLock(releasedLock), wantErr: core.ErrInvalidConfig},
			{name: "mismatched home scheduler lock", opt: core.WithSchedulerLock(otherHomeLock), wantErr: core.ErrInvalidConfig},
			{name: "empty scheduler session", opt: core.WithSchedulerSession(""), wantErr: core.ErrInvalidConfig},
			{name: "whitespace scheduler session", opt: core.WithSchedulerSession("ses bad"), wantErr: core.ErrInvalidConfig},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				home := filepath.Join(t.TempDir(), "never-created")
				if _, err := core.New(core.WithHome(home), tc.opt); !errors.Is(err, tc.wantErr) {
					t.Fatalf("core.New(%s) err = %v, want %v", tc.name, err, tc.wantErr)
				}
				if _, statErr := os.Stat(home); !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("failed validation unexpectedly created %q (statErr=%v)", home, statErr)
				}
			})
		}
	})

	t.Run("nil and zero runtime guards", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		var nilRT *core.Runtime
		var zeroRT core.Runtime

		for _, rt := range []*core.Runtime{nilRT, &zeroRT} {
			for name, err := range map[string]error{
				"Start":            rt.Start(ctx),
				"SubmitInboxEvent": func() error { _, _, e := rt.SubmitInboxEvent(ctx, core.SubmitEventRequest{}); return e }(),
				"SendUserMessage":  func() error { _, _, e := rt.SendUserMessage(ctx, core.SendUserMessageRequest{}); return e }(),
				"PauseSession":     func() error { _, e := rt.PauseSession(ctx, "s"); return e }(),
				"ResumeSession":    func() error { _, e := rt.ResumeSession(ctx, "s"); return e }(),
			} {
				if !errors.Is(err, core.ErrRuntimeClosed) {
					t.Fatalf("%s() = %v, want ErrRuntimeClosed", name, err)
				}
			}
		}
	})

	t.Run("single scheduler lock exclusivity, idempotent start, and external lock ownership", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		rt1, err := core.New(core.WithHome(home), core.WithWorkerCount(2))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = rt1.Close() })

		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := rt1.Start(canceledCtx); !errors.Is(err, context.Canceled) {
			t.Fatalf("Start(canceledCtx) = %v, want context.Canceled", err)
		}

		mustStartScheduler(t, rt1)
		mustStartScheduler(t, rt1) // idempotent

		rt2, err := core.New(core.WithHome(home))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = rt2.Close() })
		if err := rt2.Start(context.Background()); !errors.Is(err, core.ErrSchedulerLocked) {
			t.Fatalf("rt2.Start() while rt1 holds lock = %v, want ErrSchedulerLocked", err)
		}

		if err := rt1.Close(); err != nil {
			t.Fatal(err)
		}
		if err := rt1.Start(context.Background()); !errors.Is(err, core.ErrRuntimeClosed) {
			t.Fatalf("rt1.Start() after Close = %v, want ErrRuntimeClosed", err)
		}
		mustStartScheduler(t, rt2)
		if err := rt2.Close(); err != nil {
			t.Fatal(err)
		}

		// External WithSchedulerLock (eri serve style): Start skips TryLock, Close keeps lock held.
		extLock, err := core.AcquireSchedulerLock(home)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = extLock.Release() }()

		rtExt, err := core.New(core.WithHome(home), core.WithSchedulerLock(extLock))
		if err != nil {
			t.Fatal(err)
		}
		mustStartScheduler(t, rtExt)
		if err := rtExt.Close(); err != nil {
			t.Fatal(err)
		}

		rtContender, err := core.New(core.WithHome(home))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = rtContender.Close() })
		if err := rtContender.Start(context.Background()); !errors.Is(err, core.ErrSchedulerLocked) {
			t.Fatalf("rtContender.Start() while external lock still held = %v, want ErrSchedulerLocked", err)
		}
		if err := extLock.Release(); err != nil {
			t.Fatal(err)
		}
		mustStartScheduler(t, rtContender)
	})

	t.Run("injected lock released before Start fails cleanly", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		extLock, err := core.AcquireSchedulerLock(home)
		if err != nil {
			t.Fatal(err)
		}
		rt, err := core.New(core.WithHome(home), core.WithSchedulerLock(extLock))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = rt.Close() })

		if err := extLock.Release(); err != nil {
			t.Fatal(err)
		}
		if err := rt.Start(context.Background()); !errors.Is(err, core.ErrSchedulerLocked) {
			t.Fatalf("Start() after releasing injected lock = %v, want ErrSchedulerLocked", err)
		}
	})
}

func TestSchedulerIdempotencyKeyDedupAndConflict(t *testing.T) {
	t.Parallel()

	prov := model.NewReplayProvider([]model.ReplayTurn{
		turnEvents(model.StopReasonStop, nil, testkit.TextBlock("ack-once")),
	})
	rt := newSchedulerTestRuntime(t, prov, core.WithWorkerCount(2))
	ctx := context.Background()

	sess1 := mustCreateSession(t, rt, store.Session{Title: "Idempotent"})
	sess2 := mustCreateSession(t, rt, store.Session{Title: "Other"})
	sub := mustSubscribeSession(t, rt, sess1.ID)
	mustStartScheduler(t, rt)

	for i, err := range []error{
		func() error {
			_, _, e := rt.SubmitInboxEvent(ctx, core.SubmitEventRequest{IdempotencyKey: "", SessionID: sess1.ID, Type: "user_message"})
			return e
		}(),
		func() error {
			_, _, e := rt.SubmitInboxEvent(ctx, core.SubmitEventRequest{IdempotencyKey: "k1", SessionID: "", Type: "user_message"})
			return e
		}(),
		func() error {
			_, _, e := rt.SubmitInboxEvent(ctx, core.SubmitEventRequest{IdempotencyKey: "k1", SessionID: sess1.ID, Type: "  "})
			return e
		}(),
		func() error {
			_, _, e := rt.SubmitInboxEvent(ctx, core.SubmitEventRequest{IdempotencyKey: "k1", SessionID: sess1.ID, Type: "user_message", Payload: json.RawMessage("{bad")})
			return e
		}(),
		func() error {
			_, _, e := rt.SendUserMessage(ctx, core.SendUserMessageRequest{IdempotencyKey: "k1", SessionID: sess1.ID, Text: "   "})
			return e
		}(),
		func() error {
			_, _, e := rt.SendUserMessage(ctx, core.SendUserMessageRequest{IdempotencyKey: "k1", SessionID: sess1.ID, Blocks: []model.ContentBlock{{Type: model.BlockType("bogus")}}})
			return e
		}(),
	} {
		if !errors.Is(err, store.ErrInvalidInput) {
			t.Fatalf("badInput[%d] err = %v, want ErrInvalidInput", i, err)
		}
	}

	const racers = 16
	var insertedCount atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	eventIDs := make([]string, racers)
	for i := range racers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			ev, inserted, err := rt.SendUserMessage(ctx, core.SendUserMessageRequest{
				IdempotencyKey: "idem-same-session-1", SessionID: sess1.ID, Text: "hello idempotent",
			})
			if err != nil {
				t.Errorf("SendUserMessage[%d]: %v", idx, err)
				return
			}
			eventIDs[idx] = ev.ID
			if inserted {
				insertedCount.Add(1)
			}
		}(i)
	}
	close(start)
	wg.Wait()

	if insertedCount.Load() != 1 {
		t.Fatalf("insertedCount = %d, want 1", insertedCount.Load())
	}
	for i := 1; i < racers; i++ {
		if eventIDs[i] == "" || eventIDs[i] != eventIDs[0] {
			t.Fatalf("eventIDs[%d] = %q, want %q", i, eventIDs[i], eventIDs[0])
		}
	}
	if _, _, err := rt.SendUserMessage(ctx, core.SendUserMessageRequest{
		IdempotencyKey: "idem-same-session-1", SessionID: sess2.ID, Text: "cross session",
	}); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("cross-session IdempotencyKey err = %v, want ErrConflict", err)
	}

	runs := waitForRunCount(t, rt, sess1.ID, store.RunStatusCompleted, 1)
	if len(runs) != 1 || len(prov.Calls()) != 1 {
		t.Fatalf("runs=%d calls=%d, want 1/1", len(runs), len(prov.Calls()))
	}

	events := waitForEvents(t, sub, func(evs []core.Event) bool {
		return len(evs) > 0 && evs[len(evs)-1].Type == core.EventRunFinished
	})
	var pendingEvents, claimedEvents int
	for _, ev := range events {
		if ev.Type != core.EventInboxUpdated {
			continue
		}
		var data core.InboxEventData
		if err := json.Unmarshal(ev.Data, &data); err != nil {
			t.Fatalf("unmarshal EventInboxUpdated: %v", err)
		}
		switch data.Status {
		case store.InboxEventStatusPending:
			pendingEvents++
		case store.InboxEventStatusClaimed:
			claimedEvents++
		}
	}
	if pendingEvents != 1 || claimedEvents != 1 {
		t.Fatalf("EventInboxUpdated counts (pending=%d, claimed=%d), want (1, 1)", pendingEvents, claimedEvents)
	}
}

func TestSchedulerPauseQueuesAndResumeAutoWakes(t *testing.T) {
	t.Parallel()

	prov := model.NewReplayProvider([]model.ReplayTurn{
		turnEvents(model.StopReasonStop, nil, testkit.TextBlock("probe ok")),
		turnEvents(model.StopReasonStop, nil, testkit.TextBlock("processed backlog")),
	})
	// Use a poll interval much longer than the wakeup wait timeout so fallback polling
	// cannot mask a missing wakeup signal from ResumeSession.
	rt := newSchedulerTestRuntime(t, prov, core.WithWorkerCount(1), core.WithPollInterval(10*time.Second))
	ctx := context.Background()

	archAt := time.Now().UTC()
	archSess := mustCreateSession(t, rt, store.Session{Title: "Archived", ArchivedAt: &archAt})
	if pausedArch, err := rt.PauseSession(ctx, archSess.ID); err != nil || !pausedArch.Paused || pausedArch.ArchivedAt == nil {
		t.Fatalf("PauseSession(archived) = (%+v, %v)", pausedArch, err)
	}

	probeSess := mustCreateSession(t, rt, store.Session{Title: "Probe"})
	sess := mustCreateSession(t, rt, store.Session{Title: "PauseResume"})
	sub := mustSubscribeSession(t, rt, sess.ID)
	mustStartScheduler(t, rt)

	if _, err := rt.PauseSession(ctx, ""); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("PauseSession('') err = %v, want ErrInvalidInput", err)
	}
	if _, err := rt.PauseSession(ctx, "ses_missing"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("PauseSession(missing) err = %v, want ErrNotFound", err)
	}

	pausedSess, err := rt.PauseSession(ctx, sess.ID)
	if err != nil || !pausedSess.Paused || pausedSess.Version != 2 {
		t.Fatalf("PauseSession = (%+v, %v), want Paused=true Version=2", pausedSess, err)
	}
	if pausedAgain, err := rt.PauseSession(ctx, sess.ID); err != nil || !pausedAgain.Paused || pausedAgain.Version != 2 {
		t.Fatalf("idempotent PauseSession = (%+v, %v), want Version=2", pausedAgain, err)
	}

	mustSendMsg(t, rt, sess.ID, "paused-1", "queued message 1")
	mustSendMsg(t, rt, sess.ID, "paused-2", "queued message 2")

	// Run a probe message through the single worker so we prove the worker loop is active,
	// scanned the paused queue, skipped it, and returned to its 10s idle wait.
	mustSendMsg(t, rt, probeSess.ID, "probe-1", "probe")
	waitForRunCount(t, rt, probeSess.ID, store.RunStatusCompleted, 1)

	if runs, err := rt.Store().ListRuns(ctx, sess.ID); err != nil || len(runs) != 0 || len(prov.Calls()) != 1 {
		t.Fatalf("unexpected activity while paused: runs=%d calls=%d err=%v", len(runs), len(prov.Calls()), err)
	}
	if pending, err := rt.Store().ListPendingEvents(ctx, sess.ID); err != nil || len(pending) != 2 {
		t.Fatalf("pending events while paused = (%d, %v), want 2", len(pending), err)
	}

	// Call ResumeSession only ONCE and require completion well before the 10s PollInterval.
	resumedSess, err := rt.ResumeSession(ctx, sess.ID)
	if err != nil || resumedSess.Paused || resumedSess.Version != 3 {
		t.Fatalf("ResumeSession = (%+v, %v), want Paused=false Version=3", resumedSess, err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		runs, err := rt.Store().ListRuns(ctx, sess.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(runs) == 1 && runs[0].Status == store.RunStatusCompleted {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("single ResumeSession did not wake worker before 10s poll interval; runs=%+v", runs)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Separately verify repeated ResumeSession is idempotent and does not bump Version.
	if resumedAgain, err := rt.ResumeSession(ctx, sess.ID); err != nil || resumedAgain.Paused || resumedAgain.Version != 3 {
		t.Fatalf("idempotent ResumeSession = (%+v, %v), want Version=3", resumedAgain, err)
	}
	if pending, err := rt.Store().ListPendingEvents(ctx, sess.ID); err != nil || len(pending) != 0 {
		t.Fatalf("pending events after resume = (%d, %v), want 0", len(pending), err)
	}

	events := waitForEvents(t, sub, func(evs []core.Event) bool {
		return len(evs) > 0 && evs[len(evs)-1].Type == core.EventRunFinished
	})
	var sawPaused, sawResumed bool
	for _, ev := range events {
		if ev.Type != core.EventSessionUpdated {
			continue
		}
		var d struct {
			Action  string `json:"action"`
			Paused  bool   `json:"paused"`
			Version int64  `json:"version"`
		}
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			t.Fatalf("unmarshal EventSessionUpdated: %v", err)
		}
		if d.Action == "paused" && d.Paused && d.Version == 2 {
			sawPaused = true
		}
		if d.Action == "resumed" && !d.Paused && d.Version == 3 {
			sawResumed = true
		}
	}
	if !sawPaused || !sawResumed {
		t.Fatalf("missing session.updated pause/resume events: paused=%v resumed=%v", sawPaused, sawResumed)
	}
}

func TestSchedulerAdjacentMessageCoalescingFIFOAndLimit(t *testing.T) {
	t.Parallel()

	t.Run("3 adjacent user messages coalesce FIFO into single Run first step", func(t *testing.T) {
		t.Parallel()
		prov := model.NewReplayProvider([]model.ReplayTurn{
			turnEvents(model.StopReasonStop, nil, testkit.TextBlock("merged reply")),
		})
		rt := newSchedulerTestRuntime(t, prov, core.WithWorkerCount(2))
		ctx := context.Background()

		sess := mustCreateSession(t, rt, store.Session{Title: "Coalesce3"})
		sub := mustSubscribeSession(t, rt, sess.ID)

		mustSendMsg(t, rt, sess.ID, "c-1", "msg-one")
		if _, _, err := rt.SendUserMessage(ctx, core.SendUserMessageRequest{
			IdempotencyKey: "c-2", SessionID: sess.ID, Text: "ignored-when-blocks-set",
			Blocks: []model.ContentBlock{testkit.TextBlock("msg-two-blocks")},
		}); err != nil {
			t.Fatal(err)
		}
		mustSendMsg(t, rt, sess.ID, "c-3", "msg-three")
		mustStartScheduler(t, rt)

		runs := waitForRunCount(t, rt, sess.ID, store.RunStatusCompleted, 1)
		if len(runs) != 1 {
			t.Fatalf("len(runs) = %d, want 1", len(runs))
		}
		runID := runs[0].ID

		for _, key := range []string{"c-1", "c-2", "c-3"} {
			ev, err := rt.Store().GetEvent(ctx, key)
			if err != nil || ev.Status != store.InboxEventStatusClaimed || ev.RunID != runID {
				t.Fatalf("event %s = (%+v, %v), want claimed by %s", key, ev, err, runID)
			}
		}

		calls := prov.Calls()
		if len(calls) != 1 {
			t.Fatalf("provider calls = %d, want 1", len(calls))
		}
		if got, want := userMessageTexts(calls[0].Request.Messages), []string{"msg-one", "msg-two-blocks", "msg-three"}; fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("first step user texts = %v, want FIFO %v", got, want)
		}

		storedMsgs, err := rt.Store().ListMessages(ctx, sess.ID)
		if err != nil || len(storedMsgs) != 4 {
			t.Fatalf("stored messages = (%d, %v), want 4", len(storedMsgs), err)
		}
		for i := range 3 {
			if storedMsgs[i].RunID != runID || storedMsgs[i].StepNo != 0 || storedMsgs[i].Role != model.RoleUser {
				t.Fatalf("storedMsgs[%d] = %+v, want user step 0 bound to %s", i, storedMsgs[i], runID)
			}
		}

		events := waitForEvents(t, sub, func(evs []core.Event) bool {
			return len(evs) > 0 && evs[len(evs)-1].Type == core.EventRunFinished
		})
		var claimedCount, userMsgAppended, startedCount int
		for _, ev := range events {
			switch ev.Type {
			case core.EventInboxUpdated:
				var d core.InboxEventData
				if json.Unmarshal(ev.Data, &d) == nil && d.Status == store.InboxEventStatusClaimed && d.RunID == runID {
					claimedCount++
				}
			case core.EventMessageAppended:
				var d core.MessageEventData
				if json.Unmarshal(ev.Data, &d) == nil && d.Role == model.RoleUser && d.RunID == runID {
					userMsgAppended++
				}
			case core.EventRunStarted:
				startedCount++
			}
		}
		if claimedCount != 3 || userMsgAppended != 3 || startedCount != 1 {
			t.Fatalf("events (claimed=%d, userAppended=%d, started=%d), want (3, 3, 1)", claimedCount, userMsgAppended, startedCount)
		}
	})

	t.Run("coalesce limit splits larger backlog across sequential Runs", func(t *testing.T) {
		t.Parallel()
		prov := model.NewReplayProvider([]model.ReplayTurn{
			turnEvents(model.StopReasonStop, nil, testkit.TextBlock("batch-1")),
			turnEvents(model.StopReasonStop, nil, testkit.TextBlock("batch-2")),
		})
		rt := newSchedulerTestRuntime(t, prov, core.WithWorkerCount(2), core.WithCoalesceLimit(2))
		ctx := context.Background()
		sess := mustCreateSession(t, rt, store.Session{Title: "CoalesceLimit2"})
		for i := range 4 {
			mustSendMsg(t, rt, sess.ID, fmt.Sprintf("lim-%d", i+1), fmt.Sprintf("item-%d", i+1))
		}
		mustStartScheduler(t, rt)

		runs := waitForRunCount(t, rt, sess.ID, store.RunStatusCompleted, 2)
		if len(runs) != 2 {
			t.Fatalf("len(runs) = %d, want 2", len(runs))
		}
		for i, key := range []string{"lim-1", "lim-2", "lim-3", "lim-4"} {
			ev, err := rt.Store().GetEvent(ctx, key)
			if err != nil || ev.RunID != runs[i/2].ID {
				t.Fatalf("event %s = (%+v, %v), want run %s", key, ev, err, runs[i/2].ID)
			}
		}
		calls := prov.Calls()
		if len(calls) != 2 ||
			fmt.Sprint(userMessageTexts(calls[0].Request.Messages)) != "[item-1 item-2]" ||
			fmt.Sprint(userMessageTexts(calls[1].Request.Messages)) != "[item-1 item-2 item-3 item-4]" {
			t.Fatalf("unexpected provider call history: %+v", calls)
		}
	})

	t.Run("coalesce limit 1 disables extra startup coalescing", func(t *testing.T) {
		t.Parallel()
		prov := model.NewReplayProvider([]model.ReplayTurn{
			turnEvents(model.StopReasonStop, nil, testkit.TextBlock("r1")),
			turnEvents(model.StopReasonStop, nil, testkit.TextBlock("r2")),
		})
		rt := newSchedulerTestRuntime(t, prov, core.WithWorkerCount(1), core.WithCoalesceLimit(1))
		sess := mustCreateSession(t, rt, store.Session{Title: "NoCoalesce"})
		mustSendMsg(t, rt, sess.ID, "single-1", "one-1")
		mustSendMsg(t, rt, sess.ID, "single-2", "one-2")
		mustStartScheduler(t, rt)

		if runs := waitForRunCount(t, rt, sess.ID, store.RunStatusCompleted, 2); len(runs) != 2 {
			t.Fatalf("len(runs) = %d, want 2", len(runs))
		}
	})
}

func TestSchedulerCrossSessionParallelAndSameSessionSerial(t *testing.T) {
	t.Parallel()

	t.Run("cross-session true parallelism reaches worker concurrency > 1", func(t *testing.T) {
		t.Parallel()
		const sessionCount = 3
		var inFlight, maxInFlight atomic.Int32
		allEntered := make(chan struct{})
		release := make(chan struct{})
		t.Cleanup(func() {
			select {
			case <-release:
			default:
				close(release)
			}
		})

		prov := &funcStreamProvider{
			name: "barrier",
			streamFn: func(ctx context.Context, _ *model.GenerateRequest) (<-chan model.StreamEvent, error) {
				cur := inFlight.Add(1)
				recordAtomicMax(&maxInFlight, cur)
				if cur == sessionCount {
					select {
					case <-allEntered:
					default:
						close(allEntered)
					}
				}
				ch := make(chan model.StreamEvent, 2)
				go func() {
					defer close(ch)
					defer inFlight.Add(-1)
					select {
					case <-ctx.Done():
						return
					case <-release:
					}
					ch <- model.StreamEvent{Type: model.StreamEventTextDelta, Delta: "parallel-ok"}
					ch <- model.StreamEvent{Type: model.StreamEventDone, StopReason: model.StopReasonStop}
				}()
				return ch, nil
			},
		}

		rt := newSchedulerTestRuntime(t, prov, core.WithWorkerCount(sessionCount))
		mustStartScheduler(t, rt)

		sessIDs := make([]string, sessionCount)
		for i := range sessionCount {
			sess := mustCreateSession(t, rt, store.Session{Title: fmt.Sprintf("Parallel-%d", i)})
			sessIDs[i] = sess.ID
			mustSendMsg(t, rt, sess.ID, fmt.Sprintf("par-%d", i), fmt.Sprintf("go %d", i))
		}

		select {
		case <-allEntered:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for %d concurrent sessions (maxInFlight=%d)", sessionCount, maxInFlight.Load())
		}
		if maxInFlight.Load() < 2 {
			t.Fatalf("maxInFlight = %d, want >= 2", maxInFlight.Load())
		}
		close(release)
		for _, id := range sessIDs {
			waitForRunCount(t, rt, id, store.RunStatusCompleted, 1)
		}
	})

	t.Run("same-session events execute strictly serially across multi-worker pool", func(t *testing.T) {
		t.Parallel()
		var activeSame, maxSame, callCount atomic.Int32
		firstEntered := make(chan struct{})
		releaseFirst := make(chan struct{})
		t.Cleanup(func() {
			select {
			case <-releaseFirst:
			default:
				close(releaseFirst)
			}
		})

		prov := &funcStreamProvider{
			name: "serial-probe",
			streamFn: func(ctx context.Context, _ *model.GenerateRequest) (<-chan model.StreamEvent, error) {
				recordAtomicMax(&maxSame, activeSame.Add(1))
				idx := callCount.Add(1)
				if idx == 1 {
					close(firstEntered)
				}
				ch := make(chan model.StreamEvent, 2)
				go func() {
					defer close(ch)
					defer activeSame.Add(-1)
					if idx == 1 {
						select {
						case <-ctx.Done():
							return
						case <-releaseFirst:
						}
					}
					ch <- model.StreamEvent{Type: model.StreamEventTextDelta, Delta: fmt.Sprintf("reply-%d", idx)}
					ch <- model.StreamEvent{Type: model.StreamEventDone, StopReason: model.StopReasonStop}
				}()
				return ch, nil
			},
		}

		rt := newSchedulerTestRuntime(t, prov, core.WithWorkerCount(4), core.WithCoalesceLimit(1))
		sess := mustCreateSession(t, rt, store.Session{Title: "SerialSession"})
		mustStartScheduler(t, rt)
		mustSendMsg(t, rt, sess.ID, "ser-1", "turn 1")

		select {
		case <-firstEntered:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for Run 1 to enter Stream")
		}
		for i := 2; i <= 4; i++ {
			mustSendMsg(t, rt, sess.ID, fmt.Sprintf("ser-%d", i), fmt.Sprintf("turn %d", i))
		}
		time.Sleep(60 * time.Millisecond)
		if maxSame.Load() != 1 || callCount.Load() != 1 {
			t.Fatalf("same-session concurrency violated while Run 1 active: max=%d calls=%d", maxSame.Load(), callCount.Load())
		}

		close(releaseFirst)
		waitForRunCount(t, rt, sess.ID, store.RunStatusCompleted, 4)
		if maxSame.Load() != 1 {
			t.Fatalf("maxSame = %d, want strictly 1", maxSame.Load())
		}
	})
}

func TestSchedulerToolProfileCustomEventsAndShutdown(t *testing.T) {
	t.Parallel()

	t.Run("default tool profile propagates to claimed Run", func(t *testing.T) {
		t.Parallel()
		prov := model.NewReplayProvider([]model.ReplayTurn{
			turnEvents(model.StopReasonStop, nil, testkit.TextBlock("readonly-ok")),
		})
		rt := newSchedulerTestRuntime(t, prov,
			core.WithWorkerCount(1),
			core.WithTools(sampleTool{name: "read", sideEffect: core.SideEffectReadOnly}, sampleTool{name: "write", sideEffect: core.SideEffectMutating}),
			core.WithDefaultToolProfile(core.ToolProfileReadOnly),
		)
		sess := mustCreateSession(t, rt, store.Session{Title: "ReadOnlyProfile"})
		mustStartScheduler(t, rt)
		mustSendMsg(t, rt, sess.ID, "prof-1", "inspect only")

		runs := waitForRunCount(t, rt, sess.ID, store.RunStatusCompleted, 1)
		if runs[0].ToolProfile != string(core.ToolProfileReadOnly) {
			t.Fatalf("Run.ToolProfile = %q, want %q", runs[0].ToolProfile, core.ToolProfileReadOnly)
		}
		if calls := prov.Calls(); len(calls) != 1 || len(calls[0].Request.Tools) != 1 || calls[0].Request.Tools[0].Name != "read" {
			t.Fatalf("Request.Tools = %+v, want only [read]", calls[0].Request.Tools)
		}
	})

	t.Run("user message and custom inbox event during shutdown abort cleanly", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		started := make(chan struct{})
		prov := &blockingStreamProvider{name: "anthropic", started: started, release: make(chan struct{})}

		rt, err := core.New(
			core.WithHome(home),
			core.WithDefaultModel("anthropic/claude-sonnet-4-5"),
			core.WithModelSpec("anthropic/claude-sonnet-4-5", testkit.Spec("anthropic", model.WireAPIAnthropicMessages, "claude-sonnet-4-5")),
			core.WithProvider("anthropic", prov),
			core.WithWorkerCount(1),
		)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = rt.Close() })

		ctx := context.Background()
		sess := mustCreateSession(t, rt, store.Session{Title: "AbortOnShutdown"})
		sub := mustSubscribeSession(t, rt, sess.ID)

		if _, inserted, err := rt.SubmitInboxEvent(ctx, core.SubmitEventRequest{
			IdempotencyKey: "user-1", SessionID: sess.ID, Type: core.InboxEventTypeUserMessage, Payload: json.RawMessage(`{"text":"hello shutdown"}`),
		}); err != nil || !inserted {
			t.Fatalf("SubmitInboxEvent(user) = (%v, %v)", inserted, err)
		}
		if _, inserted, err := rt.SubmitInboxEvent(ctx, core.SubmitEventRequest{
			IdempotencyKey: "cron-1", SessionID: sess.ID, Type: "timer_cron", Payload: json.RawMessage(`{"job":"dream"}`),
		}); err != nil || !inserted {
			t.Fatalf("SubmitInboxEvent(cron) = (%v, %v)", inserted, err)
		}
		mustStartScheduler(t, rt)

		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for in-flight stream to start")
		}
		if err := rt.Shutdown(ctx); err != nil {
			t.Fatalf("Shutdown() = %v", err)
		}

		st, err := store.OpenReadOnly(filepath.Join(home, "state.db"))
		if err != nil {
			t.Fatalf("OpenReadOnly: %v", err)
		}
		defer func() { _ = st.Close() }()

		runs, err := st.ListRuns(ctx, sess.ID)
		if err != nil || len(runs) != 1 || runs[0].Status != store.RunStatusAborted {
			t.Fatalf("persisted runs after Shutdown = (%+v, %v), want 1 aborted", runs, err)
		}
		msgs, err := st.ListMessages(ctx, sess.ID)
		if err != nil || len(msgs) != 3 || msgs[0].Content[0].Text != "hello shutdown" ||
			msgs[1].Content[0].Text != `[event:timer_cron] {"job":"dream"}` ||
			msgs[2].Role != model.RoleAssistant || msgs[2].StopReason != model.StopReasonAborted {
			t.Fatalf("persisted msgs after Shutdown = (%+v, %v)", msgs, err)
		}

		var sawFinishedAborted bool
		for ev := range sub.Events() {
			if ev.Type == core.EventRunFinished {
				payload := assertRunEventPayload(t, ev, core.EventRunFinished, store.RunStatusAborted)
				if payload.RunID == runs[0].ID {
					sawFinishedAborted = true
				}
			}
		}
		if !sawFinishedAborted {
			t.Fatal("missing EventRunFinished(aborted) before EventBus closed during Shutdown")
		}
	})
}

func TestSchedulerInjectedLockBorrowingOrphanRecoveryValidationAndEventOrder(t *testing.T) {
	t.Parallel()

	t.Run("injected SchedulerLock allows only one active runtime at a time", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		lock, err := core.AcquireSchedulerLock(home)
		if err != nil {
			t.Fatalf("AcquireSchedulerLock: %v", err)
		}
		defer func() { _ = lock.Release() }()

		rt1, err := core.New(core.WithHome(home), core.WithSchedulerLock(lock), core.WithWorkerCount(1))
		if err != nil {
			t.Fatalf("New(rt1): %v", err)
		}
		defer func() { _ = rt1.Close() }()
		rt2, err := core.New(core.WithHome(home), core.WithSchedulerLock(lock), core.WithWorkerCount(1))
		if err != nil {
			t.Fatalf("New(rt2): %v", err)
		}
		defer func() { _ = rt2.Close() }()

		if err := rt1.Start(context.Background()); err != nil {
			t.Fatalf("rt1.Start: %v", err)
		}
		if err := rt2.Start(context.Background()); !errors.Is(err, core.ErrSchedulerLocked) {
			t.Fatalf("concurrent rt2.Start with same injected lock = %v, want ErrSchedulerLocked", err)
		}
		if err := rt1.Shutdown(context.Background()); err != nil {
			t.Fatalf("rt1.Shutdown: %v", err)
		}
		// After rt1 fully stops its workers, rt2 may borrow the caller-owned lock.
		if err := rt2.Start(context.Background()); err != nil {
			t.Fatalf("rt2.Start after rt1.Shutdown: %v", err)
		}
		if err := rt2.Shutdown(context.Background()); err != nil {
			t.Fatalf("rt2.Shutdown: %v", err)
		}
		// Caller still owns the OS lock until explicit Release().
		if _, err := core.AcquireSchedulerLock(home); !errors.Is(err, core.ErrSchedulerLocked) {
			t.Fatalf("AcquireSchedulerLock while caller still holds lock = %v, want ErrSchedulerLocked", err)
		}
	})

	t.Run("Start recovers orphan running and queued Runs with per-action reconciliation, resume, and ForkSession integrity", func(t *testing.T) {
		t.Parallel()
		prov := model.NewReplayProvider([]model.ReplayTurn{
			turnEvents(model.StopReasonStop, nil, testkit.TextBlock("turn-1 ok")),
			turnEvents(model.StopReasonStop, nil, testkit.TextBlock("turn-2 ok")),
			turnEvents(model.StopReasonStop, nil, testkit.TextBlock("turn-3 ok")),
			turnEvents(model.StopReasonStop, nil, testkit.TextBlock("turn-4 ok")),
		})
		rt := newSchedulerTestRuntime(t, prov, core.WithWorkerCount(1))
		ctx := context.Background()

		// Session 1: orphan running Run with an in-flight side-effect Action -> Action must become UNKNOWN (never re-run).
		sideSess := mustCreateSession(t, rt, store.Session{Title: "CrashSideEffect"})
		sideOrphan, err := rt.Store().CreateRun(ctx, store.Run{SessionID: sideSess.ID, Status: store.RunStatusRunning})
		if err != nil {
			t.Fatal(err)
		}
		_, sideActions, err := rt.Store().CommitAssistantStepActions(ctx, store.CommitStepActionsParams{
			RunID:         sideOrphan.ID,
			ExpectedEpoch: sideOrphan.Epoch,
			StepNo:        1,
			Message: store.StoredMessage{
				Role:       model.RoleAssistant,
				StopReason: model.StopReasonToolUse,
				Content:    []model.ContentBlock{testkit.ToolUseBlock("tu_side", "write_file", `{"path":"a.txt"}`)},
			},
			Actions: []store.Action{{
				ActionIndex:    0,
				ToolUseID:      "tu_side",
				ToolName:       "write_file",
				ResolvedTarget: "a.txt",
				ArgsJSON:       json.RawMessage(`{"path":"a.txt"}`),
				SideEffect:     true,
			}},
		})
		if err != nil || len(sideActions) != 1 {
			t.Fatalf("CommitAssistantStepActions(side) = (%+v, %v)", sideActions, err)
		}
		if _, err := rt.Store().TransitionActionState(ctx, store.TransitionActionParams{
			ActionID:      sideActions[0].ID,
			ExpectedEpoch: sideOrphan.Epoch,
			ToState:       store.ActionStateRunning,
		}); err != nil {
			t.Fatal(err)
		}

		// Session 2: orphan running Run with mixed read-only actions (ACCEPTED + running + pending).
		// Under Slice 2C per-action recovery, there is no side-effect running/UNKNOWN action so the
		// Run resumes: ACCEPTED output is reused, unregistered read_file actions transition to BLOCKED,
		// paired RoleToolResult is committed, the Run completes, and ForkSession stays healthy.
		forkSess := mustCreateSession(t, rt, store.Session{Title: "CrashForkIntegrity"})
		forkOrphan, err := rt.Store().CreateRun(ctx, store.Run{SessionID: forkSess.ID, Status: store.RunStatusRunning})
		if err != nil {
			t.Fatal(err)
		}
		_, forkActions, err := rt.Store().CommitAssistantStepActions(ctx, store.CommitStepActionsParams{
			RunID:         forkOrphan.ID,
			ExpectedEpoch: forkOrphan.Epoch,
			StepNo:        1,
			Message: store.StoredMessage{
				Role:       model.RoleAssistant,
				StopReason: model.StopReasonToolUse,
				Content: []model.ContentBlock{
					testkit.ToolUseBlock("tu_ro_acc", "read_file", `{"path":"a.go"}`),
					testkit.ToolUseBlock("tu_ro_run", "read_file", `{"path":"b.go"}`),
					testkit.ToolUseBlock("tu_ro_pend", "read_file", `{"path":"c.go"}`),
				},
			},
			Actions: []store.Action{
				{ActionIndex: 0, ToolUseID: "tu_ro_acc", ToolName: "read_file", ResolvedTarget: "a.go", ArgsJSON: json.RawMessage(`{"path":"a.go"}`), SideEffect: false},
				{ActionIndex: 1, ToolUseID: "tu_ro_run", ToolName: "read_file", ResolvedTarget: "b.go", ArgsJSON: json.RawMessage(`{"path":"b.go"}`), SideEffect: false},
				{ActionIndex: 2, ToolUseID: "tu_ro_pend", ToolName: "read_file", ResolvedTarget: "c.go", ArgsJSON: json.RawMessage(`{"path":"c.go"}`), SideEffect: false},
			},
		})
		if err != nil || len(forkActions) != 3 {
			t.Fatalf("CommitAssistantStepActions(fork) = (%+v, %v)", forkActions, err)
		}
		if _, err := rt.Store().TransitionActionState(ctx, store.TransitionActionParams{
			ActionID: forkActions[0].ID, ExpectedEpoch: forkOrphan.Epoch, ToState: store.ActionStateRunning,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := rt.Store().TransitionActionState(ctx, store.TransitionActionParams{
			ActionID: forkActions[0].ID, ExpectedEpoch: forkOrphan.Epoch, ToState: store.ActionStateAccepted, ResultContent: "ok", ResultSummary: "ok",
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := rt.Store().TransitionActionState(ctx, store.TransitionActionParams{
			ActionID: forkActions[1].ID, ExpectedEpoch: forkOrphan.Epoch, ToState: store.ActionStateRunning,
		}); err != nil {
			t.Fatal(err)
		}

		// Session 3: orphan queued Run left behind before lease acquisition.
		queuedSess := mustCreateSession(t, rt, store.Session{Title: "CrashQueued"})
		queuedOrphan, err := rt.Store().CreateRun(ctx, store.Run{SessionID: queuedSess.ID, Status: store.RunStatusQueued})
		if err != nil {
			t.Fatal(err)
		}

		mustSendMsg(t, rt, sideSess.ID, "after-crash-side", "continue side session")
		mustSendMsg(t, rt, forkSess.ID, "after-crash-fork", "continue fork session")
		mustSendMsg(t, rt, queuedSess.ID, "after-crash-queued", "continue queued session")
		mustStartScheduler(t, rt)

		// All 3 sessions recover: sideOrphan & queuedOrphan fail (0 replays), while forkOrphan
		// seamlessly resumes to completion before its fresh inbox Run also completes.
		sideRuns := waitForRunCount(t, rt, sideSess.ID, store.RunStatusCompleted, 1)
		forkRuns := waitForRunCount(t, rt, forkSess.ID, store.RunStatusCompleted, 2)
		queuedRuns := waitForRunCount(t, rt, queuedSess.ID, store.RunStatusCompleted, 1)
		if len(sideRuns) != 2 || sideRuns[0].ID != sideOrphan.ID || sideRuns[0].Status != store.RunStatusFailed || sideRuns[1].Status != store.RunStatusCompleted {
			t.Fatalf("sideRuns = %+v", sideRuns)
		}
		if len(forkRuns) != 2 || forkRuns[0].ID != forkOrphan.ID || forkRuns[0].Status != store.RunStatusCompleted || forkRuns[1].Status != store.RunStatusCompleted {
			t.Fatalf("forkRuns = %+v", forkRuns)
		}
		if len(queuedRuns) != 2 || queuedRuns[0].ID != queuedOrphan.ID || queuedRuns[0].Status != store.RunStatusFailed || queuedRuns[1].Status != store.RunStatusCompleted {
			t.Fatalf("queuedRuns = %+v", queuedRuns)
		}

		// Verify side-effect running action transitioned to UNKNOWN with ResultIsError=true.
		recoveredSideAct, err := rt.Store().GetAction(ctx, sideActions[0].ID)
		if err != nil || recoveredSideAct.State != store.ActionStateUnknown || !recoveredSideAct.ResultIsError || recoveredSideAct.ResultContent == "" {
			t.Fatalf("recovered side-effect action = (%+v, %v), want UNKNOWN with ResultIsError=true", recoveredSideAct, err)
		}

		// Verify read-only running and pending actions transitioned to BLOCKED with paired RoleToolResult preserving ACCEPTED "ok".
		for idx, wantState := range []store.ActionState{store.ActionStateAccepted, store.ActionStateBlocked, store.ActionStateBlocked} {
			act, err := rt.Store().GetAction(ctx, forkActions[idx].ID)
			if err != nil || act.State != wantState {
				t.Fatalf("forkActions[%d] = (%+v, %v), want %s", idx, act, err, wantState)
			}
			if idx > 0 && (!act.ResultIsError || act.ResultContent == "") {
				t.Fatalf("forkActions[%d] missing error result metadata: %+v", idx, act)
			}
		}
		forkMsgs, err := rt.Store().ListMessages(ctx, forkSess.ID)
		if err != nil {
			t.Fatal(err)
		}
		var sawPairedToolResult bool
		for _, m := range forkMsgs {
			if m.RunID == forkOrphan.ID && m.Role == model.RoleToolResult && len(m.Content) == 3 {
				if m.Content[0].ToolUseID == "tu_ro_acc" && m.Content[0].ToolOutput == "ok" && !m.Content[0].IsError &&
					m.Content[1].ToolUseID == "tu_ro_run" && m.Content[1].IsError &&
					m.Content[2].ToolUseID == "tu_ro_pend" && m.Content[2].IsError {
					sawPairedToolResult = true
				}
			}
		}
		if !sawPairedToolResult {
			t.Fatalf("missing reconciled RoleToolResult preserving ACCEPTED output for orphan run; msgs=%+v", forkMsgs)
		}

		// ForkSession on the new Run after crash recovery must succeed (no store.ErrIncompleteStep).
		forked, err := rt.ForkSession(ctx, core.ForkRequest{
			SourceSessionID: forkSess.ID,
			RunID:           forkRuns[1].ID,
			StepNo:          1,
			Title:           "ForkAfterRecovery",
		})
		if err != nil || forked.ParentSessionID != forkSess.ID {
			t.Fatalf("ForkSession after orphan recovery = (%+v, %v), want success", forked, err)
		}
		if len(prov.Calls()) != 4 {
			t.Fatalf("provider calls = %d, want 4 (1 resumed forkOrphan + 3 new runs; sideOrphan & queuedOrphan must not replay)", len(prov.Calls()))
		}
	})

	t.Run("SubmitInboxEvent rejects malformed or empty user payloads and consumer degrades poison pills without starving other sessions", func(t *testing.T) {
		t.Parallel()
		prov := model.NewReplayProvider([]model.ReplayTurn{
			turnEvents(model.StopReasonStop, nil, testkit.TextBlock("degraded poison ok")),
			turnEvents(model.StopReasonStop, nil, testkit.TextBlock("healthy session ok")),
		})
		rt := newSchedulerTestRuntime(t, prov, core.WithWorkerCount(1), core.WithPollInterval(10*time.Millisecond))
		ctx := context.Background()
		sessA := mustCreateSession(t, rt, store.Session{Title: "PoisonSession"})
		sessB := mustCreateSession(t, rt, store.Session{Title: "HealthySession"})

		badCases := []core.SubmitEventRequest{
			{IdempotencyKey: "bad-trim", SessionID: sessA.ID, Type: " user_message ", Payload: json.RawMessage(`{"blocks":[{"type":"bogus"}]}`)},
			{IdempotencyKey: "bad-steer", SessionID: sessA.ID, Type: "steer", Payload: json.RawMessage(`{"blocks":[{"type":"bogus"}]}`)},
			{IdempotencyKey: "bad-blocks-type", SessionID: sessA.ID, Type: core.InboxEventTypeUserMessage, Payload: json.RawMessage(`{"blocks":"not-array"}`)},
			{IdempotencyKey: "bad-text-type", SessionID: sessA.ID, Type: core.InboxEventTypeUserMessage, Payload: json.RawMessage(`{"text":123}`)},
			{IdempotencyKey: "bad-array", SessionID: sessA.ID, Type: core.InboxEventTypeUserMessage, Payload: json.RawMessage(`[1,2,3]`)},
			{IdempotencyKey: "bad-empty-obj", SessionID: sessA.ID, Type: core.InboxEventTypeUserMessage, Payload: json.RawMessage(`{}`)},
		}
		for _, tc := range badCases {
			if _, inserted, err := rt.SubmitInboxEvent(ctx, tc); !errors.Is(err, store.ErrInvalidInput) || inserted {
				t.Fatalf("SubmitInboxEvent(%s) = (%v, %v), want ErrInvalidInput", tc.IdempotencyKey, inserted, err)
			}
		}
		if pending, err := rt.Store().ListPendingEvents(ctx, sessA.ID); err != nil || len(pending) != 0 {
			t.Fatalf("pending events after rejected payloads = (%d, %v), want 0", len(pending), err)
		}

		// Directly inject a legacy/poison-pill event via Store into Session A, then enqueue a healthy
		// message in Session B. Session A must degrade safely and Session B must not starve.
		if _, inserted, err := rt.Store().EnqueueEvent(ctx, store.InboxEvent{
			IdempotencyKey: "poison-direct-1",
			SessionID:      sessA.ID,
			Type:           core.InboxEventTypeUserMessage,
			Payload:        json.RawMessage(`{"blocks":[{"type":"bogus"}]}`),
		}); err != nil || !inserted {
			t.Fatalf("direct Store.EnqueueEvent(poison) = (%v, %v)", inserted, err)
		}
		mustSendMsg(t, rt, sessB.ID, "healthy-b-1", "do not starve me")
		mustStartScheduler(t, rt)

		waitForRunCount(t, rt, sessA.ID, store.RunStatusCompleted, 1)
		waitForRunCount(t, rt, sessB.ID, store.RunStatusCompleted, 1)

		msgsA, err := rt.Store().ListMessages(ctx, sessA.ID)
		if err != nil || len(msgsA) < 1 || len(msgsA[0].Content) != 1 || msgsA[0].Content[0].Type != model.BlockTypeText || msgsA[0].Content[0].Text != "[unsupported_block:bogus]" {
			t.Fatalf("degraded poison message in sessA = (%+v, %v)", msgsA, err)
		}
	})

	t.Run("Shutdown cancels pending claim waiting on SQLite write lock without swallowing queued inbox events", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		startedA := make(chan struct{})
		prov := &blockingStreamProvider{name: "anthropic", started: startedA, release: make(chan struct{})}

		rt, err := core.New(
			core.WithHome(home),
			core.WithDefaultModel("anthropic/claude-sonnet-4-5"),
			core.WithModelSpec("anthropic/claude-sonnet-4-5", testkit.Spec("anthropic", model.WireAPIAnthropicMessages, "claude-sonnet-4-5")),
			core.WithProvider("anthropic", prov),
			core.WithWorkerCount(2),
			core.WithPollInterval(20*time.Second),
		)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = rt.Close() })

		ctx := context.Background()
		sessA := mustCreateSession(t, rt, store.Session{Title: "ActiveA"})
		sessB := mustCreateSession(t, rt, store.Session{Title: "QueuedB", Paused: true})

		mustSendMsg(t, rt, sessA.ID, "shutdown-a-1", "block worker 1")
		mustSendMsg(t, rt, sessB.ID, "shutdown-b-keep", "must remain pending across shutdown")
		mustStartScheduler(t, rt)

		select {
		case <-startedA:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for session A stream to start")
		}

		// Unpause Session B directly in Store without waking Worker 2, then hold the SQLite write lock
		// before waking Worker 2 via idempotent ResumeSession so Worker 2 blocks waiting for the write lock.
		sessB.Paused = false
		if _, err := rt.Store().UpdateSession(ctx, sessB); err != nil {
			t.Fatal(err)
		}
		txLocked := make(chan struct{})
		releaseTx := make(chan struct{})
		txDone := make(chan error, 1)
		go func() {
			txDone <- rt.Store().WithTx(ctx, func(_ *sql.Tx) error {
				close(txLocked)
				<-releaseTx
				return nil
			})
		}()
		select {
		case <-txLocked:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out acquiring test write lock")
		}

		// Idempotent ResumeSession does not write to SQLite and sends wakeup to Worker 2.
		if _, err := rt.ResumeSession(ctx, sessB.ID); err != nil {
			t.Fatalf("ResumeSession(B): %v", err)
		}
		// Give Worker 2 a moment to pass the read-only precheck and enter write-lock acquisition.
		time.Sleep(40 * time.Millisecond)

		shutdownErrCh := make(chan error, 1)
		go func() {
			shutdownErrCh <- rt.Shutdown(ctx)
		}()
		// Release the held write lock slightly after Shutdown begins cancelling workerRunCtx.
		time.Sleep(40 * time.Millisecond)
		close(releaseTx)

		if err := <-txDone; err != nil {
			t.Fatalf("test WithTx err = %v", err)
		}
		if err := <-shutdownErrCh; err != nil {
			t.Fatalf("Shutdown err = %v", err)
		}

		st, err := store.OpenReadOnly(filepath.Join(home, "state.db"))
		if err != nil {
			t.Fatalf("OpenReadOnly: %v", err)
		}
		defer func() { _ = st.Close() }()

		runsA, err := st.ListRuns(ctx, sessA.ID)
		if err != nil || len(runsA) != 1 || runsA[0].Status != store.RunStatusAborted {
			t.Fatalf("Session A runs after Shutdown = (%+v, %v), want 1 aborted", runsA, err)
		}
		runsB, err := st.ListRuns(ctx, sessB.ID)
		if err != nil || len(runsB) != 0 {
			t.Fatalf("Session B runs after Shutdown = (%+v, %v), want 0 (must not swallow queued event)", runsB, err)
		}
		pendingB, err := st.ListPendingEvents(ctx, sessB.ID)
		if err != nil || len(pendingB) != 1 || pendingB[0].IdempotencyKey != "shutdown-b-keep" || pendingB[0].Status != store.InboxEventStatusPending {
			t.Fatalf("Session B pending events after Shutdown = (%+v, %v), want [shutdown-b-keep pending]", pendingB, err)
		}
	})

	t.Run("EventInboxUpdated pending always precedes claimed for same event under rapid polling", func(t *testing.T) {
		t.Parallel()
		const total = 8
		turns := make([]model.ReplayTurn, total)
		for i := range total {
			turns[i] = turnEvents(model.StopReasonStop, nil, testkit.TextBlock(fmt.Sprintf("ok-%d", i)))
		}
		prov := model.NewReplayProvider(turns)
		rt := newSchedulerTestRuntime(t, prov, core.WithWorkerCount(4), core.WithPollInterval(5*time.Millisecond), core.WithCoalesceLimit(1))
		sess := mustCreateSession(t, rt, store.Session{Title: "EventOrder"})
		sub, err := rt.Events().Subscribe(context.Background(), core.SubscribeOptions{SessionID: sess.ID, BufferSize: 512})
		if err != nil {
			t.Fatalf("Subscribe: %v", err)
		}
		t.Cleanup(func() { _ = sub.Close() })
		mustStartScheduler(t, rt)

		for i := range total {
			mustSendMsg(t, rt, sess.ID, fmt.Sprintf("ord-%d", i), fmt.Sprintf("msg-%d", i))
			waitForRunCount(t, rt, sess.ID, store.RunStatusCompleted, i+1)
		}

		pendingSeq := make(map[string]uint64, total)
		claimedSeq := make(map[string]uint64, total)
		events := waitForEvents(t, sub, func(evs []core.Event) bool {
			finished := 0
			for _, ev := range evs {
				if ev.Type == core.EventRunFinished {
					finished++
				}
			}
			return finished >= total
		})
		for _, ev := range events {
			if ev.Type != core.EventInboxUpdated {
				continue
			}
			var data core.InboxEventData
			if err := json.Unmarshal(ev.Data, &data); err != nil {
				t.Fatalf("unmarshal inbox event: %v", err)
			}
			switch data.Status {
			case store.InboxEventStatusPending:
				pendingSeq[data.EventID] = ev.Seq
			case store.InboxEventStatusClaimed:
				claimedSeq[data.EventID] = ev.Seq
			}
		}
		if len(claimedSeq) != total || len(pendingSeq) != total {
			t.Fatalf("inbox notification counts pending=%d claimed=%d, want %d each", len(pendingSeq), len(claimedSeq), total)
		}
		for evID, cSeq := range claimedSeq {
			pSeq, ok := pendingSeq[evID]
			if !ok || pSeq >= cSeq {
				t.Fatalf("event %s out of order: pending seq=%d (ok=%v), claimed seq=%d", evID, pSeq, ok, cSeq)
			}
		}
	})
}

func TestSchedulerRelativeHomeAndChdirLockIdentity(t *testing.T) {
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	// Allocate temp dirs before registering cwd restore cleanup so LIFO cleanup leaves
	// dirA/dirB before t.TempDir removes them (required on Windows).
	dirA := t.TempDir()
	dirB := t.TempDir()
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	// 1. Relative WithHome("data") in dirA must remain pinned to dirA/data even after Chdir(dirB).
	if err := os.Chdir(dirA); err != nil {
		t.Fatal(err)
	}
	rtA, err := core.New(core.WithHome("data"), core.WithWorkerCount(1))
	if err != nil {
		t.Fatalf("core.New(relative data in dirA): %v", err)
	}
	t.Cleanup(func() { _ = rtA.Close() })

	wantHomeA, err := filepath.EvalSymlinks(filepath.Join(dirA, "data"))
	if err != nil {
		t.Fatal(err)
	}
	gotHomeA, err := filepath.EvalSymlinks(rtA.HomeDir())
	if err != nil {
		t.Fatal(err)
	}
	if gotHomeA != wantHomeA {
		t.Fatalf("rtA.HomeDir() = %q (resolved %q), want %q", rtA.HomeDir(), gotHomeA, wantHomeA)
	}

	if err := os.Chdir(dirB); err != nil {
		t.Fatal(err)
	}
	if err := rtA.Start(context.Background()); err != nil {
		t.Fatalf("rtA.Start after Chdir(dirB): %v", err)
	}
	if _, err := os.Stat(filepath.Join(dirB, "data", core.SchedulerLockFileName)); !os.IsNotExist(err) {
		t.Fatalf("unexpected lock file created in dirB: err=%v", err)
	}
	if _, err := core.AcquireSchedulerLock(filepath.Join(dirA, "data")); !errors.Is(err, core.ErrSchedulerLocked) {
		t.Fatalf("AcquireSchedulerLock(dirA/data) while rtA running = %v, want ErrSchedulerLocked", err)
	}
	if err := rtA.Shutdown(context.Background()); err != nil {
		t.Fatalf("rtA.Shutdown: %v", err)
	}

	// 2. Lock acquired via relative path "data" in dirA must be rejected when creating a Runtime
	// for relative path "data" in dirB after Chdir(dirB).
	if err := os.Chdir(dirA); err != nil {
		t.Fatal(err)
	}
	lockA, err := core.AcquireSchedulerLock("data")
	if err != nil {
		t.Fatalf("AcquireSchedulerLock(relative data in dirA): %v", err)
	}
	t.Cleanup(func() { _ = lockA.Release() })

	if err := os.Chdir(dirB); err != nil {
		t.Fatal(err)
	}
	// Pre-create dirB/data/runtime.lock as a distinct file to ensure os.SameFile rejects it.
	if err := os.MkdirAll(filepath.Join(dirB, "data"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirB, "data", core.SchedulerLockFileName), []byte{}, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := core.New(core.WithHome("data"), core.WithSchedulerLock(lockA)); !errors.Is(err, core.ErrInvalidConfig) {
		t.Fatalf("New(WithHome('data') in dirB with dirA lock) = %v, want ErrInvalidConfig", err)
	}
}

func TestReconcileReusedToolUseIDAcrossRunsAndStepsPreservesFork(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	home := t.TempDir()
	sideTool := &testTool{name: "write_file", sideEffect: core.SideEffectMutating}

	var (
		sessCrossRunID, run1ID, run2ID string
		sessMultiStepID, run3ID        string
	)
	{
		rt, err := core.New(core.WithHome(home), core.WithTools(sideTool))
		if err != nil {
			t.Fatal(err)
		}

		// Case 1: Cross-run reused tool_use_id ("call_1").
		// Run 1 finishes call_1 normally with a persisted tool_result.
		// Run 2 reuses call_1, persists ACCEPTED output, and crashes before writing tool_result.
		sess1 := mustCreateSession(t, rt, store.Session{Title: "CrossRunReusedToolID"})
		sessCrossRunID = sess1.ID

		run1, err := rt.Store().CreateRun(ctx, store.Run{SessionID: sess1.ID, Status: store.RunStatusRunning})
		if err != nil {
			t.Fatal(err)
		}
		run1ID = run1.ID
		_, acts1, err := rt.Store().CommitAssistantStepActions(ctx, store.CommitStepActionsParams{
			RunID: run1.ID, ExpectedEpoch: run1.Epoch, StepNo: 1,
			Message: store.StoredMessage{
				Role: model.RoleAssistant, StopReason: model.StopReasonToolUse,
				Content: []model.ContentBlock{testkit.ToolUseBlock("call_1", "read_file", `{"path":"a.go"}`)},
			},
			Actions: []store.Action{{
				ActionIndex: 0, ToolUseID: "call_1", ToolName: "read_file", ArgsJSON: json.RawMessage(`{"path":"a.go"}`),
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rt.Store().TransitionActionState(ctx, store.TransitionActionParams{
			ActionID: acts1[0].ID, ExpectedEpoch: run1.Epoch, ToState: store.ActionStateRunning,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := rt.Store().TransitionActionState(ctx, store.TransitionActionParams{
			ActionID: acts1[0].ID, ExpectedEpoch: run1.Epoch, ToState: store.ActionStateAccepted,
			ResultContent: "run1-output", ResultSummary: "run1-output",
		}); err != nil {
			t.Fatal(err)
		}
		step1 := 1
		if _, err := rt.Store().CommitRunStep(ctx, store.CommitRunStepParams{
			RunID: run1.ID, ExpectedEpoch: run1.Epoch, StepNo: &step1,
			Messages: []store.StoredMessage{{
				StepNo: 1, Role: model.RoleToolResult,
				Content: []model.ContentBlock{testkit.ToolResultBlock("call_1", "read_file", "run1-output")},
			}},
			ToStatus: store.RunStatusCompleted, StopReason: model.StopReasonStop,
		}); err != nil {
			t.Fatal(err)
		}

		run2, err := rt.Store().CreateRun(ctx, store.Run{SessionID: sess1.ID, Status: store.RunStatusRunning})
		if err != nil {
			t.Fatal(err)
		}
		run2ID = run2.ID
		_, acts2, err := rt.Store().CommitAssistantStepActions(ctx, store.CommitStepActionsParams{
			RunID: run2.ID, ExpectedEpoch: run2.Epoch, StepNo: 1,
			Message: store.StoredMessage{
				Role: model.RoleAssistant, StopReason: model.StopReasonToolUse,
				Content: []model.ContentBlock{testkit.ToolUseBlock("call_1", "read_file", `{"path":"b.go"}`)},
			},
			Actions: []store.Action{{
				ActionIndex: 0, ToolUseID: "call_1", ToolName: "read_file", ArgsJSON: json.RawMessage(`{"path":"b.go"}`),
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rt.Store().TransitionActionState(ctx, store.TransitionActionParams{
			ActionID: acts2[0].ID, ExpectedEpoch: run2.Epoch, ToState: store.ActionStateRunning,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := rt.Store().TransitionActionState(ctx, store.TransitionActionParams{
			ActionID: acts2[0].ID, ExpectedEpoch: run2.Epoch, ToState: store.ActionStateAccepted,
			ResultContent: "run2-output", ResultSummary: "run2-output",
		}); err != nil {
			t.Fatal(err)
		}

		// Case 2: Same-run multi-step reused tool_use_id ("call_1") plus running side-effect call.
		sess2 := mustCreateSession(t, rt, store.Session{Title: "SameRunMultiStepReusedToolID"})
		sessMultiStepID = sess2.ID
		run3, err := rt.Store().CreateRun(ctx, store.Run{SessionID: sess2.ID, Status: store.RunStatusRunning})
		if err != nil {
			t.Fatal(err)
		}
		run3ID = run3.ID
		_, step1Acts, err := rt.Store().CommitAssistantStepActions(ctx, store.CommitStepActionsParams{
			RunID: run3.ID, ExpectedEpoch: run3.Epoch, StepNo: 1,
			Message: store.StoredMessage{
				Role: model.RoleAssistant, StopReason: model.StopReasonToolUse,
				Content: []model.ContentBlock{testkit.ToolUseBlock("call_1", "read_file", `{"path":"s1.go"}`)},
			},
			Actions: []store.Action{{
				ActionIndex: 0, ToolUseID: "call_1", ToolName: "read_file", ArgsJSON: json.RawMessage(`{"path":"s1.go"}`),
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rt.Store().TransitionActionState(ctx, store.TransitionActionParams{
			ActionID: step1Acts[0].ID, ExpectedEpoch: run3.Epoch, ToState: store.ActionStateRunning,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := rt.Store().TransitionActionState(ctx, store.TransitionActionParams{
			ActionID: step1Acts[0].ID, ExpectedEpoch: run3.Epoch, ToState: store.ActionStateAccepted,
			ResultContent: "step1-output", ResultSummary: "step1-output",
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := rt.Store().CommitRunStep(ctx, store.CommitRunStepParams{
			RunID: run3.ID, ExpectedEpoch: run3.Epoch, StepNo: &step1,
			Messages: []store.StoredMessage{{
				StepNo: 1, Role: model.RoleToolResult,
				Content: []model.ContentBlock{testkit.ToolResultBlock("call_1", "read_file", "step1-output")},
			}},
		}); err != nil {
			t.Fatal(err)
		}

		// Step 2 reuses "call_1" (ACCEPTED) and leaves a side-effect action in running state.
		_, step2Acts, err := rt.Store().CommitAssistantStepActions(ctx, store.CommitStepActionsParams{
			RunID: run3.ID, ExpectedEpoch: run3.Epoch, StepNo: 2,
			Message: store.StoredMessage{
				Role: model.RoleAssistant, StopReason: model.StopReasonToolUse,
				Content: []model.ContentBlock{
					testkit.ToolUseBlock("call_1", "read_file", `{"path":"s2.go"}`),
					testkit.ToolUseBlock("call_se", "write_file", `{"path":"out.txt"}`),
				},
			},
			Actions: []store.Action{
				{ActionIndex: 0, ToolUseID: "call_1", ToolName: "read_file", ArgsJSON: json.RawMessage(`{"path":"s2.go"}`)},
				{ActionIndex: 1, ToolUseID: "call_se", ToolName: "write_file", ArgsJSON: json.RawMessage(`{"path":"out.txt"}`), SideEffect: true},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rt.Store().TransitionActionState(ctx, store.TransitionActionParams{
			ActionID: step2Acts[0].ID, ExpectedEpoch: run3.Epoch, ToState: store.ActionStateRunning,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := rt.Store().TransitionActionState(ctx, store.TransitionActionParams{
			ActionID: step2Acts[0].ID, ExpectedEpoch: run3.Epoch, ToState: store.ActionStateAccepted,
			ResultContent: "step2-output", ResultSummary: "step2-output",
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := rt.Store().TransitionActionState(ctx, store.TransitionActionParams{
			ActionID: step2Acts[1].ID, ExpectedEpoch: run3.Epoch, ToState: store.ActionStateRunning,
		}); err != nil {
			t.Fatal(err)
		}
		if err := rt.Close(); err != nil {
			t.Fatal(err)
		}
	}

	// Restart a fresh Runtime on the same home and verify recovery.
	recoveredRT, err := core.New(core.WithHome(home), core.WithTools(sideTool), core.WithWorkerCount(1))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = recoveredRT.Close() })
	if err := recoveredRT.Start(ctx); err != nil {
		t.Fatalf("recoveredRT.Start: %v", err)
	}

	// Verify Case 1: Run 1 has 1 tool_result (no duplicate), Run 2 recovered 1 tool_result with exact output, Fork succeeds.
	msgs1, err := recoveredRT.Store().ListMessages(ctx, sessCrossRunID)
	if err != nil {
		t.Fatal(err)
	}
	var run1Results, run2Results []model.ContentBlock
	for _, m := range msgs1 {
		if m.Role != model.RoleToolResult {
			continue
		}
		switch m.RunID {
		case run1ID:
			run1Results = append(run1Results, m.Content...)
		case run2ID:
			run2Results = append(run2Results, m.Content...)
		}
	}
	if len(run1Results) != 1 || run1Results[0].ToolOutput != "run1-output" {
		t.Fatalf("run1 tool_results = %+v, want exactly 1 preserved run1-output", run1Results)
	}
	if len(run2Results) != 1 || run2Results[0].ToolUseID != "call_1" || run2Results[0].ToolOutput != "run2-output" || run2Results[0].IsError {
		t.Fatalf("run2 recovered tool_results = %+v, want 1 accepted run2-output", run2Results)
	}
	forked, err := recoveredRT.ForkSession(ctx, core.ForkRequest{SourceSessionID: sessCrossRunID, RunID: run2ID, StepNo: 1})
	if err != nil || forked.ForkedUpToSeq != 4 {
		t.Fatalf("ForkSession(run2, step 1) = (%+v, %v), want upToSeq=4", forked, err)
	}

	// Verify Case 2: Step 1 untouched, Step 2 recovered both call_1 (accepted output) and call_se (UNKNOWN, 0 re-executions).
	if got := sideTool.calls.Load(); got != 0 {
		t.Fatalf("side-effect tool re-executed %d times during recovery, want 0", got)
	}
	msgs2, err := recoveredRT.Store().ListMessages(ctx, sessMultiStepID)
	if err != nil {
		t.Fatal(err)
	}
	var step1ResCount, step2ResCount int
	var gotStep2Call1 string
	for _, m := range msgs2 {
		if m.RunID != run3ID || m.Role != model.RoleToolResult {
			continue
		}
		if m.StepNo == 1 {
			step1ResCount += len(m.Content)
		}
		if m.StepNo == 2 {
			step2ResCount += len(m.Content)
			for _, blk := range m.Content {
				if blk.ToolUseID == "call_1" {
					gotStep2Call1 = blk.ToolOutput
				}
			}
		}
	}
	if step1ResCount != 1 || step2ResCount != 2 || gotStep2Call1 != "step2-output" {
		t.Fatalf("multi-step recovery counts=(s1:%d, s2:%d) step2Call1=%q, want (1, 2, step2-output)",
			step1ResCount, step2ResCount, gotStep2Call1)
	}
	run3Acts, err := recoveredRT.Store().ListActionsByRun(ctx, run3ID)
	if err != nil || len(run3Acts) != 3 || run3Acts[2].State != store.ActionStateUnknown {
		t.Fatalf("run3 actions = (%+v, %v), want step2 side-effect action UNKNOWN", run3Acts, err)
	}
	// Step 1 remains forkable while Step 2 is blocked by UNKNOWN action.
	if _, err := recoveredRT.ForkSession(ctx, core.ForkRequest{SourceSessionID: sessMultiStepID, RunID: run3ID, StepNo: 1}); err != nil {
		t.Fatalf("ForkSession(run3, step 1) unexpected error: %v", err)
	}
	if _, err := recoveredRT.ForkSession(ctx, core.ForkRequest{SourceSessionID: sessMultiStepID, RunID: run3ID, StepNo: 2}); !errors.Is(err, store.ErrIncompleteStep) {
		t.Fatalf("ForkSession(run3, step 2 with UNKNOWN) = %v, want ErrIncompleteStep", err)
	}
}

func TestRuntimeIdempotencyKeyCrossTypeConflictSymmetric(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	rt := newSchedulerTestRuntime(t, nil)
	sess := mustCreateSession(t, rt, store.Session{Title: "CrossTypeIdempotency"})

	// Order 1: Steer first, then SendUserMessage with same IdempotencyKey -> ErrConflict (never silently swallowed).
	if _, err := rt.Steer(ctx, core.SteerRequest{
		IdempotencyKey: "shared-key-1", SessionID: sess.ID, Text: "steer first",
	}); err != nil {
		t.Fatalf("Steer(shared-key-1): %v", err)
	}
	if _, _, err := rt.SendUserMessage(ctx, core.SendUserMessageRequest{
		IdempotencyKey: "shared-key-1", SessionID: sess.ID, Text: "user message second",
	}); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("SendUserMessage after Steer with same key = %v, want store.ErrConflict", err)
	}

	// Order 2: SendUserMessage first, then Steer with same IdempotencyKey -> ErrConflict.
	if _, _, err := rt.SendUserMessage(ctx, core.SendUserMessageRequest{
		IdempotencyKey: "shared-key-2", SessionID: sess.ID, Text: "user message first",
	}); err != nil {
		t.Fatalf("SendUserMessage(shared-key-2): %v", err)
	}
	if _, err := rt.Steer(ctx, core.SteerRequest{
		IdempotencyKey: "shared-key-2", SessionID: sess.ID, Text: "steer second",
	}); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("Steer after SendUserMessage with same key = %v, want store.ErrConflict", err)
	}

	pending, err := rt.Store().ListPendingEvents(ctx, sess.ID)
	if err != nil || len(pending) != 2 {
		t.Fatalf("pending events = (%+v, %v), want exactly 2 original events", pending, err)
	}
}

func TestWithSchedulerSessionIsolatesClaimAndOrphanRecovery(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	home := t.TempDir()

	// Seed Session A (with a queued orphan run + a new message) and Session B
	// (with an orphan running run + pending inbox task requesting a counted tool).
	seedRT, err := core.New(core.WithHome(home))
	if err != nil {
		t.Fatal(err)
	}
	sessA := mustCreateSession(t, seedRT, store.Session{Title: "SessionA", ActiveModel: "anthropic/claude-sonnet-4-5"})
	sessB := mustCreateSession(t, seedRT, store.Session{Title: "SessionB", ActiveModel: "anthropic/claude-sonnet-4-5"})

	orphanA, err := seedRT.Store().CreateRun(ctx, store.Run{SessionID: sessA.ID, Status: store.RunStatusQueued})
	if err != nil {
		t.Fatal(err)
	}
	orphanB, err := seedRT.Store().CreateRun(ctx, store.Run{SessionID: sessB.ID, Status: store.RunStatusQueued})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := seedRT.Store().EnqueueEvent(ctx, store.InboxEvent{
		IdempotencyKey: "iso-b-pending",
		SessionID:      sessB.ID,
		Type:           core.InboxEventTypeUserMessage,
		Payload:        json.RawMessage(`{"text":"trigger B tool"}`),
	}); err != nil {
		t.Fatal(err)
	}
	if err := seedRT.Close(); err != nil {
		t.Fatal(err)
	}

	var llmCallsB atomic.Int32
	countedTool := &testTool{
		name:       "counted_tool",
		sideEffect: core.SideEffectMutating,
	}
	prov := &funcStreamProvider{
		name: "anthropic",
		streamFn: func(_ context.Context, req *model.GenerateRequest) (<-chan model.StreamEvent, error) {
			ch := make(chan model.StreamEvent, 3)
			for _, m := range req.Messages {
				for _, b := range m.Content {
					if strings.Contains(b.Text, "trigger B tool") {
						llmCallsB.Add(1)
						ch <- model.StreamEvent{Type: model.StreamEventToolUseStart, ToolUseID: "tu_b", ToolName: "counted_tool"}
						ch <- model.StreamEvent{Type: model.StreamEventToolUseEnd, ToolUseID: "tu_b", ToolName: "counted_tool", ToolInput: json.RawMessage(`{}`)}
						ch <- model.StreamEvent{Type: model.StreamEventDone, StopReason: model.StopReasonToolUse}
						close(ch)
						return ch, nil
					}
				}
			}
			ch <- model.StreamEvent{Type: model.StreamEventTextDelta, Delta: "A-done"}
			ch <- model.StreamEvent{Type: model.StreamEventDone, StopReason: model.StopReasonStop}
			close(ch)
			return ch, nil
		},
	}

	spec := testkit.Spec("anthropic", model.WireAPIAnthropicMessages, "claude-sonnet-4-5")
	rt := newTestRuntime(t,
		core.WithHome(home),
		core.WithDefaultModel("anthropic/claude-sonnet-4-5"),
		core.WithModelSpec("anthropic/claude-sonnet-4-5", spec),
		core.WithProvider("anthropic", prov),
		core.WithTools(countedTool),
		core.WithSchedulerSession(sessA.ID),
		core.WithPollInterval(20*time.Millisecond),
	)
	mustStartScheduler(t, rt)
	mustSendMsg(t, rt, sessA.ID, "iso-a-msg", "run A only")

	// Session A orphan run finalized as failed, and new run completed.
	runsA := waitForRunCount(t, rt, sessA.ID, store.RunStatusCompleted, 1)
	if len(runsA) != 2 || runsA[0].ID != orphanA.ID || runsA[0].Status != store.RunStatusFailed {
		t.Fatalf("Session A runs = %+v, want [orphanA=failed, new=completed]", runsA)
	}

	// Allow a brief poll interval to confirm idle workers never touch Session B.
	time.Sleep(80 * time.Millisecond)

	if got := countedTool.calls.Load(); got != 0 {
		t.Fatalf("Session B counted_tool executed %d times, want 0", got)
	}
	if got := llmCallsB.Load(); got != 0 {
		t.Fatalf("Session B LLM invoked %d times, want 0", got)
	}
	evB, err := rt.Store().GetEvent(ctx, "iso-b-pending")
	if err != nil || evB.Status != store.InboxEventStatusPending || evB.RunID != "" || evB.ClaimedAt != nil {
		t.Fatalf("Session B inbox event modified: (%+v, %v)", evB, err)
	}
	gotOrphanB, err := rt.Store().GetRun(ctx, orphanB.ID)
	if err != nil || gotOrphanB.Status != store.RunStatusQueued {
		t.Fatalf("Session B orphan run touched by Session A scoped runtime: (%+v, %v)", gotOrphanB, err)
	}
}
