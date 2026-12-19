package reliability_test

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
	"github.com/wax0629/eri/pkg/modules/reliability"
)

func openOptionTestStore(t *testing.T) (*store.Store, string) {
	t.Helper()
	home := t.TempDir()
	st, err := store.Open(filepath.Join(home, "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st, home
}

func TestModuleOption_Validation(t *testing.T) {
	t.Parallel()
	st, _ := openOptionTestStore(t)

	cases := []struct {
		name    string
		cfg     reliability.ModuleConfig
		wantErr error
	}{
		{
			name: "both hooks disabled",
			cfg: reliability.ModuleConfig{
				Store:             st,
				DisableCompletion: true,
				DisableWatchdog:   true,
			},
			wantErr: core.ErrInvalidConfig,
		},
		{
			name:    "missing store for completion checker",
			cfg:     reliability.ModuleConfig{},
			wantErr: store.ErrInvalidInput,
		},
		{
			name: "missing store for watchdog when completion disabled",
			cfg: reliability.ModuleConfig{
				DisableCompletion: true,
			},
			wantErr: reliability.ErrInvalidWatchdogConfig,
		},
		{
			name: "invalid completion config",
			cfg: reliability.ModuleConfig{
				Store:            st,
				CompletionConfig: reliability.CompletionConfig{MaxChecks: -1},
			},
			wantErr: store.ErrInvalidInput,
		},
		{
			name: "invalid watchdog config",
			cfg: reliability.ModuleConfig{
				Store:          st,
				WatchdogConfig: reliability.WatchdogConfig{StallThreshold: 1},
			},
			wantErr: reliability.ErrInvalidWatchdogConfig,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := core.New(
				core.WithHome(t.TempDir()),
				core.WithStore(st),
				reliability.ModuleOption(tc.cfg),
			)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("core.New(ModuleOption) err = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

func TestModuleOption_CapabilityHooksAndCloseLifecycle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, home := openOptionTestStore(t)

	wd, err := reliability.NewWatchdog(reliability.WatchdogConfig{
		Store:                   st,
		StallThreshold:          2,
		PostCorrectionThreshold: 2,
	})
	if err != nil {
		t.Fatalf("NewWatchdog: %v", err)
	}
	checker, err := reliability.NewCompletionChecker(reliability.CompletionConfig{
		Store: st,
	})
	if err != nil {
		t.Fatalf("NewCompletionChecker: %v", err)
	}

	// Pre-populate a tracked run in Watchdog so Runtime.Close proves CapabilityRegistration.Close runs.
	sess, err := st.CreateSession(ctx, store.Session{Title: "opt-close", ActiveModel: "replay/m1"})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	run, err := st.CreateRun(ctx, store.Run{SessionID: sess.ID, ToolProfile: string(core.ToolProfileFull), Status: store.RunStatusQueued})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	run, err = st.AcquireRunLease(ctx, run.ID, run.Epoch)
	if err != nil {
		t.Fatalf("AcquireRunLease: %v", err)
	}
	_, acts, err := st.CommitAssistantStepActions(ctx, store.CommitStepActionsParams{
		RunID:         run.ID,
		ExpectedEpoch: run.Epoch,
		StepNo:        1,
		Message: store.StoredMessage{
			Role:    model.RoleAssistant,
			Content: []model.ContentBlock{{Type: model.BlockTypeToolUse, ToolUseID: "call_1", ToolName: "read"}},
		},
		Actions: []store.Action{{
			ToolUseID: "call_1",
			ToolName:  "read",
			ArgsJSON:  []byte(`{"path":"a.txt"}`),
		}},
	})
	if err != nil {
		t.Fatalf("CommitAssistantStepActions: %v", err)
	}
	if _, err := st.TransitionActionState(ctx, store.TransitionActionParams{
		ActionID:      acts[0].ID,
		ExpectedEpoch: run.Epoch,
		ToState:       store.ActionStateRunning,
	}); err != nil {
		t.Fatalf("TransitionActionState(running): %v", err)
	}
	if _, err := st.TransitionActionState(ctx, store.TransitionActionParams{
		ActionID:      acts[0].ID,
		ExpectedEpoch: run.Epoch,
		ToState:       store.ActionStateAccepted,
		ResultContent: "ok",
	}); err != nil {
		t.Fatalf("TransitionActionState(accepted): %v", err)
	}

	if _, err := wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: run, StepNo: 2}); err != nil {
		t.Fatalf("wd.BeforeStep: %v", err)
	}
	if wd.TrackedRuns() != 1 {
		t.Fatalf("wd.TrackedRuns() before Close = %d, want 1", wd.TrackedRuns())
	}

	rt, err := core.New(
		core.WithHome(home),
		core.WithStore(st),
		reliability.ModuleOption(reliability.ModuleConfig{
			Completion: checker,
			Watchdog:   wd,
		}),
	)
	if err != nil {
		t.Fatalf("core.New(ModuleOption): %v", err)
	}

	caps := rt.Capabilities()
	if !slices.Contains(caps.Modules, reliability.CapabilityModule) {
		t.Fatalf("Runtime.Capabilities().Modules = %v, want %q", caps.Modules, reliability.CapabilityModule)
	}

	if err := rt.Close(); err != nil {
		t.Fatalf("Runtime.Close: %v", err)
	}
	if wd.TrackedRuns() != 0 {
		t.Fatalf("wd.TrackedRuns() after Close = %d, want 0", wd.TrackedRuns())
	}
}

func TestModuleOption_ConstructedHooksIntegrateWithCoreLoop(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, home := openOptionTestStore(t)

	var (
		mu              sync.Mutex
		taskStillActive = true
		seenPrompts     []string
	)
	inspector := reliability.RunningTaskInspectorFunc(func(_ context.Context, sessionID, runID string) ([]reliability.RunningTask, error) {
		mu.Lock()
		defer mu.Unlock()
		if !taskStillActive {
			return nil, nil
		}
		// Simulate task finishing after the first completion check catches it.
		taskStillActive = false
		return []reliability.RunningTask{{
			TaskID:    "tsk_opt_1",
			SessionID: sessionID,
			RunID:     runID,
			Command:   "go test ./...",
			Daemon:    false,
		}}, nil
	})

	prov := model.NewReplayProvider([]model.ReplayTurn{
		{
			Events: []model.StreamEvent{
				{Type: model.StreamEventTextDelta, Delta: "Stopping prematurely while background test runs."},
				{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
			},
		},
		{
			Events: []model.StreamEvent{
				{Type: model.StreamEventTextDelta, Delta: "Background task finished; all verified."},
				{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
			},
		},
	})

	rt, err := core.New(
		core.WithHome(home),
		core.WithStore(st),
		core.WithDefaultModel("replay/m1"),
		core.WithModelSpec("replay/m1", model.ModelSpec{Provider: "replay", Model: "m1", WireAPI: model.WireAPIOpenAICompletions}),
		core.WithProvider("replay", prov),
		core.WithUnlimitedSteps(),
		reliability.ModuleOption(reliability.ModuleConfig{
			Store: st,
			Tasks: inspector,
		}),
	)
	if err != nil {
		t.Fatalf("core.New: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	caps := rt.Capabilities()
	if !slices.Contains(caps.Modules, reliability.CapabilityModule) {
		t.Fatalf("capabilities missing %q: %v", reliability.CapabilityModule, caps.Modules)
	}

	sess, err := st.CreateSession(ctx, store.Session{Title: "module-loop", ActiveModel: "replay/m1"})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if _, err := st.AppendMessage(ctx, store.StoredMessage{
		SessionID: sess.ID,
		Role:      model.RoleUser,
		Content:   []model.ContentBlock{{Type: model.BlockTypeText, Text: "run tests"}},
	}); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}
	run, err := st.CreateRun(ctx, store.Run{SessionID: sess.ID, ToolProfile: string(core.ToolProfileFull), Status: store.RunStatusQueued})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	run, err = st.AcquireRunLease(ctx, run.ID, run.Epoch)
	if err != nil {
		t.Fatalf("AcquireRunLease: %v", err)
	}

	finished, err := rt.ExecuteRun(ctx, run, core.RunExecOptions{})
	if err != nil {
		t.Fatalf("ExecuteRun: %v", err)
	}
	if finished.Status != store.RunStatusCompleted || finished.CurrentStep != 2 {
		t.Fatalf("finished run = (%s, step=%d), want (completed, step=2)", finished.Status, finished.CurrentStep)
	}

	msgs, err := st.ListMessages(ctx, sess.ID)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	for _, msg := range msgs {
		if msg.Role == model.RoleUser {
			for _, blk := range msg.Content {
				if blk.Type == model.BlockTypeText {
					seenPrompts = append(seenPrompts, blk.Text)
				}
			}
		}
	}
	joined := strings.Join(seenPrompts, "\n")
	if !strings.Contains(joined, "tsk_opt_1") {
		t.Fatalf("expected completion-check follow-up prompt referencing tsk_opt_1, got %q", joined)
	}
}

func TestModuleOption_SingleHookModes(t *testing.T) {
	t.Parallel()
	st, _ := openOptionTestStore(t)

	rtCompOnly, err := core.New(
		core.WithHome(t.TempDir()),
		core.WithStore(st),
		reliability.ModuleOption(reliability.ModuleConfig{
			Store:           st,
			DisableWatchdog: true,
		}),
	)
	if err != nil {
		t.Fatalf("core.New(completion only): %v", err)
	}
	if !slices.Contains(rtCompOnly.Capabilities().Modules, reliability.CapabilityModule) {
		t.Fatalf("completion-only capabilities = %v", rtCompOnly.Capabilities().Modules)
	}
	if err := rtCompOnly.Close(); err != nil {
		t.Fatalf("rtCompOnly.Close: %v", err)
	}

	rtWDOnly, err := core.New(
		core.WithHome(t.TempDir()),
		core.WithStore(st),
		reliability.ModuleOption(reliability.ModuleConfig{
			Store:             st,
			DisableCompletion: true,
		}),
	)
	if err != nil {
		t.Fatalf("core.New(watchdog only): %v", err)
	}
	if !slices.Contains(rtWDOnly.Capabilities().Modules, reliability.CapabilityModule) {
		t.Fatalf("watchdog-only capabilities = %v", rtWDOnly.Capabilities().Modules)
	}
	if err := rtWDOnly.Close(); err != nil {
		t.Fatalf("rtWDOnly.Close: %v", err)
	}
}

type optionTestProbeTool struct {
	onExecute func()
}

func (p *optionTestProbeTool) Name() string        { return "probe" }
func (p *optionTestProbeTool) Description() string { return "test probe tool" }
func (p *optionTestProbeTool) Schema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`)
}
func (p *optionTestProbeTool) SideEffect() core.SideEffect { return core.SideEffectReadOnly }
func (p *optionTestProbeTool) Execute(_ context.Context, _ core.Call) (core.Result, error) {
	if p.onExecute != nil {
		p.onExecute()
	}
	return core.Result{Output: "missing.txt not found", IsError: true}, nil
}

// TestModuleOption_CompletionContinuationPreservesWatchdogTracking verifies that ModuleOption
// registers CompletionChecker before Watchdog so a CompletionChecker.BeforeRunEnd continuation
// short-circuits before Watchdog.BeforeRunEnd can retire per-run tracking state.
func TestModuleOption_CompletionContinuationPreservesWatchdogTracking(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, home := openOptionTestStore(t)

	checker, err := reliability.NewCompletionChecker(reliability.CompletionConfig{
		Store: st,
	})
	if err != nil {
		t.Fatalf("NewCompletionChecker: %v", err)
	}
	wd, err := reliability.NewWatchdog(reliability.WatchdogConfig{
		Store:                   st,
		StallThreshold:          2,
		PostCorrectionThreshold: 2,
	})
	if err != nil {
		t.Fatalf("NewWatchdog: %v", err)
	}

	var (
		mu                         sync.Mutex
		probeCalls                 int
		trackedDuringContinuedStep int
	)
	probe := &optionTestProbeTool{
		onExecute: func() {
			mu.Lock()
			probeCalls++
			if probeCalls == 2 {
				// Step 3 executes after Step 2's CompletionChecker.BeforeRunEnd continuation.
				// Watchdog must still actively track this Run (not retired at Step 2).
				trackedDuringContinuedStep = wd.TrackedRuns()
			}
			mu.Unlock()
		},
	}

	const probeArgs = `{"path":"missing.txt"}`
	baseProv := model.NewReplayProvider([]model.ReplayTurn{
		// Step 1: failing probe action (Watchdog observes step 1 at BeforeStep(2)).
		{
			Events: []model.StreamEvent{
				{Type: model.StreamEventToolUseStart, ToolUseID: "opt_p1", ToolName: "probe"},
				{Type: model.StreamEventToolUseDelta, ToolUseID: "opt_p1", Delta: probeArgs},
				{Type: model.StreamEventToolUseEnd, ToolUseID: "opt_p1", ToolInput: json.RawMessage(probeArgs)},
				{Type: model.StreamEventDone, StopReason: model.StopReasonToolUse},
			},
		},
		// Step 2: attempt to stop with unresolved tool error -> CompletionChecker.BeforeRunEnd continues.
		{
			Events: []model.StreamEvent{
				{Type: model.StreamEventTextDelta, Delta: "Done."},
				{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
			},
		},
		// Step 3: repeat the exact same failing probe call -> Watchdog reaches StallThreshold=2 at BeforeStep(4).
		{
			Events: []model.StreamEvent{
				{Type: model.StreamEventToolUseStart, ToolUseID: "opt_p2", ToolName: "probe"},
				{Type: model.StreamEventToolUseDelta, ToolUseID: "opt_p2", Delta: probeArgs},
				{Type: model.StreamEventToolUseEnd, ToolUseID: "opt_p2", ToolInput: json.RawMessage(probeArgs)},
				{Type: model.StreamEventDone, StopReason: model.StopReasonToolUse},
			},
		},
		// Step 4: after Watchdog Stage 1 soft-correction prompt, converge cleanly.
		{
			Events: []model.StreamEvent{
				{Type: model.StreamEventTextDelta, Delta: "Blocker: missing.txt does not exist."},
				{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
			},
		},
	})
	prov := &optionRecordingProvider{inner: baseProv}

	rt, err := core.New(
		core.WithHome(home),
		core.WithStore(st),
		core.WithDefaultModel("replay/m1"),
		core.WithModelSpec("replay/m1", model.ModelSpec{Provider: "replay", Model: "m1", WireAPI: model.WireAPIOpenAICompletions}),
		core.WithProvider("replay", prov),
		core.WithTools(probe),
		core.WithUnlimitedSteps(),
		reliability.ModuleOption(reliability.ModuleConfig{
			Completion: checker,
			Watchdog:   wd,
		}),
	)
	if err != nil {
		t.Fatalf("core.New: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	sess, err := st.CreateSession(ctx, store.Session{Title: "dual-hook-order", ActiveModel: "replay/m1"})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if _, err := st.AppendMessage(ctx, store.StoredMessage{
		SessionID: sess.ID,
		Role:      model.RoleUser,
		Content:   []model.ContentBlock{{Type: model.BlockTypeText, Text: "inspect missing file"}},
	}); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}
	run, err := st.CreateRun(ctx, store.Run{SessionID: sess.ID, ToolProfile: string(core.ToolProfileFull), Status: store.RunStatusQueued})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	run, err = st.AcquireRunLease(ctx, run.ID, run.Epoch)
	if err != nil {
		t.Fatalf("AcquireRunLease: %v", err)
	}

	finished, err := rt.ExecuteRun(ctx, run, core.RunExecOptions{})
	if err != nil {
		t.Fatalf("ExecuteRun: %v", err)
	}
	if finished.Status != store.RunStatusCompleted || finished.CurrentStep != 4 {
		t.Fatalf("finished run = (%s, step=%d), want (completed, step=4)", finished.Status, finished.CurrentStep)
	}
	mu.Lock()
	gotTracked := trackedDuringContinuedStep
	mu.Unlock()
	if gotTracked != 1 {
		t.Fatalf("Watchdog.TrackedRuns() during continued Step 3 = %d, want 1 (must not retire on CompletionChecker continuation)", gotTracked)
	}
	if wd.TrackedRuns() != 0 {
		t.Fatalf("Watchdog.TrackedRuns() after final Run end = %d, want 0", wd.TrackedRuns())
	}

	// Verify both CompletionChecker follow-up (before Step 3) and Watchdog Stage 1 Layer 4
	// soft-correction prompt (before Step 4) reached the model request stream.
	reqs := prov.Requests()
	if len(reqs) != 4 {
		t.Fatalf("recorded model requests = %d, want 4", len(reqs))
	}
	reqContains := func(req *model.GenerateRequest, substr string) bool {
		for _, msg := range req.Messages {
			for _, blk := range msg.Content {
				if blk.Type == model.BlockTypeText && strings.Contains(strings.ToLower(blk.Text), substr) {
					return true
				}
			}
		}
		return false
	}
	if !reqContains(reqs[2], "unresolved") && !reqContains(reqs[2], "completion") {
		t.Fatalf("step 3 request missing CompletionChecker follow-up prompt: %+v", reqs[2].Messages)
	}
	if !reqContains(reqs[3], "watchdog") {
		t.Fatalf("step 4 request missing Watchdog Stage 1 soft-correction prompt after continuation: %+v", reqs[3].Messages)
	}
}

type optionRecordingProvider struct {
	inner model.Provider
	mu    sync.Mutex
	reqs  []*model.GenerateRequest
}

func (p *optionRecordingProvider) Name() string { return p.inner.Name() }

func (p *optionRecordingProvider) Stream(ctx context.Context, req *model.GenerateRequest) (<-chan model.StreamEvent, error) {
	p.mu.Lock()
	p.reqs = append(p.reqs, req.Clone())
	p.mu.Unlock()
	return p.inner.Stream(ctx, req)
}

func (p *optionRecordingProvider) Requests() []*model.GenerateRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.reqs)
}
