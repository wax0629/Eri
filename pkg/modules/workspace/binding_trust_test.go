package workspace_test

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/store"
	"github.com/wax0629/eri/pkg/modules/workspace"
)

func TestMigrations_IdempotentAndConfigValidation(t *testing.T) {
	t.Parallel()

	if err := workspace.RegisterMigrations(nil); !errors.Is(err, workspace.ErrInvalidConfig) {
		t.Fatalf("RegisterMigrations(nil) = %v, want ErrInvalidConfig", err)
	}
	if _, err := workspace.NewManager(nil); !errors.Is(err, workspace.ErrInvalidConfig) {
		t.Fatalf("NewManager(nil) = %v, want ErrInvalidConfig", err)
	}

	env := openTestEnv(t)

	// Re-applying migrations must be strictly idempotent.
	if err := workspace.RegisterMigrations(env.store); err != nil {
		t.Fatalf("second RegisterMigrations failed: %v", err)
	}

	// Migrations() must return a defensive copy.
	m1 := workspace.Migrations()
	if len(m1) == 0 {
		t.Fatal("Migrations() returned empty slice")
	}
	m1[0] = "MUTATED"
	m2 := workspace.Migrations()
	if m2[0] == "MUTATED" {
		t.Fatal("Migrations() did not return a defensive copy")
	}

	// Verify ManagerOption validation.
	for _, tc := range []struct {
		name string
		opt  workspace.ManagerOption
	}{
		{name: "maxReadBytes<=0", opt: workspace.WithMaxReadBytes(0)},
		{name: "maxReadBytes==MaxInt64", opt: workspace.WithMaxReadBytes(math.MaxInt64)},
		{name: "maxWriteBytes<=0", opt: workspace.WithMaxWriteBytes(-1)},
		{name: "defaultReadLineLimit<=0", opt: workspace.WithDefaultReadLineLimit(0)},
		{name: "defaultReadMaxBytes<=0", opt: workspace.WithDefaultReadMaxBytes(0)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := workspace.NewManager(env.store, tc.opt); !errors.Is(err, workspace.ErrInvalidConfig) {
				t.Fatalf("NewManager(%s) = %v, want ErrInvalidConfig", tc.name, err)
			}
		})
	}
}

func TestBindings_ProjectAndSessionCRUDTrustAndCascade(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := openTestEnv(t)
	proj, sess := createProjectAndSession(t, env.store)

	dirA := t.TempDir()
	dirB := t.TempDir()
	dirWT := t.TempDir()

	// Unbound lookups return ErrBindingNotFound (wrapping store.ErrNotFound).
	if _, err := env.mgr.GetProjectBinding(ctx, proj.ID); !errors.Is(err, workspace.ErrBindingNotFound) || !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("GetProjectBinding unbound = %v, want ErrBindingNotFound", err)
	}
	if err := env.mgr.UnbindProjectDir(ctx, proj.ID); !errors.Is(err, workspace.ErrBindingNotFound) {
		t.Fatalf("UnbindProjectDir unbound = %v, want ErrBindingNotFound", err)
	}

	// Validation errors on bind inputs.
	if _, err := env.mgr.BindProjectDir(ctx, "missing_proj", dirA); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("BindProjectDir missing project = %v, want store.ErrNotFound", err)
	}
	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, "relative/path"); !errors.Is(err, workspace.ErrInvalidInput) {
		t.Fatalf("BindProjectDir relative path = %v, want ErrInvalidInput", err)
	}
	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, filepath.Join(dirA, "does-not-exist")); !errors.Is(err, workspace.ErrWorkspaceMissing) {
		t.Fatalf("BindProjectDir missing dir = %v, want ErrWorkspaceMissing", err)
	}
	notADir := writeDiskFile(t, dirA, "plain.txt", "hello")
	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, notADir); !errors.Is(err, workspace.ErrNotDirectory) {
		t.Fatalf("BindProjectDir regular file = %v, want ErrNotDirectory", err)
	}

	// Bind project to dirA (defaults to untrusted).
	bA, err := env.mgr.BindProjectDir(ctx, proj.ID, dirA)
	if err != nil {
		t.Fatalf("BindProjectDir(dirA): %v", err)
	}
	if bA.Scope != workspace.ScopeProject || bA.ScopeID != proj.ID || bA.ProjectID != proj.ID || bA.SessionID != "" {
		t.Fatalf("unexpected project binding identity: %+v", bA)
	}
	if bA.RootPath != filepath.Clean(dirA) || bA.Trusted || bA.TrustedAt != nil || bA.RevokedAt != nil {
		t.Fatalf("unexpected initial project binding state: %+v", bA)
	}

	// Grant one-time trust.
	trustedA, err := env.mgr.TrustBinding(ctx, workspace.ScopeProject, proj.ID)
	if err != nil {
		t.Fatalf("TrustBinding(project): %v", err)
	}
	if !trustedA.Trusted || trustedA.TrustedAt == nil || trustedA.RevokedAt != nil {
		t.Fatalf("expected trusted binding, got %+v", trustedA)
	}

	// Re-binding the SAME path without explicit option preserves trust.
	reboundSame, err := env.mgr.BindProjectDir(ctx, proj.ID, dirA)
	if err != nil {
		t.Fatalf("rebind same dir: %v", err)
	}
	if !reboundSame.Trusted || reboundSame.TrustedAt == nil {
		t.Fatalf("rebinding identical path should preserve trust, got %+v", reboundSame)
	}

	// Re-binding with WithTrusted(false) explicitly revokes trust on same path.
	revokedViaBind, err := env.mgr.BindProjectDir(ctx, proj.ID, dirA, workspace.WithTrusted(false))
	if err != nil {
		t.Fatalf("rebind with WithTrusted(false): %v", err)
	}
	if revokedViaBind.Trusted || revokedViaBind.RevokedAt == nil {
		t.Fatalf("expected revoked state, got %+v", revokedViaBind)
	}
	// Read back from SQLite before re-trusting to verify the upsert actually persisted revocation.
	persistedRevoked, err := env.mgr.GetProjectBinding(ctx, proj.ID)
	if err != nil {
		t.Fatalf("GetProjectBinding after WithTrusted(false): %v", err)
	}
	if persistedRevoked.Trusted || persistedRevoked.RevokedAt == nil {
		t.Fatalf("persisted revoked binding = %+v, want Trusted=false and non-nil RevokedAt", persistedRevoked)
	}

	// Re-trust, then re-bind to a DIFFERENT directory (dirB): MUST reset trust!
	if _, err := env.mgr.TrustBinding(ctx, workspace.ScopeProject, proj.ID); err != nil {
		t.Fatalf("re-trust dirA: %v", err)
	}
	reboundB, err := env.mgr.BindProjectDir(ctx, proj.ID, dirB)
	if err != nil {
		t.Fatalf("rebind to dirB: %v", err)
	}
	if reboundB.RootPath != filepath.Clean(dirB) || reboundB.Trusted || reboundB.TrustedAt != nil {
		t.Fatalf("switching root_path MUST reset trust, got %+v", reboundB)
	}

	// Re-bind with explicit WithTrusted(true) atomically trusts dirB.
	trustedB, err := env.mgr.BindProjectDir(ctx, proj.ID, dirB, workspace.WithTrusted(true))
	if err != nil {
		t.Fatalf("bind dirB with WithTrusted(true): %v", err)
	}
	if !trustedB.Trusted || trustedB.TrustedAt == nil {
		t.Fatalf("expected trusted dirB, got %+v", trustedB)
	}

	// Session dedicated binding CRUD.
	bSess, err := env.mgr.BindSessionDir(ctx, sess.ID, dirWT, workspace.WithTrusted(true))
	if err != nil {
		t.Fatalf("BindSessionDir: %v", err)
	}
	if bSess.Scope != workspace.ScopeSession || bSess.SessionID != sess.ID || bSess.ProjectID != "" || !bSess.Trusted {
		t.Fatalf("unexpected session binding: %+v", bSess)
	}
	gotSess, err := env.mgr.GetSessionBinding(ctx, sess.ID)
	if err != nil || gotSess.RootPath != filepath.Clean(dirWT) {
		t.Fatalf("GetSessionBinding = (%+v, %v), want %s", gotSess, err, dirWT)
	}

	// Read-only store supports reading/inspecting bindings and blocks mutations.
	roStore, err := store.OpenReadOnly(env.db)
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	t.Cleanup(func() { _ = roStore.Close() })
	roMgr, err := workspace.NewManager(roStore)
	if err != nil {
		t.Fatalf("NewManager(roStore): %v", err)
	}
	if gotRO, err := roMgr.GetSessionBinding(ctx, sess.ID); err != nil || gotRO.RootPath != filepath.Clean(dirWT) {
		t.Fatalf("roMgr.GetSessionBinding = (%+v, %v)", gotRO, err)
	}
	if _, err := roMgr.RevokeTrust(ctx, workspace.ScopeSession, sess.ID); !errors.Is(err, store.ErrReadOnly) {
		t.Fatalf("roMgr.RevokeTrust = %v, want store.ErrReadOnly", err)
	}

	// Unbind session binding.
	if err := env.mgr.UnbindSessionDir(ctx, sess.ID); err != nil {
		t.Fatalf("UnbindSessionDir: %v", err)
	}
	if _, err := env.mgr.GetSessionBinding(ctx, sess.ID); !errors.Is(err, workspace.ErrBindingNotFound) {
		t.Fatalf("GetSessionBinding after unbind = %v, want ErrBindingNotFound", err)
	}

	// FK cascade: deleting session/project automatically deletes local_dir_bindings rows.
	if _, err := env.mgr.BindSessionDir(ctx, sess.ID, dirWT); err != nil {
		t.Fatalf("rebind session for cascade test: %v", err)
	}
	if err := env.store.DeleteSession(ctx, sess.ID); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	if _, err := env.mgr.GetSessionBinding(ctx, sess.ID); !errors.Is(err, workspace.ErrBindingNotFound) {
		t.Fatalf("session binding survived DeleteSession: %v", err)
	}
	if err := env.store.DeleteProject(ctx, proj.ID); err != nil {
		t.Fatalf("DeleteProject: %v", err)
	}
	if _, err := env.mgr.GetProjectBinding(ctx, proj.ID); !errors.Is(err, workspace.ErrBindingNotFound) {
		t.Fatalf("project binding survived DeleteProject: %v", err)
	}
}

func TestTrustAndRevoke_ImmediateEnforcement(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := openTestEnv(t)
	proj, sess := createProjectAndSession(t, env.store)

	wsDir := t.TempDir()
	writeDiskFile(t, wsDir, "hello.txt", "hello world\n")

	// Unbound session cannot read/write/edit/list, while pure chat (non-workspace targets) is unaffected.
	if _, err := env.mgr.ReadFile(ctx, workspace.ReadFileRequest{SessionID: sess.ID, Path: "hello.txt"}); !errors.Is(err, workspace.ErrWorkspaceUnbound) {
		t.Fatalf("ReadFile unbound = %v, want ErrWorkspaceUnbound", err)
	}

	// Bind without trusting -> blocked with ErrWorkspaceUntrusted.
	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, wsDir); err != nil {
		t.Fatalf("BindProjectDir: %v", err)
	}
	if _, err := env.mgr.ReadFile(ctx, workspace.ReadFileRequest{SessionID: sess.ID, Path: "hello.txt"}); !errors.Is(err, workspace.ErrWorkspaceUntrusted) {
		t.Fatalf("ReadFile untrusted = %v, want ErrWorkspaceUntrusted", err)
	}
	if _, err := env.mgr.WriteFile(ctx, workspace.WriteFileRequest{SessionID: sess.ID, Path: "new.txt", Content: "x"}); !errors.Is(err, workspace.ErrWorkspaceUntrusted) {
		t.Fatalf("WriteFile untrusted = %v, want ErrWorkspaceUntrusted", err)
	}
	if _, err := env.mgr.ListDir(ctx, workspace.ListDirRequest{SessionID: sess.ID}); !errors.Is(err, workspace.ErrWorkspaceUntrusted) {
		t.Fatalf("ListDir untrusted = %v, want ErrWorkspaceUntrusted", err)
	}

	// Trust -> operations succeed immediately.
	if _, err := env.mgr.TrustBinding(ctx, workspace.ScopeProject, proj.ID); err != nil {
		t.Fatalf("TrustBinding: %v", err)
	}
	readRes, err := env.mgr.ReadFile(ctx, workspace.ReadFileRequest{SessionID: sess.ID, Path: "hello.txt"})
	if err != nil {
		t.Fatalf("ReadFile after trust: %v", err)
	}
	if readRes.Content != "hello world\n" {
		t.Fatalf("ReadFile content = %q, want %q", readRes.Content, "hello world\n")
	}

	// RevokeTrust -> IMMEDIATELY blocks all subsequent operations and policy evaluations.
	revoked, err := env.mgr.RevokeTrust(ctx, workspace.ScopeProject, proj.ID)
	if err != nil {
		t.Fatalf("RevokeTrust: %v", err)
	}
	if revoked.Trusted || revoked.RevokedAt == nil {
		t.Fatalf("expected revoked binding, got %+v", revoked)
	}

	if _, err := env.mgr.ReadFile(ctx, workspace.ReadFileRequest{SessionID: sess.ID, Path: "hello.txt"}); !errors.Is(err, workspace.ErrWorkspaceUntrusted) {
		t.Fatalf("ReadFile after revoke = %v, want ErrWorkspaceUntrusted", err)
	}
	if _, err := env.mgr.WriteFile(ctx, workspace.WriteFileRequest{SessionID: sess.ID, Path: "hello.txt", Content: "x"}); !errors.Is(err, workspace.ErrWorkspaceUntrusted) {
		t.Fatalf("WriteFile after revoke = %v, want ErrWorkspaceUntrusted", err)
	}
	if _, err := env.mgr.EditFile(ctx, workspace.EditFileRequest{SessionID: sess.ID, Path: "hello.txt", OldText: "hello", NewText: "hi"}); !errors.Is(err, workspace.ErrWorkspaceUntrusted) {
		t.Fatalf("EditFile after revoke = %v, want ErrWorkspaceUntrusted", err)
	}
	if _, err := env.mgr.ListDir(ctx, workspace.ListDirRequest{SessionID: sess.ID}); !errors.Is(err, workspace.ErrWorkspaceUntrusted) {
		t.Fatalf("ListDir after revoke = %v, want ErrWorkspaceUntrusted", err)
	}

	hook := workspace.NewPolicyHook(env.mgr)
	dec, err := hook.Evaluate(ctx, core.PolicyRequest{
		Call:           core.Call{SessionID: sess.ID, ToolName: "read"},
		ResolvedTarget: "workspace:hello.txt",
	})
	if err != nil {
		t.Fatalf("PolicyHook.Evaluate after revoke error: %v", err)
	}
	if !dec.IsDenied() || dec.Metadata["reason_code"] != workspace.ReasonWorkspaceUntrusted {
		t.Fatalf("PolicyHook after revoke = %+v, want deny/%s", dec, workspace.ReasonWorkspaceUntrusted)
	}
}

func TestInspectWorkspace_ProjectAndSessionStatuses(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := openTestEnv(t)
	proj, sess := createProjectAndSession(t, env.store)
	standaloneSess, err := env.store.CreateSession(ctx, store.Session{Title: "pure-chat"})
	if err != nil {
		t.Fatalf("CreateSession standalone: %v", err)
	}

	// Missing entities return store.ErrNotFound.
	if _, err := env.mgr.InspectProjectWorkspace(ctx, "no-such-proj"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("InspectProjectWorkspace missing = %v, want store.ErrNotFound", err)
	}
	if _, err := env.mgr.InspectSessionWorkspace(ctx, "no-such-sess"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("InspectSessionWorkspace missing = %v, want store.ErrNotFound", err)
	}

	// Standalone pure-chat session has unbound status.
	stStandalone, err := env.mgr.InspectSessionWorkspace(ctx, standaloneSess.ID)
	if err != nil {
		t.Fatalf("InspectSessionWorkspace standalone: %v", err)
	}
	if stStandalone.Bound || stStandalone.BlockingReason != workspace.ReasonWorkspaceUnbound {
		t.Fatalf("unexpected standalone status: %+v", stStandalone)
	}

	// Project unbound initially.
	stProj, err := env.mgr.InspectProjectWorkspace(ctx, proj.ID)
	if err != nil {
		t.Fatalf("InspectProjectWorkspace unbound: %v", err)
	}
	if stProj.Bound || stProj.BlockingReason != workspace.ReasonWorkspaceUnbound {
		t.Fatalf("unexpected unbound project status: %+v", stProj)
	}

	// Bind project untrusted -> session inherits project binding status.
	projDir := t.TempDir()
	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, projDir); err != nil {
		t.Fatalf("BindProjectDir: %v", err)
	}
	stSess, err := env.mgr.InspectSessionWorkspace(ctx, sess.ID)
	if err != nil {
		t.Fatalf("InspectSessionWorkspace inherited: %v", err)
	}
	if !stSess.Bound || stSess.Source != workspace.ScopeProject || stSess.Dedicated || stSess.Trusted || !stSess.DirReady || stSess.BlockingReason != workspace.ReasonWorkspaceUntrusted {
		t.Fatalf("unexpected inherited untrusted status: %+v", stSess)
	}

	// Trust project -> ready and unblocked.
	if _, err := env.mgr.TrustBinding(ctx, workspace.ScopeProject, proj.ID); err != nil {
		t.Fatalf("TrustBinding: %v", err)
	}
	stProj, err = env.mgr.InspectProjectWorkspace(ctx, proj.ID)
	if err != nil {
		t.Fatalf("InspectProjectWorkspace trusted: %v", err)
	}
	if !stProj.Bound || !stProj.Trusted || !stProj.DirReady || stProj.BlockingReason != "" {
		t.Fatalf("unexpected trusted project status: %+v", stProj)
	}

	// Delete project dir -> DirReady false, BlockingReason workspace_missing.
	if err := os.RemoveAll(projDir); err != nil {
		t.Fatalf("RemoveAll(projDir): %v", err)
	}
	stProj, err = env.mgr.InspectProjectWorkspace(ctx, proj.ID)
	if err != nil {
		t.Fatalf("InspectProjectWorkspace missing dir: %v", err)
	}
	if !stProj.Bound || !stProj.Trusted || stProj.DirReady || stProj.BlockingReason != workspace.ReasonWorkspaceMissing {
		t.Fatalf("unexpected missing project status: %+v", stProj)
	}
}

// TestInvariant3_DedicatedWorkspaceMissingNeverFallsBack is a named regression test for Issue #5 §3.2 #3:
// when a session has a dedicated directory/worktree binding whose directory is removed/inaccessible on disk,
// every resolution, read, write, edit, directory listing, and policy check MUST fail explicitly with
// ErrDedicatedWorkspaceMissing (or PolicyDeny) and NEVER silently fall back to the project default
// directory or the process working directory (os.Getwd()).
func TestInvariant3_DedicatedWorkspaceMissingNeverFallsBack(t *testing.T) {
	ctx := context.Background()
	env := openTestEnv(t)
	proj, sess := createProjectAndSession(t, env.store)

	// Prepare a trusted project default directory containing a decoy file.
	projDir := t.TempDir()
	projFile := writeDiskFile(t, projDir, "sentinel.txt", "PROJECT_DEFAULT_CONTENT\n")
	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, projDir, workspace.WithTrusted(true)); err != nil {
		t.Fatalf("BindProjectDir: %v", err)
	}

	// Prepare a decoy process CWD containing the same filename.
	cwdDir := t.TempDir()
	cwdFile := writeDiskFile(t, cwdDir, "sentinel.txt", "PROCESS_CWD_CONTENT\n")
	t.Chdir(cwdDir)

	// Bind and trust a dedicated worktree directory for the session.
	wtDir := filepath.Join(t.TempDir(), "session-worktree")
	if err := os.MkdirAll(wtDir, 0o750); err != nil {
		t.Fatalf("MkdirAll(wtDir): %v", err)
	}
	writeDiskFile(t, wtDir, "sentinel.txt", "DEDICATED_WT_CONTENT\n")
	if _, err := env.mgr.BindSessionDir(ctx, sess.ID, wtDir, workspace.WithTrusted(true)); err != nil {
		t.Fatalf("BindSessionDir: %v", err)
	}

	// Sanity check: while dedicated worktree exists, reads hit the dedicated worktree.
	before, err := env.mgr.ReadFile(ctx, workspace.ReadFileRequest{SessionID: sess.ID, Path: "sentinel.txt"})
	if err != nil || before.Content != "DEDICATED_WT_CONTENT\n" {
		t.Fatalf("ReadFile while worktree exists = (%+v, %v), want DEDICATED_WT_CONTENT", before, err)
	}

	// Remove the dedicated worktree directory from disk.
	if err := os.RemoveAll(wtDir); err != nil {
		t.Fatalf("RemoveAll(wtDir): %v", err)
	}

	// 1. ResolveSessionWorkspace must fail with ErrDedicatedWorkspaceMissing (and wrap ErrWorkspaceMissing).
	if _, err := env.mgr.ResolveSessionWorkspace(ctx, sess.ID); !errors.Is(err, workspace.ErrDedicatedWorkspaceMissing) || !errors.Is(err, workspace.ErrWorkspaceMissing) {
		t.Fatalf("ResolveSessionWorkspace = %v, want ErrDedicatedWorkspaceMissing", err)
	}

	// 2. ReadFile (both SessionID-only and SessionID+ProjectID) must NOT read project default or CWD.
	for _, req := range []workspace.ReadFileRequest{
		{SessionID: sess.ID, Path: "sentinel.txt"},
		{SessionID: sess.ID, ProjectID: proj.ID, Path: "sentinel.txt"},
	} {
		if res, err := env.mgr.ReadFile(ctx, req); !errors.Is(err, workspace.ErrDedicatedWorkspaceMissing) {
			t.Fatalf("ReadFile(%+v) = (%+v, %v), want ErrDedicatedWorkspaceMissing", req, res, err)
		}
	}

	// 3. WriteFile must fail with ErrDedicatedWorkspaceMissing and leave project/CWD untouched.
	if _, err := env.mgr.WriteFile(ctx, workspace.WriteFileRequest{
		SessionID: sess.ID,
		ProjectID: proj.ID,
		Path:      "sentinel.txt",
		Content:   "SHOULD_NOT_WRITE\n",
	}); !errors.Is(err, workspace.ErrDedicatedWorkspaceMissing) {
		t.Fatalf("WriteFile = %v, want ErrDedicatedWorkspaceMissing", err)
	}

	// 4. EditFile must fail with ErrDedicatedWorkspaceMissing and leave project/CWD untouched.
	if _, err := env.mgr.EditFile(ctx, workspace.EditFileRequest{
		SessionID: sess.ID,
		Path:      "sentinel.txt",
		OldText:   "PROJECT_DEFAULT_CONTENT",
		NewText:   "CORRUPTED",
	}); !errors.Is(err, workspace.ErrDedicatedWorkspaceMissing) {
		t.Fatalf("EditFile = %v, want ErrDedicatedWorkspaceMissing", err)
	}

	// 5. ListDir must fail with ErrDedicatedWorkspaceMissing.
	if _, err := env.mgr.ListDir(ctx, workspace.ListDirRequest{SessionID: sess.ID, ProjectID: proj.ID}); !errors.Is(err, workspace.ErrDedicatedWorkspaceMissing) {
		t.Fatalf("ListDir = %v, want ErrDedicatedWorkspaceMissing", err)
	}

	// 6. PolicyHook must return PolicyDeny with dedicated_workspace_missing reason code.
	hook := workspace.NewPolicyHook(env.mgr)
	dec, err := hook.Evaluate(ctx, core.PolicyRequest{
		Call:           core.Call{SessionID: sess.ID, ToolName: "read"},
		ResolvedTarget: "workspace:sentinel.txt",
	})
	if err != nil {
		t.Fatalf("PolicyHook.Evaluate error: %v", err)
	}
	if !dec.IsDenied() || dec.Metadata["reason_code"] != workspace.ReasonDedicatedWorkspaceMissing {
		t.Fatalf("PolicyHook = %+v, want deny/%s", dec, workspace.ReasonDedicatedWorkspaceMissing)
	}

	// 7. InspectSessionWorkspace reports dedicated missing without falling back to project.
	status, err := env.mgr.InspectSessionWorkspace(ctx, sess.ID)
	if err != nil {
		t.Fatalf("InspectSessionWorkspace: %v", err)
	}
	if !status.Bound || !status.Dedicated || status.Source != workspace.ScopeSession || status.DirReady || status.BlockingReason != workspace.ReasonDedicatedWorkspaceMissing {
		t.Fatalf("unexpected InspectSessionWorkspace status: %+v", status)
	}

	// 8. Re-trusting a missing dedicated directory must fail with ErrDedicatedWorkspaceMissing,
	// while revoking trust on it must still succeed.
	if _, err := env.mgr.TrustBinding(ctx, workspace.ScopeSession, sess.ID); !errors.Is(err, workspace.ErrDedicatedWorkspaceMissing) {
		t.Fatalf("TrustBinding on missing dedicated dir = %v, want ErrDedicatedWorkspaceMissing", err)
	}
	if _, err := env.mgr.RevokeTrust(ctx, workspace.ScopeSession, sess.ID); err != nil {
		t.Fatalf("RevokeTrust on missing dedicated dir failed: %v", err)
	}

	// 9. Verify neither project default nor process CWD files were ever modified.
	if got := readDiskFile(t, projFile); got != "PROJECT_DEFAULT_CONTENT\n" {
		t.Fatalf("project default file was modified: %q", got)
	}
	if got := readDiskFile(t, cwdFile); got != "PROCESS_CWD_CONTENT\n" {
		t.Fatalf("process CWD file was modified: %q", got)
	}
}

// TestInvariant3_DedicatedWorkspaceUntrustedNeverFallsBackToTrustedProject verifies that an untrusted
// or revoked dedicated session binding never silently falls back to a trusted project default directory.
func TestInvariant3_DedicatedWorkspaceUntrustedNeverFallsBackToTrustedProject(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := openTestEnv(t)
	proj, sess := createProjectAndSession(t, env.store)

	projDir := t.TempDir()
	writeDiskFile(t, projDir, "info.txt", "from-project\n")
	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, projDir, workspace.WithTrusted(true)); err != nil {
		t.Fatalf("BindProjectDir: %v", err)
	}

	wtDir := t.TempDir()
	writeDiskFile(t, wtDir, "info.txt", "from-worktree\n")
	// Bind session worktree WITHOUT trusting it.
	if _, err := env.mgr.BindSessionDir(ctx, sess.ID, wtDir); err != nil {
		t.Fatalf("BindSessionDir: %v", err)
	}

	if _, err := env.mgr.ReadFile(ctx, workspace.ReadFileRequest{SessionID: sess.ID, Path: "info.txt"}); !errors.Is(err, workspace.ErrWorkspaceUntrusted) {
		t.Fatalf("ReadFile with untrusted dedicated binding = %v, want ErrWorkspaceUntrusted", err)
	}

	hook := workspace.NewPolicyHook(env.mgr)
	dec, err := hook.Evaluate(ctx, core.PolicyRequest{
		Call:           core.Call{SessionID: sess.ID, ToolName: "read"},
		ResolvedTarget: "workspace:info.txt",
	})
	if err != nil {
		t.Fatalf("PolicyHook.Evaluate error: %v", err)
	}
	if !dec.IsDenied() || dec.Metadata["reason_code"] != workspace.ReasonWorkspaceUntrusted {
		t.Fatalf("PolicyHook = %+v, want deny/%s", dec, workspace.ReasonWorkspaceUntrusted)
	}

	// Once the dedicated binding is explicitly unbound, session uses the trusted project default again.
	if err := env.mgr.UnbindSessionDir(ctx, sess.ID); err != nil {
		t.Fatalf("UnbindSessionDir: %v", err)
	}
	res, err := env.mgr.ReadFile(ctx, workspace.ReadFileRequest{SessionID: sess.ID, Path: "info.txt"})
	if err != nil || res.Content != "from-project\n" {
		t.Fatalf("ReadFile after unbinding dedicated worktree = (%+v, %v), want from-project", res, err)
	}
}

func TestResolve_MissingEntitiesReturnStoreNotFoundAndPolicyDeniesCleanly(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := openTestEnv(t)

	if _, err := env.mgr.ResolveProjectWorkspace(ctx, "no-such-proj"); !errors.Is(err, store.ErrNotFound) || errors.Is(err, workspace.ErrWorkspaceUnbound) {
		t.Fatalf("ResolveProjectWorkspace missing = %v, want store.ErrNotFound (not ErrWorkspaceUnbound)", err)
	}
	if _, err := env.mgr.ResolveSessionWorkspace(ctx, "no-such-sess"); !errors.Is(err, store.ErrNotFound) || errors.Is(err, workspace.ErrWorkspaceUnbound) {
		t.Fatalf("ResolveSessionWorkspace missing = %v, want store.ErrNotFound (not ErrWorkspaceUnbound)", err)
	}
	if _, err := env.mgr.ListDir(ctx, workspace.ListDirRequest{ProjectID: "no-such-proj"}); !errors.Is(err, store.ErrNotFound) || errors.Is(err, workspace.ErrWorkspaceUnbound) {
		t.Fatalf("ListDir missing project = %v, want store.ErrNotFound", err)
	}
	if _, err := env.mgr.ReadFile(ctx, workspace.ReadFileRequest{SessionID: "no-such-sess", Path: "a.txt"}); !errors.Is(err, store.ErrNotFound) || errors.Is(err, workspace.ErrWorkspaceUnbound) {
		t.Fatalf("ReadFile missing session = %v, want store.ErrNotFound", err)
	}
	if _, err := env.mgr.ReadFile(ctx, workspace.ReadFileRequest{SessionID: "no-such-sess", ProjectID: "no-such-proj", Path: "a.txt"}); !errors.Is(err, store.ErrNotFound) || errors.Is(err, workspace.ErrWorkspaceUnbound) {
		t.Fatalf("ReadFile missing session+project = %v, want store.ErrNotFound", err)
	}

	// PolicyHook keeps mapping unknown/missing sessions smoothly to PolicyDeny(ReasonWorkspaceUnbound).
	hook := workspace.NewPolicyHook(env.mgr)
	dec, err := hook.Evaluate(ctx, core.PolicyRequest{
		Call:           core.Call{SessionID: "no-such-sess", ToolName: "read"},
		ResolvedTarget: "workspace:a.txt",
	})
	if err != nil {
		t.Fatalf("PolicyHook missing session error: %v", err)
	}
	if !dec.IsDenied() || dec.Metadata["reason_code"] != workspace.ReasonWorkspaceUnbound {
		t.Fatalf("PolicyHook missing session = %+v, want deny/%s", dec, workspace.ReasonWorkspaceUnbound)
	}
}

func TestBindings_TrailingSpaceDirPreservedAndSchemaCheckRejectsNullFKs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := openTestEnv(t)
	proj, sess := createProjectAndSession(t, env.store)

	// Verify SQLite CHECK enforces non-null scope foreign keys (preventing NULL=scope_id bypass).
	err := env.store.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO local_dir_bindings (scope_type, scope_id, project_id, session_id, root_path, trusted, created_at, updated_at)
			 VALUES ('project', ?, NULL, NULL, '/tmp', 0, '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`,
			proj.ID,
		)
		return err
	})
	if err == nil {
		t.Fatal("expected CHECK constraint failure for project binding with NULL project_id")
	}
	err = env.store.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO local_dir_bindings (scope_type, scope_id, project_id, session_id, root_path, trusted, created_at, updated_at)
			 VALUES ('session', ?, NULL, NULL, '/tmp', 0, '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`,
			sess.ID,
		)
		return err
	})
	if err == nil {
		t.Fatal("expected CHECK constraint failure for session binding with NULL session_id")
	}

	if runtime.GOOS == "windows" {
		return
	}

	// Distinct sibling directories differing only by a trailing space.
	parent := t.TempDir()
	trimmedDir := filepath.Join(parent, "project")
	spacedDir := filepath.Join(parent, "project ")
	if err := os.MkdirAll(trimmedDir, 0o750); err != nil {
		t.Fatalf("MkdirAll trimmedDir: %v", err)
	}
	if err := os.MkdirAll(spacedDir, 0o750); err != nil {
		t.Fatalf("MkdirAll spacedDir: %v", err)
	}
	writeDiskFile(t, trimmedDir, "marker.txt", "TRIMMED_DIR\n")
	writeDiskFile(t, spacedDir, "marker.txt", "SPACED_DIR\n")

	b, err := env.mgr.BindProjectDir(ctx, proj.ID, spacedDir, workspace.WithTrusted(true))
	if err != nil {
		t.Fatalf("BindProjectDir spacedDir: %v", err)
	}
	if b.RootPath != spacedDir {
		t.Fatalf("RootPath = %q, want %q (trailing space lost)", b.RootPath, spacedDir)
	}
	res, err := env.mgr.ReadFile(ctx, workspace.ReadFileRequest{SessionID: sess.ID, Path: "marker.txt"})
	if err != nil || res.Content != "SPACED_DIR\n" {
		t.Fatalf("ReadFile from spacedDir = (%+v, %v), want SPACED_DIR", res, err)
	}
}

func TestTrustAndInspect_Unopenable000DirectoryBlocked(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("000 directory permission enforcement requires non-root Unix")
	}
	t.Parallel()
	ctx := context.Background()
	env := openTestEnv(t)
	proj, sess := createProjectAndSession(t, env.store)

	projDir := filepath.Join(t.TempDir(), "locked-proj")
	if err := os.MkdirAll(projDir, 0o750); err != nil {
		t.Fatalf("MkdirAll projDir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(projDir, 0o750) })

	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, projDir); err != nil {
		t.Fatalf("BindProjectDir: %v", err)
	}
	if err := os.Chmod(projDir, 0o000); err != nil {
		t.Fatalf("Chmod 0000: %v", err)
	}

	if _, err := env.mgr.TrustBinding(ctx, workspace.ScopeProject, proj.ID); !errors.Is(err, workspace.ErrWorkspaceMissing) {
		t.Fatalf("TrustBinding on 000 dir = %v, want ErrWorkspaceMissing", err)
	}
	stProj, err := env.mgr.InspectProjectWorkspace(ctx, proj.ID)
	if err != nil {
		t.Fatalf("InspectProjectWorkspace: %v", err)
	}
	if stProj.DirReady {
		t.Fatalf("expected DirReady=false for 000 dir, got %+v", stProj)
	}

	// Same check for a dedicated session directory: must report ErrDedicatedWorkspaceMissing.
	wtDir := filepath.Join(t.TempDir(), "locked-wt")
	if err := os.MkdirAll(wtDir, 0o750); err != nil {
		t.Fatalf("MkdirAll wtDir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(wtDir, 0o750) })

	if _, err := env.mgr.BindSessionDir(ctx, sess.ID, wtDir, workspace.WithTrusted(true)); err != nil {
		t.Fatalf("BindSessionDir: %v", err)
	}
	if err := os.Chmod(wtDir, 0o000); err != nil {
		t.Fatalf("Chmod wtDir 0000: %v", err)
	}
	if _, err := env.mgr.ResolveSessionWorkspace(ctx, sess.ID); !errors.Is(err, workspace.ErrDedicatedWorkspaceMissing) {
		t.Fatalf("ResolveSessionWorkspace on 000 dedicated dir = %v, want ErrDedicatedWorkspaceMissing", err)
	}
	stSess, err := env.mgr.InspectSessionWorkspace(ctx, sess.ID)
	if err != nil {
		t.Fatalf("InspectSessionWorkspace: %v", err)
	}
	if stSess.DirReady || stSess.BlockingReason != workspace.ReasonDedicatedWorkspaceMissing {
		t.Fatalf("unexpected 000 dedicated status: %+v", stSess)
	}
}
