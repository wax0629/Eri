package server_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wax0629/eri/internal/server"
	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/store"
	"github.com/wax0629/eri/pkg/modules/workspace"
)

type gitTestEnv struct {
	home    string
	store   *store.Store
	mgr     *workspace.Manager
	git     *workspace.GitService
	rt      *core.Runtime
	srv     *server.Server
	handler http.Handler
}

func newGitTestEnv(t *testing.T) *gitTestEnv {
	t.Helper()
	home := t.TempDir()
	st, err := store.Open(filepath.Join(home, "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	mgr, err := workspace.NewManager(st, workspace.WithScratchRoot(filepath.Join(home, "scratch")))
	if err != nil {
		_ = st.Close()
		t.Fatalf("workspace.NewManager: %v", err)
	}
	gs, err := workspace.NewGitService(mgr, workspace.WithWorktreesRoot(filepath.Join(home, "worktrees")))
	if err != nil {
		_ = st.Close()
		t.Fatalf("workspace.NewGitService: %v", err)
	}
	rt, err := core.New(
		core.WithHome(home),
		core.WithStore(st),
		workspace.ModuleOption(mgr),
	)
	if err != nil {
		_ = st.Close()
		t.Fatalf("core.New: %v", err)
	}
	srv, err := server.New(rt, server.WithWorkspace(mgr), server.WithGit(gs))
	if err != nil {
		_ = rt.Close()
		_ = st.Close()
		t.Fatalf("server.New: %v", err)
	}
	t.Cleanup(func() {
		srv.Close()
		if err := rt.Close(); err != nil {
			t.Errorf("rt.Close: %v", err)
		}
		if err := st.Close(); err != nil {
			t.Errorf("st.Close: %v", err)
		}
	})
	return &gitTestEnv{
		home:    home,
		store:   st,
		mgr:     mgr,
		git:     gs,
		rt:      rt,
		srv:     srv,
		handler: srv.Handler(),
	}
}

func runServerTestGit(t *testing.T, dir string, args ...string) string {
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

func initServerTestGitRepo(t *testing.T) string {
	t.Helper()
	repoDir := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(repoDir, 0o750); err != nil {
		t.Fatalf("MkdirAll(%s): %v", repoDir, err)
	}
	runServerTestGit(t, repoDir, "init")
	runServerTestGit(t, repoDir, "symbolic-ref", "HEAD", "refs/heads/main")
	writeWorkspaceFile(t, repoDir, "main.go", "package main\n\nfunc greet() string { return \"old\" }\n")
	runServerTestGit(t, repoDir, "add", "main.go")
	runServerTestGit(t, repoDir, "commit", "-m", "initial commit")
	return repoDir
}

type gitStatusDTO struct {
	ProjectID       string `json:"project_id"`
	SessionID       string `json:"session_id"`
	IsGitRepo       bool   `json:"is_git_repo"`
	RootPath        string `json:"root_path"`
	RepoRoot        string `json:"repo_root"`
	Branch          string `json:"branch"`
	HeadSHA         string `json:"head_sha"`
	Detached        bool   `json:"detached"`
	IsWorktree      bool   `json:"is_worktree"`
	ManagedWorktree bool   `json:"managed_worktree"`
	Ahead           int    `json:"ahead"`
	Behind          int    `json:"behind"`
	Clean           bool   `json:"clean"`
	Entries         []struct {
		Path      string `json:"path"`
		OldPath   string `json:"old_path"`
		Code      string `json:"code"`
		Staged    bool   `json:"staged"`
		Unstaged  bool   `json:"unstaged"`
		Untracked bool   `json:"untracked"`
	} `json:"entries"`
}

type gitDiffDTO struct {
	ProjectID    string `json:"project_id"`
	SessionID    string `json:"session_id"`
	Path         string `json:"path"`
	OldPath      string `json:"old_path"`
	Staged       bool   `json:"staged"`
	Patch        string `json:"patch"`
	OldContent   string `json:"old_content"`
	NewContent   string `json:"new_content"`
	IsBinary     bool   `json:"is_binary"`
	IsNewFile    bool   `json:"is_new_file"`
	IsDeleted    bool   `json:"is_deleted"`
	AddedLines   int    `json:"added_lines"`
	RemovedLines int    `json:"removed_lines"`
	Truncated    bool   `json:"truncated"`
}

type worktreeDTO struct {
	SessionID string       `json:"session_id"`
	ProjectID string       `json:"project_id"`
	RepoRoot  string       `json:"repo_root"`
	Path      string       `json:"path"`
	Branch    string       `json:"branch"`
	BaseRef   string       `json:"base_ref"`
	HeadSHA   string       `json:"head_sha"`
	Binding   wsBindingDTO `json:"binding"`
}

func TestServerGitOptionValidationAndUnmounted404(t *testing.T) {
	t.Parallel()

	rt, err := core.New(core.WithHome(t.TempDir()))
	if err != nil {
		t.Fatalf("core.New: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	if _, err := server.New(rt, server.WithGit(nil)); !errors.Is(err, core.ErrInvalidConfig) {
		t.Fatalf("server.New(WithGit(nil)) = %v, want core.ErrInvalidConfig", err)
	}

	srv, err := server.New(rt)
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	h := srv.Handler()

	for _, tc := range []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodGet, "/api/projects/prj_1/git/status", nil},
		{http.MethodGet, "/api/sessions/sess_1/git/status", nil},
		{http.MethodGet, "/api/projects/prj_1/git/diff?path=main.go", nil},
		{http.MethodGet, "/api/sessions/sess_1/git/diff?path=main.go", nil},
		{http.MethodPost, "/api/sessions/sess_1/worktree", map[string]any{}},
		{http.MethodDelete, "/api/sessions/sess_1/worktree", nil},
	} {
		rec := doWorkspaceReq(t, h, tc.method, tc.path, tc.body)
		assertWorkspaceError(t, rec, http.StatusNotFound, server.ErrCodeNotFound)
	}
}

func TestServerGitStatusAndDiffRoutes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	env := newGitTestEnv(t)
	repoDir := initServerTestGitRepo(t)
	nonGitDir := t.TempDir()

	proj, err := env.store.CreateProject(ctx, store.Project{Name: "GitProj"})
	if err != nil {
		t.Fatal(err)
	}
	otherProj, err := env.store.CreateProject(ctx, store.Project{Name: "NonGitProj"})
	if err != nil {
		t.Fatal(err)
	}
	sess, err := env.store.CreateSession(ctx, store.Session{ProjectID: proj.ID, Title: "GitSess"})
	if err != nil {
		t.Fatal(err)
	}
	otherSess, err := env.store.CreateSession(ctx, store.Session{ProjectID: otherProj.ID, Title: "NonGitSess"})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, repoDir); err != nil {
		t.Fatal(err)
	}
	if _, err := env.mgr.BindProjectDir(ctx, otherProj.ID, nonGitDir); err != nil {
		t.Fatal(err)
	}

	// 1. Clean Git repo status via project & session routes.
	rec := doWorkspaceReq(t, env.handler, http.MethodGet, "/api/projects/"+proj.ID+"/git/status", nil)
	st := decodeBody[gitStatusDTO](t, rec, http.StatusOK)
	if !st.IsGitRepo || st.ProjectID != proj.ID || st.SessionID != "" || st.Branch != "main" || !st.Clean || len(st.Entries) != 0 || st.HeadSHA == "" {
		t.Fatalf("clean project git/status = %+v", st)
	}

	rec = doWorkspaceReq(t, env.handler, http.MethodGet, "/api/sessions/"+sess.ID+"/git/status", nil)
	sessSt := decodeBody[gitStatusDTO](t, rec, http.StatusOK)
	if !sessSt.IsGitRepo || sessSt.ProjectID != "" || sessSt.SessionID != sess.ID || sessSt.Branch != "main" || !sessSt.Clean {
		t.Fatalf("clean session git/status = %+v", sessSt)
	}

	// Non-git directory returns 200 with is_git_repo=false and empty entries; git/diff returns 422 not_git_repo.
	rec = doWorkspaceReq(t, env.handler, http.MethodGet, "/api/projects/"+otherProj.ID+"/git/status", nil)
	nonGitSt := decodeBody[gitStatusDTO](t, rec, http.StatusOK)
	if nonGitSt.IsGitRepo || len(nonGitSt.Entries) != 0 {
		t.Fatalf("non-git status = %+v, want is_git_repo=false entries=[]", nonGitSt)
	}
	rec = doWorkspaceReq(t, env.handler, http.MethodGet, "/api/projects/"+otherProj.ID+"/git/diff?path=a.txt", nil)
	envErr := assertWorkspaceError(t, rec, http.StatusUnprocessableEntity, server.ErrCodeNotGitRepo)
	if strings.Contains(envErr.Error.Message, nonGitDir) {
		t.Fatalf("not_git_repo error leaked host path: %q", envErr.Error.Message)
	}

	// 2. Stage a change, make an unstaged edit, and add an untracked file.
	writeWorkspaceFile(t, repoDir, "staged.txt", "staged line 1\n")
	runServerTestGit(t, repoDir, "add", "staged.txt")
	writeWorkspaceFile(t, repoDir, "main.go", "package main\n\nfunc greet() string { return \"new\" }\n")
	writeWorkspaceFile(t, repoDir, "notes.txt", "untracked hello\n")

	rec = doWorkspaceReq(t, env.handler, http.MethodGet, "/api/projects/"+proj.ID+"/git/status?session_id="+url.QueryEscape(sess.ID), nil)
	dirtySt := decodeBody[gitStatusDTO](t, rec, http.StatusOK)
	if dirtySt.Clean || dirtySt.SessionID != sess.ID || len(dirtySt.Entries) != 3 {
		t.Fatalf("dirty git/status = %+v, want 3 entries", dirtySt)
	}

	// Unstaged diff on main.go.
	rec = doWorkspaceReq(t, env.handler, http.MethodGet, "/api/sessions/"+sess.ID+"/git/diff?path=main.go", nil)
	diffUnstaged := decodeBody[gitDiffDTO](t, rec, http.StatusOK)
	if diffUnstaged.Path != "main.go" || diffUnstaged.Staged || diffUnstaged.AddedLines != 1 || diffUnstaged.RemovedLines != 1 ||
		!strings.Contains(diffUnstaged.Patch, `return "new"`) || diffUnstaged.SessionID != sess.ID {
		t.Fatalf("unstaged diff = %+v", diffUnstaged)
	}

	// Staged diff on staged.txt via project endpoint.
	rec = doWorkspaceReq(t, env.handler, http.MethodGet, "/api/projects/"+proj.ID+"/git/diff?path=staged.txt&staged=true", nil)
	diffStaged := decodeBody[gitDiffDTO](t, rec, http.StatusOK)
	if diffStaged.Path != "staged.txt" || !diffStaged.Staged || !diffStaged.IsNewFile || diffStaged.AddedLines != 1 ||
		diffStaged.ProjectID != proj.ID || !strings.Contains(diffStaged.NewContent, "staged line 1") {
		t.Fatalf("staged diff = %+v", diffStaged)
	}

	// Untracked file diff on notes.txt.
	rec = doWorkspaceReq(t, env.handler, http.MethodGet, "/api/sessions/"+sess.ID+"/git/diff?path=notes.txt", nil)
	diffUntracked := decodeBody[gitDiffDTO](t, rec, http.StatusOK)
	if !diffUntracked.IsNewFile || diffUntracked.AddedLines != 1 || diffUntracked.NewContent != "untracked hello\n" {
		t.Fatalf("untracked diff = %+v", diffUntracked)
	}

	// 3. Query validation & error paths.
	// session_id not allowed on session-scoped endpoints.
	rec = doWorkspaceReq(t, env.handler, http.MethodGet, "/api/sessions/"+sess.ID+"/git/status?session_id="+sess.ID, nil)
	assertWorkspaceError(t, rec, http.StatusBadRequest, server.ErrCodeInvalidInput)
	rec = doWorkspaceReq(t, env.handler, http.MethodGet, "/api/sessions/"+sess.ID+"/git/diff?path=main.go&session_id="+sess.ID, nil)
	assertWorkspaceError(t, rec, http.StatusBadRequest, server.ErrCodeInvalidInput)

	// Missing path, invalid staged, duplicate params, wrong project/session pairing, path escape.
	rec = doWorkspaceReq(t, env.handler, http.MethodGet, "/api/projects/"+proj.ID+"/git/diff", nil)
	assertWorkspaceError(t, rec, http.StatusBadRequest, server.ErrCodeInvalidInput)
	rec = doWorkspaceReq(t, env.handler, http.MethodGet, "/api/projects/"+proj.ID+"/git/diff?path=main.go&staged=maybe", nil)
	assertWorkspaceError(t, rec, http.StatusBadRequest, server.ErrCodeInvalidInput)
	rec = doWorkspaceReq(t, env.handler, http.MethodGet, "/api/projects/"+proj.ID+"/git/diff?path=a&path=b", nil)
	assertWorkspaceError(t, rec, http.StatusBadRequest, server.ErrCodeInvalidInput)
	rec = doWorkspaceReq(t, env.handler, http.MethodGet, "/api/projects/"+proj.ID+"/git/status?session_id="+url.QueryEscape(otherSess.ID), nil)
	assertWorkspaceError(t, rec, http.StatusBadRequest, server.ErrCodeInvalidInput)
	rec = doWorkspaceReq(t, env.handler, http.MethodGet, "/api/projects/"+proj.ID+"/git/diff?path=../escape.txt", nil)
	assertWorkspaceError(t, rec, http.StatusForbidden, server.ErrCodeForbidden)
	rec = doWorkspaceReq(t, env.handler, http.MethodGet, "/api/sessions/sess_missing/git/status", nil)
	assertWorkspaceError(t, rec, http.StatusNotFound, server.ErrCodeNotFound)
	rec = doWorkspaceReq(t, env.handler, http.MethodGet, "/api/sessions/"+sess.ID+"/git/diff?path=does-not-exist.txt", nil)
	assertWorkspaceError(t, rec, http.StatusNotFound, server.ErrCodeNotFound)
}

func TestServerSessionWorktreeLifecycleDirtyForceAndInvariant3(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	env := newGitTestEnv(t)
	repoDir := initServerTestGitRepo(t)

	proj, err := env.store.CreateProject(ctx, store.Project{Name: "WTProj"})
	if err != nil {
		t.Fatal(err)
	}
	sess, err := env.store.CreateSession(ctx, store.Session{ProjectID: proj.ID, Title: "WTSess"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, repoDir); err != nil {
		t.Fatal(err)
	}

	// 1. Reject invalid worktree payloads (null fields, unknown fields).
	rec := doWorkspaceReq(t, env.handler, http.MethodPost, "/api/sessions/"+sess.ID+"/worktree", map[string]any{"branch": nil})
	assertWorkspaceError(t, rec, http.StatusBadRequest, server.ErrCodeInvalidInput)
	rec = doWorkspaceReq(t, env.handler, http.MethodPost, "/api/sessions/"+sess.ID+"/worktree", map[string]any{"base_ref": nil})
	assertWorkspaceError(t, rec, http.StatusBadRequest, server.ErrCodeInvalidInput)
	rec = doWorkspaceReq(t, env.handler, http.MethodPost, "/api/sessions/"+sess.ID+"/worktree", map[string]any{"unknown": 1})
	assertWorkspaceError(t, rec, http.StatusBadRequest, server.ErrCodeInvalidInput)

	// 2. Create managed worktree with explicit branch.
	rec = doWorkspaceReq(t, env.handler, http.MethodPost, "/api/sessions/"+sess.ID+"/worktree", map[string]any{
		"branch": "feat/wt-http-test",
	})
	wt := decodeBody[worktreeDTO](t, rec, http.StatusCreated)
	if wt.SessionID != sess.ID || wt.ProjectID != proj.ID || wt.Branch != "feat/wt-http-test" ||
		wt.Path == "" || wt.Binding.Scope != workspace.ScopeSession || wt.Binding.RootPath != wt.Path {
		t.Fatalf("POST /worktree = %+v", wt)
	}

	// Second create on same session returns 409 conflict (already has dedicated workspace).
	rec = doWorkspaceReq(t, env.handler, http.MethodPost, "/api/sessions/"+sess.ID+"/worktree", map[string]any{})
	assertWorkspaceError(t, rec, http.StatusConflict, server.ErrCodeConflict)

	// Git status on session shows managed_worktree=true, is_worktree=true.
	rec = doWorkspaceReq(t, env.handler, http.MethodGet, "/api/sessions/"+sess.ID+"/git/status", nil)
	st := decodeBody[gitStatusDTO](t, rec, http.StatusOK)
	if !st.IsGitRepo || !st.IsWorktree || !st.ManagedWorktree || st.Branch != "feat/wt-http-test" || !st.Clean {
		t.Fatalf("managed worktree git/status = %+v", st)
	}

	// 3. Dirty the worktree -> DELETE without force returns 409 worktree_dirty without leaking path.
	writeWorkspaceFile(t, wt.Path, "dirty.txt", "uncommitted\n")
	rec = doWorkspaceReq(t, env.handler, http.MethodDelete, "/api/sessions/"+sess.ID+"/worktree?force=bogus", nil)
	assertWorkspaceError(t, rec, http.StatusBadRequest, server.ErrCodeInvalidInput)

	rec = doWorkspaceReq(t, env.handler, http.MethodDelete, "/api/sessions/"+sess.ID+"/worktree", nil)
	dirtyErr := assertWorkspaceError(t, rec, http.StatusConflict, server.ErrCodeWorktreeDirty)
	if strings.Contains(dirtyErr.Error.Message, wt.Path) {
		t.Fatalf("worktree_dirty error leaked host path: %q", dirtyErr.Error.Message)
	}

	// Force delete removes worktree and unbinds session.
	rec = doWorkspaceReq(t, env.handler, http.MethodDelete, "/api/sessions/"+sess.ID+"/worktree?force=true", nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE /worktree?force=true status = %d, want 204 (body=%s)", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(wt.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("worktree path still exists after force delete: %v", err)
	}

	// Deleting again when no dedicated worktree exists returns 422 worktree_not_managed.
	rec = doWorkspaceReq(t, env.handler, http.MethodDelete, "/api/sessions/"+sess.ID+"/worktree", nil)
	assertWorkspaceError(t, rec, http.StatusUnprocessableEntity, server.ErrCodeWorktreeNotManaged)

	// Creating with an already-existing branch returns 409 worktree_exists.
	rec = doWorkspaceReq(t, env.handler, http.MethodPost, "/api/sessions/"+sess.ID+"/worktree", map[string]any{
		"branch": "feat/wt-http-test",
	})
	assertWorkspaceError(t, rec, http.StatusConflict, server.ErrCodeWorktreeExists)

	// 4. Empty body creates an auto-named worktree; external deletion triggers Invariant #3 (422 dedicated_workspace_missing).
	reqEmpty := httptest.NewRequest(http.MethodPost, "/api/sessions/"+sess.ID+"/worktree", http.NoBody)
	recEmpty := httptest.NewRecorder()
	env.handler.ServeHTTP(recEmpty, reqEmpty)
	wt2 := decodeBody[worktreeDTO](t, recEmpty, http.StatusCreated)
	if wt2.Branch == "" || wt2.Path == "" {
		t.Fatalf("empty-body POST /worktree = %+v", wt2)
	}

	if err := os.RemoveAll(wt2.Path); err != nil {
		t.Fatalf("remove worktree externally: %v", err)
	}
	rec = doWorkspaceReq(t, env.handler, http.MethodGet, "/api/sessions/"+sess.ID+"/git/status", nil)
	assertWorkspaceError(t, rec, http.StatusUnprocessableEntity, server.ErrCodeDedicatedWorkspaceMissing)
	rec = doWorkspaceReq(t, env.handler, http.MethodGet, "/api/sessions/"+sess.ID+"/git/diff?path=main.go", nil)
	assertWorkspaceError(t, rec, http.StatusUnprocessableEntity, server.ErrCodeDedicatedWorkspaceMissing)

	// Removing an externally-deleted managed worktree still prunes & unbinds cleanly.
	rec = doWorkspaceReq(t, env.handler, http.MethodDelete, "/api/sessions/"+sess.ID+"/worktree", nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE externally-removed worktree status = %d, want 204 (body=%s)", rec.Code, rec.Body.String())
	}

	// 5. Closed runtime returns 503 runtime_closed on Git routes.
	if err := env.rt.Close(); err != nil {
		t.Fatal(err)
	}
	rec = doWorkspaceReq(t, env.handler, http.MethodGet, "/api/sessions/"+sess.ID+"/git/status", nil)
	assertWorkspaceError(t, rec, http.StatusServiceUnavailable, server.ErrCodeRuntimeClosed)
}

func TestServerGitEmptyQueryValuesRejected(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	env := newGitTestEnv(t)
	repoDir := initServerTestGitRepo(t)
	proj, err := env.store.CreateProject(ctx, store.Project{Name: "GitQueryProj"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, repoDir); err != nil {
		t.Fatal(err)
	}
	sess, err := env.store.CreateSession(ctx, store.Session{ProjectID: proj.ID, Title: "GitQuerySess"})
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		method string
		path   string
		field  string
	}{
		{http.MethodGet, "/api/sessions/" + sess.ID + "/git/diff?path=main.go&staged", "staged"},
		{http.MethodGet, "/api/sessions/" + sess.ID + "/git/diff?path=main.go&staged=", "staged"},
		{http.MethodGet, "/api/projects/" + proj.ID + "/git/diff?path=main.go&staged", "staged"},
		{http.MethodDelete, "/api/sessions/" + sess.ID + "/worktree?force", "force"},
		{http.MethodDelete, "/api/sessions/" + sess.ID + "/worktree?force=", "force"},
	}
	for _, tc := range cases {
		rec := doWorkspaceReq(t, env.handler, tc.method, tc.path, nil)
		errEnv := assertWorkspaceError(t, rec, http.StatusBadRequest, server.ErrCodeInvalidInput)
		if got := errEnv.Error.Details["field"]; got != tc.field {
			t.Fatalf("%s %s details.field = %v, want %q", tc.method, tc.path, got, tc.field)
		}
	}
}
