package workspace_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wax0629/eri/pkg/core/store"
	"github.com/wax0629/eri/pkg/modules/workspace"
)

func TestWorktree_CreateIsolateDirtyGuardForceAndCleanRemove(t *testing.T) {
	ctx := context.Background()
	env := openTestEnv(t)
	wtRoot := filepath.Join(t.TempDir(), "worktrees")
	gs, err := workspace.NewGitService(env.mgr, workspace.WithWorktreesRoot(wtRoot))
	if err != nil {
		t.Fatalf("NewGitService: %v", err)
	}

	proj, sess := createProjectAndSession(t, env.store)
	repo := initTestGitRepo(t, true)
	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, repo); err != nil {
		t.Fatalf("BindProjectDir: %v", err)
	}

	// 1. Create managed worktree with auto-generated branch name.
	info, err := gs.CreateSessionWorktree(ctx, workspace.CreateWorktreeRequest{SessionID: sess.ID})
	if err != nil {
		t.Fatalf("CreateSessionWorktree: %v", err)
	}
	if info.SessionID != sess.ID || info.ProjectID != proj.ID || !strings.HasPrefix(info.Branch, "eri/") ||
		info.BaseRef != "HEAD" || len(info.HeadSHA) != 40 || info.Binding.Scope != workspace.ScopeSession || info.Binding.RootPath != info.Path {
		t.Fatalf("unexpected WorktreeInfo: %+v", info)
	}
	sessionRoot := filepath.Join(wtRoot, sess.ID)
	if rel, relErr := filepath.Rel(sessionRoot, info.Path); relErr != nil || rel == "." || strings.HasPrefix(rel, "..") {
		t.Fatalf("worktree path %q is not inside %q (rel=%q, err=%v)", info.Path, sessionRoot, rel, relErr)
	}

	// Verify JSON round-trip of WorktreeInfo.
	rawInfo, err := json.Marshal(info)
	if err != nil {
		t.Fatalf("json.Marshal(WorktreeInfo): %v", err)
	}
	var decodedInfo workspace.WorktreeInfo
	if err := json.Unmarshal(rawInfo, &decodedInfo); err != nil {
		t.Fatalf("json.Unmarshal(WorktreeInfo): %v", err)
	}
	if decodedInfo.Branch != info.Branch || decodedInfo.Path != info.Path {
		t.Fatalf("WorktreeInfo JSON round-trip mismatch: %+v", decodedInfo)
	}

	// Verify session binding and Git status reflect managed worktree.
	sessSt, err := gs.InspectGitStatus(ctx, workspace.GitScope{SessionID: sess.ID})
	if err != nil {
		t.Fatalf("InspectGitStatus worktree: %v", err)
	}
	if !sessSt.IsGitRepo || !sessSt.IsWorktree || !sessSt.ManagedWorktree || sessSt.Branch != info.Branch || !sessSt.Clean {
		t.Fatalf("unexpected worktree status: %+v", sessSt)
	}

	// 2. Edits inside worktree are strictly isolated from main repository.
	if _, err := env.mgr.WriteFile(ctx, workspace.WriteFileRequest{
		SessionID: sess.ID,
		Path:      "README.md",
		Content:   "# Edited in worktree\nline 2\n",
	}); err != nil {
		t.Fatalf("WriteFile in worktree: %v", err)
	}
	if _, err := env.mgr.WriteFile(ctx, workspace.WriteFileRequest{
		SessionID: sess.ID,
		Path:      "wt_only.txt",
		Content:   "untracked in worktree\n",
	}); err != nil {
		t.Fatalf("WriteFile untracked in worktree: %v", err)
	}

	// Main repository remains completely untouched and clean.
	mainSt, err := gs.InspectGitStatus(ctx, workspace.GitScope{ProjectID: proj.ID})
	if err != nil {
		t.Fatalf("InspectGitStatus main repo: %v", err)
	}
	if !mainSt.Clean || mainSt.IsWorktree || mainSt.ManagedWorktree {
		t.Fatalf("main repo status polluted by worktree changes: %+v", mainSt)
	}
	if got := readDiskFile(t, filepath.Join(repo, "README.md")); got != "# Test Repo\nline 2\n" {
		t.Fatalf("main repo README.md was modified: %q", got)
	}

	// Session Git diff reads the worktree edits.
	wtDiff, err := gs.GetGitDiff(ctx, workspace.GitDiffRequest{SessionID: sess.ID, Path: "README.md"})
	if err != nil {
		t.Fatalf("GetGitDiff in worktree: %v", err)
	}
	if !strings.Contains(wtDiff.NewContent, "Edited in worktree") || wtDiff.AddedLines != 1 || wtDiff.RemovedLines != 1 {
		t.Fatalf("unexpected worktree diff: %+v", wtDiff)
	}

	// 3. Removing dirty worktree with Force=false fails with ErrWorktreeDirty and keeps binding intact.
	if err := gs.RemoveSessionWorktree(ctx, workspace.RemoveWorktreeRequest{SessionID: sess.ID, Force: false}); !errors.Is(err, workspace.ErrWorktreeDirty) {
		t.Fatalf("RemoveSessionWorktree(Force=false) on dirty = %v, want ErrWorktreeDirty", err)
	}
	if _, err := os.Stat(info.Path); err != nil {
		t.Fatalf("dirty worktree directory unexpectedly removed: %v", err)
	}
	if _, err := env.mgr.GetSessionBinding(ctx, sess.ID); err != nil {
		t.Fatalf("session binding unexpectedly removed on ErrWorktreeDirty: %v", err)
	}

	// 4. Removing dirty worktree with Force=true succeeds, deletes directory, and unbinds session.
	if err := gs.RemoveSessionWorktree(ctx, workspace.RemoveWorktreeRequest{SessionID: sess.ID, Force: true}); err != nil {
		t.Fatalf("RemoveSessionWorktree(Force=true): %v", err)
	}
	if _, err := os.Stat(info.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("worktree directory still exists after Force=true remove (err=%v)", err)
	}
	if _, err := env.mgr.GetSessionBinding(ctx, sess.ID); !errors.Is(err, workspace.ErrBindingNotFound) {
		t.Fatalf("GetSessionBinding after remove = %v, want ErrBindingNotFound", err)
	}
	if listOut := runTestGit(t, repo, "worktree", "list", "--porcelain"); strings.Contains(listOut, info.Branch) {
		t.Fatalf("removed worktree still listed in git worktree list:\n%s", listOut)
	}

	// 5. Creating another worktree, committing a change (making it clean), and removing with Force=false succeeds
	// while preserving the committed branch in the main repository.
	info2, err := gs.CreateSessionWorktree(ctx, workspace.CreateWorktreeRequest{
		SessionID: sess.ID,
		Branch:    "feat/clean-remove",
	})
	if err != nil {
		t.Fatalf("CreateSessionWorktree second: %v", err)
	}
	writeDiskFile(t, info2.Path, "committed.txt", "saved work\n")
	runTestGit(t, info2.Path, "add", "committed.txt")
	runTestGit(t, info2.Path, "commit", "-m", "save work in worktree")

	if err := gs.RemoveSessionWorktree(ctx, workspace.RemoveWorktreeRequest{SessionID: sess.ID, Force: false}); err != nil {
		t.Fatalf("RemoveSessionWorktree(Force=false) on clean = %v", err)
	}
	if _, err := os.Stat(info2.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("clean worktree directory still exists (err=%v)", err)
	}
	// Branch with committed work remains safely preserved in main repo.
	if refs := runTestGit(t, repo, "show-ref", "--heads"); !strings.Contains(refs, "refs/heads/feat/clean-remove") {
		t.Fatalf("committed branch feat/clean-remove was unexpectedly deleted:\n%s", refs)
	}
}

func TestWorktree_CustomBaseRefAndErrorGuards(t *testing.T) {
	ctx := context.Background()
	env := openTestEnv(t)
	wtRoot := filepath.Join(t.TempDir(), "worktrees")

	// Service without WorktreesRoot rejects worktree mutations with ErrInvalidConfig.
	gsNoRoot, err := workspace.NewGitService(env.mgr)
	if err != nil {
		t.Fatalf("NewGitService no root: %v", err)
	}
	proj, sess := createProjectAndSession(t, env.store)
	if _, err := gsNoRoot.CreateSessionWorktree(ctx, workspace.CreateWorktreeRequest{SessionID: sess.ID}); !errors.Is(err, workspace.ErrInvalidConfig) {
		t.Fatalf("CreateSessionWorktree without root = %v, want ErrInvalidConfig", err)
	}
	if err := gsNoRoot.RemoveSessionWorktree(ctx, workspace.RemoveWorktreeRequest{SessionID: sess.ID}); !errors.Is(err, workspace.ErrInvalidConfig) {
		t.Fatalf("RemoveSessionWorktree without root = %v, want ErrInvalidConfig", err)
	}

	gs, err := workspace.NewGitService(env.mgr, workspace.WithWorktreesRoot(wtRoot))
	if err != nil {
		t.Fatalf("NewGitService: %v", err)
	}

	// Nil receiver guards.
	var nilGS *workspace.GitService
	if _, err := nilGS.CreateSessionWorktree(ctx, workspace.CreateWorktreeRequest{SessionID: sess.ID}); !errors.Is(err, workspace.ErrInvalidConfig) {
		t.Fatalf("nil.CreateSessionWorktree = %v, want ErrInvalidConfig", err)
	}
	if err := nilGS.RemoveSessionWorktree(ctx, workspace.RemoveWorktreeRequest{SessionID: sess.ID}); !errors.Is(err, workspace.ErrInvalidConfig) {
		t.Fatalf("nil.RemoveSessionWorktree = %v, want ErrInvalidConfig", err)
	}

	// Invalid / traversal session IDs rejected with ErrInvalidInput.
	for _, badID := range []string{"", "..", ".", "a/b", `a\b`, "a:b", "bad id"} {
		if _, err := gs.CreateSessionWorktree(ctx, workspace.CreateWorktreeRequest{SessionID: badID}); !errors.Is(err, workspace.ErrInvalidInput) {
			t.Fatalf("CreateSessionWorktree(session=%q) = %v, want ErrInvalidInput", badID, err)
		}
		if err := gs.RemoveSessionWorktree(ctx, workspace.RemoveWorktreeRequest{SessionID: badID}); !errors.Is(err, workspace.ErrInvalidInput) {
			t.Fatalf("RemoveSessionWorktree(session=%q) = %v, want ErrInvalidInput", badID, err)
		}
	}

	// Missing session returns store.ErrNotFound.
	if _, err := gs.CreateSessionWorktree(ctx, workspace.CreateWorktreeRequest{SessionID: "no-such-sess"}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("CreateSessionWorktree missing session = %v, want store.ErrNotFound", err)
	}
	if err := gs.RemoveSessionWorktree(ctx, workspace.RemoveWorktreeRequest{SessionID: "no-such-sess"}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("RemoveSessionWorktree missing session = %v, want store.ErrNotFound", err)
	}

	// Standalone session without ProjectID returns ErrWorkspaceUnbound.
	standalone, err := env.store.CreateSession(ctx, store.Session{Title: "standalone"})
	if err != nil {
		t.Fatalf("CreateSession standalone: %v", err)
	}
	if _, err := gs.CreateSessionWorktree(ctx, workspace.CreateWorktreeRequest{SessionID: standalone.ID}); !errors.Is(err, workspace.ErrWorkspaceUnbound) {
		t.Fatalf("CreateSessionWorktree standalone = %v, want ErrWorkspaceUnbound", err)
	}

	// Project with no bound directory returns ErrWorkspaceUnbound.
	if _, err := gs.CreateSessionWorktree(ctx, workspace.CreateWorktreeRequest{SessionID: sess.ID}); !errors.Is(err, workspace.ErrWorkspaceUnbound) {
		t.Fatalf("CreateSessionWorktree unbound project = %v, want ErrWorkspaceUnbound", err)
	}

	// Project bound to non-Git dir returns ErrNotGitRepo.
	plainDir := t.TempDir()
	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, plainDir); err != nil {
		t.Fatalf("BindProjectDir plainDir: %v", err)
	}
	if _, err := gs.CreateSessionWorktree(ctx, workspace.CreateWorktreeRequest{SessionID: sess.ID}); !errors.Is(err, workspace.ErrNotGitRepo) {
		t.Fatalf("CreateSessionWorktree plainDir = %v, want ErrNotGitRepo", err)
	}

	// Project bound to unborn Git repo (zero commits) returns ErrNotGitRepo.
	unbornRepo := initTestGitRepo(t, false)
	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, unbornRepo); err != nil {
		t.Fatalf("BindProjectDir unbornRepo: %v", err)
	}
	if _, err := gs.CreateSessionWorktree(ctx, workspace.CreateWorktreeRequest{SessionID: sess.ID}); !errors.Is(err, workspace.ErrNotGitRepo) {
		t.Fatalf("CreateSessionWorktree unbornRepo = %v, want ErrNotGitRepo", err)
	}

	// Bind valid multi-commit repo and verify BaseRef, branch validation, duplicate branch, and dedicated guard.
	repo := initTestGitRepo(t, true)
	firstSHA := strings.TrimSpace(runTestGit(t, repo, "rev-parse", "HEAD"))
	writeDiskFile(t, repo, "second.txt", "second commit\n")
	runTestGit(t, repo, "add", "second.txt")
	runTestGit(t, repo, "commit", "-m", "second commit")
	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, repo); err != nil {
		t.Fatalf("BindProjectDir repo: %v", err)
	}

	for _, badBranch := range []string{"-flag", "bad..name", "HEAD", "@", "with space", "bad~1"} {
		if _, err := gs.CreateSessionWorktree(ctx, workspace.CreateWorktreeRequest{SessionID: sess.ID, Branch: badBranch}); !errors.Is(err, workspace.ErrInvalidInput) {
			t.Fatalf("CreateSessionWorktree(branch=%q) = %v, want ErrInvalidInput", badBranch, err)
		}
	}
	for _, badBase := range []string{"-flag", "refs/heads/nonexistent", "bad ref"} {
		if _, err := gs.CreateSessionWorktree(ctx, workspace.CreateWorktreeRequest{SessionID: sess.ID, BaseRef: badBase}); !errors.Is(err, workspace.ErrInvalidInput) {
			t.Fatalf("CreateSessionWorktree(baseRef=%q) = %v, want ErrInvalidInput", badBase, err)
		}
	}
	if _, err := gs.CreateSessionWorktree(ctx, workspace.CreateWorktreeRequest{SessionID: sess.ID, Branch: "main"}); !errors.Is(err, workspace.ErrWorktreeExists) {
		t.Fatalf("CreateSessionWorktree(branch=main) = %v, want ErrWorktreeExists", err)
	}

	// Create from explicit historical BaseRef (firstSHA, before second.txt existed).
	info, err := gs.CreateSessionWorktree(ctx, workspace.CreateWorktreeRequest{
		SessionID: sess.ID,
		Branch:    "feat/from-first",
		BaseRef:   firstSHA,
	})
	if err != nil {
		t.Fatalf("CreateSessionWorktree with BaseRef: %v", err)
	}
	if info.HeadSHA != firstSHA || info.BaseRef != firstSHA {
		t.Fatalf("BaseRef mismatch: %+v, want %s", info, firstSHA)
	}
	if _, err := os.Stat(filepath.Join(info.Path, "second.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("worktree checked out at firstSHA unexpectedly contains second.txt (err=%v)", err)
	}

	// Creating a second worktree on the same session returns ErrSessionHasDedicatedWorkspace.
	if _, err := gs.CreateSessionWorktree(ctx, workspace.CreateWorktreeRequest{SessionID: sess.ID}); !errors.Is(err, workspace.ErrSessionHasDedicatedWorkspace) {
		t.Fatalf("second CreateSessionWorktree = %v, want ErrSessionHasDedicatedWorkspace", err)
	}
}

func TestWorktree_RemoveRejectsUnmanagedExternalCrossSessionAndSymlink(t *testing.T) {
	ctx := context.Background()
	env := openTestEnv(t)
	wtRoot := filepath.Join(t.TempDir(), "worktrees")
	gs, err := workspace.NewGitService(env.mgr, workspace.WithWorktreesRoot(wtRoot))
	if err != nil {
		t.Fatalf("NewGitService: %v", err)
	}

	proj, sessA := createProjectAndSession(t, env.store)
	sessB, err := env.store.CreateSession(ctx, store.Session{ProjectID: proj.ID, Title: "sess-b"})
	if err != nil {
		t.Fatalf("CreateSession sessB: %v", err)
	}
	repo := initTestGitRepo(t, true)
	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, repo); err != nil {
		t.Fatalf("BindProjectDir: %v", err)
	}

	// 1. Session with no dedicated binding returns ErrWorktreeNotManaged.
	if err := gs.RemoveSessionWorktree(ctx, workspace.RemoveWorktreeRequest{SessionID: sessA.ID, Force: true}); !errors.Is(err, workspace.ErrWorktreeNotManaged) {
		t.Fatalf("RemoveSessionWorktree unbound = %v, want ErrWorktreeNotManaged", err)
	}

	// 2. Session manually bound to an external user worktree MUST NOT be removed even with Force=true.
	externalWT := filepath.Join(t.TempDir(), "user-manual-wt")
	runTestGit(t, repo, "worktree", "add", "-b", "user-manual", "--", externalWT, "HEAD")
	keepFile := writeDiskFile(t, externalWT, "keep.txt", "do not delete\n")
	if _, err := env.mgr.BindSessionDir(ctx, sessA.ID, externalWT); err != nil {
		t.Fatalf("BindSessionDir externalWT: %v", err)
	}
	// Verify InspectGitStatus reports IsWorktree=true but ManagedWorktree=false.
	extSt, err := gs.InspectGitStatus(ctx, workspace.GitScope{SessionID: sessA.ID})
	if err != nil {
		t.Fatalf("InspectGitStatus externalWT: %v", err)
	}
	if !extSt.IsWorktree || extSt.ManagedWorktree {
		t.Fatalf("externalWT status = (IsWorktree=%v, ManagedWorktree=%v), want (true, false)", extSt.IsWorktree, extSt.ManagedWorktree)
	}
	if err := gs.RemoveSessionWorktree(ctx, workspace.RemoveWorktreeRequest{SessionID: sessA.ID, Force: true}); !errors.Is(err, workspace.ErrWorktreeNotManaged) {
		t.Fatalf("RemoveSessionWorktree externalWT = %v, want ErrWorktreeNotManaged", err)
	}
	if got := readDiskFile(t, keepFile); got != "do not delete\n" {
		t.Fatalf("externalWT file was damaged: %q", got)
	}

	// 3. Session bound to another session's managed worktree is rejected with ErrWorktreeNotManaged.
	wtB, err := gs.CreateSessionWorktree(ctx, workspace.CreateWorktreeRequest{SessionID: sessB.ID})
	if err != nil {
		t.Fatalf("CreateSessionWorktree sessB: %v", err)
	}
	if _, err := env.mgr.BindSessionDir(ctx, sessA.ID, wtB.Path); err != nil {
		t.Fatalf("BindSessionDir cross-session: %v", err)
	}
	if err := gs.RemoveSessionWorktree(ctx, workspace.RemoveWorktreeRequest{SessionID: sessA.ID, Force: true}); !errors.Is(err, workspace.ErrWorktreeNotManaged) {
		t.Fatalf("RemoveSessionWorktree cross-session = %v, want ErrWorktreeNotManaged", err)
	}
	if _, err := os.Stat(wtB.Path); err != nil {
		t.Fatalf("sessB worktree was damaged by sessA remove attempt: %v", err)
	}

	// 4. Session bound to the session root itself or a plain non-worktree subdir under wtRoot is rejected.
	sessARoot := filepath.Join(wtRoot, sessA.ID)
	plainSub := filepath.Join(sessARoot, "plain-not-git")
	if err := os.MkdirAll(plainSub, 0o750); err != nil {
		t.Fatalf("MkdirAll plainSub: %v", err)
	}
	plainKeep := writeDiskFile(t, plainSub, "keep.txt", "safe\n")

	if _, err := env.mgr.BindSessionDir(ctx, sessA.ID, sessARoot); err != nil {
		t.Fatalf("BindSessionDir sessARoot: %v", err)
	}
	if err := gs.RemoveSessionWorktree(ctx, workspace.RemoveWorktreeRequest{SessionID: sessA.ID, Force: true}); !errors.Is(err, workspace.ErrWorktreeNotManaged) {
		t.Fatalf("RemoveSessionWorktree sessARoot = %v, want ErrWorktreeNotManaged", err)
	}

	if _, err := env.mgr.BindSessionDir(ctx, sessA.ID, plainSub); err != nil {
		t.Fatalf("BindSessionDir plainSub: %v", err)
	}
	if err := gs.RemoveSessionWorktree(ctx, workspace.RemoveWorktreeRequest{SessionID: sessA.ID, Force: true}); !errors.Is(err, workspace.ErrWorktreeNotManaged) {
		t.Fatalf("RemoveSessionWorktree plainSub = %v, want ErrWorktreeNotManaged", err)
	}
	if got := readDiskFile(t, plainKeep); got != "safe\n" {
		t.Fatalf("plainSub file was damaged: %q", got)
	}

	// 5. Symlink placed inside <worktreesRoot>/<session_id>/ pointing to external worktree is rejected.
	if runtime.GOOS != "windows" {
		symWT := filepath.Join(sessARoot, "sym-escape")
		if err := os.Symlink(externalWT, symWT); err != nil {
			t.Fatalf("Symlink symWT: %v", err)
		}
		if _, err := env.mgr.BindSessionDir(ctx, sessA.ID, symWT); err != nil {
			t.Fatalf("BindSessionDir symWT: %v", err)
		}
		if err := gs.RemoveSessionWorktree(ctx, workspace.RemoveWorktreeRequest{SessionID: sessA.ID, Force: true}); !errors.Is(err, workspace.ErrWorktreeNotManaged) {
			t.Fatalf("RemoveSessionWorktree symlink = %v, want ErrWorktreeNotManaged", err)
		}
		if got := readDiskFile(t, keepFile); got != "do not delete\n" {
			t.Fatalf("symlink target externalWT was damaged: %q", got)
		}
	}
}

func TestWorktree_BindFailureRollsBackWorktreeAndBranch(t *testing.T) {
	ctx := context.Background()
	env := openTestEnv(t)
	wtRoot := filepath.Join(t.TempDir(), "worktrees")

	proj, sess := createProjectAndSession(t, env.store)
	repo := initTestGitRepo(t, true)
	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, repo); err != nil {
		t.Fatalf("BindProjectDir: %v", err)
	}

	// Open a read-only store view so git worktree add succeeds on disk, then BindSessionDir fails
	// with store.ErrReadOnly, exercising the real rollback path without mocks.
	roStore, err := store.OpenReadOnly(env.db)
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	t.Cleanup(func() { _ = roStore.Close() })
	roMgr, err := workspace.NewManager(roStore)
	if err != nil {
		t.Fatalf("NewManager(roStore): %v", err)
	}
	roGS, err := workspace.NewGitService(roMgr, workspace.WithWorktreesRoot(wtRoot))
	if err != nil {
		t.Fatalf("NewGitService(roMgr): %v", err)
	}

	const branchName = "feat/must-rollback"
	if _, err := roGS.CreateSessionWorktree(ctx, workspace.CreateWorktreeRequest{
		SessionID: sess.ID,
		Branch:    branchName,
	}); !errors.Is(err, store.ErrReadOnly) {
		t.Fatalf("CreateSessionWorktree on read-only store = %v, want store.ErrReadOnly", err)
	}

	// Verify rollback removed the worktree directory, git worktree registration, and newly created branch.
	sessionRoot := filepath.Join(wtRoot, sess.ID)
	if entries, err := os.ReadDir(sessionRoot); err == nil && len(entries) > 0 {
		t.Fatalf("worktree directory was not rolled back under %s: %v", sessionRoot, entries)
	}
	if listOut := runTestGit(t, repo, "worktree", "list", "--porcelain"); strings.Contains(listOut, branchName) {
		t.Fatalf("rolled-back worktree still registered in git:\n%s", listOut)
	}
	if refs := runTestGit(t, repo, "show-ref", "--heads"); strings.Contains(refs, "refs/heads/"+branchName) {
		t.Fatalf("rolled-back branch %q was not deleted:\n%s", branchName, refs)
	}
}

// TestInvariant3_MissingManagedWorktreeNeverFallsBack is a named regression test for Issue #5 §3.2 #3:
// after a session's managed worktree directory is deleted externally on disk, both InspectGitStatus
// and GetGitDiff MUST return ErrDedicatedWorkspaceMissing and MUST NEVER fall back to the project's
// main repository, the scratch directory, or the process working directory. Subsequent
// RemoveSessionWorktree prunes the stale git worktree record and cleanly unbinds the session.
func TestInvariant3_MissingManagedWorktreeNeverFallsBack(t *testing.T) {
	ctx := context.Background()
	scratchRoot := filepath.Join(t.TempDir(), "scratch")
	wtRoot := filepath.Join(t.TempDir(), "worktrees")
	env := openTestEnv(t, workspace.WithScratchRoot(scratchRoot))
	gs, err := workspace.NewGitService(env.mgr, workspace.WithWorktreesRoot(wtRoot))
	if err != nil {
		t.Fatalf("NewGitService: %v", err)
	}

	proj, sess := createProjectAndSession(t, env.store)
	mainRepo := initTestGitRepo(t, true)
	writeDiskFile(t, mainRepo, "tracked.txt", "main repo content\n")
	runTestGit(t, mainRepo, "add", "tracked.txt")
	runTestGit(t, mainRepo, "commit", "-m", "add tracked")
	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, mainRepo); err != nil {
		t.Fatalf("BindProjectDir: %v", err)
	}

	// Point process CWD to a decoy Git repository to ensure CWD fallback is impossible.
	decoyCWD := initTestGitRepo(t, true)
	writeDiskFile(t, decoyCWD, "tracked.txt", "decoy cwd content\n")
	t.Chdir(decoyCWD)

	// Create managed worktree and verify it resolves normally before deletion.
	wtInfo, err := gs.CreateSessionWorktree(ctx, workspace.CreateWorktreeRequest{SessionID: sess.ID})
	if err != nil {
		t.Fatalf("CreateSessionWorktree: %v", err)
	}
	writeDiskFile(t, wtInfo.Path, "tracked.txt", "worktree edit\n")
	beforeSt, err := gs.InspectGitStatus(ctx, workspace.GitScope{SessionID: sess.ID})
	if err != nil || !beforeSt.ManagedWorktree || beforeSt.Clean {
		t.Fatalf("InspectGitStatus before deletion = (%+v, %v), want dirty managed worktree", beforeSt, err)
	}

	// Externally delete the managed worktree directory from disk.
	if err := os.RemoveAll(wtInfo.Path); err != nil {
		t.Fatalf("RemoveAll(wtInfo.Path): %v", err)
	}

	// InspectGitStatus (session-only and session+project) MUST return ErrDedicatedWorkspaceMissing.
	for _, scope := range []workspace.GitScope{
		{SessionID: sess.ID},
		{SessionID: sess.ID, ProjectID: proj.ID},
	} {
		if st, err := gs.InspectGitStatus(ctx, scope); !errors.Is(err, workspace.ErrDedicatedWorkspaceMissing) || !errors.Is(err, workspace.ErrWorkspaceMissing) {
			t.Fatalf("InspectGitStatus(%+v) = (%+v, %v), want ErrDedicatedWorkspaceMissing", scope, st, err)
		}
	}

	// GetGitDiff (unstaged and staged, session-only and session+project) MUST return ErrDedicatedWorkspaceMissing.
	for _, req := range []workspace.GitDiffRequest{
		{SessionID: sess.ID, Path: "tracked.txt", Staged: false},
		{SessionID: sess.ID, ProjectID: proj.ID, Path: "tracked.txt", Staged: true},
	} {
		if diff, err := gs.GetGitDiff(ctx, req); !errors.Is(err, workspace.ErrDedicatedWorkspaceMissing) || !errors.Is(err, workspace.ErrWorkspaceMissing) {
			t.Fatalf("GetGitDiff(%+v) = (%+v, %v), want ErrDedicatedWorkspaceMissing", req, diff, err)
		}
	}

	// Scratch directory must never have been lazily created as a fallback.
	if _, err := os.Stat(filepath.Join(scratchRoot, sess.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("scratch directory must not be created on missing dedicated worktree (err=%v)", err)
	}

	// RemoveSessionWorktree prunes the stale git worktree record and unbinds the session safely.
	if err := gs.RemoveSessionWorktree(ctx, workspace.RemoveWorktreeRequest{SessionID: sess.ID, Force: false}); err != nil {
		t.Fatalf("RemoveSessionWorktree after external deletion: %v", err)
	}
	if _, err := env.mgr.GetSessionBinding(ctx, sess.ID); !errors.Is(err, workspace.ErrBindingNotFound) {
		t.Fatalf("session binding survived prune+unbind: %v", err)
	}
	if listOut := runTestGit(t, mainRepo, "worktree", "list", "--porcelain"); strings.Contains(listOut, wtInfo.Branch) {
		t.Fatalf("stale worktree was not pruned from main repo:\n%s", listOut)
	}

	// Once explicitly unbound, the session inherits the project's main repository again.
	afterSt, err := gs.InspectGitStatus(ctx, workspace.GitScope{SessionID: sess.ID})
	if err != nil {
		t.Fatalf("InspectGitStatus after unbind: %v", err)
	}
	if !afterSt.IsGitRepo || afterSt.IsWorktree || afterSt.ManagedWorktree || !afterSt.Clean {
		t.Fatalf("unexpected status after unbind: %+v", afterSt)
	}
}

func TestWorktree_ConcurrentCreateSerializesCleanly(t *testing.T) {
	ctx := context.Background()
	env := openTestEnv(t)
	wtRoot := filepath.Join(t.TempDir(), "worktrees")
	gs, err := workspace.NewGitService(env.mgr, workspace.WithWorktreesRoot(wtRoot))
	if err != nil {
		t.Fatalf("NewGitService: %v", err)
	}

	proj, sess := createProjectAndSession(t, env.store)
	repo := initTestGitRepo(t, true)
	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, repo); err != nil {
		t.Fatalf("BindProjectDir: %v", err)
	}

	const workers = 4
	var (
		wg          sync.WaitGroup
		mu          sync.Mutex
		successes   int
		alreadyHave int
		otherErrs   []error
	)
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			_, createErr := gs.CreateSessionWorktree(ctx, workspace.CreateWorktreeRequest{SessionID: sess.ID})
			mu.Lock()
			defer mu.Unlock()
			switch {
			case createErr == nil:
				successes++
			case errors.Is(createErr, workspace.ErrSessionHasDedicatedWorkspace):
				alreadyHave++
			default:
				otherErrs = append(otherErrs, createErr)
			}
		}()
	}
	wg.Wait()

	if successes != 1 || alreadyHave != workers-1 || len(otherErrs) != 0 {
		t.Fatalf("concurrent create results: successes=%d alreadyHave=%d otherErrs=%v", successes, alreadyHave, otherErrs)
	}
	entries, err := os.ReadDir(filepath.Join(wtRoot, sess.ID))
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected exactly 1 worktree dir under session root, got entries=%v err=%v", entries, err)
	}
}

func TestWorktree_CrossEntrypointBindTOCTOU(t *testing.T) {
	ctx := context.Background()
	env := openTestEnv(t)
	wtRoot := filepath.Join(t.TempDir(), "worktrees")
	gs, err := workspace.NewGitService(env.mgr, workspace.WithWorktreesRoot(wtRoot))
	if err != nil {
		t.Fatalf("NewGitService: %v", err)
	}

	proj, _ := createProjectAndSession(t, env.store)
	repo := initTestGitRepo(t, true)
	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, repo); err != nil {
		t.Fatalf("BindProjectDir: %v", err)
	}

	// 1. CreateSessionWorktree racing against Manager.BindSessionDir must never overwrite customDir;
	// if BindSessionDir wins during git worktree add, CreateSessionWorktree must return
	// ErrSessionHasDedicatedWorkspace and roll back both the worktree directory and branch.
	hitCreateRollback := false
	for attempt := 0; attempt < 5; attempt++ {
		sess, err := env.store.CreateSession(ctx, store.Session{ProjectID: proj.ID, Title: fmt.Sprintf("toctou-create-%d", attempt)})
		if err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		customDir := t.TempDir()
		sessionRoot := filepath.Join(wtRoot, sess.ID)
		branch := fmt.Sprintf("feat/toctou-create-%d", attempt)

		doneWatch := make(chan error, 1)
		go func() {
			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				if _, statErr := os.Stat(sessionRoot); statErr == nil {
					_, bindErr := env.mgr.BindSessionDir(ctx, sess.ID, customDir)
					doneWatch <- bindErr
					return
				}
				time.Sleep(200 * time.Microsecond)
			}
			_, bindErr := env.mgr.BindSessionDir(ctx, sess.ID, customDir)
			doneWatch <- bindErr
		}()

		_, createErr := gs.CreateSessionWorktree(ctx, workspace.CreateWorktreeRequest{
			SessionID: sess.ID,
			Branch:    branch,
		})
		if bindErr := <-doneWatch; bindErr != nil {
			t.Fatalf("attempt %d BindSessionDir: %v", attempt, bindErr)
		}

		binding, err := env.mgr.GetSessionBinding(ctx, sess.ID)
		if err != nil {
			t.Fatalf("attempt %d GetSessionBinding: %v", attempt, err)
		}
		if binding.RootPath != filepath.Clean(customDir) {
			t.Fatalf("attempt %d binding.RootPath = %q, want %q (createErr=%v)", attempt, binding.RootPath, filepath.Clean(customDir), createErr)
		}
		if createErr != nil {
			if !errors.Is(createErr, workspace.ErrSessionHasDedicatedWorkspace) {
				t.Fatalf("attempt %d createErr = %v, want ErrSessionHasDedicatedWorkspace", attempt, createErr)
			}
			hitCreateRollback = true
			if refs := runTestGit(t, repo, "show-ref", "--heads"); strings.Contains(refs, "refs/heads/"+branch) {
				t.Fatalf("attempt %d branch %q leaked after TOCTOU rollback:\n%s", attempt, branch, refs)
			}
			if _, statErr := os.Stat(sessionRoot); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("attempt %d sessionRoot %s was not cleaned up after rollback (err=%v)", attempt, sessionRoot, statErr)
			}
			break
		}
	}
	if !hitCreateRollback {
		t.Log("concurrent BindSessionDir completed after CreateSessionWorktree in all attempts; binding invariant still held")
	}

	// 2. RemoveSessionWorktree racing against Manager.BindSessionDir must never delete the newly rebound customDir.
	for attempt := 0; attempt < 5; attempt++ {
		sess, err := env.store.CreateSession(ctx, store.Session{ProjectID: proj.ID, Title: fmt.Sprintf("toctou-remove-%d", attempt)})
		if err != nil {
			t.Fatalf("CreateSession remove: %v", err)
		}
		info, err := gs.CreateSessionWorktree(ctx, workspace.CreateWorktreeRequest{
			SessionID: sess.ID,
			Branch:    fmt.Sprintf("feat/toctou-remove-%d", attempt),
		})
		if err != nil {
			t.Fatalf("CreateSessionWorktree remove setup: %v", err)
		}
		customDir := t.TempDir()

		doneRebind := make(chan error, 1)
		go func() {
			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				if _, statErr := os.Stat(info.Path); errors.Is(statErr, os.ErrNotExist) {
					_, bindErr := env.mgr.BindSessionDir(ctx, sess.ID, customDir)
					doneRebind <- bindErr
					return
				}
				time.Sleep(200 * time.Microsecond)
			}
			_, bindErr := env.mgr.BindSessionDir(ctx, sess.ID, customDir)
			doneRebind <- bindErr
		}()

		rmErr := gs.RemoveSessionWorktree(ctx, workspace.RemoveWorktreeRequest{SessionID: sess.ID, Force: false})
		if bindErr := <-doneRebind; bindErr != nil {
			t.Fatalf("remove attempt %d BindSessionDir: %v", attempt, bindErr)
		}
		if rmErr != nil && !errors.Is(rmErr, workspace.ErrWorktreeNotManaged) {
			t.Fatalf("remove attempt %d RemoveSessionWorktree: %v", attempt, rmErr)
		}
		binding, err := env.mgr.GetSessionBinding(ctx, sess.ID)
		if err != nil {
			t.Fatalf("remove attempt %d GetSessionBinding = %v, want %q preserved", attempt, err, customDir)
		}
		if binding.RootPath != filepath.Clean(customDir) {
			t.Fatalf("remove attempt %d binding.RootPath = %q, want %q", attempt, binding.RootPath, filepath.Clean(customDir))
		}
	}
}

func TestWorktree_MainRepoTrailingSpacePath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows disallows trailing spaces in directory names")
	}
	ctx := context.Background()
	env := openTestEnv(t)
	wtRoot := filepath.Join(t.TempDir(), "worktrees")
	gs, err := workspace.NewGitService(env.mgr, workspace.WithWorktreesRoot(wtRoot))
	if err != nil {
		t.Fatalf("NewGitService: %v", err)
	}

	proj, sess := createProjectAndSession(t, env.store)
	spacedRepo := filepath.Join(t.TempDir(), "repo trailing space ")
	if err := os.MkdirAll(spacedRepo, 0o750); err != nil {
		t.Fatalf("MkdirAll(%q): %v", spacedRepo, err)
	}
	runTestGit(t, spacedRepo, "init")
	runTestGit(t, spacedRepo, "symbolic-ref", "HEAD", "refs/heads/main")
	writeDiskFile(t, spacedRepo, "README.md", "spaced\n")
	runTestGit(t, spacedRepo, "add", "README.md")
	runTestGit(t, spacedRepo, "commit", "-m", "init")

	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, spacedRepo); err != nil {
		t.Fatalf("BindProjectDir: %v", err)
	}
	info, err := gs.CreateSessionWorktree(ctx, workspace.CreateWorktreeRequest{SessionID: sess.ID, Branch: "feat/spaced"})
	if err != nil {
		t.Fatalf("CreateSessionWorktree: %v", err)
	}
	if err := gs.RemoveSessionWorktree(ctx, workspace.RemoveWorktreeRequest{SessionID: sess.ID, Force: false}); err != nil {
		t.Fatalf("RemoveSessionWorktree on trailing-space main repo: %v", err)
	}
	if _, err := os.Stat(info.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("worktree path %q still exists (err=%v)", info.Path, err)
	}
}
