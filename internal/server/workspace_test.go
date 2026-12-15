package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wax0629/eri/internal/server"
	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/store"
	"github.com/wax0629/eri/pkg/modules/workspace"
)

type workspaceTestEnv struct {
	home    string
	store   *store.Store
	mgr     *workspace.Manager
	rt      *core.Runtime
	srv     *server.Server
	handler http.Handler
}

func newWorkspaceTestEnv(t *testing.T, mgrOpts ...workspace.ManagerOption) *workspaceTestEnv {
	t.Helper()
	home := t.TempDir()
	st, err := store.Open(filepath.Join(home, "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	mgr, err := workspace.NewManager(st, mgrOpts...)
	if err != nil {
		_ = st.Close()
		t.Fatalf("workspace.NewManager: %v", err)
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
	srv, err := server.New(rt, server.WithWorkspace(mgr))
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
	return &workspaceTestEnv{
		home:    home,
		store:   st,
		mgr:     mgr,
		rt:      rt,
		srv:     srv,
		handler: srv.Handler(),
	}
}

func (e *workspaceTestEnv) createProject(t *testing.T, name string) store.Project {
	t.Helper()
	p, err := e.store.CreateProject(context.Background(), store.Project{Name: name})
	if err != nil {
		t.Fatalf("CreateProject(%q): %v", name, err)
	}
	return p
}

func (e *workspaceTestEnv) createSession(t *testing.T, projectID, title string) store.Session {
	t.Helper()
	s, err := e.store.CreateSession(context.Background(), store.Session{ProjectID: projectID, Title: title})
	if err != nil {
		t.Fatalf("CreateSession(%q): %v", title, err)
	}
	return s
}

func doWorkspaceReq(t *testing.T, h http.Handler, method, target string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal %s %s: %v", method, target, err)
		}
		reader = bytes.NewReader(raw)
	} else {
		reader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, target, reader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Header().Get(server.EventInstanceHeader) == "" || rec.Header().Get(server.SnapshotSeqHeader) == "" {
		t.Fatalf("%s %s missing snapshot watermark headers: %v", method, target, rec.Header())
	}
	return rec
}

func assertWorkspaceError(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int, wantCode string) server.ErrorEnvelope {
	t.Helper()
	if rec.Code != wantStatus {
		t.Fatalf("status = %d, want %d (body=%s)", rec.Code, wantStatus, rec.Body.String())
	}
	var env server.ErrorEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal ErrorEnvelope (%q): %v", rec.Body.String(), err)
	}
	if env.Error.Code != wantCode || env.Error.Message == "" {
		t.Fatalf("error = %+v, want code=%q with non-empty message", env.Error, wantCode)
	}
	return env
}

func decodeBody[T any](t *testing.T, rec *httptest.ResponseRecorder, wantStatus int) T {
	t.Helper()
	if rec.Code != wantStatus {
		t.Fatalf("status = %d, want %d (body=%s)", rec.Code, wantStatus, rec.Body.String())
	}
	var out T
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode JSON (%q): %v", rec.Body.String(), err)
	}
	return out
}

func assertNoLegacyTrustFields(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	var rawStatus map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &rawStatus); err != nil {
		t.Fatalf("unmarshal raw status: %v", err)
	}
	if _, ok := rawStatus["trusted"]; ok {
		t.Fatalf("status JSON must not contain removed trusted field: %s", rec.Body.String())
	}
	if rawBinding, ok := rawStatus["binding"].(map[string]any); ok {
		for _, removedKey := range []string{"trusted", "trusted_at", "revoked_at"} {
			if _, exists := rawBinding[removedKey]; exists {
				t.Fatalf("binding JSON must not contain removed field %q: %s", removedKey, rec.Body.String())
			}
		}
	}
}

func writeWorkspaceFile(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
		t.Fatalf("MkdirAll(%s): %v", full, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
		t.Fatalf("WriteFile(%s): %v", full, err)
	}
}

type wsBindingDTO struct {
	Scope     workspace.BindingScope `json:"scope"`
	ScopeID   string                 `json:"scope_id"`
	ProjectID string                 `json:"project_id"`
	SessionID string                 `json:"session_id"`
	RootPath  string                 `json:"root_path"`
	CreatedAt time.Time              `json:"created_at"`
	UpdatedAt time.Time              `json:"updated_at"`
}

type wsStatusDTO struct {
	ProjectID      string                 `json:"project_id"`
	SessionID      string                 `json:"session_id"`
	Bound          bool                   `json:"bound"`
	Source         workspace.BindingScope `json:"source"`
	RootPath       string                 `json:"root_path"`
	DirReady       bool                   `json:"dir_ready"`
	Dedicated      bool                   `json:"dedicated"`
	BlockingReason string                 `json:"blocking_reason"`
	Binding        *wsBindingDTO          `json:"binding"`
}

type wsFilesDTO struct {
	ProjectID      string `json:"project_id"`
	SessionID      string `json:"session_id"`
	RootPath       string `json:"root_path"`
	RelPath        string `json:"rel_path"`
	ResolvedTarget string `json:"resolved_target"`
	Entries        []struct {
		Name           string    `json:"name"`
		RelPath        string    `json:"rel_path"`
		ResolvedTarget string    `json:"resolved_target"`
		IsDir          bool      `json:"is_dir"`
		IsSymlink      bool      `json:"is_symlink"`
		SizeBytes      int64     `json:"size_bytes"`
		ModTime        time.Time `json:"mod_time"`
	} `json:"entries"`
	Truncated bool `json:"truncated"`
}

type wsFileContentDTO struct {
	ProjectID        string `json:"project_id"`
	SessionID        string `json:"session_id"`
	RelPath          string `json:"rel_path"`
	ResolvedTarget   string `json:"resolved_target"`
	Content          string `json:"content"`
	Version          string `json:"version"`
	TotalLines       int    `json:"total_lines"`
	StartLine        int    `json:"start_line"`
	EndLine          int    `json:"end_line"`
	NextOffset       int    `json:"next_offset"`
	SizeBytes        int64  `json:"size_bytes"`
	IsBinary         bool   `json:"is_binary"`
	Truncated        bool   `json:"truncated"`
	WrappedLongLines bool   `json:"wrapped_long_lines"`
}

func TestServerWithoutWorkspaceOptionBackwardCompatible(t *testing.T) {
	t.Parallel()

	rt, err := core.New(core.WithHome(t.TempDir()))
	if err != nil {
		t.Fatalf("core.New: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	if _, err := server.New(rt, server.WithWorkspace(nil)); !errors.Is(err, core.ErrInvalidConfig) {
		t.Fatalf("server.New(WithWorkspace(nil)) = %v, want core.ErrInvalidConfig", err)
	}

	// Nil option is ignored; server.New(rt) stays 100% compatible without mounting workspace routes.
	srv, err := server.New(rt, nil)
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	h := srv.Handler()

	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/projects/prj_1/workspace"},
		{http.MethodPut, "/api/projects/prj_1/workspace"},
		{http.MethodGet, "/api/sessions/sess_1/workspace"},
		{http.MethodGet, "/api/projects/prj_1/files"},
		{http.MethodGet, "/api/projects/prj_1/files/content?path=README.md"},
	} {
		rec := doWorkspaceReq(t, h, tc.method, tc.path, nil)
		assertWorkspaceError(t, rec, http.StatusNotFound, server.ErrCodeNotFound)
	}
}

func TestWorkspaceProjectBindingLifecycle(t *testing.T) {
	t.Parallel()

	env := newWorkspaceTestEnv(t)
	proj := env.createProject(t, "Demo")
	dir1 := t.TempDir()
	dir2 := t.TempDir()

	// Capabilities reports pkg/modules/workspace alongside core.
	caps := decodeBody[server.Capabilities](t, doWorkspaceReq(t, env.handler, http.MethodGet, "/api/capabilities", nil), http.StatusOK)
	if !slices.Contains(caps.Modules, workspace.CapabilityModule) {
		t.Fatalf("capabilities.modules = %v, want %q", caps.Modules, workspace.CapabilityModule)
	}

	// 1. Unbound project returns 200 with bound=false & workspace_unbound.
	st := decodeBody[wsStatusDTO](t, doWorkspaceReq(t, env.handler, http.MethodGet, "/api/projects/"+proj.ID+"/workspace", nil), http.StatusOK)
	if st.ProjectID != proj.ID || st.Bound || st.DirReady || st.BlockingReason != workspace.ReasonWorkspaceUnbound || st.Binding != nil {
		t.Fatalf("initial unbound status = %+v", st)
	}

	// 2. Bind project directory -> immediately bound & ready, with no legacy fields in JSON.
	bindRec := doWorkspaceReq(t, env.handler, http.MethodPut, "/api/projects/"+proj.ID+"/workspace", map[string]any{
		"root_path": dir1,
	})
	st = decodeBody[wsStatusDTO](t, bindRec, http.StatusOK)
	if !st.Bound || !st.DirReady || st.Source != workspace.ScopeProject || st.RootPath != filepath.Clean(dir1) || st.BlockingReason != "" {
		t.Fatalf("bound status = %+v", st)
	}
	if st.Binding == nil || st.Binding.Scope != workspace.ScopeProject || st.Binding.ScopeID != proj.ID || st.Binding.RootPath != filepath.Clean(dir1) || st.Binding.CreatedAt.IsZero() || st.Binding.UpdatedAt.IsZero() {
		t.Fatalf("binding payload = %+v", st.Binding)
	}
	assertNoLegacyTrustFields(t, bindRec)

	// 3. Re-binding to same path preserves CreatedAt; re-binding to dir2 updates RootPath.
	origCreated := st.Binding.CreatedAt
	st = decodeBody[wsStatusDTO](t, doWorkspaceReq(t, env.handler, http.MethodPut, "/api/projects/"+proj.ID+"/workspace", map[string]any{
		"root_path": dir1,
	}), http.StatusOK)
	if st.Binding == nil || !st.Binding.CreatedAt.Equal(origCreated) || st.RootPath != filepath.Clean(dir1) {
		t.Fatalf("re-bind same path = %+v", st)
	}

	st = decodeBody[wsStatusDTO](t, doWorkspaceReq(t, env.handler, http.MethodPut, "/api/projects/"+proj.ID+"/workspace", map[string]any{
		"root_path": dir2,
	}), http.StatusOK)
	if !st.Bound || !st.DirReady || st.RootPath != filepath.Clean(dir2) || st.BlockingReason != "" || st.Binding == nil || !st.Binding.CreatedAt.Equal(origCreated) {
		t.Fatalf("re-bind new path = %+v", st)
	}

	// 4. Removed legacy trust endpoints return 404 not_found even while bound; unknown trusted field returns 400 invalid_input.
	assertWorkspaceError(t, doWorkspaceReq(t, env.handler, http.MethodPost, "/api/projects/"+proj.ID+"/workspace/trust", map[string]any{}), http.StatusNotFound, server.ErrCodeNotFound)
	assertWorkspaceError(t, doWorkspaceReq(t, env.handler, http.MethodPost, "/api/projects/"+proj.ID+"/workspace/revoke-trust", map[string]any{}), http.StatusNotFound, server.ErrCodeNotFound)
	assertWorkspaceError(t, doWorkspaceReq(t, env.handler, http.MethodPut, "/api/projects/"+proj.ID+"/workspace", map[string]any{
		"root_path": dir1,
		"trusted":   true,
	}), http.StatusBadRequest, server.ErrCodeInvalidInput)

	// 5. DELETE unbinds; second DELETE returns 404 not_found (ErrBindingNotFound).
	delRec := doWorkspaceReq(t, env.handler, http.MethodDelete, "/api/projects/"+proj.ID+"/workspace", nil)
	if delRec.Code != http.StatusNoContent {
		t.Fatalf("DELETE workspace status = %d, want 204", delRec.Code)
	}
	assertWorkspaceError(t, doWorkspaceReq(t, env.handler, http.MethodDelete, "/api/projects/"+proj.ID+"/workspace", nil), http.StatusNotFound, server.ErrCodeNotFound)
}

// TestInvariant3_SessionWorkspaceDedicatedNoFallback verifies Issue #5 §3.2 Invariant #3
// across HTTP workspace status and read-only file browsing endpoints: when a session has a
// dedicated directory binding that goes missing on disk, HTTP queries MUST report
// dedicated_workspace_missing and NEVER fall back to the project's default directory.
func TestInvariant3_SessionWorkspaceDedicatedNoFallback(t *testing.T) {
	t.Parallel()

	env := newWorkspaceTestEnv(t)
	proj := env.createProject(t, "WorktreeProj")
	sess := env.createSession(t, proj.ID, "DedicatedSession")
	orphanSess := env.createSession(t, "", "ProjectlessSession")

	projDir := t.TempDir()
	dedDir := filepath.Join(t.TempDir(), "worktree-a")
	if err := os.MkdirAll(dedDir, 0o750); err != nil {
		t.Fatal(err)
	}
	writeWorkspaceFile(t, projDir, "origin.txt", "from-project-default\n")
	writeWorkspaceFile(t, dedDir, "origin.txt", "from-dedicated-worktree\n")

	// Projectless unbound session returns bound=false.
	stOrphan := decodeBody[wsStatusDTO](t, doWorkspaceReq(t, env.handler, http.MethodGet, "/api/sessions/"+orphanSess.ID+"/workspace", nil), http.StatusOK)
	if stOrphan.Bound || stOrphan.SessionID != orphanSess.ID || stOrphan.BlockingReason != workspace.ReasonWorkspaceUnbound {
		t.Fatalf("projectless session workspace = %+v", stOrphan)
	}

	// Bind project default dir -> session without dedicated binding inherits project binding.
	decodeBody[wsStatusDTO](t, doWorkspaceReq(t, env.handler, http.MethodPut, "/api/projects/"+proj.ID+"/workspace", map[string]any{
		"root_path": projDir,
	}), http.StatusOK)

	stInherited := decodeBody[wsStatusDTO](t, doWorkspaceReq(t, env.handler, http.MethodGet, "/api/sessions/"+sess.ID+"/workspace", nil), http.StatusOK)
	if !stInherited.Bound || stInherited.Source != workspace.ScopeProject || stInherited.Dedicated || !stInherited.DirReady || stInherited.RootPath != filepath.Clean(projDir) {
		t.Fatalf("inherited session workspace = %+v", stInherited)
	}

	// Bind dedicated directory for sess.
	stDed := decodeBody[wsStatusDTO](t, doWorkspaceReq(t, env.handler, http.MethodPut, "/api/sessions/"+sess.ID+"/workspace", map[string]any{
		"root_path": dedDir,
	}), http.StatusOK)
	if !stDed.Bound || stDed.Source != workspace.ScopeSession || !stDed.Dedicated || !stDed.DirReady || stDed.RootPath != filepath.Clean(dedDir) {
		t.Fatalf("dedicated session workspace = %+v", stDed)
	}

	// Reading via session_id reads the dedicated worktree, NOT project default.
	fc := decodeBody[wsFileContentDTO](t, doWorkspaceReq(t, env.handler, http.MethodGet,
		"/api/projects/"+proj.ID+"/files/content?path=origin.txt&session_id="+url.QueryEscape(sess.ID), nil), http.StatusOK)
	if fc.Content != "from-dedicated-worktree\n" || fc.SessionID != sess.ID {
		t.Fatalf("dedicated file content = %+v, want dedicated worktree content", fc)
	}

	// Delete dedicated directory on disk: MUST fail with 422 dedicated_workspace_missing and NEVER fall back!
	if err := os.RemoveAll(dedDir); err != nil {
		t.Fatal(err)
	}

	stMissing := decodeBody[wsStatusDTO](t, doWorkspaceReq(t, env.handler, http.MethodGet, "/api/sessions/"+sess.ID+"/workspace", nil), http.StatusOK)
	if !stMissing.Bound || !stMissing.Dedicated || stMissing.DirReady || stMissing.BlockingReason != workspace.ReasonDedicatedWorkspaceMissing {
		t.Fatalf("missing dedicated session status = %+v, want dedicated_workspace_missing", stMissing)
	}
	assertWorkspaceError(t,
		doWorkspaceReq(t, env.handler, http.MethodGet, "/api/projects/"+proj.ID+"/files?session_id="+url.QueryEscape(sess.ID), nil),
		http.StatusUnprocessableEntity, server.ErrCodeDedicatedWorkspaceMissing,
	)
	assertWorkspaceError(t,
		doWorkspaceReq(t, env.handler, http.MethodGet, "/api/projects/"+proj.ID+"/files/content?path=origin.txt&session_id="+url.QueryEscape(sess.ID), nil),
		http.StatusUnprocessableEntity, server.ErrCodeDedicatedWorkspaceMissing,
	)

	// Unbinding dedicated session binding restores fallback to project default without disturbing project binding.
	if rec := doWorkspaceReq(t, env.handler, http.MethodDelete, "/api/sessions/"+sess.ID+"/workspace", nil); rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE session workspace = %d, want 204", rec.Code)
	}
	assertWorkspaceError(t, doWorkspaceReq(t, env.handler, http.MethodDelete, "/api/sessions/"+sess.ID+"/workspace", nil), http.StatusNotFound, server.ErrCodeNotFound)

	fcAfterUnbind := decodeBody[wsFileContentDTO](t, doWorkspaceReq(t, env.handler, http.MethodGet,
		"/api/projects/"+proj.ID+"/files/content?path=origin.txt&session_id="+url.QueryEscape(sess.ID), nil), http.StatusOK)
	if fcAfterUnbind.Content != "from-project-default\n" {
		t.Fatalf("after unbind content = %q, want project default", fcAfterUnbind.Content)
	}
}

// TestInvariant3_ProjectWorkspaceMissingNeverFallsBackToScratch verifies the project-binding branch
// of Issue #5 §3.2 Invariant #3 with scratch directories enabled: when a project's bound directory
// disappears on disk, a session inheriting that project binding MUST fail with workspace_missing
// without falling back to or creating its scratch directory, while absolute host paths keep working.
func TestInvariant3_ProjectWorkspaceMissingNeverFallsBackToScratch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	scratchRoot := filepath.Join(t.TempDir(), "scratch")
	env := newWorkspaceTestEnv(t, workspace.WithScratchRoot(scratchRoot))
	proj := env.createProject(t, "MissingProjWithScratch")
	sess := env.createSession(t, proj.ID, "InheritingSession")

	projDir := filepath.Join(t.TempDir(), "ephemeral-proj")
	if err := os.MkdirAll(projDir, 0o750); err != nil {
		t.Fatal(err)
	}
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "outside.txt")
	writeWorkspaceFile(t, outsideDir, "outside.txt", "outside-still-readable\n")

	decodeBody[wsStatusDTO](t, doWorkspaceReq(t, env.handler, http.MethodPut, "/api/projects/"+proj.ID+"/workspace", map[string]any{
		"root_path": projDir,
	}), http.StatusOK)
	if err := os.RemoveAll(projDir); err != nil {
		t.Fatal(err)
	}

	// 1. Session status must report the missing project binding, never source=scratch.
	stRec := doWorkspaceReq(t, env.handler, http.MethodGet, "/api/sessions/"+sess.ID+"/workspace", nil)
	st := decodeBody[wsStatusDTO](t, stRec, http.StatusOK)
	assertNoLegacyTrustFields(t, stRec)
	if !st.Bound || st.Source != workspace.ScopeProject || st.Dedicated || st.DirReady || st.BlockingReason != workspace.ReasonWorkspaceMissing {
		t.Fatalf("missing project session status = %+v, want bound project workspace_missing", st)
	}

	// 2. HTTP /files and relative tool writes must fail with workspace_missing without creating scratch.
	assertWorkspaceError(t,
		doWorkspaceReq(t, env.handler, http.MethodGet, "/api/sessions/"+sess.ID+"/files", nil),
		http.StatusUnprocessableEntity, server.ErrCodeWorkspaceMissing,
	)
	assertWorkspaceError(t,
		doWorkspaceReq(t, env.handler, http.MethodGet, "/api/projects/"+proj.ID+"/files?session_id="+url.QueryEscape(sess.ID), nil),
		http.StatusUnprocessableEntity, server.ErrCodeWorkspaceMissing,
	)
	if _, err := env.mgr.WritePath(ctx, workspace.WriteFileRequest{
		SessionID: sess.ID,
		Path:      "draft.txt",
		Content:   "x\n",
	}); !errors.Is(err, workspace.ErrWorkspaceMissing) || errors.Is(err, workspace.ErrDedicatedWorkspaceMissing) {
		t.Fatalf("WritePath relative with missing project dir = %v, want ErrWorkspaceMissing (not dedicated)", err)
	}
	if _, err := os.Stat(filepath.Join(scratchRoot, sess.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("scratch directory must not be created as fallback for missing project dir (err=%v)", err)
	}

	// 3. Absolute paths outside the missing project workspace continue to work (#148).
	readRes, err := env.mgr.ReadPath(ctx, workspace.ReadFileRequest{SessionID: sess.ID, Path: outsideFile})
	if err != nil || readRes.Content != "outside-still-readable\n" {
		t.Fatalf("ReadPath absolute with missing project dir = (%+v, %v)", readRes, err)
	}
}

func TestWorkspaceFilesReadOnlyBrowseAndSecurity(t *testing.T) {
	t.Parallel()

	env := newWorkspaceTestEnv(t, workspace.WithMaxReadBytes(1024))
	proj := env.createProject(t, "FilesProj")
	otherProj := env.createProject(t, "OtherProj")
	otherSess := env.createSession(t, otherProj.ID, "OtherSess")

	wsDir := t.TempDir()
	outsideDir := t.TempDir()
	writeWorkspaceFile(t, outsideDir, "secret.txt", "top-secret\n")

	// Seed directory tree (including .git ignored by default, subdirectories, binary, empty, space-named, oversized).
	writeWorkspaceFile(t, wsDir, ".git/HEAD", "ref: refs/heads/main\n")
	writeWorkspaceFile(t, wsDir, "z.txt", "line1\nline2\nline3\nline4\nline5\n")
	writeWorkspaceFile(t, wsDir, "a.txt", "")
	writeWorkspaceFile(t, wsDir, " ", "single-space-file\n")
	writeWorkspaceFile(t, wsDir, "bin.dat", string([]byte{0x00, 0x01, 0x02, 0xff}))
	writeWorkspaceFile(t, wsDir, "huge.txt", strings.Repeat("x", 2048))
	writeWorkspaceFile(t, wsDir, "dir_b/nested.go", "package b\n")
	writeWorkspaceFile(t, wsDir, "dir_a/sub/deep.txt", "deep\n")
	if runtime.GOOS != "windows" {
		if err := os.Symlink(filepath.Join(outsideDir, "secret.txt"), filepath.Join(wsDir, "escape_link.txt")); err != nil {
			t.Fatalf("Symlink: %v", err)
		}
	}

	// Unbound -> 422 workspace_unbound.
	assertWorkspaceError(t, doWorkspaceReq(t, env.handler, http.MethodGet, "/api/projects/"+proj.ID+"/files", nil), http.StatusUnprocessableEntity, server.ErrCodeWorkspaceUnbound)
	assertWorkspaceError(t, doWorkspaceReq(t, env.handler, http.MethodGet, "/api/projects/"+proj.ID+"/files/content?path=z.txt", nil), http.StatusUnprocessableEntity, server.ErrCodeWorkspaceUnbound)

	// Bind project -> browsing works immediately.
	decodeBody[wsStatusDTO](t, doWorkspaceReq(t, env.handler, http.MethodPut, "/api/projects/"+proj.ID+"/workspace", map[string]any{
		"root_path": wsDir,
	}), http.StatusOK)
	if boundFC := decodeBody[wsFileContentDTO](t, doWorkspaceReq(t, env.handler, http.MethodGet, "/api/projects/"+proj.ID+"/files/content?path=z.txt", nil), http.StatusOK); boundFC.TotalLines != 5 {
		t.Fatalf("bound content = %+v", boundFC)
	}

	// Flat root listing: dirs first lexicographically, then files lexicographically; .git & escaping symlink excluded.
	rootFiles := decodeBody[wsFilesDTO](t, doWorkspaceReq(t, env.handler, http.MethodGet, "/api/projects/"+proj.ID+"/files", nil), http.StatusOK)
	if rootFiles.ProjectID != proj.ID || rootFiles.RelPath != "." || rootFiles.ResolvedTarget != "workspace:." || rootFiles.Truncated {
		t.Fatalf("rootFiles meta = %+v", rootFiles)
	}
	var gotNames []string
	for _, e := range rootFiles.Entries {
		gotNames = append(gotNames, e.Name)
	}
	wantNames := []string{"dir_a", "dir_b", " ", "a.txt", "bin.dat", "huge.txt", "z.txt"}
	if !slices.Equal(gotNames, wantNames) {
		t.Fatalf("root entries = %v, want %v", gotNames, wantNames)
	}

	// Recursive listing with max_depth=2 and max_entries truncation.
	recFiles := decodeBody[wsFilesDTO](t, doWorkspaceReq(t, env.handler, http.MethodGet, "/api/projects/"+proj.ID+"/files?recursive=true&max_depth=2", nil), http.StatusOK)
	var recPaths []string
	for _, e := range recFiles.Entries {
		recPaths = append(recPaths, e.RelPath)
	}
	if !slices.Contains(recPaths, "dir_a/sub") || slices.Contains(recPaths, "dir_a/sub/deep.txt") {
		t.Fatalf("recursive max_depth=2 rel_paths = %v", recPaths)
	}
	truncFiles := decodeBody[wsFilesDTO](t, doWorkspaceReq(t, env.handler, http.MethodGet, "/api/projects/"+proj.ID+"/files?max_entries=2", nil), http.StatusOK)
	if len(truncFiles.Entries) != 2 || !truncFiles.Truncated {
		t.Fatalf("max_entries=2 got len=%d truncated=%v", len(truncFiles.Entries), truncFiles.Truncated)
	}

	// Empty subdir serializes top-level entries as [] (never null), verified structurally.
	if err := os.MkdirAll(filepath.Join(wsDir, "empty_dir"), 0o750); err != nil {
		t.Fatal(err)
	}
	emptyRec := doWorkspaceReq(t, env.handler, http.MethodGet, "/api/projects/"+proj.ID+"/files?path=empty_dir", nil)
	emptyDTO := decodeBody[wsFilesDTO](t, emptyRec, http.StatusOK)
	var rawEmpty map[string]json.RawMessage
	if err := json.Unmarshal(emptyRec.Body.Bytes(), &rawEmpty); err != nil {
		t.Fatalf("unmarshal raw empty dir response: %v", err)
	}
	entriesRaw, hasEntries := rawEmpty["entries"]
	if !hasEntries || bytes.Equal(bytes.TrimSpace(entriesRaw), []byte("null")) || emptyDTO.Entries == nil || len(emptyDTO.Entries) != 0 {
		t.Fatalf("empty dir entries = (present=%v raw=%s decoded=%#v), want []", hasEntries, string(entriesRaw), emptyDTO.Entries)
	}

	// Paginated file read with offset & limit.
	p1 := decodeBody[wsFileContentDTO](t, doWorkspaceReq(t, env.handler, http.MethodGet, "/api/projects/"+proj.ID+"/files/content?path=z.txt&offset=2&limit=2", nil), http.StatusOK)
	if p1.Content != "line2\nline3\n" || p1.TotalLines != 5 || p1.StartLine != 2 || p1.EndLine != 3 || !p1.Truncated || p1.NextOffset != 4 || p1.IsBinary || !strings.HasPrefix(p1.Version, "sha256:") {
		t.Fatalf("paginated content = %+v", p1)
	}

	// Offset beyond EOF returns normalized start_line=0, end_line=0, next_offset=0.
	beyond := decodeBody[wsFileContentDTO](t, doWorkspaceReq(t, env.handler, http.MethodGet, "/api/projects/"+proj.ID+"/files/content?path=z.txt&offset=99", nil), http.StatusOK)
	if beyond.Content != "" || beyond.TotalLines != 5 || beyond.StartLine != 0 || beyond.EndLine != 0 || beyond.NextOffset != 0 || beyond.Truncated {
		t.Fatalf("beyond EOF content = %+v", beyond)
	}

	// Empty file, single-space filename, and binary file.
	emptyFC := decodeBody[wsFileContentDTO](t, doWorkspaceReq(t, env.handler, http.MethodGet, "/api/projects/"+proj.ID+"/files/content?path=a.txt", nil), http.StatusOK)
	if emptyFC.Content != "" || emptyFC.TotalLines != 0 || emptyFC.StartLine != 0 || emptyFC.EndLine != 0 || emptyFC.IsBinary {
		t.Fatalf("empty file content = %+v", emptyFC)
	}
	spaceFC := decodeBody[wsFileContentDTO](t, doWorkspaceReq(t, env.handler, http.MethodGet, "/api/projects/"+proj.ID+"/files/content?path=%20", nil), http.StatusOK)
	if spaceFC.Content != "single-space-file\n" {
		t.Fatalf("space filename content = %+v", spaceFC)
	}
	binFC := decodeBody[wsFileContentDTO](t, doWorkspaceReq(t, env.handler, http.MethodGet, "/api/projects/"+proj.ID+"/files/content?path=bin.dat", nil), http.StatusOK)
	if !binFC.IsBinary || binFC.Content != "" || binFC.SizeBytes != 4 || !strings.HasPrefix(binFC.Version, "sha256:") {
		t.Fatalf("binary file content = %+v", binFC)
	}

	// Error cases: oversized file, directory as file, file as directory, missing file, cross-project session, path escape, symlink escape.
	assertWorkspaceError(t, doWorkspaceReq(t, env.handler, http.MethodGet, "/api/projects/"+proj.ID+"/files/content?path=huge.txt", nil), http.StatusUnprocessableEntity, server.ErrCodeFileTooLarge)
	assertWorkspaceError(t, doWorkspaceReq(t, env.handler, http.MethodGet, "/api/projects/"+proj.ID+"/files/content?path=dir_a", nil), http.StatusBadRequest, server.ErrCodeInvalidInput)
	assertWorkspaceError(t, doWorkspaceReq(t, env.handler, http.MethodGet, "/api/projects/"+proj.ID+"/files?path=z.txt", nil), http.StatusBadRequest, server.ErrCodeInvalidInput)
	assertWorkspaceError(t, doWorkspaceReq(t, env.handler, http.MethodGet, "/api/projects/"+proj.ID+"/files/content?path=nope.txt", nil), http.StatusNotFound, server.ErrCodeNotFound)
	assertWorkspaceError(t, doWorkspaceReq(t, env.handler, http.MethodGet, "/api/projects/"+proj.ID+"/files?path=nope_dir", nil), http.StatusNotFound, server.ErrCodeNotFound)
	assertWorkspaceError(t, doWorkspaceReq(t, env.handler, http.MethodGet, "/api/projects/"+proj.ID+"/files?session_id="+url.QueryEscape(otherSess.ID), nil), http.StatusBadRequest, server.ErrCodeInvalidInput)

	escapeEnv := assertWorkspaceError(t, doWorkspaceReq(t, env.handler, http.MethodGet, "/api/projects/"+proj.ID+"/files/content?path=../secret.txt", nil), http.StatusForbidden, server.ErrCodeForbidden)
	if escapeEnv.Error.Details["reason"] != workspace.ReasonPathEscape {
		t.Fatalf("path escape details = %+v, want reason=%q", escapeEnv.Error.Details, workspace.ReasonPathEscape)
	}
	assertWorkspaceError(t, doWorkspaceReq(t, env.handler, http.MethodGet, "/api/projects/"+proj.ID+"/files?path=/etc", nil), http.StatusForbidden, server.ErrCodeForbidden)
	if runtime.GOOS != "windows" {
		symEnv := assertWorkspaceError(t, doWorkspaceReq(t, env.handler, http.MethodGet, "/api/projects/"+proj.ID+"/files/content?path=escape_link.txt", nil), http.StatusForbidden, server.ErrCodeForbidden)
		if symEnv.Error.Details["reason"] != workspace.ReasonPathEscape {
			t.Fatalf("symlink escape details = %+v, want reason=%q", symEnv.Error.Details, workspace.ReasonPathEscape)
		}
	}
}

// TestWorkspaceScratchSessionStatusAndBrowse verifies #148/#149 session working directory transitions
// over HTTP: scratch -> project -> dedicated session -> unbind back to project, with clean JSON
// contracts omitting all removed legacy trust fields across every state.
func TestWorkspaceScratchSessionStatusAndBrowse(t *testing.T) {
	t.Parallel()

	scratchRoot := filepath.Join(t.TempDir(), "scratch")
	env := newWorkspaceTestEnv(t, workspace.WithScratchRoot(scratchRoot))
	proj := env.createProject(t, "ScratchProj")
	sess := env.createSession(t, proj.ID, "ScratchSess")

	// Stage 1: unbound session reports source=scratch with no blocking reason and no legacy fields.
	scratchRec := doWorkspaceReq(t, env.handler, http.MethodGet, "/api/sessions/"+sess.ID+"/workspace", nil)
	st := decodeBody[wsStatusDTO](t, scratchRec, http.StatusOK)
	assertNoLegacyTrustFields(t, scratchRec)
	wantDir := filepath.Join(scratchRoot, sess.ID)
	if st.Bound || st.Source != workspace.ScopeScratch || st.RootPath != wantDir || st.BlockingReason != "" || st.Binding != nil {
		t.Fatalf("scratch session status = %+v", st)
	}

	writeWorkspaceFile(t, wantDir, "draft.md", "hello\n")
	files := decodeBody[wsFilesDTO](t, doWorkspaceReq(t, env.handler, http.MethodGet, "/api/projects/"+proj.ID+"/files?session_id="+url.QueryEscape(sess.ID), nil), http.StatusOK)
	if len(files.Entries) != 1 || files.Entries[0].Name != "draft.md" || files.RootPath != wantDir {
		t.Fatalf("scratch files = %+v", files)
	}
	content := decodeBody[wsFileContentDTO](t, doWorkspaceReq(t, env.handler, http.MethodGet, "/api/projects/"+proj.ID+"/files/content?path=draft.md&session_id="+url.QueryEscape(sess.ID), nil), http.StatusOK)
	if content.TotalLines != 1 {
		t.Fatalf("scratch content = %+v", content)
	}
	// Project-level browsing without session_id still requires a bound project directory.
	assertWorkspaceError(t, doWorkspaceReq(t, env.handler, http.MethodGet, "/api/projects/"+proj.ID+"/files", nil), http.StatusUnprocessableEntity, server.ErrCodeWorkspaceUnbound)

	// Stage 2: bind project directory -> session switches to source=project with clean JSON.
	projDir := t.TempDir()
	decodeBody[wsStatusDTO](t, doWorkspaceReq(t, env.handler, http.MethodPut, "/api/projects/"+proj.ID+"/workspace", map[string]any{
		"root_path": projDir,
	}), http.StatusOK)
	projRec := doWorkspaceReq(t, env.handler, http.MethodGet, "/api/sessions/"+sess.ID+"/workspace", nil)
	stProj := decodeBody[wsStatusDTO](t, projRec, http.StatusOK)
	assertNoLegacyTrustFields(t, projRec)
	if !stProj.Bound || stProj.Source != workspace.ScopeProject || stProj.Dedicated || !stProj.DirReady || stProj.RootPath != filepath.Clean(projDir) || stProj.Binding == nil {
		t.Fatalf("project-inherited session status = %+v", stProj)
	}

	// Stage 3: bind dedicated session directory -> session switches to source=session with clean JSON.
	dedDir := t.TempDir()
	dedPutRec := doWorkspaceReq(t, env.handler, http.MethodPut, "/api/sessions/"+sess.ID+"/workspace", map[string]any{
		"root_path": dedDir,
	})
	stDed := decodeBody[wsStatusDTO](t, dedPutRec, http.StatusOK)
	assertNoLegacyTrustFields(t, dedPutRec)
	if !stDed.Bound || stDed.Source != workspace.ScopeSession || !stDed.Dedicated || !stDed.DirReady || stDed.RootPath != filepath.Clean(dedDir) || stDed.Binding == nil {
		t.Fatalf("dedicated session status = %+v", stDed)
	}

	// Stage 4: unbind dedicated session directory -> session cleanly restores source=project.
	if rec := doWorkspaceReq(t, env.handler, http.MethodDelete, "/api/sessions/"+sess.ID+"/workspace", nil); rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE dedicated session workspace = %d, want 204", rec.Code)
	}
	restoredRec := doWorkspaceReq(t, env.handler, http.MethodGet, "/api/sessions/"+sess.ID+"/workspace", nil)
	stRestored := decodeBody[wsStatusDTO](t, restoredRec, http.StatusOK)
	assertNoLegacyTrustFields(t, restoredRec)
	if !stRestored.Bound || stRestored.Source != workspace.ScopeProject || stRestored.Dedicated || !stRestored.DirReady || stRestored.RootPath != filepath.Clean(projDir) || stRestored.Binding == nil {
		t.Fatalf("restored project session status = %+v", stRestored)
	}
}

// TestWorkspaceSessionScopedFilesAPIAndMissingProject404 guards P1-3 and HTTP P1-1 pagination:
//   - projectless sessions (project_id == "") can browse their scratch or dedicated directory via
//     GET /api/sessions/{session_id}/files and /files/content;
//   - nonexistent project_id on /api/projects/{project_id}/files?session_id=<valid> returns 404 not_found;
//   - HTTP /files/content soft-wraps lines > 256 KiB so pagination via next_offset is 100% lossless.
func TestWorkspaceSessionScopedFilesAPIAndMissingProject404(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	scratchRoot := filepath.Join(t.TempDir(), "scratch")
	env := newWorkspaceTestEnv(t, workspace.WithScratchRoot(scratchRoot))

	// 1. Projectless session writing into scratch directory via workspace.Manager.WritePath.
	standalone := env.createSession(t, "", "ProjectlessScratch")
	if _, err := env.mgr.WritePath(ctx, workspace.WriteFileRequest{
		SessionID: standalone.ID,
		Path:      "draft/plan.md",
		Content:   "# Plan\nstep 1\n",
	}); err != nil {
		t.Fatalf("WritePath scratch: %v", err)
	}

	listRec := doWorkspaceReq(t, env.handler, http.MethodGet, "/api/sessions/"+standalone.ID+"/files?recursive=true", nil)
	files := decodeBody[wsFilesDTO](t, listRec, http.StatusOK)
	var rawList map[string]json.RawMessage
	if err := json.Unmarshal(listRec.Body.Bytes(), &rawList); err != nil {
		t.Fatalf("unmarshal raw session files: %v", err)
	}
	if _, hasProj := rawList["project_id"]; hasProj {
		t.Fatalf("session-scoped files response must omit project_id: %s", listRec.Body.String())
	}
	if files.SessionID != standalone.ID || files.RootPath != filepath.Join(scratchRoot, standalone.ID) || len(files.Entries) != 2 {
		t.Fatalf("session scratch files = %+v", files)
	}

	contentRec := doWorkspaceReq(t, env.handler, http.MethodGet, "/api/sessions/"+standalone.ID+"/files/content?path=draft/plan.md", nil)
	fc := decodeBody[wsFileContentDTO](t, contentRec, http.StatusOK)
	if fc.SessionID != standalone.ID || fc.Content != "# Plan\nstep 1\n" || fc.TotalLines != 2 || !strings.HasPrefix(fc.Version, "sha256:") {
		t.Fatalf("session scratch content = %+v", fc)
	}

	// Reject redundant ?session_id= on session-scoped files endpoints.
	assertWorkspaceError(t, doWorkspaceReq(t, env.handler, http.MethodGet, "/api/sessions/"+standalone.ID+"/files?session_id="+standalone.ID, nil), http.StatusBadRequest, server.ErrCodeInvalidInput)
	assertWorkspaceError(t, doWorkspaceReq(t, env.handler, http.MethodGet, "/api/sessions/"+standalone.ID+"/files/content?path=draft/plan.md&session_id="+standalone.ID, nil), http.StatusBadRequest, server.ErrCodeInvalidInput)
	assertWorkspaceError(t, doWorkspaceReq(t, env.handler, http.MethodGet, "/api/sessions/ses_missing/files", nil), http.StatusNotFound, server.ErrCodeNotFound)

	// 2. Nonexistent project_id with valid session_id returns 404 not_found (not 400 invalid_input).
	assertWorkspaceError(t, doWorkspaceReq(t, env.handler, http.MethodGet, "/api/projects/prj_missing/files?session_id="+url.QueryEscape(standalone.ID), nil), http.StatusNotFound, server.ErrCodeNotFound)
	assertWorkspaceError(t, doWorkspaceReq(t, env.handler, http.MethodGet, "/api/projects/prj_missing/files/content?path=draft/plan.md&session_id="+url.QueryEscape(standalone.ID), nil), http.StatusNotFound, server.ErrCodeNotFound)

	// 3. Dedicated directory on a projectless session + missing dedicated dir never falls back (#5 §3.2 #3).
	dedDir := filepath.Join(t.TempDir(), "dedicated-standalone")
	writeWorkspaceFile(t, dedDir, "only.txt", "dedicated-only\n")
	decodeBody[wsStatusDTO](t, doWorkspaceReq(t, env.handler, http.MethodPut, "/api/sessions/"+standalone.ID+"/workspace", map[string]any{
		"root_path": dedDir,
	}), http.StatusOK)
	dedFiles := decodeBody[wsFilesDTO](t, doWorkspaceReq(t, env.handler, http.MethodGet, "/api/sessions/"+standalone.ID+"/files", nil), http.StatusOK)
	if len(dedFiles.Entries) != 1 || dedFiles.Entries[0].Name != "only.txt" {
		t.Fatalf("dedicated session files = %+v", dedFiles)
	}

	// 4. HTTP /files/content soft-wraps a >256 KiB single line so next_offset pagination is 100% lossless.
	hugeLine := "HTTP_HEAD:" + strings.Repeat("z", 300*1024) + ":HTTP_TAIL\nLINE2\n"
	writeWorkspaceFile(t, dedDir, "single_300k.txt", hugeLine)
	var rebuilt strings.Builder
	for off := 1; ; {
		page := decodeBody[wsFileContentDTO](t, doWorkspaceReq(t, env.handler, http.MethodGet, fmt.Sprintf("/api/sessions/%s/files/content?path=single_300k.txt&offset=%d", standalone.ID, off), nil), http.StatusOK)
		if !page.WrappedLongLines {
			t.Fatalf("HTTP long-line page offset=%d missing wrapped_long_lines=true: %+v", off, page)
		}
		rebuilt.WriteString(page.Content)
		if page.NextOffset == 0 {
			break
		}
		off = page.NextOffset
	}
	if rebuilt.String() != hugeLine {
		t.Fatalf("HTTP rebuilt 300 KiB single line mismatch: got %d bytes, want %d bytes", rebuilt.Len(), len(hugeLine))
	}

	if err := os.RemoveAll(dedDir); err != nil {
		t.Fatal(err)
	}
	assertWorkspaceError(t, doWorkspaceReq(t, env.handler, http.MethodGet, "/api/sessions/"+standalone.ID+"/files", nil), http.StatusUnprocessableEntity, server.ErrCodeDedicatedWorkspaceMissing)
	assertWorkspaceError(t, doWorkspaceReq(t, env.handler, http.MethodGet, "/api/sessions/"+standalone.ID+"/files/content?path=only.txt", nil), http.StatusUnprocessableEntity, server.ErrCodeDedicatedWorkspaceMissing)
}

func TestWorkspaceHTTPValidationSecurityAndRedaction(t *testing.T) {
	t.Parallel()

	env := newWorkspaceTestEnv(t)
	proj := env.createProject(t, "ValProj")
	sess := env.createSession(t, proj.ID, "ValSess")
	wsDir := t.TempDir()
	regularFile := filepath.Join(wsDir, "not-a-dir.txt")
	if err := os.WriteFile(regularFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	missingPath := filepath.Join(wsDir, "does-not-exist-secret-segment")

	// Missing directory returns 422 workspace_missing WITHOUT leaking host path in error message.
	missRec := doWorkspaceReq(t, env.handler, http.MethodPut, "/api/projects/"+proj.ID+"/workspace", map[string]any{
		"root_path": missingPath,
	})
	assertWorkspaceError(t, missRec, http.StatusUnprocessableEntity, server.ErrCodeWorkspaceMissing)
	if strings.Contains(missRec.Body.String(), "does-not-exist-secret-segment") || strings.Contains(missRec.Body.String(), wsDir) {
		t.Fatalf("workspace_missing leaked local path: %s", missRec.Body.String())
	}

	// Regular file as root_path returns 400 invalid_input without leaking host path.
	fileRec := doWorkspaceReq(t, env.handler, http.MethodPut, "/api/projects/"+proj.ID+"/workspace", map[string]any{
		"root_path": regularFile,
	})
	assertWorkspaceError(t, fileRec, http.StatusBadRequest, server.ErrCodeInvalidInput)
	if strings.Contains(fileRec.Body.String(), "not-a-dir.txt") {
		t.Fatalf("not-directory error leaked local path: %s", fileRec.Body.String())
	}

	// Relative path, empty/null/unknown fields, nonexistent project/session.
	for _, tc := range []struct {
		name       string
		method     string
		target     string
		rawBody    string
		wantStatus int
		wantCode   string
	}{
		{"relative root_path", http.MethodPut, "/api/projects/" + proj.ID + "/workspace", `{"root_path":"relative/dir"}`, http.StatusBadRequest, server.ErrCodeInvalidInput},
		{"empty root_path", http.MethodPut, "/api/projects/" + proj.ID + "/workspace", `{"root_path":"   "}`, http.StatusBadRequest, server.ErrCodeInvalidInput},
		{"unknown trusted field on project bind", http.MethodPut, "/api/projects/" + proj.ID + "/workspace", fmt.Sprintf(`{"root_path":%q,"trusted":true}`, wsDir), http.StatusBadRequest, server.ErrCodeInvalidInput},
		{"unknown trusted field on session bind", http.MethodPut, "/api/sessions/" + sess.ID + "/workspace", fmt.Sprintf(`{"root_path":%q,"trusted":false}`, wsDir), http.StatusBadRequest, server.ErrCodeInvalidInput},
		{"unknown field", http.MethodPut, "/api/projects/" + proj.ID + "/workspace", fmt.Sprintf(`{"root_path":%q,"extra":1}`, wsDir), http.StatusBadRequest, server.ErrCodeInvalidInput},
		{"removed trust route returns 404", http.MethodPost, "/api/projects/" + proj.ID + "/workspace/trust", `{}`, http.StatusNotFound, server.ErrCodeNotFound},
		{"removed revoke-trust route returns 404", http.MethodPost, "/api/projects/" + proj.ID + "/workspace/revoke-trust", `{}`, http.StatusNotFound, server.ErrCodeNotFound},
		{"unknown project get", http.MethodGet, "/api/projects/prj_missing/workspace", "", http.StatusNotFound, server.ErrCodeNotFound},
		{"unknown project bind", http.MethodPut, "/api/projects/prj_missing/workspace", fmt.Sprintf(`{"root_path":%q}`, wsDir), http.StatusNotFound, server.ErrCodeNotFound},
		{"unknown session get", http.MethodGet, "/api/sessions/sess_missing/workspace", "", http.StatusNotFound, server.ErrCodeNotFound},
		{"unknown session bind", http.MethodPut, "/api/sessions/sess_missing/workspace", fmt.Sprintf(`{"root_path":%q}`, wsDir), http.StatusNotFound, server.ErrCodeNotFound},
		{"blank project_id", http.MethodGet, "/api/projects/%20/workspace", "", http.StatusBadRequest, server.ErrCodeInvalidInput},
		{"blank session_id", http.MethodGet, "/api/sessions/%20/workspace", "", http.StatusBadRequest, server.ErrCodeInvalidInput},
		{"files bad recursive", http.MethodGet, "/api/projects/" + proj.ID + "/files?recursive=maybe", "", http.StatusBadRequest, server.ErrCodeInvalidInput},
		{"files bad max_depth", http.MethodGet, "/api/projects/" + proj.ID + "/files?max_depth=0", "", http.StatusBadRequest, server.ErrCodeInvalidInput},
		{"files bad max_entries", http.MethodGet, "/api/projects/" + proj.ID + "/files?max_entries=99999", "", http.StatusBadRequest, server.ErrCodeInvalidInput},
		{"files repeated path", http.MethodGet, "/api/projects/" + proj.ID + "/files?path=a&path=b", "", http.StatusBadRequest, server.ErrCodeInvalidInput},
		{"files bad session_id", http.MethodGet, "/api/projects/" + proj.ID + "/files?session_id=bad%20id", "", http.StatusBadRequest, server.ErrCodeInvalidInput},
		{"content missing path", http.MethodGet, "/api/projects/" + proj.ID + "/files/content", "", http.StatusBadRequest, server.ErrCodeInvalidInput},
		{"content bad offset", http.MethodGet, "/api/projects/" + proj.ID + "/files/content?path=a.txt&offset=0", "", http.StatusBadRequest, server.ErrCodeInvalidInput},
		{"content bad limit", http.MethodGet, "/api/projects/" + proj.ID + "/files/content?path=a.txt&limit=99999", "", http.StatusBadRequest, server.ErrCodeInvalidInput},
		{"content repeated offset", http.MethodGet, "/api/projects/" + proj.ID + "/files/content?path=a.txt&offset=1&offset=2", "", http.StatusBadRequest, server.ErrCodeInvalidInput},
		{"method not allowed", http.MethodPatch, "/api/projects/" + proj.ID + "/workspace", `{}`, http.StatusMethodNotAllowed, server.ErrCodeMethodNotAllowed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.target, strings.NewReader(tc.rawBody))
			if tc.rawBody != "" {
				req.Header.Set("Content-Type", "application/json")
			}
			rec := httptest.NewRecorder()
			env.handler.ServeHTTP(rec, req)
			assertWorkspaceError(t, rec, tc.wantStatus, tc.wantCode)
		})
	}

	// Cross-site write protection & Content-Type enforcement inherited from withAPIEnvelope.
	csrfReq := httptest.NewRequest(http.MethodPut, "/api/projects/"+proj.ID+"/workspace", strings.NewReader(fmt.Sprintf(`{"root_path":%q}`, wsDir)))
	csrfReq.Header.Set("Content-Type", "application/json")
	csrfReq.Header.Set("Sec-Fetch-Site", "cross-site")
	csrfRec := httptest.NewRecorder()
	env.handler.ServeHTTP(csrfRec, csrfReq)
	assertWorkspaceError(t, csrfRec, http.StatusForbidden, server.ErrCodeForbidden)

	ctReq := httptest.NewRequest(http.MethodPut, "/api/sessions/"+sess.ID+"/workspace", strings.NewReader(`{}`))
	ctReq.Header.Set("Content-Type", "text/plain")
	ctRec := httptest.NewRecorder()
	env.handler.ServeHTTP(ctRec, ctReq)
	assertWorkspaceError(t, ctRec, http.StatusUnsupportedMediaType, server.ErrCodeUnsupportedMediaType)

	// Bound directory deleted on disk causes status blocking_reason=workspace_missing and /files -> 422 workspace_missing.
	ephemeralDir := filepath.Join(t.TempDir(), "ephemeral")
	if err := os.MkdirAll(ephemeralDir, 0o750); err != nil {
		t.Fatal(err)
	}
	decodeBody[wsStatusDTO](t, doWorkspaceReq(t, env.handler, http.MethodPut, "/api/projects/"+proj.ID+"/workspace", map[string]any{
		"root_path": ephemeralDir,
	}), http.StatusOK)
	if err := os.RemoveAll(ephemeralDir); err != nil {
		t.Fatal(err)
	}
	ephemeralSt := decodeBody[wsStatusDTO](t, doWorkspaceReq(t, env.handler, http.MethodGet, "/api/projects/"+proj.ID+"/workspace", nil), http.StatusOK)
	if !ephemeralSt.Bound || ephemeralSt.DirReady || ephemeralSt.BlockingReason != workspace.ReasonWorkspaceMissing {
		t.Fatalf("deleted bound dir status = %+v, want dir_ready=false blocking_reason=workspace_missing", ephemeralSt)
	}
	assertWorkspaceError(t, doWorkspaceReq(t, env.handler, http.MethodGet, "/api/projects/"+proj.ID+"/files", nil), http.StatusUnprocessableEntity, server.ErrCodeWorkspaceMissing)

	// Closed runtime returns 503 runtime_closed on workspace routes.
	if err := env.rt.Close(); err != nil {
		t.Fatalf("rt.Close: %v", err)
	}
	assertWorkspaceError(t, doWorkspaceReq(t, env.handler, http.MethodGet, "/api/projects/"+proj.ID+"/workspace", nil), http.StatusServiceUnavailable, server.ErrCodeRuntimeClosed)
}
