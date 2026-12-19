package reliability_test

import (
	"context"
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
