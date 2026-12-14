package workspace_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/modules/workspace"
)

func TestPathEscape_TraversalAndAbsolutePathsBlocked(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := openTestEnv(t)
	proj, sess := createProjectAndSession(t, env.store)

	wsDir := t.TempDir()
	writeDiskFile(t, wsDir, "inside.txt", "safe\n")
	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, wsDir, workspace.WithTrusted(true)); err != nil {
		t.Fatalf("BindProjectDir: %v", err)
	}
	hook := workspace.NewPolicyHook(env.mgr)

	escapeCases := []struct {
		name string
		path string
		want error
	}{
		{name: "parent_traversal", path: "../escape.txt", want: workspace.ErrPathEscape},
		{name: "nested_parent_traversal", path: "sub/../../escape.txt", want: workspace.ErrPathEscape},
		{name: "dotdot_only", path: "..", want: workspace.ErrPathEscape},
		{name: "backslash_traversal", path: `..\escape.txt`, want: workspace.ErrPathEscape},
		{name: "unix_absolute", path: "/etc/passwd", want: workspace.ErrPathEscape},
		{name: "windows_drive_absolute", path: `C:\Windows\System32\drivers\etc\hosts`, want: workspace.ErrPathEscape},
		{name: "unc_prefix", path: `\\server\share\file.txt`, want: workspace.ErrPathEscape},
		{name: "nul_byte", path: "inside.txt\x00.bak", want: workspace.ErrInvalidInput},
		{name: "newline_control", path: "inside\n.txt", want: workspace.ErrInvalidInput},
	}

	for _, tc := range escapeCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := workspace.NormalizeRelPath(tc.path); !errors.Is(err, tc.want) {
				t.Fatalf("NormalizeRelPath(%q) = %v, want %v", tc.path, err, tc.want)
			}
			if _, err := env.mgr.ReadFile(ctx, workspace.ReadFileRequest{SessionID: sess.ID, Path: tc.path}); !errors.Is(err, tc.want) {
				t.Fatalf("ReadFile(%q) = %v, want %v", tc.path, err, tc.want)
			}
			if _, err := env.mgr.WriteFile(ctx, workspace.WriteFileRequest{SessionID: sess.ID, Path: tc.path, Content: "x"}); !errors.Is(err, tc.want) {
				t.Fatalf("WriteFile(%q) = %v, want %v", tc.path, err, tc.want)
			}
			if _, err := env.mgr.EditFile(ctx, workspace.EditFileRequest{SessionID: sess.ID, Path: tc.path, OldText: "a", NewText: "b"}); !errors.Is(err, tc.want) {
				t.Fatalf("EditFile(%q) = %v, want %v", tc.path, err, tc.want)
			}
			if _, err := env.mgr.ListDir(ctx, workspace.ListDirRequest{SessionID: sess.ID, Path: tc.path}); !errors.Is(err, tc.want) {
				t.Fatalf("ListDir(%q) = %v, want %v", tc.path, err, tc.want)
			}

			dec, err := hook.Evaluate(ctx, core.PolicyRequest{
				Call:           core.Call{SessionID: sess.ID, ToolName: "read"},
				ResolvedTarget: workspace.TargetPrefix + tc.path,
			})
			if err != nil {
				t.Fatalf("PolicyHook(%q) unexpected err: %v", tc.path, err)
			}
			if !dec.IsDenied() {
				t.Fatalf("PolicyHook(%q) = %+v, want deny", tc.path, dec)
			}
		})
	}
}

func TestPathEscape_SymlinksToOutsideFileAndDirBlocked(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires elevated privileges on Windows")
	}
	t.Parallel()
	ctx := context.Background()
	env := openTestEnv(t)
	proj, sess := createProjectAndSession(t, env.store)

	parent := t.TempDir()
	wsDir := filepath.Join(parent, "ws")
	outsideDir := filepath.Join(parent, "outside")
	if err := os.MkdirAll(filepath.Join(wsDir, "sub"), 0o750); err != nil {
		t.Fatalf("MkdirAll wsDir: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(outsideDir, "nested"), 0o750); err != nil {
		t.Fatalf("MkdirAll outsideDir: %v", err)
	}

	outsideSecret := writeDiskFile(t, outsideDir, "secret.txt", "TOP_SECRET_LINE\n")
	writeDiskFile(t, outsideDir, "nested/inner.txt", "OUTSIDE_NESTED\n")
	writeDiskFile(t, wsDir, "safe.txt", "SAFE_CONTENT\n")

	// Create diverse escaping symlinks inside wsDir.
	mustSymlink(t, outsideSecret, filepath.Join(wsDir, "abs_file_link.txt"))
	mustSymlink(t, "../outside/secret.txt", filepath.Join(wsDir, "rel_file_link.txt"))
	mustSymlink(t, filepath.Join(outsideDir, "dangling_abs.txt"), filepath.Join(wsDir, "dangling_abs_link.txt"))
	mustSymlink(t, "../outside/dangling_rel.txt", filepath.Join(wsDir, "dangling_rel_link.txt"))
	mustSymlink(t, outsideDir, filepath.Join(wsDir, "abs_dir_link"))
	mustSymlink(t, "../outside", filepath.Join(wsDir, "rel_dir_link"))
	mustSymlink(t, "../abs_dir_link", filepath.Join(wsDir, "sub", "chain_dir_link"))

	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, wsDir, workspace.WithTrusted(true)); err != nil {
		t.Fatalf("BindProjectDir: %v", err)
	}
	hook := workspace.NewPolicyHook(env.mgr)

	// 1. Escaping file symlinks and paths through escaping dir symlinks must be blocked for read/write/edit/policy.
	escapingFileTargets := []string{
		"abs_file_link.txt",
		"rel_file_link.txt",
		"dangling_abs_link.txt",
		"dangling_rel_link.txt",
		"abs_dir_link/secret.txt",
		"rel_dir_link/secret.txt",
		"abs_dir_link/nested/inner.txt",
		"abs_dir_link/new_sub/deep/pwn.txt",
		"rel_dir_link/new_sub/deep/pwn.txt",
		"sub/chain_dir_link/secret.txt",
		"sub/chain_dir_link/new_sub/pwn.txt",
	}
	for _, target := range escapingFileTargets {
		t.Run("file/"+target, func(t *testing.T) {
			if _, err := env.mgr.ReadFile(ctx, workspace.ReadFileRequest{SessionID: sess.ID, Path: target}); !errors.Is(err, workspace.ErrPathEscape) {
				t.Fatalf("ReadFile(%q) = %v, want ErrPathEscape", target, err)
			}
			if _, err := env.mgr.WriteFile(ctx, workspace.WriteFileRequest{SessionID: sess.ID, Path: target, Content: "PWNED\n"}); !errors.Is(err, workspace.ErrPathEscape) {
				t.Fatalf("WriteFile(%q) = %v, want ErrPathEscape", target, err)
			}
			if _, err := env.mgr.EditFile(ctx, workspace.EditFileRequest{SessionID: sess.ID, Path: target, OldText: "TOP_SECRET_LINE", NewText: "PWNED"}); !errors.Is(err, workspace.ErrPathEscape) {
				t.Fatalf("EditFile(%q) = %v, want ErrPathEscape", target, err)
			}
			dec, err := hook.Evaluate(ctx, core.PolicyRequest{
				Call:           core.Call{SessionID: sess.ID, ToolName: "write"},
				ResolvedTarget: workspace.TargetPrefix + target,
			})
			if err != nil {
				t.Fatalf("PolicyHook(%q) error: %v", target, err)
			}
			if !dec.IsDenied() || dec.Metadata["reason_code"] != workspace.ReasonPathEscape {
				t.Fatalf("PolicyHook(%q) = %+v, want deny/%s", target, dec, workspace.ReasonPathEscape)
			}
		})
	}

	// 2. Listing an escaping symlink directory directly must fail with ErrPathEscape.
	for _, dirTarget := range []string{"abs_dir_link", "rel_dir_link", "abs_dir_link/nested", "sub/chain_dir_link"} {
		if _, err := env.mgr.ListDir(ctx, workspace.ListDirRequest{SessionID: sess.ID, Path: dirTarget}); !errors.Is(err, workspace.ErrPathEscape) {
			t.Fatalf("ListDir(%q) = %v, want ErrPathEscape", dirTarget, err)
		}
	}

	// 3. Listing the workspace root (including recursive walk) must skip escaping symlinks and never leak outside files.
	listRes, err := env.mgr.ListDir(ctx, workspace.ListDirRequest{SessionID: sess.ID, Path: ".", Recursive: true})
	if err != nil {
		t.Fatalf("ListDir recursive root: %v", err)
	}
	for _, e := range listRes.Entries {
		switch e.Name {
		case "abs_file_link.txt", "rel_file_link.txt", "dangling_abs_link.txt", "dangling_rel_link.txt",
			"abs_dir_link", "rel_dir_link", "chain_dir_link", "secret.txt", "inner.txt":
			t.Fatalf("ListDir leaked escaping symlink or outside entry: %+v", e)
		}
	}

	// 4. Verify outside directory remained completely untouched.
	if got := readDiskFile(t, outsideSecret); got != "TOP_SECRET_LINE\n" {
		t.Fatalf("outside secret was modified: %q", got)
	}
	for _, forbidden := range []string{
		filepath.Join(outsideDir, "dangling_abs.txt"),
		filepath.Join(outsideDir, "dangling_rel.txt"),
		filepath.Join(outsideDir, "new_sub"),
	} {
		if _, err := os.Stat(forbidden); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("outside path %s should not exist (err=%v)", forbidden, err)
		}
	}
}

func TestPathSafety_InWorkspaceSymlinksAndCycleProtection(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires elevated privileges on Windows")
	}
	t.Parallel()
	ctx := context.Background()
	env := openTestEnv(t)
	proj, sess := createProjectAndSession(t, env.store)

	wsDir := t.TempDir()
	writeDiskFile(t, wsDir, "real/data.txt", "alpha\nbeta\n")
	mustSymlink(t, "real/data.txt", filepath.Join(wsDir, "alias.txt"))
	// Create a symlinked directory cycle inside the workspace.
	mustSymlink(t, "..", filepath.Join(wsDir, "real", "parent_loop"))
	mustSymlink(t, ".", filepath.Join(wsDir, "self_loop"))

	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, wsDir, workspace.WithTrusted(true)); err != nil {
		t.Fatalf("BindProjectDir: %v", err)
	}

	// Safe relative symlink inside workspace can be read and edited, updating the real file cleanly.
	r, err := env.mgr.ReadFile(ctx, workspace.ReadFileRequest{SessionID: sess.ID, Path: "alias.txt"})
	if err != nil || r.Content != "alpha\nbeta\n" {
		t.Fatalf("ReadFile(alias.txt) = (%+v, %v)", r, err)
	}
	ed, err := env.mgr.EditFile(ctx, workspace.EditFileRequest{
		SessionID:       sess.ID,
		Path:            "alias.txt",
		OldText:         "beta",
		NewText:         "gamma",
		ExpectedVersion: r.Version,
	})
	if err != nil {
		t.Fatalf("EditFile(alias.txt): %v", err)
	}
	if ed.Replacements != 1 {
		t.Fatalf("Replacements = %d, want 1", ed.Replacements)
	}
	if got := readDiskFile(t, filepath.Join(wsDir, "real", "data.txt")); got != "alpha\ngamma\n" {
		t.Fatalf("real/data.txt = %q, want alpha\\ngamma\\n", got)
	}
	// Verify alias.txt remained a symlink rather than being replaced by a detached copy.
	linfo, err := os.Lstat(filepath.Join(wsDir, "alias.txt"))
	if err != nil || linfo.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("expected alias.txt to remain a symlink, linfo=%v err=%v", linfo, err)
	}

	// Recursive ListDir must terminate cleanly without following symlinked directory cycles.
	listRes, err := env.mgr.ListDir(ctx, workspace.ListDirRequest{SessionID: sess.ID, Recursive: true})
	if err != nil {
		t.Fatalf("ListDir recursive with cycle: %v", err)
	}
	if listRes.Truncated {
		t.Fatalf("ListDir unexpectedly truncated on tiny workspace: %+v", listRes.Entries)
	}

	// File operations targeting a symlink to workspace root must fail with ErrIsDirectory cleanly
	// (including on Go 1.24.0 without triggering os.Root symlink-to-root panics).
	for _, loopTarget := range []string{"self_loop", "real/parent_loop"} {
		if _, err := env.mgr.ReadFile(ctx, workspace.ReadFileRequest{SessionID: sess.ID, Path: loopTarget}); !errors.Is(err, workspace.ErrIsDirectory) {
			t.Fatalf("ReadFile(%q) = %v, want ErrIsDirectory", loopTarget, err)
		}
		if _, err := env.mgr.WriteFile(ctx, workspace.WriteFileRequest{SessionID: sess.ID, Path: loopTarget, Content: "x"}); !errors.Is(err, workspace.ErrIsDirectory) {
			t.Fatalf("WriteFile(%q) = %v, want ErrIsDirectory", loopTarget, err)
		}
		if _, err := env.mgr.EditFile(ctx, workspace.EditFileRequest{SessionID: sess.ID, Path: loopTarget, OldText: "a", NewText: "b"}); !errors.Is(err, workspace.ErrIsDirectory) {
			t.Fatalf("EditFile(%q) = %v, want ErrIsDirectory", loopTarget, err)
		}
	}
}

// TestPathEscape_MultiHopDanglingAndBounceBackSymlinksBlocked verifies RESOLVE_BENEATH semantics:
// symlinks that temporarily step outside the workspace root (even if dangling or bouncing back
// inside the root) and mutual symlink cycles are strictly blocked by PolicyHook and all FS ops.
func TestPathEscape_MultiHopDanglingAndBounceBackSymlinksBlocked(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires elevated privileges on Windows")
	}
	t.Parallel()
	ctx := context.Background()
	env := openTestEnv(t)
	proj, sess := createProjectAndSession(t, env.store)

	parentDir := t.TempDir()
	wsDir := filepath.Join(parentDir, "workspace-root")
	if err := os.MkdirAll(wsDir, 0o750); err != nil {
		t.Fatalf("MkdirAll wsDir: %v", err)
	}
	writeDiskFile(t, wsDir, "safe.txt", "safe\n")

	// 1. Multi-hop dangling trampoline: esc_missing -> ../outside_nonexistent, sneaky -> esc_missing/..
	mustSymlink(t, "../outside_nonexistent", filepath.Join(wsDir, "esc_missing"))
	mustSymlink(t, "esc_missing/..", filepath.Join(wsDir, "sneaky"))

	// 2. Out-and-back bounce symlink: esc_parent -> .., bounce -> esc_parent/<wsName>
	mustSymlink(t, "..", filepath.Join(wsDir, "esc_parent"))
	mustSymlink(t, filepath.Join("esc_parent", filepath.Base(wsDir)), filepath.Join(wsDir, "bounce"))

	// 3. Mutual symlink loop: cycle_a -> cycle_b, cycle_b -> cycle_a
	mustSymlink(t, "cycle_b", filepath.Join(wsDir, "cycle_a"))
	mustSymlink(t, "cycle_a", filepath.Join(wsDir, "cycle_b"))

	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, wsDir, workspace.WithTrusted(true)); err != nil {
		t.Fatalf("BindProjectDir: %v", err)
	}
	hook := workspace.NewPolicyHook(env.mgr)

	for _, target := range []string{"sneaky", "bounce", "bounce/safe.txt", "cycle_a"} {
		t.Run(target, func(t *testing.T) {
			dec, err := hook.Evaluate(ctx, core.PolicyRequest{
				Call:           core.Call{SessionID: sess.ID, ToolName: "read"},
				ResolvedTarget: workspace.TargetPrefix + target,
			})
			if err != nil {
				t.Fatalf("PolicyHook(%q) error: %v", target, err)
			}
			if !dec.IsDenied() || dec.Metadata["reason_code"] != workspace.ReasonPathEscape {
				t.Fatalf("PolicyHook(%q) = %+v, want deny/%s", target, dec, workspace.ReasonPathEscape)
			}
			if _, err := env.mgr.ListDir(ctx, workspace.ListDirRequest{SessionID: sess.ID, Path: target}); !errors.Is(err, workspace.ErrPathEscape) {
				t.Fatalf("ListDir(%q) = %v, want ErrPathEscape", target, err)
			}
			if _, err := env.mgr.ReadFile(ctx, workspace.ReadFileRequest{SessionID: sess.ID, Path: target}); !errors.Is(err, workspace.ErrPathEscape) {
				t.Fatalf("ReadFile(%q) = %v, want ErrPathEscape", target, err)
			}
			if _, err := env.mgr.WriteFile(ctx, workspace.WriteFileRequest{SessionID: sess.ID, Path: target, Content: "x"}); !errors.Is(err, workspace.ErrPathEscape) {
				t.Fatalf("WriteFile(%q) = %v, want ErrPathEscape", target, err)
			}
			if _, err := env.mgr.EditFile(ctx, workspace.EditFileRequest{SessionID: sess.ID, Path: target, OldText: "a", NewText: "b"}); !errors.Is(err, workspace.ErrPathEscape) {
				t.Fatalf("EditFile(%q) = %v, want ErrPathEscape", target, err)
			}
		})
	}

	// Recursive root listing must filter out all escaping/bouncing/cyclic symlinks while keeping safe.txt.
	listRes, err := env.mgr.ListDir(ctx, workspace.ListDirRequest{SessionID: sess.ID, Path: ".", Recursive: true})
	if err != nil {
		t.Fatalf("ListDir root: %v", err)
	}
	foundSafe := false
	for _, e := range listRes.Entries {
		switch e.Name {
		case "esc_missing", "sneaky", "esc_parent", "bounce", "cycle_a", "cycle_b":
			t.Fatalf("ListDir leaked forbidden symlink entry: %+v", e)
		case "safe.txt":
			foundSafe = true
		}
	}
	if !foundSafe {
		t.Fatalf("ListDir missed safe.txt: %+v", listRes.Entries)
	}
}

func mustSymlink(t *testing.T, target, linkPath string) {
	t.Helper()
	if err := os.Symlink(target, linkPath); err != nil {
		t.Fatalf("os.Symlink(%s -> %s): %v", linkPath, target, err)
	}
}
