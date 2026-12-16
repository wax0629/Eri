package workspace_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/wax0629/eri/pkg/core/store"
	"github.com/wax0629/eri/pkg/modules/workspace"
)

func runTestGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	fullArgs := append([]string{"-c", "commit.gpgsign=false", "-c", "tag.gpgSign=false"}, args...)
	cmd := exec.Command("git", fullArgs...)
	cmd.Dir = dir
	env := make([]string, 0, len(os.Environ())+7)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "GIT_") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=Test Author",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test Committer",
		"GIT_COMMITTER_EMAIL=test@example.com",
		"LC_ALL=C",
	)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
	}
	return string(out)
}

func initTestGitRepo(t *testing.T, withCommit bool) string {
	t.Helper()
	repoDir := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(repoDir, 0o750); err != nil {
		t.Fatalf("MkdirAll(%s): %v", repoDir, err)
	}
	runTestGit(t, repoDir, "init")
	runTestGit(t, repoDir, "symbolic-ref", "HEAD", "refs/heads/main")
	if withCommit {
		writeDiskFile(t, repoDir, "README.md", "# Test Repo\nline 2\n")
		runTestGit(t, repoDir, "add", "README.md")
		runTestGit(t, repoDir, "commit", "-m", "initial commit")
	}
	return repoDir
}

func TestGitService_ConfigAndInputValidation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := openTestEnv(t)

	if _, err := workspace.NewGitService(nil); !errors.Is(err, workspace.ErrInvalidConfig) {
		t.Fatalf("NewGitService(nil) = %v, want ErrInvalidConfig", err)
	}
	for _, tc := range []struct {
		name string
		opt  workspace.GitOption
	}{
		{name: "empty worktrees root", opt: workspace.WithWorktreesRoot("")},
		{name: "relative worktrees root", opt: workspace.WithWorktreesRoot("relative/wt")},
		{name: "nul worktrees root", opt: workspace.WithWorktreesRoot("/tmp/bad\x00dir")},
		{name: "zero timeout", opt: workspace.WithGitCommandTimeout(0)},
		{name: "negative timeout", opt: workspace.WithGitCommandTimeout(-time.Second)},
		{name: "zero max diff bytes", opt: workspace.WithMaxGitDiffBytes(0)},
		{name: "negative max diff bytes", opt: workspace.WithMaxGitDiffBytes(-5)},
		{name: "max int64 diff bytes", opt: workspace.WithMaxGitDiffBytes(math.MaxInt64)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := workspace.NewGitService(env.mgr, tc.opt); !errors.Is(err, workspace.ErrInvalidConfig) {
				t.Fatalf("NewGitService(%s) = %v, want ErrInvalidConfig", tc.name, err)
			}
		})
	}

	// Nil option is ignored cleanly.
	gs, err := workspace.NewGitService(env.mgr, nil, workspace.WithGitCommandTimeout(5*time.Second))
	if err != nil {
		t.Fatalf("NewGitService valid: %v", err)
	}

	// Nil receiver fails with ErrInvalidConfig.
	var nilGS *workspace.GitService
	if _, err := nilGS.InspectGitStatus(ctx, workspace.GitScope{ProjectID: "p1"}); !errors.Is(err, workspace.ErrInvalidConfig) {
		t.Fatalf("nil.InspectGitStatus = %v, want ErrInvalidConfig", err)
	}
	if _, err := nilGS.GetGitDiff(ctx, workspace.GitDiffRequest{ProjectID: "p1", Path: "a.txt"}); !errors.Is(err, workspace.ErrInvalidConfig) {
		t.Fatalf("nil.GetGitDiff = %v, want ErrInvalidConfig", err)
	}

	// Empty scope returns ErrInvalidInput; missing entities return store.ErrNotFound.
	if _, err := gs.InspectGitStatus(ctx, workspace.GitScope{}); !errors.Is(err, workspace.ErrInvalidInput) {
		t.Fatalf("InspectGitStatus empty scope = %v, want ErrInvalidInput", err)
	}
	if _, err := gs.InspectGitStatus(ctx, workspace.GitScope{ProjectID: "no-such-proj"}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("InspectGitStatus missing project = %v, want store.ErrNotFound", err)
	}
	if _, err := gs.InspectGitStatus(ctx, workspace.GitScope{SessionID: "no-such-sess"}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("InspectGitStatus missing session = %v, want store.ErrNotFound", err)
	}

	// Unbound project/session without scratch root returns ErrWorkspaceUnbound.
	proj, sess := createProjectAndSession(t, env.store)
	if _, err := gs.InspectGitStatus(ctx, workspace.GitScope{ProjectID: proj.ID}); !errors.Is(err, workspace.ErrWorkspaceUnbound) {
		t.Fatalf("InspectGitStatus unbound project = %v, want ErrWorkspaceUnbound", err)
	}
	if _, err := gs.InspectGitStatus(ctx, workspace.GitScope{SessionID: sess.ID}); !errors.Is(err, workspace.ErrWorkspaceUnbound) {
		t.Fatalf("InspectGitStatus unbound session = %v, want ErrWorkspaceUnbound", err)
	}

	// Mismatched project/session scope returns ErrInvalidInput.
	otherProj, err := env.store.CreateProject(ctx, store.Project{Name: "other"})
	if err != nil {
		t.Fatalf("CreateProject other: %v", err)
	}
	if _, err := gs.InspectGitStatus(ctx, workspace.GitScope{ProjectID: otherProj.ID, SessionID: sess.ID}); !errors.Is(err, workspace.ErrInvalidInput) {
		t.Fatalf("InspectGitStatus mismatched scope = %v, want ErrInvalidInput", err)
	}

	// Pre-canceled context propagates context.Canceled.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := gs.InspectGitStatus(canceledCtx, workspace.GitScope{ProjectID: proj.ID}); !errors.Is(err, context.Canceled) {
		t.Fatalf("InspectGitStatus canceled = %v, want context.Canceled", err)
	}
}

func TestInspectGitStatus_NonGitAndScratchDegradeGracefully(t *testing.T) {
	ctx := context.Background()

	// Place scratchRoot inside an outer Git repo (mirroring ./.runtime/dev/scratch/) to ensure
	// unbound scratch sessions never accidentally inherit the host repository.
	outerRepo := initTestGitRepo(t, true)
	scratchRoot := filepath.Join(outerRepo, "scratch")
	env := openTestEnv(t, workspace.WithScratchRoot(scratchRoot))
	gs, err := workspace.NewGitService(env.mgr)
	if err != nil {
		t.Fatalf("NewGitService: %v", err)
	}

	proj, sess := createProjectAndSession(t, env.store)

	// Unbound session resolves to scratch directory and smoothly reports IsGitRepo=false.
	scratchSt, err := gs.InspectGitStatus(ctx, workspace.GitScope{SessionID: sess.ID})
	if err != nil {
		t.Fatalf("InspectGitStatus scratch: %v", err)
	}
	if scratchSt.IsGitRepo {
		t.Fatalf("scratch session unexpectedly reported IsGitRepo=true: %+v", scratchSt)
	}
	if scratchSt.RootPath != filepath.Join(scratchRoot, sess.ID) {
		t.Fatalf("scratch RootPath = %q, want %q", scratchSt.RootPath, filepath.Join(scratchRoot, sess.ID))
	}
	if scratchSt.Entries == nil || len(scratchSt.Entries) != 0 {
		t.Fatalf("scratch Entries = %#v, want empty non-nil slice", scratchSt.Entries)
	}
	if _, err := gs.GetGitDiff(ctx, workspace.GitDiffRequest{SessionID: sess.ID, Path: "a.txt"}); !errors.Is(err, workspace.ErrNotGitRepo) {
		t.Fatalf("GetGitDiff on scratch = %v, want ErrNotGitRepo", err)
	}

	// Plain non-Git bound project directory also degrades smoothly to IsGitRepo=false.
	plainDir := t.TempDir()
	writeDiskFile(t, plainDir, "note.txt", "plain\n")
	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, plainDir); err != nil {
		t.Fatalf("BindProjectDir plainDir: %v", err)
	}
	plainSt, err := gs.InspectGitStatus(ctx, workspace.GitScope{ProjectID: proj.ID})
	if err != nil {
		t.Fatalf("InspectGitStatus plainDir: %v", err)
	}
	if plainSt.IsGitRepo || plainSt.RootPath != filepath.Clean(plainDir) || plainSt.Entries == nil {
		t.Fatalf("unexpected plainDir status: %+v", plainSt)
	}
	if _, err := gs.GetGitDiff(ctx, workspace.GitDiffRequest{ProjectID: proj.ID, Path: "note.txt"}); !errors.Is(err, workspace.ErrNotGitRepo) {
		t.Fatalf("GetGitDiff on plainDir = %v, want ErrNotGitRepo", err)
	}
}

func TestInspectGitStatus_UnbornHeadAndComprehensiveEntries(t *testing.T) {
	ctx := context.Background()
	env := openTestEnv(t)
	gs, err := workspace.NewGitService(env.mgr)
	if err != nil {
		t.Fatalf("NewGitService: %v", err)
	}
	proj, sess := createProjectAndSession(t, env.store)

	// 1. Unborn HEAD (git init with no commits yet).
	unbornRepo := initTestGitRepo(t, false)
	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, unbornRepo); err != nil {
		t.Fatalf("BindProjectDir unborn: %v", err)
	}
	stUnborn, err := gs.InspectGitStatus(ctx, workspace.GitScope{ProjectID: proj.ID})
	if err != nil {
		t.Fatalf("InspectGitStatus unborn: %v", err)
	}
	if !stUnborn.IsGitRepo || stUnborn.HeadSHA != "" || stUnborn.Branch != "main" || stUnborn.Detached || !stUnborn.Clean || stUnborn.IsWorktree || stUnborn.ManagedWorktree {
		t.Fatalf("unexpected unborn status: %+v", stUnborn)
	}

	// Add a staged new file in unborn repo and verify both status and staged diff work cleanly.
	writeDiskFile(t, unbornRepo, "first.txt", "hello unborn\n")
	runTestGit(t, unbornRepo, "add", "first.txt")
	diffUnborn, err := gs.GetGitDiff(ctx, workspace.GitDiffRequest{ProjectID: proj.ID, Path: "first.txt", Staged: true})
	if err != nil {
		t.Fatalf("GetGitDiff staged in unborn repo: %v", err)
	}
	if !diffUnborn.IsNewFile || diffUnborn.OldContent != "" || diffUnborn.NewContent != "hello unborn\n" || diffUnborn.AddedLines != 1 {
		t.Fatalf("unexpected unborn staged diff: %+v", diffUnborn)
	}

	// 2. Full repository with staged, unstaged, both, renamed, deleted, untracked, spaces & Unicode names.
	repo := initTestGitRepo(t, true)
	writeDiskFile(t, repo, "staged_mod.txt", "v1\n")
	writeDiskFile(t, repo, "unstaged_mod.txt", "v1\n")
	writeDiskFile(t, repo, "both_mod.txt", "v1\n")
	writeDiskFile(t, repo, "old name.txt", "same line 1\nsame line 2\nsame line 3\n")
	writeDiskFile(t, repo, "del_staged.txt", "bye staged\n")
	writeDiskFile(t, repo, "del_unstaged.txt", "bye unstaged\n")
	runTestGit(t, repo, "add", ".")
	runTestGit(t, repo, "commit", "-m", "seed fixtures")

	// Apply diverse working tree & index changes.
	writeDiskFile(t, repo, "staged_mod.txt", "v2\n")
	runTestGit(t, repo, "add", "staged_mod.txt")

	writeDiskFile(t, repo, "unstaged_mod.txt", "v2\n")

	writeDiskFile(t, repo, "both_mod.txt", "v2 staged\n")
	runTestGit(t, repo, "add", "both_mod.txt")
	writeDiskFile(t, repo, "both_mod.txt", "v3 worktree\n")

	if err := os.MkdirAll(filepath.Join(repo, "dir with space"), 0o750); err != nil {
		t.Fatalf("MkdirAll dir with space: %v", err)
	}
	runTestGit(t, repo, "mv", "old name.txt", "dir with space/中文 重命名.txt")
	runTestGit(t, repo, "rm", "del_staged.txt")
	if err := os.Remove(filepath.Join(repo, "del_unstaged.txt")); err != nil {
		t.Fatalf("Remove del_unstaged.txt: %v", err)
	}
	writeDiskFile(t, repo, "dir with space/中文 新文件.txt", "你好世界\n第二行\n")

	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, repo); err != nil {
		t.Fatalf("BindProjectDir repo: %v", err)
	}

	st, err := gs.InspectGitStatus(ctx, workspace.GitScope{SessionID: sess.ID, ProjectID: proj.ID})
	if err != nil {
		t.Fatalf("InspectGitStatus repo: %v", err)
	}
	if !st.IsGitRepo || st.Clean || st.Branch != "main" || len(st.HeadSHA) != 40 || st.Detached || st.IsWorktree || st.ManagedWorktree {
		t.Fatalf("unexpected repo status header: %+v", st)
	}

	// Verify deterministic lexicographical sorting by Path.
	paths := make([]string, len(st.Entries))
	byPath := make(map[string]workspace.GitStatusEntry, len(st.Entries))
	for i, e := range st.Entries {
		paths[i] = e.Path
		byPath[e.Path] = e
	}
	if !slices.IsSorted(paths) {
		t.Fatalf("entries not stably sorted by path: %v", paths)
	}

	assertEntry := func(p string, want workspace.GitStatusEntry) {
		t.Helper()
		got, ok := byPath[p]
		if !ok {
			t.Fatalf("missing status entry %q (all=%+v)", p, st.Entries)
		}
		if got != want {
			t.Fatalf("entry[%q] = %+v, want %+v", p, got, want)
		}
	}

	assertEntry("staged_mod.txt", workspace.GitStatusEntry{Path: "staged_mod.txt", Code: "M ", Staged: true})
	assertEntry("unstaged_mod.txt", workspace.GitStatusEntry{Path: "unstaged_mod.txt", Code: " M", Unstaged: true})
	assertEntry("both_mod.txt", workspace.GitStatusEntry{Path: "both_mod.txt", Code: "MM", Staged: true, Unstaged: true})
	assertEntry("del_staged.txt", workspace.GitStatusEntry{Path: "del_staged.txt", Code: "D ", Staged: true})
	assertEntry("del_unstaged.txt", workspace.GitStatusEntry{Path: "del_unstaged.txt", Code: " D", Unstaged: true})
	assertEntry("dir with space/中文 重命名.txt", workspace.GitStatusEntry{
		Path:    "dir with space/中文 重命名.txt",
		OldPath: "old name.txt",
		Code:    "R ",
		Staged:  true,
	})
	assertEntry("dir with space/中文 新文件.txt", workspace.GitStatusEntry{
		Path:      "dir with space/中文 新文件.txt",
		Code:      "??",
		Untracked: true,
	})

	// Verify JSON round-trip uses expected snake_case fields.
	rawJSON, err := json.Marshal(st)
	if err != nil {
		t.Fatalf("json.Marshal(st): %v", err)
	}
	var decoded workspace.GitStatusResult
	if err := json.Unmarshal(rawJSON, &decoded); err != nil {
		t.Fatalf("json.Unmarshal(st): %v", err)
	}
	if decoded.Branch != st.Branch || decoded.HeadSHA != st.HeadSHA || len(decoded.Entries) != len(st.Entries) {
		t.Fatalf("JSON round-trip mismatch: got %+v, want %+v", decoded, st)
	}
}

func TestInspectGitStatus_DetachedHeadAheadBehindAndSubdirBinding(t *testing.T) {
	ctx := context.Background()
	env := openTestEnv(t)
	gs, err := workspace.NewGitService(env.mgr)
	if err != nil {
		t.Fatalf("NewGitService: %v", err)
	}
	proj, _ := createProjectAndSession(t, env.store)

	// Set up a purely local bare origin repository in t.TempDir() (zero network).
	bareOrigin := filepath.Join(t.TempDir(), "origin.git")
	runTestGit(t, filepath.Dir(bareOrigin), "init", "--bare", bareOrigin)
	runTestGit(t, bareOrigin, "symbolic-ref", "HEAD", "refs/heads/main")

	repo := initTestGitRepo(t, true)
	runTestGit(t, repo, "remote", "add", "origin", bareOrigin)
	runTestGit(t, repo, "push", "-u", "origin", "main")

	// Push 1 commit from a sibling local clone so main is behind by 1.
	peerDir := filepath.Join(t.TempDir(), "peer")
	runTestGit(t, filepath.Dir(peerDir), "clone", "-b", "main", bareOrigin, peerDir)
	writeDiskFile(t, peerDir, "peer.txt", "from peer\n")
	runTestGit(t, peerDir, "add", "peer.txt")
	runTestGit(t, peerDir, "commit", "-m", "peer commit")
	runTestGit(t, peerDir, "push", "origin", "main")

	// Make 2 local commits and fetch from local origin so ahead=2, behind=1.
	writeDiskFile(t, repo, "packages/app/main.go", "package app\nfunc V() int { return 1 }\n")
	runTestGit(t, repo, "add", "packages/app/main.go")
	runTestGit(t, repo, "commit", "-m", "local 1")
	writeDiskFile(t, repo, "other/sibling.txt", "sibling v1\n")
	runTestGit(t, repo, "add", "other/sibling.txt")
	runTestGit(t, repo, "commit", "-m", "local 2")
	runTestGit(t, repo, "fetch", "origin")

	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, repo); err != nil {
		t.Fatalf("BindProjectDir: %v", err)
	}
	stAB, err := gs.InspectGitStatus(ctx, workspace.GitScope{ProjectID: proj.ID})
	if err != nil {
		t.Fatalf("InspectGitStatus ahead/behind: %v", err)
	}
	if stAB.Ahead != 2 || stAB.Behind != 1 || stAB.Detached || stAB.Branch != "main" {
		t.Fatalf("ahead/behind status = %+v, want ahead=2 behind=1 branch=main", stAB)
	}

	// Subdirectory binding only lists changes inside the bound subdirectory and resolves diff relative to it.
	subDir := filepath.Join(repo, "packages", "app")
	writeDiskFile(t, repo, "other/sibling.txt", "sibling dirty\n")
	writeDiskFile(t, repo, "packages/app/main.go", "package app\nfunc V() int { return 2 }\n")
	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, subDir); err != nil {
		t.Fatalf("BindProjectDir subDir: %v", err)
	}
	stSub, err := gs.InspectGitStatus(ctx, workspace.GitScope{ProjectID: proj.ID})
	if err != nil {
		t.Fatalf("InspectGitStatus subDir: %v", err)
	}
	if !stSub.IsGitRepo || len(stSub.Entries) != 1 || stSub.Entries[0].Path != "main.go" {
		t.Fatalf("subDir status entries = %+v, want single relative entry main.go", stSub.Entries)
	}
	diffSub, err := gs.GetGitDiff(ctx, workspace.GitDiffRequest{ProjectID: proj.ID, Path: "main.go"})
	if err != nil {
		t.Fatalf("GetGitDiff subDir: %v", err)
	}
	if !strings.Contains(diffSub.OldContent, "return 1") || !strings.Contains(diffSub.NewContent, "return 2") || diffSub.AddedLines != 1 || diffSub.RemovedLines != 1 {
		t.Fatalf("unexpected subDir diff: %+v", diffSub)
	}
	if !strings.Contains(diffSub.Patch, "--- a/main.go") || !strings.Contains(diffSub.Patch, "+++ b/main.go") || strings.Contains(diffSub.Patch, "packages/app/main.go") {
		t.Fatalf("subDir patch header must be workspace-relative, got:\n%s", diffSub.Patch)
	}

	// Re-bind repo root and detach HEAD.
	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, repo); err != nil {
		t.Fatalf("BindProjectDir repo: %v", err)
	}
	runTestGit(t, repo, "checkout", "--detach", "HEAD")
	stDetached, err := gs.InspectGitStatus(ctx, workspace.GitScope{ProjectID: proj.ID})
	if err != nil {
		t.Fatalf("InspectGitStatus detached: %v", err)
	}
	if !stDetached.Detached || stDetached.Branch != "" || len(stDetached.HeadSHA) != 40 {
		t.Fatalf("detached status = %+v, want Detached=true Branch=\"\" 40-char HeadSHA", stDetached)
	}
}

func TestGetGitDiff_AllStatesSpecialNamesAndInjectionDefense(t *testing.T) {
	ctx := context.Background()
	env := openTestEnv(t)
	gs, err := workspace.NewGitService(env.mgr)
	if err != nil {
		t.Fatalf("NewGitService: %v", err)
	}
	proj, _ := createProjectAndSession(t, env.store)
	repo := initTestGitRepo(t, true)

	writeDiskFile(t, repo, "both.txt", "line1\nline2\n")
	writeDiskFile(t, repo, "rename_src.txt", "alpha\nbeta\ngamma\ndelta\n")
	writeDiskFile(t, repo, "del_staged.txt", "gone staged 1\ngone staged 2\n")
	writeDiskFile(t, repo, "del_unstaged.txt", "gone unstaged\n")
	writeDiskFile(t, repo, "--dash-file.txt", "before\n")
	writeDiskFile(t, repo, "clean.txt", "unchanged\n")
	runTestGit(t, repo, "add", ".")
	runTestGit(t, repo, "commit", "-m", "seed")

	// Staged + Unstaged on same file (MM).
	writeDiskFile(t, repo, "both.txt", "line1\nline2 staged\nline3 staged\n")
	runTestGit(t, repo, "add", "both.txt")
	writeDiskFile(t, repo, "both.txt", "line1\nline2 staged\nline3 worktree\n")

	// Staged rename + edit.
	if err := os.MkdirAll(filepath.Join(repo, "dir with space"), 0o750); err != nil {
		t.Fatalf("MkdirAll dir with space: %v", err)
	}
	runTestGit(t, repo, "mv", "rename_src.txt", "dir with space/中文 目标.txt")
	writeDiskFile(t, repo, "dir with space/中文 目标.txt", "alpha\nbeta\ngamma\ndelta\nepsilon\n")
	runTestGit(t, repo, "add", "dir with space/中文 目标.txt")

	// Staged delete and unstaged delete.
	runTestGit(t, repo, "rm", "del_staged.txt")
	if err := os.Remove(filepath.Join(repo, "del_unstaged.txt")); err != nil {
		t.Fatalf("Remove del_unstaged.txt: %v", err)
	}

	// Untracked file with spaces & Unicode.
	writeDiskFile(t, repo, "dir with space/新建 说明.md", "# 标题\n内容行\n")

	// Leading-dash filename edited to verify "--" argument separation prevents flag injection.
	writeDiskFile(t, repo, "--dash-file.txt", "after\n")

	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, repo); err != nil {
		t.Fatalf("BindProjectDir: %v", err)
	}

	// 1. MM staged diff (HEAD -> index).
	dStaged, err := gs.GetGitDiff(ctx, workspace.GitDiffRequest{ProjectID: proj.ID, Path: "both.txt", Staged: true})
	if err != nil {
		t.Fatalf("GetGitDiff both staged: %v", err)
	}
	if dStaged.OldContent != "line1\nline2\n" || dStaged.NewContent != "line1\nline2 staged\nline3 staged\n" ||
		dStaged.AddedLines != 2 || dStaged.RemovedLines != 1 || dStaged.IsNewFile || dStaged.IsDeleted || dStaged.IsBinary || dStaged.Truncated ||
		!strings.Contains(dStaged.Patch, "@@") {
		t.Fatalf("unexpected staged diff: %+v", dStaged)
	}

	// 2. MM unstaged diff (index -> worktree).
	dUnstaged, err := gs.GetGitDiff(ctx, workspace.GitDiffRequest{ProjectID: proj.ID, Path: "both.txt", Staged: false})
	if err != nil {
		t.Fatalf("GetGitDiff both unstaged: %v", err)
	}
	if dUnstaged.OldContent != "line1\nline2 staged\nline3 staged\n" || dUnstaged.NewContent != "line1\nline2 staged\nline3 worktree\n" ||
		dUnstaged.AddedLines != 1 || dUnstaged.RemovedLines != 1 {
		t.Fatalf("unexpected unstaged diff: %+v", dUnstaged)
	}

	// 3. Staged rename with content change and Unicode+space target name.
	dRen, err := gs.GetGitDiff(ctx, workspace.GitDiffRequest{
		ProjectID: proj.ID,
		Path:      "dir with space/中文 目标.txt",
		Staged:    true,
	})
	if err != nil {
		t.Fatalf("GetGitDiff renamed: %v", err)
	}
	if dRen.OldPath != "rename_src.txt" || dRen.Path != "dir with space/中文 目标.txt" ||
		dRen.OldContent != "alpha\nbeta\ngamma\ndelta\n" || dRen.NewContent != "alpha\nbeta\ngamma\ndelta\nepsilon\n" ||
		dRen.AddedLines != 1 || dRen.RemovedLines != 0 || dRen.IsNewFile || dRen.IsDeleted ||
		!strings.Contains(dRen.Patch, "rename from rename_src.txt") {
		t.Fatalf("unexpected rename diff: %+v", dRen)
	}

	// 4. Staged delete.
	dDelS, err := gs.GetGitDiff(ctx, workspace.GitDiffRequest{ProjectID: proj.ID, Path: "del_staged.txt", Staged: true})
	if err != nil {
		t.Fatalf("GetGitDiff staged delete: %v", err)
	}
	if !dDelS.IsDeleted || dDelS.IsNewFile || dDelS.OldContent != "gone staged 1\ngone staged 2\n" || dDelS.NewContent != "" || dDelS.RemovedLines != 2 || dDelS.AddedLines != 0 {
		t.Fatalf("unexpected staged delete diff: %+v", dDelS)
	}
	// Staged delete queried with Staged=false returns empty diff without error.
	dDelSUnstaged, err := gs.GetGitDiff(ctx, workspace.GitDiffRequest{ProjectID: proj.ID, Path: "del_staged.txt", Staged: false})
	if err != nil || dDelSUnstaged.Patch != "" {
		t.Fatalf("GetGitDiff staged delete unstaged = (%+v, %v), want empty patch", dDelSUnstaged, err)
	}

	// 5. Unstaged delete.
	dDelU, err := gs.GetGitDiff(ctx, workspace.GitDiffRequest{ProjectID: proj.ID, Path: "del_unstaged.txt", Staged: false})
	if err != nil {
		t.Fatalf("GetGitDiff unstaged delete: %v", err)
	}
	if !dDelU.IsDeleted || dDelU.OldContent != "gone unstaged\n" || dDelU.NewContent != "" || dDelU.RemovedLines != 1 || dDelU.AddedLines != 0 {
		t.Fatalf("unexpected unstaged delete diff: %+v", dDelU)
	}

	// 6. Untracked new file with spaces & Unicode.
	dUntracked, err := gs.GetGitDiff(ctx, workspace.GitDiffRequest{ProjectID: proj.ID, Path: "dir with space/新建 说明.md", Staged: false})
	if err != nil {
		t.Fatalf("GetGitDiff untracked: %v", err)
	}
	if !dUntracked.IsNewFile || dUntracked.IsDeleted || dUntracked.OldContent != "" || dUntracked.NewContent != "# 标题\n内容行\n" ||
		dUntracked.AddedLines != 2 || dUntracked.RemovedLines != 0 || !strings.Contains(dUntracked.Patch, "--- /dev/null") {
		t.Fatalf("unexpected untracked diff: %+v", dUntracked)
	}
	// Untracked file queried with Staged=true returns empty diff.
	dUntrackedStaged, err := gs.GetGitDiff(ctx, workspace.GitDiffRequest{ProjectID: proj.ID, Path: "dir with space/新建 说明.md", Staged: true})
	if err != nil || dUntrackedStaged.Patch != "" {
		t.Fatalf("GetGitDiff untracked staged = (%+v, %v), want empty patch", dUntrackedStaged, err)
	}

	// 7. Leading-dash filename works safely without flag injection.
	dDash, err := gs.GetGitDiff(ctx, workspace.GitDiffRequest{ProjectID: proj.ID, Path: "--dash-file.txt"})
	if err != nil {
		t.Fatalf("GetGitDiff leading-dash file: %v", err)
	}
	if dDash.OldContent != "before\n" || dDash.NewContent != "after\n" || dDash.AddedLines != 1 || dDash.RemovedLines != 1 {
		t.Fatalf("unexpected leading-dash diff: %+v", dDash)
	}

	// 8. Clean unchanged file returns empty patch and matching old/new contents.
	dClean, err := gs.GetGitDiff(ctx, workspace.GitDiffRequest{ProjectID: proj.ID, Path: "clean.txt"})
	if err != nil {
		t.Fatalf("GetGitDiff clean file: %v", err)
	}
	if dClean.Patch != "" || dClean.OldContent != "unchanged\n" || dClean.NewContent != "unchanged\n" || dClean.AddedLines != 0 || dClean.RemovedLines != 0 {
		t.Fatalf("unexpected clean diff: %+v", dClean)
	}

	// 9. Missing file returns ErrFileNotFound.
	if _, err := gs.GetGitDiff(ctx, workspace.GitDiffRequest{ProjectID: proj.ID, Path: "does-not-exist.txt"}); !errors.Is(err, workspace.ErrFileNotFound) {
		t.Fatalf("GetGitDiff missing file = %v, want ErrFileNotFound", err)
	}

	// 10. Path escape and invalid path defense.
	for _, tc := range []struct {
		raw  string
		want error
	}{
		{raw: "../escape.txt", want: workspace.ErrPathEscape},
		{raw: "a/../../escape.txt", want: workspace.ErrPathEscape},
		{raw: "/etc/passwd", want: workspace.ErrPathEscape},
		{raw: "", want: workspace.ErrInvalidInput},
		{raw: "bad\x00path", want: workspace.ErrInvalidInput},
		{raw: ".", want: workspace.ErrIsDirectory},
	} {
		if _, err := gs.GetGitDiff(ctx, workspace.GitDiffRequest{ProjectID: proj.ID, Path: tc.raw}); !errors.Is(err, tc.want) {
			t.Fatalf("GetGitDiff(path=%q) = %v, want %v", tc.raw, err, tc.want)
		}
	}

	// 11. Escaping symlink inside working tree must never read outside file content.
	if runtime.GOOS != "windows" {
		outsideSecret := writeDiskFile(t, t.TempDir(), "secret.txt", "TOP_SECRET_OUTSIDE_DATA\n")
		linkPath := filepath.Join(repo, "escape_link.txt")
		if err := os.Symlink(outsideSecret, linkPath); err != nil {
			t.Fatalf("Symlink: %v", err)
		}
		dLink, err := gs.GetGitDiff(ctx, workspace.GitDiffRequest{ProjectID: proj.ID, Path: "escape_link.txt"})
		if err != nil {
			t.Fatalf("GetGitDiff symlink: %v", err)
		}
		if strings.Contains(dLink.NewContent, "TOP_SECRET_OUTSIDE_DATA") || strings.Contains(dLink.Patch, "TOP_SECRET_OUTSIDE_DATA") {
			t.Fatalf("GetGitDiff leaked external symlink target content: %+v", dLink)
		}
		if dLink.NewContent != outsideSecret {
			t.Fatalf("symlink NewContent = %q, want link target path %q", dLink.NewContent, outsideSecret)
		}
	}
}

func TestGetGitDiff_BinarySniffAndMaxBytesTruncation(t *testing.T) {
	ctx := context.Background()
	env := openTestEnv(t)

	const maxBytes int64 = 200
	gs, err := workspace.NewGitService(env.mgr, workspace.WithMaxGitDiffBytes(maxBytes))
	if err != nil {
		t.Fatalf("NewGitService: %v", err)
	}
	proj, _ := createProjectAndSession(t, env.store)
	repo := initTestGitRepo(t, true)

	// Seed tracked binary file and tracked large UTF-8 text file.
	binPath := filepath.Join(repo, "asset.bin")
	if err := os.WriteFile(binPath, []byte{0x89, 'P', 'N', 'G', 0x00, 0x01, 0x02}, 0o600); err != nil {
		t.Fatalf("WriteFile asset.bin: %v", err)
	}
	largeOld := strings.Repeat("旧中文数据行-old-line\n", 40)
	writeDiskFile(t, repo, "large.txt", largeOld)
	runTestGit(t, repo, "add", ".")
	runTestGit(t, repo, "commit", "-m", "seed binary and large")

	// Modify tracked binary (unstaged) and add untracked binary.
	if err := os.WriteFile(binPath, []byte{0x89, 'P', 'N', 'G', 0x00, 0x09, 0x0a, 0x0b}, 0o600); err != nil {
		t.Fatalf("WriteFile asset.bin v2: %v", err)
	}
	untrackedBin := filepath.Join(repo, "new.bin")
	if err := os.WriteFile(untrackedBin, bytes.Repeat([]byte("text"), 60), 0o600); err != nil {
		t.Fatalf("WriteFile new.bin: %v", err)
	}
	// Place NUL byte after maxBytes (at byte 300) to verify binary sniffing still uses full 8 KiB window.
	binPayload := append(bytes.Repeat([]byte("A"), 300), 0x00, 0x01, 0x02)
	if err := os.WriteFile(untrackedBin, binPayload, 0o600); err != nil {
		t.Fatalf("WriteFile new.bin with late NUL: %v", err)
	}

	// Modify large UTF-8 file (both staged and untracked) so truncation cuts near multi-byte runes.
	largeNew := strings.Repeat("新中文内容行-new-line\n", 50)
	writeDiskFile(t, repo, "large.txt", largeNew)
	writeDiskFile(t, repo, "large_untracked.txt", largeNew)

	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, repo); err != nil {
		t.Fatalf("BindProjectDir: %v", err)
	}

	// 1. Tracked modified binary.
	dBin, err := gs.GetGitDiff(ctx, workspace.GitDiffRequest{ProjectID: proj.ID, Path: "asset.bin"})
	if err != nil {
		t.Fatalf("GetGitDiff tracked binary: %v", err)
	}
	if !dBin.IsBinary || dBin.OldContent != "" || dBin.NewContent != "" || dBin.Patch != "" || dBin.AddedLines != 0 || dBin.RemovedLines != 0 {
		t.Fatalf("unexpected tracked binary diff: %+v", dBin)
	}

	// 2. Untracked binary with NUL byte beyond maxBytes (still detected via 8 KiB sniff window).
	dNewBin, err := gs.GetGitDiff(ctx, workspace.GitDiffRequest{ProjectID: proj.ID, Path: "new.bin"})
	if err != nil {
		t.Fatalf("GetGitDiff untracked binary: %v", err)
	}
	if !dNewBin.IsBinary || !dNewBin.IsNewFile || dNewBin.NewContent != "" || dNewBin.Patch != "" {
		t.Fatalf("unexpected untracked binary diff: %+v", dNewBin)
	}

	// 3. Large modified UTF-8 tracked file must truncate cleanly without misclassifying as binary.
	dLarge, err := gs.GetGitDiff(ctx, workspace.GitDiffRequest{ProjectID: proj.ID, Path: "large.txt"})
	if err != nil {
		t.Fatalf("GetGitDiff large tracked: %v", err)
	}
	if !dLarge.Truncated || dLarge.IsBinary {
		t.Fatalf("large tracked diff = (Truncated=%v, IsBinary=%v), want (true, false)", dLarge.Truncated, dLarge.IsBinary)
	}
	if int64(len(dLarge.Patch)) > maxBytes || int64(len(dLarge.OldContent)) > maxBytes || int64(len(dLarge.NewContent)) > maxBytes {
		t.Fatalf("large tracked diff exceeded maxBytes (%d): patch=%d old=%d new=%d",
			maxBytes, len(dLarge.Patch), len(dLarge.OldContent), len(dLarge.NewContent))
	}
	if !utf8.ValidString(dLarge.Patch) || !utf8.ValidString(dLarge.OldContent) || !utf8.ValidString(dLarge.NewContent) {
		t.Fatal("truncated large tracked diff produced invalid UTF-8")
	}
	if dLarge.AddedLines != 50 || dLarge.RemovedLines != 40 {
		t.Fatalf("truncated large diff counts = (+%d/-%d), want (+50/-40)", dLarge.AddedLines, dLarge.RemovedLines)
	}

	// 4. Large untracked UTF-8 file must truncate cleanly and stay valid UTF-8.
	dLargeUntracked, err := gs.GetGitDiff(ctx, workspace.GitDiffRequest{ProjectID: proj.ID, Path: "large_untracked.txt"})
	if err != nil {
		t.Fatalf("GetGitDiff large untracked: %v", err)
	}
	if !dLargeUntracked.Truncated || dLargeUntracked.IsBinary || !dLargeUntracked.IsNewFile {
		t.Fatalf("large untracked diff flags unexpected: %+v", dLargeUntracked)
	}
	if int64(len(dLargeUntracked.Patch)) > maxBytes || int64(len(dLargeUntracked.NewContent)) > maxBytes {
		t.Fatalf("large untracked diff exceeded maxBytes (%d): patch=%d new=%d",
			maxBytes, len(dLargeUntracked.Patch), len(dLargeUntracked.NewContent))
	}
	if !utf8.ValidString(dLargeUntracked.Patch) || !utf8.ValidString(dLargeUntracked.NewContent) {
		t.Fatal("truncated large untracked diff produced invalid UTF-8")
	}
}

func TestGitService_GitExecutableUnavailableReturnsSentinel(t *testing.T) {
	ctx := context.Background()
	env := openTestEnv(t)
	gs, err := workspace.NewGitService(env.mgr, workspace.WithWorktreesRoot(filepath.Join(t.TempDir(), "worktrees")))
	if err != nil {
		t.Fatalf("NewGitService: %v", err)
	}
	proj, sess := createProjectAndSession(t, env.store)
	repo := initTestGitRepo(t, true)
	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, repo); err != nil {
		t.Fatalf("BindProjectDir: %v", err)
	}

	// Point PATH to an empty temporary directory so "git" cannot be found.
	t.Setenv("PATH", t.TempDir())

	if _, err := gs.InspectGitStatus(ctx, workspace.GitScope{ProjectID: proj.ID}); !errors.Is(err, workspace.ErrGitUnavailable) {
		t.Fatalf("InspectGitStatus without git = %v, want ErrGitUnavailable", err)
	}
	if _, err := gs.GetGitDiff(ctx, workspace.GitDiffRequest{ProjectID: proj.ID, Path: "README.md"}); !errors.Is(err, workspace.ErrGitUnavailable) {
		t.Fatalf("GetGitDiff without git = %v, want ErrGitUnavailable", err)
	}
	if _, err := gs.CreateSessionWorktree(ctx, workspace.CreateWorktreeRequest{SessionID: sess.ID}); !errors.Is(err, workspace.ErrGitUnavailable) {
		t.Fatalf("CreateSessionWorktree without git = %v, want ErrGitUnavailable", err)
	}
}

func TestInspectGitStatusAndDiff_MergeConflictEntry(t *testing.T) {
	ctx := context.Background()
	env := openTestEnv(t)
	gs, err := workspace.NewGitService(env.mgr)
	if err != nil {
		t.Fatalf("NewGitService: %v", err)
	}
	proj, _ := createProjectAndSession(t, env.store)
	repo := initTestGitRepo(t, true)

	// Create diverging branches producing both UU (README.md) and AA (both_added.txt) conflicts.
	runTestGit(t, repo, "checkout", "-b", "side")
	writeDiskFile(t, repo, "README.md", "# Side Version\nline 2\n")
	writeDiskFile(t, repo, "both_added.txt", "side_aa\n")
	runTestGit(t, repo, "add", "README.md", "both_added.txt")
	runTestGit(t, repo, "commit", "-m", "side edit")

	runTestGit(t, repo, "checkout", "main")
	writeDiskFile(t, repo, "README.md", "# Main Version\nline 2\n")
	writeDiskFile(t, repo, "both_added.txt", "main_aa\n")
	runTestGit(t, repo, "add", "README.md", "both_added.txt")
	runTestGit(t, repo, "commit", "-m", "main edit")

	// Intentionally allow merge to exit non-zero due to conflict.
	mergeCmd := exec.Command("git", "-c", "commit.gpgsign=false", "merge", "side")
	mergeCmd.Dir = repo
	mergeCmd.Env = append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=Test Author",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test Committer",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	if err := mergeCmd.Run(); err == nil {
		t.Fatal("expected git merge conflict, but merge succeeded cleanly")
	}

	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, repo); err != nil {
		t.Fatalf("BindProjectDir: %v", err)
	}
	st, err := gs.InspectGitStatus(ctx, workspace.GitScope{ProjectID: proj.ID})
	if err != nil {
		t.Fatalf("InspectGitStatus conflict: %v", err)
	}
	byPath := make(map[string]workspace.GitStatusEntry, len(st.Entries))
	for _, e := range st.Entries {
		byPath[e.Path] = e
	}
	if st.Clean || len(st.Entries) != 2 ||
		byPath["README.md"].Code != "UU" || byPath["README.md"].Staged || !byPath["README.md"].Unstaged ||
		byPath["both_added.txt"].Code != "AA" || byPath["both_added.txt"].Staged || !byPath["both_added.txt"].Unstaged {
		t.Fatalf("unexpected merge conflict status: %+v", st)
	}

	// UU conflict: Staged=true must return empty diff (never IsDeleted=true or "* Unmerged path").
	uuStaged, err := gs.GetGitDiff(ctx, workspace.GitDiffRequest{ProjectID: proj.ID, Path: "README.md", Staged: true})
	if err != nil {
		t.Fatalf("GetGitDiff UU staged: %v", err)
	}
	if uuStaged.IsDeleted || uuStaged.IsNewFile || uuStaged.Patch != "" || uuStaged.AddedLines != 0 || uuStaged.RemovedLines != 0 {
		t.Fatalf("unexpected UU staged diff: %+v", uuStaged)
	}

	// UU conflict: Staged=false must produce a standard 2-way unified diff with accurate line counts.
	uuDiff, err := gs.GetGitDiff(ctx, workspace.GitDiffRequest{ProjectID: proj.ID, Path: "README.md", Staged: false})
	if err != nil {
		t.Fatalf("GetGitDiff UU unstaged: %v", err)
	}
	if uuDiff.IsDeleted || uuDiff.IsNewFile ||
		!strings.Contains(uuDiff.NewContent, "<<<<<<<") ||
		uuDiff.OldContent != "# Test Repo\nline 2\n" ||
		!strings.Contains(uuDiff.Patch, "@@ -") ||
		strings.Contains(uuDiff.Patch, "@@@") ||
		uuDiff.AddedLines != 5 || uuDiff.RemovedLines != 1 {
		t.Fatalf("unexpected UU unstaged diff: %+v", uuDiff)
	}

	// AA conflict (no stage 1 common ancestor): Staged=true must return empty diff (never ErrFileNotFound).
	aaStaged, err := gs.GetGitDiff(ctx, workspace.GitDiffRequest{ProjectID: proj.ID, Path: "both_added.txt", Staged: true})
	if err != nil {
		t.Fatalf("GetGitDiff AA staged: %v", err)
	}
	if aaStaged.IsDeleted || aaStaged.IsNewFile || aaStaged.Patch != "" || aaStaged.AddedLines != 0 || aaStaged.RemovedLines != 0 {
		t.Fatalf("unexpected AA staged diff: %+v", aaStaged)
	}

	// AA conflict: Staged=false falls back to HEAD as OldContent and renders standard 2-way unified diff.
	aaDiff, err := gs.GetGitDiff(ctx, workspace.GitDiffRequest{ProjectID: proj.ID, Path: "both_added.txt", Staged: false})
	if err != nil {
		t.Fatalf("GetGitDiff AA unstaged: %v", err)
	}
	if aaDiff.IsDeleted || aaDiff.IsNewFile ||
		aaDiff.OldContent != "main_aa\n" ||
		!strings.Contains(aaDiff.NewContent, "<<<<<<<") ||
		!strings.Contains(aaDiff.Patch, "@@ -") ||
		strings.Contains(aaDiff.Patch, "@@@") ||
		aaDiff.AddedLines != 4 || aaDiff.RemovedLines != 0 {
		t.Fatalf("unexpected AA unstaged diff: %+v", aaDiff)
	}
}

func TestGetGitDiff_RejectsDirectoriesAndAllowsGitlink(t *testing.T) {
	ctx := context.Background()
	env := openTestEnv(t)
	gs, err := workspace.NewGitService(env.mgr)
	if err != nil {
		t.Fatalf("NewGitService: %v", err)
	}
	proj, _ := createProjectAndSession(t, env.store)
	repo := initTestGitRepo(t, true)

	writeDiskFile(t, repo, "packages/app/main.go", "package app\nfunc V() int { return 1 }\n")
	runTestGit(t, repo, "add", "packages/app/main.go")
	runTestGit(t, repo, "commit", "-m", "add packages/app")
	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, repo); err != nil {
		t.Fatalf("BindProjectDir: %v", err)
	}

	// 1. Clean committed subdirectory and root "." must return ErrIsDirectory for both staged and unstaged.
	for _, dirPath := range []string{".", "packages", "packages/app"} {
		for _, staged := range []bool{false, true} {
			if diff, err := gs.GetGitDiff(ctx, workspace.GitDiffRequest{ProjectID: proj.ID, Path: dirPath, Staged: staged}); !errors.Is(err, workspace.ErrIsDirectory) {
				t.Fatalf("GetGitDiff(clean dir=%q, staged=%v) = (%+v, %v), want ErrIsDirectory", dirPath, staged, diff, err)
			}
		}
	}

	// 2. Dirty committed subdirectory (both staged and unstaged edits inside) + untracked subdirectory must also fail with ErrIsDirectory.
	writeDiskFile(t, repo, "packages/app/main.go", "package app\nfunc V() int { return 2 }\n")
	runTestGit(t, repo, "add", "packages/app/main.go")
	writeDiskFile(t, repo, "packages/app/main.go", "package app\nfunc V() int { return 3 }\n")
	writeDiskFile(t, repo, "untracked_dir/child.txt", "untracked\n")

	for _, dirPath := range []string{"packages", "packages/app", "untracked_dir"} {
		for _, staged := range []bool{false, true} {
			if diff, err := gs.GetGitDiff(ctx, workspace.GitDiffRequest{ProjectID: proj.ID, Path: dirPath, Staged: staged}); !errors.Is(err, workspace.ErrIsDirectory) {
				t.Fatalf("GetGitDiff(dirty dir=%q, staged=%v) = (%+v, %v), want ErrIsDirectory", dirPath, staged, diff, err)
			}
		}
	}

	// 3. A real submodule gitlink (mode 160000) directory on disk must not be misclassified as ErrIsDirectory.
	if err := os.MkdirAll(filepath.Join(repo, "vendor/submod"), 0o750); err != nil {
		t.Fatalf("MkdirAll submod: %v", err)
	}
	runTestGit(t, repo, "update-index", "--add", "--cacheinfo", "160000,1111111111111111111111111111111111111111,vendor/submod")
	runTestGit(t, repo, "commit", "-m", "add gitlink")
	runTestGit(t, repo, "update-index", "--cacheinfo", "160000,2222222222222222222222222222222222222222,vendor/submod")

	glDiff, err := gs.GetGitDiff(ctx, workspace.GitDiffRequest{ProjectID: proj.ID, Path: "vendor/submod", Staged: true})
	if err != nil {
		t.Fatalf("GetGitDiff(gitlink staged) = %v, want nil", err)
	}
	if glDiff.IsNewFile || glDiff.IsDeleted || !strings.Contains(glDiff.Patch, "Subproject commit 2222222222222222222222222222222222222222") {
		t.Fatalf("unexpected gitlink staged diff: %+v", glDiff)
	}
}

func TestInspectGitStatusAndDiff_LargeUntrackedDirFallbackAndIsolation(t *testing.T) {
	ctx := context.Background()
	env := openTestEnv(t)
	gs, err := workspace.NewGitService(env.mgr)
	if err != nil {
		t.Fatalf("NewGitService: %v", err)
	}
	proj, _ := createProjectAndSession(t, env.store)
	repo := initTestGitRepo(t, true)

	// Build an untracked directory whose --untracked-files=all status output exceeds 4 MiB
	// (~6000 files x ~740-byte relative paths > 4.4 MiB) while staying safely below macOS PATH_MAX (1024).
	segA := strings.Repeat("a", 160)
	segB := strings.Repeat("b", 160)
	segC := strings.Repeat("c", 160)
	deepDir := filepath.Join(repo, "untracked_bulk", segA, segB, segC)
	if err := os.MkdirAll(deepDir, 0o750); err != nil {
		t.Fatalf("MkdirAll deepDir: %v", err)
	}
	filePad := strings.Repeat("f", 200)
	for i := 0; i < 6200; i++ {
		name := fmt.Sprintf("%s_%05d.txt", filePad, i)
		f, openErr := os.OpenFile(filepath.Join(deepDir, name), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if openErr != nil {
			t.Fatalf("create bulk file %d: %v", i, openErr)
		}
		if closeErr := f.Close(); closeErr != nil {
			t.Fatalf("close bulk file %d: %v", i, closeErr)
		}
	}

	// Add a tracked modification and a lexicographically later untracked UTF-8 file.
	writeDiskFile(t, repo, "README.md", "# Updated Repo\nline 2\n")
	writeDiskFile(t, repo, "靠后_新文件.txt", "第一行\n第二行\n")

	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, repo); err != nil {
		t.Fatalf("BindProjectDir: %v", err)
	}

	// 1. Single-file GetGitDiff isolates to the target path without hitting the 4 MiB full-repo cap.
	laterDiff, err := gs.GetGitDiff(ctx, workspace.GitDiffRequest{ProjectID: proj.ID, Path: "靠后_新文件.txt", Staged: false})
	if err != nil {
		t.Fatalf("GetGitDiff(靠后_新文件.txt, unstaged): %v", err)
	}
	if !laterDiff.IsNewFile || laterDiff.IsDeleted || laterDiff.AddedLines != 2 || laterDiff.RemovedLines != 0 ||
		laterDiff.NewContent != "第一行\n第二行\n" || !strings.Contains(laterDiff.Patch, "--- /dev/null") {
		t.Fatalf("unexpected unstaged diff for later untracked file: %+v", laterDiff)
	}

	// Staged diff for an untracked file under --untracked-files=no still returns empty diff cleanly.
	laterStaged, err := gs.GetGitDiff(ctx, workspace.GitDiffRequest{ProjectID: proj.ID, Path: "靠后_新文件.txt", Staged: true})
	if err != nil {
		t.Fatalf("GetGitDiff(靠后_新文件.txt, staged): %v", err)
	}
	if laterStaged.IsNewFile || laterStaged.IsDeleted || laterStaged.Patch != "" {
		t.Fatalf("unexpected staged diff for untracked file: %+v", laterStaged)
	}

	// Requesting the huge untracked directory itself fails immediately with ErrIsDirectory.
	if _, err := gs.GetGitDiff(ctx, workspace.GitDiffRequest{ProjectID: proj.ID, Path: "untracked_bulk", Staged: false}); !errors.Is(err, workspace.ErrIsDirectory) {
		t.Fatalf("GetGitDiff(untracked_bulk) = %v, want ErrIsDirectory", err)
	}

	// 2. InspectGitStatus detects the 4 MiB truncation and falls back to --untracked-files=normal
	// so every returned entry is valid UTF-8, real on disk, and untracked_bulk/ is cleanly collapsed.
	st, err := gs.InspectGitStatus(ctx, workspace.GitScope{ProjectID: proj.ID})
	if err != nil {
		t.Fatalf("InspectGitStatus fallback: %v", err)
	}
	if st.Clean {
		t.Fatalf("expected dirty status with bulk untracked dir, got clean: %+v", st)
	}
	foundBulkDir, foundReadme, foundLater := false, false, false
	for _, e := range st.Entries {
		if !utf8.ValidString(e.Path) {
			t.Fatalf("invalid UTF-8 status entry path: %q", e.Path)
		}
		diskPath := filepath.Join(repo, filepath.FromSlash(strings.TrimSuffix(e.Path, "/")))
		if _, statErr := os.Lstat(diskPath); statErr != nil {
			t.Fatalf("status entry %q does not exist on disk: %v", e.Path, statErr)
		}
		switch e.Path {
		case "untracked_bulk/":
			foundBulkDir = true
		case "README.md":
			foundReadme = true
		case "靠后_新文件.txt":
			foundLater = true
		}
	}
	if !foundBulkDir || !foundReadme || !foundLater {
		t.Fatalf("fallback status missing expected entries (bulk=%v readme=%v later=%v): %+v", foundBulkDir, foundReadme, foundLater, st.Entries)
	}
}
