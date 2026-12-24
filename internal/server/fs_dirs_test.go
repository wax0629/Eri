package server_test

import (
	"context"
	"encoding/json"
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
	"github.com/wax0629/eri/pkg/modules/workspace"
)

type fsDirShortcutDTO struct {
	Label string `json:"label"`
	Path  string `json:"path"`
	Kind  string `json:"kind"`
}

type fsDirEntryDTO struct {
	Name      string `json:"name"`
	Path      string `json:"path"`
	IsGitRepo bool   `json:"is_git_repo"`
	IsSymlink bool   `json:"is_symlink"`
	Hidden    bool   `json:"hidden"`
}

type fsDirsRespDTO struct {
	Path       string             `json:"path"`
	ParentPath string             `json:"parent_path"`
	HomePath   string             `json:"home_path"`
	IsGitRepo  bool               `json:"is_git_repo"`
	Shortcuts  []fsDirShortcutDTO `json:"shortcuts"`
	Entries    []fsDirEntryDTO    `json:"entries"`
	Truncated  bool               `json:"truncated"`
}

type createFSDirRespDTO struct {
	Name       string `json:"name"`
	Path       string `json:"path"`
	ParentPath string `json:"parent_path"`
	IsGitRepo  bool   `json:"is_git_repo"`
}

func TestFSDirsBrowseAndShortcuts(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	env := newWorkspaceTestEnv(t, workspace.WithUserHomeDir(home))

	for _, rel := range []string{
		"Desktop",
		"Documents",
		"projects/repo-a/.git",
		"projects/repo-b",
		"work/app-1",
		"lab/exp-1",
		"extra/pkg-1",
		"empty-dir",
		".secret",
	} {
		if err := os.MkdirAll(filepath.Join(home, rel), 0o755); err != nil {
			t.Fatalf("MkdirAll(%s): %v", rel, err)
		}
	}
	if err := os.WriteFile(filepath.Join(home, "projects", "repo-b", ".git"), []byte("gitdir: /tmp/wt\n"), 0o600); err != nil {
		t.Fatalf("WriteFile worktree .git: %v", err)
	}
	if err := os.WriteFile(filepath.Join(home, "notes.txt"), []byte("not a dir"), 0o600); err != nil {
		t.Fatalf("WriteFile notes.txt: %v", err)
	}

	deletedParent := filepath.Join(t.TempDir(), "vanished")
	deletedRepo := filepath.Join(deletedParent, "gone")
	if err := os.MkdirAll(deletedRepo, 0o755); err != nil {
		t.Fatalf("MkdirAll deletedRepo: %v", err)
	}

	projectsAlias := filepath.Join(t.TempDir(), "projects-link")
	if err := os.Symlink(filepath.Join(home, "projects"), projectsAlias); err != nil {
		t.Fatalf("Symlink projectsAlias: %v", err)
	}

	desktopRepo := filepath.Join(home, "Desktop", "desk-app")
	if err := os.MkdirAll(desktopRepo, 0o755); err != nil {
		t.Fatalf("MkdirAll desktopRepo: %v", err)
	}

	bind := func(name, dir string) {
		t.Helper()
		p := env.createProject(t, name)
		if _, err := env.mgr.BindProjectDir(context.Background(), p.ID, dir); err != nil {
			t.Fatalf("BindProjectDir(%s): %v", name, err)
		}
		time.Sleep(2 * time.Millisecond)
	}
	bind("desk", desktopRepo)
	bind("gone", deletedRepo)
	bind("extra", filepath.Join(home, "extra", "pkg-1"))
	bind("lab", filepath.Join(home, "lab", "exp-1"))
	bind("work", filepath.Join(home, "work", "app-1"))
	bind("repo-b-alias", filepath.Join(projectsAlias, "repo-b"))
	bind("repo-a", filepath.Join(home, "projects", "repo-a"))

	if err := os.RemoveAll(deletedParent); err != nil {
		t.Fatalf("RemoveAll deletedParent: %v", err)
	}

	t.Run("default browse returns deduped shortcuts and sorted non-hidden dirs", func(t *testing.T) {
		rec := doWorkspaceReq(t, env.handler, http.MethodGet, "/api/fs/dirs", nil)
		got := decodeBody[fsDirsRespDTO](t, rec, http.StatusOK)

		if got.Path != filepath.Clean(home) || got.HomePath != filepath.Clean(home) {
			t.Fatalf("path/home = (%q, %q), want %q", got.Path, got.HomePath, home)
		}

		// Standard existing shortcuts (Home, Desktop, Documents; Downloads absent) + top 3 recent_parent:
		// projects (count=2 via canonical dedup with symlink), work (count=1 newer), lab (count=1 newer than extra).
		wantKinds := []string{"home", "desktop", "documents", "recent_parent", "recent_parent", "recent_parent"}
		wantLabels := []string{"Home", "Desktop", "Documents", "projects", "work", "lab"}
		gotKinds := make([]string, len(got.Shortcuts))
		gotLabels := make([]string, len(got.Shortcuts))
		for i, sc := range got.Shortcuts {
			gotKinds[i] = sc.Kind
			gotLabels[i] = sc.Label
		}
		if !slices.Equal(gotKinds, wantKinds) || !slices.Equal(gotLabels, wantLabels) {
			t.Fatalf("shortcuts = %+v, want kinds=%v labels=%v", got.Shortcuts, wantKinds, wantLabels)
		}

		for _, e := range got.Entries {
			if e.Name == "notes.txt" || e.Name == ".secret" {
				t.Fatalf("unexpected entry %+v in default browse", e)
			}
		}
	})

	t.Run("tilde path with git dir and worktree file detection", func(t *testing.T) {
		rec := doWorkspaceReq(t, env.handler, http.MethodGet, "/api/fs/dirs?path="+url.QueryEscape("~/projects"), nil)
		got := decodeBody[fsDirsRespDTO](t, rec, http.StatusOK)

		if len(got.Entries) != 2 || !got.Entries[0].IsGitRepo || !got.Entries[1].IsGitRepo {
			t.Fatalf("expected both repo-a and repo-b to be git repos: %+v", got.Entries)
		}
	})

	t.Run("empty dir serializes non-null empty arrays", func(t *testing.T) {
		rec := doWorkspaceReq(t, env.handler, http.MethodGet, "/api/fs/dirs?path="+url.QueryEscape("~/empty-dir"), nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
			t.Fatalf("unmarshal raw: %v", err)
		}
		if string(raw["entries"]) != "[]" {
			t.Fatalf("entries raw = %s, want []", raw["entries"])
		}
		if string(raw["shortcuts"]) == "null" {
			t.Fatalf("shortcuts must never be null")
		}
	})

	t.Run("explicit empty path falls back to home", func(t *testing.T) {
		rec := doWorkspaceReq(t, env.handler, http.MethodGet, "/api/fs/dirs?path=", nil)
		got := decodeBody[fsDirsRespDTO](t, rec, http.StatusOK)
		if got.Path != filepath.Clean(home) {
			t.Fatalf("path = %q, want %q", got.Path, filepath.Clean(home))
		}
	})

	t.Run("show_hidden prefix and limit query filters", func(t *testing.T) {
		rec := doWorkspaceReq(t, env.handler, http.MethodGet, "/api/fs/dirs?show_hidden=true&prefix=.SE", nil)
		got := decodeBody[fsDirsRespDTO](t, rec, http.StatusOK)
		if len(got.Entries) != 1 || got.Entries[0].Name != ".secret" || !got.Entries[0].Hidden {
			t.Fatalf("entries = %+v, want [.secret]", got.Entries)
		}

		truncRec := doWorkspaceReq(t, env.handler, http.MethodGet, "/api/fs/dirs?limit=2", nil)
		trunc := decodeBody[fsDirsRespDTO](t, truncRec, http.StatusOK)
		if len(trunc.Entries) != 2 || !trunc.Truncated {
			t.Fatalf("limit=2 got len=%d truncated=%v", len(trunc.Entries), trunc.Truncated)
		}
	})
}

func TestFSDirsBrowseValidationAndSanitization(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	env := newWorkspaceTestEnv(t, workspace.WithUserHomeDir(home))
	filePath := filepath.Join(home, "plain.txt")
	if err := os.WriteFile(filePath, []byte("x"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	missingPath := filepath.Join(home, "no-such-secret-dir")

	cases := []struct {
		name       string
		target     string
		wantStatus int
		wantCode   string
	}{
		{"duplicate path", "/api/fs/dirs?path=/a&path=/b", http.StatusBadRequest, server.ErrCodeInvalidInput},
		{"duplicate show_hidden", "/api/fs/dirs?show_hidden=true&show_hidden=false", http.StatusBadRequest, server.ErrCodeInvalidInput},
		{"duplicate prefix", "/api/fs/dirs?prefix=a&prefix=b", http.StatusBadRequest, server.ErrCodeInvalidInput},
		{"duplicate limit", "/api/fs/dirs?limit=10&limit=20", http.StatusBadRequest, server.ErrCodeInvalidInput},
		{"invalid show_hidden", "/api/fs/dirs?show_hidden=yes", http.StatusBadRequest, server.ErrCodeInvalidInput},
		{"empty show_hidden", "/api/fs/dirs?show_hidden=", http.StatusBadRequest, server.ErrCodeInvalidInput},
		{"empty limit", "/api/fs/dirs?limit=", http.StatusBadRequest, server.ErrCodeInvalidInput},
		{"zero limit", "/api/fs/dirs?limit=0", http.StatusBadRequest, server.ErrCodeInvalidInput},
		{"over limit", "/api/fs/dirs?limit=501", http.StatusBadRequest, server.ErrCodeInvalidInput},
		{"non-int limit", "/api/fs/dirs?limit=abc", http.StatusBadRequest, server.ErrCodeInvalidInput},
		{"malformed query", "/api/fs/dirs?limit=%ZZ", http.StatusBadRequest, server.ErrCodeInvalidInput},
		{"relative path", "/api/fs/dirs?path=relative/dir", http.StatusBadRequest, server.ErrCodeInvalidInput},
		{"nul in path", "/api/fs/dirs?path=" + url.QueryEscape(home+"\x00x"), http.StatusBadRequest, server.ErrCodeInvalidInput},
		{"newline in path", "/api/fs/dirs?path=" + url.QueryEscape(home+"\nx"), http.StatusBadRequest, server.ErrCodeInvalidInput},
		{"cr in path", "/api/fs/dirs?path=" + url.QueryEscape(home+"\rx"), http.StatusBadRequest, server.ErrCodeInvalidInput},
		{"invalid utf8 in path", "/api/fs/dirs?path=%FF", http.StatusBadRequest, server.ErrCodeInvalidInput},
		{"nul in prefix", "/api/fs/dirs?prefix=" + url.QueryEscape("a\x00b"), http.StatusBadRequest, server.ErrCodeInvalidInput},
		{"invalid utf8 in prefix", "/api/fs/dirs?prefix=%FF", http.StatusBadRequest, server.ErrCodeInvalidInput},
		{"not found", "/api/fs/dirs?path=" + url.QueryEscape(missingPath), http.StatusNotFound, server.ErrCodeNotFound},
		{"regular file", "/api/fs/dirs?path=" + url.QueryEscape(filePath), http.StatusBadRequest, server.ErrCodeInvalidInput},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := doWorkspaceReq(t, env.handler, http.MethodGet, tc.target, nil)
			errEnv := assertWorkspaceError(t, rec, tc.wantStatus, tc.wantCode)
			if strings.Contains(errEnv.Error.Message, home) || strings.Contains(errEnv.Error.Message, "no-such-secret-dir") {
				t.Fatalf("error message leaked host path: %q", errEnv.Error.Message)
			}
		})
	}

	t.Run("permission denied is 403 and sanitized", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("chmod 0000 does not restrict root or windows")
		}
		locked := filepath.Join(home, "locked-secret-dir")
		if err := os.Mkdir(locked, 0o755); err != nil {
			t.Fatalf("Mkdir: %v", err)
		}
		if err := os.Chmod(locked, 0o000); err != nil {
			t.Fatalf("Chmod: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })

		rec := doWorkspaceReq(t, env.handler, http.MethodGet, "/api/fs/dirs?path="+url.QueryEscape(locked), nil)
		errEnv := assertWorkspaceError(t, rec, http.StatusForbidden, server.ErrCodeForbidden)
		if strings.Contains(errEnv.Error.Message, home) || strings.Contains(errEnv.Error.Message, "locked-secret-dir") {
			t.Fatalf("error message leaked host path: %q", errEnv.Error.Message)
		}
	})
}

func TestFSDirsCreateAndHardening(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	env := newWorkspaceTestEnv(t, workspace.WithUserHomeDir(home))
	filePath := filepath.Join(home, "regular.txt")
	if err := os.WriteFile(filePath, []byte("x"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	t.Run("creates single empty dir and returns 201", func(t *testing.T) {
		rec := doWorkspaceReq(t, env.handler, http.MethodPost, "/api/fs/dirs", map[string]any{
			"parent_path": "~",
			"name":        "new-repo",
		})
		got := decodeBody[createFSDirRespDTO](t, rec, http.StatusCreated)
		wantPath := filepath.Join(home, "new-repo")
		if got.Name != "new-repo" || got.Path != wantPath || got.ParentPath != filepath.Clean(home) || got.IsGitRepo {
			t.Fatalf("unexpected 201 payload: %+v", got)
		}
		if info, err := os.Stat(wantPath); err != nil || !info.IsDir() {
			t.Fatalf("dir not created on disk: err=%v", err)
		}
	})

	t.Run("valid UTF-16 surrogate pair emoji succeeds", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/fs/dirs", strings.NewReader(`{"parent_path":"~","name":"emoji-\ud83d\ude00"}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		env.handler.ServeHTTP(rec, req)
		got := decodeBody[createFSDirRespDTO](t, rec, http.StatusCreated)
		if got.Name != "emoji-😀" {
			t.Fatalf("name = %q, want emoji-😀", got.Name)
		}
	})

	t.Run("conflict on existing directory or file returns 409", func(t *testing.T) {
		for _, dupName := range []string{"new-repo", "regular.txt"} {
			rec := doWorkspaceReq(t, env.handler, http.MethodPost, "/api/fs/dirs", map[string]any{
				"parent_path": home,
				"name":        dupName,
			})
			errEnv := assertWorkspaceError(t, rec, http.StatusConflict, server.ErrCodeConflict)
			if strings.Contains(errEnv.Error.Message, home) {
				t.Fatalf("error message leaked host path: %q", errEnv.Error.Message)
			}
		}
	})

	badRawCases := []struct {
		name       string
		rawBody    string
		wantStatus int
		wantCode   string
	}{
		{"empty body", "", http.StatusBadRequest, server.ErrCodeInvalidInput},
		{"null body", "null", http.StatusBadRequest, server.ErrCodeInvalidInput},
		{"unknown field", `{"parent_path":"~","name":"ok","extra":1}`, http.StatusBadRequest, server.ErrCodeInvalidInput},
		{"trailing token", `{"parent_path":"~","name":"ok"}{}`, http.StatusBadRequest, server.ErrCodeInvalidInput},
		{"missing parent_path", `{"name":"ok"}`, http.StatusBadRequest, server.ErrCodeInvalidInput},
		{"missing name", `{"parent_path":"~"}`, http.StatusBadRequest, server.ErrCodeInvalidInput},
		{"whitespace name", `{"parent_path":"~","name":"   "}`, http.StatusBadRequest, server.ErrCodeInvalidInput},
		{"dotdot name", `{"parent_path":"~","name":".."}`, http.StatusBadRequest, server.ErrCodeInvalidInput},
		{"slash in name", `{"parent_path":"~","name":"a/b"}`, http.StatusBadRequest, server.ErrCodeInvalidInput},
		{"backslash in name", `{"parent_path":"~","name":"a\\b"}`, http.StatusBadRequest, server.ErrCodeInvalidInput},
		{"control char in name", `{"parent_path":"~","name":"a\nb"}`, http.StatusBadRequest, server.ErrCodeInvalidInput},
		{"raw invalid utf8 in name", "{\"parent_path\":\"~\",\"name\":\"a\xffb\"}", http.StatusBadRequest, server.ErrCodeInvalidInput},
		{"lone high surrogate in name", `{"parent_path":"~","name":"a\ud800b"}`, http.StatusBadRequest, server.ErrCodeInvalidInput},
		{"lone low surrogate in name", `{"parent_path":"~","name":"a\udc00b"}`, http.StatusBadRequest, server.ErrCodeInvalidInput},
		{"lone surrogate in parent_path", `{"parent_path":"/tmp/\ud800","name":"ok"}`, http.StatusBadRequest, server.ErrCodeInvalidInput},
		{"newline in parent_path", `{"parent_path":"/tmp/a\nb","name":"ok"}`, http.StatusBadRequest, server.ErrCodeInvalidInput},
		{"over 255 bytes", `{"parent_path":"~","name":"` + strings.Repeat("a", 256) + `"}`, http.StatusBadRequest, server.ErrCodeInvalidInput},
		{"relative parent", `{"parent_path":"rel/dir","name":"ok"}`, http.StatusBadRequest, server.ErrCodeInvalidInput},
		{"file parent", `{"parent_path":` + mustJSON(t, filePath) + `,"name":"ok"}`, http.StatusBadRequest, server.ErrCodeInvalidInput},
		{"missing parent", `{"parent_path":` + mustJSON(t, filepath.Join(home, "no-parent")) + `,"name":"ok"}`, http.StatusNotFound, server.ErrCodeNotFound},
	}

	for _, tc := range badRawCases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/fs/dirs", strings.NewReader(tc.rawBody))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			env.handler.ServeHTTP(rec, req)
			errEnv := assertWorkspaceError(t, rec, tc.wantStatus, tc.wantCode)
			if strings.Contains(errEnv.Error.Message, home) {
				t.Fatalf("error message leaked host path: %q", errEnv.Error.Message)
			}
		})
	}

	t.Run("hardening: cross-site, content-type, 1MiB limit, 405 method", func(t *testing.T) {
		crossSite := httptest.NewRequest(http.MethodPost, "/api/fs/dirs", strings.NewReader(`{"parent_path":"~","name":"x"}`))
		crossSite.Header.Set("Content-Type", "application/json")
		crossSite.Header.Set("Sec-Fetch-Site", "cross-site")
		rec := httptest.NewRecorder()
		env.handler.ServeHTTP(rec, crossSite)
		assertWorkspaceError(t, rec, http.StatusForbidden, server.ErrCodeForbidden)

		badOrigin := httptest.NewRequest(http.MethodPost, "/api/fs/dirs", strings.NewReader(`{"parent_path":"~","name":"x"}`))
		badOrigin.Host = "127.0.0.1:8080"
		badOrigin.Header.Set("Content-Type", "application/json")
		badOrigin.Header.Set("Origin", "https://evil.example")
		rec = httptest.NewRecorder()
		env.handler.ServeHTTP(rec, badOrigin)
		assertWorkspaceError(t, rec, http.StatusForbidden, server.ErrCodeForbidden)

		badCT := httptest.NewRequest(http.MethodPost, "/api/fs/dirs", strings.NewReader(`{"parent_path":"~","name":"x"}`))
		badCT.Header.Set("Content-Type", "text/plain")
		rec = httptest.NewRecorder()
		env.handler.ServeHTTP(rec, badCT)
		assertWorkspaceError(t, rec, http.StatusUnsupportedMediaType, server.ErrCodeUnsupportedMediaType)

		oversized := `{"parent_path":"~","name":"` + strings.Repeat("x", int(server.MaxJSONBodyBytes)+16) + `"}`
		bigReq := httptest.NewRequest(http.MethodPost, "/api/fs/dirs", strings.NewReader(oversized))
		bigReq.Header.Set("Content-Type", "application/json")
		rec = httptest.NewRecorder()
		env.handler.ServeHTTP(rec, bigReq)
		assertWorkspaceError(t, rec, http.StatusRequestEntityTooLarge, server.ErrCodeRequestTooLarge)

		delRec := doWorkspaceReq(t, env.handler, http.MethodDelete, "/api/fs/dirs", nil)
		assertWorkspaceError(t, delRec, http.StatusMethodNotAllowed, server.ErrCodeMethodNotAllowed)
		if delRec.Header().Get("Allow") == "" {
			t.Fatalf("expected Allow header on 405")
		}
	})

	t.Run("read-only parent returns 403 sanitized", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("chmod 0555 does not restrict root or windows")
		}
		roDir := filepath.Join(home, "readonly-parent")
		if err := os.Mkdir(roDir, 0o755); err != nil {
			t.Fatalf("Mkdir: %v", err)
		}
		if err := os.Chmod(roDir, 0o555); err != nil {
			t.Fatalf("Chmod: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(roDir, 0o755) })

		rec := doWorkspaceReq(t, env.handler, http.MethodPost, "/api/fs/dirs", map[string]any{
			"parent_path": roDir,
			"name":        "blocked",
		})
		errEnv := assertWorkspaceError(t, rec, http.StatusForbidden, server.ErrCodeForbidden)
		if strings.Contains(errEnv.Error.Message, home) || strings.Contains(errEnv.Error.Message, "readonly-parent") {
			t.Fatalf("error message leaked host path: %q", errEnv.Error.Message)
		}
	})
}

func TestFSDirsDisabledWithoutWithWorkspace(t *testing.T) {
	t.Parallel()

	rt, err := core.New(core.WithHome(t.TempDir()))
	if err != nil {
		t.Fatalf("core.New: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	srv, err := server.New(rt)
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	t.Cleanup(srv.Close)
	h := srv.Handler()

	assertWorkspaceError(t, doWorkspaceReq(t, h, http.MethodGet, "/api/fs/dirs", nil), http.StatusNotFound, server.ErrCodeNotFound)
	assertWorkspaceError(t, doWorkspaceReq(t, h, http.MethodPost, "/api/fs/dirs", map[string]any{
		"parent_path": "/tmp",
		"name":        "x",
	}), http.StatusNotFound, server.ErrCodeNotFound)
}

func TestFSDirsClosedRuntimeReturns503(t *testing.T) {
	t.Parallel()

	env := newWorkspaceTestEnv(t, workspace.WithUserHomeDir(t.TempDir()))
	if err := env.rt.Close(); err != nil {
		t.Fatalf("rt.Close: %v", err)
	}
	assertWorkspaceError(t, doWorkspaceReq(t, env.handler, http.MethodGet, "/api/fs/dirs", nil), http.StatusServiceUnavailable, server.ErrCodeRuntimeClosed)
	assertWorkspaceError(t, doWorkspaceReq(t, env.handler, http.MethodPost, "/api/fs/dirs", map[string]any{
		"parent_path": "~",
		"name":        "x",
	}), http.StatusServiceUnavailable, server.ErrCodeRuntimeClosed)
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	return string(b)
}
