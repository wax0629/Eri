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

// TestTaskWait_CrossRunPreSuspendLostWakeupRace covers P0-1:
//  1. Run 1 starts a background task and completes; Run 2 calls task(action="wait") on that task.
//     If the task finishes and fires NotifyTaskCompleted(RunID=run1.ID) after GetTask observed
//     "running" but BEFORE Run 2 persists task_wait, NotifyTaskCompleted redirects to active Run 2
//     so SuspendRunForTaskWait consumes it immediately without deadlocking.
//  2. Duplicate NotifyTaskCompleted for a terminal Run that already has a persisted completion
//     record returns Duplicate=true targeting the original Run and does not pollute an unrelated
//     newer active Run.
func TestTaskWait_CrossRunPreSuspendLostWakeupRace(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var (
		rtRef       *core.Runtime
		priorRunID  string
		sessID      string
		notifyMu    sync.Mutex
		notifyRes   core.TaskCompletionNotifyResult
		notifyErr   error
		notifyRunID string
		step2Mu     sync.Mutex
		step2Out    string
		calls       atomic.Int32
	)

	waitTool := &funcWaitTool{
		name: "task",
		se:   core.SideEffectReadOnly,
		execFn: func(execCtx context.Context, call core.Call) (core.Result, error) {
			// Simulate the cross-run pre-suspend race: GetTask observed "running", and before
			// SuspendRunForTaskWait persists task_wait, the task exits and notifies with the
			// already-completed originating RunID (priorRunID).
			zero := 0
			res, err := rtRef.NotifyTaskCompleted(execCtx, core.TaskCompletionEvent{
				TaskID:    "tsk_cross",
				SessionID: sessID,
				RunID:     priorRunID,
				Status:    "exited",
				ExitCode:  &zero,
				Summary:   "cross-run completed before suspend",
			})
			notifyMu.Lock()
			notifyRes, notifyErr, notifyRunID = res, err, call.RunID
			notifyMu.Unlock()
			return core.Result{
				Output:        "task_id: tsk_cross\nstatus: running\nwaiting: true\nnote: run suspended until background task finishes",
				WaitForTaskID: "tsk_cross",
			}, nil
		},
	}

	blockEntered := make(chan string, 1)
	releaseBlock := make(chan struct{})
	blockTool := &funcWaitTool{
		name: "slow_probe",
		se:   core.SideEffectReadOnly,
		execFn: func(_ context.Context, call core.Call) (core.Result, error) {
			blockEntered <- call.RunID
			<-releaseBlock
			return core.Result{Output: "probe done"}, nil
		},
	}

	prov := &funcStreamProvider{
		name: "anthropic",
		streamFn: func(_ context.Context, req *model.GenerateRequest) (<-chan model.StreamEvent, error) {
			switch calls.Add(1) {
			case 1:
				return streamToolUses(model.ContentBlock{
					Type:      model.BlockTypeToolUse,
					ToolUseID: "tu_cross_wait",
					ToolName:  "task",
					ToolInput: json.RawMessage(`{"action":"wait","task_id":"tsk_cross"}`),
				}), nil
			case 2:
				for _, m := range req.Messages {
					if m.Role == model.RoleToolResult {
						for _, blk := range m.Content {
							if blk.ToolUseID == "tu_cross_wait" {
								step2Mu.Lock()
								step2Out = blk.ToolOutput
								step2Mu.Unlock()
							}
						}
					}
				}
				return streamFinalText("cross-run wait resolved"), nil
			case 3:
				return streamToolUses(model.ContentBlock{
					Type:      model.BlockTypeToolUse,
					ToolUseID: "tu_probe",
					ToolName:  "slow_probe",
					ToolInput: json.RawMessage(`{}`),
				}), nil
			default:
				return streamFinalText("unrelated finished"), nil
			}
		},
	}

	rt := newSchedulerTestRuntime(t, prov,
		core.WithWorkerCount(1),
		core.WithPollInterval(10*time.Second),
		core.WithTools(waitTool, blockTool),
	)
	rtRef = rt
	sess := mustCreateSession(t, rt, store.Session{Title: "CrossRunRace"})
	sessID = sess.ID

	// Seed Run 1 as already completed (never received completion for tsk_cross,
	// but DID already receive a completion record for tsk_already_done).
	priorRun, err := rt.Store().CreateRun(ctx, store.Run{SessionID: sess.ID, Status: store.RunStatusRunning})
	if err != nil {
		t.Fatal(err)
	}
	priorRunID = priorRun.ID
	if _, _, err := rt.Store().EnqueueEvent(ctx, store.InboxEvent{
		IdempotencyKey: store.TaskCompletedIdempotencyKey("tsk_already_done", priorRun.ID),
		SessionID:      sess.ID,
		Type:           store.InboxEventTypeTaskCompleted,
		RunID:          priorRun.ID,
		Payload:        json.RawMessage(`{"task_id":"tsk_already_done","status":"exited"}`),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Store().TransitionRunStatus(ctx, store.TransitionRunParams{
		RunID:         priorRun.ID,
		ExpectedEpoch: priorRun.Epoch,
		ToStatus:      store.RunStatusCompleted,
		StopReason:    model.StopReasonStop,
	}); err != nil {
		t.Fatal(err)
	}

	mustStartScheduler(t, rt)
	mustSendMsg(t, rt, sess.ID, "msg-cross-2", "wait-cross-run")

	// Run 2 must complete cleanly at Epoch 1 without suspending or deadlocking.
	completed := waitForRunCount(t, rt, sess.ID, store.RunStatusCompleted, 2)
	notifyMu.Lock()
	gotNotifyRes, gotNotifyErr, gotRun2ID := notifyRes, notifyErr, notifyRunID
	notifyMu.Unlock()
	if gotNotifyErr != nil {
		t.Fatalf("NotifyTaskCompleted during pre-suspend race err = %v", gotNotifyErr)
	}
	if !gotNotifyRes.Inserted || gotNotifyRes.TargetRun != gotRun2ID {
		t.Fatalf("NotifyTaskCompleted = %+v, want Inserted=true TargetRun=%s", gotNotifyRes, gotRun2ID)
	}

	var run2 store.Run
	for _, r := range completed {
		if r.ID == gotRun2ID {
			run2 = r
		}
	}
	if run2.ID == "" || run2.Epoch != 1 {
		t.Fatalf("Run 2 = %+v, want id=%s epoch=1 (immediate pre-suspend consumption)", run2, gotRun2ID)
	}
	if _, stillWaiting := store.ParseRunTaskWait(run2); stillWaiting {
		t.Fatalf("Run 2 leaked task_wait metadata: %s", run2.Metadata)
	}
	step2Mu.Lock()
	gotOut := step2Out
	step2Mu.Unlock()
	if !strings.Contains(gotOut, "source: task_completed") || !strings.Contains(gotOut, "cross-run completed before suspend") {
		t.Fatalf("Run 2 step 2 tool_result missing redirected completion payload:\n%s", gotOut)
	}

	// Now run an unrelated active Run 3 and replay a duplicate completion for (tsk_already_done, priorRun).
	// Because priorRun already has a persisted completion record, duplicate delivery must NOT redirect to Run 3.
	mustSendMsg(t, rt, sess.ID, "msg-unrelated-3", "run-unrelated")
	var run3ID string
	select {
	case run3ID = <-blockEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Run 3 to enter slow_probe")
	}
	dupRes, dupErr := rt.NotifyTaskCompleted(ctx, core.TaskCompletionEvent{
		TaskID:    "tsk_already_done",
		SessionID: sess.ID,
		RunID:     priorRun.ID,
		Status:    "exited",
	})
	close(releaseBlock)
	if dupErr != nil {
		t.Fatalf("duplicate NotifyTaskCompleted err = %v", dupErr)
	}
	if dupRes.Inserted || !dupRes.Duplicate || dupRes.TargetRun != priorRun.ID || dupRes.Woken {
		t.Fatalf("duplicate NotifyTaskCompleted = %+v, want Duplicate=true TargetRun=%s Inserted=false", dupRes, priorRun.ID)
	}
	if _, err := rt.Store().GetEvent(ctx, store.TaskCompletedIdempotencyKey("tsk_already_done", run3ID)); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("duplicate delivery polluted unrelated Run 3: GetEvent err = %v, want ErrNotFound", err)
	}
	waitForRunCount(t, rt, sess.ID, store.RunStatusCompleted, 3)
}

// TestTaskWait_CrashRecoveryClearsWaitAndResumesSuspend_AndSyncExecuteRunDegrades covers P0-2 & P1-1:
//  1. Crash recovery of an orphan suspended Run clears stale runs.metadata_json["task_wait"],
//     degrades any recovery-phase wait output honestly, and wires onSuspend so subsequent steps
//     can suspend, release the sole worker (Session B completes), and wake up cleanly.
//  2. Calling public Runtime.ExecuteRun directly when a tool returns WaitForTaskID degrades
//     cleanly to a non-suspended tool_result without leaving an orphan running Run or fake "waiting: true".
//  3. Multiple concurrent read-only wait calls in a single step suspend only the first and
//     degrade secondary wait calls with an honest non-suspended tool_result.
func TestTaskWait_CrashRecoveryClearsWaitAndResumesSuspend_AndSyncExecuteRunDegrades(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("orphan suspended run clears task_wait and suspends again after recovery", func(t *testing.T) {
		t.Parallel()

		extStore, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		t.Cleanup(func() { _ = extStore.Close() })

		sessA, err := extStore.CreateSession(ctx, store.Session{Title: "RecoverWaitA"})
		if err != nil {
			t.Fatal(err)
		}
		sessB, err := extStore.CreateSession(ctx, store.Session{Title: "RecoverWaitB"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := extStore.AppendMessage(ctx, store.StoredMessage{
			SessionID: sessA.ID,
			Role:      model.RoleUser,
			Content:   []model.ContentBlock{{Type: model.BlockTypeText, Text: "recover-session-A"}},
		}); err != nil {
			t.Fatal(err)
		}
		orphanRun, err := extStore.CreateRun(ctx, store.Run{SessionID: sessA.ID, Status: store.RunStatusRunning})
		if err != nil {
			t.Fatal(err)
		}
		_, actions, err := extStore.CommitAssistantStepActions(ctx, store.CommitStepActionsParams{
			RunID:         orphanRun.ID,
			ExpectedEpoch: orphanRun.Epoch,
			StepNo:        1,
			Message: store.StoredMessage{
				StepNo: 1,
				Role:   model.RoleAssistant,
				Content: []model.ContentBlock{{
					Type:      model.BlockTypeToolUse,
					ToolUseID: "tu_crash_wait",
					ToolName:  "task",
					ToolInput: json.RawMessage(`{"action":"wait","task_id":"tsk_before_crash"}`),
				}},
			},
			Actions: []store.Action{{
				ActionIndex: 0,
				ToolUseID:   "tu_crash_wait",
				ToolName:    "task",
				ArgsJSON:    json.RawMessage(`{"action":"wait","task_id":"tsk_before_crash"}`),
				SideEffect:  false,
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		runningAct, err := extStore.TransitionActionState(ctx, store.TransitionActionParams{
			ActionID:      actions[0].ID,
			ExpectedEpoch: orphanRun.Epoch,
			ToState:       store.ActionStateRunning,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := extStore.SuspendRunForTaskWait(ctx, store.SuspendRunTaskWaitParams{
			RunID:         orphanRun.ID,
			ExpectedEpoch: orphanRun.Epoch,
			Wait: store.RunTaskWait{
				TaskID:    "tsk_before_crash",
				StepNo:    1,
				ActionID:  runningAct.ID,
				ToolUseID: runningAct.ToolUseID,
				ToolName:  runningAct.ToolName,
			},
		}); err != nil {
			t.Fatal(err)
		}

		waitTool := &funcWaitTool{
			name: "task",
			se:   core.SideEffectReadOnly,
			execFn: func(_ context.Context, call core.Call) (core.Result, error) {
				var in struct {
					TaskID string `json:"task_id"`
				}
				_ = json.Unmarshal(call.Input, &in)
				return core.Result{
					Output:        fmt.Sprintf("action: wait\ntask_id: %s\nstatus: running\nwaiting: true\nnote: run suspended until background task finishes", in.TaskID),
					WaitForTaskID: in.TaskID,
					Metadata: map[string]string{
						"action":  "wait",
						"task_id": in.TaskID,
						"waiting": "true",
					},
				}, nil
			},
		}

		var (
			sessACalls         atomic.Int32
			sessBCalls         atomic.Int32
			inspectMu          sync.Mutex
			waitClearedAtStep2 bool
			step2CrashToolOut  string
			step3ResumedOut    string
		)
		prov := &funcStreamProvider{
			name: "anthropic",
			streamFn: func(sCtx context.Context, req *model.GenerateRequest) (<-chan model.StreamEvent, error) {
				firstText := ""
				if len(req.Messages) > 0 && len(req.Messages[0].Content) > 0 {
					firstText = req.Messages[0].Content[0].Text
				}
				if firstText == "run-session-B-after-recover" {
					sessBCalls.Add(1)
					return streamFinalText("session B completed during recovered wait"), nil
				}

				if sessACalls.Add(1) == 1 {
					curRun, getErr := extStore.GetRun(sCtx, orphanRun.ID)
					if getErr != nil {
						return nil, getErr
					}
					_, stillWaiting := store.ParseRunTaskWait(curRun)
					var recoveredOut string
					for _, m := range req.Messages {
						if m.Role == model.RoleToolResult {
							for _, blk := range m.Content {
								if blk.ToolUseID == "tu_crash_wait" {
									recoveredOut = blk.ToolOutput
								}
							}
						}
					}
					inspectMu.Lock()
					waitClearedAtStep2 = !stillWaiting
					step2CrashToolOut = recoveredOut
					inspectMu.Unlock()

					return streamToolUses(model.ContentBlock{
						Type:      model.BlockTypeToolUse,
						ToolUseID: "tu_after_recover_wait",
						ToolName:  "task",
						ToolInput: json.RawMessage(`{"action":"wait","task_id":"tsk_after_recover"}`),
					}), nil
				}
				for _, m := range req.Messages {
					if m.Role == model.RoleToolResult {
						for _, blk := range m.Content {
							if blk.ToolUseID == "tu_after_recover_wait" {
								inspectMu.Lock()
								step3ResumedOut = blk.ToolOutput
								inspectMu.Unlock()
							}
						}
					}
				}
				return streamFinalText("recovered run finished after second wait"), nil
			},
		}

		rt := newSchedulerTestRuntime(t, prov,
			core.WithStore(extStore),
			core.WithWorkerCount(1),
			core.WithPollInterval(10*time.Second),
			core.WithTools(waitTool),
		)
		mustStartScheduler(t, rt)

		// The recovered Run must suspend cleanly on tsk_after_recover (proving onSuspend was wired).
		suspendedAfterRecover := waitForRunSuspended(t, rt, sessA.ID, "tsk_after_recover")
		if suspendedAfterRecover.ID != orphanRun.ID {
			t.Fatalf("suspended Run ID = %s, want orphan Run %s", suspendedAfterRecover.ID, orphanRun.ID)
		}

		inspectMu.Lock()
		gotCleared := waitClearedAtStep2
		gotCrashOut := step2CrashToolOut
		inspectMu.Unlock()
		if !gotCleared {
			t.Fatal("stale task_wait metadata was NOT cleared before recovered Run resumed inference")
		}
		if strings.Contains(gotCrashOut, "waiting: true") || strings.Contains(gotCrashOut, "run suspended") || !strings.Contains(gotCrashOut, "waiting: false") {
			t.Fatalf("recovery rerun tool_result leaked fake suspension text:\n%s", gotCrashOut)
		}

		// Prove the sole worker was released by the recovered Run: Session B completes now.
		mustSendMsg(t, rt, sessB.ID, "msg-b-recover", "run-session-B-after-recover")
		waitForRunCount(t, rt, sessB.ID, store.RunStatusCompleted, 1)
		if sessBCalls.Load() != 1 || sessACalls.Load() != 1 {
			t.Fatalf("unexpected model call counts while recovered Run waited: A=%d B=%d", sessACalls.Load(), sessBCalls.Load())
		}

		// Wake up the recovered Run and verify it finishes cleanly.
		exitZero := 0
		notifyRes, err := rt.NotifyTaskCompleted(ctx, core.TaskCompletionEvent{
			TaskID:    "tsk_after_recover",
			SessionID: sessA.ID,
			RunID:     orphanRun.ID,
			Status:    "exited",
			ExitCode:  &exitZero,
			Summary:   "recovered task finished",
		})
		if err != nil || !notifyRes.Inserted || !notifyRes.Woken {
			t.Fatalf("NotifyTaskCompleted(tsk_after_recover) = (%+v, %v)", notifyRes, err)
		}
		completedA := waitForRunCount(t, rt, sessA.ID, store.RunStatusCompleted, 1)
		if completedA[0].ID != orphanRun.ID {
			t.Fatalf("completed Run ID = %s, want %s", completedA[0].ID, orphanRun.ID)
		}
		if _, stillWaiting := store.ParseRunTaskWait(completedA[0]); stillWaiting {
			t.Fatalf("completed recovered Run leaked task_wait metadata: %s", completedA[0].Metadata)
		}
		inspectMu.Lock()
		gotResumedOut := step3ResumedOut
		inspectMu.Unlock()
		if !strings.Contains(gotResumedOut, "source: task_completed") || !strings.Contains(gotResumedOut, "recovered task finished") {
			t.Fatalf("resumed step 3 tool_result missing completion output:\n%s", gotResumedOut)
		}
	})

	t.Run("direct ExecuteRun degrades WaitForTaskID without leaving orphan running Run", func(t *testing.T) {
		t.Parallel()

		waitTool := &funcWaitTool{
			name: "task",
			se:   core.SideEffectReadOnly,
			execFn: func(_ context.Context, _ core.Call) (core.Result, error) {
				return core.Result{
					Output:        "action: wait\ntask_id: tsk_sync\nstatus: running\nwaiting: true\nnote: run suspended until background task finishes",
					WaitForTaskID: "tsk_sync",
					Metadata:      map[string]string{"action": "wait", "task_id": "tsk_sync", "waiting": "true"},
				}, nil
			},
		}

		var (
			calls    atomic.Int32
			step2Out string
		)
		prov := &funcStreamProvider{
			name: "anthropic",
			streamFn: func(_ context.Context, req *model.GenerateRequest) (<-chan model.StreamEvent, error) {
				if calls.Add(1) == 1 {
					return streamToolUses(model.ContentBlock{
						Type:      model.BlockTypeToolUse,
						ToolUseID: "tu_sync_wait",
						ToolName:  "task",
						ToolInput: json.RawMessage(`{"action":"wait","task_id":"tsk_sync"}`),
					}), nil
				}
				for _, m := range req.Messages {
					if m.Role == model.RoleToolResult && len(m.Content) > 0 {
						step2Out = m.Content[0].ToolOutput
					}
				}
				return streamFinalText("sync ExecuteRun finished"), nil
			},
		}

		rt := newSchedulerTestRuntime(t, prov, core.WithTools(waitTool))
		sess := mustCreateSession(t, rt, store.Session{Title: "SyncExecuteRunWait"})
		if _, err := rt.Store().AppendMessage(ctx, store.StoredMessage{
			SessionID: sess.ID,
			Role:      model.RoleUser,
			Content:   []model.ContentBlock{{Type: model.BlockTypeText, Text: "run sync"}},
		}); err != nil {
			t.Fatal(err)
		}
		run, err := rt.Store().CreateRun(ctx, store.Run{SessionID: sess.ID, Status: store.RunStatusQueued})
		if err != nil {
			t.Fatal(err)
		}

		out, err := rt.ExecuteRun(ctx, run, core.RunExecOptions{})
		if err != nil {
			t.Fatalf("ExecuteRun: %v", err)
		}
		if out.Status != store.RunStatusCompleted {
			t.Fatalf("direct ExecuteRun status = %q, want completed (must never return orphan running Run)", out.Status)
		}
		if _, stillWaiting := store.ParseRunTaskWait(out); stillWaiting {
			t.Fatalf("direct ExecuteRun leaked task_wait metadata: %s", out.Metadata)
		}
		if strings.Contains(step2Out, "waiting: true") || strings.Contains(step2Out, "run suspended") || !strings.Contains(step2Out, "waiting: false") {
			t.Fatalf("direct ExecuteRun tool_result leaked fake suspension text:\n%s", step2Out)
		}
		acts, err := rt.Store().ListActionsByRun(ctx, run.ID)
		if err != nil || len(acts) != 1 || acts[0].State != store.ActionStateAccepted || acts[0].ResultMetadata["waiting"] != "false" {
			t.Fatalf("direct ExecuteRun persisted action = (%+v, %v), want ACCEPTED with waiting=false", acts, err)
		}

		// Subsequent Run on the same session must not be blocked by idx_runs_one_running_per_session.
		if _, err := rt.Store().CreateRun(ctx, store.Run{SessionID: sess.ID, Status: store.RunStatusRunning}); err != nil {
			t.Fatalf("creating follow-up running Run after sync ExecuteRun failed: %v", err)
		}
	})

	t.Run("secondary concurrent wait action in same step degrades honestly", func(t *testing.T) {
		t.Parallel()

		waitTool := &funcWaitTool{
			name: "task",
			se:   core.SideEffectReadOnly,
			execFn: func(_ context.Context, call core.Call) (core.Result, error) {
				var in struct {
					TaskID string `json:"task_id"`
				}
				_ = json.Unmarshal(call.Input, &in)
				return core.Result{
					Output:        fmt.Sprintf("action: wait\ntask_id: %s\nstatus: running\nwaiting: true\nnote: run suspended until background task finishes", in.TaskID),
					WaitForTaskID: in.TaskID,
					Metadata:      map[string]string{"action": "wait", "task_id": in.TaskID, "waiting": "true"},
				}, nil
			},
		}

		var (
			calls        atomic.Int32
			secondaryOut string
		)
		prov := &funcStreamProvider{
			name: "anthropic",
			streamFn: func(_ context.Context, req *model.GenerateRequest) (<-chan model.StreamEvent, error) {
				if calls.Add(1) == 1 {
					return streamToolUses(
						model.ContentBlock{
							Type:      model.BlockTypeToolUse,
							ToolUseID: "tu_multi_1",
							ToolName:  "task",
							ToolInput: json.RawMessage(`{"action":"wait","task_id":"tsk_multi_1"}`),
						},
						model.ContentBlock{
							Type:      model.BlockTypeToolUse,
							ToolUseID: "tu_multi_2",
							ToolName:  "task",
							ToolInput: json.RawMessage(`{"action":"wait","task_id":"tsk_multi_2"}`),
						},
					), nil
				}
				for _, m := range req.Messages {
					if m.Role == model.RoleToolResult {
						for _, blk := range m.Content {
							if blk.ToolUseID == "tu_multi_2" {
								secondaryOut = blk.ToolOutput
							}
						}
					}
				}
				return streamFinalText("multi-wait finished"), nil
			},
		}

		rt := newSchedulerTestRuntime(t, prov,
			core.WithWorkerCount(1),
			core.WithPollInterval(10*time.Second),
			core.WithTools(waitTool),
		)
		sess := mustCreateSession(t, rt, store.Session{Title: "MultiWait"})
		mustStartScheduler(t, rt)
		mustSendMsg(t, rt, sess.ID, "msg-multi", "wait on two tasks")

		suspended := waitForRunSuspended(t, rt, sess.ID, "tsk_multi_1")
		acts, err := rt.Store().ListActionsByRun(ctx, suspended.ID)
		if err != nil || len(acts) != 2 {
			t.Fatalf("ListActionsByRun = (%+v, %v), want 2 actions", acts, err)
		}
		if acts[0].State != store.ActionStateRunning {
			t.Fatalf("primary wait action state = %q, want running", acts[0].State)
		}
		if acts[1].State != store.ActionStateAccepted || acts[1].ResultMetadata["waiting"] != "false" ||
			strings.Contains(acts[1].ResultContent, "waiting: true") || strings.Contains(acts[1].ResultContent, "run suspended") {
			t.Fatalf("secondary wait action leaked fake suspended text: %+v", acts[1])
		}

		if _, err := rt.NotifyTaskCompleted(ctx, core.TaskCompletionEvent{
			TaskID:    "tsk_multi_1",
			SessionID: sess.ID,
			RunID:     suspended.ID,
			Status:    "exited",
		}); err != nil {
			t.Fatalf("NotifyTaskCompleted(tsk_multi_1): %v", err)
		}
		waitForRunCount(t, rt, sess.ID, store.RunStatusCompleted, 1)
		if strings.Contains(secondaryOut, "waiting: true") || strings.Contains(secondaryOut, "run suspended") || !strings.Contains(secondaryOut, "waiting: false") {
			t.Fatalf("secondary wait tool_result sent to model leaked fake suspension text:\n%s", secondaryOut)
		}
	})
}

// TestTaskWait_InboxControlIsolationAndTerminalDiscardedSSE covers P0-3 & P1-2:
//  1. SubmitInboxEvent rejects task_completed (even with valid JSON payload) with ErrInvalidInput.
//  2. CancelInboxEvent and ExpediteInboxEvent reject pending task_completed events with
//     ErrInvalidTransition without aborting the active Run or mutating the event row.
//  3. When a Run terminates (aborted or completed) with an unconsumed pending task_completed
//     event, Runtime broadcasts EventInboxUpdated(Status=discarded) over SSE.
func TestTaskWait_InboxControlIsolationAndTerminalDiscardedSSE(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	toolEntered := make(chan string, 4)
	var (
		modeMu      sync.Mutex
		releaseCh   chan struct{}
		returnWait  bool
		waitTaskID  string
		shouldBlock bool
	)
	setToolBehavior := func(block, wait bool, taskID string) chan struct{} {
		ch := make(chan struct{})
		modeMu.Lock()
		releaseCh = ch
		shouldBlock = block
		returnWait = wait
		waitTaskID = taskID
		modeMu.Unlock()
		return ch
	}

	ctrlTool := &funcWaitTool{
		name: "task",
		se:   core.SideEffectReadOnly,
		execFn: func(execCtx context.Context, call core.Call) (core.Result, error) {
			modeMu.Lock()
			rel, blk, wait, tid := releaseCh, shouldBlock, returnWait, waitTaskID
			modeMu.Unlock()
			if blk {
				toolEntered <- call.RunID
				select {
				case <-rel:
				case <-execCtx.Done():
					return core.Result{}, execCtx.Err()
				}
			}
			if wait {
				return core.Result{Output: "waiting", WaitForTaskID: tid}, nil
			}
			return core.Result{Output: "tool completed normally"}, nil
		},
	}

	var calls atomic.Int32
	prov := &funcStreamProvider{
		name: "anthropic",
		streamFn: func(_ context.Context, req *model.GenerateRequest) (<-chan model.StreamEvent, error) {
			hasToolResult := false
			for _, m := range req.Messages {
				if m.Role == model.RoleToolResult {
					hasToolResult = true
					break
				}
			}
			if hasToolResult {
				return streamFinalText("done"), nil
			}
			n := calls.Add(1)
			return streamToolUses(model.ContentBlock{
				Type:      model.BlockTypeToolUse,
				ToolUseID: fmt.Sprintf("tu_ctrl_%d", n),
				ToolName:  "task",
				ToolInput: json.RawMessage(`{}`),
			}), nil
		},
	}

	rt := newSchedulerTestRuntime(t, prov,
		core.WithWorkerCount(1),
		core.WithPollInterval(10*time.Second),
		core.WithTools(ctrlTool),
	)
	sessA := mustCreateSession(t, rt, store.Session{Title: "CtrlIsolation"})
	sessB := mustCreateSession(t, rt, store.Session{Title: "AbortDiscardedSSE"})
	sessC := mustCreateSession(t, rt, store.Session{Title: "CompleteDiscardedSSE"})

	// 1. SubmitInboxEvent must reject task_completed even with a valid payload.
	if _, _, err := rt.SubmitInboxEvent(ctx, core.SubmitEventRequest{
		IdempotencyKey: "direct-tc-submit",
		SessionID:      sessA.ID,
		Type:           core.InboxEventTypeTaskCompleted,
		Payload:        json.RawMessage(`{"task_id":"tsk_direct","status":"exited"}`),
	}); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("SubmitInboxEvent(valid task_completed) err = %v, want ErrInvalidInput", err)
	}

	sub, err := rt.Events().Subscribe(ctx, core.SubscribeOptions{BufferSize: 128})
	if err != nil {
		t.Fatalf("Events().Subscribe: %v", err)
	}
	defer func() { _ = sub.Close() }()

	waitForInboxStatusEvent := func(wantEventID string, wantStatus store.InboxEventStatus) {
		t.Helper()
		deadline := time.After(5 * time.Second)
		for {
			select {
			case ev, ok := <-sub.Events():
				if !ok {
					t.Fatalf("event subscription closed waiting for %s status %s", wantEventID, wantStatus)
				}
				if ev.Type != core.EventInboxUpdated {
					continue
				}
				var data core.InboxEventData
				if err := json.Unmarshal(ev.Data, &data); err != nil {
					t.Fatalf("unmarshal EventInboxUpdated: %v", err)
				}
				if data.EventID == wantEventID && data.Status == wantStatus {
					return
				}
			case <-deadline:
				t.Fatalf("timed out waiting for SSE EventInboxUpdated(event_id=%s, status=%s)", wantEventID, wantStatus)
			}
		}
	}

	mustStartScheduler(t, rt)

	// 2. Pending task_completed bound to active Run A cannot be canceled or expedited.
	relA := setToolBehavior(true, true, "tsk_ctrl_1")
	mustSendMsg(t, rt, sessA.ID, "msg-ctrl-a", "run A")
	var runAID string
	select {
	case runAID = <-toolEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Run A tool entry")
	}

	n1, err := rt.NotifyTaskCompleted(ctx, core.TaskCompletionEvent{
		TaskID:    "tsk_ctrl_1",
		SessionID: sessA.ID,
		RunID:     runAID,
		Status:    "exited",
		Summary:   "protected completion",
	})
	if err != nil || !n1.Inserted {
		t.Fatalf("NotifyTaskCompleted(Run A) = (%+v, %v)", n1, err)
	}
	waitForInboxStatusEvent(n1.Event.ID, store.InboxEventStatusPending)

	if _, _, err := rt.CancelInboxEvent(ctx, n1.Event.ID); !errors.Is(err, store.ErrInvalidTransition) {
		t.Fatalf("Runtime.CancelInboxEvent(task_completed) err = %v, want ErrInvalidTransition", err)
	}
	if _, err := rt.ExpediteInboxEvent(ctx, n1.Event.ID); !errors.Is(err, store.ErrInvalidTransition) {
		t.Fatalf("Runtime.ExpediteInboxEvent(task_completed) err = %v, want ErrInvalidTransition", err)
	}
	gotEv1, err := rt.Store().GetEventByID(ctx, n1.Event.ID)
	if err != nil || gotEv1.Status != store.InboxEventStatusPending || gotEv1.RunID != runAID {
		t.Fatalf("task_completed mutated after rejected Cancel/Expedite: (%+v, %v)", gotEv1, err)
	}

	close(relA)
	completedA := waitForRunCount(t, rt, sessA.ID, store.RunStatusCompleted, 1)
	if completedA[0].ID != runAID {
		t.Fatalf("Run A did not complete normally after rejected control calls: %+v", completedA)
	}

	// 3. Aborting Run B discards its unconsumed pending task_completed AND broadcasts SSE discarded.
	_ = setToolBehavior(true, false, "")
	mustSendMsg(t, rt, sessB.ID, "msg-ctrl-b", "run B")
	var runBID string
	select {
	case runBID = <-toolEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Run B tool entry")
	}

	n2, err := rt.NotifyTaskCompleted(ctx, core.TaskCompletionEvent{
		TaskID:    "tsk_abort_sse",
		SessionID: sessB.ID,
		RunID:     runBID,
		Status:    "exited",
	})
	if err != nil || !n2.Inserted {
		t.Fatalf("NotifyTaskCompleted(Run B) = (%+v, %v)", n2, err)
	}
	waitForInboxStatusEvent(n2.Event.ID, store.InboxEventStatusPending)

	if _, err := rt.AbortRun(ctx, runBID); err != nil {
		t.Fatalf("AbortRun(Run B): %v", err)
	}
	waitForRunCount(t, rt, sessB.ID, store.RunStatusAborted, 1)
	waitForInboxStatusEvent(n2.Event.ID, store.InboxEventStatusDiscarded)
	gotEv2, err := rt.Store().GetEventByID(ctx, n2.Event.ID)
	if err != nil || gotEv2.Status != store.InboxEventStatusDiscarded {
		t.Fatalf("Run B task_completed status after abort = (%+v, %v), want discarded", gotEv2, err)
	}

	// 4. Normal completion of Run C also discards unconsumed task_completed AND broadcasts SSE discarded.
	relC := setToolBehavior(true, false, "")
	mustSendMsg(t, rt, sessC.ID, "msg-ctrl-c", "run C")
	var runCID string
	select {
	case runCID = <-toolEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Run C tool entry")
	}

	n3, err := rt.NotifyTaskCompleted(ctx, core.TaskCompletionEvent{
		TaskID:    "tsk_unused_sse",
		SessionID: sessC.ID,
		RunID:     runCID,
		Status:    "exited",
	})
	if err != nil || !n3.Inserted {
		t.Fatalf("NotifyTaskCompleted(Run C) = (%+v, %v)", n3, err)
	}
	waitForInboxStatusEvent(n3.Event.ID, store.InboxEventStatusPending)

	close(relC)
	waitForRunCount(t, rt, sessC.ID, store.RunStatusCompleted, 1)
	waitForInboxStatusEvent(n3.Event.ID, store.InboxEventStatusDiscarded)
	gotEv3, err := rt.Store().GetEventByID(ctx, n3.Event.ID)
	if err != nil || gotEv3.Status != store.InboxEventStatusDiscarded {
		t.Fatalf("Run C task_completed status after completion = (%+v, %v), want discarded", gotEv3, err)
	}
}
