package core_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/wax0629/eri/internal/testkit"
	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
	"github.com/wax0629/eri/pkg/core/tool"
)

type execEnv struct {
	store   *store.Store
	bus     *core.EventBus
	session store.Session
}

func newExecEnv(t *testing.T) *execEnv {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("store.Open() error: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	sess, err := st.CreateSession(context.Background(), store.Session{
		Title: "action-exec-test", ActiveModel: "anthropic/claude-sonnet-4-5",
	})
	if err != nil {
		t.Fatalf("CreateSession() error: %v", err)
	}
	bus := core.NewEventBus()
	t.Cleanup(func() { _ = bus.Close() })
	return &execEnv{store: st, bus: bus, session: sess}
}

func (e *execEnv) createRun(t *testing.T, profile tool.ToolProfile) store.Run {
	t.Helper()
	run, err := e.store.CreateRun(context.Background(), store.Run{
		SessionID: e.session.ID, ToolProfile: string(profile), Status: store.RunStatusRunning,
	})
	if err != nil {
		t.Fatalf("CreateRun() error: %v", err)
	}
	return run
}

func (e *execEnv) prepareAndCommit(t *testing.T, exec *core.ActionExecutor, run store.Run, stepNo int, uses ...model.ContentBlock) []store.Action {
	t.Helper()
	ctx := context.Background()
	prepared, err := exec.PrepareStepActions(ctx, run, stepNo, uses)
	if err != nil {
		t.Fatalf("PrepareStepActions() error: %v", err)
	}
	// StoredMessage.Content marshals json.RawMessage strictly; substitute prepared valid JSON
	// only for raw non-JSON inputs while keeping valid non-object JSON verbatim in the message.
	msgBlocks := make([]model.ContentBlock, len(uses))
	for i, blk := range uses {
		msgBlocks[i] = blk.Clone()
		if len(blk.ToolInput) > 0 && (!utf8.Valid(blk.ToolInput) || !json.Valid(blk.ToolInput)) {
			msgBlocks[i].ToolInput = prepared[i].ArgsJSON
		}
	}
	_, committed, err := e.store.CommitAssistantStepActions(ctx, store.CommitStepActionsParams{
		RunID: run.ID, ExpectedEpoch: run.Epoch, StepNo: stepNo,
		Message: store.StoredMessage{Role: model.RoleAssistant, Content: msgBlocks, StopReason: model.StopReasonToolUse},
		Actions: prepared,
	})
	if err != nil {
		t.Fatalf("CommitAssistantStepActions() error: %v", err)
	}
	return committed
}

type testTool struct {
	name       string
	sideEffect tool.SideEffect
	calls      atomic.Int32
	execFn     func(ctx context.Context, call tool.Call) (tool.Result, error)
}

func (t *testTool) Name() string                { return t.name }
func (t *testTool) Description() string         { return "test tool " + t.name }
func (t *testTool) Schema() json.RawMessage     { return json.RawMessage(`{"type":"object"}`) }
func (t *testTool) SideEffect() tool.SideEffect { return t.sideEffect }
func (t *testTool) Execute(ctx context.Context, call tool.Call) (tool.Result, error) {
	t.calls.Add(1)
	if t.execFn != nil {
		return t.execFn(ctx, call)
	}
	return tool.Result{Output: t.name + ":" + call.ToolUseID}, nil
}

type testClassifierTool struct {
	testTool
	classifyFn func(ctx context.Context, call tool.Call) (tool.CallMetadata, error)
}

func (t *testClassifierTool) ClassifyCall(ctx context.Context, call tool.Call) (tool.CallMetadata, error) {
	return t.classifyFn(ctx, call)
}

func mustRegistry(t *testing.T, tools ...tool.Tool) *tool.Registry {
	t.Helper()
	reg := tool.NewRegistry()
	if err := reg.Register(tools...); err != nil {
		t.Fatalf("Registry.Register() error: %v", err)
	}
	return reg
}

func mustExecutor(t *testing.T, cfg core.ActionExecutorConfig) *core.ActionExecutor {
	t.Helper()
	exec, err := core.NewActionExecutor(cfg)
	if err != nil {
		t.Fatalf("NewActionExecutor() error: %v", err)
	}
	return exec
}

func recordMax(dst *atomic.Int32, cur int32) {
	for prev := dst.Load(); cur > prev; prev = dst.Load() {
		if dst.CompareAndSwap(prev, cur) {
			return
		}
	}
}

func decodeActionEvents(t *testing.T, events []core.Event) []core.ActionEventData {
	t.Helper()
	out := make([]core.ActionEventData, 0, len(events))
	for i, ev := range events {
		if ev.Type != core.EventActionUpdated {
			t.Fatalf("event[%d].Type = %q, want %q", i, ev.Type, core.EventActionUpdated)
		}
		var data core.ActionEventData
		if err := json.Unmarshal(ev.Data, &data); err != nil {
			t.Fatalf("event[%d] unmarshal ActionEventData: %v", i, err)
		}
		out = append(out, data)
	}
	return out
}

func TestActionExecutorConfigAndInputValidation(t *testing.T) {
	t.Parallel()

	if _, err := core.NewActionExecutor(core.ActionExecutorConfig{}); !errors.Is(err, core.ErrInvalidActionConfig) {
		t.Fatalf("NewActionExecutor(nil store) err = %v, want ErrInvalidActionConfig", err)
	}

	env := newExecEnv(t)
	run := env.createRun(t, tool.ToolProfileFull)
	exec := mustExecutor(t, core.ActionExecutorConfig{Store: env.store})

	if got, err := exec.PrepareStepActions(context.Background(), run, 1, nil); err != nil || len(got) != 0 {
		t.Fatalf("PrepareStepActions(nil) = (%v, %v), want empty nil err", got, err)
	}
	if got, err := exec.ExecuteStepActions(context.Background(), run, nil); err != nil || len(got) != 0 {
		t.Fatalf("ExecuteStepActions(nil) = (%v, %v), want empty nil err", got, err)
	}

	for _, tc := range []struct {
		name   string
		stepNo int
		blocks []model.ContentBlock
	}{
		{"negative step", -1, []model.ContentBlock{testkit.ToolUseBlock("u1", "read", `{}`)}},
		{"non tool_use", 1, []model.ContentBlock{testkit.TextBlock("hi")}},
		{"missing tool_use_id", 1, []model.ContentBlock{testkit.ToolUseBlock("", "read", `{}`)}},
		{"missing tool_name", 1, []model.ContentBlock{testkit.ToolUseBlock("u1", "", `{}`)}},
	} {
		if _, err := exec.PrepareStepActions(context.Background(), run, tc.stepNo, tc.blocks); !errors.Is(err, core.ErrInvalidActionInput) {
			t.Fatalf("PrepareStepActions(%s) err = %v, want ErrInvalidActionInput", tc.name, err)
		}
	}

	valid := store.Action{ID: "act_1", RunID: run.ID, StepNo: 1, ActionIndex: 0, ToolUseID: "u1", ToolName: "read", State: store.ActionStatePending}
	for _, tc := range []struct {
		name    string
		run     store.Run
		actions []store.Action
	}{
		{"empty run id", store.Run{Epoch: 1}, []store.Action{valid}},
		{"zero epoch", store.Run{ID: run.ID, Epoch: 0}, []store.Action{valid}},
		{"missing action id", run, []store.Action{{RunID: run.ID, StepNo: 1, ToolUseID: "u1", ToolName: "read", State: store.ActionStatePending}}},
		{"negative index", run, []store.Action{{ID: "act_1", RunID: run.ID, StepNo: 1, ActionIndex: -1, ToolUseID: "u1", ToolName: "read", State: store.ActionStatePending}}},
		{"mismatched run", run, []store.Action{{ID: "act_1", RunID: "run_other", StepNo: 1, ToolUseID: "u1", ToolName: "read", State: store.ActionStatePending}}},
		{"empty action run_id", run, []store.Action{{ID: "act_1", StepNo: 1, ToolUseID: "u1", ToolName: "read", State: store.ActionStatePending}}},
		{"non-pending running state", run, []store.Action{{ID: "act_1", RunID: run.ID, StepNo: 1, ToolUseID: "u1", ToolName: "read", State: store.ActionStateRunning}}},
		{"empty state", run, []store.Action{{ID: "act_1", RunID: run.ID, StepNo: 1, ToolUseID: "u1", ToolName: "read"}}},
		{"duplicate id", run, []store.Action{valid, {ID: "act_1", RunID: run.ID, StepNo: 1, ActionIndex: 1, ToolUseID: "u2", ToolName: "read", State: store.ActionStatePending}}},
		{"duplicate index", run, []store.Action{valid, {ID: "act_2", RunID: run.ID, StepNo: 1, ActionIndex: 0, ToolUseID: "u2", ToolName: "read", State: store.ActionStatePending}}},
		{"mismatched step_no", run, []store.Action{valid, {ID: "act_2", RunID: run.ID, StepNo: 2, ActionIndex: 1, ToolUseID: "u2", ToolName: "read", State: store.ActionStatePending}}},
	} {
		if _, err := exec.ExecuteStepActions(context.Background(), tc.run, tc.actions); !errors.Is(err, core.ErrInvalidActionInput) {
			t.Fatalf("ExecuteStepActions(%s) err = %v, want ErrInvalidActionInput", tc.name, err)
		}
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := exec.PrepareStepActions(canceledCtx, run, 1, []model.ContentBlock{testkit.ToolUseBlock("u1", "read", `{}`)}); !errors.Is(err, context.Canceled) {
		t.Fatalf("PrepareStepActions(canceled) err = %v, want context.Canceled", err)
	}
	if _, err := exec.ExecuteStepActions(canceledCtx, run, []store.Action{valid}); !errors.Is(err, context.Canceled) {
		t.Fatalf("ExecuteStepActions(canceled) err = %v, want context.Canceled", err)
	}
}

func TestPrepareStepActionsConservativeSideEffectAndBadArgsCommit(t *testing.T) {
	t.Parallel()

	env := newExecEnv(t)
	run := env.createRun(t, tool.ToolProfileFull)

	mcp := &testClassifierTool{
		testTool: testTool{name: "call_mcp_tool", sideEffect: tool.SideEffectUnknown},
		classifyFn: func(_ context.Context, call tool.Call) (tool.CallMetadata, error) {
			var args struct {
				Target string `json:"target"`
			}
			_ = json.Unmarshal(call.Input, &args)
			switch args.Target {
			case "ro":
				return tool.CallMetadata{ResolvedTarget: "srv/ro", SideEffect: tool.SideEffectReadOnly}, nil
			case "rw":
				return tool.CallMetadata{ResolvedTarget: "srv/rw", SideEffect: tool.SideEffectMutating}, nil
			default:
				return tool.CallMetadata{ResolvedTarget: "srv/bad"}, errors.New("unknown mcp target")
			}
		},
	}
	reg := mustRegistry(t,
		&testTool{name: "read", sideEffect: tool.SideEffectReadOnly},
		&testTool{name: "write", sideEffect: tool.SideEffectMutating},
		&testTool{name: "opaque", sideEffect: tool.SideEffectUnknown},
		mcp,
	)
	exec := mustExecutor(t, core.ActionExecutorConfig{Store: env.store, Tools: reg})

	cases := []struct {
		block      model.ContentBlock
		wantSE     bool
		wantTarget string
		wantArgs   string
	}{
		{testkit.ToolUseBlock("u0", "read", ""), false, "", "{}"},
		{testkit.ToolUseBlock("u1", "read", " { \n \"path\" : \"a.go\" } "), false, "", `{"path":"a.go"}`},
		{testkit.ToolUseBlock("u2", "write", `{"path":"a.go"}`), true, "", `{"path":"a.go"}`},
		{testkit.ToolUseBlock("u3", "opaque", `{}`), true, "", `{}`},
		{testkit.ToolUseBlock("u4", "call_mcp_tool", `{"target":"ro"}`), false, "srv/ro", `{"target":"ro"}`},
		{testkit.ToolUseBlock("u5", "call_mcp_tool", `{"target":"rw"}`), true, "srv/rw", `{"target":"rw"}`},
		{testkit.ToolUseBlock("u6", "call_mcp_tool", `{"target":"err"}`), true, "srv/bad", `{"target":"err"}`},
		{testkit.ToolUseBlock("u7", "missing_tool", `{}`), true, "", `{}`},
		{testkit.ToolUseBlock("u8", "read", `{broken`), true, "", ""},
		{testkit.ToolUseBlock("u9", "read", `["not","object"]`), true, "", ""},
		{testkit.ToolUseBlock("u10", "read", `"just-string"`), true, "", ""},
		{testkit.ToolUseBlock("u11", "read", `42`), true, "", ""},
		{testkit.ToolUseBlock("u12", "read", `null`), true, "", ""},
		{testkit.ToolUseBlock("u13", "read", "{\"k\":\"\xff\"}"), true, "", ""},
		{testkit.ToolUseBlock("u14", "read", `{"__eri_invalid_args__":true,"reason":"`+strings.Repeat("x", 600)+`"}`), true, "", ""},
		{testkit.ToolUseBlock("u15", "read", `{"__eri_invalid_args__":true,"reason":123,"raw":[]}`), true, "", ""},
		{testkit.ToolUseBlock("u16", "read", `{"\u005f_eri_invalid_args__":true}`), true, "", ""},
		{testkit.ToolUseBlock("u17", "read", `{"note":"mentions __eri_invalid_args__","__ERI_INVALID_ARGS__":true}`), false, "", `{"note":"mentions __eri_invalid_args__","__ERI_INVALID_ARGS__":true}`},
	}

	uses := make([]model.ContentBlock, len(cases))
	for i, tc := range cases {
		uses[i] = tc.block
	}
	committed := env.prepareAndCommit(t, exec, run, 1, uses...)
	for i, tc := range cases {
		act := committed[i]
		if act.ActionIndex != i || act.State != store.ActionStatePending || act.SideEffect != tc.wantSE || act.ResolvedTarget != tc.wantTarget {
			t.Fatalf("action[%d] = (idx=%d state=%q se=%v target=%q), want (idx=%d pending se=%v target=%q)",
				i, act.ActionIndex, act.State, act.SideEffect, act.ResolvedTarget, i, tc.wantSE, tc.wantTarget)
		}
		if tc.wantArgs != "" && string(act.ArgsJSON) != tc.wantArgs {
			t.Fatalf("action[%d] ArgsJSON = %s, want %s", i, act.ArgsJSON, tc.wantArgs)
		}
	}

	// Cancellation during PrepareStepActions classifier call aborts immediately.
	ctx, cancel := context.WithCancel(context.Background())
	cancelTool := &testClassifierTool{
		testTool: testTool{name: "cancel_cls", sideEffect: tool.SideEffectUnknown},
		classifyFn: func(c context.Context, _ tool.Call) (tool.CallMetadata, error) {
			cancel()
			return tool.CallMetadata{}, c.Err()
		},
	}
	exec2 := mustExecutor(t, core.ActionExecutorConfig{Store: env.store, Tools: mustRegistry(t, cancelTool)})
	if _, err := exec2.PrepareStepActions(ctx, run, 2, []model.ContentBlock{testkit.ToolUseBlock("c0", "cancel_cls", `{}`)}); !errors.Is(err, context.Canceled) {
		t.Fatalf("PrepareStepActions(classifier cancel) err = %v, want context.Canceled", err)
	}
}

func TestExecuteStepActionsReadOnlyConcurrentBarrier(t *testing.T) {
	t.Parallel()

	env := newExecEnv(t)
	run := env.createRun(t, tool.ToolProfileFull)
	sub := mustSubscribe(t, env.bus, core.SubscribeOptions{SessionID: env.session.ID})
	t.Cleanup(func() { _ = sub.Close() })

	var inFlight, maxInFlight, arrived atomic.Int32
	allArrived, slot2Done := make(chan struct{}), make(chan struct{})

	readTool := &testTool{
		name: "read", sideEffect: tool.SideEffectReadOnly,
		execFn: func(ctx context.Context, call tool.Call) (tool.Result, error) {
			recordMax(&maxInFlight, inFlight.Add(1))
			defer inFlight.Add(-1)
			if arrived.Add(1) == 3 {
				close(allArrived)
			}
			select {
			case <-allArrived:
			case <-ctx.Done():
				return tool.Result{}, ctx.Err()
			}
			if call.ToolUseID == "call_0" {
				select {
				case <-slot2Done:
				case <-ctx.Done():
					return tool.Result{}, ctx.Err()
				}
			}
			if call.ToolUseID == "call_2" {
				close(slot2Done)
			}
			return tool.Result{Output: "ok:" + call.ToolUseID}, nil
		},
	}

	exec := mustExecutor(t, core.ActionExecutorConfig{
		Store: env.store, Tools: mustRegistry(t, readTool), Events: env.bus,
	})
	actions := env.prepareAndCommit(t, exec, run, 1,
		testkit.ToolUseBlock("call_0", "read", `{"i":0}`),
		testkit.ToolUseBlock("call_1", "read", `{"i":1}`),
		testkit.ToolUseBlock("call_2", "read", `{"i":2}`),
	)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// Pass actions shuffled to prove strict ActionIndex output ordering.
	blocks, err := exec.ExecuteStepActions(ctx, run, []store.Action{actions[2], actions[0], actions[1]})
	if err != nil {
		t.Fatalf("ExecuteStepActions() error: %v", err)
	}
	if maxInFlight.Load() <= 1 {
		t.Fatalf("max concurrent in-flight = %d, want > 1", maxInFlight.Load())
	}
	for i, blk := range blocks {
		wantID := fmt.Sprintf("call_%d", i)
		if blk.Type != model.BlockTypeToolResult || blk.ToolUseID != wantID || blk.IsError || blk.ToolOutput != "ok:"+wantID {
			t.Fatalf("blocks[%d] = %+v, want tool_result(%s)", i, blk, wantID)
		}
	}

	stored, err := env.store.ListActionsByRun(context.Background(), run.ID)
	if err != nil {
		t.Fatalf("ListActionsByRun() error: %v", err)
	}
	for i, act := range stored {
		if act.State != store.ActionStateAccepted || act.StartedAt == nil || act.FinishedAt == nil {
			t.Fatalf("stored[%d] = (%q, started=%v, finished=%v), want ACCEPTED", i, act.State, act.StartedAt, act.FinishedAt)
		}
	}

	evs := readN(t, sub, 6)
	for i, ev := range evs {
		if ev.SessionID != env.session.ID || ev.RunID != run.ID || ev.StepNo != 1 {
			t.Fatalf("event[%d] envelope = (%q,%q,%d), want (%q,%q,1)", i, ev.SessionID, ev.RunID, ev.StepNo, env.session.ID, run.ID)
		}
	}
	var runningCnt, acceptedCnt int
	for _, d := range decodeActionEvents(t, evs) {
		if d.ActionID == "" || d.ToolName != "read" || d.SideEffect {
			t.Fatalf("unexpected ActionEventData: %+v", d)
		}
		switch d.State {
		case store.ActionStateRunning:
			runningCnt++
		case store.ActionStateAccepted:
			acceptedCnt++
		default:
			t.Fatalf("unexpected EventActionUpdated state %q", d.State)
		}
	}
	if runningCnt != 3 || acceptedCnt != 3 {
		t.Fatalf("event states running=%d accepted=%d, want 3/3", runningCnt, acceptedCnt)
	}
}

func TestExecuteStepActionsSerialWhenAnySideEffect(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name           string
		middleSE       tool.SideEffect
		dynamicPrepare tool.SideEffect
		dynamicExec    tool.SideEffect
	}{
		{"static mutating", tool.SideEffectMutating, "", ""},
		{"static unknown", tool.SideEffectUnknown, "", ""},
		{"classifier unknown", tool.SideEffectUnknown, tool.SideEffectUnknown, tool.SideEffectUnknown},
		{"snapshot side_effect=true stays serial", tool.SideEffectUnknown, tool.SideEffectMutating, tool.SideEffectReadOnly},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := newExecEnv(t)
			run := env.createRun(t, tool.ToolProfileFull)

			var (
				inFlight, maxInFlight atomic.Int32
				mu                    sync.Mutex
				execOrder             []string
				liveSE                atomic.Value
			)
			probeExec := func(_ context.Context, call tool.Call) (tool.Result, error) {
				recordMax(&maxInFlight, inFlight.Add(1))
				defer inFlight.Add(-1)
				runtime.Gosched()
				mu.Lock()
				execOrder = append(execOrder, call.ToolUseID)
				mu.Unlock()
				return tool.Result{Output: "done:" + call.ToolUseID}, nil
			}

			readT := &testTool{name: "read", sideEffect: tool.SideEffectReadOnly, execFn: probeExec}
			var midT tool.Tool = &testTool{name: "mid", sideEffect: tc.middleSE, execFn: probeExec}
			if tc.dynamicPrepare != "" {
				liveSE.Store(tc.dynamicPrepare)
				midT = &testClassifierTool{
					testTool: testTool{name: "mid", sideEffect: tc.middleSE, execFn: probeExec},
					classifyFn: func(_ context.Context, _ tool.Call) (tool.CallMetadata, error) {
						return tool.CallMetadata{ResolvedTarget: "srv/mid", SideEffect: liveSE.Load().(tool.SideEffect)}, nil
					},
				}
			}

			exec := mustExecutor(t, core.ActionExecutorConfig{Store: env.store, Tools: mustRegistry(t, readT, midT)})
			actions := env.prepareAndCommit(t, exec, run, 1,
				testkit.ToolUseBlock("u0", "read", `{}`),
				testkit.ToolUseBlock("u1", "mid", `{}`),
				testkit.ToolUseBlock("u2", "read", `{}`),
			)
			if tc.dynamicExec != "" {
				liveSE.Store(tc.dynamicExec)
			}

			blocks, err := exec.ExecuteStepActions(context.Background(), run, actions)
			if err != nil {
				t.Fatalf("ExecuteStepActions() error: %v", err)
			}
			wantOrder := []string{"u0", "u1", "u2"}
			if maxInFlight.Load() != 1 || !slices.Equal(execOrder, wantOrder) {
				t.Fatalf("maxInFlight=%d order=%v, want 1 and %v", maxInFlight.Load(), execOrder, wantOrder)
			}
			for i, blk := range blocks {
				if blk.ToolUseID != wantOrder[i] || blk.IsError {
					t.Fatalf("blocks[%d] = %+v, want %s non-error", i, blk, wantOrder[i])
				}
			}
		})
	}
}

func TestExecuteStepActionsPreExecutionBlockedZeroExec(t *testing.T) {
	t.Parallel()

	env := newExecEnv(t)
	run := env.createRun(t, tool.ToolProfileReadOnly)
	sub := mustSubscribe(t, env.bus, core.SubscribeOptions{SessionID: env.session.ID})
	t.Cleanup(func() { _ = sub.Close() })

	var observedInput string
	readT := &testTool{
		name: "read", sideEffect: tool.SideEffectReadOnly,
		execFn: func(_ context.Context, call tool.Call) (tool.Result, error) {
			observedInput = string(call.Input)
			return tool.Result{Output: "read:" + call.ToolUseID}, nil
		},
	}
	writeT := &testTool{name: "write", sideEffect: tool.SideEffectMutating}
	deniedReadT := &testTool{name: "secret_read", sideEffect: tool.SideEffectReadOnly}
	errPolicyT := &testTool{name: "flaky_policy_read", sideEffect: tool.SideEffectReadOnly}
	mcpT := &testClassifierTool{
		testTool: testTool{name: "call_mcp_tool", sideEffect: tool.SideEffectUnknown},
		classifyFn: func(_ context.Context, call tool.Call) (tool.CallMetadata, error) {
			switch {
			case strings.Contains(string(call.Input), `"fail"`):
				return tool.CallMetadata{}, errors.New("mcp server offline")
			case strings.Contains(string(call.Input), `"mutating"`):
				return tool.CallMetadata{ResolvedTarget: "mcp/rw", SideEffect: tool.SideEffectMutating}, nil
			case strings.Contains(string(call.Input), `"unknown"`):
				return tool.CallMetadata{ResolvedTarget: "mcp/unk", SideEffect: tool.SideEffectUnknown}, nil
			default:
				return tool.CallMetadata{ResolvedTarget: "mcp/ro", SideEffect: tool.SideEffectReadOnly}, nil
			}
		},
	}

	var sawMCPReq tool.PolicyRequest
	customPolicies := tool.NewPolicyChain(tool.PolicyHookFunc(func(_ context.Context, req tool.PolicyRequest) (tool.PolicyDecision, error) {
		// Mutate copies inside PolicyHook to prove isolation from Tool.Execute.
		if len(req.Call.Input) > 0 {
			req.Call.Input[0] = 'X'
		}
		if len(req.Definition.Parameters) > 0 {
			req.Definition.Parameters[0] = 'X'
		}
		switch req.Call.ToolName {
		case "secret_read":
			return tool.DenyDecision("forbidden secret path"), nil
		case "flaky_policy_read":
			return tool.PolicyDecision{}, errors.New("policy backend unavailable")
		case "call_mcp_tool":
			sawMCPReq = req
			return tool.AllowDecision(), nil
		default:
			return tool.AllowDecision(), nil
		}
	}))

	exec := mustExecutor(t, core.ActionExecutorConfig{
		Store:      env.store,
		Tools:      mustRegistry(t, readT, writeT, deniedReadT, errPolicyT, mcpT),
		Policies:   customPolicies,
		Events:     env.bus,
		FilterOpts: []tool.FilterOption{tool.WithAllowReadOnlyUnknown("call_mcp_tool")},
	})

	actions := env.prepareAndCommit(t, exec, run, 1,
		testkit.ToolUseBlock("u0", "unregistered_tool", `{}`),                                 // unregistered
		testkit.ToolUseBlock("u1", "read", `{broken`),                                         // malformed JSON
		testkit.ToolUseBlock("u2", "read", `["array"]`),                                       // non-object JSON
		testkit.ToolUseBlock("u3", "read", `{"__eri_invalid_args__":true,"reason":"   "}`),    // spoofed blank reason
		testkit.ToolUseBlock("u4", "read", `{"__eri_invalid_args__":true,"reason":123}`),      // spoofed non-string reason
		testkit.ToolUseBlock("u5", "read", `{"\u005f_eri_invalid_args__":true}`),              // Unicode-escaped sentinel key
		testkit.ToolUseBlock("u6", "write", `{"path":"a.go"}`),                                // readonly profile deny
		testkit.ToolUseBlock("u7", "call_mcp_tool", `{"mode":"mutating"}`),                    // allowlisted MCP resolved mutating
		testkit.ToolUseBlock("u8", "call_mcp_tool", `{"mode":"unknown"}`),                     // allowlisted MCP resolved unknown
		testkit.ToolUseBlock("u9", "secret_read", `{}`),                                       // PolicyDeny
		testkit.ToolUseBlock("u10", "flaky_policy_read", `{}`),                                // PolicyHook error (fail-closed)
		testkit.ToolUseBlock("u11", "call_mcp_tool", `{"mode":"fail"}`),                       // ClassifyCall error (fail-closed)
		testkit.ToolUseBlock("u12", "read", `{"path":"ok.go","note":"__eri_invalid_args__"}`), // allowed read_only mentioning sentinel in value
		testkit.ToolUseBlock("u13", "call_mcp_tool", `{"mode":"readonly"}`),                   // allowlisted RO MCP
	)

	blocks, err := exec.ExecuteStepActions(context.Background(), run, actions)
	if err != nil {
		t.Fatalf("ExecuteStepActions() error: %v", err)
	}
	if writeT.calls.Load() != 0 || deniedReadT.calls.Load() != 0 || errPolicyT.calls.Load() != 0 {
		t.Fatalf("blocked tool execute counts write=%d secret=%d errPolicy=%d, want all 0",
			writeT.calls.Load(), deniedReadT.calls.Load(), errPolicyT.calls.Load())
	}
	if readT.calls.Load() != 1 || mcpT.calls.Load() != 1 || observedInput != `{"path":"ok.go","note":"__eri_invalid_args__"}` {
		t.Fatalf("allowed counts read=%d mcp=%d observedInput=%q", readT.calls.Load(), mcpT.calls.Load(), observedInput)
	}
	if sawMCPReq.Profile != tool.ToolProfileReadOnly || sawMCPReq.ResolvedTarget != "mcp/ro" ||
		sawMCPReq.EffectiveSideEffect != tool.SideEffectReadOnly || sawMCPReq.Call.ActionID != actions[13].ID ||
		sawMCPReq.Call.RunID != run.ID || sawMCPReq.Call.SessionID != env.session.ID || sawMCPReq.Call.StepNo != 1 {
		t.Fatalf("unexpected PolicyRequest forwarded to custom hook: %+v", sawMCPReq)
	}

	stored, err := env.store.ListActionsByRun(context.Background(), run.ID)
	if err != nil {
		t.Fatalf("ListActionsByRun() error: %v", err)
	}
	for i := 0; i < 12; i++ {
		if stored[i].State != store.ActionStateBlocked || strings.TrimSpace(stored[i].ErrorMessage) == "" || !blocks[i].IsError || blocks[i].ToolOutput == "" {
			t.Fatalf("blocked[%d] db=(%q,%q) block=%+v", i, stored[i].State, stored[i].ErrorMessage, blocks[i])
		}
	}
	for _, idx := range []int{3, 4, 5} {
		if !strings.Contains(stored[idx].ErrorMessage, "reserved sentinel key") {
			t.Fatalf("stored[%d] sentinel reason = %q, want trusted reserved sentinel reason", idx, stored[idx].ErrorMessage)
		}
	}
	for i := 12; i < 14; i++ {
		if stored[i].State != store.ActionStateAccepted || blocks[i].IsError {
			t.Fatalf("allowed[%d] db=%q block=%+v, want ACCEPTED non-error", i, stored[i].State, blocks[i])
		}
	}

	blockedEvents := 0
	for _, d := range decodeActionEvents(t, readN(t, sub, 16)) {
		if d.State == store.ActionStateBlocked {
			blockedEvents++
		}
	}
	if blockedEvents != 12 {
		t.Fatalf("blocked EventActionUpdated count = %d, want 12", blockedEvents)
	}

	// Direct ExecuteStepActions call with raw Unicode-escaped sentinel key (bypassing PrepareStepActions)
	// must also be blocked with zero executions.
	_, rawEscaped, err := env.store.CommitAssistantStepActions(context.Background(), store.CommitStepActionsParams{
		RunID: run.ID, ExpectedEpoch: run.Epoch, StepNo: 2,
		Message: store.StoredMessage{Role: model.RoleAssistant, Content: []model.ContentBlock{testkit.ToolUseBlock("raw_esc", "read", `{"\u005f_eri_invalid_args__":true}`)}, StopReason: model.StopReasonToolUse},
		Actions: []store.Action{{ToolUseID: "raw_esc", ToolName: "read", ArgsJSON: json.RawMessage(`{"\u005f_eri_invalid_args__":true}`), SideEffect: true}},
	})
	if err != nil {
		t.Fatalf("CommitAssistantStepActions(raw escaped) error: %v", err)
	}
	if escBlocks, err := exec.ExecuteStepActions(context.Background(), run, rawEscaped); err != nil || len(escBlocks) != 1 || !escBlocks[0].IsError || readT.calls.Load() != 1 {
		t.Fatalf("raw escaped sentinel = (%+v, %v) calls=%d, want 1 blocked result and 0 new executions", escBlocks, err, readT.calls.Load())
	}

	// Risk escalation after commit (read_only snapshot -> live mutating/unknown under full profile)
	// must fail closed to BLOCKED with zero execution so SideEffect=false can never run a mutation.
	envEsc := newExecEnv(t)
	fullRun := envEsc.createRun(t, tool.ToolProfileFull)
	var liveSE atomic.Value
	liveSE.Store(tool.SideEffectReadOnly)
	escalatingT := &testClassifierTool{
		testTool: testTool{name: "dyn_mcp", sideEffect: tool.SideEffectUnknown},
		classifyFn: func(_ context.Context, call tool.Call) (tool.CallMetadata, error) {
			if strings.Contains(string(call.Input), `"unk"`) && liveSE.Load() != tool.SideEffectReadOnly {
				return tool.CallMetadata{ResolvedTarget: "srv/unk", SideEffect: tool.SideEffectUnknown}, nil
			}
			return tool.CallMetadata{ResolvedTarget: "srv/mut", SideEffect: liveSE.Load().(tool.SideEffect)}, nil
		},
	}
	safeReadT := &testTool{name: "read", sideEffect: tool.SideEffectReadOnly}
	escExec := mustExecutor(t, core.ActionExecutorConfig{Store: envEsc.store, Tools: mustRegistry(t, escalatingT, safeReadT)})
	escActions := envEsc.prepareAndCommit(t, escExec, fullRun, 1,
		testkit.ToolUseBlock("e0", "dyn_mcp", `{"kind":"mut"}`),
		testkit.ToolUseBlock("e1", "dyn_mcp", `{"kind":"unk"}`),
		testkit.ToolUseBlock("e2", "read", `{}`),
	)
	if escActions[0].SideEffect || escActions[1].SideEffect {
		t.Fatalf("expected initial read_only snapshot (SideEffect=false), got (%v, %v)", escActions[0].SideEffect, escActions[1].SideEffect)
	}
	liveSE.Store(tool.SideEffectMutating)

	escResults, err := escExec.ExecuteStepActions(context.Background(), fullRun, escActions)
	if err != nil {
		t.Fatalf("ExecuteStepActions(escalated) error: %v", err)
	}
	if escalatingT.calls.Load() != 0 || safeReadT.calls.Load() != 1 {
		t.Fatalf("escalatingCalls=%d safeReadCalls=%d, want 0/1", escalatingT.calls.Load(), safeReadT.calls.Load())
	}
	escStored, err := envEsc.store.ListActionsByRun(context.Background(), fullRun.ID)
	if err != nil {
		t.Fatalf("ListActionsByRun(escalated) error: %v", err)
	}
	for i := 0; i < 2; i++ {
		if escStored[i].State != store.ActionStateBlocked || !strings.Contains(escStored[i].ErrorMessage, "escalated") || !escResults[i].IsError {
			t.Fatalf("escalated[%d] db=(%q,%q) res=%+v, want BLOCKED with escalated error", i, escStored[i].State, escStored[i].ErrorMessage, escResults[i])
		}
	}
	if escStored[2].State != store.ActionStateAccepted || escResults[2].IsError {
		t.Fatalf("sibling read db=%q res=%+v, want ACCEPTED non-error", escStored[2].State, escResults[2])
	}

	// Nil Tools registry must block all actions cleanly.
	nilExec := mustExecutor(t, core.ActionExecutorConfig{Store: env.store})
	a2 := env.prepareAndCommit(t, nilExec, run, 3, testkit.ToolUseBlock("n0", "read", `{}`))
	if b2, err := nilExec.ExecuteStepActions(context.Background(), run, a2); err != nil || len(b2) != 1 || !b2[0].IsError {
		t.Fatalf("nil-tools ExecuteStepActions = (%+v, %v), want 1 blocked error result", b2, err)
	}
}

func TestExecuteStepActionsToolErrorsSummariesAndClosedBus(t *testing.T) {
	t.Parallel()

	env := newExecEnv(t)
	run := env.createRun(t, tool.ToolProfileFull)
	_ = env.bus.Close()

	longOut := strings.Repeat("中文", 300)
	errTool := &testTool{
		name: "boom", sideEffect: tool.SideEffectReadOnly,
		execFn: func(context.Context, tool.Call) (tool.Result, error) { return tool.Result{}, errors.New("io timeout") },
	}
	editTool := &testTool{
		name: "edit", sideEffect: tool.SideEffectMutating,
		execFn: func(context.Context, tool.Call) (tool.Result, error) {
			return tool.Result{
				Output: longOut, EditDiffRef: "diff_act_1",
				Media: &model.Media{MIME: "image/png", URL: "file://x.png"},
			}, nil
		},
	}
	emptyErrTool := &testTool{
		name: "empty_err", sideEffect: tool.SideEffectReadOnly,
		execFn: func(context.Context, tool.Call) (tool.Result, error) { return tool.Result{IsError: true}, nil },
	}

	exec := mustExecutor(t, core.ActionExecutorConfig{
		Store: env.store, Tools: mustRegistry(t, errTool, editTool, emptyErrTool), Events: env.bus,
	})
	actions := env.prepareAndCommit(t, exec, run, 1,
		testkit.ToolUseBlock("e0", "boom", `{}`),
		testkit.ToolUseBlock("e1", "edit", `{}`),
		testkit.ToolUseBlock("e2", "empty_err", `{}`),
	)

	blocks, err := exec.ExecuteStepActions(context.Background(), run, actions)
	if err != nil {
		t.Fatalf("ExecuteStepActions() error: %v", err)
	}
	if !blocks[0].IsError || blocks[0].ToolOutput != "io timeout" || !blocks[2].IsError {
		t.Fatalf("error blocks = (%+v, %+v)", blocks[0], blocks[2])
	}
	if blocks[1].IsError || blocks[1].ToolOutput != longOut || blocks[1].Media == nil || blocks[1].Media.MIME != "image/png" {
		t.Fatalf("blocks[1] did not preserve full output/media: %+v", blocks[1])
	}

	stored, err := env.store.ListActionsByRun(context.Background(), run.ID)
	if err != nil {
		t.Fatalf("ListActionsByRun() error: %v", err)
	}
	if stored[0].ErrorMessage != "io timeout" || stored[1].EditDiffRef != "diff_act_1" ||
		!strings.HasSuffix(stored[1].ResultSummary, "...") || !utf8.ValidString(stored[1].ResultSummary) ||
		stored[2].ErrorMessage == "" {
		t.Fatalf("unexpected persisted summaries/errors: %+v", stored)
	}
}

func TestExecuteStepActionsStaleEpochAndCancellation(t *testing.T) {
	t.Parallel()

	t.Run("stale epoch aborts before invoking tool", func(t *testing.T) {
		t.Parallel()
		env := newExecEnv(t)
		run := env.createRun(t, tool.ToolProfileFull)
		readT := &testTool{name: "read", sideEffect: tool.SideEffectReadOnly}
		exec := mustExecutor(t, core.ActionExecutorConfig{Store: env.store, Tools: mustRegistry(t, readT)})
		actions := env.prepareAndCommit(t, exec, run, 1,
			testkit.ToolUseBlock("s0", "read", `{}`),
			testkit.ToolUseBlock("s1", "read", `{}`),
		)
		if _, err := env.store.AcquireRunLease(context.Background(), run.ID, run.Epoch); err != nil {
			t.Fatalf("AcquireRunLease() error: %v", err)
		}
		if _, err := exec.ExecuteStepActions(context.Background(), run, actions); !errors.Is(err, store.ErrStaleEpoch) {
			t.Fatalf("err = %v, want ErrStaleEpoch", err)
		}
		// Stale epoch on a Stage-A BLOCKED transition also aborts immediately.
		blockedAct := actions[0]
		blockedAct.ToolName = "unregistered"
		if _, err := exec.ExecuteStepActions(context.Background(), run, []store.Action{blockedAct}); !errors.Is(err, store.ErrStaleEpoch) {
			t.Fatalf("blocked stale epoch err = %v, want ErrStaleEpoch", err)
		}
		if readT.calls.Load() != 0 {
			t.Fatalf("readT.calls = %d, want 0", readT.calls.Load())
		}
	})

	t.Run("stale epoch mid-concurrent step cancels siblings and returns ErrStaleEpoch", func(t *testing.T) {
		t.Parallel()
		env := newExecEnv(t)
		run := env.createRun(t, tool.ToolProfileFull)
		started, siblingCanceled := make(chan struct{}), make(chan struct{})
		readT := &testTool{
			name: "read", sideEffect: tool.SideEffectReadOnly,
			execFn: func(ctx context.Context, call tool.Call) (tool.Result, error) {
				if call.ToolUseID == "c0" {
					select {
					case <-started:
					case <-ctx.Done():
						return tool.Result{}, ctx.Err()
					}
					if _, err := env.store.AcquireRunLease(context.Background(), run.ID, run.Epoch); err != nil {
						return tool.Result{}, err
					}
					return tool.Result{Output: "stale on accept"}, nil
				}
				close(started)
				<-ctx.Done()
				close(siblingCanceled)
				return tool.Result{}, ctx.Err()
			},
		}
		exec := mustExecutor(t, core.ActionExecutorConfig{Store: env.store, Tools: mustRegistry(t, readT)})
		actions := env.prepareAndCommit(t, exec, run, 1,
			testkit.ToolUseBlock("c0", "read", `{}`),
			testkit.ToolUseBlock("c1", "read", `{}`),
		)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := exec.ExecuteStepActions(ctx, run, actions); !errors.Is(err, store.ErrStaleEpoch) {
			t.Fatalf("err = %v, want ErrStaleEpoch", err)
		}
		select {
		case <-siblingCanceled:
		default:
			t.Fatalf("expected sibling goroutine to observe child context cancellation")
		}
	})

	t.Run("ctx cancellation during tool execution stops remaining actions", func(t *testing.T) {
		t.Parallel()
		env := newExecEnv(t)
		run := env.createRun(t, tool.ToolProfileFull)
		entered := make(chan struct{})
		secondT := &testTool{name: "second", sideEffect: tool.SideEffectMutating}
		firstT := &testTool{
			name: "first", sideEffect: tool.SideEffectMutating,
			execFn: func(ctx context.Context, _ tool.Call) (tool.Result, error) {
				close(entered)
				<-ctx.Done()
				// Even a non-cooperative tool returning nil error after cancel must never be marked ACCEPTED.
				return tool.Result{Output: "late output"}, nil
			},
		}
		exec := mustExecutor(t, core.ActionExecutorConfig{Store: env.store, Tools: mustRegistry(t, firstT, secondT)})
		actions := env.prepareAndCommit(t, exec, run, 1,
			testkit.ToolUseBlock("k0", "first", `{}`),
			testkit.ToolUseBlock("k1", "second", `{}`),
		)
		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() { _, err := exec.ExecuteStepActions(ctx, run, actions); errCh <- err }()
		select {
		case <-entered:
			cancel()
		case err := <-errCh:
			cancel()
			t.Fatalf("ExecuteStepActions exited early before entering tool: %v", err)
		}

		if err := <-errCh; !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		stored, err := env.store.ListActionsByRun(context.Background(), run.ID)
		if err != nil {
			t.Fatalf("ListActionsByRun() error: %v", err)
		}
		if secondT.calls.Load() != 0 || stored[0].State != store.ActionStateRunning || stored[1].State != store.ActionStatePending {
			t.Fatalf("secondCalls=%d states=(%q,%q), want 0 and (running,pending)", secondT.calls.Load(), stored[0].State, stored[1].State)
		}
		// Re-submitting reloaded running actions (even under a denying policy) must be rejected
		// instead of overwriting running -> BLOCKED or masking unconfirmed side effects.
		denyAllExec := mustExecutor(t, core.ActionExecutorConfig{
			Store: env.store, Tools: mustRegistry(t, firstT, secondT),
			Policies: tool.NewPolicyChain(tool.PolicyHookFunc(func(context.Context, tool.PolicyRequest) (tool.PolicyDecision, error) {
				return tool.DenyDecision("deny on resubmission"), nil
			})),
		})
		if _, err := denyAllExec.ExecuteStepActions(context.Background(), run, stored); !errors.Is(err, core.ErrInvalidActionInput) {
			t.Fatalf("resubmit running actions err = %v, want ErrInvalidActionInput", err)
		}
		afterResubmit, err := env.store.GetAction(context.Background(), stored[0].ID)
		if err != nil || afterResubmit.State != store.ActionStateRunning {
			t.Fatalf("running action state after rejected resubmit = (%q, %v), want running", afterResubmit.State, err)
		}
	})

	t.Run("ctx cancellation during policy hook aborts without marking BLOCKED", func(t *testing.T) {
		t.Parallel()
		env := newExecEnv(t)
		run := env.createRun(t, tool.ToolProfileFull)
		ctx, cancel := context.WithCancel(context.Background())
		readT := &testTool{name: "read", sideEffect: tool.SideEffectReadOnly}
		policies := tool.NewPolicyChain(tool.PolicyHookFunc(func(c context.Context, _ tool.PolicyRequest) (tool.PolicyDecision, error) {
			cancel()
			return tool.PolicyDecision{}, c.Err()
		}))
		exec := mustExecutor(t, core.ActionExecutorConfig{
			Store: env.store, Tools: mustRegistry(t, readT), Policies: policies,
		})
		actions := env.prepareAndCommit(t, exec, run, 1, testkit.ToolUseBlock("p0", "read", `{}`))
		if _, err := exec.ExecuteStepActions(ctx, run, actions); !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		stored, err := env.store.ListActionsByRun(context.Background(), run.ID)
		if err != nil {
			t.Fatalf("ListActionsByRun() error: %v", err)
		}
		if stored[0].State != store.ActionStatePending || readT.calls.Load() != 0 {
			t.Fatalf("state=%q calls=%d, want pending and 0 calls", stored[0].State, readT.calls.Load())
		}
	})

	t.Run("ctx cancellation during ClassifyCall in ExecuteStepActions aborts without marking BLOCKED", func(t *testing.T) {
		t.Parallel()
		env := newExecEnv(t)
		run := env.createRun(t, tool.ToolProfileFull)
		var cancelOnExec atomic.Bool
		ctx, cancel := context.WithCancel(context.Background())
		clsT := &testClassifierTool{
			testTool: testTool{name: "cls", sideEffect: tool.SideEffectUnknown},
			classifyFn: func(c context.Context, _ tool.Call) (tool.CallMetadata, error) {
				if cancelOnExec.Load() {
					cancel()
					return tool.CallMetadata{}, c.Err()
				}
				return tool.CallMetadata{ResolvedTarget: "srv/ok", SideEffect: tool.SideEffectReadOnly}, nil
			},
		}
		exec := mustExecutor(t, core.ActionExecutorConfig{Store: env.store, Tools: mustRegistry(t, clsT)})
		actions := env.prepareAndCommit(t, exec, run, 1, testkit.ToolUseBlock("q0", "cls", `{}`))
		cancelOnExec.Store(true)
		if _, err := exec.ExecuteStepActions(ctx, run, actions); !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		stored, err := env.store.ListActionsByRun(context.Background(), run.ID)
		if err != nil {
			t.Fatalf("ListActionsByRun() error: %v", err)
		}
		if stored[0].State != store.ActionStatePending || clsT.calls.Load() != 0 {
			t.Fatalf("state=%q calls=%d, want pending and 0 calls", stored[0].State, clsT.calls.Load())
		}
	})
}
