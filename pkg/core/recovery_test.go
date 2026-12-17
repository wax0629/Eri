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

func TestRecoveryAcceptedPlusPendingResumesWithBlobAndPolicyHook(t *testing.T) {
	t.Parallel()

	t.Run("reuses ACCEPTED oversized blob without rerun, authorizes pending action, and resumes to completion", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		home := t.TempDir()

		const tailReceipt = "|BLOB-RECEIPT-2C-OK"
		largeOutputA := strings.Repeat("A", core.DefaultInlineActionResultBytes+1024) + tailReceipt

		var (
			sessID string
			runID  string
			actAID string
			actBID string
		)
		{
			seedRT, err := core.New(core.WithHome(home))
			if err != nil {
				t.Fatalf("seed core.New: %v", err)
			}
			sess := mustCreateSession(t, seedRT, store.Session{Title: "CrashAcceptedPending", ActiveModel: "anthropic/claude-sonnet-4-5"})
			sessID = sess.ID

			if _, err := seedRT.Store().AppendMessage(ctx, store.StoredMessage{
				SessionID: sess.ID, Role: model.RoleUser,
				Content: []model.ContentBlock{testkit.TextBlock("write file A and B")},
			}); err != nil {
				t.Fatal(err)
			}
			run, err := seedRT.Store().CreateRun(ctx, store.Run{SessionID: sess.ID, Status: store.RunStatusRunning})
			if err != nil {
				t.Fatal(err)
			}
			runID = run.ID

			toolUses := []model.ContentBlock{
				testkit.ToolUseBlock("call_a", "write_a", `{"path":"a.txt"}`),
				testkit.ToolUseBlock("call_b", "write_b", `{"path":"b.txt"}`),
			}
			_, acts, err := seedRT.Store().CommitAssistantStepActions(ctx, store.CommitStepActionsParams{
				RunID: run.ID, ExpectedEpoch: run.Epoch, StepNo: 1,
				Message: store.StoredMessage{
					Role: model.RoleAssistant, StopReason: model.StopReasonToolUse, Content: toolUses,
				},
				Actions: []store.Action{
					{ActionIndex: 0, ToolUseID: "call_a", ToolName: "write_a", ResolvedTarget: "a.txt", ArgsJSON: json.RawMessage(`{"path":"a.txt"}`), SideEffect: true},
					{ActionIndex: 1, ToolUseID: "call_b", ToolName: "write_b", ResolvedTarget: "b.txt", ArgsJSON: json.RawMessage(`{"path":"b.txt"}`), SideEffect: true},
				},
			})
			if err != nil || len(acts) != 2 {
				t.Fatalf("CommitAssistantStepActions = (len=%d, %v)", len(acts), err)
			}
			actAID, actBID = acts[0].ID, acts[1].ID

			// Persist A's oversized output into <home>/blobs/<actA>.txt and mark A as ACCEPTED; leave B pending.
			blobsDir := filepath.Join(home, "blobs")
			if err := os.MkdirAll(blobsDir, 0o700); err != nil {
				t.Fatal(err)
			}
			blobName := actAID + ".txt"
			if err := os.WriteFile(filepath.Join(blobsDir, blobName), []byte(largeOutputA), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := seedRT.Store().TransitionActionState(ctx, store.TransitionActionParams{
				ActionID: actAID, ExpectedEpoch: run.Epoch, ToState: store.ActionStateRunning,
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := seedRT.Store().TransitionActionState(ctx, store.TransitionActionParams{
				ActionID: actAID, ExpectedEpoch: run.Epoch, ToState: store.ActionStateAccepted,
				ResultSummary: "wrote a.txt", BlobPath: blobName,
			}); err != nil {
				t.Fatal(err)
			}
			if err := seedRT.Close(); err != nil {
				t.Fatal(err)
			}
		}

		var (
			toolACalls  atomic.Int32
			toolBCalls  atomic.Int32
			policyCalls atomic.Int32
		)
		toolA := &testTool{
			name: "write_a", sideEffect: core.SideEffectMutating,
			execFn: func(context.Context, core.Call) (core.Result, error) {
				toolACalls.Add(1)
				return core.Result{Output: "MUST NOT RERUN A"}, nil
			},
		}
		toolB := &testTool{
			name: "write_b", sideEffect: core.SideEffectMutating,
			execFn: func(context.Context, core.Call) (core.Result, error) {
				toolBCalls.Add(1)
				return core.Result{Output: "wrote b.txt after recovery"}, nil
			},
		}
		policyHook := core.PolicyHookFunc(func(_ context.Context, req core.PolicyRequest) (core.PolicyDecision, error) {
			policyCalls.Add(1)
			if req.Call.ToolName != "write_b" {
				return core.DenyDecision("unexpected tool in recovery policy hook"), nil
			}
			return core.AllowDecision(), nil
		})
		prov := model.NewReplayProvider([]model.ReplayTurn{
			turnEvents(model.StopReasonStop, nil, testkit.TextBlock("both files recovered and finished")),
		})
		spec := testkit.Spec("anthropic", model.WireAPIAnthropicMessages, "claude-sonnet-4-5")

		rt := newTestRuntime(t,
			core.WithHome(home),
			core.WithDefaultModel("anthropic/claude-sonnet-4-5"),
			core.WithModelSpec("anthropic/claude-sonnet-4-5", spec),
			core.WithProvider("anthropic", prov),
			core.WithTools(toolA, toolB),
			core.WithPolicyHooks(policyHook),
			core.WithWorkerCount(1),
			core.WithPollInterval(10*time.Millisecond),
		)
		mustStartScheduler(t, rt)

		runs := waitForRunCount(t, rt, sessID, store.RunStatusCompleted, 1)
		if len(runs) != 1 || runs[0].ID != runID || runs[0].CurrentStep != 2 {
			t.Fatalf("resumed runs = %+v, want single completed run %s at step 2", runs, runID)
		}
		if got := toolACalls.Load(); got != 0 {
			t.Fatalf("ACCEPTED toolA re-executed %d times, want 0", got)
		}
		if got := toolBCalls.Load(); got != 1 {
			t.Fatalf("pending toolB executed %d times, want 1", got)
		}
		if got := policyCalls.Load(); got != 1 {
			t.Fatalf("PolicyHook invoked %d times, want 1 (for pending write_b)", got)
		}

		gotB, err := rt.Store().GetAction(ctx, actBID)
		if err != nil || gotB.State != store.ActionStateAccepted || gotB.ResultContent != "wrote b.txt after recovery" {
			t.Fatalf("recovered action B = (%+v, %v), want ACCEPTED", gotB, err)
		}

		// Verify LLM received step 1's full recovered tool_result (including oversized blob tail of A and output of B).
		calls := prov.Calls()
		if len(calls) != 1 {
			t.Fatalf("provider calls = %d, want 1", len(calls))
		}
		var sawFullA, sawB bool
		for _, m := range calls[0].Request.Messages {
			if m.Role != model.RoleToolResult {
				continue
			}
			for _, blk := range m.Content {
				if blk.ToolUseID == "call_a" && blk.ToolOutput == largeOutputA && !blk.IsError {
					sawFullA = true
				}
				if blk.ToolUseID == "call_b" && blk.ToolOutput == "wrote b.txt after recovery" && !blk.IsError {
					sawB = true
				}
			}
		}
		if !sawFullA || !sawB {
			t.Fatalf("resumed LLM call missing recovered tool results: sawFullA=%v sawB=%v", sawFullA, sawB)
		}
	})

	t.Run("marks pending action BLOCKED when PolicyHook denies after restart and still resumes Run", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		home := t.TempDir()

		var sessID, runID, actBID string
		{
			seedRT, err := core.New(core.WithHome(home))
			if err != nil {
				t.Fatal(err)
			}
			sess := mustCreateSession(t, seedRT, store.Session{Title: "PendingPolicyDeny", ActiveModel: "anthropic/claude-sonnet-4-5"})
			sessID = sess.ID
			run, err := seedRT.Store().CreateRun(ctx, store.Run{SessionID: sess.ID, Status: store.RunStatusRunning})
			if err != nil {
				t.Fatal(err)
			}
			runID = run.ID
			toolUses := []model.ContentBlock{
				testkit.ToolUseBlock("call_a", "write_a", `{"path":"a.txt"}`),
				testkit.ToolUseBlock("call_b", "write_b", `{"path":"b.txt"}`),
			}
			_, acts, err := seedRT.Store().CommitAssistantStepActions(ctx, store.CommitStepActionsParams{
				RunID: run.ID, ExpectedEpoch: run.Epoch, StepNo: 1,
				Message: store.StoredMessage{
					Role: model.RoleAssistant, StopReason: model.StopReasonToolUse, Content: toolUses,
				},
				Actions: []store.Action{
					{ActionIndex: 0, ToolUseID: "call_a", ToolName: "write_a", ArgsJSON: json.RawMessage(`{"path":"a.txt"}`), SideEffect: true},
					{ActionIndex: 1, ToolUseID: "call_b", ToolName: "write_b", ArgsJSON: json.RawMessage(`{"path":"b.txt"}`), SideEffect: true},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			actBID = acts[1].ID
			if _, err := seedRT.Store().TransitionActionState(ctx, store.TransitionActionParams{
				ActionID: acts[0].ID, ExpectedEpoch: run.Epoch, ToState: store.ActionStateRunning,
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := seedRT.Store().TransitionActionState(ctx, store.TransitionActionParams{
				ActionID: acts[0].ID, ExpectedEpoch: run.Epoch, ToState: store.ActionStateAccepted,
				ResultContent: "a-done", ResultSummary: "a-done",
			}); err != nil {
				t.Fatal(err)
			}
			if err := seedRT.Close(); err != nil {
				t.Fatal(err)
			}
		}

		var toolBCalls atomic.Int32
		toolA := &testTool{name: "write_a", sideEffect: core.SideEffectMutating}
		toolB := &testTool{
			name: "write_b", sideEffect: core.SideEffectMutating,
			execFn: func(context.Context, core.Call) (core.Result, error) {
				toolBCalls.Add(1)
				return core.Result{Output: "should be denied"}, nil
			},
		}
		denyB := core.PolicyHookFunc(func(_ context.Context, req core.PolicyRequest) (core.PolicyDecision, error) {
			if req.Call.ToolName == "write_b" {
				return core.DenyDecision("write_b revoked after restart"), nil
			}
			return core.AllowDecision(), nil
		})
		prov := model.NewReplayProvider([]model.ReplayTurn{
			turnEvents(model.StopReasonStop, nil, testkit.TextBlock("handled policy denial")),
		})
		spec := testkit.Spec("anthropic", model.WireAPIAnthropicMessages, "claude-sonnet-4-5")

		rt := newTestRuntime(t,
			core.WithHome(home),
			core.WithDefaultModel("anthropic/claude-sonnet-4-5"),
			core.WithModelSpec("anthropic/claude-sonnet-4-5", spec),
			core.WithProvider("anthropic", prov),
			core.WithTools(toolA, toolB),
			core.WithPolicyHooks(denyB),
			core.WithWorkerCount(1),
		)
		mustStartScheduler(t, rt)

		runs := waitForRunCount(t, rt, sessID, store.RunStatusCompleted, 1)
		if len(runs) != 1 || runs[0].ID != runID {
			t.Fatalf("runs = %+v, want resumed run %s completed", runs, runID)
		}
		if got := toolBCalls.Load(); got != 0 {
			t.Fatalf("denied pending toolB executed %d times, want 0", got)
		}
		gotB, err := rt.Store().GetAction(ctx, actBID)
		if err != nil || gotB.State != store.ActionStateBlocked || !strings.Contains(gotB.ErrorMessage, "write_b revoked after restart") {
			t.Fatalf("denied pending action B = (%+v, %v), want BLOCKED with policy reason", gotB, err)
		}
		if len(prov.Calls()) != 1 {
			t.Fatalf("provider calls = %d, want 1", len(prov.Calls()))
		}
	})
}

func TestRecoveryReadOnlyRunningRetriesAndResumesConcurrently(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	home := t.TempDir()

	var sessID, runID string
	var actIDs [2]string
	{
		seedRT, err := core.New(core.WithHome(home))
		if err != nil {
			t.Fatal(err)
		}
		sess := mustCreateSession(t, seedRT, store.Session{Title: "ReadOnlyRetry", ActiveModel: "anthropic/claude-sonnet-4-5"})
		sessID = sess.ID
		run, err := seedRT.Store().CreateRun(ctx, store.Run{SessionID: sess.ID, Status: store.RunStatusRunning})
		if err != nil {
			t.Fatal(err)
		}
		runID = run.ID
		toolUses := []model.ContentBlock{
			testkit.ToolUseBlock("call_r1", "read_item", `{"id":"1"}`),
			testkit.ToolUseBlock("call_r2", "read_item", `{"id":"2"}`),
		}
		_, acts, err := seedRT.Store().CommitAssistantStepActions(ctx, store.CommitStepActionsParams{
			RunID: run.ID, ExpectedEpoch: run.Epoch, StepNo: 1,
			Message: store.StoredMessage{
				Role: model.RoleAssistant, StopReason: model.StopReasonToolUse, Content: toolUses,
			},
			Actions: []store.Action{
				{ActionIndex: 0, ToolUseID: "call_r1", ToolName: "read_item", ResolvedTarget: "1", ArgsJSON: json.RawMessage(`{"id":"1"}`), SideEffect: false},
				{ActionIndex: 1, ToolUseID: "call_r2", ToolName: "read_item", ResolvedTarget: "2", ArgsJSON: json.RawMessage(`{"id":"2"}`), SideEffect: false},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		for i := range 2 {
			actIDs[i] = acts[i].ID
			if _, err := seedRT.Store().TransitionActionState(ctx, store.TransitionActionParams{
				ActionID: acts[i].ID, ExpectedEpoch: run.Epoch, ToState: store.ActionStateRunning,
			}); err != nil {
				t.Fatal(err)
			}
		}
		if err := seedRT.Close(); err != nil {
			t.Fatal(err)
		}
	}

	// Barrier proves both interrupted read-only actions are retried concurrently.
	var (
		entered   atomic.Int32
		bothReady = make(chan struct{})
		closeOnce sync.Once
	)
	readTool := &testTool{
		name: "read_item", sideEffect: core.SideEffectReadOnly,
		execFn: func(ctx context.Context, call core.Call) (core.Result, error) {
			if entered.Add(1) == 2 {
				closeOnce.Do(func() { close(bothReady) })
			}
			select {
			case <-bothReady:
			case <-ctx.Done():
				return core.Result{}, ctx.Err()
			case <-time.After(3 * time.Second):
				return core.Result{}, errors.New("timed out waiting for concurrent read-only retry")
			}
			return core.Result{Output: "retry-ok:" + string(call.Input)}, nil
		},
	}

	prov := model.NewReplayProvider([]model.ReplayTurn{
		turnEvents(model.StopReasonStop, nil, testkit.TextBlock("read-only retries converged")),
	})
	spec := testkit.Spec("anthropic", model.WireAPIAnthropicMessages, "claude-sonnet-4-5")

	rt := newTestRuntime(t,
		core.WithHome(home),
		core.WithDefaultModel("anthropic/claude-sonnet-4-5"),
		core.WithModelSpec("anthropic/claude-sonnet-4-5", spec),
		core.WithProvider("anthropic", prov),
		core.WithTools(readTool),
		core.WithWorkerCount(1),
	)
	mustStartScheduler(t, rt)

	runs := waitForRunCount(t, rt, sessID, store.RunStatusCompleted, 1)
	if len(runs) != 1 || runs[0].ID != runID || runs[0].CurrentStep != 2 {
		t.Fatalf("runs = %+v, want resumed run %s completed at step 2", runs, runID)
	}
	if got := entered.Load(); got != 2 {
		t.Fatalf("read_item retry calls = %d, want 2", got)
	}
	for i, id := range actIDs {
		act, err := rt.Store().GetAction(ctx, id)
		if err != nil || act.State != store.ActionStateAccepted || !strings.HasPrefix(act.ResultContent, "retry-ok:") {
			t.Fatalf("act[%d] = (%+v, %v), want ACCEPTED with retry-ok output", i, act, err)
		}
	}
	if len(prov.Calls()) != 1 {
		t.Fatalf("provider calls = %d, want 1", len(prov.Calls()))
	}
}

func TestRecoveryInvariant2SideEffectRunningMarksUnknownZeroReruns(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	home := t.TempDir()

	var (
		sessMixedID, runMixedID     string
		mixedActIDs                 [4]string
		sessAlreadyID, runAlreadyID string
		alreadyUnknownActID         string
	)
	{
		seedRT, err := core.New(core.WithHome(home))
		if err != nil {
			t.Fatal(err)
		}

		// Case 1: Mixed step with ACCEPTED (0) + side_effect running (1) + pending (2) + read_only running (3).
		sess1 := mustCreateSession(t, seedRT, store.Session{Title: "Invariant2Mixed", ActiveModel: "anthropic/claude-sonnet-4-5"})
		sessMixedID = sess1.ID
		run1, err := seedRT.Store().CreateRun(ctx, store.Run{SessionID: sess1.ID, Status: store.RunStatusRunning})
		if err != nil {
			t.Fatal(err)
		}
		runMixedID = run1.ID
		toolUses1 := []model.ContentBlock{
			testkit.ToolUseBlock("c_acc", "write_tool", `{"n":1}`),
			testkit.ToolUseBlock("c_se_run", "write_tool", `{"n":2}`),
			testkit.ToolUseBlock("c_pend", "write_tool", `{"n":3}`),
			testkit.ToolUseBlock("c_ro_run", "read_tool", `{"n":4}`),
		}
		_, acts1, err := seedRT.Store().CommitAssistantStepActions(ctx, store.CommitStepActionsParams{
			RunID: run1.ID, ExpectedEpoch: run1.Epoch, StepNo: 1,
			Message: store.StoredMessage{
				Role: model.RoleAssistant, StopReason: model.StopReasonToolUse, Content: toolUses1,
			},
			Actions: []store.Action{
				{ActionIndex: 0, ToolUseID: "c_acc", ToolName: "write_tool", ArgsJSON: json.RawMessage(`{"n":1}`), SideEffect: true},
				{ActionIndex: 1, ToolUseID: "c_se_run", ToolName: "write_tool", ArgsJSON: json.RawMessage(`{"n":2}`), SideEffect: true},
				{ActionIndex: 2, ToolUseID: "c_pend", ToolName: "write_tool", ArgsJSON: json.RawMessage(`{"n":3}`), SideEffect: true},
				{ActionIndex: 3, ToolUseID: "c_ro_run", ToolName: "read_tool", ArgsJSON: json.RawMessage(`{"n":4}`), SideEffect: false},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		for i := range 4 {
			mixedActIDs[i] = acts1[i].ID
		}
		// act[0] -> ACCEPTED, act[1] -> running (side_effect), act[2] stays pending, act[3] -> running (read_only).
		for _, idx := range []int{0, 1, 3} {
			if _, err := seedRT.Store().TransitionActionState(ctx, store.TransitionActionParams{
				ActionID: acts1[idx].ID, ExpectedEpoch: run1.Epoch, ToState: store.ActionStateRunning,
			}); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := seedRT.Store().TransitionActionState(ctx, store.TransitionActionParams{
			ActionID: acts1[0].ID, ExpectedEpoch: run1.Epoch, ToState: store.ActionStateAccepted,
			ResultContent: "preserved-write-1", ResultSummary: "preserved-write-1",
		}); err != nil {
			t.Fatal(err)
		}

		// Case 2: Orphan running Run that already contains an UNKNOWN action alongside a pending action.
		sess2 := mustCreateSession(t, seedRT, store.Session{Title: "Invariant2AlreadyUnknown", ActiveModel: "anthropic/claude-sonnet-4-5"})
		sessAlreadyID = sess2.ID
		run2, err := seedRT.Store().CreateRun(ctx, store.Run{SessionID: sess2.ID, Status: store.RunStatusRunning})
		if err != nil {
			t.Fatal(err)
		}
		runAlreadyID = run2.ID
		toolUses2 := []model.ContentBlock{
			testkit.ToolUseBlock("c_unk", "write_tool", `{"n":9}`),
			testkit.ToolUseBlock("c_pend2", "read_tool", `{"n":10}`),
		}
		_, acts2, err := seedRT.Store().CommitAssistantStepActions(ctx, store.CommitStepActionsParams{
			RunID: run2.ID, ExpectedEpoch: run2.Epoch, StepNo: 1,
			Message: store.StoredMessage{
				Role: model.RoleAssistant, StopReason: model.StopReasonToolUse, Content: toolUses2,
			},
			Actions: []store.Action{
				{ActionIndex: 0, ToolUseID: "c_unk", ToolName: "write_tool", ArgsJSON: json.RawMessage(`{"n":9}`), SideEffect: true},
				{ActionIndex: 1, ToolUseID: "c_pend2", ToolName: "read_tool", ArgsJSON: json.RawMessage(`{"n":10}`), SideEffect: false},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		alreadyUnknownActID = acts2[0].ID
		if _, err := seedRT.Store().TransitionActionState(ctx, store.TransitionActionParams{
			ActionID: acts2[0].ID, ExpectedEpoch: run2.Epoch, ToState: store.ActionStateRunning,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := seedRT.Store().TransitionActionState(ctx, store.TransitionActionParams{
			ActionID: acts2[0].ID, ExpectedEpoch: run2.Epoch, ToState: store.ActionStateUnknown,
			ErrorMessage: "prior unknown", ResultContent: "prior unknown", ResultIsError: true,
		}); err != nil {
			t.Fatal(err)
		}

		if err := seedRT.Close(); err != nil {
			t.Fatal(err)
		}
	}

	var writeCalls, readCalls atomic.Int32
	writeTool := &testTool{
		name: "write_tool", sideEffect: core.SideEffectMutating,
		execFn: func(context.Context, core.Call) (core.Result, error) {
			writeCalls.Add(1)
			return core.Result{Output: "MUST NOT EXECUTE"}, nil
		},
	}
	readTool := &testTool{
		name: "read_tool", sideEffect: core.SideEffectReadOnly,
		execFn: func(context.Context, core.Call) (core.Result, error) {
			readCalls.Add(1)
			return core.Result{Output: "MUST NOT EXECUTE"}, nil
		},
	}
	prov := model.NewReplayProvider([]model.ReplayTurn{
		turnEvents(model.StopReasonStop, nil, testkit.TextBlock("must never be called")),
	})
	spec := testkit.Spec("anthropic", model.WireAPIAnthropicMessages, "claude-sonnet-4-5")

	rt := newTestRuntime(t,
		core.WithHome(home),
		core.WithDefaultModel("anthropic/claude-sonnet-4-5"),
		core.WithModelSpec("anthropic/claude-sonnet-4-5", spec),
		core.WithProvider("anthropic", prov),
		core.WithTools(writeTool, readTool),
		core.WithWorkerCount(1),
	)
	mustStartScheduler(t, rt)

	// Both runs must synchronously terminate as failed with zero tool executions and zero LLM calls.
	gotRun1, err := rt.Store().GetRun(ctx, runMixedID)
	if err != nil || gotRun1.Status != store.RunStatusFailed {
		t.Fatalf("runMixed = (%+v, %v), want failed", gotRun1, err)
	}
	gotRun2, err := rt.Store().GetRun(ctx, runAlreadyID)
	if err != nil || gotRun2.Status != store.RunStatusFailed {
		t.Fatalf("runAlready = (%+v, %v), want failed", gotRun2, err)
	}
	if writeCalls.Load() != 0 || readCalls.Load() != 0 {
		t.Fatalf("Invariant #2 violated: writeCalls=%d readCalls=%d, want (0, 0)", writeCalls.Load(), readCalls.Load())
	}
	if len(prov.Calls()) != 0 {
		t.Fatalf("LLM invoked %d times on UNKNOWN-halted runs, want 0", len(prov.Calls()))
	}

	wantStates := []store.ActionState{
		store.ActionStateAccepted,
		store.ActionStateUnknown,
		store.ActionStateBlocked,
		store.ActionStateBlocked,
	}
	for i, want := range wantStates {
		act, err := rt.Store().GetAction(ctx, mixedActIDs[i])
		if err != nil || act.State != want {
			t.Fatalf("mixedAct[%d] = (%+v, %v), want %s", i, act, err, want)
		}
	}
	// Verify paired RoleToolResult preserved ACCEPTED output for c_acc and marked the rest error.
	msgs1, err := rt.Store().ListMessages(ctx, sessMixedID)
	if err != nil {
		t.Fatal(err)
	}
	var foundToolRes bool
	for _, m := range msgs1 {
		if m.RunID == runMixedID && m.Role == model.RoleToolResult && len(m.Content) == 4 {
			if m.Content[0].ToolUseID == "c_acc" && m.Content[0].ToolOutput == "preserved-write-1" && !m.Content[0].IsError &&
				m.Content[1].ToolUseID == "c_se_run" && m.Content[1].IsError &&
				m.Content[2].ToolUseID == "c_pend" && m.Content[2].IsError &&
				m.Content[3].ToolUseID == "c_ro_run" && m.Content[3].IsError {
				foundToolRes = true
			}
		}
	}
	if !foundToolRes {
		t.Fatalf("missing expected paired RoleToolResult for mixed UNKNOWN run: %+v", msgs1)
	}

	gotUnk, err := rt.Store().GetAction(ctx, alreadyUnknownActID)
	if err != nil || gotUnk.State != store.ActionStateUnknown {
		t.Fatalf("alreadyUnknown action = (%+v, %v), want UNKNOWN", gotUnk, err)
	}
	_ = sessAlreadyID
}

func TestRecoveryAbortedRunNeverResumes(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	home := t.TempDir()
	spec := testkit.Spec("anthropic", model.WireAPIAnthropicMessages, "claude-sonnet-4-5")

	// Phase 1: Start a Run, block inside a read-only tool, user explicitly calls AbortRun -> status=aborted.
	toolEntered := make(chan struct{})
	var phase1Calls atomic.Int32
	slowRead1 := &testTool{
		name: "slow_read", sideEffect: core.SideEffectReadOnly,
		execFn: func(ctx context.Context, _ core.Call) (core.Result, error) {
			phase1Calls.Add(1)
			close(toolEntered)
			<-ctx.Done()
			return core.Result{}, ctx.Err()
		},
	}
	prov1 := model.NewReplayProvider([]model.ReplayTurn{
		turnEvents(model.StopReasonToolUse, nil, testkit.ToolUseBlock("call_slow", "slow_read", `{}`)),
	})

	var sessID, abortedRunID string
	{
		rt1, err := core.New(
			core.WithHome(home),
			core.WithDefaultModel("anthropic/claude-sonnet-4-5"),
			core.WithModelSpec("anthropic/claude-sonnet-4-5", spec),
			core.WithProvider("anthropic", prov1),
			core.WithTools(slowRead1),
			core.WithWorkerCount(1),
		)
		if err != nil {
			t.Fatal(err)
		}
		sess := mustCreateSession(t, rt1, store.Session{Title: "UserAborted", ActiveModel: "anthropic/claude-sonnet-4-5"})
		sessID = sess.ID
		mustStartScheduler(t, rt1)
		mustSendMsg(t, rt1, sessID, "abort-msg-1", "run slow read")
		waitForChan(t, toolEntered, "slow_read entered")

		runsRunning := waitForRunCount(t, rt1, sessID, store.RunStatusRunning, 1)
		abortedRunID = runsRunning[0].ID
		ok, err := rt1.AbortRun(ctx, abortedRunID)
		if err != nil || !ok {
			t.Fatalf("AbortRun(%s) = (%v, %v), want (true, nil)", abortedRunID, ok, err)
		}
		abortedRuns := waitForRunCount(t, rt1, sessID, store.RunStatusAborted, 1)
		if len(abortedRuns) != 1 || abortedRuns[0].ID != abortedRunID {
			t.Fatalf("abortedRuns = %+v", abortedRuns)
		}
		if err := rt1.Close(); err != nil {
			t.Fatal(err)
		}
	}

	// Phase 2: Restart on the same home. The aborted Run must NEVER be resumed or re-execute tools.
	var phase2Calls atomic.Int32
	slowRead2 := &testTool{
		name: "slow_read", sideEffect: core.SideEffectReadOnly,
		execFn: func(context.Context, core.Call) (core.Result, error) {
			phase2Calls.Add(1)
			return core.Result{Output: "MUST NOT RUN"}, nil
		},
	}
	prov2 := model.NewReplayProvider([]model.ReplayTurn{
		turnEvents(model.StopReasonStop, nil, testkit.TextBlock("MUST NOT RUN")),
	})
	rt2 := newTestRuntime(t,
		core.WithHome(home),
		core.WithDefaultModel("anthropic/claude-sonnet-4-5"),
		core.WithModelSpec("anthropic/claude-sonnet-4-5", spec),
		core.WithProvider("anthropic", prov2),
		core.WithTools(slowRead2),
		core.WithWorkerCount(1),
		core.WithPollInterval(10*time.Millisecond),
	)
	mustStartScheduler(t, rt2)
	time.Sleep(60 * time.Millisecond)

	gotRun, err := rt2.Store().GetRun(ctx, abortedRunID)
	if err != nil || gotRun.Status != store.RunStatusAborted {
		t.Fatalf("aborted run after restart = (%+v, %v), want aborted", gotRun, err)
	}
	if phase2Calls.Load() != 0 {
		t.Fatalf("aborted run re-executed tool %d times after restart, want 0", phase2Calls.Load())
	}
	if len(prov2.Calls()) != 0 {
		t.Fatalf("aborted run invoked provider %d times after restart, want 0", len(prov2.Calls()))
	}
}

func TestRuntimeResolveUnknownActionPathsErrorsEventsAndConcurrency(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	rt := newTestRuntime(t)
	sess := mustCreateSession(t, rt, store.Session{Title: "ResolveUnknown"})
	run, err := rt.Store().CreateRun(ctx, store.Run{SessionID: sess.ID, Status: store.RunStatusRunning})
	if err != nil {
		t.Fatal(err)
	}

	toolUses := []model.ContentBlock{
		testkit.ToolUseBlock("u1", "write_file", `{"path":"1.txt"}`),
		testkit.ToolUseBlock("u2", "write_file", `{"path":"2.txt"}`),
		testkit.ToolUseBlock("u3", "write_file", `{"path":"3.txt"}`),
	}
	_, acts, err := rt.Store().CommitAssistantStepActions(ctx, store.CommitStepActionsParams{
		RunID: run.ID, ExpectedEpoch: run.Epoch, StepNo: 1,
		Message: store.StoredMessage{
			Role: model.RoleAssistant, StopReason: model.StopReasonToolUse, Content: toolUses,
		},
		Actions: []store.Action{
			{ActionIndex: 0, ToolUseID: "u1", ToolName: "write_file", ResolvedTarget: "1.txt", ArgsJSON: json.RawMessage(`{"path":"1.txt"}`), SideEffect: true},
			{ActionIndex: 1, ToolUseID: "u2", ToolName: "write_file", ResolvedTarget: "2.txt", ArgsJSON: json.RawMessage(`{"path":"2.txt"}`), SideEffect: true},
			{ActionIndex: 2, ToolUseID: "u3", ToolName: "write_file", ResolvedTarget: "3.txt", ArgsJSON: json.RawMessage(`{"path":"3.txt"}`), SideEffect: true},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		if _, err := rt.Store().TransitionActionState(ctx, store.TransitionActionParams{
			ActionID: acts[i].ID, ExpectedEpoch: run.Epoch, ToState: store.ActionStateRunning,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := rt.Store().TransitionActionState(ctx, store.TransitionActionParams{
			ActionID: acts[i].ID, ExpectedEpoch: run.Epoch, ToState: store.ActionStateUnknown,
			ErrorMessage: "crashed", ResultContent: "crashed", ResultIsError: true,
		}); err != nil {
			t.Fatal(err)
		}
	}
	// Leave acts[2] pending -> verify non-UNKNOWN rejection.
	if _, err := rt.ResolveUnknownAction(ctx, core.ResolveUnknownActionParams{
		ActionID: acts[2].ID, Decision: core.UnknownActionDecisionAccepted,
	}); !errors.Is(err, store.ErrInvalidTransition) {
		t.Fatalf("ResolveUnknownAction(pending) = %v, want ErrInvalidTransition", err)
	}

	sub, err := rt.Events().Subscribe(ctx, core.SubscribeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sub.Close() }()

	// Accept acts[0] with note -> ACCEPTED + EventActionUpdated.
	acc, err := rt.ResolveUnknownAction(ctx, core.ResolveUnknownActionParams{
		ActionID: acts[0].ID,
		Decision: core.UnknownActionDecisionAccepted,
		Note:     "verified 1.txt intact",
	})
	if err != nil {
		t.Fatalf("ResolveUnknownAction(accepted): %v", err)
	}
	if acc.State != store.ActionStateAccepted || acc.ResultSummary != "verified 1.txt intact" ||
		acc.ResultMetadata["resolution_decision"] != "accepted" || acc.ResultMetadata["resolution_note"] != "verified 1.txt intact" {
		t.Fatalf("accepted action = %+v", acc)
	}
	ev1 := waitEventOfType(t, sub, core.EventActionUpdated)
	var data1 core.ActionEventData
	if err := json.Unmarshal(ev1.Data, &data1); err != nil {
		t.Fatalf("unmarshal EventActionUpdated(1): %v", err)
	}
	if ev1.SessionID != sess.ID || ev1.RunID != run.ID || ev1.StepNo != 1 ||
		data1.ActionID != acts[0].ID || data1.State != store.ActionStateAccepted || data1.ResultSummary != "verified 1.txt intact" {
		t.Fatalf("EventActionUpdated(1) = (%+v, data=%+v)", ev1, data1)
	}

	// Discard acts[1] with note -> BLOCKED + EventActionUpdated.
	disc, err := rt.ResolveUnknownAction(ctx, core.ResolveUnknownActionParams{
		ActionID: acts[1].ID,
		Decision: core.UnknownActionDecisionDiscarded,
		Note:     "discarded partial write",
	})
	if err != nil {
		t.Fatalf("ResolveUnknownAction(discarded): %v", err)
	}
	if disc.State != store.ActionStateBlocked || disc.ErrorMessage != "discarded partial write" ||
		disc.ResultMetadata["resolution_decision"] != "discarded" || disc.ResultMetadata["resolution_note"] != "discarded partial write" {
		t.Fatalf("discarded action = %+v", disc)
	}
	ev2 := waitEventOfType(t, sub, core.EventActionUpdated)
	var data2 core.ActionEventData
	if err := json.Unmarshal(ev2.Data, &data2); err != nil {
		t.Fatalf("unmarshal EventActionUpdated(2): %v", err)
	}
	if data2.ActionID != acts[1].ID || data2.State != store.ActionStateBlocked || data2.ErrorMessage != "discarded partial write" {
		t.Fatalf("EventActionUpdated(2) = (%+v, data=%+v)", ev2, data2)
	}

	// Re-resolving already terminal action fails with ErrInvalidTransition.
	if _, err := rt.ResolveUnknownAction(ctx, core.ResolveUnknownActionParams{
		ActionID: acts[0].ID, Decision: core.UnknownActionDecisionDiscarded,
	}); !errors.Is(err, store.ErrInvalidTransition) {
		t.Fatalf("second ResolveUnknownAction = %v, want ErrInvalidTransition", err)
	}

	// Closed runtime rejects ResolveUnknownAction with ErrRuntimeClosed.
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.ResolveUnknownAction(ctx, core.ResolveUnknownActionParams{
		ActionID: acts[0].ID, Decision: core.UnknownActionDecisionAccepted,
	}); !errors.Is(err, core.ErrRuntimeClosed) {
		t.Fatalf("ResolveUnknownAction after Close = %v, want ErrRuntimeClosed", err)
	}
}

func TestRecoveryConcurrentAbortShutdownAndSteerOnResumingRun(t *testing.T) {
	t.Parallel()

	spec := testkit.Spec("anthropic", model.WireAPIAnthropicMessages, "claude-sonnet-4-5")

	t.Run("AbortRun cancels a resuming read-only recovery cleanly", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		home := t.TempDir()

		var sessID, runID string
		{
			seedRT, err := core.New(core.WithHome(home))
			if err != nil {
				t.Fatal(err)
			}
			sess := mustCreateSession(t, seedRT, store.Session{Title: "AbortResuming", ActiveModel: "anthropic/claude-sonnet-4-5"})
			sessID = sess.ID
			run, err := seedRT.Store().CreateRun(ctx, store.Run{SessionID: sess.ID, Status: store.RunStatusRunning})
			if err != nil {
				t.Fatal(err)
			}
			runID = run.ID
			_, acts, err := seedRT.Store().CommitAssistantStepActions(ctx, store.CommitStepActionsParams{
				RunID: run.ID, ExpectedEpoch: run.Epoch, StepNo: 1,
				Message: store.StoredMessage{
					Role: model.RoleAssistant, StopReason: model.StopReasonToolUse,
					Content: []model.ContentBlock{testkit.ToolUseBlock("c_ro", "block_read", `{}`)},
				},
				Actions: []store.Action{
					{ActionIndex: 0, ToolUseID: "c_ro", ToolName: "block_read", ArgsJSON: json.RawMessage(`{}`), SideEffect: false},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := seedRT.Store().TransitionActionState(ctx, store.TransitionActionParams{
				ActionID: acts[0].ID, ExpectedEpoch: run.Epoch, ToState: store.ActionStateRunning,
			}); err != nil {
				t.Fatal(err)
			}
			if err := seedRT.Close(); err != nil {
				t.Fatal(err)
			}
		}

		entered := make(chan struct{})
		blockRead := &testTool{
			name: "block_read", sideEffect: core.SideEffectReadOnly,
			execFn: func(ctx context.Context, _ core.Call) (core.Result, error) {
				close(entered)
				<-ctx.Done()
				return core.Result{}, ctx.Err()
			},
		}
		rt := newTestRuntime(t,
			core.WithHome(home),
			core.WithDefaultModel("anthropic/claude-sonnet-4-5"),
			core.WithModelSpec("anthropic/claude-sonnet-4-5", spec),
			core.WithProvider("anthropic", model.NewReplayProvider(nil)),
			core.WithTools(blockRead),
			core.WithWorkerCount(1),
		)
		mustStartScheduler(t, rt)
		waitForChan(t, entered, "resuming block_read entered")

		ok, err := rt.AbortRun(ctx, runID)
		if err != nil || !ok {
			t.Fatalf("AbortRun(%s) = (%v, %v), want (true, nil)", runID, ok, err)
		}
		aborted := waitForRunCount(t, rt, sessID, store.RunStatusAborted, 1)
		if len(aborted) != 1 || aborted[0].ID != runID {
			t.Fatalf("aborted runs = %+v, want %s", aborted, runID)
		}
	})

	t.Run("Shutdown while recovered Run waits on WithSchedulerReady aborts cleanly without tool execution", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		home := t.TempDir()

		var runID string
		{
			seedRT, err := core.New(core.WithHome(home))
			if err != nil {
				t.Fatal(err)
			}
			sess := mustCreateSession(t, seedRT, store.Session{Title: "ShutdownBeforeReady", ActiveModel: "anthropic/claude-sonnet-4-5"})
			run, err := seedRT.Store().CreateRun(ctx, store.Run{SessionID: sess.ID, Status: store.RunStatusRunning})
			if err != nil {
				t.Fatal(err)
			}
			runID = run.ID
			_, _, err = seedRT.Store().CommitAssistantStepActions(ctx, store.CommitStepActionsParams{
				RunID: run.ID, ExpectedEpoch: run.Epoch, StepNo: 1,
				Message: store.StoredMessage{
					Role: model.RoleAssistant, StopReason: model.StopReasonToolUse,
					Content: []model.ContentBlock{testkit.ToolUseBlock("c_pend", "ro_tool", `{}`)},
				},
				Actions: []store.Action{
					{ActionIndex: 0, ToolUseID: "c_pend", ToolName: "ro_tool", ArgsJSON: json.RawMessage(`{}`), SideEffect: false},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := seedRT.Close(); err != nil {
				t.Fatal(err)
			}
		}

		ready := make(chan struct{})
		var toolCalls atomic.Int32
		roTool := &testTool{
			name: "ro_tool", sideEffect: core.SideEffectReadOnly,
			execFn: func(context.Context, core.Call) (core.Result, error) {
				toolCalls.Add(1)
				return core.Result{Output: "should not run"}, nil
			},
		}
		rt, err := core.New(
			core.WithHome(home),
			core.WithDefaultModel("anthropic/claude-sonnet-4-5"),
			core.WithModelSpec("anthropic/claude-sonnet-4-5", spec),
			core.WithProvider("anthropic", model.NewReplayProvider(nil)),
			core.WithTools(roTool),
			core.WithSchedulerReady(ready),
			core.WithWorkerCount(1),
		)
		if err != nil {
			t.Fatal(err)
		}
		if err := rt.Start(ctx); err != nil {
			t.Fatalf("rt.Start: %v", err)
		}
		if err := rt.Shutdown(ctx); err != nil {
			t.Fatalf("rt.Shutdown: %v", err)
		}
		if toolCalls.Load() != 0 {
			t.Fatalf("toolCalls = %d, want 0", toolCalls.Load())
		}

		// Verify run persisted as aborted.
		checkST, err := store.Open(filepath.Join(home, "state.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = checkST.Close() }()
		gotRun, err := checkST.GetRun(ctx, runID)
		if err != nil || gotRun.Status != store.RunStatusAborted {
			t.Fatalf("run after shutdown before ready = (%+v, %v), want aborted", gotRun, err)
		}
	})

	t.Run("Steer merges into a resuming recovered Run", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		home := t.TempDir()

		var sessID, runID string
		{
			seedRT, err := core.New(core.WithHome(home))
			if err != nil {
				t.Fatal(err)
			}
			sess := mustCreateSession(t, seedRT, store.Session{Title: "SteerResuming", ActiveModel: "anthropic/claude-sonnet-4-5"})
			sessID = sess.ID
			run, err := seedRT.Store().CreateRun(ctx, store.Run{SessionID: sess.ID, Status: store.RunStatusRunning})
			if err != nil {
				t.Fatal(err)
			}
			runID = run.ID
			_, _, err = seedRT.Store().CommitAssistantStepActions(ctx, store.CommitStepActionsParams{
				RunID: run.ID, ExpectedEpoch: run.Epoch, StepNo: 1,
				Message: store.StoredMessage{
					Role: model.RoleAssistant, StopReason: model.StopReasonToolUse,
					Content: []model.ContentBlock{testkit.ToolUseBlock("c_wait", "wait_tool", `{}`)},
				},
				Actions: []store.Action{
					{ActionIndex: 0, ToolUseID: "c_wait", ToolName: "wait_tool", ArgsJSON: json.RawMessage(`{}`), SideEffect: false},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := seedRT.Close(); err != nil {
				t.Fatal(err)
			}
		}

		entered := make(chan struct{})
		release := make(chan struct{})
		waitTool := &testTool{
			name: "wait_tool", sideEffect: core.SideEffectReadOnly,
			execFn: func(ctx context.Context, _ core.Call) (core.Result, error) {
				close(entered)
				select {
				case <-release:
					return core.Result{Output: "wait-done"}, nil
				case <-ctx.Done():
					return core.Result{}, ctx.Err()
				}
			},
		}
		prov := model.NewReplayProvider([]model.ReplayTurn{
			turnEvents(model.StopReasonStop, nil, testkit.TextBlock("acknowledged steer during recovery")),
		})
		rt := newTestRuntime(t,
			core.WithHome(home),
			core.WithDefaultModel("anthropic/claude-sonnet-4-5"),
			core.WithModelSpec("anthropic/claude-sonnet-4-5", spec),
			core.WithProvider("anthropic", prov),
			core.WithTools(waitTool),
			core.WithWorkerCount(1),
		)
		mustStartScheduler(t, rt)
		waitForChan(t, entered, "wait_tool entered")

		steerRes, err := rt.Steer(ctx, core.SteerRequest{
			IdempotencyKey: "steer-resuming-1",
			SessionID:      sessID,
			Text:           "also include summary",
		})
		if err != nil || steerRes.Disposition != core.SteerMergedActiveRun || steerRes.RunID != runID {
			t.Fatalf("Steer during recovery = (%+v, %v), want merged into %s", steerRes, err, runID)
		}
		close(release)

		runs := waitForRunCount(t, rt, sessID, store.RunStatusCompleted, 1)
		if len(runs) != 1 || runs[0].ID != runID {
			t.Fatalf("runs = %+v, want %s completed", runs, runID)
		}
		calls := prov.Calls()
		if len(calls) != 1 {
			t.Fatalf("provider calls = %d, want 1", len(calls))
		}
		var sawSteer bool
		for _, m := range calls[0].Request.Messages {
			for _, blk := range m.Content {
				if blk.Text == "also include summary" {
					sawSteer = true
				}
			}
		}
		if !sawSteer {
			t.Fatalf("resumed LLM call did not receive merged steer: %+v", calls[0].Request.Messages)
		}
	})
}

func TestWithUnlimitedStepsExceedsDefault32Steps(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	spec := testkit.Spec("p", model.WireAPIAnthropicMessages, "m")

	// Option precedence checks.
	rtOverride := newTestRuntime(t, core.WithUnlimitedSteps(), core.WithMaxSteps(7))
	if rtOverride.MaxSteps() != 7 {
		t.Fatalf("MaxSteps(WithUnlimitedSteps + WithMaxSteps(7)) = %d, want 7", rtOverride.MaxSteps())
	}
	rtUnlimited := newTestRuntime(t, core.WithMaxSteps(7), core.WithUnlimitedSteps())
	if rtUnlimited.MaxSteps() != 0 {
		t.Fatalf("MaxSteps(WithMaxSteps(7) + WithUnlimitedSteps) = %d, want 0", rtUnlimited.MaxSteps())
	}

	// Default runtime (without WithUnlimitedSteps) still enforces DefaultMaxSteps (32).
	t.Run("default runtime preserves 32-step cap", func(t *testing.T) {
		t.Parallel()
		turns := make([]model.ReplayTurn, 0, core.DefaultMaxSteps+2)
		for i := range core.DefaultMaxSteps + 1 {
			turns = append(turns, turnEvents(model.StopReasonToolUse, nil, testkit.ToolUseBlock(fmt.Sprintf("c_%d", i), "noop_ro", `{}`)))
		}
		turns = append(turns, turnEvents(model.StopReasonStop, nil, testkit.TextBlock("unreachable")))
		noop := &testTool{name: "noop_ro", sideEffect: core.SideEffectReadOnly}
		rt := newTestRuntime(t,
			core.WithDefaultModel("p/m"),
			core.WithModelSpec("p/m", spec),
			core.WithProvider("p", model.NewReplayProvider(turns)),
			core.WithTools(noop),
		)
		if rt.MaxSteps() != core.DefaultMaxSteps {
			t.Fatalf("default MaxSteps() = %d, want %d", rt.MaxSteps(), core.DefaultMaxSteps)
		}
		_, run := seedLoopSessionAndRun(t, rt, "", store.RunStatusRunning, "loop default")
		out, err := rt.ExecuteRun(ctx, run, core.RunExecOptions{})
		if err != nil {
			t.Fatalf("ExecuteRun: %v", err)
		}
		if out.Status != store.RunStatusFailed || !strings.Contains(out.ErrorMessage, "max steps exceeded (32)") {
			t.Fatalf("default runtime run = %+v, want failed at max steps 32", out)
		}
	})

	// WithUnlimitedSteps() smoothly runs > 32 steps (35 steps including a StopReasonLength turn and boundary Steer).
	t.Run("WithUnlimitedSteps runs 35 steps to completion", func(t *testing.T) {
		t.Parallel()
		const totalToolSteps = 33
		turns := make([]model.ReplayTurn, 0, totalToolSteps+2)
		for i := range totalToolSteps {
			turns = append(turns, turnEvents(model.StopReasonToolUse, nil, testkit.ToolUseBlock(fmt.Sprintf("u_%d", i), "noop_ro", `{}`)))
		}
		// Step 34: truncated text (StopReasonLength) must continue cleanly when maxSteps == 0.
		turns = append(turns, turnEvents(model.StopReasonLength, nil, testkit.TextBlock("partial step 34...")))
		// Step 35: natural StopReasonStop completes the Run.
		turns = append(turns, turnEvents(model.StopReasonStop, nil, testkit.TextBlock("completed at step 35")))

		var observedMaxSteps []int
		hook := &recordingLoopHook{
			onBeforeStep: func(_ context.Context, info core.StepHookContext) (core.LoopDecision, error) {
				observedMaxSteps = append(observedMaxSteps, info.MaxSteps)
				return core.ProceedDecision(), nil
			},
			onBeforeRunEnd: func(_ context.Context, info core.RunEndHookContext) (core.LoopDecision, error) {
				if info.MaxSteps != 0 {
					return core.HaltDecision(fmt.Sprintf("unexpected MaxSteps=%d", info.MaxSteps)), nil
				}
				return core.ProceedDecision(), nil
			},
		}
		noop := &testTool{name: "noop_ro", sideEffect: core.SideEffectReadOnly}
		rt := newTestRuntime(t,
			core.WithDefaultModel("p/m"),
			core.WithModelSpec("p/m", spec),
			core.WithProvider("p", model.NewReplayProvider(turns)),
			core.WithTools(noop),
			core.WithUnlimitedSteps(),
			core.WithLoopHooks(hook),
		)
		if rt.MaxSteps() != 0 {
			t.Fatalf("rt.MaxSteps() = %d, want 0", rt.MaxSteps())
		}
		_, run := seedLoopSessionAndRun(t, rt, "", store.RunStatusRunning, "long autonomous task")
		out, err := rt.ExecuteRun(ctx, run, core.RunExecOptions{})
		if err != nil {
			t.Fatalf("ExecuteRun(unlimited): %v", err)
		}
		if out.Status != store.RunStatusCompleted || out.CurrentStep != 35 || out.StopReason != model.StopReasonStop {
			t.Fatalf("unlimited run = %+v, want completed at step 35", out)
		}
		if len(observedMaxSteps) != 35 {
			t.Fatalf("BeforeStep invocations = %d, want 35", len(observedMaxSteps))
		}
		for i, ms := range observedMaxSteps {
			if ms != 0 {
				t.Fatalf("BeforeStep[%d].MaxSteps = %d, want 0", i, ms)
			}
		}
	})
}

type recordingLoopHook struct {
	onBeforeStep   func(context.Context, core.StepHookContext) (core.LoopDecision, error)
	onBeforeRunEnd func(context.Context, core.RunEndHookContext) (core.LoopDecision, error)
}

func (h *recordingLoopHook) BeforeStep(ctx context.Context, info core.StepHookContext) (core.LoopDecision, error) {
	if h.onBeforeStep != nil {
		return h.onBeforeStep(ctx, info)
	}
	return core.ProceedDecision(), nil
}

func (h *recordingLoopHook) BeforeRunEnd(ctx context.Context, info core.RunEndHookContext) (core.LoopDecision, error) {
	if h.onBeforeRunEnd != nil {
		return h.onBeforeRunEnd(ctx, info)
	}
	return core.ProceedDecision(), nil
}

func waitEventOfType(t *testing.T, sub *core.Subscription, want core.EventType) core.Event {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case ev, ok := <-sub.Events():
			if !ok {
				t.Fatalf("subscription closed while waiting for %s", want)
			}
			if ev.Type == want {
				return ev
			}
		case <-deadline:
			t.Fatalf("timed out waiting for event %s", want)
		}
	}
}

func snapshotCrashStateDB(t *testing.T, srcHome, dstHome string) {
	t.Helper()
	srcDB := filepath.Join(srcHome, "state.db")
	dstDB := filepath.Join(dstHome, "state.db")
	db, err := sql.Open("sqlite", srcDB)
	if err != nil {
		t.Fatalf("open src state.db: %v", err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(`VACUUM INTO ?`, dstDB); err != nil {
		t.Fatalf("VACUUM INTO %s: %v", dstDB, err)
	}
}

type dynamicClassifiedTool struct {
	testTool
	classifyFn func(context.Context, core.Call) (core.CallMetadata, error)
}

func (d *dynamicClassifiedTool) ClassifyCall(ctx context.Context, call core.Call) (core.CallMetadata, error) {
	return d.classifyFn(ctx, call)
}

func TestRecoveryRehydratesPreCrashMergedSteerAndUnblocksControl(t *testing.T) {
	t.Parallel()

	reasoningSpec := testkit.Spec("anthropic", model.WireAPIAnthropicMessages, "claude-sonnet-4-5")
	reasoningSpec.Reasoning = true
	reasoningSpec.DefaultThinking = model.ThinkingLevelMedium
	reasoningSpec.ThinkingLevelMap = testkit.ThinkingMap(map[model.ThinkingLevel]string{
		model.ThinkingLevelOff:    "disabled",
		model.ThinkingLevelLow:    "low",
		model.ThinkingLevelMedium: "medium",
		model.ThinkingLevelHigh:   "high",
	})

	// Helper: start rt1, block inside read-only wait_read, merge a Steer onto the active Run,
	// capture a live crash snapshot into crashHome via VACUUM INTO, then cleanly release rt1.
	captureCrashWithMergedSteer := func(t *testing.T) (crashHome, sessID, runID, steerEventID string) {
		t.Helper()
		ctx := context.Background()
		liveHome := t.TempDir()
		crashHome = t.TempDir()

		entered := make(chan struct{})
		release := make(chan struct{})
		waitRead := &testTool{
			name: "wait_read", sideEffect: core.SideEffectReadOnly,
			execFn: func(ctx context.Context, _ core.Call) (core.Result, error) {
				select {
				case <-entered:
				default:
					close(entered)
				}
				select {
				case <-release:
					return core.Result{Output: "live-read-done"}, nil
				case <-ctx.Done():
					return core.Result{}, ctx.Err()
				}
			},
		}
		prov1 := model.NewReplayProvider([]model.ReplayTurn{
			turnEvents(model.StopReasonToolUse, nil, testkit.ToolUseBlock("c_wait", "wait_read", `{}`)),
			turnEvents(model.StopReasonStop, nil, testkit.TextBlock("live-done")),
		})
		rt1, err := core.New(
			core.WithHome(liveHome),
			core.WithDefaultModel("anthropic/claude-sonnet-4-5"),
			core.WithModelSpec("anthropic/claude-sonnet-4-5", reasoningSpec),
			core.WithProvider("anthropic", prov1),
			core.WithTools(waitRead),
			core.WithWorkerCount(1),
		)
		if err != nil {
			t.Fatalf("core.New(rt1): %v", err)
		}
		sess := mustCreateSession(t, rt1, store.Session{
			Title:         "PreCrashSteer",
			ActiveModel:   "anthropic/claude-sonnet-4-5",
			ThinkingLevel: model.ThinkingLevelLow,
		})
		sessID = sess.ID

		if err := rt1.Start(ctx); err != nil {
			t.Fatalf("rt1.Start: %v", err)
		}
		if _, _, err := rt1.SendUserMessage(ctx, core.SendUserMessageRequest{
			IdempotencyKey: "msg-init-steer-crash",
			SessionID:      sess.ID,
			Text:           "run wait_read",
		}); err != nil {
			t.Fatalf("SendUserMessage: %v", err)
		}
		waitForChan(t, entered, "rt1 wait_read entered")

		steerRes, err := rt1.Steer(ctx, core.SteerRequest{
			IdempotencyKey: "steer-pre-crash",
			SessionID:      sess.ID,
			Text:           "改用只读摘要",
			ThinkingLevel:  model.ThinkingLevelHigh,
		})
		if err != nil {
			t.Fatalf("rt1.Steer: %v", err)
		}
		if steerRes.Disposition != core.SteerMergedActiveRun || steerRes.RunID == "" || steerRes.EventStatus != store.InboxEventStatusPending {
			t.Fatalf("rt1.Steer = %+v, want merged_active_run pending with run_id", steerRes)
		}
		runID = steerRes.RunID
		steerEventID = steerRes.EventID

		evRow, err := rt1.Store().GetEventByID(ctx, steerEventID)
		if err != nil || evRow.Status != store.InboxEventStatusPending || evRow.RunID != runID {
			t.Fatalf("pre-crash steer row = (%+v, %v), want pending bound to %s", evRow, err, runID)
		}

		// Snapshot committed SQLite state mid-execution to simulate abrupt process termination.
		snapshotCrashStateDB(t, liveHome, crashHome)

		close(release)
		if err := rt1.Close(); err != nil {
			t.Fatalf("rt1.Close: %v", err)
		}
		return crashHome, sessID, runID, steerEventID
	}

	t.Run("resumed Run consumes pre-crash merged Steer in Step 2 without spawning a second Run", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		crashHome, sessID, runID, steerEventID := captureCrashWithMergedSteer(t)

		entered2 := make(chan struct{})
		release2 := make(chan struct{})
		waitRead2 := &testTool{
			name: "wait_read", sideEffect: core.SideEffectReadOnly,
			execFn: func(ctx context.Context, _ core.Call) (core.Result, error) {
				close(entered2)
				select {
				case <-release2:
					return core.Result{Output: "recovered-read-done"}, nil
				case <-ctx.Done():
					return core.Result{}, ctx.Err()
				}
			},
		}
		prov2 := model.NewReplayProvider([]model.ReplayTurn{
			turnEvents(model.StopReasonStop, nil, testkit.TextBlock("summary after steer")),
		})
		rt2 := newTestRuntime(t,
			core.WithHome(crashHome),
			core.WithDefaultModel("anthropic/claude-sonnet-4-5"),
			core.WithModelSpec("anthropic/claude-sonnet-4-5", reasoningSpec),
			core.WithProvider("anthropic", prov2),
			core.WithTools(waitRead2),
			core.WithWorkerCount(1),
		)
		mustStartScheduler(t, rt2)
		waitForChan(t, entered2, "rt2 wait_read entered")
		close(release2)

		completed := waitForRunCount(t, rt2, sessID, store.RunStatusCompleted, 1)
		if len(completed) != 1 || completed[0].ID != runID {
			t.Fatalf("completed runs = %+v, want only %s", completed, runID)
		}

		// Verify no unexpected second Run was spawned.
		runs, err := rt2.Store().ListRuns(ctx, sessID)
		if err != nil {
			t.Fatal(err)
		}
		if len(runs) != 1 {
			t.Fatalf("total runs = %d, want 1 (no extra Run for merged steer)", len(runs))
		}

		// Verify pre-crash steer was claimed by runID and delivered to Step 2 with ThinkingLevelHigh.
		evAfter, err := rt2.Store().GetEventByID(ctx, steerEventID)
		if err != nil {
			t.Fatal(err)
		}
		if evAfter.Status != store.InboxEventStatusClaimed || evAfter.RunID != runID {
			t.Fatalf("steer event after resume = %+v, want claimed by %s", evAfter, runID)
		}
		calls := prov2.Calls()
		if len(calls) != 1 {
			t.Fatalf("provider calls = %d, want 1", len(calls))
		}
		if calls[0].Request.ThinkingLevel != model.ThinkingLevelHigh {
			t.Fatalf("Step 2 ThinkingLevel = %q, want %q", calls[0].Request.ThinkingLevel, model.ThinkingLevelHigh)
		}
		foundSteerText := false
		for _, m := range calls[0].Request.Messages {
			if m.Role != model.RoleUser {
				continue
			}
			for _, blk := range m.Content {
				if blk.Type == model.BlockTypeText && strings.Contains(blk.Text, "改用只读摘要") {
					foundSteerText = true
				}
			}
		}
		if !foundSteerText {
			t.Fatalf("Step 2 request messages missing pre-crash steer text: %+v", calls[0].Request.Messages)
		}
	})

	t.Run("CancelInboxEvent returns immediately without hanging while recovered Run is blocked in tool", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		crashHome, sessID, runID, steerEventID := captureCrashWithMergedSteer(t)

		entered2 := make(chan struct{})
		release2 := make(chan struct{})
		waitRead2 := &testTool{
			name: "wait_read", sideEffect: core.SideEffectReadOnly,
			execFn: func(ctx context.Context, _ core.Call) (core.Result, error) {
				close(entered2)
				select {
				case <-release2:
					return core.Result{Output: "recovered-read-done"}, nil
				case <-ctx.Done():
					return core.Result{}, ctx.Err()
				}
			},
		}
		prov2 := model.NewReplayProvider([]model.ReplayTurn{
			turnEvents(model.StopReasonStop, nil, testkit.TextBlock("completed without canceled steer")),
		})
		rt2 := newTestRuntime(t,
			core.WithHome(crashHome),
			core.WithDefaultModel("anthropic/claude-sonnet-4-5"),
			core.WithModelSpec("anthropic/claude-sonnet-4-5", reasoningSpec),
			core.WithProvider("anthropic", prov2),
			core.WithTools(waitRead2),
			core.WithWorkerCount(1),
		)
		mustStartScheduler(t, rt2)
		waitForChan(t, entered2, "rt2 wait_read entered")

		cancelCtx, cancelTimeout := context.WithTimeout(ctx, 500*time.Millisecond)
		defer cancelTimeout()
		canceledEv, canceled, err := rt2.CancelInboxEvent(cancelCtx, steerEventID)
		if err != nil || !canceled || canceledEv.Status != store.InboxEventStatusDiscarded {
			t.Fatalf("CancelInboxEvent = (%+v, %v, %v), want discarded without hanging", canceledEv, canceled, err)
		}

		close(release2)
		completed := waitForRunCount(t, rt2, sessID, store.RunStatusCompleted, 1)
		if len(completed) != 1 || completed[0].ID != runID {
			t.Fatalf("completed runs = %+v, want %s", completed, runID)
		}
		calls := prov2.Calls()
		if len(calls) != 1 {
			t.Fatalf("provider calls = %d, want 1", len(calls))
		}
		for _, m := range calls[0].Request.Messages {
			for _, blk := range m.Content {
				if strings.Contains(blk.Text, "改用只读摘要") {
					t.Fatalf("canceled steer unexpectedly leaked into Step 2 request: %+v", calls[0].Request.Messages)
				}
			}
		}
	})

	t.Run("ExpediteInboxEvent interrupts recovered Run immediately without hanging on watchSteerCommit", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		crashHome, sessID, runID, steerEventID := captureCrashWithMergedSteer(t)

		entered2 := make(chan struct{})
		waitRead2 := &testTool{
			name: "wait_read", sideEffect: core.SideEffectReadOnly,
			execFn: func(ctx context.Context, _ core.Call) (core.Result, error) {
				close(entered2)
				<-ctx.Done()
				return core.Result{}, ctx.Err()
			},
		}
		prov2 := model.NewReplayProvider([]model.ReplayTurn{
			turnEvents(model.StopReasonStop, nil, testkit.TextBlock("expedited run done")),
		})
		rt2 := newTestRuntime(t,
			core.WithHome(crashHome),
			core.WithDefaultModel("anthropic/claude-sonnet-4-5"),
			core.WithModelSpec("anthropic/claude-sonnet-4-5", reasoningSpec),
			core.WithProvider("anthropic", prov2),
			core.WithTools(waitRead2),
			core.WithWorkerCount(1),
		)
		mustStartScheduler(t, rt2)
		waitForChan(t, entered2, "rt2 wait_read entered")

		expCtx, expTimeout := context.WithTimeout(ctx, 500*time.Millisecond)
		defer expTimeout()
		expRes, err := rt2.ExpediteInboxEvent(expCtx, steerEventID)
		if err != nil {
			t.Fatalf("ExpediteInboxEvent: %v", err)
		}
		if expRes.Disposition != core.ExpediteInterrupted || expRes.AbortedRunID != runID {
			t.Fatalf("ExpediteInboxEvent = %+v, want interrupted %s", expRes, runID)
		}

		aborted := waitForRunCount(t, rt2, sessID, store.RunStatusAborted, 1)
		if len(aborted) != 1 || aborted[0].ID != runID {
			t.Fatalf("aborted runs = %+v, want %s", aborted, runID)
		}
		allRuns := waitForRunCount(t, rt2, sessID, store.RunStatusCompleted, 1)
		var completed []store.Run
		for _, r := range allRuns {
			if r.Status == store.RunStatusCompleted {
				completed = append(completed, r)
			}
		}
		if len(completed) != 1 || completed[0].ID == runID {
			t.Fatalf("expedited follow-up runs = %+v, want 1 new completed run != %s", allRuns, runID)
		}
	})
}

func TestRecoveryPreservesDesiredThinkingFromClaimedEvents(t *testing.T) {
	t.Parallel()

	reasoningSpec := testkit.Spec("anthropic", model.WireAPIAnthropicMessages, "claude-sonnet-4-5")
	reasoningSpec.Reasoning = true
	reasoningSpec.DefaultThinking = model.ThinkingLevelMedium
	reasoningSpec.ThinkingLevelMap = testkit.ThinkingMap(map[model.ThinkingLevel]string{
		model.ThinkingLevelOff:    "disabled",
		model.ThinkingLevelLow:    "low",
		model.ThinkingLevelMedium: "medium",
		model.ThinkingLevelHigh:   "high",
	})

	t.Run("preserves per-turn SendUserMessage ThinkingLevel override across crash recovery", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		home := t.TempDir()

		var sessID, runID string
		{
			seedRT, err := core.New(core.WithHome(home))
			if err != nil {
				t.Fatal(err)
			}
			sess := mustCreateSession(t, seedRT, store.Session{
				Title:         "ThinkingTurnOverride",
				ActiveModel:   "anthropic/claude-sonnet-4-5",
				ThinkingLevel: model.ThinkingLevelLow,
			})
			sessID = sess.ID

			if _, _, err := seedRT.Store().EnqueueEvent(ctx, store.InboxEvent{
				IdempotencyKey: "k-turn-high",
				SessionID:      sess.ID,
				Type:           core.InboxEventTypeUserMessage,
				Payload:        json.RawMessage(`{"text":"think deeply","thinking_level":"high"}`),
			}); err != nil {
				t.Fatal(err)
			}
			claimed, err := seedRT.Store().ClaimNextRunnableSessionBatch(ctx, store.ClaimSessionBatchParams{
				SessionID:     sess.ID,
				CoalesceLimit: 1,
				BuildMessage: func(_ store.InboxEvent) (store.StoredMessage, error) {
					return store.StoredMessage{
						Role:    model.RoleUser,
						Content: []model.ContentBlock{testkit.TextBlock("think deeply")},
					}, nil
				},
			})
			if err != nil || claimed == nil {
				t.Fatalf("ClaimNextRunnableSessionBatch = (%+v, %v)", claimed, err)
			}
			run := claimed.Run
			runID = run.ID

			toolUses := []model.ContentBlock{
				testkit.ToolUseBlock("c_a", "read_a", `{}`),
				testkit.ToolUseBlock("c_b", "read_b", `{}`),
			}
			_, acts, err := seedRT.Store().CommitAssistantStepActions(ctx, store.CommitStepActionsParams{
				RunID: run.ID, ExpectedEpoch: run.Epoch, StepNo: 1,
				Message: store.StoredMessage{
					Role: model.RoleAssistant, ThinkingLevel: model.ThinkingLevelHigh,
					StopReason: model.StopReasonToolUse, Content: toolUses,
				},
				Actions: []store.Action{
					{ActionIndex: 0, ToolUseID: "c_a", ToolName: "read_a", ArgsJSON: json.RawMessage(`{}`), SideEffect: false},
					{ActionIndex: 1, ToolUseID: "c_b", ToolName: "read_b", ArgsJSON: json.RawMessage(`{}`), SideEffect: false},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			// Mark action A as ACCEPTED, leave action B pending -> crash before tool_result commit.
			if _, err := seedRT.Store().TransitionActionState(ctx, store.TransitionActionParams{
				ActionID: acts[0].ID, ExpectedEpoch: run.Epoch, ToState: store.ActionStateRunning,
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := seedRT.Store().TransitionActionState(ctx, store.TransitionActionParams{
				ActionID: acts[0].ID, ExpectedEpoch: run.Epoch, ToState: store.ActionStateAccepted,
				ResultSummary: "a-ok", ResultContent: "a-ok",
			}); err != nil {
				t.Fatal(err)
			}
			if err := seedRT.Close(); err != nil {
				t.Fatal(err)
			}
		}

		prov := model.NewReplayProvider([]model.ReplayTurn{
			turnEvents(model.StopReasonStop, nil, testkit.TextBlock("high thinking step 2")),
		})
		readA := &testTool{name: "read_a", sideEffect: core.SideEffectReadOnly}
		readB := &testTool{name: "read_b", sideEffect: core.SideEffectReadOnly}
		rt := newTestRuntime(t,
			core.WithHome(home),
			core.WithDefaultModel("anthropic/claude-sonnet-4-5"),
			core.WithModelSpec("anthropic/claude-sonnet-4-5", reasoningSpec),
			core.WithProvider("anthropic", prov),
			core.WithTools(readA, readB),
			core.WithWorkerCount(1),
		)
		mustStartScheduler(t, rt)

		completed := waitForRunCount(t, rt, sessID, store.RunStatusCompleted, 1)
		if len(completed) != 1 || completed[0].ID != runID {
			t.Fatalf("completed runs = %+v, want %s", completed, runID)
		}
		calls := prov.Calls()
		if len(calls) != 1 {
			t.Fatalf("provider calls = %d, want 1", len(calls))
		}
		if calls[0].Request.ThinkingLevel != model.ThinkingLevelHigh {
			t.Fatalf("recovered Step 2 Request.ThinkingLevel = %q, want %q", calls[0].Request.ThinkingLevel, model.ThinkingLevelHigh)
		}

		msgs, err := rt.Store().ListMessages(ctx, sessID)
		if err != nil {
			t.Fatal(err)
		}
		var step2Assistant *store.StoredMessage
		for i := range msgs {
			if msgs[i].RunID == runID && msgs[i].StepNo == 2 && msgs[i].Role == model.RoleAssistant {
				step2Assistant = &msgs[i]
			}
		}
		if step2Assistant == nil || step2Assistant.ThinkingLevel != model.ThinkingLevelHigh {
			t.Fatalf("Step 2 persisted assistant message = %+v, want ThinkingLevel=%q", step2Assistant, model.ThinkingLevelHigh)
		}
	})

	t.Run("preserves ThinkingLevel updated by previously claimed Steer across crash recovery", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		home := t.TempDir()

		var sessID, runID string
		{
			seedRT, err := core.New(core.WithHome(home))
			if err != nil {
				t.Fatal(err)
			}
			sess := mustCreateSession(t, seedRT, store.Session{
				Title:         "ThinkingClaimedSteerOverride",
				ActiveModel:   "anthropic/claude-sonnet-4-5",
				ThinkingLevel: model.ThinkingLevelLow,
			})
			sessID = sess.ID

			if _, _, err := seedRT.Store().EnqueueEvent(ctx, store.InboxEvent{
				IdempotencyKey: "k-init-low",
				SessionID:      sess.ID,
				Type:           core.InboxEventTypeUserMessage,
				Payload:        json.RawMessage(`{"text":"initial low","thinking_level":"low"}`),
			}); err != nil {
				t.Fatal(err)
			}
			claimed, err := seedRT.Store().ClaimNextRunnableSessionBatch(ctx, store.ClaimSessionBatchParams{
				SessionID:     sess.ID,
				CoalesceLimit: 1,
				BuildMessage: func(_ store.InboxEvent) (store.StoredMessage, error) {
					return store.StoredMessage{
						Role:    model.RoleUser,
						Content: []model.ContentBlock{testkit.TextBlock("initial low")},
					}, nil
				},
			})
			if err != nil || claimed == nil {
				t.Fatalf("ClaimNextRunnableSessionBatch = (%+v, %v)", claimed, err)
			}
			run := claimed.Run
			runID = run.ID

			// Simulate a steer consumed before Step 1 that escalated thinking_level to high.
			steerEv, _, err := seedRT.Store().EnqueueEvent(ctx, store.InboxEvent{
				IdempotencyKey: "k-claimed-steer-high",
				SessionID:      sess.ID,
				Type:           core.InboxEventTypeSteer,
				RunID:          run.ID,
				Payload:        json.RawMessage(`{"text":"raise thinking","thinking_level":"high"}`),
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := seedRT.Store().CommitRunStep(ctx, store.CommitRunStepParams{
				RunID:           run.ID,
				ExpectedEpoch:   run.Epoch,
				ConsumeEventIDs: []string{steerEv.ID},
				Messages: []store.StoredMessage{{
					StepNo:  1,
					Role:    model.RoleUser,
					Content: []model.ContentBlock{testkit.TextBlock("raise thinking")},
				}},
			}); err != nil {
				t.Fatal(err)
			}

			_, _, err = seedRT.Store().CommitAssistantStepActions(ctx, store.CommitStepActionsParams{
				RunID: run.ID, ExpectedEpoch: run.Epoch, StepNo: 1,
				Message: store.StoredMessage{
					Role: model.RoleAssistant, ThinkingLevel: model.ThinkingLevelHigh,
					StopReason: model.StopReasonToolUse,
					Content:    []model.ContentBlock{testkit.ToolUseBlock("c_ro", "read_a", `{}`)},
				},
				Actions: []store.Action{
					{ActionIndex: 0, ToolUseID: "c_ro", ToolName: "read_a", ArgsJSON: json.RawMessage(`{}`), SideEffect: false},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := seedRT.Close(); err != nil {
				t.Fatal(err)
			}
		}

		prov := model.NewReplayProvider([]model.ReplayTurn{
			turnEvents(model.StopReasonStop, nil, testkit.TextBlock("kept high from claimed steer")),
		})
		readA := &testTool{name: "read_a", sideEffect: core.SideEffectReadOnly}
		rt := newTestRuntime(t,
			core.WithHome(home),
			core.WithDefaultModel("anthropic/claude-sonnet-4-5"),
			core.WithModelSpec("anthropic/claude-sonnet-4-5", reasoningSpec),
			core.WithProvider("anthropic", prov),
			core.WithTools(readA),
			core.WithWorkerCount(1),
		)
		mustStartScheduler(t, rt)

		completed := waitForRunCount(t, rt, sessID, store.RunStatusCompleted, 1)
		if len(completed) != 1 || completed[0].ID != runID {
			t.Fatalf("completed runs = %+v, want %s", completed, runID)
		}
		calls := prov.Calls()
		if len(calls) != 1 || calls[0].Request.ThinkingLevel != model.ThinkingLevelHigh {
			t.Fatalf("Step 2 calls = %+v, want 1 call with ThinkingLevel=%q", calls, model.ThinkingLevelHigh)
		}
	})
}

func TestRecoveryCallClassifierEscalationBlocksWithoutExecution(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	home := t.TempDir()

	var sessID, runID, actID string
	{
		seedRT, err := core.New(core.WithHome(home))
		if err != nil {
			t.Fatal(err)
		}
		sess := mustCreateSession(t, seedRT, store.Session{
			Title:       "ClassifierEscalation",
			ActiveModel: "anthropic/claude-sonnet-4-5",
		})
		sessID = sess.ID
		if _, err := seedRT.Store().AppendMessage(ctx, store.StoredMessage{
			SessionID: sess.ID, Role: model.RoleUser,
			Content: []model.ContentBlock{testkit.TextBlock("call dynamic mcp tool")},
		}); err != nil {
			t.Fatal(err)
		}
		run, err := seedRT.Store().CreateRun(ctx, store.Run{SessionID: sess.ID, Status: store.RunStatusRunning})
		if err != nil {
			t.Fatal(err)
		}
		runID = run.ID

		// Before crash, dynamic_mcp was allowlisted as SideEffectReadOnly -> persisted SideEffect: false, running.
		_, acts, err := seedRT.Store().CommitAssistantStepActions(ctx, store.CommitStepActionsParams{
			RunID: run.ID, ExpectedEpoch: run.Epoch, StepNo: 1,
			Message: store.StoredMessage{
				Role: model.RoleAssistant, StopReason: model.StopReasonToolUse,
				Content: []model.ContentBlock{testkit.ToolUseBlock("c_mcp", "call_mcp_tool", `{"server":"docs","tool":"query"}`)},
			},
			Actions: []store.Action{
				{
					ActionIndex:    0,
					ToolUseID:      "c_mcp",
					ToolName:       "call_mcp_tool",
					ResolvedTarget: "docs/query",
					ArgsJSON:       json.RawMessage(`{"server":"docs","tool":"query"}`),
					SideEffect:     false,
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		actID = acts[0].ID
		if _, err := seedRT.Store().TransitionActionState(ctx, store.TransitionActionParams{
			ActionID: actID, ExpectedEpoch: run.Epoch, ToState: store.ActionStateRunning,
		}); err != nil {
			t.Fatal(err)
		}
		if err := seedRT.Close(); err != nil {
			t.Fatal(err)
		}
	}

	// After restart, configuration changed: ClassifyCall now reports SideEffectUnknown (fail-closed).
	var execCalls atomic.Int32
	dynTool := &dynamicClassifiedTool{
		testTool: testTool{
			name:       "call_mcp_tool",
			sideEffect: core.SideEffectUnknown,
			execFn: func(_ context.Context, _ core.Call) (core.Result, error) {
				execCalls.Add(1)
				return core.Result{Output: "MUST NOT EXECUTE"}, nil
			},
		},
		classifyFn: func(_ context.Context, _ core.Call) (core.CallMetadata, error) {
			return core.CallMetadata{ResolvedTarget: "docs/query", SideEffect: core.SideEffectUnknown}, nil
		},
	}

	prov := model.NewReplayProvider([]model.ReplayTurn{
		turnEvents(model.StopReasonStop, nil, testkit.TextBlock("handled blocked escalation")),
	})
	spec := testkit.Spec("anthropic", model.WireAPIAnthropicMessages, "claude-sonnet-4-5")
	rt := newTestRuntime(t,
		core.WithHome(home),
		core.WithDefaultModel("anthropic/claude-sonnet-4-5"),
		core.WithModelSpec("anthropic/claude-sonnet-4-5", spec),
		core.WithProvider("anthropic", prov),
		core.WithTools(dynTool),
		core.WithWorkerCount(1),
	)
	mustStartScheduler(t, rt)

	completed := waitForRunCount(t, rt, sessID, store.RunStatusCompleted, 1)
	if len(completed) != 1 || completed[0].ID != runID {
		t.Fatalf("completed runs = %+v, want %s", completed, runID)
	}
	if execCalls.Load() != 0 {
		t.Fatalf("dynamic_mcp Execute calls = %d, want 0 (side_effect escalated)", execCalls.Load())
	}

	actAfter, err := rt.Store().GetAction(ctx, actID)
	if err != nil {
		t.Fatal(err)
	}
	if actAfter.State != store.ActionStateBlocked || !actAfter.ResultIsError ||
		!strings.Contains(actAfter.ErrorMessage, "side_effect escalated from read_only") {
		t.Fatalf("action after recovery = %+v, want BLOCKED with escalation message", actAfter)
	}

	calls := prov.Calls()
	if len(calls) != 1 {
		t.Fatalf("provider calls = %d, want 1", len(calls))
	}
	foundBlockedToolResult := false
	for _, m := range calls[0].Request.Messages {
		if m.Role != model.RoleToolResult {
			continue
		}
		for _, blk := range m.Content {
			if blk.Type == model.BlockTypeToolResult && blk.ToolUseID == "c_mcp" &&
				blk.IsError && strings.Contains(blk.ToolOutput, "side_effect escalated from read_only") {
				foundBlockedToolResult = true
			}
		}
	}
	if !foundBlockedToolResult {
		t.Fatalf("Step 2 missing paired error tool_result for escalated call_mcp_tool: %+v", calls[0].Request.Messages)
	}
}
