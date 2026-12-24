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

func doRawJSON(h http.Handler, method, target, rawBody string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, strings.NewReader(rawBody))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestFSDirsBrowseAndShortcuts(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	env := newWorkspaceTestEnv(t, workspace.WithUserHomeDir(home))
	for _, rel := range []string{"Desktop", "Documents", "projects/repo-a/.git", "projects/repo-b", "work/app-1", "lab/exp-1", "extra/pkg-1", "empty-dir", ".secret"} {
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
	projectsAlias := filepath.Join(t.TempDir(), "projects-link")
	desktopRepo := filepath.Join(home, "Desktop", "desk-app")
	for _, d := range []string{deletedRepo, desktopRepo} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("MkdirAll(%s): %v", d, err)
		}
	}
	if err := os.Symlink(filepath.Join(home, "projects"), projectsAlias); err != nil {
		t.Fatalf("Symlink: %v", err)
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
	if infoLower, err := os.Stat(filepath.Join(home, "desktop")); err == nil {
		if infoUpper, err2 := os.Stat(filepath.Join(home, "Desktop")); err2 == nil && os.SameFile(infoLower, infoUpper) {
			bind("desk-lower", filepath.Join(home, "desktop", "desk-app"))
		}
	}
	bind("gone", deletedRepo)
	bind("extra", filepath.Join(home, "extra", "pkg-1"))
	bind("lab", filepath.Join(home, "lab", "exp-1"))
	bind("work", filepath.Join(home, "work", "app-1"))
	bind("repo-b-alias", filepath.Join(projectsAlias, "repo-b"))
	bind("repo-a", filepath.Join(home, "projects", "repo-a"))
	_ = os.RemoveAll(deletedParent)

	t.Run("default browse returns deduped shortcuts and sorted non-hidden dirs", func(t *testing.T) {
		got := decodeBody[fsDirsRespDTO](t, doWorkspaceReq(t, env.handler, http.MethodGet, "/api/fs/dirs", nil), http.StatusOK)
		if got.Path != filepath.Clean(home) || got.HomePath != filepath.Clean(home) {
			t.Fatalf("path/home = (%q, %q), want %q", got.Path, got.HomePath, home)
		}
		// Standard shortcuts (Home, Desktop, Documents) + top 3 recent_parent: projects (count=2 via SameFile), work, lab.
		var gotKinds, gotLabels []string
		for _, sc := range got.Shortcuts {
			gotKinds = append(gotKinds, sc.Kind)
			gotLabels = append(gotLabels, sc.Label)
		}
		if !slices.Equal(gotKinds, []string{"home", "desktop", "documents", "recent_parent", "recent_parent", "recent_parent"}) ||
			!slices.Equal(gotLabels, []string{"Home", "Desktop", "Documents", "projects", "work", "lab"}) {
			t.Fatalf("shortcuts = %+v", got.Shortcuts)
		}
		for _, e := range got.Entries {
			if e.Name == "notes.txt" || e.Name == ".secret" {
				t.Fatalf("unexpected entry %+v", e)
			}
		}
	})

	t.Run("tilde git detection, empty non-null arrays, filters, and empty path", func(t *testing.T) {
		gitGot := decodeBody[fsDirsRespDTO](t, doWorkspaceReq(t, env.handler, http.MethodGet, "/api/fs/dirs?path="+url.QueryEscape("~/projects"), nil), http.StatusOK)
		if len(gitGot.Entries) != 2 || !gitGot.Entries[0].IsGitRepo || !gitGot.Entries[1].IsGitRepo {
			t.Fatalf("expected git repos: %+v", gitGot.Entries)
		}
		emptyRec := doWorkspaceReq(t, env.handler, http.MethodGet, "/api/fs/dirs?path="+url.QueryEscape("~/empty-dir"), nil)
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(emptyRec.Body.Bytes(), &raw); err != nil || string(raw["entries"]) != "[]" || string(raw["shortcuts"]) == "null" {
			t.Fatalf("empty arrays invalid: %s", emptyRec.Body.String())
		}
		emptyPathGot := decodeBody[fsDirsRespDTO](t, doWorkspaceReq(t, env.handler, http.MethodGet, "/api/fs/dirs?path=", nil), http.StatusOK)
		if emptyPathGot.Path != filepath.Clean(home) {
			t.Fatalf("empty ?path= got %q, want %q", emptyPathGot.Path, filepath.Clean(home))
		}
		hidGot := decodeBody[fsDirsRespDTO](t, doWorkspaceReq(t, env.handler, http.MethodGet, "/api/fs/dirs?show_hidden=true&prefix=.SE", nil), http.StatusOK)
		if len(hidGot.Entries) != 1 || hidGot.Entries[0].Name != ".secret" || !hidGot.Entries[0].Hidden {
			t.Fatalf("hidden prefix got %+v", hidGot.Entries)
		}
		truncGot := decodeBody[fsDirsRespDTO](t, doWorkspaceReq(t, env.handler, http.MethodGet, "/api/fs/dirs?limit=2", nil), http.StatusOK)
		if len(truncGot.Entries) != 2 || !truncGot.Truncated {
			t.Fatalf("limit=2 got %+v", truncGot)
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

	for _, tc := range []struct {
		name       string
		target     string
		wantStatus int
		wantCode   string
	}{
		{"duplicate path", "/api/fs/dirs?path=/a&path=/b", http.StatusBadRequest, server.ErrCodeInvalidInput},
		{"duplicate show_hidden", "/api/fs/dirs?show_hidden=true&show_hidden=false", http.StatusBadRequest, server.ErrCodeInvalidInput},
		{"duplicate prefix", "/api/fs/dirs?prefix=a&prefix=b", http.StatusBadRequest, server.ErrCodeInvalidInput},
		{"duplicate limit", "/api/fs/dirs?limit=10&limit=20", http.StatusBadRequest, server.ErrCodeInvalidInput},
		{"duplicate unknown param", "/api/fs/dirs?extra=1&extra=2", http.StatusBadRequest, server.ErrCodeInvalidInput},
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
	} {
		t.Run(tc.name, func(t *testing.T) {
			errEnv := assertWorkspaceError(t, doWorkspaceReq(t, env.handler, http.MethodGet, tc.target, nil), tc.wantStatus, tc.wantCode)
			if strings.Contains(errEnv.Error.Message, home) || strings.Contains(errEnv.Error.Message, "no-such-secret-dir") {
				t.Fatalf("error message leaked host path: %q", errEnv.Error.Message)
			}
		})
	}

	t.Run("permission denied on 0000 and 0400 is 403 and sanitized", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("chmod does not restrict root or windows")
		}
		for _, tc := range []struct {
			name string
			mode os.FileMode
		}{{"locked-0000", 0o000}, {"no-traverse-0400", 0o400}} {
			dir := filepath.Join(home, tc.name)
			if err := os.Mkdir(dir, 0o755); err != nil {
				t.Fatalf("Mkdir: %v", err)
			}
			if err := os.Chmod(dir, tc.mode); err != nil {
				t.Fatalf("Chmod: %v", err)
			}
			t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
			errEnv := assertWorkspaceError(t, doWorkspaceReq(t, env.handler, http.MethodGet, "/api/fs/dirs?path="+url.QueryEscape(dir), nil), http.StatusForbidden, server.ErrCodeForbidden)
			if strings.Contains(errEnv.Error.Message, home) || strings.Contains(errEnv.Error.Message, tc.name) {
				t.Fatalf("error message leaked host path: %q", errEnv.Error.Message)
			}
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

	t.Run("creates dir, accepts valid surrogate pair, and rejects conflicts", func(t *testing.T) {
		got := decodeBody[createFSDirRespDTO](t, doWorkspaceReq(t, env.handler, http.MethodPost, "/api/fs/dirs", map[string]any{"parent_path": "~", "name": "new-repo"}), http.StatusCreated)
		if got.Name != "new-repo" || got.Path != filepath.Join(home, "new-repo") || got.ParentPath != filepath.Clean(home) || got.IsGitRepo {
			t.Fatalf("unexpected 201 payload: %+v", got)
		}
		emojiGot := decodeBody[createFSDirRespDTO](t, doRawJSON(env.handler, http.MethodPost, "/api/fs/dirs", `{"parent_path":"~","name":"emoji-\ud83d\ude00"}`, nil), http.StatusCreated)
		if emojiGot.Name != "emoji-😀" {
			t.Fatalf("emoji name = %q", emojiGot.Name)
		}
		for _, dup := range []string{"new-repo", "regular.txt"} {
			errEnv := assertWorkspaceError(t, doWorkspaceReq(t, env.handler, http.MethodPost, "/api/fs/dirs", map[string]any{"parent_path": home, "name": dup}), http.StatusConflict, server.ErrCodeConflict)
			if strings.Contains(errEnv.Error.Message, home) {
				t.Fatalf("error leaked path: %q", errEnv.Error.Message)
			}
		}
	})

	for _, tc := range []struct {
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
	} {
		t.Run(tc.name, func(t *testing.T) {
			errEnv := assertWorkspaceError(t, doRawJSON(env.handler, http.MethodPost, "/api/fs/dirs", tc.rawBody, nil), tc.wantStatus, tc.wantCode)
			if strings.Contains(errEnv.Error.Message, home) {
				t.Fatalf("error leaked host path: %q", errEnv.Error.Message)
			}
		})
	}

	t.Run("hardening: cross-site, content-type, 1MiB, 405, provider UTF-8", func(t *testing.T) {
		assertWorkspaceError(t, doRawJSON(env.handler, http.MethodPost, "/api/fs/dirs", `{"parent_path":"~","name":"x"}`, map[string]string{"Sec-Fetch-Site": "cross-site"}), http.StatusForbidden, server.ErrCodeForbidden)

		badOrigin := httptest.NewRequest(http.MethodPost, "/api/fs/dirs", strings.NewReader(`{"parent_path":"~","name":"x"}`))
		badOrigin.Host = "127.0.0.1:8080"
		badOrigin.Header.Set("Content-Type", "application/json")
		badOrigin.Header.Set("Origin", "https://evil.example")
		rec := httptest.NewRecorder()
		env.handler.ServeHTTP(rec, badOrigin)
		assertWorkspaceError(t, rec, http.StatusForbidden, server.ErrCodeForbidden)

		assertWorkspaceError(t, doRawJSON(env.handler, http.MethodPost, "/api/fs/dirs", `{"parent_path":"~","name":"x"}`, map[string]string{"Content-Type": "text/plain"}), http.StatusUnsupportedMediaType, server.ErrCodeUnsupportedMediaType)

		oversized := `{"parent_path":"~","name":"` + strings.Repeat("x", int(server.MaxJSONBodyBytes)+16) + `"}`
		assertWorkspaceError(t, doRawJSON(env.handler, http.MethodPost, "/api/fs/dirs", oversized, nil), http.StatusRequestEntityTooLarge, server.ErrCodeRequestTooLarge)

		delRec := doWorkspaceReq(t, env.handler, http.MethodDelete, "/api/fs/dirs", nil)
		assertWorkspaceError(t, delRec, http.StatusMethodNotAllowed, server.ErrCodeMethodNotAllowed)
		if delRec.Header().Get("Allow") == "" {
			t.Fatalf("expected Allow header on 405")
		}

		assertWorkspaceError(t, doRawJSON(env.handler, http.MethodPut, "/api/providers/review", "{\"name\":\"A\xffZ\",\"wire_api\":\"openai-responses\"}", nil), http.StatusBadRequest, server.ErrCodeInvalidInput)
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
		errEnv := assertWorkspaceError(t, doWorkspaceReq(t, env.handler, http.MethodPost, "/api/fs/dirs", map[string]any{"parent_path": roDir, "name": "blocked"}), http.StatusForbidden, server.ErrCodeForbidden)
		if strings.Contains(errEnv.Error.Message, home) || strings.Contains(errEnv.Error.Message, "readonly-parent") {
			t.Fatalf("error leaked path: %q", errEnv.Error.Message)
		}
	})
}

func TestFSDirsDisabledAndClosedRuntime(t *testing.T) {
	t.Parallel()

	t.Run("disabled without WithWorkspace returns 404", func(t *testing.T) {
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
		assertWorkspaceError(t, doWorkspaceReq(t, h, http.MethodPost, "/api/fs/dirs", map[string]any{"parent_path": "/tmp", "name": "x"}), http.StatusNotFound, server.ErrCodeNotFound)
	})

	t.Run("closed runtime returns 503", func(t *testing.T) {
		env := newWorkspaceTestEnv(t, workspace.WithUserHomeDir(t.TempDir()))
		if err := env.rt.Close(); err != nil {
			t.Fatalf("rt.Close: %v", err)
		}
		assertWorkspaceError(t, doWorkspaceReq(t, env.handler, http.MethodGet, "/api/fs/dirs", nil), http.StatusServiceUnavailable, server.ErrCodeRuntimeClosed)
		assertWorkspaceError(t, doWorkspaceReq(t, env.handler, http.MethodPost, "/api/fs/dirs", map[string]any{"parent_path": "~", "name": "x"}), http.StatusServiceUnavailable, server.ErrCodeRuntimeClosed)
	})
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	return string(b)
}
