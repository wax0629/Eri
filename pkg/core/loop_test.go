package core_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/wax0629/eri/internal/testkit"
	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
	"github.com/wax0629/eri/pkg/core/tool"
)

type hookStub struct {
	beforeStepFn   func(context.Context, core.StepHookContext) (core.LoopDecision, error)
	beforeRunEndFn func(context.Context, core.RunEndHookContext) (core.LoopDecision, error)
}

func (h hookStub) BeforeStep(ctx context.Context, info core.StepHookContext) (core.LoopDecision, error) {
	if h.beforeStepFn != nil {
		return h.beforeStepFn(ctx, info)
	}
	return core.ProceedDecision(), nil
}

func (h hookStub) BeforeRunEnd(ctx context.Context, info core.RunEndHookContext) (core.LoopDecision, error) {
	if h.beforeRunEndFn != nil {
		return h.beforeRunEndFn(ctx, info)
	}
	return core.ProceedDecision(), nil
}

func beforeStepHook(fn func(context.Context, core.StepHookContext) (core.LoopDecision, error)) core.LoopHook {
	return hookStub{beforeStepFn: fn}
}

func beforeRunEndHook(fn func(context.Context, core.RunEndHookContext) (core.LoopDecision, error)) core.LoopHook {
	return hookStub{beforeRunEndFn: fn}
}

type blockingStreamProvider struct {
	name    string
	started chan struct{}
	release chan struct{}
	events  []model.StreamEvent
}

func (p *blockingStreamProvider) Name() string { return p.name }

func (p *blockingStreamProvider) Stream(ctx context.Context, _ *model.GenerateRequest) (<-chan model.StreamEvent, error) {
	ch := make(chan model.StreamEvent)
	go func() {
		defer close(ch)
		if p.started != nil {
			close(p.started)
		}
		select {
		case <-ctx.Done():
			return
		case <-p.release:
		}
		for _, ev := range p.events {
			select {
			case <-ctx.Done():
				return
			case ch <- ev.Clone():
			}
		}
	}()
	return ch, nil
}

type countTool struct {
	name       string
	sideEffect tool.SideEffect
	calls      atomic.Int32
	execFn     func(context.Context, tool.Call) (tool.Result, error)
}

func (t *countTool) Name() string                { return t.name }
func (t *countTool) Description() string         { return t.name }
func (t *countTool) Schema() json.RawMessage     { return json.RawMessage(`{"type":"object"}`) }
func (t *countTool) SideEffect() tool.SideEffect { return t.sideEffect }
func (t *countTool) Execute(ctx context.Context, call tool.Call) (tool.Result, error) {
	t.calls.Add(1)
	if t.execFn != nil {
		return t.execFn(ctx, call)
	}
	return tool.Result{Output: t.name + "-ok"}, nil
}

func turnEvents(stop model.StopReason, usage *model.Usage, blocks ...model.ContentBlock) model.ReplayTurn {
	var evs []model.StreamEvent
	for _, b := range blocks {
		switch b.Type {
		case model.BlockTypeText:
			evs = append(evs, model.StreamEvent{Type: model.StreamEventTextDelta, Delta: b.Text})
		case model.BlockTypeToolUse:
			evs = append(evs, model.StreamEvent{
				Type: model.StreamEventToolUseStart, ToolUseID: b.ToolUseID, ToolName: b.ToolName, ThoughtSignature: b.ThoughtSignature,
			})
			if len(b.ToolInput) > 0 {
				evs = append(evs, model.StreamEvent{Type: model.StreamEventToolUseEnd, ToolUseID: b.ToolUseID, ToolName: b.ToolName, ToolInput: b.ToolInput})
			} else {
				evs = append(evs, model.StreamEvent{Type: model.StreamEventToolUseEnd, ToolUseID: b.ToolUseID, ToolName: b.ToolName})
			}
		}
	}
	evs = append(evs, model.StreamEvent{Type: model.StreamEventDone, StopReason: stop, Usage: usage})
	return model.ReplayTurn{Events: evs}
}

func seedLoopSessionAndRun(t *testing.T, rt *core.Runtime, activeModel string, status store.RunStatus, seedUserText string) (store.Session, store.Run) {
	t.Helper()
	ctx := context.Background()
	sess, err := rt.Store().CreateSession(ctx, store.Session{Title: "loop-test", ActiveModel: activeModel})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if seedUserText != "" {
		if _, err := rt.Store().AppendMessage(ctx, store.StoredMessage{
			SessionID: sess.ID, Role: model.RoleUser, Content: []model.ContentBlock{testkit.TextBlock(seedUserText)},
		}); err != nil {
			t.Fatalf("AppendMessage(seed): %v", err)
		}
	}
	run, err := rt.Store().CreateRun(ctx, store.Run{SessionID: sess.ID, Status: status})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	return sess, run
}

func drainSubEvents(sub *core.Subscription) []core.Event {
	var out []core.Event
	for {
		select {
		case ev, ok := <-sub.Events():
			if !ok {
				return out
			}
			out = append(out, ev)
		default:
			return out
		}
	}
}

func assertRunEventPayload(t *testing.T, ev core.Event, wantType core.EventType, wantStatus store.RunStatus) core.RunEventData {
	t.Helper()
	if ev.Type != wantType {
		t.Fatalf("event type = %q, want %q", ev.Type, wantType)
	}
	var payload core.RunEventData
	if err := json.Unmarshal(ev.Data, &payload); err != nil {
		t.Fatalf("unmarshal %s payload: %v", ev.Type, err)
	}
	if payload.Status != wantStatus {
		t.Fatalf("%s status = %q, want %q", ev.Type, payload.Status, wantStatus)
	}
	return payload
}

func assertFiniteNear(t *testing.T, got, want, tol float64) {
	t.Helper()
	if math.IsNaN(got) || math.IsInf(got, 0) || math.Abs(got-want) > tol {
		t.Fatalf("float got=%v, want=%v (tol=%v)", got, want, tol)
	}
}

func TestExecuteRun_StopHooksAndBoundarySteers(t *testing.T) {
	t.Parallel()

	spec := testkit.Spec("anthropic", model.WireAPIAnthropicMessages, "claude-sonnet-4-5")

	t.Run("queued_run_drain_steers_before_step_and_before_run_end_continue", func(t *testing.T) {
		t.Parallel()
		prov := model.NewReplayProvider([]model.ReplayTurn{
			turnEvents(model.StopReasonStop, nil, testkit.TextBlock("step1-reply")),
			turnEvents(model.StopReasonStop, nil, testkit.TextBlock("step2-reply")),
			turnEvents(model.StopReasonStop, nil, testkit.TextBlock("step3-final")),
		})
		var (
			stepHookCalls int
			endHookCalls  int
		)
		hook := hookStub{
			beforeStepFn: func(_ context.Context, info core.StepHookContext) (core.LoopDecision, error) {
				stepHookCalls++
				if info.StepNo == 1 {
					return core.ContinueWithPromptDecision("layer4-soft-hint"), nil
				}
				return core.ProceedDecision(), nil
			},
			beforeRunEndFn: func(_ context.Context, info core.RunEndHookContext) (core.LoopDecision, error) {
				endHookCalls++
				if endHookCalls == 1 && info.StepNo == 1 {
					return core.ContinueWithPromptDecision("verify one more detail"), nil
				}
				return core.ProceedDecision(), nil
			},
		}

		rt := newTestRuntime(t,
			core.WithDefaultModel("anthropic/claude-sonnet-4-5"),
			core.WithModelSpec("anthropic/claude-sonnet-4-5", spec),
			core.WithProvider("anthropic", prov),
			core.WithLoopHooks(hook),
		)
		sess, run := seedLoopSessionAndRun(t, rt, "", store.RunStatusQueued, "initial question")
		ctx := context.Background()

		steer1, _, err := rt.Store().EnqueueEvent(ctx, store.InboxEvent{
			IdempotencyKey: "steer-entry", SessionID: sess.ID, Type: "steer", Payload: []byte(`{"text":"entry steer"}`),
		})
		if err != nil {
			t.Fatal(err)
		}
		steerBoundary, _, err := rt.Store().EnqueueEvent(ctx, store.InboxEvent{
			IdempotencyKey: "steer-boundary", SessionID: sess.ID, Type: "steer", Payload: []byte(`{"text":"boundary steer"}`),
		})
		if err != nil {
			t.Fatal(err)
		}

		sub, err := rt.Events().Subscribe(ctx, core.SubscribeOptions{SessionID: sess.ID})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = sub.Close() })

		var drainRound int
		var finalizeCalls int
		out, err := rt.ExecuteRun(ctx, run, core.RunExecOptions{
			DrainSteers: func() []core.SteerInput {
				drainRound++
				if drainRound == 1 {
					return []core.SteerInput{{EventID: steer1.ID, Text: "entry steer"}}
				}
				return nil
			},
			TryBeginFinalize: func() ([]core.SteerInput, bool) {
				finalizeCalls++
				if finalizeCalls == 1 {
					return []core.SteerInput{{EventID: steerBoundary.ID, Blocks: []model.ContentBlock{testkit.TextBlock("boundary steer")}}}, false
				}
				return nil, true
			},
		})
		if err != nil {
			t.Fatalf("ExecuteRun: %v", err)
		}
		if out.Status != store.RunStatusCompleted || out.StopReason != model.StopReasonStop || out.CurrentStep != 3 {
			t.Fatalf("final run = %+v, want completed stop at step 3", out)
		}
		if stepHookCalls != 3 || endHookCalls != 3 || finalizeCalls != 2 {
			t.Fatalf("hook counts step=%d end=%d finalize=%d, want 3/3/2", stepHookCalls, endHookCalls, finalizeCalls)
		}

		// Verify Layer 4 prompt appeared only in step 1 request and was never persisted to messages.
		calls := prov.Calls()
		if len(calls) != 3 {
			t.Fatalf("provider calls = %d, want 3", len(calls))
		}
		step1Last := calls[0].Request.Messages[len(calls[0].Request.Messages)-1]
		if step1Last.Role != model.RoleUser || step1Last.Content[0].Text != "layer4-soft-hint" {
			t.Fatalf("step 1 tail message = %+v, want layer4-soft-hint", step1Last)
		}

		msgs, err := rt.Store().ListMessages(ctx, sess.ID)
		if err != nil {
			t.Fatal(err)
		}
		// Expected persisted messages:
		// seq1: seed user, seq2: entry steer, seq3: step1-reply, seq4: beforeRunEnd prompt,
		// seq5: step2-reply, seq6: boundary steer, seq7: step3-final.
		if len(msgs) != 7 {
			t.Fatalf("persisted message count = %d, want 7", len(msgs))
		}
		for _, m := range msgs {
			if len(m.Content) > 0 && m.Content[0].Text == "layer4-soft-hint" {
				t.Fatal("Layer 4 soft hint unexpectedly persisted to SQLite messages")
			}
		}

		for _, key := range []string{steer1.IdempotencyKey, steerBoundary.IdempotencyKey} {
			ev, err := rt.Store().GetEvent(ctx, key)
			if err != nil || ev.Status != store.InboxEventStatusClaimed || ev.RunID != out.ID {
				t.Fatalf("inbox event %s = (%+v, %v), want claimed by %s", key, ev, err, out.ID)
			}
		}

		events := drainSubEvents(sub)
		if len(events) == 0 {
			t.Fatal("expected emitted EventBus events")
		}
		assertRunEventPayload(t, events[0], core.EventRunStarted, store.RunStatusRunning)
		assertRunEventPayload(t, events[len(events)-1], core.EventRunFinished, store.RunStatusCompleted)
	})

	t.Run("model_precedence_and_stop_post_drain_and_false_finalize", func(t *testing.T) {
		t.Parallel()
		provSession := model.NewReplayProvider([]model.ReplayTurn{
			turnEvents(model.StopReasonStop, nil, testkit.TextBlock("from-session-model")),
		})
		provOverride := model.NewReplayProvider([]model.ReplayTurn{
			turnEvents(model.StopReasonStop, nil, testkit.TextBlock("first")),
			turnEvents(model.StopReasonStop, nil, testkit.TextBlock("second")),
			turnEvents(model.StopReasonStop, nil, testkit.TextBlock("third")),
		})
		rt := newTestRuntime(t,
			core.WithDefaultModel("default-p/m"),
			core.WithProvider("sess-p", provSession),
			core.WithProvider("override-p", provOverride),
		)
		if gotSpec, _, err := rt.ResolveProvider("sess-p/m1"); err != nil || gotSpec.Provider != "sess-p" {
			t.Fatalf("ResolveProvider = (%+v, %v)", gotSpec, err)
		}

		_, runA := seedLoopSessionAndRun(t, rt, "sess-p/m1", store.RunStatusRunning, "hi")
		outA, err := rt.ExecuteRun(context.Background(), runA, core.RunExecOptions{})
		if err != nil || outA.Status != store.RunStatusCompleted {
			t.Fatalf("runA = (%+v, %v)", outA, err)
		}

		_, runB := seedLoopSessionAndRun(t, rt, "sess-p/m1", store.RunStatusRunning, "hi")
		var postDrainCount, finalizeAttempts int
		outB, err := rt.ExecuteRun(context.Background(), runB, core.RunExecOptions{
			ModelRef: "override-p/m2",
			DrainSteers: func() []core.SteerInput {
				postDrainCount++
				if postDrainCount == 2 {
					return []core.SteerInput{{Text: "follow-up from post-stop drain"}}
				}
				return nil
			},
			TryBeginFinalize: func() ([]core.SteerInput, bool) {
				finalizeAttempts++
				return nil, finalizeAttempts >= 2
			},
		})
		if err != nil || outB.Status != store.RunStatusCompleted || outB.CurrentStep != 3 {
			t.Fatalf("runB = (%+v, %v), want completed at step 3", outB, err)
		}
	})

	t.Run("hooks_halt_error_invalid_decision_and_max_steps_fail_run", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name     string
			maxSteps int
			hooks    []core.LoopHook
			turns    []model.ReplayTurn
			wantMsg  string
		}{
			{name: "before_step_halt", maxSteps: 4, hooks: []core.LoopHook{beforeStepHook(func(context.Context, core.StepHookContext) (core.LoopDecision, error) {
				return core.HaltDecision("doom loop tripped"), nil
			})}, wantMsg: "doom loop tripped"},
			{name: "before_step_error", maxSteps: 4, hooks: []core.LoopHook{beforeStepHook(func(context.Context, core.StepHookContext) (core.LoopDecision, error) {
				return core.LoopDecision{}, errors.New("hook exploded")
			})}, wantMsg: "hook exploded"},
			{name: "before_step_invalid_decision", maxSteps: 4, hooks: []core.LoopHook{beforeStepHook(func(context.Context, core.StepHookContext) (core.LoopDecision, error) {
				return core.LoopDecision{Kind: "bogus"}, nil
			})}, wantMsg: "invalid decision"},
			{name: "before_run_end_halt", maxSteps: 4, hooks: []core.LoopHook{beforeRunEndHook(func(context.Context, core.RunEndHookContext) (core.LoopDecision, error) {
				return core.HaltDecision("blocked on end"), nil
			})}, turns: []model.ReplayTurn{turnEvents(model.StopReasonStop, nil, testkit.TextBlock("done"))}, wantMsg: "blocked on end"},
			{name: "before_run_end_error", maxSteps: 4, hooks: []core.LoopHook{beforeRunEndHook(func(context.Context, core.RunEndHookContext) (core.LoopDecision, error) {
				return core.LoopDecision{}, errors.New("end hook exploded")
			})}, turns: []model.ReplayTurn{turnEvents(model.StopReasonStop, nil, testkit.TextBlock("done"))}, wantMsg: "end hook exploded"},
			{name: "before_run_end_invalid_decision", maxSteps: 4, hooks: []core.LoopHook{beforeRunEndHook(func(context.Context, core.RunEndHookContext) (core.LoopDecision, error) {
				return core.LoopDecision{Kind: "bogus"}, nil
			})}, turns: []model.ReplayTurn{turnEvents(model.StopReasonStop, nil, testkit.TextBlock("done"))}, wantMsg: "invalid decision"},
			{name: "before_run_end_empty_prompt", maxSteps: 4, hooks: []core.LoopHook{beforeRunEndHook(func(context.Context, core.RunEndHookContext) (core.LoopDecision, error) {
				return core.ContinueWithPromptDecision("   "), nil
			})}, turns: []model.ReplayTurn{turnEvents(model.StopReasonStop, nil, testkit.TextBlock("done"))}, wantMsg: "empty continue_with_prompt"},
			{name: "max_steps_exceeded_via_before_run_end_continue", maxSteps: 1, hooks: []core.LoopHook{beforeRunEndHook(func(context.Context, core.RunEndHookContext) (core.LoopDecision, error) {
				return core.ContinueWithPromptDecision("try another step"), nil
			})}, turns: []model.ReplayTurn{turnEvents(model.StopReasonStop, nil, testkit.TextBlock("step1"))}, wantMsg: "max steps exceeded"},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				rt := newTestRuntime(t,
					core.WithDefaultModel("p/m"),
					core.WithMaxSteps(tc.maxSteps),
					core.WithProvider("p", model.NewReplayProvider(tc.turns)),
					core.WithLoopHooks(tc.hooks...),
				)
				sess, run := seedLoopSessionAndRun(t, rt, "", store.RunStatusRunning, "go")
				pendingSteer, _, err := rt.Store().EnqueueEvent(context.Background(), store.InboxEvent{
					IdempotencyKey: "pending-steer-" + tc.name, SessionID: sess.ID, Type: "steer", Payload: []byte(`{"text":"ignored"}`),
				})
				if err != nil {
					t.Fatal(err)
				}

				out, err := rt.ExecuteRun(context.Background(), run, core.RunExecOptions{})
				if err != nil {
					t.Fatalf("ExecuteRun: %v", err)
				}
				if out.Status != store.RunStatusFailed || !strings.Contains(out.ErrorMessage, tc.wantMsg) {
					t.Fatalf("run = %+v, want failed containing %q", out, tc.wantMsg)
				}
				ev, err := rt.Store().GetEvent(context.Background(), pendingSteer.IdempotencyKey)
				if err != nil || ev.Status != store.InboxEventStatusDiscarded {
					t.Fatalf("pending steer after failure = (%+v, %v), want discarded", ev, err)
				}
			})
		}
	})
}

func TestExecuteRun_LengthTruncationInvariant1(t *testing.T) {
	t.Parallel()

	t.Run("truncated_tool_use_zero_execution_and_recovers_next_step", func(t *testing.T) {
		t.Parallel()
		readTool := &countTool{name: "read", sideEffect: tool.SideEffectReadOnly}
		prov := model.NewReplayProvider([]model.ReplayTurn{
			turnEvents(
				model.StopReasonLength, nil,
				testkit.TextBlock("partial plan"),
				testkit.ToolUseBlock("call_1", "read", `{"path":"a.go"}`),
				testkit.ToolUseBlock("call_2", "read", `{"path":"b.go"}`),
			),
			turnEvents(model.StopReasonStop, nil, testkit.TextBlock("recovered cleanly")),
		})

		rt := newTestRuntime(t,
			core.WithDefaultModel("anthropic/claude-sonnet-4-5"),
			core.WithProvider("anthropic", prov),
			core.WithTools(readTool),
		)
		sess, run := seedLoopSessionAndRun(t, rt, "", store.RunStatusRunning, "inspect files")

		out, err := rt.ExecuteRun(context.Background(), run, core.RunExecOptions{})
		if err != nil {
			t.Fatalf("ExecuteRun: %v", err)
		}
		if out.Status != store.RunStatusCompleted || out.CurrentStep != 2 {
			t.Fatalf("run = %+v, want completed at step 2", out)
		}
		if readTool.calls.Load() != 0 {
			t.Fatalf("Invariant #1 violated: tool executed %d times on length truncation", readTool.calls.Load())
		}
		if acts, err := rt.Store().ListActionsByRun(context.Background(), run.ID); err != nil || len(acts) != 0 {
			t.Fatalf("ListActionsByRun = (%d, %v), want 0 persisted actions on truncated step", len(acts), err)
		}

		msgs, err := rt.Store().ListMessages(context.Background(), sess.ID)
		if err != nil || len(msgs) != 4 {
			t.Fatalf("ListMessages = (%d, %v), want 4", len(msgs), err)
		}
		if msgs[1].Role != model.RoleAssistant || msgs[1].StopReason != model.StopReasonLength {
			t.Fatalf("msg[1] = %+v, want assistant length", msgs[1])
		}
		if msgs[2].Role != model.RoleToolResult || len(msgs[2].Content) != 2 {
			t.Fatalf("msg[2] = %+v, want RoleToolResult with 2 synthetic error blocks", msgs[2])
		}
		for idx, wantID := range []string{"call_1", "call_2"} {
			blk := msgs[2].Content[idx]
			if blk.Type != model.BlockTypeToolResult || blk.ToolUseID != wantID || !blk.IsError || !strings.Contains(blk.ToolOutput, "max_tokens") {
				t.Fatalf("synthetic block[%d] = %+v, want error tool_result for %s", idx, blk, wantID)
			}
		}
		// Step 2 request must contain the synthetic RoleToolResult before the model recovers.
		step2Msgs := prov.Calls()[1].Request.Messages
		if step2Msgs[len(step2Msgs)-1].Role != model.RoleToolResult {
			t.Fatalf("step 2 tail message role = %q, want tool_result", step2Msgs[len(step2Msgs)-1].Role)
		}
	})

	t.Run("truncated_tool_use_at_max_steps_fails_and_keeps_fork_valid", func(t *testing.T) {
		t.Parallel()
		writeTool := &countTool{name: "write", sideEffect: tool.SideEffectMutating}
		prov := model.NewReplayProvider([]model.ReplayTurn{
			turnEvents(model.StopReasonLength, nil, testkit.ToolUseBlock("call_x", "write", `{}`)),
		})
		rt := newTestRuntime(t,
			core.WithDefaultModel("p/m"), core.WithMaxSteps(1),
			core.WithProvider("p", prov), core.WithTools(writeTool),
		)
		sess, run := seedLoopSessionAndRun(t, rt, "", store.RunStatusRunning, "write")
		out, err := rt.ExecuteRun(context.Background(), run, core.RunExecOptions{})
		if err != nil {
			t.Fatalf("ExecuteRun: %v", err)
		}
		if out.Status != store.RunStatusFailed || out.StopReason != model.StopReasonLength || writeTool.calls.Load() != 0 {
			t.Fatalf("run = %+v (toolCalls=%d), want failed/length with 0 tool calls", out, writeTool.calls.Load())
		}
		// Synthetic tool_result keeps history balanced so ForkSession at step 1 remains valid.
		forked, err := rt.ForkSession(context.Background(), core.ForkRequest{
			SourceSessionID: sess.ID, RunID: out.ID, StepNo: 1,
		})
		if err != nil || forked.ForkedUpToSeq != 3 {
			t.Fatalf("ForkSession after truncated tool_use max steps = (%+v, %v), want up_to_seq=3", forked, err)
		}
	})

	t.Run("pure_text_length_continues_and_never_marks_completed_at_max_steps", func(t *testing.T) {
		t.Parallel()
		provRecover := model.NewReplayProvider([]model.ReplayTurn{
			turnEvents(model.StopReasonLength, nil, testkit.TextBlock("part 1")),
			turnEvents(model.StopReasonStop, nil, testkit.TextBlock("part 2")),
		})
		rt := newTestRuntime(t, core.WithDefaultModel("p/m"), core.WithMaxSteps(3), core.WithProvider("p", provRecover))
		_, run1 := seedLoopSessionAndRun(t, rt, "", store.RunStatusRunning, "essay")
		out1, err := rt.ExecuteRun(context.Background(), run1, core.RunExecOptions{})
		if err != nil || out1.Status != store.RunStatusCompleted || out1.CurrentStep != 2 {
			t.Fatalf("recovered text length run = (%+v, %v), want completed at step 2", out1, err)
		}

		provAllLength := model.NewReplayProvider([]model.ReplayTurn{
			turnEvents(model.StopReasonLength, nil, testkit.TextBlock("part 1")),
			turnEvents(model.StopReasonLength, nil, testkit.TextBlock("part 2")),
		})
		rt2 := newTestRuntime(t, core.WithDefaultModel("p/m"), core.WithMaxSteps(2), core.WithProvider("p", provAllLength))
		_, run2 := seedLoopSessionAndRun(t, rt2, "", store.RunStatusRunning, "essay")
		out2, err := rt2.ExecuteRun(context.Background(), run2, core.RunExecOptions{})
		if err != nil {
			t.Fatalf("ExecuteRun: %v", err)
		}
		if out2.Status != store.RunStatusFailed || out2.StopReason != model.StopReasonLength || out2.CurrentStep != 2 {
			t.Fatalf("continuous length run = %+v, want failed/length at step 2 (never completed)", out2)
		}
	})
}

func TestExecuteRun_ToolUseLoopAndRecoverableOutputs(t *testing.T) {
	t.Parallel()

	t.Run("multi_tool_policy_block_blob_roundtrip_and_fork", func(t *testing.T) {
		t.Parallel()
		const tailToken = "END-OF-LARGE-OUTPUT-999"
		bigOutput := strings.Repeat("X", core.DefaultInlineActionResultBytes+1024) + tailToken

		readSmall := &countTool{name: "read_small", sideEffect: tool.SideEffectReadOnly}
		readLarge := &countTool{
			name: "read_large", sideEffect: tool.SideEffectReadOnly,
			execFn: func(context.Context, tool.Call) (tool.Result, error) {
				return tool.Result{Output: bigOutput, Metadata: map[string]string{"src": "disk"}}, nil
			},
		}
		deniedTool := &countTool{name: "danger_op", sideEffect: tool.SideEffectMutating}

		policy := tool.PolicyHookFunc(func(_ context.Context, req tool.PolicyRequest) (tool.PolicyDecision, error) {
			if req.Call.ToolName == "danger_op" {
				return tool.DenyDecision("blocked by test policy"), nil
			}
			return tool.AllowDecision(), nil
		})

		prov := model.NewReplayProvider([]model.ReplayTurn{
			turnEvents(model.StopReasonToolUse, nil,
				testkit.ToolUseBlock("c_small", "read_small", `{"n":1}`),
				testkit.ToolUseBlock("c_large", "read_large", `{"n":2}`),
				testkit.ToolUseBlock("c_deny", "danger_op", `{}`),
			),
			turnEvents(model.StopReasonStop, nil, testkit.TextBlock("all handled")),
		})

		rt := newTestRuntime(t,
			core.WithDefaultModel("p/m"),
			core.WithProvider("p", prov),
			core.WithTools(readSmall, readLarge, deniedTool),
			core.WithPolicyHooks(policy),
		)
		sess, run := seedLoopSessionAndRun(t, rt, "", store.RunStatusRunning, "run tools")
		sub, err := rt.Events().Subscribe(context.Background(), core.SubscribeOptions{SessionID: sess.ID, BufferSize: 64})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = sub.Close() })

		out, err := rt.ExecuteRun(context.Background(), run, core.RunExecOptions{})
		if err != nil {
			t.Fatalf("ExecuteRun: %v", err)
		}
		if out.Status != store.RunStatusCompleted || out.CurrentStep != 2 {
			t.Fatalf("run = %+v, want completed at step 2", out)
		}
		if readSmall.calls.Load() != 1 || readLarge.calls.Load() != 1 || deniedTool.calls.Load() != 0 {
			t.Fatalf("tool calls = (%d, %d, %d), want (1, 1, 0)", readSmall.calls.Load(), readLarge.calls.Load(), deniedTool.calls.Load())
		}

		// Verify persisted actions and blob recovery match full RoleToolResult blocks.
		acts, err := rt.Store().ListActionsByRun(context.Background(), out.ID)
		if err != nil || len(acts) != 3 {
			t.Fatalf("ListActionsByRun = (%d, %v), want 3", len(acts), err)
		}
		if acts[0].State != store.ActionStateAccepted || acts[1].State != store.ActionStateAccepted || acts[2].State != store.ActionStateBlocked {
			t.Fatalf("action states = (%s, %s, %s)", acts[0].State, acts[1].State, acts[2].State)
		}
		blobsDir := filepath.Join(rt.HomeDir(), "blobs")
		rebuiltLarge, err := core.RebuildToolResultBlock(acts[1], blobsDir)
		if err != nil || rebuiltLarge.ToolOutput != bigOutput {
			t.Fatalf("RebuildToolResultBlock(large) len=%d err=%v, want len=%d", len(rebuiltLarge.ToolOutput), err, len(bigOutput))
		}

		msgs, err := rt.Store().ListMessages(context.Background(), sess.ID)
		if err != nil || len(msgs) != 4 {
			t.Fatalf("ListMessages = (%d, %v), want 4", len(msgs), err)
		}
		trMsg := msgs[2]
		if trMsg.Role != model.RoleToolResult || len(trMsg.Content) != 3 {
			t.Fatalf("tool_result msg = %+v", trMsg)
		}
		if trMsg.Content[1].ToolOutput != bigOutput || !trMsg.Content[2].IsError {
			t.Fatalf("tool_result blocks lost full output or error flag")
		}

		forkedStep1, err := rt.ForkSession(context.Background(), core.ForkRequest{
			SourceSessionID: sess.ID, RunID: out.ID, StepNo: 1,
		})
		if err != nil || forkedStep1.ForkedUpToSeq != 3 {
			t.Fatalf("ForkSession(step 1) = (%+v, %v), want up_to_seq=3", forkedStep1, err)
		}

		var sawPendingAction, sawFinished bool
		for _, ev := range drainSubEvents(sub) {
			if ev.Type == core.EventActionUpdated {
				var data core.ActionEventData
				if err := json.Unmarshal(ev.Data, &data); err == nil && data.State == store.ActionStatePending {
					sawPendingAction = true
				}
			}
			if ev.Type == core.EventRunFinished {
				sawFinished = true
			}
		}
		if !sawPendingAction || !sawFinished {
			t.Fatalf("missing events: sawPendingAction=%v sawFinished=%v", sawPendingAction, sawFinished)
		}
	})

	t.Run("toolUse_invalid_cases_fail_cleanly", func(t *testing.T) {
		t.Parallel()
		provNoBlocks := model.NewReplayProvider([]model.ReplayTurn{
			turnEvents(model.StopReasonToolUse, nil, testkit.TextBlock("no tool here")),
		})
		rt1 := newTestRuntime(t, core.WithDefaultModel("p/m"), core.WithProvider("p", provNoBlocks))
		_, run1 := seedLoopSessionAndRun(t, rt1, "", store.RunStatusRunning, "go")
		out1, err := rt1.ExecuteRun(context.Background(), run1, core.RunExecOptions{})
		if err != nil || out1.Status != store.RunStatusFailed || out1.StopReason != model.StopReasonError {
			t.Fatalf("empty toolUse run = (%+v, %v), want failed/error", out1, err)
		}

		// Malformed tool_use missing ToolName fails PrepareStepActions cleanly.
		provBadTool := model.NewReplayProvider([]model.ReplayTurn{
			turnEvents(model.StopReasonToolUse, nil, testkit.ToolUseBlock("c_bad", "", `{}`)),
		})
		rt2 := newTestRuntime(t, core.WithDefaultModel("p/m"), core.WithProvider("p", provBadTool))
		_, run2 := seedLoopSessionAndRun(t, rt2, "", store.RunStatusRunning, "go")
		out2, err := rt2.ExecuteRun(context.Background(), run2, core.RunExecOptions{})
		if err != nil || out2.Status != store.RunStatusFailed || !strings.Contains(out2.ErrorMessage, "prepare step actions") {
			t.Fatalf("malformed toolUse run = (%+v, %v), want failed/prepare step actions", out2, err)
		}
	})
}

func TestExecuteRun_TerminalBranchesCostAndEpochFence(t *testing.T) {
	t.Parallel()

	t.Run("aborted_provider_and_ctx_cancel_stream_and_tool_discard_pending_steers", func(t *testing.T) {
		t.Parallel()
		// 1. Provider emits StopReasonAborted directly.
		provAbort := model.NewReplayProvider([]model.ReplayTurn{
			{Events: []model.StreamEvent{
				{Type: model.StreamEventTextDelta, Delta: "partial"},
				{Type: model.StreamEventDone, StopReason: model.StopReasonAborted, Error: "upstream aborted"},
			}},
		})
		rt1 := newTestRuntime(t, core.WithDefaultModel("p/m"), core.WithProvider("p", provAbort))
		sess1, run1 := seedLoopSessionAndRun(t, rt1, "", store.RunStatusRunning, "go")
		if _, _, err := rt1.Store().EnqueueEvent(context.Background(), store.InboxEvent{
			IdempotencyKey: "discard-on-provider-abort", SessionID: sess1.ID, Type: "steer", Payload: []byte(`{"text":"stale"}`),
		}); err != nil {
			t.Fatal(err)
		}
		out1, err := rt1.ExecuteRun(context.Background(), run1, core.RunExecOptions{})
		if err != nil || out1.Status != store.RunStatusAborted || out1.StopReason != model.StopReasonAborted {
			t.Fatalf("provider abort run = (%+v, %v), want aborted", out1, err)
		}
		if claimed, err := rt1.Store().ClaimNextRunnableSession(context.Background(), "full"); err != nil || claimed != nil {
			t.Fatalf("ClaimNextRunnableSession after abort = (%+v, %v), want nil", claimed, err)
		}

		// 2. Context canceled mid-stream.
		streamProv := &blockingStreamProvider{name: "blocking", started: make(chan struct{}), release: make(chan struct{})}
		rt2 := newTestRuntime(t, core.WithDefaultModel("p/m"), core.WithProvider("p", streamProv))
		_, run2 := seedLoopSessionAndRun(t, rt2, "", store.RunStatusRunning, "go")
		ctx2, cancel2 := context.WithCancel(context.Background())
		defer cancel2()

		done2 := make(chan store.Run, 1)
		go func() {
			out, execErr := rt2.ExecuteRun(ctx2, run2, core.RunExecOptions{})
			if execErr != nil {
				t.Errorf("ExecuteRun mid-stream cancel err: %v", execErr)
			}
			done2 <- out
		}()
		<-streamProv.started
		cancel2()
		out2 := <-done2
		if out2.Status != store.RunStatusAborted || out2.StopReason != model.StopReasonAborted {
			t.Fatalf("mid-stream cancel run = %+v, want aborted", out2)
		}
		persisted2, err := rt2.Store().GetRun(context.Background(), run2.ID)
		if err != nil || persisted2.Status != store.RunStatusAborted {
			t.Fatalf("persisted run2 = (%+v, %v), want aborted", persisted2, err)
		}

		// 3. Context canceled mid-tool execution.
		toolStarted := make(chan struct{})
		slowTool := &countTool{
			name: "slow_tool", sideEffect: tool.SideEffectMutating,
			execFn: func(ctx context.Context, _ tool.Call) (tool.Result, error) {
				close(toolStarted)
				<-ctx.Done()
				return tool.Result{}, ctx.Err()
			},
		}
		prov3 := model.NewReplayProvider([]model.ReplayTurn{
			turnEvents(model.StopReasonToolUse, nil, testkit.ToolUseBlock("c1", "slow_tool", `{}`)),
		})
		rt3 := newTestRuntime(t, core.WithDefaultModel("p/m"), core.WithProvider("p", prov3), core.WithTools(slowTool))
		_, run3 := seedLoopSessionAndRun(t, rt3, "", store.RunStatusRunning, "run slow")
		ctx3, cancel3 := context.WithCancel(context.Background())
		defer cancel3()

		done3 := make(chan store.Run, 1)
		go func() {
			out, execErr := rt3.ExecuteRun(ctx3, run3, core.RunExecOptions{})
			if execErr != nil {
				t.Errorf("ExecuteRun mid-tool cancel err: %v", execErr)
			}
			done3 <- out
		}()
		<-toolStarted
		cancel3()
		out3 := <-done3
		if out3.Status != store.RunStatusAborted || out3.StopReason != model.StopReasonAborted {
			t.Fatalf("mid-tool cancel run = %+v, want aborted", out3)
		}
	})

	t.Run("error_branch_and_resolve_failure_persist_failed_and_emit_event", func(t *testing.T) {
		t.Parallel()
		provErr := model.NewReplayProvider([]model.ReplayTurn{{
			Events: []model.StreamEvent{{Type: model.StreamEventError, Error: "rate limited upstream"}},
		}})
		rt := newTestRuntime(t, core.WithDefaultModel("p/m"), core.WithProvider("p", provErr))
		sess, run := seedLoopSessionAndRun(t, rt, "", store.RunStatusRunning, "go")
		sub, err := rt.Events().Subscribe(context.Background(), core.SubscribeOptions{SessionID: sess.ID})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = sub.Close() })

		out, err := rt.ExecuteRun(context.Background(), run, core.RunExecOptions{})
		if err != nil {
			t.Fatalf("ExecuteRun: %v", err)
		}
		if out.Status != store.RunStatusFailed || out.StopReason != model.StopReasonError || !strings.Contains(out.ErrorMessage, "rate limited upstream") {
			t.Fatalf("error run = %+v, want failed/error", out)
		}
		events := drainSubEvents(sub)
		assertRunEventPayload(t, events[len(events)-1], core.EventRunFinished, store.RunStatusFailed)

		// Missing model reference and invalid ToolProfile fail cleanly into RunStatusFailed.
		_, runMissing := seedLoopSessionAndRun(t, rt, "", store.RunStatusRunning, "go")
		outMissing, err := rt.ExecuteRun(context.Background(), runMissing, core.RunExecOptions{ModelRef: "unknown/model"})
		if err != nil || outMissing.Status != store.RunStatusFailed || !strings.Contains(outMissing.ErrorMessage, "not found") {
			t.Fatalf("missing model run = (%+v, %v), want failed with not found", outMissing, err)
		}
		sessBadProf, err := rt.Store().CreateSession(context.Background(), store.Session{Title: "bad-prof"})
		if err != nil {
			t.Fatal(err)
		}
		runBadProf, err := rt.Store().CreateRun(context.Background(), store.Run{
			SessionID: sessBadProf.ID, ToolProfile: "invalid_profile", Status: store.RunStatusRunning,
		})
		if err != nil {
			t.Fatal(err)
		}
		outBadProf, err := rt.ExecuteRun(context.Background(), runBadProf, core.RunExecOptions{})
		if err != nil || outBadProf.Status != store.RunStatusFailed || !strings.Contains(outBadProf.ErrorMessage, "profile") {
			t.Fatalf("invalid profile run = (%+v, %v), want failed with profile error", outBadProf, err)
		}
	})

	t.Run("pricing_unknown_null_cost_vs_configured_exact_5_bucket_accumulation", func(t *testing.T) {
		t.Parallel()
		// 1. Unknown pricing -> messages.cost_usd IS NULL and Run.UsageTotal.Cost.Status == unknown.
		uUnknown := testkit.UsageWithCache(1000, 500, 0, 200, 0)
		provUnknown := model.NewReplayProvider([]model.ReplayTurn{
			turnEvents(model.StopReasonStop, uUnknown, testkit.TextBlock("no price")),
		})
		rt1 := newTestRuntime(t,
			core.WithDefaultModel("noprice/m1"),
			core.WithModelSpec("noprice/m1", testkit.Spec("noprice", model.WireAPIOpenAICompletions, "m1")),
			core.WithProvider("noprice", provUnknown),
		)
		sess1, run1 := seedLoopSessionAndRun(t, rt1, "", store.RunStatusRunning, "hi")
		sub1, err := rt1.Events().Subscribe(context.Background(), core.SubscribeOptions{SessionID: sess1.ID})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = sub1.Close() })

		out1, err := rt1.ExecuteRun(context.Background(), run1, core.RunExecOptions{})
		if err != nil {
			t.Fatalf("ExecuteRun(unknown price): %v", err)
		}
		if out1.UsageTotal.Cost.Status != model.CostStatusUnknown || out1.UsageTotal.Cost.CostUSD != nil {
			t.Fatalf("UsageTotal.Cost = %+v, want unknown with nil CostUSD", out1.UsageTotal.Cost)
		}
		var rawCost sql.NullFloat64
		var rawStatus string
		if err := rt1.Store().DB().QueryRow(
			`SELECT cost_usd, cost_status FROM messages WHERE run_id = ? AND role = 'assistant'`, out1.ID,
		).Scan(&rawCost, &rawStatus); err != nil {
			t.Fatal(err)
		}
		if rawCost.Valid || rawStatus != string(model.CostStatusUnknown) {
			t.Fatalf("SQLite assistant cost = (%+v, %q), want NULL / unknown", rawCost, rawStatus)
		}
		var sawNullCostEvent bool
		for _, ev := range drainSubEvents(sub1) {
			if ev.Type != core.EventMessageAppended {
				continue
			}
			var decoded map[string]any
			if err := json.Unmarshal(ev.Data, &decoded); err != nil {
				t.Fatal(err)
			}
			if decoded["role"] == string(model.RoleAssistant) {
				costObj := decoded["cost"].(map[string]any)
				if costObj["cost_usd"] == nil && costObj["status"] == string(model.CostStatusUnknown) {
					sawNullCostEvent = true
				}
			}
		}
		if !sawNullCostEvent {
			t.Fatal("expected EventMessageAppended JSON with cost_usd: null")
		}

		// 2. Configured 5-bucket pricing across toolUse + stop accumulates exact USD & hit rate.
		pricedSpec := testkit.Spec("anthropic", model.WireAPIAnthropicMessages, "claude-sonnet-4-5")
		pricedSpec.Pricing = testkit.WithReasoningRate(
			testkit.Pricing(model.PricingSourceConfigured, 3.0, 0.3, 3.75, 15.0),
			20.0,
		)
		u1 := testkit.UsageWithCache(100_000, 900_000, 0, 10_000, 5_000) // $0.30 + $0.27 + $0.15 + $0.10 = $0.82
		u2 := testkit.UsageWithCache(200_000, 800_000, 0, 20_000, 0)     // $0.60 + $0.24 + $0.30 = $1.14 -> total $1.96
		pingTool := &countTool{name: "ping", sideEffect: tool.SideEffectReadOnly}
		provPriced := model.NewReplayProvider([]model.ReplayTurn{
			turnEvents(model.StopReasonToolUse, u1, testkit.ToolUseBlock("p1", "ping", `{}`)),
			turnEvents(model.StopReasonStop, u2, testkit.TextBlock("done")),
		})
		rt2 := newTestRuntime(t,
			core.WithDefaultModel("anthropic/claude-sonnet-4-5"),
			core.WithModelSpec("anthropic/claude-sonnet-4-5", pricedSpec),
			core.WithProvider("anthropic", provPriced),
			core.WithTools(pingTool),
		)
		_, run2 := seedLoopSessionAndRun(t, rt2, "", store.RunStatusRunning, "cost test")
		out2, err := rt2.ExecuteRun(context.Background(), run2, core.RunExecOptions{})
		if err != nil {
			t.Fatalf("ExecuteRun(priced): %v", err)
		}
		if out2.UsageTotal.Cost.Status != model.CostStatusExact || out2.UsageTotal.Cost.CostUSD == nil {
			t.Fatalf("UsageTotal.Cost = %+v, want exact", out2.UsageTotal.Cost)
		}
		assertFiniteNear(t, *out2.UsageTotal.Cost.CostUSD, 1.96, 1e-9)
		if out2.UsageTotal.MainCacheHitRate == nil {
			t.Fatal("expected non-nil MainCacheHitRate")
		}
		assertFiniteNear(t, *out2.UsageTotal.MainCacheHitRate, 0.85, 1e-9)
	})

	t.Run("stale_epoch_stops_immediately_without_overwriting_db", func(t *testing.T) {
		t.Parallel()
		rt := newTestRuntime(t, core.WithDefaultModel("p/m"))
		var runID string
		stealLeaseTool := &countTool{
			name: "steal", sideEffect: tool.SideEffectReadOnly,
			execFn: func(ctx context.Context, _ tool.Call) (tool.Result, error) {
				// Simulate another worker taking over lease epoch 1 -> 2 mid-execution.
				if _, err := rt.Store().AcquireRunLease(ctx, runID, 1); err != nil {
					return tool.Result{}, err
				}
				return tool.Result{Output: "after-steal"}, nil
			},
		}
		prov := model.NewReplayProvider([]model.ReplayTurn{
			turnEvents(model.StopReasonToolUse, nil, testkit.ToolUseBlock("c1", "steal", `{}`)),
		})
		rtWithTool := newTestRuntime(t,
			core.WithStore(rt.Store()),
			core.WithDefaultModel("p/m"),
			core.WithProvider("p", prov),
			core.WithTools(stealLeaseTool),
		)
		_, run := seedLoopSessionAndRun(t, rtWithTool, "", store.RunStatusRunning, "go")
		runID = run.ID

		_, err := rtWithTool.ExecuteRun(context.Background(), run, core.RunExecOptions{})
		if !errors.Is(err, store.ErrStaleEpoch) {
			t.Fatalf("ExecuteRun under stolen epoch = %v, want store.ErrStaleEpoch", err)
		}
		current, err := rt.Store().GetRun(context.Background(), runID)
		if err != nil || current.Epoch != 2 || current.Status != store.RunStatusRunning {
			t.Fatalf("stale executor corrupted run state: (%+v, %v)", current, err)
		}

		// Also verify CommitRunStep rejects stale epoch when lease is stolen right before finalization.
		provStop := model.NewReplayProvider([]model.ReplayTurn{
			turnEvents(model.StopReasonStop, nil, testkit.TextBlock("done")),
		})
		var stopRunID string
		rtStop := newTestRuntime(t,
			core.WithStore(rt.Store()),
			core.WithDefaultModel("p/m"),
			core.WithProvider("p", provStop),
			core.WithLoopHooks(beforeRunEndHook(func(ctx context.Context, info core.RunEndHookContext) (core.LoopDecision, error) {
				if _, err := rt.Store().AcquireRunLease(ctx, stopRunID, info.Run.Epoch); err != nil {
					return core.LoopDecision{}, err
				}
				return core.ContinueWithPromptDecision("late prompt"), nil
			})),
		)
		_, stopRun := seedLoopSessionAndRun(t, rtStop, "", store.RunStatusRunning, "go")
		stopRunID = stopRun.ID
		if _, err := rtStop.ExecuteRun(context.Background(), stopRun, core.RunExecOptions{}); !errors.Is(err, store.ErrStaleEpoch) {
			t.Fatalf("ExecuteRun stale epoch on CommitRunStep = %v, want store.ErrStaleEpoch", err)
		}
	})

	t.Run("invalid_runs_and_closed_runtime_rejected", func(t *testing.T) {
		t.Parallel()
		rt := newTestRuntime(t)
		_, completedRun := seedLoopSessionAndRun(t, rt, "", store.RunStatusRunning, "done")
		completedRun, err := rt.Store().TransitionRunStatus(context.Background(), store.TransitionRunParams{
			RunID: completedRun.ID, ExpectedEpoch: completedRun.Epoch, ToStatus: store.RunStatusCompleted, StopReason: model.StopReasonStop,
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			name    string
			run     store.Run
			wantErr error
		}{
			{name: "empty_id", run: store.Run{SessionID: "s1", Status: store.RunStatusRunning, Epoch: 1}, wantErr: store.ErrInvalidInput},
			{name: "zero_epoch_running", run: store.Run{ID: "r1", SessionID: "s1", Status: store.RunStatusRunning, Epoch: 0}, wantErr: store.ErrInvalidInput},
			{name: "terminal_run", run: completedRun, wantErr: store.ErrInvalidTransition},
		} {
			if _, err := rt.ExecuteRun(context.Background(), tc.run, core.RunExecOptions{}); !errors.Is(err, tc.wantErr) {
				t.Fatalf("ExecuteRun(%s) = %v, want %v", tc.name, err, tc.wantErr)
			}
		}

		// Canceled queued run at entry transitions to aborted without acquiring lease.
		_, queuedRun := seedLoopSessionAndRun(t, rt, "", store.RunStatusQueued, "queued")
		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		outQueued, err := rt.ExecuteRun(canceledCtx, queuedRun, core.RunExecOptions{})
		if err != nil || outQueued.Status != store.RunStatusAborted {
			t.Fatalf("canceled queued run = (%+v, %v), want aborted", outQueued, err)
		}

		if err := rt.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := rt.ExecuteRun(context.Background(), store.Run{ID: "r1", SessionID: "s1", Status: store.RunStatusQueued}, core.RunExecOptions{}); !errors.Is(err, core.ErrRuntimeClosed) {
			t.Fatalf("closed runtime ExecuteRun = %v, want ErrRuntimeClosed", err)
		}
	})
}
