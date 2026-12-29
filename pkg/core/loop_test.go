package core_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/wax0629/eri/internal/testkit"
	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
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

type cancelOnDoneProvider struct {
	name   string
	events []model.StreamEvent
	onDone func()
}

func (p *cancelOnDoneProvider) Name() string { return p.name }

func (p *cancelOnDoneProvider) Stream(_ context.Context, _ *model.GenerateRequest) (<-chan model.StreamEvent, error) {
	ch := make(chan model.StreamEvent)
	go func() {
		defer close(ch)
		for _, ev := range p.events {
			ch <- ev.Clone()
		}
		if p.onDone != nil {
			p.onDone()
		}
	}()
	return ch, nil
}

type countTool struct {
	name       string
	sideEffect core.SideEffect
	calls      atomic.Int32
	execFn     func(context.Context, core.Call) (core.Result, error)
}

func (t *countTool) Name() string                { return t.name }
func (t *countTool) Description() string         { return t.name }
func (t *countTool) Schema() json.RawMessage     { return json.RawMessage(`{"type":"object"}`) }
func (t *countTool) SideEffect() core.SideEffect { return t.sideEffect }
func (t *countTool) Execute(ctx context.Context, call core.Call) (core.Result, error) {
	t.calls.Add(1)
	if t.execFn != nil {
		return t.execFn(ctx, call)
	}
	return core.Result{Output: t.name + "-ok"}, nil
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
					IdempotencyKey: "pending-steer-" + tc.name, SessionID: sess.ID, Type: "steer", RunID: run.ID, Payload: []byte(`{"text":"ignored"}`),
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
		readTool := &countTool{name: "read", sideEffect: core.SideEffectReadOnly}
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
		writeTool := &countTool{name: "write", sideEffect: core.SideEffectMutating}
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

		readSmall := &countTool{name: "read_small", sideEffect: core.SideEffectReadOnly}
		readLarge := &countTool{
			name: "read_large", sideEffect: core.SideEffectReadOnly,
			execFn: func(context.Context, core.Call) (core.Result, error) {
				return core.Result{Output: bigOutput, Metadata: map[string]string{"src": "disk"}}, nil
			},
		}
		deniedTool := &countTool{name: "danger_op", sideEffect: core.SideEffectMutating}

		policy := core.PolicyHookFunc(func(_ context.Context, req core.PolicyRequest) (core.PolicyDecision, error) {
			if req.Call.ToolName == "danger_op" {
				return core.DenyDecision("blocked by test policy"), nil
			}
			return core.AllowDecision(), nil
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
		pricedSpec := testkit.Spec("p", model.WireAPIOpenAICompletions, "m")
		pricedSpec.Pricing = testkit.Pricing(model.PricingSourceConfigured, 3.0, 0.3, 3.75, 15.0)
		uStep := testkit.UsageWithCache(100_000, 0, 0, 10_000, 0) // $0.30 + $0.15 = $0.45

		provNoBlocks := model.NewReplayProvider([]model.ReplayTurn{
			turnEvents(model.StopReasonToolUse, uStep, testkit.TextBlock("no tool here")),
		})
		rt1 := newTestRuntime(t,
			core.WithDefaultModel("p/m"),
			core.WithModelSpec("p/m", pricedSpec),
			core.WithProvider("p", provNoBlocks),
		)
		sess1, run1 := seedLoopSessionAndRun(t, rt1, "", store.RunStatusRunning, "go")
		out1, err := rt1.ExecuteRun(context.Background(), run1, core.RunExecOptions{})
		if err != nil || out1.Status != store.RunStatusFailed || out1.StopReason != model.StopReasonError || out1.CurrentStep != 1 {
			t.Fatalf("empty toolUse run = (%+v, %v), want failed/error at step 1", out1, err)
		}
		msgs1, err := rt1.Store().ListMessages(context.Background(), sess1.ID)
		if err != nil || len(msgs1) != 2 || msgs1[1].Cost.CostUSD == nil {
			t.Fatalf("empty toolUse messages = (%+v, %v), want billed assistant message", msgs1, err)
		}
		assertFiniteNear(t, *msgs1[1].Cost.CostUSD, 0.45, 1e-9)

		// Malformed tool_use missing ToolName fails PrepareStepActions cleanly while preserving
		// step billing in the message ledger and paired error tool_result so ForkSession stays valid.
		provBadTool := model.NewReplayProvider([]model.ReplayTurn{
			turnEvents(model.StopReasonToolUse, uStep, testkit.ToolUseBlock("c_bad", "", `{}`)),
		})
		rt2 := newTestRuntime(t,
			core.WithDefaultModel("p/m"),
			core.WithModelSpec("p/m", pricedSpec),
			core.WithProvider("p", provBadTool),
		)
		sess2, run2 := seedLoopSessionAndRun(t, rt2, "", store.RunStatusRunning, "go")
		out2, err := rt2.ExecuteRun(context.Background(), run2, core.RunExecOptions{})
		if err != nil || out2.Status != store.RunStatusFailed || out2.CurrentStep != 1 || !strings.Contains(out2.ErrorMessage, "prepare step actions") {
			t.Fatalf("malformed toolUse run = (%+v, %v), want failed/prepare step actions at step 1", out2, err)
		}
		if out2.UsageTotal.Cost.CostUSD == nil {
			t.Fatalf("expected billed UsageTotal on malformed toolUse failure: %+v", out2.UsageTotal.Cost)
		}
		assertFiniteNear(t, *out2.UsageTotal.Cost.CostUSD, 0.45, 1e-9)
		msgs2, err := rt2.Store().ListMessages(context.Background(), sess2.ID)
		if err != nil || len(msgs2) != 3 {
			t.Fatalf("malformed toolUse messages len = %d err=%v, want 3 (user + assistant + tool_result)", len(msgs2), err)
		}
		if msgs2[1].Role != model.RoleAssistant || msgs2[1].Cost.CostUSD == nil {
			t.Fatalf("assistant ledger message missing cost: %+v", msgs2[1])
		}
		assertFiniteNear(t, *msgs2[1].Cost.CostUSD, 0.45, 1e-9)
		if msgs2[2].Role != model.RoleToolResult || len(msgs2[2].Content) != 1 || !msgs2[2].Content[0].IsError || msgs2[2].Content[0].ToolUseID != "c_bad" {
			t.Fatalf("unexpected paired error tool_result: %+v", msgs2[2])
		}
		if _, err := rt2.ForkSession(context.Background(), core.ForkRequest{
			SourceSessionID: sess2.ID, RunID: out2.ID, StepNo: 1,
		}); err != nil {
			t.Fatalf("ForkSession after malformed toolUse failure must succeed: %v", err)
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
			IdempotencyKey: "discard-on-provider-abort", SessionID: sess1.ID, Type: "steer", RunID: run1.ID, Payload: []byte(`{"text":"stale"}`),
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

		// 3. Context canceled mid-tool execution:
		// 3a. Mutating tool interrupted mid-run after a clean step 1 transitions to UNKNOWN (never ACCEPTED,
		//     never re-executed); paired error tool_result is persisted; ForkSession rejects crossing the UNKNOWN
		//     step while still succeeding at the valid prior step 1 boundary.
		mutStarted := make(chan struct{})
		step1Tool := &countTool{name: "step1_ok", sideEffect: core.SideEffectReadOnly}
		slowMutTool := &countTool{
			name: "slow_mut", sideEffect: core.SideEffectMutating,
			execFn: func(ctx context.Context, _ core.Call) (core.Result, error) {
				close(mutStarted)
				<-ctx.Done()
				return core.Result{}, ctx.Err()
			},
		}
		pendingAfterMut := &countTool{name: "after_mut", sideEffect: core.SideEffectMutating}
		prov3 := model.NewReplayProvider([]model.ReplayTurn{
			turnEvents(model.StopReasonToolUse, nil, testkit.ToolUseBlock("s1", "step1_ok", `{}`)),
			turnEvents(model.StopReasonToolUse, nil,
				testkit.ToolUseBlock("c1", "slow_mut", `{}`),
				testkit.ToolUseBlock("c2", "after_mut", `{}`),
			),
		})
		rt3 := newTestRuntime(t, core.WithDefaultModel("p/m"), core.WithProvider("p", prov3), core.WithTools(step1Tool, slowMutTool, pendingAfterMut))
		sess3, run3 := seedLoopSessionAndRun(t, rt3, "", store.RunStatusRunning, "run slow")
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
		<-mutStarted
		cancel3()
		out3 := <-done3
		if out3.Status != store.RunStatusAborted || out3.StopReason != model.StopReasonAborted {
			t.Fatalf("mid-tool cancel run = %+v, want aborted", out3)
		}
		if slowMutTool.calls.Load() != 1 || pendingAfterMut.calls.Load() != 0 {
			t.Fatalf("tool calls = (slow_mut=%d, after_mut=%d), want (1, 0)", slowMutTool.calls.Load(), pendingAfterMut.calls.Load())
		}
		acts3, err := rt3.Store().ListActionsByRun(context.Background(), out3.ID)
		if err != nil || len(acts3) != 3 {
			t.Fatalf("actions3 = (%+v, %v), want 3", acts3, err)
		}
		if acts3[0].State != store.ActionStateAccepted || acts3[1].State != store.ActionStateUnknown || acts3[2].State != store.ActionStateBlocked {
			t.Fatalf("action states = (%s, %s, %s), want (ACCEPTED, UNKNOWN, BLOCKED)", acts3[0].State, acts3[1].State, acts3[2].State)
		}
		if _, err := rt3.ForkSession(context.Background(), core.ForkRequest{
			SourceSessionID: sess3.ID, RunID: out3.ID, StepNo: 2,
		}); !errors.Is(err, store.ErrIncompleteStep) {
			t.Fatalf("ForkSession across UNKNOWN side-effect action = %v, want ErrIncompleteStep", err)
		}
		if _, err := rt3.ForkSession(context.Background(), core.ForkRequest{
			SourceSessionID: sess3.ID, RunID: out3.ID, StepNo: 1,
		}); err != nil {
			t.Fatalf("ForkSession at valid prior step 1 boundary failed: %v", err)
		}

		// 3b. Serial step where action 0 (mutating) already ACCEPTED, action 1 (read-only) is running when canceled,
		//     and action 2 is still pending -> action 0 keeps its full output, actions 1 & 2 become BLOCKED,
		//     paired RoleToolResult is persisted, and ForkSession succeeds across the aborted step.
		roStarted := make(chan struct{})
		firstDone := &countTool{
			name: "first_mut", sideEffect: core.SideEffectMutating,
			execFn: func(_ context.Context, _ core.Call) (core.Result, error) {
				return core.Result{Output: "first-accepted-result"}, nil
			},
		}
		slowRO := &countTool{
			name: "slow_ro", sideEffect: core.SideEffectReadOnly,
			execFn: func(ctx context.Context, _ core.Call) (core.Result, error) {
				close(roStarted)
				<-ctx.Done()
				return core.Result{}, ctx.Err()
			},
		}
		thirdPending := &countTool{name: "third_ro", sideEffect: core.SideEffectReadOnly}
		prov3b := model.NewReplayProvider([]model.ReplayTurn{
			turnEvents(model.StopReasonToolUse, nil,
				testkit.ToolUseBlock("a0", "first_mut", `{}`),
				testkit.ToolUseBlock("a1", "slow_ro", `{}`),
				testkit.ToolUseBlock("a2", "third_ro", `{}`),
			),
		})
		rt3b := newTestRuntime(t, core.WithDefaultModel("p/m"), core.WithProvider("p", prov3b), core.WithTools(firstDone, slowRO, thirdPending))
		sess3b, run3b := seedLoopSessionAndRun(t, rt3b, "", store.RunStatusRunning, "mixed cancel")
		ctx3b, cancel3b := context.WithCancel(context.Background())
		defer cancel3b()

		done3b := make(chan store.Run, 1)
		go func() {
			out, execErr := rt3b.ExecuteRun(ctx3b, run3b, core.RunExecOptions{})
			if execErr != nil {
				t.Errorf("ExecuteRun mixed mid-tool cancel err: %v", execErr)
			}
			done3b <- out
		}()
		<-roStarted
		cancel3b()
		out3b := <-done3b
		if out3b.Status != store.RunStatusAborted {
			t.Fatalf("mixed cancel run = %+v, want aborted", out3b)
		}
		acts3b, err := rt3b.Store().ListActionsByRun(context.Background(), out3b.ID)
		if err != nil || len(acts3b) != 3 {
			t.Fatalf("actions3b = (%+v, %v), want 3", acts3b, err)
		}
		if acts3b[0].State != store.ActionStateAccepted || acts3b[1].State != store.ActionStateBlocked || acts3b[2].State != store.ActionStateBlocked {
			t.Fatalf("mixed action states = (%s, %s, %s), want (ACCEPTED, BLOCKED, BLOCKED)", acts3b[0].State, acts3b[1].State, acts3b[2].State)
		}
		forked3b, err := rt3b.ForkSession(context.Background(), core.ForkRequest{
			SourceSessionID: sess3b.ID, RunID: out3b.ID, StepNo: 1,
		})
		if err != nil {
			t.Fatalf("ForkSession across reconciled read-only/pending aborted step failed: %v", err)
		}
		forkMsgs3b, err := rt3b.Store().ListMessages(context.Background(), forked3b.ID)
		if err != nil || len(forkMsgs3b) != 3 || forkMsgs3b[2].Role != model.RoleToolResult {
			t.Fatalf("forked3b messages = (%+v, %v), want user + assistant + tool_result", forkMsgs3b, err)
		}
		if len(forkMsgs3b[2].Content) != 3 || forkMsgs3b[2].Content[0].ToolOutput != "first-accepted-result" || !forkMsgs3b[2].Content[1].IsError || !forkMsgs3b[2].Content[2].IsError {
			t.Fatalf("reconciled tool_result blocks = %+v", forkMsgs3b[2].Content)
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
				costObj, ok := decoded["cost"].(map[string]any)
				if !ok {
					t.Fatalf("decoded cost is not a JSON object: %#v", decoded["cost"])
				}
				costUSD, exists := costObj["cost_usd"]
				if !exists {
					t.Fatalf("expected explicit cost_usd key in JSON payload, got %#v", costObj)
				}
				if costUSD == nil && costObj["status"] == string(model.CostStatusUnknown) {
					sawNullCostEvent = true
				}
			}
		}
		if !sawNullCostEvent {
			t.Fatal("expected EventMessageAppended JSON with cost_usd: null")
		}

		// 2. Configured 5-bucket pricing across toolUse + stop with unequal input weights and non-zero
		//    cache_write accumulates exact USD & weighted cache hit rate independent of step ordering.
		pricedSpec := testkit.Spec("anthropic", model.WireAPIAnthropicMessages, "claude-sonnet-4-5")
		pricedSpec.Pricing = testkit.WithReasoningRate(
			testkit.Pricing(model.PricingSourceConfigured, 3.0, 0.3, 3.75, 15.0),
			20.0,
		)
		// Step A: total input = 1,000,000 (100k uncached + 800k cache_read + 100k cache_write);
		//         cost = $0.30 + $0.24 + $0.375 + $0.15 + $0.10 = $1.165
		uA := testkit.UsageWithCache(100_000, 800_000, 100_000, 10_000, 5_000)
		// Step B: total input = 3,000,000 (2,400k uncached + 600k cache_read + 0 cache_write);
		//         cost = $7.20 + $0.18 + $0 + $0.30 + $0 = $7.68
		// Combined: total cost = $8.845; weighted hit rate = (800k + 600k) / (1M + 3M) = 1.4M / 4M = 0.35
		//           (unweighted average of 0.80 and 0.20 would be 0.50, catching average bugs).
		uB := testkit.UsageWithCache(2_400_000, 600_000, 0, 20_000, 0)

		for _, tc := range []struct {
			name   string
			first  *model.Usage
			second *model.Usage
		}{
			{name: "A_then_B", first: uA, second: uB},
			{name: "B_then_A", first: uB, second: uA},
		} {
			pingTool := &countTool{name: "ping", sideEffect: core.SideEffectReadOnly}
			provPriced := model.NewReplayProvider([]model.ReplayTurn{
				turnEvents(model.StopReasonToolUse, tc.first, testkit.ToolUseBlock("p1", "ping", `{}`)),
				turnEvents(model.StopReasonStop, tc.second, testkit.TextBlock("done")),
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
				t.Fatalf("ExecuteRun(%s): %v", tc.name, err)
			}
			if out2.UsageTotal.Cost.Status != model.CostStatusExact || out2.UsageTotal.Cost.CostUSD == nil {
				t.Fatalf("%s UsageTotal.Cost = %+v, want exact", tc.name, out2.UsageTotal.Cost)
			}
			assertFiniteNear(t, *out2.UsageTotal.Cost.CostUSD, 8.845, 1e-9)
			if out2.UsageTotal.MainCacheHitRate == nil {
				t.Fatalf("%s expected non-nil MainCacheHitRate", tc.name)
			}
			assertFiniteNear(t, *out2.UsageTotal.MainCacheHitRate, 0.35, 1e-9)
		}
	})

	t.Run("stale_epoch_stops_immediately_without_overwriting_db", func(t *testing.T) {
		t.Parallel()
		rt := newTestRuntime(t, core.WithDefaultModel("p/m"))
		var runID string
		stealLeaseTool := &countTool{
			name: "steal", sideEffect: core.SideEffectReadOnly,
			execFn: func(ctx context.Context, _ core.Call) (core.Result, error) {
				// Simulate another worker taking over lease epoch 1 -> 2 mid-execution.
				if _, err := rt.Store().AcquireRunLease(ctx, runID, 1); err != nil {
					return core.Result{}, err
				}
				return core.Result{Output: "after-steal"}, nil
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

	t.Run("review_regressions_entry_lease_cancel_preservation_and_inbox_events", func(t *testing.T) {
		t.Parallel()

		// 1. Stale running snapshot rejected at entry before emitting step events or invoking provider.
		provUnused := model.NewReplayProvider([]model.ReplayTurn{
			turnEvents(model.StopReasonStop, nil, testkit.TextBlock("should not run")),
		})
		rtEntry := newTestRuntime(t, core.WithDefaultModel("p/m"), core.WithProvider("p", provUnused))
		sessEntry, runEntry := seedLoopSessionAndRun(t, rtEntry, "", store.RunStatusRunning, "hi")
		if _, err := rtEntry.Store().AcquireRunLease(context.Background(), runEntry.ID, runEntry.Epoch); err != nil {
			t.Fatal(err)
		}
		subEntry, err := rtEntry.Events().Subscribe(context.Background(), core.SubscribeOptions{SessionID: sessEntry.ID})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = subEntry.Close() })

		if _, err := rtEntry.ExecuteRun(context.Background(), runEntry, core.RunExecOptions{}); !errors.Is(err, store.ErrStaleEpoch) {
			t.Fatalf("ExecuteRun(stale running snapshot) = %v, want ErrStaleEpoch", err)
		}
		if got := len(provUnused.Calls()); got != 0 {
			t.Fatalf("provider called %d times for stale running snapshot, want 0", got)
		}
		if evs := drainSubEvents(subEntry); len(evs) != 0 {
			t.Fatalf("unexpected events emitted for stale running snapshot: %+v", evs)
		}

		// 2. Queued run canceled while waiting for AcquireRunLease preserves original run ID and persists aborted.
		rtQueued := newTestRuntime(t, core.WithDefaultModel("p/m"))
		_, queuedRun := seedLoopSessionAndRun(t, rtQueued, "", store.RunStatusQueued, "queued")
		locked := make(chan struct{})
		release := make(chan struct{})
		holdDone := make(chan error, 1)
		go func() {
			holdDone <- rtQueued.Store().WithTx(context.Background(), func(_ *sql.Tx) error {
				close(locked)
				<-release
				return nil
			})
		}()
		<-locked

		qCtx, qCancel := context.WithCancel(context.Background())
		execDone := make(chan struct {
			run store.Run
			err error
		}, 1)
		go func() {
			out, execErr := rtQueued.ExecuteRun(qCtx, queuedRun, core.RunExecOptions{})
			execDone <- struct {
				run store.Run
				err error
			}{run: out, err: execErr}
		}()
		// Cancel while AcquireRunLease is waiting on Store write lock, then release the lock so abortRun commits.
		qCancel()
		close(release)
		if err := <-holdDone; err != nil {
			t.Fatal(err)
		}
		qRes := <-execDone
		if qRes.err != nil || qRes.run.ID != queuedRun.ID || qRes.run.Status != store.RunStatusAborted {
			t.Fatalf("queued cancel during lease = (%+v, %v), want aborted with original ID %s", qRes.run, qRes.err, queuedRun.ID)
		}
		persistedQueued, err := rtQueued.Store().GetRun(context.Background(), queuedRun.ID)
		if err != nil || persistedQueued.Status != store.RunStatusAborted {
			t.Fatalf("persisted queued run = (%+v, %v), want aborted", persistedQueued, err)
		}

		// 3. Cancellation right after Done(stop/length/toolUse) preserves already-received assistant reply & billing.
		pricedSpec := testkit.Spec("p", model.WireAPIOpenAICompletions, "m")
		pricedSpec.Pricing = testkit.Pricing(model.PricingSourceConfigured, 3.0, 0.3, 3.75, 15.0)
		uDone := testkit.UsageWithCache(100_000, 0, 0, 10_000, 0) // $0.45

		for _, tc := range []struct {
			name         string
			stopReason   model.StopReason
			blocks       []model.ContentBlock
			wantMsgCount int // includes seed user msg
		}{
			{name: "stop_commit_canceled", stopReason: model.StopReasonStop, blocks: []model.ContentBlock{testkit.TextBlock("already delivered")}, wantMsgCount: 2},
			{name: "length_text_commit_canceled", stopReason: model.StopReasonLength, blocks: []model.ContentBlock{testkit.TextBlock("partial text")}, wantMsgCount: 2},
			{name: "toolUse_before_commit_canceled", stopReason: model.StopReasonToolUse, blocks: []model.ContentBlock{testkit.ToolUseBlock("tu_abort", "never_run", `{}`)}, wantMsgCount: 3},
		} {
			neverRun := &countTool{name: "never_run", sideEffect: core.SideEffectMutating}
			cCtx, cCancel := context.WithCancel(context.Background())
			provDone := &cancelOnDoneProvider{
				name:   "p",
				events: turnEvents(tc.stopReason, uDone, tc.blocks...).Events,
				onDone: cCancel,
			}
			rtCancel := newTestRuntime(t,
				core.WithDefaultModel("p/m"),
				core.WithModelSpec("p/m", pricedSpec),
				core.WithProvider("p", provDone),
				core.WithTools(neverRun),
			)
			sessC, runC := seedLoopSessionAndRun(t, rtCancel, "", store.RunStatusRunning, "seed")
			outC, err := rtCancel.ExecuteRun(cCtx, runC, core.RunExecOptions{})
			if err != nil || outC.Status != store.RunStatusAborted || outC.CurrentStep != 1 {
				t.Fatalf("%s run = (%+v, %v), want aborted at step 1", tc.name, outC, err)
			}
			if neverRun.calls.Load() != 0 {
				t.Fatalf("%s executed tool %d times on canceled path, want 0", tc.name, neverRun.calls.Load())
			}
			if outC.UsageTotal.Cost.CostUSD == nil {
				t.Fatalf("%s missing run UsageTotal cost", tc.name)
			}
			assertFiniteNear(t, *outC.UsageTotal.Cost.CostUSD, 0.45, 1e-9)
			msgsC, err := rtCancel.Store().ListMessages(context.Background(), sessC.ID)
			if err != nil || len(msgsC) != tc.wantMsgCount {
				t.Fatalf("%s messages = (%d, %v), want %d", tc.name, len(msgsC), err, tc.wantMsgCount)
			}
			if msgsC[1].Role != model.RoleAssistant || msgsC[1].Cost.CostUSD == nil {
				t.Fatalf("%s assistant message missing preserved cost: %+v", tc.name, msgsC[1])
			}
			assertFiniteNear(t, *msgsC[1].Cost.CostUSD, 0.45, 1e-9)
			if _, err := rtCancel.ForkSession(context.Background(), core.ForkRequest{
				SourceSessionID: sessC.ID, RunID: outC.ID, StepNo: 1,
			}); err != nil {
				t.Fatalf("%s ForkSession failed: %v", tc.name, err)
			}
		}

		// 4. TryBeginFinalize returning a non-empty event-only steering with ok=true claims the inbox row,
		//    publishes EventInboxUpdated(status=claimed), and continues to the next step.
		provGate := model.NewReplayProvider([]model.ReplayTurn{
			turnEvents(model.StopReasonStop, nil, testkit.TextBlock("step1")),
			turnEvents(model.StopReasonStop, nil, testkit.TextBlock("step2")),
		})
		rtGate := newTestRuntime(t, core.WithDefaultModel("p/m"), core.WithProvider("p", provGate))
		sessGate, runGate := seedLoopSessionAndRun(t, rtGate, "", store.RunStatusRunning, "seed")
		inboxEv, _, err := rtGate.Store().EnqueueEvent(context.Background(), store.InboxEvent{
			IdempotencyKey: "event-only-steer", SessionID: sessGate.ID, Type: "steer", Payload: []byte(`{}`),
		})
		if err != nil {
			t.Fatal(err)
		}
		subGate, err := rtGate.Events().Subscribe(context.Background(), core.SubscribeOptions{SessionID: sessGate.ID})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = subGate.Close() })

		gateCalls := 0
		outGate, err := rtGate.ExecuteRun(context.Background(), runGate, core.RunExecOptions{
			TryBeginFinalize: func() ([]core.SteerInput, bool) {
				gateCalls++
				if gateCalls == 1 {
					return []core.SteerInput{{EventID: inboxEv.ID}}, true
				}
				return nil, true
			},
		})
		if err != nil || outGate.Status != store.RunStatusCompleted || outGate.CurrentStep != 2 {
			t.Fatalf("event-only TryBeginFinalize run = (%+v, %v), want completed at step 2", outGate, err)
		}
		var sawInboxClaimed bool
		for _, ev := range drainSubEvents(subGate) {
			if ev.Type != core.EventInboxUpdated {
				continue
			}
			var payload core.InboxEventData
			if err := json.Unmarshal(ev.Data, &payload); err != nil {
				t.Fatal(err)
			}
			if payload.EventID == inboxEv.ID && payload.Status == store.InboxEventStatusClaimed && payload.RunID == outGate.ID {
				sawInboxClaimed = true
			}
		}
		if !sawInboxClaimed {
			t.Fatal("expected EventInboxUpdated(claimed) after claiming event-only steering")
		}
	})
}

type loopCtxHookFunc func(context.Context, core.ContextHookInput) (core.ContextContribution, error)

func (f loopCtxHookFunc) BuildContext(ctx context.Context, in core.ContextHookInput) (core.ContextContribution, error) {
	return f(ctx, in)
}

func TestExecuteRun_CompactionExtraUsageAccountingAndWireObserver(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Matches Issue #5 §4.1 standard billing example:
	//   main call: uncached=15000, cache_read=100000, cache_write=4000, output=1500 -> $0.1125
	//     main cache hit rate = 100000 / 119000 = 84.0336%
	//   compaction call: uncached=20000, cache_read=0 (HasCacheBreakdown=true), output=800 -> $0.0720
	//   total cost = $0.1845, main cache hit rate stays strictly 100000/119000 (unpolluted by compaction!).
	pricing := &model.Pricing{
		Source:             model.PricingSourceConfigured,
		InputUncachedPer1M: testkit.Ptr(3.0),
		CacheReadPer1M:     testkit.Ptr(0.3),
		CacheWritePer1M:    testkit.Ptr(3.75),
		OutputPer1M:        testkit.Ptr(15.0),
	}
	spec := testkit.Spec("anthropic", model.WireAPIAnthropicMessages, "claude-sonnet-4-5")
	spec.Pricing = pricing

	replay := model.NewReplayProvider([]model.ReplayTurn{
		// Turn 0: invoked by ContextHook for compaction summary via in.Provider.
		{
			Events: []model.StreamEvent{
				{Type: model.StreamEventTextDelta, Delta: "## Goal\nFinish task"},
				{Type: model.StreamEventUsage, Usage: &model.Usage{
					UncachedInputTokens: 20000, CacheReadTokens: 0, OutputTokens: 800, HasCacheBreakdown: true,
				}},
				{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
			},
		},
		// Turn 1: invoked by main loop for purpose="main".
		{
			Events: []model.StreamEvent{
				{Type: model.StreamEventTextDelta, Delta: "all done"},
				{Type: model.StreamEventUsage, Usage: &model.Usage{
					UncachedInputTokens: 15000, CacheReadTokens: 100000, CacheWriteTokens: 4000, OutputTokens: 1500, HasCacheBreakdown: true,
				}},
				{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
			},
		},
	}, model.WithReplayName("anthropic"))

	var wireEvents []model.WireRequestEvent
	rt, err := core.New(
		core.WithHome(t.TempDir()),
		core.WithProvider("*", replay),
		core.WithModelSpec("anthropic/claude-sonnet-4-5", spec),
		core.WithDefaultModel("anthropic/claude-sonnet-4-5"),
		core.WithWireObservers(model.WireObserverFunc(func(_ context.Context, ev model.WireRequestEvent) {
			wireEvents = append(wireEvents, ev)
		})),
		core.WithContextHooks(loopCtxHookFunc(func(c context.Context, in core.ContextHookInput) (core.ContextContribution, error) {
			if in.Provider == nil {
				t.Error("expected non-nil Provider in ContextHookInput")
			}
			compactReq := &model.GenerateRequest{
				Model: in.ModelSpec.Clone(),
				Messages: []model.Message{
					{Role: model.RoleUser, Content: []model.ContentBlock{testkit.TextBlock("summarize history")}},
				},
				Metadata: map[string]string{
					model.MetadataKeyPurpose:   string(model.UsagePurposeCompaction),
					model.MetadataKeySessionID: in.Session.ID,
					model.MetadataKeyRunID:     in.Run.ID,
				},
			}
			compRes, err := core.ConsumeProviderStream(c, core.StreamStepInput{
				Provider: in.Provider, Request: compactReq,
			})
			if err != nil {
				return core.ContextContribution{}, err
			}
			return core.ContextContribution{
				Layer2Summary:     compRes.Message.Content[0].Text,
				ExtraUsageRecords: []model.UsageRecord{compRes.UsageRecord},
			}, nil
		})),
	)
	if err != nil {
		t.Fatalf("core.New: %v", err)
	}
	defer func() { _ = rt.Close() }()

	sess, err := rt.Store().CreateSession(ctx, store.Session{Title: "CompactionBilling"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Store().AppendMessage(ctx, store.StoredMessage{
		SessionID: sess.ID, Role: model.RoleUser,
		Content: []model.ContentBlock{testkit.TextBlock("please finish")},
	}); err != nil {
		t.Fatal(err)
	}
	run, err := rt.Store().CreateRun(ctx, store.Run{SessionID: sess.ID, Status: store.RunStatusQueued})
	if err != nil {
		t.Fatal(err)
	}

	out, err := rt.ExecuteRun(ctx, run, core.RunExecOptions{})
	if err != nil || out.Status != store.RunStatusCompleted {
		t.Fatalf("ExecuteRun = (%+v, %v), want completed", out, err)
	}

	// Verify compaction + main counted once each, total cost = $0.1845, main cache hit rate = 100000/119000.
	if out.UsageTotal.CallCount != 2 {
		t.Fatalf("CallCount = %d, want 2", out.UsageTotal.CallCount)
	}
	if out.UsageTotal.Cost.Status != model.CostStatusExact || out.UsageTotal.Cost.CostUSD == nil {
		t.Fatalf("Cost = %+v, want exact $0.1845", out.UsageTotal.Cost)
	}
	assertFiniteNear(t, *out.UsageTotal.Cost.CostUSD, 0.1845, 1e-9)
	wantHitRate := 100000.0 / 119000.0
	if out.UsageTotal.MainCacheHitRate == nil {
		t.Fatalf("MainCacheHitRate = nil, want %.6f", wantHitRate)
	}
	assertFiniteNear(t, *out.UsageTotal.MainCacheHitRate, wantHitRate, 1e-9)

	// Verify persisted Run matches.
	persisted, err := rt.Store().GetRun(ctx, out.ID)
	if err != nil || persisted.UsageTotal.CallCount != 2 {
		t.Fatalf("persisted run usage = (%+v, %v)", persisted.UsageTotal, err)
	}

	// Verify runtime WireObserver captured both the compaction call and the main call.
	if len(wireEvents) != 2 || wireEvents[0].Purpose != model.UsagePurposeCompaction || wireEvents[1].Purpose != model.UsagePurposeMain {
		t.Fatalf("wireEvents purposes = %+v, want [compaction, main]", wireEvents)
	}
}

func TestExecuteRun_ContextExhaustedTerminalConvergenceNoRetry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	pricing := &model.Pricing{
		Source:             model.PricingSourceConfigured,
		InputUncachedPer1M: testkit.Ptr(3.0),
		OutputPer1M:        testkit.Ptr(15.0),
	}
	spec := testkit.Spec("anthropic", model.WireAPIAnthropicMessages, "claude-sonnet-4-5")
	spec.Pricing = pricing

	replay := model.NewReplayProvider([]model.ReplayTurn{
		{Events: []model.StreamEvent{{Type: model.StreamEventTextDelta, Delta: "should never be called"}, {Type: model.StreamEventDone, StopReason: model.StopReasonStop}}},
	}, model.WithReplayName("anthropic"))

	var hookCalls atomic.Int32
	failedCompRec := model.NewUsageRecord(
		model.UsagePurposeCompaction,
		&model.Usage{UncachedInputTokens: 10000, OutputTokens: 500},
		pricing,
	)

	rt, err := core.New(
		core.WithHome(t.TempDir()),
		core.WithProvider("*", replay),
		core.WithModelSpec("anthropic/claude-sonnet-4-5", spec),
		core.WithDefaultModel("anthropic/claude-sonnet-4-5"),
		core.WithContextHooks(loopCtxHookFunc(func(_ context.Context, _ core.ContextHookInput) (core.ContextContribution, error) {
			hookCalls.Add(1)
			contrib := core.ContextContribution{
				ExtraUsageRecords: []model.UsageRecord{failedCompRec},
			}
			exhaustedErr := &core.ContextExhaustedError{
				Reason:          "compaction produced no net token savings",
				EstimatedTokens: 280000,
				HardLimitTokens: 272000,
				Suggestion:      "run /handoff to continue in a fresh session",
			}
			return contrib, exhaustedErr
		})),
	)
	if err != nil {
		t.Fatalf("core.New: %v", err)
	}
	defer func() { _ = rt.Close() }()

	sess, err := rt.Store().CreateSession(ctx, store.Session{Title: "ContextExhausted"})
	if err != nil {
		t.Fatal(err)
	}
	sub, err := rt.Events().Subscribe(ctx, core.SubscribeOptions{SessionID: sess.ID, BufferSize: 32})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sub.Close() }()
	run, err := rt.Store().CreateRun(ctx, store.Run{SessionID: sess.ID, Status: store.RunStatusQueued})
	if err != nil {
		t.Fatal(err)
	}

	out, err := rt.ExecuteRun(ctx, run, core.RunExecOptions{})
	if err != nil {
		t.Fatalf("ExecuteRun returned unexpected error: %v", err)
	}
	if out.Status != store.RunStatusFailed || out.StopReason != model.StopReasonError {
		t.Fatalf("ExecuteRun terminal state = (%q, %q), want (failed, error)", out.Status, out.StopReason)
	}
	if !core.IsContextExhaustedMessage(out.ErrorMessage) || !strings.Contains(out.ErrorMessage, "/handoff") {
		t.Fatalf("ErrorMessage = %q, want context_exhausted prefix with handoff guidance", out.ErrorMessage)
	}
	if hookCalls.Load() != 1 {
		t.Fatalf("ContextHook called %d times, want 1 (no silent retries)", hookCalls.Load())
	}
	if len(replay.Calls()) != 0 {
		t.Fatalf("main provider called %d times, want 0", len(replay.Calls()))
	}
	if out.UsageTotal.CallCount != 1 {
		t.Fatalf("UsageTotal.CallCount = %d, want 1 (compaction cost preserved on circuit break)", out.UsageTotal.CallCount)
	}

	// Verify EventRunFinished carries error_code = "context_exhausted".
	var sawFinished bool
	for _, ev := range drainSubEvents(sub) {
		if ev.Type != core.EventRunFinished {
			continue
		}
		var data core.RunEventData
		if err := json.Unmarshal(ev.Data, &data); err != nil {
			t.Fatal(err)
		}
		if data.RunID == out.ID && data.ErrorCode == core.ErrorCodeContextExhausted && data.Status == store.RunStatusFailed {
			sawFinished = true
		}
	}
	if !sawFinished {
		t.Fatal("expected EventRunFinished with error_code=context_exhausted")
	}
}

func TestRuntime_WithForkHookOption(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var called int
	failErr := errors.New("runtime fork hook rejected")
	shouldFail := false

	rt, err := core.New(
		core.WithHome(t.TempDir()),
		core.WithForkHook(func(_ context.Context, _ *sql.Tx, ev store.ForkSessionEvent) error {
			called++
			if shouldFail {
				return failErr
			}
			if ev.UpToSeq != 1 {
				return errors.New("unexpected up_to_seq")
			}
			return nil
		}),
	)
	if err != nil {
		t.Fatalf("core.New: %v", err)
	}
	defer func() { _ = rt.Close() }()

	sess, err := rt.Store().CreateSession(ctx, store.Session{Title: "Root"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Store().AppendMessage(ctx, store.StoredMessage{
		SessionID: sess.ID, Role: model.RoleUser,
		Content: []model.ContentBlock{testkit.TextBlock("hi")},
	}); err != nil {
		t.Fatal(err)
	}

	child, err := rt.ForkSession(ctx, core.ForkRequest{SourceSessionID: sess.ID, UpToSeq: 1})
	if err != nil || child.ParentSessionID != sess.ID || called != 1 {
		t.Fatalf("ForkSession = (%+v, %v), called=%d", child, err, called)
	}

	shouldFail = true
	rbSessionID := store.NewSessionID()
	_, err = rt.ForkSession(ctx, core.ForkRequest{SourceSessionID: sess.ID, NewSessionID: rbSessionID, UpToSeq: 1})
	if !errors.Is(err, failErr) {
		t.Fatalf("ForkSession(fail) err = %v, want %v", err, failErr)
	}
	if _, err := rt.Store().GetSession(ctx, rbSessionID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("rolled-back session still exists: %v", err)
	}
}

func TestRuntimeWithExternalStore_ForkHookCleanupOnInitFailureAndClose(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	st, err := store.Open(filepath.Join(t.TempDir(), "shared.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	src, err := st.CreateSession(ctx, store.Session{Title: "SharedSource"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AppendMessage(ctx, store.StoredMessage{
		SessionID: src.ID, Role: model.RoleUser,
		Content: []model.ContentBlock{testkit.TextBlock("hello")},
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Failed core.New (corrupted models.json) must unregister its ForkHook from the external Store.
	badHome := t.TempDir()
	if err := os.WriteFile(filepath.Join(badHome, "models.json"), []byte("{not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	var failedInitHookCalls atomic.Int32
	if _, err := core.New(
		core.WithHome(badHome),
		core.WithStore(st),
		core.WithForkHook(func(_ context.Context, _ *sql.Tx, _ store.ForkSessionEvent) error {
			failedInitHookCalls.Add(1)
			return errors.New("failed runtime hook leaked")
		}),
	); err == nil {
		t.Fatal("expected core.New to fail on corrupted models.json")
	}
	if _, err := st.ForkSession(ctx, store.ForkSessionParams{SourceSessionID: src.ID, UpToSeq: 1}); err != nil {
		t.Fatalf("ForkSession after failed core.New failed: %v", err)
	}
	if failedInitHookCalls.Load() != 0 {
		t.Fatalf("failed runtime fork hook called %d times, want 0", failedInitHookCalls.Load())
	}

	// 2. Two runtimes sharing one external Store: closing rt1 unregisters only rt1's hook while rt2 remains active.
	var rt1Calls, rt2Calls atomic.Int32
	rt1, err := core.New(
		core.WithHome(t.TempDir()),
		core.WithStore(st),
		core.WithForkHook(func(_ context.Context, _ *sql.Tx, _ store.ForkSessionEvent) error {
			rt1Calls.Add(1)
			return nil
		}),
	)
	if err != nil {
		t.Fatalf("core.New rt1: %v", err)
	}
	rt2, err := core.New(
		core.WithHome(t.TempDir()),
		core.WithStore(st),
		core.WithForkHook(func(_ context.Context, _ *sql.Tx, _ store.ForkSessionEvent) error {
			rt2Calls.Add(1)
			return nil
		}),
	)
	if err != nil {
		_ = rt1.Close()
		t.Fatalf("core.New rt2: %v", err)
	}
	defer func() { _ = rt2.Close() }()

	if _, err := st.ForkSession(ctx, store.ForkSessionParams{SourceSessionID: src.ID, UpToSeq: 1}); err != nil {
		t.Fatalf("ForkSession with rt1+rt2: %v", err)
	}
	if rt1Calls.Load() != 1 || rt2Calls.Load() != 1 {
		t.Fatalf("calls with rt1+rt2 = (%d, %d), want (1, 1)", rt1Calls.Load(), rt2Calls.Load())
	}

	if err := rt1.Close(); err != nil {
		t.Fatalf("rt1.Close: %v", err)
	}
	if _, err := st.ForkSession(ctx, store.ForkSessionParams{SourceSessionID: src.ID, UpToSeq: 1}); err != nil {
		t.Fatalf("ForkSession after rt1.Close: %v", err)
	}
	if rt1Calls.Load() != 1 || rt2Calls.Load() != 2 {
		t.Fatalf("calls after rt1.Close = (%d, %d), want (1, 2)", rt1Calls.Load(), rt2Calls.Load())
	}
}

type inspectAndSnapshotProvider struct {
	name     string
	onStream func(ctx context.Context, req *model.GenerateRequest)
	inner    model.Provider
}

func (p *inspectAndSnapshotProvider) Name() string { return p.name }

func (p *inspectAndSnapshotProvider) Stream(ctx context.Context, req *model.GenerateRequest) (<-chan model.StreamEvent, error) {
	if p.onStream != nil {
		p.onStream(ctx, req)
	}
	return p.inner.Stream(ctx, req)
}

func TestExecuteRun_CompactionUsagePersistedBeforeMainDispatchAndCrashRecovery(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// $1.00 / 1M input -> 20,000 uncached input tokens = $0.02 exact.
	pricing := testkit.Pricing(model.PricingSourceConfigured, 1.0, 0.1, 0.2, 2.0)
	spec := testkit.Spec("anthropic", model.WireAPIAnthropicMessages, "claude-sonnet-4-5")
	spec.Pricing = pricing

	compRec := model.NewUsageRecord(
		model.UsagePurposeCompaction,
		&model.Usage{UncachedInputTokens: 20000, OutputTokens: 0},
		pricing,
	)

	homeDir := t.TempDir()
	crashHome := t.TempDir()
	crashDBPath := filepath.Join(crashHome, "state.db")

	var (
		rtRef       *core.Runtime
		runID       string
		inFlightRun store.Run
		snapshotErr error
	)

	replay := model.NewReplayProvider([]model.ReplayTurn{{
		Events: []model.StreamEvent{
			{Type: model.StreamEventTextDelta, Delta: "done"},
			{Type: model.StreamEventUsage, Usage: &model.Usage{UncachedInputTokens: 10000, OutputTokens: 0}}, // $0.01
			{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
		},
	}}, model.WithReplayName("anthropic"))

	prov := &inspectAndSnapshotProvider{
		name:  "anthropic",
		inner: replay,
		onStream: func(c context.Context, _ *model.GenerateRequest) {
			// At the exact moment main inference dispatches, compaction usage must ALREADY
			// be persisted in SQLite with CurrentStep unchanged (0).
			var err error
			inFlightRun, err = rtRef.Store().GetRun(c, runID)
			if err != nil {
				snapshotErr = err
				return
			}
			// Take a consistent point-in-time copy of state.db simulating an abrupt crash
			// mid-inference before main model completion.
			_, snapshotErr = rtRef.Store().DB().ExecContext(c, `VACUUM INTO ?`, crashDBPath)
		},
	}

	rt, err := core.New(
		core.WithHome(homeDir),
		core.WithProvider("*", prov),
		core.WithModelSpec("anthropic/claude-sonnet-4-5", spec),
		core.WithDefaultModel("anthropic/claude-sonnet-4-5"),
		core.WithContextHooks(loopCtxHookFunc(func(_ context.Context, _ core.ContextHookInput) (core.ContextContribution, error) {
			return core.ContextContribution{
				ExtraUsageRecords: []model.UsageRecord{compRec},
			}, nil
		})),
	)
	if err != nil {
		t.Fatalf("core.New: %v", err)
	}
	rtRef = rt
	defer func() { _ = rt.Close() }()

	sess, err := rt.Store().CreateSession(ctx, store.Session{Title: "CrashBilling"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Store().AppendMessage(ctx, store.StoredMessage{
		SessionID: sess.ID, Role: model.RoleUser,
		Content: []model.ContentBlock{testkit.TextBlock("hello")},
	}); err != nil {
		t.Fatal(err)
	}
	run, err := rt.Store().CreateRun(ctx, store.Run{SessionID: sess.ID, Status: store.RunStatusQueued})
	if err != nil {
		t.Fatal(err)
	}
	runID = run.ID

	completed, err := rt.ExecuteRun(ctx, run, core.RunExecOptions{})
	if err != nil {
		t.Fatalf("ExecuteRun: %v", err)
	}
	if snapshotErr != nil {
		t.Fatalf("snapshot during main dispatch failed: %v", snapshotErr)
	}

	// 1. Verify pre-dispatch durable persistence (step not advanced, compaction $0.02 saved).
	if inFlightRun.CurrentStep != 0 || inFlightRun.UsageTotal.CallCount != 1 ||
		inFlightRun.UsageTotal.Cost.Status != model.CostStatusExact ||
		inFlightRun.UsageTotal.Cost.CostUSD == nil {
		t.Fatalf("in-flight persisted run = %+v, want step=0 call_count=1 exact $0.02", inFlightRun)
	}
	assertFiniteNear(t, *inFlightRun.UsageTotal.Cost.CostUSD, 0.02, 1e-9)

	// 2. Verify normal completion did NOT double-count compaction usage ($0.02 + $0.01 = $0.03, CallCount=2).
	if completed.Status != store.RunStatusCompleted || completed.UsageTotal.CallCount != 2 ||
		completed.UsageTotal.Cost.CostUSD == nil {
		t.Fatalf("completed run usage = %+v, want CallCount=2 CostUSD=0.03", completed.UsageTotal)
	}
	assertFiniteNear(t, *completed.UsageTotal.Cost.CostUSD, 0.03, 1e-9)

	// 3. Reopen crash snapshot with a new Runtime and trigger orphan recovery:
	// recovered failed Run must retain CallCount=1 and exact $0.02 compaction spend.
	recoveredRT, err := core.New(core.WithHome(crashHome))
	if err != nil {
		t.Fatalf("core.New(crashHome): %v", err)
	}
	defer func() { _ = recoveredRT.Close() }()
	if err := recoveredRT.Start(ctx); err != nil {
		t.Fatalf("recoveredRT.Start: %v", err)
	}
	recoveredRun, err := recoveredRT.Store().GetRun(ctx, runID)
	if err != nil {
		t.Fatalf("GetRun(recovered): %v", err)
	}
	if recoveredRun.Status != store.RunStatusFailed {
		t.Fatalf("recovered status = %q, want failed", recoveredRun.Status)
	}
	if recoveredRun.UsageTotal.CallCount != 1 ||
		recoveredRun.UsageTotal.Cost.Status != model.CostStatusExact ||
		recoveredRun.UsageTotal.Cost.CostUSD == nil {
		t.Fatalf("recovered usage = %+v, want CallCount=1 CostStatus=exact CostUSD=0.02", recoveredRun.UsageTotal)
	}
	assertFiniteNear(t, *recoveredRun.UsageTotal.Cost.CostUSD, 0.02, 1e-9)
}

func TestExecuteRun_SyntheticUserMessageMetadata(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	prov := model.NewReplayProvider([]model.ReplayTurn{
		turnEvents(model.StopReasonStop, nil, testkit.TextBlock("step 1 answer")),
		turnEvents(model.StopReasonStop, nil, testkit.TextBlock("step 2 answer")),
		turnEvents(model.StopReasonStop, nil, testkit.TextBlock("step 3 answer")),
		turnEvents(model.StopReasonStop, nil, testkit.TextBlock("step 4 answer")),
		turnEvents(model.StopReasonLength, nil, testkit.TextBlock("step 5 truncated")),
		turnEvents(model.StopReasonStop, nil, testkit.TextBlock("step 6 final")),
	})

	var endCalls atomic.Int32
	hook := beforeRunEndHook(func(_ context.Context, _ core.RunEndHookContext) (core.LoopDecision, error) {
		switch endCalls.Add(1) {
		case 1:
			return core.ContinueWithPromptDecision("verify unresolved work").WithSource(core.MessageSourceCompletionCheck), nil
		case 2:
			return core.ContinueWithPromptDecision("generic hook follow-up"), nil
		case 3:
			return core.ContinueWithPromptDecision("unknown source hook").WithSource(" custom_hook "), nil
		case 4:
			return core.ContinueWithPromptDecision("spoofed length hook").WithSource("length_continue"), nil
		default:
			return core.ProceedDecision(), nil
		}
	})

	rt := newTestRuntime(t,
		core.WithDefaultModel("p/m"),
		core.WithProvider("p", prov),
		core.WithLoopHooks(hook),
	)
	sess, run := seedLoopSessionAndRun(t, rt, "", store.RunStatusRunning, "human initial prompt")

	sub, err := rt.Events().Subscribe(ctx, core.SubscribeOptions{SessionID: sess.ID})
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	t.Cleanup(func() { _ = sub.Close() })

	var steerDelivered atomic.Bool
	out, err := rt.ExecuteRun(ctx, run, core.RunExecOptions{
		DrainSteers: func() []core.SteerInput {
			if steerDelivered.CompareAndSwap(false, true) {
				return []core.SteerInput{{Text: "human steer input"}}
			}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("ExecuteRun: %v", err)
	}
	if out.Status != store.RunStatusCompleted || out.CurrentStep != 6 {
		t.Fatalf("run = %+v, want completed at step 6", out)
	}

	stored, err := rt.Store().ListMessages(ctx, sess.ID)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	var userMsgs []store.StoredMessage
	for _, m := range stored {
		if m.Role == model.RoleUser {
			userMsgs = append(userMsgs, m)
		}
	}
	if len(userMsgs) != 7 {
		t.Fatalf("user message count = %d, want 7", len(userMsgs))
	}

	evMetaBySeq := make(map[int64]json.RawMessage)
drainLoop:
	for {
		select {
		case ev := <-sub.Events():
			if ev.Type != core.EventMessageAppended {
				continue
			}
			var data core.MessageEventData
			if err := json.Unmarshal(ev.Data, &data); err != nil {
				t.Fatalf("unmarshal EventMessageAppended: %v", err)
			}
			if len(data.Metadata) == 0 || string(data.Metadata) == "null" {
				t.Fatalf("EventMessageAppended seq=%d emitted empty/null metadata: %s", data.Seq, string(ev.Data))
			}
			if data.Role == model.RoleUser {
				evMetaBySeq[data.Seq] = data.Metadata
			}
		default:
			break drainLoop
		}
	}

	assertRawMeta := func(channel, label string, raw json.RawMessage, wantSynth bool, wantSource string) {
		t.Helper()
		var obj map[string]any
		if err := json.Unmarshal(raw, &obj); err != nil {
			t.Fatalf("%s %s invalid metadata JSON %q: %v", channel, label, string(raw), err)
		}
		syn, _ := obj["synthetic"].(bool)
		src, _ := obj["source"].(string)
		if syn != wantSynth || src != wantSource {
			t.Fatalf("%s %s metadata = %s, want synthetic=%v source=%q", channel, label, string(raw), wantSynth, wantSource)
		}
	}

	wantSpecs := []struct {
		label      string
		wantSynth  bool
		wantSource string
		expectEv   bool
	}{
		{label: "human_initial", wantSynth: false, wantSource: "", expectEv: false},
		{label: "human_steer", wantSynth: false, wantSource: "", expectEv: true},
		{label: "completion_check", wantSynth: true, wantSource: "completion_check", expectEv: true},
		{label: "generic_loop_hook", wantSynth: true, wantSource: "loop_hook", expectEv: true},
		{label: "unknown_source_clamped", wantSynth: true, wantSource: "loop_hook", expectEv: true},
		{label: "spoofed_length_clamped", wantSynth: true, wantSource: "loop_hook", expectEv: true},
		{label: "length_continue", wantSynth: true, wantSource: "length_continue", expectEv: true},
	}

	for i, sp := range wantSpecs {
		m := userMsgs[i]
		assertRawMeta("SQLite", sp.label, m.Metadata, sp.wantSynth, sp.wantSource)
		if !sp.expectEv {
			continue
		}
		evMeta, ok := evMetaBySeq[m.Seq]
		if !ok {
			t.Fatalf("missing EventMessageAppended for %s seq=%d", sp.label, m.Seq)
		}
		assertRawMeta("EventBus", sp.label, evMeta, sp.wantSynth, sp.wantSource)
	}

	finalCallMsgs := prov.Calls()[5].Request.Messages
	var sentUserCount int
	for _, m := range finalCallMsgs {
		if m.Role == model.RoleUser {
			sentUserCount++
		}
	}
	if sentUserCount != 7 {
		t.Fatalf("final provider request user messages = %d, want 7", sentUserCount)
	}

	forked, err := rt.ForkSession(ctx, core.ForkRequest{SourceSessionID: sess.ID, UpToSeq: userMsgs[6].Seq})
	if err != nil {
		t.Fatalf("ForkSession: %v", err)
	}
	forkMsgs, err := rt.Store().ListMessages(ctx, forked.ID)
	if err != nil {
		t.Fatalf("ListMessages(forked): %v", err)
	}
	var forkLast store.StoredMessage
	for _, m := range forkMsgs {
		if m.Role == model.RoleUser {
			forkLast = m
		}
	}
	assertRawMeta("Fork", "length_continue", forkLast.Metadata, true, "length_continue")
}

func TestExecuteRun_PersistsAssistantTTFTMetadata(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	spec := testkit.Spec("anthropic", model.WireAPIAnthropicMessages, "claude-sonnet-4-5")

	t.Run("records_ttft_ms_in_sqlite_and_event_bus", func(t *testing.T) {
		t.Parallel()
		prov := model.NewReplayProvider([]model.ReplayTurn{{
			Events: []model.StreamEvent{
				{Type: model.StreamEventTextDelta, Delta: "hello"},
				{Type: model.StreamEventDone, StopReason: model.StopReasonStop, Usage: testkit.UsageNoCache(12, 4, 0)},
			},
		}})
		rt := newTestRuntime(t,
			core.WithDefaultModel("anthropic/claude-sonnet-4-5"),
			core.WithModelSpec("anthropic/claude-sonnet-4-5", spec),
			core.WithProvider("anthropic", prov),
		)
		sess, run := seedLoopSessionAndRun(t, rt, "", store.RunStatusQueued, "hi")
		sub, err := rt.Events().Subscribe(ctx, core.SubscribeOptions{SessionID: sess.ID, BufferSize: 32})
		if err != nil {
			t.Fatalf("Subscribe: %v", err)
		}
		t.Cleanup(func() { _ = sub.Close() })

		out, err := rt.ExecuteRun(ctx, run, core.RunExecOptions{})
		if err != nil || out.Status != store.RunStatusCompleted {
			t.Fatalf("ExecuteRun = (%+v, %v), want completed", out, err)
		}
		msgs, err := rt.Store().ListMessages(ctx, sess.ID)
		if err != nil {
			t.Fatalf("ListMessages: %v", err)
		}
		var asst store.StoredMessage
		for _, m := range msgs {
			if m.Role == model.RoleAssistant {
				asst = m
			}
		}
		var storedMeta map[string]any
		if err := json.Unmarshal(asst.Metadata, &storedMeta); err != nil {
			t.Fatalf("unmarshal assistant metadata %s: %v", string(asst.Metadata), err)
		}
		val, ok := storedMeta[core.MessageMetadataKeyTTFTMs].(float64)
		if !ok || val < 0 {
			t.Fatalf("stored metadata ttft_ms = %#v (raw=%s), want non-negative number", storedMeta[core.MessageMetadataKeyTTFTMs], string(asst.Metadata))
		}

		sawEventTTFT := false
		for _, ev := range drainSubEvents(sub) {
			if ev.Type != core.EventMessageAppended {
				continue
			}
			var data core.MessageEventData
			if err := json.Unmarshal(ev.Data, &data); err == nil && data.Role == model.RoleAssistant {
				var evMeta map[string]any
				if json.Unmarshal(data.Metadata, &evMeta) == nil {
					if _, exists := evMeta[core.MessageMetadataKeyTTFTMs]; exists {
						sawEventTTFT = true
					}
				}
			}
		}
		if !sawEventTTFT {
			t.Fatal("expected EventMessageAppended assistant metadata to contain ttft_ms")
		}
	})

	t.Run("omits_ttft_ms_when_no_stream_delta_received", func(t *testing.T) {
		t.Parallel()
		prov := model.NewReplayProvider([]model.ReplayTurn{{
			Events: []model.StreamEvent{
				{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
			},
		}})
		rt := newTestRuntime(t,
			core.WithDefaultModel("anthropic/claude-sonnet-4-5"),
			core.WithModelSpec("anthropic/claude-sonnet-4-5", spec),
			core.WithProvider("anthropic", prov),
		)
		sess, run := seedLoopSessionAndRun(t, rt, "", store.RunStatusQueued, "hi")
		out, err := rt.ExecuteRun(ctx, run, core.RunExecOptions{})
		if err != nil || out.Status != store.RunStatusCompleted {
			t.Fatalf("ExecuteRun = (%+v, %v), want completed", out, err)
		}
		msgs, err := rt.Store().ListMessages(ctx, sess.ID)
		if err != nil {
			t.Fatalf("ListMessages: %v", err)
		}
		for _, m := range msgs {
			if m.Role != model.RoleAssistant {
				continue
			}
			var meta map[string]any
			if err := json.Unmarshal(m.Metadata, &meta); err != nil {
				t.Fatalf("unmarshal metadata %s: %v", string(m.Metadata), err)
			}
			if _, exists := meta[core.MessageMetadataKeyTTFTMs]; exists {
				t.Fatalf("unexpected ttft_ms in metadata %s when no stream delta emitted", string(m.Metadata))
			}
		}
	})
}
