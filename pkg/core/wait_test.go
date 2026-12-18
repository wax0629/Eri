package core_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
)

type funcWaitTool struct {
	name   string
	se     core.SideEffect
	execFn func(ctx context.Context, call core.Call) (core.Result, error)
}

func (f *funcWaitTool) Name() string                { return f.name }
func (f *funcWaitTool) Description() string         { return "test wait tool" }
func (f *funcWaitTool) Schema() json.RawMessage     { return json.RawMessage(`{"type":"object"}`) }
func (f *funcWaitTool) SideEffect() core.SideEffect { return f.se }
func (f *funcWaitTool) Execute(ctx context.Context, call core.Call) (core.Result, error) {
	return f.execFn(ctx, call)
}

func waitForRunSuspended(t *testing.T, rt *core.Runtime, sessionID, wantTaskID string) store.Run {
	t.Helper()
	ctx := context.Background()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		runs, err := rt.Store().ListRuns(ctx, sessionID)
		if err != nil {
			t.Fatalf("ListRuns(%s): %v", sessionID, err)
		}
		for _, r := range runs {
			if r.Status == store.RunStatusRunning {
				if wait, ok := store.ParseRunTaskWait(r); ok && wait.TaskID == wantTaskID {
					return r
				}
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for session %s Run to suspend on task %q", sessionID, wantTaskID)
	return store.Run{}
}

func streamToolUses(uses ...model.ContentBlock) <-chan model.StreamEvent {
	ch := make(chan model.StreamEvent, len(uses)*2+2)
	for _, u := range uses {
		ch <- model.StreamEvent{
			Type:      model.StreamEventToolUseStart,
			ToolUseID: u.ToolUseID,
			ToolName:  u.ToolName,
		}
		ch <- model.StreamEvent{
			Type:      model.StreamEventToolUseEnd,
			ToolUseID: u.ToolUseID,
			ToolName:  u.ToolName,
			ToolInput: u.ToolInput,
		}
	}
	ch <- model.StreamEvent{Type: model.StreamEventDone, StopReason: model.StopReasonToolUse}
	close(ch)
	return ch
}

func streamFinalText(text string) <-chan model.StreamEvent {
	ch := make(chan model.StreamEvent, 2)
	ch <- model.StreamEvent{Type: model.StreamEventTextDelta, Delta: text}
	ch <- model.StreamEvent{Type: model.StreamEventDone, StopReason: model.StopReasonStop}
	close(ch)
	return ch
}

// TestTaskWait_WorkerReleaseIdempotentWakeupAndNonUserSource validates the core Slice 2C
// background wait & wakeup acceptance criteria:
//  1. With workerCount=1 and a long PollInterval, Session A suspends waiting for a task
//     and immediately releases the sole scheduler worker so Session B finishes completely
//     while Session A performs zero model calls and zero busy polling.
//  2. Concurrent duplicate NotifyTaskCompleted deliveries for (task_id, run_id) persist
//     a single event_inbox row with type="task_completed" and wake Run A exactly once.
//  3. Run A resumes with the same RunID and incremented lease Epoch, injects the task
//     outcome as a clearly source-attributed tool_result (never user_message), preserves
//     sibling step tool results, and leaves zero leaked wait metadata upon completion.
func TestTaskWait_WorkerReleaseIdempotentWakeupAndNonUserSource(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var (
		sessACalls atomic.Int32
		sessBCalls atomic.Int32
		step2Mu    sync.Mutex
		step2Msgs  []model.Message
	)

	waitTool := &funcWaitTool{
		name: "task",
		se:   core.SideEffectReadOnly,
		execFn: func(_ context.Context, _ core.Call) (core.Result, error) {
			return core.Result{
				Output:        "waiting for background task tsk_bg_1",
				WaitForTaskID: "tsk_bg_1",
			}, nil
		},
	}
	noteTool := &funcWaitTool{
		name: "read_note",
		se:   core.SideEffectReadOnly,
		execFn: func(_ context.Context, _ core.Call) (core.Result, error) {
			return core.Result{Output: "sibling note content"}, nil
		},
	}

	var sessAID, sessBID string
	prov := &funcStreamProvider{
		name: "anthropic",
		streamFn: func(_ context.Context, req *model.GenerateRequest) (<-chan model.StreamEvent, error) {
			// Identify session from first user message text.
			firstText := ""
			if len(req.Messages) > 0 && len(req.Messages[0].Content) > 0 {
				firstText = req.Messages[0].Content[0].Text
			}
			if firstText == "run-session-B" {
				sessBCalls.Add(1)
				return streamFinalText("session B finished while A waited"), nil
			}

			n := sessACalls.Add(1)
			if n == 1 {
				return streamToolUses(
					model.ContentBlock{
						Type:      model.BlockTypeToolUse,
						ToolUseID: "tu_note_1",
						ToolName:  "read_note",
						ToolInput: json.RawMessage(`{}`),
					},
					model.ContentBlock{
						Type:      model.BlockTypeToolUse,
						ToolUseID: "tu_wait_1",
						ToolName:  "task",
						ToolInput: json.RawMessage(`{"action":"wait","task_id":"tsk_bg_1"}`),
					},
				), nil
			}
			step2Mu.Lock()
			step2Msgs = model.CloneMessages(req.Messages)
			step2Mu.Unlock()
			return streamFinalText("background task verified and done"), nil
		},
	}

	rt := newSchedulerTestRuntime(t, prov,
		core.WithWorkerCount(1),
		core.WithPollInterval(10*time.Second),
		core.WithTools(waitTool, noteTool),
	)
	sessA := mustCreateSession(t, rt, store.Session{Title: "SessionA"})
	sessB := mustCreateSession(t, rt, store.Session{Title: "SessionB"})
	sessAID, sessBID = sessA.ID, sessB.ID
	_ = sessAID
	_ = sessBID

	mustStartScheduler(t, rt)

	// Start Session A and wait until it suspends waiting on tsk_bg_1.
	mustSendMsg(t, rt, sessA.ID, "msg-a-1", "run-session-A")
	runA := waitForRunSuspended(t, rt, sessA.ID, "tsk_bg_1")
	if runA.Status != store.RunStatusRunning || runA.Epoch != 1 {
		t.Fatalf("suspended Run A = (status=%q, epoch=%d), want (running, 1)", runA.Status, runA.Epoch)
	}
	if got := sessACalls.Load(); got != 1 {
		t.Fatalf("Session A model calls while waiting = %d, want 1", got)
	}

	// Prove the sole worker goroutine was released: Session B runs and completes
	// while Session A remains suspended with zero model calls.
	mustSendMsg(t, rt, sessB.ID, "msg-b-1", "run-session-B")
	runsB := waitForRunCount(t, rt, sessB.ID, store.RunStatusCompleted, 1)
	if len(runsB) != 1 || sessBCalls.Load() != 1 {
		t.Fatalf("Session B failed to complete while A waited: runsB=%+v calls=%d", runsB, sessBCalls.Load())
	}
	if got := sessACalls.Load(); got != 1 {
		t.Fatalf("Session A made unexpected model call while waiting: got %d, want 1", got)
	}

	// Fire 8 concurrent duplicate NotifyTaskCompleted calls for the same (task_id, run_id).
	const dupCount = 8
	exitCode := 0
	finishedAt := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	results := make([]core.TaskCompletionNotifyResult, dupCount)
	errs := make([]error, dupCount)
	var wg sync.WaitGroup
	startCh := make(chan struct{})
	for i := range dupCount {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startCh
			results[idx], errs[idx] = rt.NotifyTaskCompleted(ctx, core.TaskCompletionEvent{
				TaskID:      "tsk_bg_1",
				SessionID:   sessA.ID,
				RunID:       runA.ID,
				Status:      "exited",
				ExitCode:    &exitCode,
				DurationMs:  420,
				OutputBytes: 128,
				Command:     "go test ./...",
				Summary:     "42 tests passed",
				FinishedAt:  &finishedAt,
			})
		}(i)
	}
	close(startCh)
	wg.Wait()

	insertedCount := 0
	duplicateCount := 0
	for i := range dupCount {
		if errs[i] != nil {
			t.Fatalf("NotifyTaskCompleted[%d] err = %v", i, errs[i])
		}
		if results[i].Inserted {
			insertedCount++
		}
		if results[i].Duplicate {
			duplicateCount++
		}
	}
	if insertedCount != 1 || duplicateCount != dupCount-1 {
		t.Fatalf("concurrent NotifyTaskCompleted counts: inserted=%d duplicate=%d, want 1 and %d", insertedCount, duplicateCount, dupCount-1)
	}

	// Session A must wake up immediately (despite 10s PollInterval) and finish the SAME Run.
	completedA := waitForRunCount(t, rt, sessA.ID, store.RunStatusCompleted, 1)
	finalA := completedA[0]
	if finalA.ID != runA.ID {
		t.Fatalf("woken Run ID = %s, want original Run ID %s", finalA.ID, runA.ID)
	}
	if finalA.Epoch != 2 {
		t.Fatalf("woken Run Epoch = %d, want 2 (re-acquired lease)", finalA.Epoch)
	}
	if _, stillWaiting := store.ParseRunTaskWait(finalA); stillWaiting {
		t.Fatalf("completed Run A leaked task_wait metadata: %s", finalA.Metadata)
	}
	if got := sessACalls.Load(); got != 2 {
		t.Fatalf("Session A total model calls = %d, want 2 (1 before wait + 1 after single wakeup)", got)
	}

	// Inspect the model request on step 2: sibling tool_result + task_completed tool_result,
	// with no disguised user_message.
	step2Mu.Lock()
	gotStep2Msgs := step2Msgs
	step2Mu.Unlock()
	var userMsgCount int
	var foundNoteResult, foundTaskCompletedResult bool
	for _, m := range gotStep2Msgs {
		if m.Role == model.RoleUser {
			userMsgCount++
		}
		if m.Role == model.RoleToolResult {
			for _, blk := range m.Content {
				if blk.ToolUseID == "tu_note_1" && blk.ToolOutput == "sibling note content" {
					foundNoteResult = true
				}
				if blk.ToolUseID == "tu_wait_1" &&
					strings.Contains(blk.ToolOutput, "source: task_completed") &&
					strings.Contains(blk.ToolOutput, "task_id: tsk_bg_1") &&
					strings.Contains(blk.ToolOutput, "status: exited") &&
					strings.Contains(blk.ToolOutput, "exit_code: 0") &&
					strings.Contains(blk.ToolOutput, "42 tests passed") {
					foundTaskCompletedResult = true
				}
			}
		}
	}
	if userMsgCount != 1 {
		t.Fatalf("step 2 user message count = %d, want 1 (wakeup must never disguise as user_message): %+v", userMsgCount, gotStep2Msgs)
	}
	if !foundNoteResult || !foundTaskCompletedResult {
		t.Fatalf("step 2 tool results missing expected entries: note=%v taskCompleted=%v msgs=%+v", foundNoteResult, foundTaskCompletedResult, gotStep2Msgs)
	}

	// Verify persisted DB messages and event_inbox row.
	storedMsgs, err := rt.Store().ListMessages(ctx, sessA.ID)
	if err != nil {
		t.Fatalf("ListMessages(A): %v", err)
	}
	var persistedUserMsgs int
	var foundToolResultMeta bool
	for _, m := range storedMsgs {
		if m.Role == model.RoleUser {
			persistedUserMsgs++
		}
		if m.Role == model.RoleToolResult && len(m.Metadata) > 0 {
			var meta map[string]any
			if json.Unmarshal(m.Metadata, &meta) == nil &&
				meta["source"] == core.MessageSourceTaskCompleted &&
				meta["event_type"] == core.InboxEventTypeTaskCompleted &&
				meta["task_id"] == "tsk_bg_1" {
				foundToolResultMeta = true
			}
		}
	}
	if persistedUserMsgs != 1 {
		t.Fatalf("persisted user messages = %d, want 1", persistedUserMsgs)
	}
	if !foundToolResultMeta {
		t.Fatalf("persisted tool_result message missing task_completed source metadata: %+v", storedMsgs)
	}

	idemKey := core.TaskCompletedIdempotencyKey("tsk_bg_1", runA.ID)
	inboxEv, err := rt.Store().GetEvent(ctx, idemKey)
	if err != nil {
		t.Fatalf("GetEvent(%s): %v", idemKey, err)
	}
	if inboxEv.Type != core.InboxEventTypeTaskCompleted || inboxEv.Status != store.InboxEventStatusClaimed || inboxEv.RunID != runA.ID {
		t.Fatalf("persisted task_completed inbox event = %+v, want type=task_completed status=claimed run_id=%s", inboxEv, runA.ID)
	}

	// Post-completion duplicate notification must remain idempotent and never spawn a new Run.
	postDup, err := rt.NotifyTaskCompleted(ctx, core.TaskCompletionEvent{
		TaskID:    "tsk_bg_1",
		SessionID: sessA.ID,
		RunID:     runA.ID,
		Status:    "exited",
	})
	if err != nil || !postDup.Duplicate || postDup.Inserted || postDup.Woken {
		t.Fatalf("post-completion duplicate NotifyTaskCompleted = (%+v, %v), want duplicate & not woken", postDup, err)
	}
	allRunsA, err := rt.Store().ListRuns(ctx, sessA.ID)
	if err != nil || len(allRunsA) != 1 {
		t.Fatalf("expected exactly 1 Run in Session A, got (%+v, %v)", allRunsA, err)
	}
}

// TestTaskWait_LostWakeupRace_CompletedBeforeSuspend proves that if a background task
// finishes and delivers NotifyTaskCompleted before the Run persists its wait suspension,
// the Run consumes the persisted event immediately without suspending or deadlocking.
func TestTaskWait_LostWakeupRace_CompletedBeforeSuspend(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var (
		rtRef      atomic.Pointer[core.Runtime]
		modelCalls atomic.Int32
		step2Out   string
	)
	exitCode := 0
	waitTool := &funcWaitTool{
		name: "task",
		se:   core.SideEffectReadOnly,
		execFn: func(execCtx context.Context, call core.Call) (core.Result, error) {
			// Simulate the task finishing and notifying Runtime right before tool returns WaitForTaskID.
			notifyRes, err := rtRef.Load().NotifyTaskCompleted(execCtx, core.TaskCompletionEvent{
				TaskID:    "tsk_fast_1",
				SessionID: call.SessionID,
				RunID:     call.RunID,
				Status:    "exited",
				ExitCode:  &exitCode,
				Summary:   "finished before suspend",
			})
			if err != nil || !notifyRes.Inserted {
				return core.Result{}, fmt.Errorf("early NotifyTaskCompleted failed (res=%+v): %w", notifyRes, err)
			}
			return core.Result{
				Output:        "waiting for tsk_fast_1",
				WaitForTaskID: "tsk_fast_1",
			}, nil
		},
	}

	prov := &funcStreamProvider{
		name: "anthropic",
		streamFn: func(_ context.Context, req *model.GenerateRequest) (<-chan model.StreamEvent, error) {
			if modelCalls.Add(1) == 1 {
				return streamToolUses(model.ContentBlock{
					Type:      model.BlockTypeToolUse,
					ToolUseID: "tu_fast",
					ToolName:  "task",
					ToolInput: json.RawMessage(`{"action":"wait","task_id":"tsk_fast_1"}`),
				}), nil
			}
			for _, m := range req.Messages {
				if m.Role == model.RoleToolResult && len(m.Content) > 0 {
					step2Out = m.Content[0].ToolOutput
				}
			}
			return streamFinalText("got early completion without deadlock"), nil
		},
	}

	rt := newSchedulerTestRuntime(t, prov,
		core.WithWorkerCount(1),
		core.WithPollInterval(10*time.Second),
		core.WithTools(waitTool),
	)
	rtRef.Store(rt)
	sess := mustCreateSession(t, rt, store.Session{Title: "LostWakeupRace"})
	mustStartScheduler(t, rt)

	mustSendMsg(t, rt, sess.ID, "msg-fast-1", "wait on fast task")
	runs := waitForRunCount(t, rt, sess.ID, store.RunStatusCompleted, 1)
	if len(runs) != 1 {
		t.Fatalf("runs = %+v, want 1 completed", runs)
	}
	if runs[0].Epoch != 1 {
		t.Fatalf("early completion should continue without suspending (epoch=1), got epoch=%d", runs[0].Epoch)
	}
	if _, waiting := store.ParseRunTaskWait(runs[0]); waiting {
		t.Fatalf("leaked task_wait metadata: %s", runs[0].Metadata)
	}
	if !strings.Contains(step2Out, "source: task_completed") || !strings.Contains(step2Out, "finished before suspend") {
		t.Fatalf("step 2 tool_result missing early completion payload:\n%s", step2Out)
	}
	ev, err := rt.Store().GetEvent(ctx, core.TaskCompletedIdempotencyKey("tsk_fast_1", runs[0].ID))
	if err != nil || ev.Status != store.InboxEventStatusClaimed {
		t.Fatalf("early task_completed event = (%+v, %v), want claimed", ev, err)
	}
}

// TestTaskWait_AbortDuringWaitReleasesImmediatelyWithoutLeak verifies both AbortRun
// and AbortSession cleanly abort a suspended Run without waiting for task completion,
// persist paired tool_results, clear task_wait metadata, and allow subsequent Runs.
func TestTaskWait_AbortDuringWaitReleasesImmediatelyWithoutLeak(t *testing.T) {
	t.Parallel()

	for _, mode := range []string{"abort_run", "abort_session"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()

			var calls atomic.Int32
			waitTool := &funcWaitTool{
				name: "task",
				se:   core.SideEffectReadOnly,
				execFn: func(_ context.Context, _ core.Call) (core.Result, error) {
					return core.Result{Output: "waiting", WaitForTaskID: "tsk_abort_" + mode}, nil
				},
			}
			prov := &funcStreamProvider{
				name: "anthropic",
				streamFn: func(_ context.Context, _ *model.GenerateRequest) (<-chan model.StreamEvent, error) {
					if calls.Add(1) == 1 {
						return streamToolUses(model.ContentBlock{
							Type:      model.BlockTypeToolUse,
							ToolUseID: "tu_abort",
							ToolName:  "task",
							ToolInput: json.RawMessage(`{"action":"wait","task_id":"tsk_abort_` + mode + `"}`),
						}), nil
					}
					return streamFinalText("next run ok"), nil
				},
			}

			rt := newSchedulerTestRuntime(t, prov,
				core.WithWorkerCount(1),
				core.WithPollInterval(10*time.Second),
				core.WithTools(waitTool),
			)
			sess := mustCreateSession(t, rt, store.Session{Title: "AbortWait-" + mode})
			mustStartScheduler(t, rt)

			mustSendMsg(t, rt, sess.ID, "msg-1", "start and wait")
			suspended := waitForRunSuspended(t, rt, sess.ID, "tsk_abort_"+mode)

			var (
				aborted bool
				err     error
			)
			if mode == "abort_run" {
				aborted, err = rt.AbortRun(ctx, suspended.ID)
			} else {
				aborted, err = rt.AbortSession(ctx, sess.ID)
			}
			if err != nil || !aborted {
				t.Fatalf("%s = (%v, %v), want (true, nil)", mode, aborted, err)
			}

			abortedRuns := waitForRunCount(t, rt, sess.ID, store.RunStatusAborted, 1)
			if _, stillWaiting := store.ParseRunTaskWait(abortedRuns[0]); stillWaiting {
				t.Fatalf("aborted Run leaked task_wait metadata: %s", abortedRuns[0].Metadata)
			}

			acts, err := rt.Store().ListActionsByRun(ctx, suspended.ID)
			if err != nil || len(acts) != 1 || acts[0].State != store.ActionStateBlocked {
				t.Fatalf("waiting action after abort = (%+v, %v), want 1 BLOCKED action", acts, err)
			}

			// Verify paired tool_result exists (no unpaired tool_use left behind).
			msgs, err := rt.Store().ListMessages(ctx, sess.ID)
			if err != nil {
				t.Fatal(err)
			}
			hasPairedToolResult := false
			for _, m := range msgs {
				if m.RunID == suspended.ID && m.Role == model.RoleToolResult && len(m.Content) == 1 && m.Content[0].ToolUseID == "tu_abort" {
					hasPairedToolResult = true
				}
			}
			if !hasPairedToolResult {
				t.Fatalf("aborted waiting Run missing paired tool_result: %+v", msgs)
			}

			// Late NotifyTaskCompleted for the aborted Run must not wake or start a new Run.
			lateRes, err := rt.NotifyTaskCompleted(ctx, core.TaskCompletionEvent{
				TaskID:    "tsk_abort_" + mode,
				SessionID: sess.ID,
				RunID:     suspended.ID,
				Status:    "stopped",
			})
			if err != nil || lateRes.Woken || lateRes.Inserted {
				t.Fatalf("late NotifyTaskCompleted on aborted Run = (%+v, %v), want no-op", lateRes, err)
			}

			// Subsequent user message in the same session must proceed cleanly in a new Run.
			mustSendMsg(t, rt, sess.ID, "msg-2", "follow up after abort")
			allRuns := waitForRunCount(t, rt, sess.ID, store.RunStatusCompleted, 1)
			var followUp store.Run
			for _, r := range allRuns {
				if r.Status == store.RunStatusCompleted {
					followUp = r
				}
			}
			if len(allRuns) != 2 || followUp.ID == "" || followUp.ID == suspended.ID {
				t.Fatalf("post-abort Runs = %+v, want 2 runs with a new completed Run", allRuns)
			}
		})
	}
}

// TestTaskWait_SteerInterruptsWaitImmediatelyAndConsumesOnce verifies that sending a
// user Steer while a Run is suspended waiting for a background task immediately wakes
// the Run, resolves the wait action cleanly, delivers the steer exactly once, and
// leaves no leaked wait records.
func TestTaskWait_SteerInterruptsWaitImmediatelyAndConsumesOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var (
		calls     atomic.Int32
		step2Mu   sync.Mutex
		step2Msgs []model.Message
	)
	waitTool := &funcWaitTool{
		name: "task",
		se:   core.SideEffectReadOnly,
		execFn: func(_ context.Context, _ core.Call) (core.Result, error) {
			return core.Result{Output: "waiting", WaitForTaskID: "tsk_steer_1"}, nil
		},
	}
	prov := &funcStreamProvider{
		name: "anthropic",
		streamFn: func(_ context.Context, req *model.GenerateRequest) (<-chan model.StreamEvent, error) {
			if calls.Add(1) == 1 {
				return streamToolUses(model.ContentBlock{
					Type:      model.BlockTypeToolUse,
					ToolUseID: "tu_steer_wait",
					ToolName:  "task",
					ToolInput: json.RawMessage(`{"action":"wait","task_id":"tsk_steer_1"}`),
				}), nil
			}
			step2Mu.Lock()
			step2Msgs = model.CloneMessages(req.Messages)
			step2Mu.Unlock()
			return streamFinalText("switched direction per user steer"), nil
		},
	}

	rt := newSchedulerTestRuntime(t, prov,
		core.WithWorkerCount(1),
		core.WithPollInterval(10*time.Second),
		core.WithTools(waitTool),
	)
	sess := mustCreateSession(t, rt, store.Session{Title: "SteerWait"})
	mustStartScheduler(t, rt)

	mustSendMsg(t, rt, sess.ID, "msg-steer-start", "start and wait")
	suspended := waitForRunSuspended(t, rt, sess.ID, "tsk_steer_1")

	steerRes, err := rt.Steer(ctx, core.SteerRequest{
		IdempotencyKey: "steer-wake-1",
		SessionID:      sess.ID,
		Text:           "Stop waiting and give me a quick summary instead",
	})
	if err != nil {
		t.Fatalf("Steer: %v", err)
	}
	if steerRes.Disposition != core.SteerMergedActiveRun || steerRes.RunID != suspended.ID {
		t.Fatalf("SteerResult = %+v, want merged_active_run on %s", steerRes, suspended.ID)
	}

	completed := waitForRunCount(t, rt, sess.ID, store.RunStatusCompleted, 1)
	if completed[0].ID != suspended.ID || completed[0].Epoch != 2 {
		t.Fatalf("steered Run = (id=%s, epoch=%d), want (id=%s, epoch=2)", completed[0].ID, completed[0].Epoch, suspended.ID)
	}
	if _, stillWaiting := store.ParseRunTaskWait(completed[0]); stillWaiting {
		t.Fatalf("steered Run leaked task_wait metadata: %s", completed[0].Metadata)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("model calls = %d, want 2", got)
	}

	step2Mu.Lock()
	msgs := step2Msgs
	step2Mu.Unlock()
	var sawInterruptedToolResult, sawSteerUserMsg bool
	for _, m := range msgs {
		if m.Role == model.RoleToolResult {
			for _, blk := range m.Content {
				if blk.ToolUseID == "tu_steer_wait" && strings.Contains(blk.ToolOutput, "source: wait_interrupted") {
					sawInterruptedToolResult = true
				}
			}
		}
		if m.Role == model.RoleUser {
			for _, blk := range m.Content {
				if strings.Contains(blk.Text, "Stop waiting and give me a quick summary instead") {
					sawSteerUserMsg = true
				}
			}
		}
	}
	if !sawInterruptedToolResult || !sawSteerUserMsg {
		t.Fatalf("step 2 missing interrupted tool_result (%v) or steer message (%v): %+v", sawInterruptedToolResult, sawSteerUserMsg, msgs)
	}

	// Late task completion after steered Run completed must not start a new Run.
	lateRes, err := rt.NotifyTaskCompleted(ctx, core.TaskCompletionEvent{
		TaskID:    "tsk_steer_1",
		SessionID: sess.ID,
		RunID:     suspended.ID,
		Status:    "exited",
	})
	if err != nil || lateRes.Woken {
		t.Fatalf("late NotifyTaskCompleted = (%+v, %v), want Woken=false", lateRes, err)
	}
}

// TestTaskWait_ShutdownDrainsSuspendedRunsAsAborted verifies that Runtime.Shutdown
// cleanly aborts suspended waiting Runs, clears task_wait metadata, and persists
// paired tool_results before closing EventBus and Store.
func TestTaskWait_ShutdownDrainsSuspendedRunsAsAborted(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	waitTool := &funcWaitTool{
		name: "task",
		se:   core.SideEffectReadOnly,
		execFn: func(_ context.Context, _ core.Call) (core.Result, error) {
			return core.Result{Output: "waiting", WaitForTaskID: "tsk_shut_1"}, nil
		},
	}
	prov := &funcStreamProvider{
		name: "anthropic",
		streamFn: func(_ context.Context, _ *model.GenerateRequest) (<-chan model.StreamEvent, error) {
			return streamToolUses(model.ContentBlock{
				Type:      model.BlockTypeToolUse,
				ToolUseID: "tu_shut",
				ToolName:  "task",
				ToolInput: json.RawMessage(`{"action":"wait","task_id":"tsk_shut_1"}`),
			}), nil
		},
	}

	extStore, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = extStore.Close() })
	rt := newSchedulerTestRuntime(t, prov,
		core.WithStore(extStore),
		core.WithWorkerCount(1),
		core.WithPollInterval(10*time.Second),
		core.WithTools(waitTool),
	)
	sess := mustCreateSession(t, rt, store.Session{Title: "ShutdownWait"})
	mustStartScheduler(t, rt)

	mustSendMsg(t, rt, sess.ID, "msg-shut", "wait forever")
	suspended := waitForRunSuspended(t, rt, sess.ID, "tsk_shut_1")

	shutCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := rt.Shutdown(shutCtx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	gotRun, err := extStore.GetRun(ctx, suspended.ID)
	if err != nil {
		t.Fatalf("GetRun after Shutdown: %v", err)
	}
	if gotRun.Status != store.RunStatusAborted {
		t.Fatalf("suspended Run status after Shutdown = %q, want aborted", gotRun.Status)
	}
	if _, stillWaiting := store.ParseRunTaskWait(gotRun); stillWaiting {
		t.Fatalf("suspended Run leaked task_wait after Shutdown: %s", gotRun.Metadata)
	}
}

// TestTaskWait_ChainedWaitsMutatingWaitToolAndTargetResolution covers:
//   - Chained waits inside a single Run (epoch 1 -> 2 -> 3);
//   - A mutating tool declaring WaitForTaskID (transitions ACCEPTED before suspend,
//     preserving initial output alongside task_completed output);
//   - NotifyTaskCompleted target resolution when RunID is omitted or points to an
//     already-finished originating Run in the same session, plus input validation.
func TestTaskWait_ChainedWaitsMutatingWaitToolAndTargetResolution(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var (
		calls    atomic.Int32
		step3Out string
	)
	mutWaitTool := &funcWaitTool{
		name: "async_job",
		se:   core.SideEffectMutating,
		execFn: func(_ context.Context, call core.Call) (core.Result, error) {
			var in struct {
				TaskID string `json:"task_id"`
			}
			_ = json.Unmarshal(call.Input, &in)
			return core.Result{
				Output:        "started " + in.TaskID,
				WaitForTaskID: in.TaskID,
			}, nil
		},
	}
	prov := &funcStreamProvider{
		name: "anthropic",
		streamFn: func(_ context.Context, req *model.GenerateRequest) (<-chan model.StreamEvent, error) {
			switch calls.Add(1) {
			case 1:
				return streamToolUses(model.ContentBlock{
					Type:      model.BlockTypeToolUse,
					ToolUseID: "tu_job_1",
					ToolName:  "async_job",
					ToolInput: json.RawMessage(`{"task_id":"tsk_chain_1"}`),
				}), nil
			case 2:
				return streamToolUses(model.ContentBlock{
					Type:      model.BlockTypeToolUse,
					ToolUseID: "tu_job_2",
					ToolName:  "async_job",
					ToolInput: json.RawMessage(`{"task_id":"tsk_chain_2"}`),
				}), nil
			default:
				for _, m := range req.Messages {
					if m.Role == model.RoleToolResult && len(m.Content) > 0 {
						step3Out = m.Content[0].ToolOutput
					}
				}
				return streamFinalText("both chained waits completed"), nil
			}
		},
	}

	rt := newSchedulerTestRuntime(t, prov,
		core.WithWorkerCount(1),
		core.WithPollInterval(10*time.Second),
		core.WithTools(mutWaitTool),
	)
	sess := mustCreateSession(t, rt, store.Session{Title: "ChainedWait"})
	otherSess := mustCreateSession(t, rt, store.Session{Title: "OtherSess"})

	// Create an already-completed earlier Run in sess to verify cross-run redirect when
	// a newer Run in the same session is explicitly waiting on a task started earlier.
	priorRun, err := rt.Store().CreateRun(ctx, store.Run{SessionID: sess.ID, Status: store.RunStatusRunning})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Store().TransitionRunStatus(ctx, store.TransitionRunParams{
		RunID: priorRun.ID, ExpectedEpoch: priorRun.Epoch, ToStatus: store.RunStatusCompleted, StopReason: model.StopReasonStop,
	}); err != nil {
		t.Fatal(err)
	}

	// Input validation checks for NotifyTaskCompleted and SubmitInboxEvent(task_completed).
	if _, err := rt.NotifyTaskCompleted(ctx, core.TaskCompletionEvent{SessionID: sess.ID, Status: "exited"}); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("empty task_id err = %v, want ErrInvalidInput", err)
	}
	if _, err := rt.NotifyTaskCompleted(ctx, core.TaskCompletionEvent{TaskID: "tsk_bad", Status: "exited"}); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("missing session_id & run_id err = %v, want ErrInvalidInput", err)
	}
	if _, err := rt.NotifyTaskCompleted(ctx, core.TaskCompletionEvent{TaskID: "tsk_bad", SessionID: sess.ID, Status: "running"}); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("non-terminal status err = %v, want ErrInvalidInput", err)
	}
	if _, err := rt.NotifyTaskCompleted(ctx, core.TaskCompletionEvent{TaskID: "tsk_bad", SessionID: otherSess.ID, RunID: priorRun.ID, Status: "exited"}); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("cross-session run_id err = %v, want ErrInvalidInput", err)
	}
	if _, _, err := rt.SubmitInboxEvent(ctx, core.SubmitEventRequest{
		IdempotencyKey: "bad-tc-payload", SessionID: sess.ID, Type: core.InboxEventTypeTaskCompleted,
		Payload: json.RawMessage(`{"status":"running"}`),
	}); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("SubmitInboxEvent invalid task_completed payload err = %v, want ErrInvalidInput", err)
	}

	mustStartScheduler(t, rt)
	mustSendMsg(t, rt, sess.ID, "msg-chain", "run chained waits")

	// Wait 1: suspended on tsk_chain_1; mutating tool action must already be ACCEPTED (not running/UNKNOWN).
	wait1 := waitForRunSuspended(t, rt, sess.ID, "tsk_chain_1")
	acts1, err := rt.Store().ListActionsByRun(ctx, wait1.ID)
	if err != nil || len(acts1) != 1 || acts1[0].State != store.ActionStateAccepted {
		t.Fatalf("mutating wait tool action while suspended = (%+v, %v), want ACCEPTED", acts1, err)
	}

	// Notify without RunID -> resolves automatically to waiting Run wait1.
	n1, err := rt.NotifyTaskCompleted(ctx, core.TaskCompletionEvent{
		TaskID:    "tsk_chain_1",
		SessionID: sess.ID,
		Status:    "exited",
		Summary:   "phase 1 done",
	})
	if err != nil || !n1.Inserted || !n1.Woken || n1.TargetRun != wait1.ID {
		t.Fatalf("NotifyTaskCompleted(chain 1, omitted RunID) = (%+v, %v), want woken %s", n1, err, wait1.ID)
	}

	// Wait 2: same Run suspends on tsk_chain_2 at Epoch 2.
	wait2 := waitForRunSuspended(t, rt, sess.ID, "tsk_chain_2")
	if wait2.ID != wait1.ID || wait2.Epoch != 2 {
		t.Fatalf("second wait Run = (id=%s, epoch=%d), want (id=%s, epoch=2)", wait2.ID, wait2.Epoch, wait1.ID)
	}

	// Notify passing priorRun.ID (completed originating Run) -> redirects to newer waiting Run wait2!
	n2, err := rt.NotifyTaskCompleted(ctx, core.TaskCompletionEvent{
		TaskID:    "tsk_chain_2",
		SessionID: sess.ID,
		RunID:     priorRun.ID,
		Status:    "exited",
		Summary:   "phase 2 done",
	})
	if err != nil || !n2.Inserted || !n2.Woken || n2.TargetRun != wait2.ID {
		t.Fatalf("NotifyTaskCompleted(chain 2 via priorRun) = (%+v, %v), want redirected & woken %s", n2, err, wait2.ID)
	}

	completedRuns := waitForRunCount(t, rt, sess.ID, store.RunStatusCompleted, 2)
	var finalChain store.Run
	for _, r := range completedRuns {
		if r.ID == wait1.ID {
			finalChain = r
		}
	}
	if finalChain.ID == "" || finalChain.Epoch != 3 {
		t.Fatalf("final chained Run = %+v, want id=%s epoch=3", finalChain, wait1.ID)
	}
	if !strings.Contains(step3Out, "started tsk_chain_2") || !strings.Contains(step3Out, "phase 2 done") {
		t.Fatalf("mutating wait tool combined output missing initial or completion text:\n%s", step3Out)
	}
}
