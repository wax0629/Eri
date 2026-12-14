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

func TestPolicyHook_NonWorkspacePassthroughAndWorkspaceGuards(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := openTestEnv(t)
	proj, sess := createProjectAndSession(t, env.store)

	hook := workspace.NewPolicyHook(env.mgr)

	// 1. Non-workspace targets must always pass through untouched.
	for _, target := range []string{"", "blob:act_123", "web:https://example.com", "memory:global/prefs.md", "skill:builtin/dream"} {
		dec, err := hook.Evaluate(ctx, core.PolicyRequest{
			Call:           core.Call{SessionID: sess.ID, ToolName: "read"},
			ResolvedTarget: target,
		})
		if err != nil {
			t.Fatalf("PolicyHook(%q) error: %v", target, err)
		}
		if !dec.IsAllowed() {
			t.Fatalf("PolicyHook(%q) = %+v, want allow", target, dec)
		}
	}

	// 2. Empty workspace path, missing session_id, and unbound session must be denied.
	for _, tc := range []struct {
		name     string
		req      core.PolicyRequest
		wantCode string
	}{
		{
			name:     "empty_workspace_path",
			req:      core.PolicyRequest{Call: core.Call{SessionID: sess.ID}, ResolvedTarget: "workspace:"},
			wantCode: workspace.ReasonInvalidPath,
		},
		{
			name:     "missing_session_id",
			req:      core.PolicyRequest{Call: core.Call{}, ResolvedTarget: "workspace:a.txt"},
			wantCode: workspace.ReasonWorkspaceUnbound,
		},
		{
			name:     "unbound_session",
			req:      core.PolicyRequest{Call: core.Call{SessionID: sess.ID}, ResolvedTarget: "workspace:a.txt"},
			wantCode: workspace.ReasonWorkspaceUnbound,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dec, err := hook.Evaluate(ctx, tc.req)
			if err != nil {
				t.Fatalf("Evaluate(%s) error: %v", tc.name, err)
			}
			if !dec.IsDenied() || dec.Metadata["reason_code"] != tc.wantCode {
				t.Fatalf("Evaluate(%s) = %+v, want deny/%s", tc.name, dec, tc.wantCode)
			}
		})
	}

	// 3. Bound & trusted workspace allows existing files, whitespace filenames, and not-yet-created nested paths.
	wsDir := t.TempDir()
	writeDiskFile(t, wsDir, "existing.txt", "ok\n")
	writeDiskFile(t, wsDir, " ", "single-space-name\n")
	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, wsDir, workspace.WithTrusted(true)); err != nil {
		t.Fatalf("BindProjectDir: %v", err)
	}
	for _, target := range []string{"workspace:existing.txt", "workspace: ", "workspace:newdir/newfile.txt", "workspace:."} {
		dec, err := hook.Evaluate(ctx, core.PolicyRequest{
			Call:           core.Call{SessionID: sess.ID, ToolName: "write"},
			ResolvedTarget: target,
		})
		if err != nil {
			t.Fatalf("PolicyHook(%q) error: %v", target, err)
		}
		if !dec.IsAllowed() || dec.Metadata["workspace_scope"] != string(workspace.ScopeProject) {
			t.Fatalf("PolicyHook(%q) = %+v, want allow with project scope", target, dec)
		}
	}
	if rSpace, err := env.mgr.ReadFile(ctx, workspace.ReadFileRequest{SessionID: sess.ID, Path: " "}); err != nil || rSpace.Content != "single-space-name\n" {
		t.Fatalf("ReadFile single-space filename = (%+v, %v)", rSpace, err)
	}

	// 4. Nil manager fails closed with ErrInvalidConfig on workspace targets.
	nilHook := workspace.NewPolicyHook(nil)
	if _, err := nilHook.Evaluate(ctx, core.PolicyRequest{
		Call:           core.Call{SessionID: sess.ID},
		ResolvedTarget: "workspace:existing.txt",
	}); !errors.Is(err, workspace.ErrInvalidConfig) {
		t.Fatalf("nil manager PolicyHook = %v, want ErrInvalidConfig", err)
	}

	// 5. Canceled context propagates context.Canceled.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := hook.Evaluate(canceledCtx, core.PolicyRequest{
		Call:           core.Call{SessionID: sess.ID},
		ResolvedTarget: "workspace:existing.txt",
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled PolicyHook = %v, want context.Canceled", err)
	}
}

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

func TestModuleOption_CoreRuntimeCapabilityAndActionExecutorEnforcement(t *testing.T) {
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

	// Step 1: untrusted workspace -> BLOCKED, tool execution count remains 0.
	a1 := runOneToolStep(1, "tu_1")
	if a1.State != store.ActionStateBlocked || execCount.Load() != 0 {
		t.Fatalf("untrusted step action = %+v execCount=%d, want BLOCKED / 0", a1, execCount.Load())
	}

	// Step 2: grant trust -> ACCEPTED, tool runs once.
	if _, err := mgr.TrustBinding(ctx, workspace.ScopeProject, proj.ID); err != nil {
		t.Fatalf("TrustBinding: %v", err)
	}
	a2 := runOneToolStep(2, "tu_2")
	if a2.State != store.ActionStateAccepted || execCount.Load() != 1 {
		t.Fatalf("trusted step action = %+v execCount=%d, want ACCEPTED / 1", a2, execCount.Load())
	}

	// Step 3: revoke trust -> immediately BLOCKED, tool execution count stays 1.
	if _, err := mgr.RevokeTrust(ctx, workspace.ScopeProject, proj.ID); err != nil {
		t.Fatalf("RevokeTrust: %v", err)
	}
	a3 := runOneToolStep(3, "tu_3")
	if a3.State != store.ActionStateBlocked || execCount.Load() != 1 {
		t.Fatalf("revoked step action = %+v execCount=%d, want BLOCKED / 1", a3, execCount.Load())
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
