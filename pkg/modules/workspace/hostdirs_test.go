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

func mustMkdirAll(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatalf("MkdirAll(%s): %v", path, err)
	}
}

func entryNames(entries []workspace.HostDirEntry) []string {
	out := make([]string, len(entries))
	for i, e := range entries {
		out[i] = e.Name
	}
	return out
}

func TestBrowseHostDirsCoreBehaviors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	home := t.TempDir()
	env := openTestEnv(t, workspace.WithUserHomeDir(home))
	for _, rel := range []string{"Alpha-2", "alpha", "Beta/.git", "gamma", ".hidden-b", ".Hidden-a"} {
		mustMkdirAll(t, filepath.Join(home, rel))
	}
	writeDiskFile(t, home, "gamma/.git", "gitdir: /tmp/worktree\n")
	writeDiskFile(t, home, "plain.txt", "secret content\n")

	externalDir := filepath.Join(t.TempDir(), "linked-repo")
	mustMkdirAll(t, filepath.Join(externalDir, ".git"))
	mustSymlink(t, externalDir, filepath.Join(home, "zeta-link"))
	mustSymlink(t, filepath.Join(home, "plain.txt"), filepath.Join(home, "file-link"))
	mustSymlink(t, filepath.Join(home, "does-not-exist"), filepath.Join(home, "broken-link"))

	t.Run("default listing sort, git, and symlink metadata", func(t *testing.T) {
		res, err := env.mgr.BrowseHostDirs(ctx, workspace.BrowseHostDirsRequest{})
		if err != nil {
			t.Fatalf("BrowseHostDirs: %v", err)
		}
		if res.Path != filepath.Clean(home) || res.HomePath != filepath.Clean(home) || res.ParentPath != filepath.Dir(filepath.Clean(home)) || res.IsGitRepo || res.Truncated {
			t.Fatalf("unexpected header: %+v", res)
		}
		want := []string{"alpha", "Alpha-2", "Beta", "gamma", "zeta-link"}
		if got := entryNames(res.Entries); !slices.Equal(got, want) {
			t.Fatalf("entries = %v, want %v", got, want)
		}
		byName := make(map[string]workspace.HostDirEntry, len(res.Entries))
		for _, e := range res.Entries {
			byName[e.Name] = e
		}
		if !byName["Beta"].IsGitRepo || !byName["gamma"].IsGitRepo || !byName["zeta-link"].IsSymlink || !byName["zeta-link"].IsGitRepo || byName["alpha"].IsGitRepo {
			t.Fatalf("unexpected metadata: %+v", byName)
		}
	})

	t.Run("tilde expansion, show_hidden, prefix, limit, and root", func(t *testing.T) {
		res, err := env.mgr.BrowseHostDirs(ctx, workspace.BrowseHostDirsRequest{Path: "~/gamma"})
		if err != nil || res.Path != filepath.Join(home, "gamma") || !res.IsGitRepo || res.Entries == nil || len(res.Entries) != 0 {
			t.Fatalf("~/gamma got (%+v, %v)", res, err)
		}
		hiddenRes, err := env.mgr.BrowseHostDirs(ctx, workspace.BrowseHostDirsRequest{Path: "~", ShowHidden: true})
		if err != nil || !slices.Equal(entryNames(hiddenRes.Entries), []string{"alpha", "Alpha-2", "Beta", "gamma", "zeta-link", ".Hidden-a", ".hidden-b"}) {
			t.Fatalf("show_hidden got (%v, %v)", entryNames(hiddenRes.Entries), err)
		}
		prefRes, err := env.mgr.BrowseHostDirs(ctx, workspace.BrowseHostDirsRequest{Path: home, Prefix: "AL"})
		if err != nil || !slices.Equal(entryNames(prefRes.Entries), []string{"alpha", "Alpha-2"}) {
			t.Fatalf("prefix got (%v, %v)", entryNames(prefRes.Entries), err)
		}
		limRes, err := env.mgr.BrowseHostDirs(ctx, workspace.BrowseHostDirsRequest{Path: home, ShowHidden: true, Limit: 3})
		if err != nil || !limRes.Truncated || !slices.Equal(entryNames(limRes.Entries), []string{"alpha", "Alpha-2", "Beta"}) {
			t.Fatalf("limit got (%+v, %v)", limRes, err)
		}
		if runtime.GOOS != "windows" {
			rootRes, err := env.mgr.BrowseHostDirs(ctx, workspace.BrowseHostDirsRequest{Path: "/", Limit: 5})
			if err != nil || rootRes.Path != "/" || rootRes.ParentPath != "" {
				t.Fatalf("root got (%+v, %v)", rootRes, err)
			}
		}
	})

	t.Run("unix backslash preserved and newline dir skipped", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("unix filename semantics")
		}
		bsDir := filepath.Join(home, `foo\bar`)
		nlDir := filepath.Join(home, "bad\nname")
		mustMkdirAll(t, bsDir)
		mustMkdirAll(t, nlDir)
		t.Cleanup(func() { _ = os.Remove(bsDir); _ = os.Remove(nlDir) })

		res, err := env.mgr.BrowseHostDirs(ctx, workspace.BrowseHostDirsRequest{Path: `~/foo\bar`})
		if err != nil || res.Path != bsDir {
			t.Fatalf("backslash tilde got (%+v, %v)", res, err)
		}
		listRes, err := env.mgr.BrowseHostDirs(ctx, workspace.BrowseHostDirsRequest{Path: home, ShowHidden: true})
		if err != nil {
			t.Fatalf("BrowseHostDirs: %v", err)
		}
		if slices.Contains(entryNames(listRes.Entries), "bad\nname") {
			t.Fatalf("newline directory must be filtered out: %v", entryNames(listRes.Entries))
		}
	})
}

func TestBrowseAndCreateHostDirDotDotOSSemantics(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	home := t.TempDir()
	env := openTestEnv(t, workspace.WithUserHomeDir(home))
	realParent := filepath.Join(home, "real")
	realSub := filepath.Join(realParent, "sub")
	mustMkdirAll(t, realSub)
	writeDiskFile(t, home, "file", "x")
	mustSymlink(t, realSub, filepath.Join(home, "alias"))

	realParentInfo, err := os.Stat(realParent)
	if err != nil {
		t.Fatalf("Stat realParent: %v", err)
	}

	for _, rawParent := range []string{home + "/alias/..", "~/alias/.."} {
		t.Run("symlink dotdot "+rawParent, func(t *testing.T) {
			browseRes, err := env.mgr.BrowseHostDirs(ctx, workspace.BrowseHostDirsRequest{Path: rawParent})
			if err != nil {
				t.Fatalf("BrowseHostDirs(%q): %v", rawParent, err)
			}
			gotInfo, err := os.Stat(browseRes.Path)
			if err != nil || !os.SameFile(gotInfo, realParentInfo) {
				t.Fatalf("browse path %q did not resolve to H/real (%q)", browseRes.Path, realParent)
			}

			name := "created-" + strings.ReplaceAll(strings.TrimPrefix(rawParent, home), "/", "_")
			createRes, err := env.mgr.CreateHostDir(ctx, workspace.CreateHostDirRequest{ParentPath: rawParent, Name: name})
			if err != nil {
				t.Fatalf("CreateHostDir(%q): %v", rawParent, err)
			}
			parentInfo, err := os.Stat(createRes.ParentPath)
			if err != nil || !os.SameFile(parentInfo, realParentInfo) {
				t.Fatalf("created parent %q != H/real", createRes.ParentPath)
			}
			if _, err := os.Stat(filepath.Join(home, name)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("dir must not be created directly under H")
			}
		})
	}

	for _, tc := range []struct {
		name    string
		raw     string
		wantErr error
	}{
		{"missing dotdot", home + "/missing/..", workspace.ErrFileNotFound},
		{"file dotdot", home + "/file/..", workspace.ErrNotDirectory},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := env.mgr.BrowseHostDirs(ctx, workspace.BrowseHostDirsRequest{Path: tc.raw}); !errors.Is(err, tc.wantErr) {
				t.Fatalf("BrowseHostDirs(%q) err = %v, want %v", tc.raw, err, tc.wantErr)
			}
			if _, err := env.mgr.CreateHostDir(ctx, workspace.CreateHostDirRequest{ParentPath: tc.raw, Name: "should-not-exist"}); !errors.Is(err, tc.wantErr) {
				t.Fatalf("CreateHostDir(%q) err = %v, want %v", tc.raw, err, tc.wantErr)
			}
			if _, err := os.Stat(filepath.Join(home, "should-not-exist")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("invalid dotdot path must not create dir in H")
			}
		})
	}
}

func TestBrowseHostDirsPermissionAndSymlinkFiltering(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("unix non-root permission bit checks")
	}
	ctx := context.Background()

	root := t.TempDir()
	env := openTestEnv(t, workspace.WithUserHomeDir(root))

	d0000 := filepath.Join(root, "target-0000")
	d0400 := filepath.Join(root, "target-0400")
	d0100 := filepath.Join(root, "target-0100")
	ancestor := filepath.Join(root, "ancestor-locked")
	child := filepath.Join(ancestor, "nested")
	browseDir := filepath.Join(root, "browse")
	for _, p := range []string{d0000, d0400, d0100, child, filepath.Join(browseDir, "z-open")} {
		mustMkdirAll(t, p)
	}
	mustSymlink(t, d0000, filepath.Join(browseDir, "a-link-0000"))
	mustSymlink(t, d0400, filepath.Join(browseDir, "b-link-0400"))
	mustSymlink(t, d0100, filepath.Join(browseDir, "c-link-0100"))
	mustSymlink(t, child, filepath.Join(browseDir, "d-link-ancestor"))

	for _, p := range []struct {
		dir  string
		mode os.FileMode
	}{{d0000, 0o000}, {d0400, 0o400}, {d0100, 0o100}, {ancestor, 0o000}} {
		if err := os.Chmod(p.dir, p.mode); err != nil {
			t.Fatalf("Chmod(%s): %v", p.dir, err)
		}
		dir := p.dir
		t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	}

	res, err := env.mgr.BrowseHostDirs(ctx, workspace.BrowseHostDirsRequest{Path: browseDir, Limit: 1})
	if err != nil {
		t.Fatalf("BrowseHostDirs: %v", err)
	}
	if res.Truncated || !slices.Equal(entryNames(res.Entries), []string{"z-open"}) {
		t.Fatalf("inaccessible symlinks must not crowd out z-open: truncated=%v entries=%v", res.Truncated, entryNames(res.Entries))
	}

	for _, target := range []string{d0000, d0400, d0100, child} {
		if _, err := env.mgr.BrowseHostDirs(ctx, workspace.BrowseHostDirsRequest{Path: target}); !errors.Is(err, workspace.ErrPermissionDenied) {
			t.Fatalf("BrowseHostDirs(%s) err = %v, want ErrPermissionDenied", target, err)
		}
	}
}

func TestBrowseHostDirsHomeFallbackAndRelativeHomeRejected(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix HOME env check")
	}
	ctx := context.Background()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("os.Getwd: %v", err)
	}

	t.Run("empty HOME falls back to absolute cwd", func(t *testing.T) {
		t.Setenv("HOME", "")
		env := openTestEnv(t)
		res, err := env.mgr.BrowseHostDirs(ctx, workspace.BrowseHostDirsRequest{})
		if err != nil || res.Path != filepath.Clean(cwd) || res.HomePath != "" {
			t.Fatalf("got (%+v, %v), want path=%q home=\"\"", res, err, filepath.Clean(cwd))
		}
	})

	t.Run("relative HOME falls back for default browse and rejects explicit tilde", func(t *testing.T) {
		relDir := t.TempDir()
		t.Chdir(relDir)
		mustMkdirAll(t, filepath.Join(relDir, "relative-home"))
		t.Setenv("HOME", "relative-home")

		env := openTestEnv(t)
		res, err := env.mgr.BrowseHostDirs(ctx, workspace.BrowseHostDirsRequest{})
		if err != nil || !filepath.IsAbs(res.Path) || res.HomePath != "" {
			t.Fatalf("default browse with relative HOME got (%+v, %v)", res, err)
		}
		if _, err := env.mgr.BrowseHostDirs(ctx, workspace.BrowseHostDirsRequest{Path: "~"}); !errors.Is(err, workspace.ErrInvalidInput) {
			t.Fatalf("BrowseHostDirs(~) err = %v, want ErrInvalidInput", err)
		}
		if _, err := env.mgr.CreateHostDir(ctx, workspace.CreateHostDirRequest{ParentPath: "~", Name: "leak"}); !errors.Is(err, workspace.ErrInvalidInput) {
			t.Fatalf("CreateHostDir(~) err = %v, want ErrInvalidInput", err)
		}
		if _, err := os.Stat(filepath.Join(relDir, "relative-home", "leak")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("relative HOME must not allow mkdir")
		}
	})
}

func TestBrowseHostDirsErrors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	home := t.TempDir()
	env := openTestEnv(t, workspace.WithUserHomeDir(home))
	filePath := writeDiskFile(t, home, "file.txt", "hello")

	for _, tc := range []struct {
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
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := env.mgr.BrowseHostDirs(ctx, tc.req); !errors.Is(err, tc.wantErr) {
				t.Fatalf("BrowseHostDirs(%+v) err = %v, want %v", tc.req, err, tc.wantErr)
			}
		})
	}

	t.Run("file as parent", func(t *testing.T) {
		_, err := env.mgr.BrowseHostDirs(ctx, workspace.BrowseHostDirsRequest{Path: filepath.Join(filePath, "child")})
		if runtime.GOOS == "windows" {
			if !errors.Is(err, workspace.ErrFileNotFound) && !errors.Is(err, workspace.ErrNotDirectory) {
				t.Fatalf("err = %v", err)
			}
			return
		}
		if !errors.Is(err, workspace.ErrNotDirectory) {
			t.Fatalf("err = %v, want ErrNotDirectory", err)
		}
	})
}

func TestCreateHostDir(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	home := t.TempDir()
	env := openTestEnv(t, workspace.WithUserHomeDir(home))
	mustMkdirAll(t, filepath.Join(home, "existing"))
	existingFile := writeDiskFile(t, home, "existing-file", "x")
	mustSymlink(t, filepath.Join(home, "nowhere"), filepath.Join(home, "dangling-link"))

	t.Run("creates single directory with tilde parent and 255-byte name", func(t *testing.T) {
		res, err := env.mgr.CreateHostDir(ctx, workspace.CreateHostDirRequest{ParentPath: "~", Name: "My New Repo"})
		if err != nil || res.Name != "My New Repo" || res.Path != filepath.Join(home, "My New Repo") || res.ParentPath != filepath.Clean(home) || res.IsGitRepo {
			t.Fatalf("CreateHostDir got (%+v, %v)", res, err)
		}
		name255 := strings.Repeat("a", 255)
		if res2, err := env.mgr.CreateHostDir(ctx, workspace.CreateHostDirRequest{ParentPath: home, Name: name255}); err != nil || res2.Name != name255 {
			t.Fatalf("CreateHostDir(255B) got (%+v, %v)", res2, err)
		}
	})

	for _, tc := range []struct {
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
		{"non-existent parent", workspace.CreateHostDirRequest{ParentPath: filepath.Join(home, "no-such-parent"), Name: "ok"}, workspace.ErrFileNotFound},
		{"file parent", workspace.CreateHostDirRequest{ParentPath: existingFile, Name: "ok"}, workspace.ErrNotDirectory},
		{"existing dir", workspace.CreateHostDirRequest{ParentPath: home, Name: "existing"}, workspace.ErrAlreadyExists},
		{"existing file", workspace.CreateHostDirRequest{ParentPath: home, Name: "existing-file"}, workspace.ErrAlreadyExists},
		{"existing symlink", workspace.CreateHostDirRequest{ParentPath: home, Name: "dangling-link"}, workspace.ErrAlreadyExists},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := env.mgr.CreateHostDir(ctx, tc.req); !errors.Is(err, tc.wantErr) {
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
		mustMkdirAll(t, roDir)
		if err := os.Chmod(roDir, 0o555); err != nil {
			t.Fatalf("Chmod: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(roDir, 0o755) })
		if _, err := env.mgr.CreateHostDir(ctx, workspace.CreateHostDirRequest{ParentPath: roDir, Name: "child"}); !errors.Is(err, workspace.ErrPermissionDenied) {
			t.Fatalf("err = %v, want ErrPermissionDenied", err)
		}
	})
}

func TestListProjectBindingsOrder(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := openTestEnv(t)

	empty, err := env.mgr.ListProjectBindings(ctx)
	if err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("empty got (%#v, %v)", empty, err)
	}
	p1, err := env.store.CreateProject(ctx, store.Project{Name: "p1"})
	if err != nil {
		t.Fatalf("CreateProject p1: %v", err)
	}
	p2, err := env.store.CreateProject(ctx, store.Project{Name: "p2"})
	if err != nil {
		t.Fatalf("CreateProject p2: %v", err)
	}
	if _, err := env.mgr.BindProjectDir(ctx, p1.ID, t.TempDir()); err != nil {
		t.Fatalf("BindProjectDir p1: %v", err)
	}
	time.Sleep(5 * time.Millisecond)
	if _, err := env.mgr.BindProjectDir(ctx, p2.ID, t.TempDir()); err != nil {
		t.Fatalf("BindProjectDir p2: %v", err)
	}
	got, err := env.mgr.ListProjectBindings(ctx)
	if err != nil || len(got) != 2 || got[0].ProjectID != p2.ID || got[1].ProjectID != p1.ID {
		t.Fatalf("unexpected bindings order: (%+v, %v)", got, err)
	}
}
