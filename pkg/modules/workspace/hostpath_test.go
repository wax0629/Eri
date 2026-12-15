package workspace_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/wax0629/eri/pkg/core/store"
	"github.com/wax0629/eri/pkg/modules/workspace"
)

func TestManagerOptions_ScratchRootAndUserHomeDirValidation(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "state.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	for name, opt := range map[string]workspace.ManagerOption{
		"scratch_empty":    workspace.WithScratchRoot(""),
		"scratch_relative": workspace.WithScratchRoot("relative/scratch"),
		"scratch_nul":      workspace.WithScratchRoot("/tmp/a\x00b"),
		"home_blank":       workspace.WithUserHomeDir("   "),
		"home_relative":    workspace.WithUserHomeDir("home"),
	} {
		if _, err := workspace.NewManager(st, opt); !errors.Is(err, workspace.ErrInvalidConfig) {
			t.Fatalf("%s: NewManager = %v, want ErrInvalidConfig", name, err)
		}
	}
}

// TestHostPath_UnboundSessionUsesScratchDirectory verifies #148: sessions without any bound directory get an
// automatic scratch working directory so relative tool paths work out of the box.
func TestHostPath_UnboundSessionUsesScratchDirectory(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	scratchRoot := filepath.Join(t.TempDir(), "scratch")
	env := openTestEnv(t, workspace.WithScratchRoot(scratchRoot))
	_, sess := createProjectAndSession(t, env.store)
	standalone, err := env.store.CreateSession(ctx, store.Session{Title: "pure-chat"})
	if err != nil {
		t.Fatalf("CreateSession standalone: %v", err)
	}

	for _, sid := range []string{sess.ID, standalone.ID} {
		// Inspect before first use reports the (not yet created) scratch directory without blocking.
		st, err := env.mgr.InspectSessionWorkspace(ctx, sid)
		wantDir := filepath.Join(scratchRoot, sid)
		if err != nil || st.Bound || st.Source != workspace.ScopeScratch || st.RootPath != wantDir || st.DirReady || st.BlockingReason != "" || !st.Trusted {
			t.Fatalf("InspectSessionWorkspace(%s) before use = (%+v, %v)", sid, st, err)
		}

		w, err := env.mgr.WritePath(ctx, workspace.WriteFileRequest{SessionID: sid, Path: "notes/todo.md", Content: "- item\n"})
		if err != nil {
			t.Fatalf("WritePath scratch relative: %v", err)
		}
		if !w.Created || w.RelPath != "notes/todo.md" || w.ResolvedTarget != "workspace:notes/todo.md" {
			t.Fatalf("WritePath result = %+v", w)
		}
		if got := readDiskFile(t, filepath.Join(wantDir, "notes", "todo.md")); got != "- item\n" {
			t.Fatalf("scratch file content = %q", got)
		}
		info, err := os.Stat(wantDir)
		if err != nil || !info.IsDir() {
			t.Fatalf("scratch dir stat = (%v, %v)", info, err)
		}
		if runtime.GOOS != "windows" && info.Mode().Perm() != 0o700 {
			t.Fatalf("scratch dir perm = %v, want 0700", info.Mode().Perm())
		}

		r, err := env.mgr.ReadPath(ctx, workspace.ReadFileRequest{SessionID: sid, Path: "./notes/../notes/todo.md"})
		if err != nil || r.Content != "- item\n" || r.RelPath != "notes/todo.md" {
			t.Fatalf("ReadPath scratch = (%+v, %v)", r, err)
		}

		resolved, err := env.mgr.ResolveSessionWorkspace(ctx, sid)
		if err != nil || resolved.Source != workspace.ScopeScratch || resolved.RootPath != wantDir || resolved.Dedicated {
			t.Fatalf("ResolveSessionWorkspace scratch = (%+v, %v)", resolved, err)
		}
		st, err = env.mgr.InspectSessionWorkspace(ctx, sid)
		if err != nil || !st.DirReady {
			t.Fatalf("InspectSessionWorkspace after use = (%+v, %v)", st, err)
		}

		// The confined Files API browses the scratch directory as well.
		list, err := env.mgr.ListDir(ctx, workspace.ListDirRequest{SessionID: sid, Recursive: true})
		if err != nil || len(list.Entries) != 2 {
			t.Fatalf("ListDir scratch = (%+v, %v)", list, err)
		}
	}
}

// TestHostPath_AbsoluteRelativeEscapeAndHomePathsAreUnfenced verifies #148 pi-aligned tool path semantics.
func TestHostPath_AbsoluteRelativeEscapeAndHomePathsAreUnfenced(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	parent := t.TempDir()
	homeDir := filepath.Join(parent, "home")
	projDir := filepath.Join(parent, "proj")
	outsideDir := filepath.Join(parent, "outside")
	for _, d := range []string{homeDir, projDir, outsideDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatalf("MkdirAll(%s): %v", d, err)
		}
	}
	env := openTestEnv(t, workspace.WithUserHomeDir(homeDir))
	proj, sess := createProjectAndSession(t, env.store)
	// Untrusted binding: trust must not matter for file access.
	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, projDir); err != nil {
		t.Fatalf("BindProjectDir: %v", err)
	}
	outsideFile := writeDiskFile(t, outsideDir, "data.txt", "outside\n")

	// 1. Absolute path outside the workspace: read, edit with version lock, and conflict without overwrite.
	r, err := env.mgr.ReadPath(ctx, workspace.ReadFileRequest{SessionID: sess.ID, Path: outsideFile})
	if err != nil || r.Content != "outside\n" || r.RelPath != outsideFile || r.ResolvedTarget != workspace.FileTargetPrefix+outsideFile {
		t.Fatalf("ReadPath absolute = (%+v, %v)", r, err)
	}
	ed, err := env.mgr.EditPath(ctx, workspace.EditFileRequest{SessionID: sess.ID, Path: outsideFile, OldText: "outside", NewText: "edited", ExpectedVersion: r.Version})
	if err != nil || ed.Replacements != 1 || !strings.Contains(ed.Diff.Patch, "+edited") {
		t.Fatalf("EditPath absolute = (%+v, %v)", ed, err)
	}
	if _, err := env.mgr.WritePath(ctx, workspace.WriteFileRequest{SessionID: sess.ID, Path: outsideFile, Content: "clobber\n", ExpectedVersion: r.Version}); !errors.Is(err, workspace.ErrVersionConflict) {
		t.Fatalf("WritePath stale version = %v, want ErrVersionConflict", err)
	}
	if got := readDiskFile(t, outsideFile); got != "edited\n" {
		t.Fatalf("outside file = %q, want edited (no silent overwrite)", got)
	}

	// 2. Relative "../" from the project working directory reaches sibling directories.
	w, err := env.mgr.WritePath(ctx, workspace.WriteFileRequest{SessionID: sess.ID, Path: "../outside/new/created.txt", Content: "via-parent\n"})
	if err != nil || !w.Created || w.RelPath != "../outside/new/created.txt" || w.ResolvedTarget != "workspace:../outside/new/created.txt" {
		t.Fatalf("WritePath ../ = (%+v, %v)", w, err)
	}
	if got := readDiskFile(t, filepath.Join(outsideDir, "new", "created.txt")); got != "via-parent\n" {
		t.Fatalf("created via ../ = %q", got)
	}
	// Relative paths inside the project resolve against the project directory.
	if _, err := env.mgr.WritePath(ctx, workspace.WriteFileRequest{SessionID: sess.ID, Path: "src/main.go", Content: "package main\n"}); err != nil {
		t.Fatalf("WritePath project relative: %v", err)
	}
	if got := readDiskFile(t, filepath.Join(projDir, "src", "main.go")); got != "package main\n" {
		t.Fatalf("project relative file = %q", got)
	}

	// 3. "~" expands to the configured user home directory.
	hw, err := env.mgr.WritePath(ctx, workspace.WriteFileRequest{SessionID: sess.ID, Path: "~/.config/eri/note.txt", Content: "home\n"})
	if err != nil || hw.RelPath != "~/.config/eri/note.txt" || hw.ResolvedTarget != "file:~/.config/eri/note.txt" {
		t.Fatalf("WritePath ~ = (%+v, %v)", hw, err)
	}
	if got := readDiskFile(t, filepath.Join(homeDir, ".config", "eri", "note.txt")); got != "home\n" {
		t.Fatalf("home file = %q", got)
	}
	if _, err := env.mgr.ReadPath(ctx, workspace.ReadFileRequest{SessionID: sess.ID, Path: "~"}); !errors.Is(err, workspace.ErrIsDirectory) {
		t.Fatalf("ReadPath ~ = %v, want ErrIsDirectory", err)
	}

	// 4. Absolute paths need no working directory at all (even for an unbound session without scratch).
	standalone, err := env.store.CreateSession(ctx, store.Session{Title: "no-cwd"})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if res, err := env.mgr.ReadPath(ctx, workspace.ReadFileRequest{SessionID: standalone.ID, Path: outsideFile}); err != nil || res.Content != "edited\n" {
		t.Fatalf("ReadPath absolute without cwd = (%+v, %v)", res, err)
	}
	if _, err := env.mgr.ReadPath(ctx, workspace.ReadFileRequest{SessionID: standalone.ID, Path: "rel.txt"}); !errors.Is(err, workspace.ErrWorkspaceUnbound) {
		t.Fatalf("ReadPath relative without cwd = %v, want ErrWorkspaceUnbound", err)
	}

	// 5. Invalid inputs and directory targets.
	for _, bad := range []string{"", "a\x00b", "line\nbreak"} {
		if _, err := env.mgr.ReadPath(ctx, workspace.ReadFileRequest{SessionID: sess.ID, Path: bad}); !errors.Is(err, workspace.ErrInvalidInput) {
			t.Fatalf("ReadPath(%q) = %v, want ErrInvalidInput", bad, err)
		}
	}
	if _, err := env.mgr.ReadPath(ctx, workspace.ReadFileRequest{SessionID: sess.ID, Path: outsideDir}); !errors.Is(err, workspace.ErrIsDirectory) {
		t.Fatalf("ReadPath dir = %v, want ErrIsDirectory", err)
	}
	if _, err := env.mgr.WritePath(ctx, workspace.WriteFileRequest{SessionID: sess.ID, Path: string(filepath.Separator), Content: "x"}); !errors.Is(err, workspace.ErrIsDirectory) {
		t.Fatalf("WritePath fs root = %v, want ErrIsDirectory", err)
	}
	if _, err := env.mgr.EditPath(ctx, workspace.EditFileRequest{SessionID: sess.ID, Path: outsideFile, OldText: "", NewText: "x"}); !errors.Is(err, workspace.ErrInvalidInput) {
		t.Fatalf("EditPath empty old_text = %v, want ErrInvalidInput", err)
	}
	if _, err := env.mgr.ReadPath(ctx, workspace.ReadFileRequest{SessionID: sess.ID, Path: outsideFile, Offset: -1}); !errors.Is(err, workspace.ErrInvalidInput) {
		t.Fatalf("ReadPath negative offset = %v, want ErrInvalidInput", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := env.mgr.ReadPath(canceled, workspace.ReadFileRequest{SessionID: sess.ID, Path: outsideFile}); !errors.Is(err, context.Canceled) {
		t.Fatalf("ReadPath canceled = %v, want context.Canceled", err)
	}
}

func TestHostPath_SymlinksFollowedOutsideWorkspace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires elevated privileges on Windows")
	}
	t.Parallel()
	ctx := context.Background()
	parent := t.TempDir()
	projDir := filepath.Join(parent, "proj")
	outsideDir := filepath.Join(parent, "outside")
	for _, d := range []string{projDir, outsideDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatalf("MkdirAll(%s): %v", d, err)
		}
	}
	env := openTestEnv(t)
	proj, sess := createProjectAndSession(t, env.store)
	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, projDir); err != nil {
		t.Fatalf("BindProjectDir: %v", err)
	}
	secret := writeDiskFile(t, outsideDir, "secret.txt", "linked\n")
	mustSymlink(t, secret, filepath.Join(projDir, "abs_link.txt"))
	mustSymlink(t, "../outside", filepath.Join(projDir, "rel_dir_link"))
	mustSymlink(t, filepath.Join(outsideDir, "missing.txt"), filepath.Join(projDir, "dangling_abs.txt"))

	for _, p := range []string{"abs_link.txt", "rel_dir_link/secret.txt", filepath.Join(projDir, "abs_link.txt")} {
		if res, err := env.mgr.ReadPath(ctx, workspace.ReadFileRequest{SessionID: sess.ID, Path: p}); err != nil || res.Content != "linked\n" {
			t.Fatalf("ReadPath(%q) = (%+v, %v), want linked", p, res, err)
		}
	}
	// Editing through an absolute symlink updates the target and keeps the link.
	if _, err := env.mgr.EditPath(ctx, workspace.EditFileRequest{SessionID: sess.ID, Path: "abs_link.txt", OldText: "linked", NewText: "updated"}); err != nil {
		t.Fatalf("EditPath via symlink: %v", err)
	}
	if got := readDiskFile(t, secret); got != "updated\n" {
		t.Fatalf("symlink target = %q, want updated", got)
	}
	if linfo, err := os.Lstat(filepath.Join(projDir, "abs_link.txt")); err != nil || linfo.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("abs_link.txt should remain a symlink (info=%v err=%v)", linfo, err)
	}
	// Writing through a dangling symlink is rejected rather than silently creating a detached file.
	if _, err := env.mgr.WritePath(ctx, workspace.WriteFileRequest{SessionID: sess.ID, Path: "dangling_abs.txt", Content: "x"}); !errors.Is(err, workspace.ErrInvalidInput) {
		t.Fatalf("WritePath dangling symlink = %v, want ErrInvalidInput", err)
	}
}

// TestHostPath_HomeParentTraversalTargetsRealParentNotHome guards P0-1: "~/../..." must expand
// relative to the real user home directory rather than clamping ".." at "/" and writing inside $HOME.
func TestHostPath_HomeParentTraversalTargetsRealParentNotHome(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	parent := t.TempDir()
	aliceHome := filepath.Join(parent, "alice")
	sharedTarget := writeDiskFile(t, filepath.Join(parent, "shared"), "target.txt", "real-shared-v1\n")
	decoyTarget := writeDiskFile(t, filepath.Join(aliceHome, "shared"), "target.txt", "alice-decoy-intact\n")

	env := openTestEnv(t, workspace.WithUserHomeDir(aliceHome))
	_, sess := createProjectAndSession(t, env.store)

	r, err := env.mgr.ReadPath(ctx, workspace.ReadFileRequest{SessionID: sess.ID, Path: "~/../shared/target.txt"})
	if err != nil {
		t.Fatalf("ReadPath(~/../shared/target.txt): %v", err)
	}
	if r.Content != "real-shared-v1\n" || r.RelPath != "~/../shared/target.txt" || r.ResolvedTarget != "file:~/../shared/target.txt" {
		t.Fatalf("ReadPath result = %+v", r)
	}

	w, err := env.mgr.WritePath(ctx, workspace.WriteFileRequest{
		SessionID:       sess.ID,
		Path:            "~/../shared/target.txt",
		Content:         "real-shared-v2\n",
		ExpectedVersion: r.Version,
	})
	if err != nil {
		t.Fatalf("WritePath(~/../shared/target.txt): %v", err)
	}
	if w.RelPath != "~/../shared/target.txt" || w.ResolvedTarget != "file:~/../shared/target.txt" {
		t.Fatalf("WritePath result = %+v", w)
	}
	if got := readDiskFile(t, sharedTarget); got != "real-shared-v2\n" {
		t.Fatalf("real target = %q, want real-shared-v2", got)
	}
	if got := readDiskFile(t, decoyTarget); got != "alice-decoy-intact\n" {
		t.Fatalf("decoy inside $HOME was modified: %q", got)
	}
}

// TestHostPath_RejectsCrossOSAbsolutePaths guards P1-2: cross-OS absolute path forms must fail with
// ErrInvalidInput instead of silently falling back to the session working directory.
func TestHostPath_RejectsCrossOSAbsolutePaths(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	wsDir := t.TempDir()
	env := openTestEnv(t)
	proj, sess := createProjectAndSession(t, env.store)
	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, wsDir); err != nil {
		t.Fatalf("BindProjectDir: %v", err)
	}

	var rejected []string
	if runtime.GOOS == "windows" {
		rejected = []string{"/tmp/eri/out.txt", `\tmp\eri\out.txt`, "c:foo.txt"}
	} else {
		rejected = []string{`C:\Windows\win.ini`, "C:/Windows/win.ini", "c:foo.txt"}
	}
	for _, bad := range rejected {
		if _, err := env.mgr.WritePath(ctx, workspace.WriteFileRequest{SessionID: sess.ID, Path: bad, Content: "nope"}); !errors.Is(err, workspace.ErrInvalidInput) {
			t.Fatalf("WritePath(%q) = %v, want ErrInvalidInput", bad, err)
		}
		if _, err := env.mgr.ReadPath(ctx, workspace.ReadFileRequest{SessionID: sess.ID, Path: bad}); !errors.Is(err, workspace.ErrInvalidInput) {
			t.Fatalf("ReadPath(%q) = %v, want ErrInvalidInput", bad, err)
		}
	}
	entries, err := os.ReadDir(wsDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("cross-OS paths unexpectedly wrote into workspace: %v", entries)
	}
}
