package workspace_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wax0629/eri/pkg/core/store"
	"github.com/wax0629/eri/pkg/modules/workspace"
)

func TestBrowseHostDirsCoreBehaviors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	home := t.TempDir()
	env := openTestEnv(t, workspace.WithUserHomeDir(home))

	for _, rel := range []string{
		"Alpha-2",
		"alpha",
		"Beta/.git",
		"gamma",
		".hidden-b",
		".Hidden-a",
	} {
		if err := os.MkdirAll(filepath.Join(home, rel), 0o755); err != nil {
			t.Fatalf("MkdirAll(%s): %v", rel, err)
		}
	}
	writeDiskFile(t, home, "gamma/.git", "gitdir: /tmp/worktree\n")
	writeDiskFile(t, home, "plain.txt", "secret content\n")

	externalDir := filepath.Join(t.TempDir(), "linked-repo")
	if err := os.MkdirAll(filepath.Join(externalDir, ".git"), 0o755); err != nil {
		t.Fatalf("MkdirAll external: %v", err)
	}
	if err := os.Symlink(externalDir, filepath.Join(home, "zeta-link")); err != nil {
		t.Fatalf("Symlink dir: %v", err)
	}
	if err := os.Symlink(filepath.Join(home, "plain.txt"), filepath.Join(home, "file-link")); err != nil {
		t.Fatalf("Symlink file: %v", err)
	}
	if err := os.Symlink(filepath.Join(home, "does-not-exist"), filepath.Join(home, "broken-link")); err != nil {
		t.Fatalf("Symlink broken: %v", err)
	}

	t.Run("default empty path lists non-hidden dirs sorted with git and symlink metadata", func(t *testing.T) {
		res, err := env.mgr.BrowseHostDirs(ctx, workspace.BrowseHostDirsRequest{})
		if err != nil {
			t.Fatalf("BrowseHostDirs: %v", err)
		}
		if res.Path != filepath.Clean(home) || res.HomePath != filepath.Clean(home) {
			t.Fatalf("path/home = (%q, %q), want %q", res.Path, res.HomePath, home)
		}
		if res.ParentPath != filepath.Dir(filepath.Clean(home)) {
			t.Fatalf("parent_path = %q, want %q", res.ParentPath, filepath.Dir(filepath.Clean(home)))
		}
		if res.IsGitRepo || res.Truncated {
			t.Fatalf("unexpected flags: is_git_repo=%v truncated=%v", res.IsGitRepo, res.Truncated)
		}

		gotNames := make([]string, len(res.Entries))
		byName := make(map[string]workspace.HostDirEntry, len(res.Entries))
		for i, e := range res.Entries {
			gotNames[i] = e.Name
			byName[e.Name] = e
		}
		wantNames := []string{"alpha", "Alpha-2", "Beta", "gamma", "zeta-link"}
		if !slices.Equal(gotNames, wantNames) {
			t.Fatalf("entries = %v, want %v", gotNames, wantNames)
		}
		if !byName["Beta"].IsGitRepo {
			t.Fatalf("expected Beta (.git dir) to have is_git_repo=true")
		}
		if !byName["gamma"].IsGitRepo {
			t.Fatalf("expected gamma (.git worktree file) to have is_git_repo=true")
		}
		if !byName["zeta-link"].IsSymlink || !byName["zeta-link"].IsGitRepo {
			t.Fatalf("expected zeta-link is_symlink=true is_git_repo=true, got %+v", byName["zeta-link"])
		}
		if byName["alpha"].IsGitRepo || byName["alpha"].Hidden || byName["alpha"].IsSymlink {
			t.Fatalf("unexpected alpha entry flags: %+v", byName["alpha"])
		}
	})

	t.Run("tilde expansion and git detection on browsed directory", func(t *testing.T) {
		res, err := env.mgr.BrowseHostDirs(ctx, workspace.BrowseHostDirsRequest{Path: "~/gamma"})
		if err != nil {
			t.Fatalf("BrowseHostDirs(~/gamma): %v", err)
		}
		if res.Path != filepath.Join(home, "gamma") || !res.IsGitRepo {
			t.Fatalf("got path=%q is_git_repo=%v", res.Path, res.IsGitRepo)
		}
		if res.Entries == nil || len(res.Entries) != 0 {
			t.Fatalf("expected empty non-nil entries, got %#v", res.Entries)
		}
	})

	t.Run("show_hidden places hidden dirs after non-hidden with case-insensitive sort", func(t *testing.T) {
		res, err := env.mgr.BrowseHostDirs(ctx, workspace.BrowseHostDirsRequest{
			Path:       "~",
			ShowHidden: true,
		})
		if err != nil {
			t.Fatalf("BrowseHostDirs(show_hidden): %v", err)
		}
		gotNames := make([]string, len(res.Entries))
		for i, e := range res.Entries {
			gotNames[i] = e.Name
		}
		wantNames := []string{"alpha", "Alpha-2", "Beta", "gamma", "zeta-link", ".Hidden-a", ".hidden-b"}
		if !slices.Equal(gotNames, wantNames) {
			t.Fatalf("entries = %v, want %v", gotNames, wantNames)
		}
		if !res.Entries[5].Hidden || !res.Entries[6].Hidden {
			t.Fatalf("expected hidden=true on dot entries: %+v", res.Entries[5:])
		}
	})

	t.Run("case-insensitive prefix filter", func(t *testing.T) {
		res, err := env.mgr.BrowseHostDirs(ctx, workspace.BrowseHostDirsRequest{
			Path:   home,
			Prefix: "AL",
		})
		if err != nil {
			t.Fatalf("BrowseHostDirs(prefix): %v", err)
		}
		gotNames := make([]string, len(res.Entries))
		for i, e := range res.Entries {
			gotNames[i] = e.Name
		}
		if !slices.Equal(gotNames, []string{"alpha", "Alpha-2"}) {
			t.Fatalf("prefix entries = %v, want [alpha Alpha-2]", gotNames)
		}
	})

	t.Run("limit truncates after sorting", func(t *testing.T) {
		res, err := env.mgr.BrowseHostDirs(ctx, workspace.BrowseHostDirsRequest{
			Path:       home,
			ShowHidden: true,
			Limit:      3,
		})
		if err != nil {
			t.Fatalf("BrowseHostDirs(limit=3): %v", err)
		}
		if !res.Truncated || len(res.Entries) != 3 {
			t.Fatalf("truncated=%v len=%d, want true and 3", res.Truncated, len(res.Entries))
		}
		gotNames := []string{res.Entries[0].Name, res.Entries[1].Name, res.Entries[2].Name}
		if !slices.Equal(gotNames, []string{"alpha", "Alpha-2", "Beta"}) {
			t.Fatalf("truncated entries = %v, want [alpha Alpha-2 Beta]", gotNames)
		}
	})

	t.Run("filesystem root returns empty parent_path", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("unix root path check")
		}
		res, err := env.mgr.BrowseHostDirs(ctx, workspace.BrowseHostDirsRequest{Path: "/", Limit: 5})
		if err != nil {
			t.Fatalf("BrowseHostDirs(/): %v", err)
		}
		if res.Path != "/" || res.ParentPath != "" {
			t.Fatalf("root path/parent = (%q, %q), want (/, empty)", res.Path, res.ParentPath)
		}
	})

	t.Run("unix tilde preserves literal backslash in directory name", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("backslash is a separator on windows")
		}
		bsDir := filepath.Join(home, `foo\bar`)
		if err := os.Mkdir(bsDir, 0o755); err != nil {
			t.Fatalf("Mkdir backslash dir: %v", err)
		}
		t.Cleanup(func() { _ = os.Remove(bsDir) })

		res, err := env.mgr.BrowseHostDirs(ctx, workspace.BrowseHostDirsRequest{Path: `~/foo\bar`})
		if err != nil {
			t.Fatalf("BrowseHostDirs(~/foo\\bar): %v", err)
		}
		if res.Path != bsDir {
			t.Fatalf("path = %q, want %q", res.Path, bsDir)
		}
	})
}

func TestBrowseHostDirsFallbackToCWDWhenHomeUnavailable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix HOME env check")
	}
	t.Setenv("HOME", "")

	env := openTestEnv(t)
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("os.Getwd: %v", err)
	}
	res, err := env.mgr.BrowseHostDirs(context.Background(), workspace.BrowseHostDirsRequest{})
	if err != nil {
		t.Fatalf("BrowseHostDirs fallback: %v", err)
	}
	if res.Path != filepath.Clean(cwd) || res.HomePath != "" {
		t.Fatalf("got path=%q home=%q, want path=%q home=%q", res.Path, res.HomePath, filepath.Clean(cwd), "")
	}
}

func TestBrowseHostDirsErrors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	home := t.TempDir()
	env := openTestEnv(t, workspace.WithUserHomeDir(home))
	filePath := writeDiskFile(t, home, "file.txt", "hello")

	cases := []struct {
		name    string
		req     workspace.BrowseHostDirsRequest
		wantErr error
	}{
		{"relative path", workspace.BrowseHostDirsRequest{Path: "relative/dir"}, workspace.ErrInvalidInput},
		{"other user tilde", workspace.BrowseHostDirsRequest{Path: "~other/dir"}, workspace.ErrInvalidInput},
		{"nul in path", workspace.BrowseHostDirsRequest{Path: filepath.Join(home, "bad\x00dir")}, workspace.ErrInvalidInput},
		{"newline in path", workspace.BrowseHostDirsRequest{Path: filepath.Join(home, "bad\ndir")}, workspace.ErrInvalidInput},
		{"cr in path", workspace.BrowseHostDirsRequest{Path: filepath.Join(home, "bad\rdir")}, workspace.ErrInvalidInput},
		{"invalid utf8 in path", workspace.BrowseHostDirsRequest{Path: filepath.Join(home, string([]byte{0xff, 0xfe}))}, workspace.ErrInvalidInput},
		{"nul in prefix", workspace.BrowseHostDirsRequest{Path: home, Prefix: "a\x00b"}, workspace.ErrInvalidInput},
		{"invalid utf8 in prefix", workspace.BrowseHostDirsRequest{Path: home, Prefix: string([]byte{0xff})}, workspace.ErrInvalidInput},
		{"negative limit", workspace.BrowseHostDirsRequest{Path: home, Limit: -1}, workspace.ErrInvalidInput},
		{"over max limit", workspace.BrowseHostDirsRequest{Path: home, Limit: workspace.MaxBrowseDirsLimit + 1}, workspace.ErrInvalidInput},
		{"not found", workspace.BrowseHostDirsRequest{Path: filepath.Join(home, "missing")}, workspace.ErrFileNotFound},
		{"regular file", workspace.BrowseHostDirsRequest{Path: filePath}, workspace.ErrNotDirectory},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := env.mgr.BrowseHostDirs(ctx, tc.req)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("BrowseHostDirs(%+v) err = %v, want %v", tc.req, err, tc.wantErr)
			}
		})
	}

	t.Run("file as parent", func(t *testing.T) {
		_, err := env.mgr.BrowseHostDirs(ctx, workspace.BrowseHostDirsRequest{Path: filepath.Join(filePath, "child")})
		if runtime.GOOS == "windows" {
			if !errors.Is(err, workspace.ErrFileNotFound) && !errors.Is(err, workspace.ErrNotDirectory) {
				t.Fatalf("err = %v, want ErrFileNotFound or ErrNotDirectory", err)
			}
			return
		}
		if !errors.Is(err, workspace.ErrNotDirectory) {
			t.Fatalf("err = %v, want ErrNotDirectory", err)
		}
	})

	t.Run("permission denied on unreadable directory", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("chmod 0000 does not restrict root or windows")
		}
		lockedDir := filepath.Join(home, "locked")
		if err := os.Mkdir(lockedDir, 0o755); err != nil {
			t.Fatalf("Mkdir: %v", err)
		}
		if err := os.Chmod(lockedDir, 0o000); err != nil {
			t.Fatalf("Chmod: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(lockedDir, 0o755) })

		_, err := env.mgr.BrowseHostDirs(ctx, workspace.BrowseHostDirsRequest{Path: lockedDir})
		if !errors.Is(err, workspace.ErrPermissionDenied) {
			t.Fatalf("err = %v, want ErrPermissionDenied", err)
		}
	})
}

func TestCreateHostDir(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	home := t.TempDir()
	env := openTestEnv(t, workspace.WithUserHomeDir(home))
	existingDir := filepath.Join(home, "existing")
	if err := os.Mkdir(existingDir, 0o755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	existingFile := writeDiskFile(t, home, "existing-file", "x")
	if err := os.Symlink(filepath.Join(home, "nowhere"), filepath.Join(home, "dangling-link")); err != nil {
		t.Fatalf("Symlink: %v", err)
	}

	t.Run("creates single directory with tilde parent", func(t *testing.T) {
		res, err := env.mgr.CreateHostDir(ctx, workspace.CreateHostDirRequest{
			ParentPath: "~",
			Name:       "My New Repo",
		})
		if err != nil {
			t.Fatalf("CreateHostDir: %v", err)
		}
		wantPath := filepath.Join(home, "My New Repo")
		if res.Name != "My New Repo" || res.Path != wantPath || res.ParentPath != filepath.Clean(home) || res.IsGitRepo {
			t.Fatalf("unexpected result: %+v", res)
		}
		info, err := os.Stat(wantPath)
		if err != nil || !info.IsDir() {
			t.Fatalf("created dir stat err=%v info=%v", err, info)
		}
	})

	t.Run("accepts 255-byte name", func(t *testing.T) {
		name := strings.Repeat("a", 255)
		res, err := env.mgr.CreateHostDir(ctx, workspace.CreateHostDirRequest{
			ParentPath: home,
			Name:       name,
		})
		if err != nil {
			t.Fatalf("CreateHostDir(255 bytes): %v", err)
		}
		if res.Name != name {
			t.Fatalf("name len = %d, want 255", len(res.Name))
		}
	})

	errCases := []struct {
		name    string
		req     workspace.CreateHostDirRequest
		wantErr error
	}{
		{"empty name", workspace.CreateHostDirRequest{ParentPath: home, Name: ""}, workspace.ErrInvalidInput},
		{"whitespace name", workspace.CreateHostDirRequest{ParentPath: home, Name: "   \t "}, workspace.ErrInvalidInput},
		{"dot", workspace.CreateHostDirRequest{ParentPath: home, Name: "."}, workspace.ErrInvalidInput},
		{"dotdot", workspace.CreateHostDirRequest{ParentPath: home, Name: ".."}, workspace.ErrInvalidInput},
		{"forward slash", workspace.CreateHostDirRequest{ParentPath: home, Name: "a/b"}, workspace.ErrInvalidInput},
		{"backslash", workspace.CreateHostDirRequest{ParentPath: home, Name: `a\b`}, workspace.ErrInvalidInput},
		{"nul byte", workspace.CreateHostDirRequest{ParentPath: home, Name: "a\x00b"}, workspace.ErrInvalidInput},
		{"newline", workspace.CreateHostDirRequest{ParentPath: home, Name: "a\nb"}, workspace.ErrInvalidInput},
		{"del control", workspace.CreateHostDirRequest{ParentPath: home, Name: "a\x7fb"}, workspace.ErrInvalidInput},
		{"invalid utf8", workspace.CreateHostDirRequest{ParentPath: home, Name: string([]byte{0xff, 0xfe})}, workspace.ErrInvalidInput},
		{"over 255 bytes", workspace.CreateHostDirRequest{ParentPath: home, Name: strings.Repeat("a", 256)}, workspace.ErrInvalidInput},
		{"empty parent", workspace.CreateHostDirRequest{ParentPath: "", Name: "ok"}, workspace.ErrInvalidInput},
		{"relative parent", workspace.CreateHostDirRequest{ParentPath: "rel/parent", Name: "ok"}, workspace.ErrInvalidInput},
		{"nul in parent", workspace.CreateHostDirRequest{ParentPath: filepath.Join(home, "x\x00y"), Name: "ok"}, workspace.ErrInvalidInput},
		{"newline in parent", workspace.CreateHostDirRequest{ParentPath: filepath.Join(home, "x\ny"), Name: "ok"}, workspace.ErrInvalidInput},
		{"invalid utf8 parent", workspace.CreateHostDirRequest{ParentPath: filepath.Join(home, string([]byte{0xff})), Name: "ok"}, workspace.ErrInvalidInput},
		{"non-existent parent forbids recursive mkdir", workspace.CreateHostDirRequest{ParentPath: filepath.Join(home, "no-such-parent"), Name: "ok"}, workspace.ErrFileNotFound},
		{"file parent", workspace.CreateHostDirRequest{ParentPath: existingFile, Name: "ok"}, workspace.ErrNotDirectory},
		{"existing directory conflict", workspace.CreateHostDirRequest{ParentPath: home, Name: "existing"}, workspace.ErrAlreadyExists},
		{"existing file conflict", workspace.CreateHostDirRequest{ParentPath: home, Name: "existing-file"}, workspace.ErrAlreadyExists},
		{"existing symlink conflict", workspace.CreateHostDirRequest{ParentPath: home, Name: "dangling-link"}, workspace.ErrAlreadyExists},
	}

	for _, tc := range errCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := env.mgr.CreateHostDir(ctx, tc.req)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("CreateHostDir(%+v) err = %v, want %v", tc.req, err, tc.wantErr)
			}
		})
	}

	if _, err := os.Stat(filepath.Join(home, "no-such-parent")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("non-existent parent must not be created recursively")
	}

	t.Run("permission denied on read-only parent", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("chmod 0555 does not restrict root or windows")
		}
		roDir := filepath.Join(home, "readonly")
		if err := os.Mkdir(roDir, 0o755); err != nil {
			t.Fatalf("Mkdir: %v", err)
		}
		if err := os.Chmod(roDir, 0o555); err != nil {
			t.Fatalf("Chmod: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(roDir, 0o755) })

		_, err := env.mgr.CreateHostDir(ctx, workspace.CreateHostDirRequest{ParentPath: roDir, Name: "child"})
		if !errors.Is(err, workspace.ErrPermissionDenied) {
			t.Fatalf("err = %v, want ErrPermissionDenied", err)
		}
	})
}

func TestListProjectBindingsOrder(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := openTestEnv(t)

	empty, err := env.mgr.ListProjectBindings(ctx)
	if err != nil {
		t.Fatalf("ListProjectBindings(empty): %v", err)
	}
	if empty == nil || len(empty) != 0 {
		t.Fatalf("expected non-nil empty slice, got %#v", empty)
	}

	p1, err := env.store.CreateProject(ctx, store.Project{Name: "p1"})
	if err != nil {
		t.Fatalf("CreateProject p1: %v", err)
	}
	p2, err := env.store.CreateProject(ctx, store.Project{Name: "p2"})
	if err != nil {
		t.Fatalf("CreateProject p2: %v", err)
	}
	d1, d2 := t.TempDir(), t.TempDir()
	if _, err := env.mgr.BindProjectDir(ctx, p1.ID, d1); err != nil {
		t.Fatalf("BindProjectDir p1: %v", err)
	}
	time.Sleep(5 * time.Millisecond)
	if _, err := env.mgr.BindProjectDir(ctx, p2.ID, d2); err != nil {
		t.Fatalf("BindProjectDir p2: %v", err)
	}

	got, err := env.mgr.ListProjectBindings(ctx)
	if err != nil {
		t.Fatalf("ListProjectBindings: %v", err)
	}
	if len(got) != 2 || got[0].ProjectID != p2.ID || got[1].ProjectID != p1.ID {
		t.Fatalf("unexpected bindings order: %+v", got)
	}
}
