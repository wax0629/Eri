package workspace_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
	"github.com/wax0629/eri/pkg/modules/workspace"
)

type stubWorkspaceTool struct {
	name     string
	target   string
	executed *atomic.Int32
}

func (s *stubWorkspaceTool) Name() string            { return s.name }
func (s *stubWorkspaceTool) Description() string     { return "stub workspace tool" }
func (s *stubWorkspaceTool) Schema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (s *stubWorkspaceTool) SideEffect() core.SideEffect {
	return core.SideEffectReadOnly
}
func (s *stubWorkspaceTool) ClassifyCall(_ context.Context, _ core.Call) (core.CallMetadata, error) {
	return core.CallMetadata{ResolvedTarget: s.target, SideEffect: core.SideEffectReadOnly}, nil
}
func (s *stubWorkspaceTool) Execute(_ context.Context, _ core.Call) (core.Result, error) {
	s.executed.Add(1)
	return core.Result{Output: "ok"}, nil
}

func TestModuleOption_CapabilityWithoutDefaultPathFence(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Nil manager option fails cleanly.
	if _, err := core.New(core.WithHome(t.TempDir()), workspace.ModuleOption(nil)); !errors.Is(err, workspace.ErrInvalidConfig) {
		t.Fatalf("core.New(ModuleOption(nil)) = %v, want ErrInvalidConfig", err)
	}

	homeDir := t.TempDir()
	st, err := store.Open(homeDir + "/state.db")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	mgr, err := workspace.NewManager(st)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	var execCount atomic.Int32
	wsTool := &stubWorkspaceTool{name: "read", target: "workspace:hello.txt", executed: &execCount}

	rt, err := core.New(
		core.WithHome(homeDir),
		core.WithStore(st),
		core.WithTools(wsTool),
		workspace.ModuleOption(mgr),
	)
	if err != nil {
		t.Fatalf("core.New with workspace.ModuleOption: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	// Capability declaration must include pkg/modules/workspace.
	caps := rt.Capabilities()
	if !slices.Contains(caps.Modules, workspace.CapabilityModule) {
		t.Fatalf("Runtime.Capabilities().Modules = %v, want %q", caps.Modules, workspace.CapabilityModule)
	}

	proj, sess := createProjectAndSession(t, st)
	wsDir := t.TempDir()
	writeDiskFile(t, wsDir, "hello.txt", "hello\n")
	if _, err := mgr.BindProjectDir(ctx, proj.ID, wsDir); err != nil {
		t.Fatalf("BindProjectDir: %v", err)
	}

	exec, err := core.NewActionExecutor(core.ActionExecutorConfig{
		Store:    st,
		Tools:    rt.Tools(),
		Policies: rt.Policies(),
	})
	if err != nil {
		t.Fatalf("NewActionExecutor: %v", err)
	}

	runOneToolStep := func(stepNo int, toolUseID string) store.Action {
		t.Helper()
		run, err := st.CreateRun(ctx, store.Run{SessionID: sess.ID, ToolProfile: string(core.ToolProfileFull), Status: store.RunStatusQueued})
		if err != nil {
			t.Fatalf("CreateRun: %v", err)
		}
		run, err = st.AcquireRunLease(ctx, run.ID, run.Epoch)
		if err != nil {
			t.Fatalf("AcquireRunLease: %v", err)
		}

		uses := []model.ContentBlock{{Type: model.BlockTypeToolUse, ToolUseID: toolUseID, ToolName: "read", ToolInput: json.RawMessage(`{}`)}}
		prepared, err := exec.PrepareStepActions(ctx, run, stepNo, uses)
		if err != nil {
			t.Fatalf("PrepareStepActions: %v", err)
		}
		_, committedActions, err := st.CommitAssistantStepActions(ctx, store.CommitStepActionsParams{
			RunID: run.ID, ExpectedEpoch: run.Epoch, StepNo: stepNo,
			Message: store.StoredMessage{SessionID: sess.ID, RunID: run.ID, StepNo: stepNo, Role: model.RoleAssistant, Content: uses},
			Actions: prepared,
		})
		if err != nil {
			t.Fatalf("CommitAssistantStepActions: %v", err)
		}
		if _, err := exec.ExecuteStepActions(ctx, run, committedActions); err != nil {
			t.Fatalf("ExecuteStepActions: %v", err)
		}
		if _, err := st.TransitionRunStatus(ctx, store.TransitionRunParams{
			RunID: run.ID, ExpectedEpoch: run.Epoch, ToStatus: store.RunStatusCompleted,
		}); err != nil {
			t.Fatalf("TransitionRunStatus completed: %v", err)
		}
		got, err := st.ListActionsByRun(ctx, run.ID)
		if err != nil || len(got) != 1 {
			t.Fatalf("ListActionsByRun = (%+v, %v)", got, err)
		}
		return got[0]
	}

	// #148: ModuleOption installs no default path-fencing PolicyHook, so workspace-targeted tool calls
	// execute regardless of binding or trust state.
	// Step 1: untrusted bound workspace -> ACCEPTED.
	a1 := runOneToolStep(1, "tu_1")
	if a1.State != store.ActionStateAccepted || execCount.Load() != 1 {
		t.Fatalf("untrusted step action = %+v execCount=%d, want ACCEPTED / 1", a1, execCount.Load())
	}

	// Step 2: revoke trust -> still ACCEPTED (trust only gates rule/Skill loading).
	if _, err := mgr.TrustBinding(ctx, workspace.ScopeProject, proj.ID); err != nil {
		t.Fatalf("TrustBinding: %v", err)
	}
	if _, err := mgr.RevokeTrust(ctx, workspace.ScopeProject, proj.ID); err != nil {
		t.Fatalf("RevokeTrust: %v", err)
	}
	a2 := runOneToolStep(2, "tu_2")
	if a2.State != store.ActionStateAccepted || execCount.Load() != 2 {
		t.Fatalf("revoked step action = %+v execCount=%d, want ACCEPTED / 2", a2, execCount.Load())
	}

	// Step 3: unbound project -> still ACCEPTED.
	if err := mgr.UnbindProjectDir(ctx, proj.ID); err != nil {
		t.Fatalf("UnbindProjectDir: %v", err)
	}
	a3 := runOneToolStep(3, "tu_3")
	if a3.State != store.ActionStateAccepted || execCount.Load() != 3 {
		t.Fatalf("unbound step action = %+v execCount=%d, want ACCEPTED / 3", a3, execCount.Load())
	}

	// Step 4: ModuleOption supports read-only stores without attempting migrations.
	roStore, err := store.OpenReadOnly(homeDir + "/state.db")
	if err != nil {
		t.Fatalf("store.OpenReadOnly: %v", err)
	}
	t.Cleanup(func() { _ = roStore.Close() })
	roMgr, err := workspace.NewManager(roStore)
	if err != nil {
		t.Fatalf("NewManager(roStore): %v", err)
	}
	roRT, err := core.New(
		core.WithHome(homeDir),
		core.WithStore(roStore),
		workspace.ModuleOption(roMgr),
	)
	if err != nil {
		t.Fatalf("core.New with read-only store and ModuleOption failed: %v", err)
	}
	t.Cleanup(func() { _ = roRT.Close() })
}
