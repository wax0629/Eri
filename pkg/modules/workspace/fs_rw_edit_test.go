package workspace_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/wax0629/eri/pkg/core/store"
	"github.com/wax0629/eri/pkg/modules/workspace"
)

func TestListDir_IgnoresOrderingAndLimits(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := openTestEnv(t)
	proj, sess := createProjectAndSession(t, env.store)
	otherProj, err := env.store.CreateProject(ctx, store.Project{Name: "other"})
	if err != nil {
		t.Fatalf("CreateProject other: %v", err)
	}

	wsDir := t.TempDir()
	writeDiskFile(t, wsDir, ".git/HEAD", "ref: refs/heads/main\n")
	writeDiskFile(t, wsDir, ".gitignore", "*.tmp\n")
	writeDiskFile(t, wsDir, "b.txt", "b\n")
	writeDiskFile(t, wsDir, "a.txt", "a\n")
	writeDiskFile(t, wsDir, "zdir/sub/deep.txt", "deep\n")
	writeDiskFile(t, wsDir, "adir/file.txt", "file\n")
	writeDiskFile(t, wsDir, "node_modules/pkg/index.js", "module.exports = {}\n")

	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, wsDir, workspace.WithTrusted(true)); err != nil {
		t.Fatalf("BindProjectDir: %v", err)
	}

	// Default non-recursive listing ignores .git, sorts dirs before files lexicographically.
	res, err := env.mgr.ListDir(ctx, workspace.ListDirRequest{ProjectID: proj.ID})
	if err != nil {
		t.Fatalf("ListDir root: %v", err)
	}
	if res.RelPath != "." || res.ResolvedTarget != "workspace:." || res.Truncated {
		t.Fatalf("unexpected ListDir header: %+v", res)
	}
	gotNames := make([]string, len(res.Entries))
	for i, e := range res.Entries {
		gotNames[i] = e.Name
	}
	wantNames := []string{"adir", "node_modules", "zdir", ".gitignore", "a.txt", "b.txt"}
	if strings.Join(gotNames, ",") != strings.Join(wantNames, ",") {
		t.Fatalf("ListDir names = %v, want %v", gotNames, wantNames)
	}

	// Extra IgnoredNames adds to defaults (filtering both .git and node_modules).
	filtered, err := env.mgr.ListDir(ctx, workspace.ListDirRequest{
		SessionID:    sess.ID,
		IgnoredNames: []string{"node_modules"},
	})
	if err != nil {
		t.Fatalf("ListDir with IgnoredNames: %v", err)
	}
	for _, e := range filtered.Entries {
		if e.Name == ".git" || e.Name == "node_modules" {
			t.Fatalf("entry %q should have been filtered", e.Name)
		}
	}

	// DisableDefaultIgnores exposes .git when explicitly requested.
	withGit, err := env.mgr.ListDir(ctx, workspace.ListDirRequest{
		ProjectID:             proj.ID,
		DisableDefaultIgnores: true,
	})
	if err != nil {
		t.Fatalf("ListDir DisableDefaultIgnores: %v", err)
	}
	foundGit := false
	for _, e := range withGit.Entries {
		if e.Name == ".git" {
			foundGit = true
		}
	}
	if !foundGit {
		t.Fatalf("expected .git when DisableDefaultIgnores=true, got %+v", withGit.Entries)
	}

	// Recursive with MaxDepth=2 includes zdir/sub (not zdir/sub/deep.txt) in strict tree order
	// (directories followed immediately by their sorted children, before sibling files).
	recDepth, err := env.mgr.ListDir(ctx, workspace.ListDirRequest{
		SessionID:    sess.ID,
		Recursive:    true,
		MaxDepth:     2,
		IgnoredNames: []string{"node_modules"},
	})
	if err != nil {
		t.Fatalf("ListDir recursive depth=2: %v", err)
	}
	gotRec := make([]string, len(recDepth.Entries))
	for i, e := range recDepth.Entries {
		gotRec[i] = e.RelPath
	}
	wantRec := []string{"adir", "adir/file.txt", "zdir", "zdir/sub", ".gitignore", "a.txt", "b.txt"}
	if strings.Join(gotRec, ",") != strings.Join(wantRec, ",") {
		t.Fatalf("recursive depth=2 order = %v, want %v", gotRec, wantRec)
	}

	// MaxEntries truncation.
	capped, err := env.mgr.ListDir(ctx, workspace.ListDirRequest{ProjectID: proj.ID, MaxEntries: 2})
	if err != nil {
		t.Fatalf("ListDir MaxEntries=2: %v", err)
	}
	if len(capped.Entries) != 2 || !capped.Truncated {
		t.Fatalf("MaxEntries=2 got len=%d truncated=%v", len(capped.Entries), capped.Truncated)
	}

	// Error cases: regular file, missing dir, cross-project session mismatch, negative caps.
	if _, err := env.mgr.ListDir(ctx, workspace.ListDirRequest{ProjectID: proj.ID, Path: "a.txt"}); !errors.Is(err, workspace.ErrNotDirectory) {
		t.Fatalf("ListDir file = %v, want ErrNotDirectory", err)
	}
	if _, err := env.mgr.ListDir(ctx, workspace.ListDirRequest{ProjectID: proj.ID, Path: "no-such-dir"}); !errors.Is(err, workspace.ErrFileNotFound) {
		t.Fatalf("ListDir missing = %v, want ErrFileNotFound", err)
	}
	if _, err := env.mgr.ListDir(ctx, workspace.ListDirRequest{ProjectID: otherProj.ID, SessionID: sess.ID}); !errors.Is(err, workspace.ErrInvalidInput) {
		t.Fatalf("ListDir cross-project mismatch = %v, want ErrInvalidInput", err)
	}
	if _, err := env.mgr.ListDir(ctx, workspace.ListDirRequest{ProjectID: proj.ID, MaxEntries: -1}); !errors.Is(err, workspace.ErrInvalidInput) {
		t.Fatalf("ListDir negative MaxEntries = %v, want ErrInvalidInput", err)
	}
	if _, err := env.mgr.ListDir(ctx, workspace.ListDirRequest{}); !errors.Is(err, workspace.ErrInvalidInput) {
		t.Fatalf("ListDir missing scope = %v, want ErrInvalidInput", err)
	}
}

func TestReadFile_PagingBinaryAndLimits(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := openTestEnv(t, workspace.WithMaxReadBytes(1024), workspace.WithDefaultReadLineLimit(3))
	proj, sess := createProjectAndSession(t, env.store)

	wsDir := t.TempDir()
	multiLine := "line1\nline2\nline3\nline4\nline5\n"
	writeDiskFile(t, wsDir, "src/notes.txt", multiLine)
	writeDiskFile(t, wsDir, "empty.txt", "")
	writeDiskFile(t, wsDir, "crlf.txt", "one\r\ntwo\r\n")
	writeDiskFile(t, wsDir, "utf8.txt", "你好世界你好世界\n")
	writeDiskFile(t, wsDir, "bin.dat", string([]byte{0x89, 'P', 'N', 'G', 0x00, 0x0d, 0x0a}))
	writeDiskFile(t, wsDir, "oversize.txt", strings.Repeat("x", 2048))

	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, wsDir, workspace.WithTrusted(true)); err != nil {
		t.Fatalf("BindProjectDir: %v", err)
	}

	// Default ReadFile uses defaultReadLineLimit (3) and marks Truncated=true, with full-file SHA-256 version.
	r1, err := env.mgr.ReadFile(ctx, workspace.ReadFileRequest{SessionID: sess.ID, Path: "./src//notes.txt"})
	if err != nil {
		t.Fatalf("ReadFile page 1: %v", err)
	}
	if r1.RelPath != "src/notes.txt" || r1.ResolvedTarget != "workspace:src/notes.txt" {
		t.Fatalf("unexpected canonical path: %+v", r1)
	}
	if r1.Content != "line1\nline2\nline3\n" || r1.TotalLines != 5 || r1.StartLine != 1 || r1.EndLine != 3 || !r1.Truncated {
		t.Fatalf("unexpected page 1 result: %+v", r1)
	}
	if r1.Version != workspace.ContentVersion([]byte(multiLine)) {
		t.Fatalf("version = %q, want %q", r1.Version, workspace.ContentVersion([]byte(multiLine)))
	}

	// Second page with Offset=4, Limit=10 returns remaining lines with Truncated=false.
	r2, err := env.mgr.ReadFile(ctx, workspace.ReadFileRequest{SessionID: sess.ID, Path: "src/notes.txt", Offset: 4, Limit: 10})
	if err != nil {
		t.Fatalf("ReadFile page 2: %v", err)
	}
	if r2.Content != "line4\nline5\n" || r2.StartLine != 4 || r2.EndLine != 5 || r2.Truncated {
		t.Fatalf("unexpected page 2 result: %+v", r2)
	}

	// Offset past EOF returns empty slice with normalized start_line=0, end_line=0, next_offset=0.
	rPast, err := env.mgr.ReadFile(ctx, workspace.ReadFileRequest{SessionID: sess.ID, Path: "src/notes.txt", Offset: 99, Limit: 5})
	if err != nil {
		t.Fatalf("ReadFile past EOF: %v", err)
	}
	if rPast.Content != "" || rPast.TotalLines != 5 || rPast.StartLine != 0 || rPast.EndLine != 0 || rPast.NextOffset != 0 || rPast.Truncated {
		t.Fatalf("unexpected past-EOF result: %+v", rPast)
	}

	// Huge Limit (math.MaxInt) with Offset > 1 must not overflow startIdx+limit.
	rMaxLimit, err := env.mgr.ReadFile(ctx, workspace.ReadFileRequest{SessionID: sess.ID, Path: "src/notes.txt", Offset: 4, Limit: math.MaxInt})
	if err != nil {
		t.Fatalf("ReadFile MaxInt limit: %v", err)
	}
	if rMaxLimit.Content != "line4\nline5\n" || rMaxLimit.StartLine != 4 || rMaxLimit.EndLine != 5 || rMaxLimit.Truncated {
		t.Fatalf("ReadFile MaxInt limit = %+v, want lines 4-5 untruncated", rMaxLimit)
	}

	// Empty file.
	rEmpty, err := env.mgr.ReadFile(ctx, workspace.ReadFileRequest{ProjectID: proj.ID, Path: "empty.txt"})
	if err != nil {
		t.Fatalf("ReadFile empty: %v", err)
	}
	if rEmpty.Content != "" || rEmpty.TotalLines != 0 || rEmpty.Version != workspace.ContentVersion(nil) {
		t.Fatalf("unexpected empty file result: %+v", rEmpty)
	}

	// CRLF preserved losslessly.
	rCRLF, err := env.mgr.ReadFile(ctx, workspace.ReadFileRequest{SessionID: sess.ID, Path: "crlf.txt", Limit: 10})
	if err != nil || rCRLF.Content != "one\r\ntwo\r\n" || rCRLF.TotalLines != 2 {
		t.Fatalf("ReadFile crlf = (%+v, %v)", rCRLF, err)
	}

	// MaxBytes UTF-8 boundary soft-wrapping on single long line allows lossless continuation via NextOffset.
	rUTF8, err := env.mgr.ReadFile(ctx, workspace.ReadFileRequest{SessionID: sess.ID, Path: "utf8.txt", MaxBytes: 7})
	if err != nil {
		t.Fatalf("ReadFile utf8 cap: %v", err)
	}
	if rUTF8.Content != "你好" || !rUTF8.Truncated || !rUTF8.WrappedLongLines || rUTF8.NextOffset != 2 {
		t.Fatalf("ReadFile utf8 cap = %+v, want %q truncated+wrapped next_offset=2", rUTF8, "你好")
	}
	var utf8Rebuilt strings.Builder
	utf8Rebuilt.WriteString(rUTF8.Content)
	for off := rUTF8.NextOffset; off != 0; {
		nextPage, err := env.mgr.ReadFile(ctx, workspace.ReadFileRequest{SessionID: sess.ID, Path: "utf8.txt", Offset: off, MaxBytes: 7})
		if err != nil {
			t.Fatalf("ReadFile utf8 offset=%d: %v", off, err)
		}
		if !nextPage.WrappedLongLines {
			t.Fatalf("ReadFile utf8 offset=%d missing WrappedLongLines=true: %+v", off, nextPage)
		}
		utf8Rebuilt.WriteString(nextPage.Content)
		off = nextPage.NextOffset
	}
	if utf8Rebuilt.String() != "你好世界你好世界\n" {
		t.Fatalf("ReadFile utf8 rebuilt = %q, want %q", utf8Rebuilt.String(), "你好世界你好世界\n")
	}

	// Tiny MaxBytes smaller than a single multi-byte UTF-8 rune still makes forward progress losslessly.
	writeDiskFile(t, wsDir, "tiny_utf8.txt", "你好\n")
	var tinyRebuilt strings.Builder
	for off := 1; ; {
		p, err := env.mgr.ReadFile(ctx, workspace.ReadFileRequest{SessionID: sess.ID, Path: "tiny_utf8.txt", Offset: off, MaxBytes: 1})
		if err != nil {
			t.Fatalf("tiny utf8 offset=%d: %v", off, err)
		}
		tinyRebuilt.WriteString(p.Content)
		if p.NextOffset == 0 {
			break
		}
		off = p.NextOffset
	}
	if tinyRebuilt.String() != "你好\n" {
		t.Fatalf("tiny utf8 rebuilt = %q, want %q", tinyRebuilt.String(), "你好\n")
	}

	// Binary detection.
	rBin, err := env.mgr.ReadFile(ctx, workspace.ReadFileRequest{SessionID: sess.ID, Path: "bin.dat"})
	if err != nil {
		t.Fatalf("ReadFile binary: %v", err)
	}
	if !rBin.IsBinary || rBin.Content != "" || rBin.SizeBytes != 7 || rBin.Version == "" {
		t.Fatalf("unexpected binary result: %+v", rBin)
	}

	// Error cases.
	if _, err := env.mgr.ReadFile(ctx, workspace.ReadFileRequest{SessionID: sess.ID, Path: "oversize.txt"}); !errors.Is(err, workspace.ErrFileTooLarge) {
		t.Fatalf("ReadFile oversize = %v, want ErrFileTooLarge", err)
	}
	if _, err := env.mgr.ReadFile(ctx, workspace.ReadFileRequest{SessionID: sess.ID, Path: "missing.txt"}); !errors.Is(err, workspace.ErrFileNotFound) {
		t.Fatalf("ReadFile missing = %v, want ErrFileNotFound", err)
	}
	if _, err := env.mgr.ReadFile(ctx, workspace.ReadFileRequest{SessionID: sess.ID, Path: "src"}); !errors.Is(err, workspace.ErrIsDirectory) {
		t.Fatalf("ReadFile dir = %v, want ErrIsDirectory", err)
	}
	if _, err := env.mgr.ReadFile(ctx, workspace.ReadFileRequest{SessionID: sess.ID, Path: "."}); !errors.Is(err, workspace.ErrIsDirectory) {
		t.Fatalf("ReadFile dot = %v, want ErrIsDirectory", err)
	}
	if _, err := env.mgr.ReadFile(ctx, workspace.ReadFileRequest{SessionID: sess.ID, Path: "src/notes.txt", Offset: -1}); !errors.Is(err, workspace.ErrInvalidInput) {
		t.Fatalf("ReadFile negative offset = %v, want ErrInvalidInput", err)
	}
}

// TestReadFile_WrappedLongLineLosslessPagination guards P1-1: a single line exceeding the per-page
// MaxBytes budget is softly wrapped at UTF-8 boundaries so resuming via NextOffset reconstructs the
// full line tail and subsequent lines without skipping unread bytes.
func TestReadFile_WrappedLongLineLosslessPagination(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := openTestEnv(t)
	proj, sess := createProjectAndSession(t, env.store)
	wsDir := t.TempDir()
	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, wsDir); err != nil {
		t.Fatalf("BindProjectDir: %v", err)
	}

	longLineContent := "HEAD:" + strings.Repeat("x", 70*1024) + ":TAIL_MARKER\nLINE2\n"
	writeDiskFile(t, wsDir, "long_line.txt", longLineContent)

	var rebuilt strings.Builder
	offset := 1
	for pages := 0; ; pages++ {
		if pages > 10 {
			t.Fatalf("pagination did not terminate after %d pages", pages)
		}
		page, err := env.mgr.ReadFile(ctx, workspace.ReadFileRequest{
			SessionID: sess.ID,
			Path:      "long_line.txt",
			Offset:    offset,
			Limit:     100,
			MaxBytes:  48 << 10,
		})
		if err != nil {
			t.Fatalf("ReadFile long_line page offset=%d: %v", offset, err)
		}
		if !page.WrappedLongLines {
			t.Fatalf("page offset=%d missing WrappedLongLines=true: %+v", offset, page)
		}
		rebuilt.WriteString(page.Content)
		if page.NextOffset == 0 {
			if page.Truncated {
				t.Fatalf("final page must not be Truncated: %+v", page)
			}
			break
		}
		if !page.Truncated || page.NextOffset <= offset {
			t.Fatalf("non-final page invalid pagination: %+v", page)
		}
		offset = page.NextOffset
	}
	if rebuilt.String() != longLineContent {
		t.Fatalf("rebuilt long_line mismatch: got %d bytes, want %d bytes", rebuilt.Len(), len(longLineContent))
	}
}

func TestWriteFile_CreateOverwriteVersionLockAndAtomicTempCleanup(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := openTestEnv(t, workspace.WithMaxWriteBytes(1024))
	proj, sess := createProjectAndSession(t, env.store)

	wsDir := t.TempDir()
	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, wsDir, workspace.WithTrusted(true)); err != nil {
		t.Fatalf("BindProjectDir: %v", err)
	}

	// Stale ExpectedVersion on a non-existent file must fail with ErrVersionConflict WITHOUT creating parent dirs.
	if _, err := env.mgr.WriteFile(ctx, workspace.WriteFileRequest{
		SessionID:       sess.ID,
		Path:            "uncreated/dir/file.txt",
		Content:         "nope\n",
		ExpectedVersion: "sha256:stale",
	}); !errors.Is(err, workspace.ErrVersionConflict) {
		t.Fatalf("WriteFile stale expected version on missing file = %v, want ErrVersionConflict", err)
	}
	if _, err := os.Stat(filepath.Join(wsDir, "uncreated")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rejected WriteFile created parent dir unexpectedly (err=%v)", err)
	}

	// Create new nested file with CreateOnly=true.
	w1, err := env.mgr.WriteFile(ctx, workspace.WriteFileRequest{
		SessionID:  sess.ID,
		Path:       "nested/pkg/app.go",
		Content:    "package app\n\nfunc V() int { return 1 }\n",
		CreateOnly: true,
	})
	if err != nil {
		t.Fatalf("WriteFile create: %v", err)
	}
	if !w1.Created || w1.RelPath != "nested/pkg/app.go" || w1.ResolvedTarget != "workspace:nested/pkg/app.go" || !w1.Diff.IsNewFile {
		t.Fatalf("unexpected WriteFile create result: %+v", w1)
	}
	if !strings.HasPrefix(w1.Diff.EditDiffRef, "diff:create:") || !strings.Contains(w1.Diff.Patch, "--- /dev/null") {
		t.Fatalf("unexpected create diff: %+v", w1.Diff)
	}

	// Second CreateOnly on same file must fail with ErrVersionConflict and leave content intact.
	if _, err := env.mgr.WriteFile(ctx, workspace.WriteFileRequest{
		SessionID:  sess.ID,
		Path:       "nested/pkg/app.go",
		Content:    "OVERWRITTEN\n",
		CreateOnly: true,
	}); !errors.Is(err, workspace.ErrVersionConflict) {
		t.Fatalf("WriteFile CreateOnly on existing = %v, want ErrVersionConflict", err)
	}

	// Overwrite with stale ExpectedVersion must fail with ErrVersionConflict and leave disk intact.
	if _, err := env.mgr.WriteFile(ctx, workspace.WriteFileRequest{
		SessionID:       sess.ID,
		Path:            "nested/pkg/app.go",
		Content:         "STALE_WRITE\n",
		ExpectedVersion: "sha256:0000000000000000",
	}); !errors.Is(err, workspace.ErrVersionConflict) {
		t.Fatalf("WriteFile stale version = %v, want ErrVersionConflict", err)
	}
	diskPath := filepath.Join(wsDir, "nested", "pkg", "app.go")
	if got := readDiskFile(t, diskPath); got != "package app\n\nfunc V() int { return 1 }\n" {
		t.Fatalf("disk content changed after rejected write: %q", got)
	}

	// Set custom executable permission on Unix and verify atomic overwrite preserves file mode.
	if runtime.GOOS != "windows" {
		if err := os.Chmod(diskPath, 0o750); err != nil {
			t.Fatalf("Chmod: %v", err)
		}
	}

	// Overwrite with matching ExpectedVersion succeeds and emits an edit diff (IsNewFile=false).
	w2, err := env.mgr.WriteFile(ctx, workspace.WriteFileRequest{
		SessionID:       sess.ID,
		Path:            "nested/pkg/app.go",
		Content:         "package app\n\nfunc V() int { return 2 }\n",
		ExpectedVersion: w1.Version,
	})
	if err != nil {
		t.Fatalf("WriteFile overwrite with matching version: %v", err)
	}
	if w2.Created || w2.PreviousVersion != w1.Version || w2.Diff.IsNewFile || !strings.HasPrefix(w2.Diff.EditDiffRef, "diff:edit:") {
		t.Fatalf("unexpected overwrite result: %+v", w2)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(diskPath)
		if err != nil || info.Mode().Perm() != 0o750 {
			t.Fatalf("overwrite did not preserve file mode 0750: info=%v err=%v", info, err)
		}
	}

	// Ensure no leftover temporary files remain in parent directory.
	dirEntries, err := os.ReadDir(filepath.Dir(diskPath))
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	for _, de := range dirEntries {
		if strings.HasPrefix(de.Name(), ".eri-tmp-") {
			t.Fatalf("leftover temp file found: %s", de.Name())
		}
	}

	// Write error cases: oversize, target is directory, parent is regular file.
	if _, err := env.mgr.WriteFile(ctx, workspace.WriteFileRequest{SessionID: sess.ID, Path: "big.txt", Content: strings.Repeat("a", 2048)}); !errors.Is(err, workspace.ErrFileTooLarge) {
		t.Fatalf("WriteFile oversize = %v, want ErrFileTooLarge", err)
	}
	if _, err := env.mgr.WriteFile(ctx, workspace.WriteFileRequest{SessionID: sess.ID, Path: "nested/pkg", Content: "x"}); !errors.Is(err, workspace.ErrIsDirectory) {
		t.Fatalf("WriteFile dir target = %v, want ErrIsDirectory", err)
	}
	if _, err := env.mgr.WriteFile(ctx, workspace.WriteFileRequest{SessionID: sess.ID, Path: "nested/pkg/app.go/child.txt", Content: "x"}); !errors.Is(err, workspace.ErrNotDirectory) {
		t.Fatalf("WriteFile under regular file = %v, want ErrNotDirectory", err)
	}
}

func TestEditFile_ExactMatchAmbiguityVersionAndBinaryErrors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := openTestEnv(t)
	proj, sess := createProjectAndSession(t, env.store)

	wsDir := t.TempDir()
	orig := "alpha\ntarget\nbeta\ntarget\ngamma\n"
	filePath := writeDiskFile(t, wsDir, "doc.txt", orig)
	writeDiskFile(t, wsDir, "bin.dat", string([]byte{0x00, 0x01, 0x02}))
	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, wsDir, workspace.WithTrusted(true)); err != nil {
		t.Fatalf("BindProjectDir: %v", err)
	}

	r, err := env.mgr.ReadFile(ctx, workspace.ReadFileRequest{SessionID: sess.ID, Path: "doc.txt"})
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}

	// Input validation errors.
	if _, err := env.mgr.EditFile(ctx, workspace.EditFileRequest{SessionID: sess.ID, Path: "doc.txt", OldText: "", NewText: "x"}); !errors.Is(err, workspace.ErrInvalidInput) {
		t.Fatalf("EditFile empty old_text = %v, want ErrInvalidInput", err)
	}
	if _, err := env.mgr.EditFile(ctx, workspace.EditFileRequest{SessionID: sess.ID, Path: "doc.txt", OldText: "alpha", NewText: "alpha"}); !errors.Is(err, workspace.ErrInvalidInput) {
		t.Fatalf("EditFile identical old/new = %v, want ErrInvalidInput", err)
	}

	// 0 match -> ErrEditTargetNotFound.
	if _, err := env.mgr.EditFile(ctx, workspace.EditFileRequest{
		SessionID: sess.ID, Path: "doc.txt", OldText: "nonexistent", NewText: "x", ExpectedVersion: r.Version,
	}); !errors.Is(err, workspace.ErrEditTargetNotFound) {
		t.Fatalf("EditFile 0 match = %v, want ErrEditTargetNotFound", err)
	}

	// Multiple matches without ReplaceAll -> ErrEditTargetAmbiguous.
	if _, err := env.mgr.EditFile(ctx, workspace.EditFileRequest{
		SessionID: sess.ID, Path: "doc.txt", OldText: "target", NewText: "replaced", ExpectedVersion: r.Version,
	}); !errors.Is(err, workspace.ErrEditTargetAmbiguous) {
		t.Fatalf("EditFile ambiguous = %v, want ErrEditTargetAmbiguous", err)
	}

	// Stale ExpectedVersion -> ErrVersionConflict.
	if _, err := env.mgr.EditFile(ctx, workspace.EditFileRequest{
		SessionID: sess.ID, Path: "doc.txt", OldText: "beta", NewText: "BETA", ExpectedVersion: "sha256:stale",
	}); !errors.Is(err, workspace.ErrVersionConflict) {
		t.Fatalf("EditFile stale version = %v, want ErrVersionConflict", err)
	}

	// Missing file and binary file errors.
	if _, err := env.mgr.EditFile(ctx, workspace.EditFileRequest{SessionID: sess.ID, Path: "missing.txt", OldText: "a", NewText: "b"}); !errors.Is(err, workspace.ErrFileNotFound) {
		t.Fatalf("EditFile missing = %v, want ErrFileNotFound", err)
	}
	if _, err := env.mgr.EditFile(ctx, workspace.EditFileRequest{SessionID: sess.ID, Path: "bin.dat", OldText: "a", NewText: "b"}); !errors.Is(err, workspace.ErrBinaryFile) {
		t.Fatalf("EditFile binary = %v, want ErrBinaryFile", err)
	}

	// Disk remained completely untouched across all failed edits.
	if got := readDiskFile(t, filePath); got != orig {
		t.Fatalf("disk content changed after failed edits: %q", got)
	}

	// Unique match succeeds with exact unified diff and stable EditDiffRef.
	ed1, err := env.mgr.EditFile(ctx, workspace.EditFileRequest{
		SessionID:       sess.ID,
		Path:            "doc.txt",
		OldText:         "beta\n",
		NewText:         "BETA_NEW\n",
		ExpectedVersion: r.Version,
	})
	if err != nil {
		t.Fatalf("EditFile unique match: %v", err)
	}
	if ed1.Replacements != 1 || ed1.PreviousVersion != r.Version || ed1.Version == r.Version {
		t.Fatalf("unexpected EditFile result: %+v", ed1)
	}
	if ed1.Diff.IsNewFile || ed1.Diff.RemovedLines != 1 || ed1.Diff.AddedLines != 1 || !strings.Contains(ed1.Diff.Patch, "-beta\n+BETA_NEW\n") {
		t.Fatalf("unexpected EditFile diff: %+v", ed1.Diff)
	}

	// ReplaceAll replaces both occurrences cleanly.
	ed2, err := env.mgr.EditFile(ctx, workspace.EditFileRequest{
		SessionID:       sess.ID,
		Path:            "doc.txt",
		OldText:         "target",
		NewText:         "UPDATED",
		ExpectedVersion: ed1.Version,
		ReplaceAll:      true,
	})
	if err != nil {
		t.Fatalf("EditFile ReplaceAll: %v", err)
	}
	if ed2.Replacements != 2 || readDiskFile(t, filePath) != "alpha\nUPDATED\nBETA_NEW\nUPDATED\ngamma\n" {
		t.Fatalf("unexpected ReplaceAll result: %+v, disk=%q", ed2, readDiskFile(t, filePath))
	}

	// Overlapping single edit (e.g. "aa" in "aaa") must report ErrEditTargetAmbiguous;
	// ReplaceAll retains non-overlapping replacement semantics.
	overlapPath := writeDiskFile(t, wsDir, "overlap.txt", "aaa\n")
	if _, err := env.mgr.EditFile(ctx, workspace.EditFileRequest{
		SessionID: sess.ID, Path: "overlap.txt", OldText: "aa", NewText: "bb", ReplaceAll: false,
	}); !errors.Is(err, workspace.ErrEditTargetAmbiguous) {
		t.Fatalf("EditFile overlapping single = %v, want ErrEditTargetAmbiguous", err)
	}
	if got := readDiskFile(t, overlapPath); got != "aaa\n" {
		t.Fatalf("overlap.txt changed on ambiguous single edit: %q", got)
	}
	edOverlap, err := env.mgr.EditFile(ctx, workspace.EditFileRequest{
		SessionID: sess.ID, Path: "overlap.txt", OldText: "aa", NewText: "bb", ReplaceAll: true,
	})
	if err != nil || edOverlap.Replacements != 1 || readDiskFile(t, overlapPath) != "bba\n" {
		t.Fatalf("EditFile overlapping ReplaceAll = (%+v, %v), disk=%q", edOverlap, err, readDiskFile(t, overlapPath))
	}

	// ReplaceAll exceeding maxWriteBytes must fail cleanly with ErrFileTooLarge before allocating.
	smallWriteMgr, err := workspace.NewManager(env.store, workspace.WithMaxWriteBytes(2048))
	if err != nil {
		t.Fatalf("NewManager smallWriteMgr: %v", err)
	}
	amplifyContent := strings.Repeat("a", 1024)
	amplifyPath := writeDiskFile(t, wsDir, "amplify.txt", amplifyContent)
	if _, err := smallWriteMgr.EditFile(ctx, workspace.EditFileRequest{
		SessionID:  sess.ID,
		Path:       "amplify.txt",
		OldText:    "a",
		NewText:    strings.Repeat("B", 100),
		ReplaceAll: true,
	}); !errors.Is(err, workspace.ErrFileTooLarge) {
		t.Fatalf("EditFile amplifying ReplaceAll = %v, want ErrFileTooLarge", err)
	}
	if got := readDiskFile(t, amplifyPath); got != amplifyContent {
		t.Fatalf("amplify.txt was modified despite ErrFileTooLarge")
	}
}

// TestInvariant8_ConcurrentWriteVersionConflictNeverSilentlyOverwrites is a named regression test
// for Issue #5 §3.2 #8: when N goroutines race WriteFile with the same ExpectedVersion, strictly 1
// succeeds, N-1 fail with ErrVersionConflict, and disk content matches the single winner intact.
func TestInvariant8_ConcurrentWriteVersionConflictNeverSilentlyOverwrites(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := openTestEnv(t)
	proj, sess := createProjectAndSession(t, env.store)

	wsDir := t.TempDir()
	targetPath := writeDiskFile(t, wsDir, "shared.txt", "initial-v0\n")
	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, wsDir, workspace.WithTrusted(true)); err != nil {
		t.Fatalf("BindProjectDir: %v", err)
	}

	baseRead, err := env.mgr.ReadFile(ctx, workspace.ReadFileRequest{SessionID: sess.ID, Path: "shared.txt"})
	if err != nil {
		t.Fatalf("ReadFile initial: %v", err)
	}

	const workers = 16
	start := make(chan struct{})
	var (
		wg        sync.WaitGroup
		succeeded atomic.Int32
		conflicts atomic.Int32
		mu        sync.Mutex
		winnerTxt string
		otherErr  error
	)

	for i := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			<-start
			payload := fmt.Sprintf("writer-%02d-payload\n", id)
			_, err := env.mgr.WriteFile(ctx, workspace.WriteFileRequest{
				SessionID:       sess.ID,
				Path:            "shared.txt",
				Content:         payload,
				ExpectedVersion: baseRead.Version,
			})
			switch {
			case err == nil:
				succeeded.Add(1)
				mu.Lock()
				winnerTxt = payload
				mu.Unlock()
			case errors.Is(err, workspace.ErrVersionConflict):
				conflicts.Add(1)
			default:
				mu.Lock()
				if otherErr == nil {
					otherErr = err
				}
				mu.Unlock()
			}
		}(i)
	}
	close(start)
	wg.Wait()

	if otherErr != nil {
		t.Fatalf("unexpected non-conflict error: %v", otherErr)
	}
	if succeeded.Load() != 1 || conflicts.Load() != workers-1 {
		t.Fatalf("succeeded=%d conflicts=%d, want 1 and %d", succeeded.Load(), conflicts.Load(), workers-1)
	}
	if got := readDiskFile(t, targetPath); got != winnerTxt {
		t.Fatalf("disk content = %q, want winner payload %q", got, winnerTxt)
	}
}

// TestInvariant8_ConcurrentCreateOnlyNeverSilentlyOverwrites verifies that concurrent CreateOnly
// writes to the same non-existent file allow strictly 1 creator and fail the rest with ErrVersionConflict.
func TestInvariant8_ConcurrentCreateOnlyNeverSilentlyOverwrites(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := openTestEnv(t)
	proj, sess := createProjectAndSession(t, env.store)

	wsDir := t.TempDir()
	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, wsDir, workspace.WithTrusted(true)); err != nil {
		t.Fatalf("BindProjectDir: %v", err)
	}

	const workers = 16
	start := make(chan struct{})
	var (
		wg        sync.WaitGroup
		succeeded atomic.Int32
		conflicts atomic.Int32
		mu        sync.Mutex
		winnerTxt string
		otherErr  error
	)

	for i := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			<-start
			payload := fmt.Sprintf("creator-%02d\n", id)
			_, err := env.mgr.WriteFile(ctx, workspace.WriteFileRequest{
				SessionID:  sess.ID,
				Path:       "exclusive/file.txt",
				Content:    payload,
				CreateOnly: true,
			})
			switch {
			case err == nil:
				succeeded.Add(1)
				mu.Lock()
				winnerTxt = payload
				mu.Unlock()
			case errors.Is(err, workspace.ErrVersionConflict):
				conflicts.Add(1)
			default:
				mu.Lock()
				if otherErr == nil {
					otherErr = err
				}
				mu.Unlock()
			}
		}(i)
	}
	close(start)
	wg.Wait()

	if otherErr != nil {
		t.Fatalf("unexpected non-conflict error: %v", otherErr)
	}
	if succeeded.Load() != 1 || conflicts.Load() != workers-1 {
		t.Fatalf("succeeded=%d conflicts=%d, want 1 and %d", succeeded.Load(), conflicts.Load(), workers-1)
	}
	if got := readDiskFile(t, filepath.Join(wsDir, "exclusive", "file.txt")); got != winnerTxt {
		t.Fatalf("disk content = %q, want %q", got, winnerTxt)
	}
}

// TestInvariant8_ConcurrentEditVersionConflictNeverSilentlyOverwrites verifies that concurrent EditFile
// calls sharing the same ExpectedVersion serialize inside the path lock so strictly 1 wins and all
// others fail with ErrVersionConflict without overwriting the winner's edit.
func TestInvariant8_ConcurrentEditVersionConflictNeverSilentlyOverwrites(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := openTestEnv(t)
	proj, sess := createProjectAndSession(t, env.store)

	wsDir := t.TempDir()
	diskPath := writeDiskFile(t, wsDir, "counter.txt", "count=0\n")
	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, wsDir, workspace.WithTrusted(true)); err != nil {
		t.Fatalf("BindProjectDir: %v", err)
	}

	baseRead, err := env.mgr.ReadFile(ctx, workspace.ReadFileRequest{SessionID: sess.ID, Path: "counter.txt"})
	if err != nil {
		t.Fatalf("ReadFile initial: %v", err)
	}

	const workers = 16
	start := make(chan struct{})
	var (
		wg        sync.WaitGroup
		succeeded atomic.Int32
		conflicts atomic.Int32
		mu        sync.Mutex
		winnerVal string
		otherErr  error
	)

	for i := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			<-start
			replacement := fmt.Sprintf("count=%d", id+1)
			_, err := env.mgr.EditFile(ctx, workspace.EditFileRequest{
				SessionID:       sess.ID,
				Path:            "counter.txt",
				OldText:         "count=0",
				NewText:         replacement,
				ExpectedVersion: baseRead.Version,
			})
			switch {
			case err == nil:
				succeeded.Add(1)
				mu.Lock()
				winnerVal = replacement + "\n"
				mu.Unlock()
			case errors.Is(err, workspace.ErrVersionConflict):
				conflicts.Add(1)
			default:
				mu.Lock()
				if otherErr == nil {
					otherErr = err
				}
				mu.Unlock()
			}
		}(i)
	}
	close(start)
	wg.Wait()

	if otherErr != nil {
		t.Fatalf("unexpected non-conflict error: %v", otherErr)
	}
	if succeeded.Load() != 1 || conflicts.Load() != workers-1 {
		t.Fatalf("succeeded=%d conflicts=%d, want 1 and %d", succeeded.Load(), conflicts.Load(), workers-1)
	}
	if got := readDiskFile(t, diskPath); got != winnerVal {
		t.Fatalf("disk content = %q, want %q", got, winnerVal)
	}
}

func TestConcurrentReadAndWrite_ConsistentSnapshots(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := openTestEnv(t)
	proj, sess := createProjectAndSession(t, env.store)

	wsDir := t.TempDir()
	writeDiskFile(t, wsDir, "live.txt", "gen-000\n")
	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, wsDir, workspace.WithTrusted(true)); err != nil {
		t.Fatalf("BindProjectDir: %v", err)
	}

	var (
		wg       sync.WaitGroup
		errMu    sync.Mutex
		firstErr error
	)
	recordErr := func(err error) {
		errMu.Lock()
		if firstErr == nil {
			firstErr = err
		}
		errMu.Unlock()
	}

	// Sequential writer updating content 20 times while 8 concurrent readers continuously read.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 1; i <= 20; i++ {
			payload := fmt.Sprintf("gen-%03d\n", i)
			if _, err := env.mgr.WriteFile(ctx, workspace.WriteFileRequest{
				SessionID: sess.ID,
				Path:      "live.txt",
				Content:   payload,
			}); err != nil {
				recordErr(err)
				return
			}
		}
	}()

	validSnapshots := make(map[string]struct{}, 21)
	for i := 0; i <= 20; i++ {
		validSnapshots[fmt.Sprintf("gen-%03d\n", i)] = struct{}{}
	}

	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 25 {
				res, err := env.mgr.ReadFile(ctx, workspace.ReadFileRequest{SessionID: sess.ID, Path: "live.txt"})
				if err != nil {
					recordErr(err)
					return
				}
				if _, ok := validSnapshots[res.Content]; !ok {
					recordErr(fmt.Errorf("observed snapshot outside written set: %q", res.Content))
					return
				}
				if res.Version != workspace.ContentVersion([]byte(res.Content)) {
					recordErr(fmt.Errorf("version mismatch for %q: got %s", res.Content, res.Version))
					return
				}
			}
		}()
	}

	wg.Wait()
	if firstErr != nil {
		t.Fatalf("concurrent read/write failed: %v", firstErr)
	}
}

func TestWriteFile_DanglingInWorkspaceSymlinkBehavior(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires elevated privileges on Windows")
	}
	t.Parallel()
	ctx := context.Background()
	env := openTestEnv(t)
	proj, sess := createProjectAndSession(t, env.store)

	wsDir := t.TempDir()
	mustSymlink(t, "sub/not_yet.txt", filepath.Join(wsDir, "dangling.txt"))
	mustSymlink(t, "missing_dir", filepath.Join(wsDir, "broken_dir"))
	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, wsDir, workspace.WithTrusted(true)); err != nil {
		t.Fatalf("BindProjectDir: %v", err)
	}

	// ReadFile and EditFile continue reporting ErrFileNotFound for dangling in-workspace symlinks.
	if _, err := env.mgr.ReadFile(ctx, workspace.ReadFileRequest{SessionID: sess.ID, Path: "dangling.txt"}); !errors.Is(err, workspace.ErrFileNotFound) {
		t.Fatalf("ReadFile dangling = %v, want ErrFileNotFound", err)
	}
	if _, err := env.mgr.EditFile(ctx, workspace.EditFileRequest{SessionID: sess.ID, Path: "dangling.txt", OldText: "a", NewText: "b"}); !errors.Is(err, workspace.ErrFileNotFound) {
		t.Fatalf("EditFile dangling = %v, want ErrFileNotFound", err)
	}

	// WriteFile with CreateOnly=true must honor the conflict contract for an occupied symlink entry.
	if _, err := env.mgr.WriteFile(ctx, workspace.WriteFileRequest{
		SessionID:  sess.ID,
		Path:       "dangling.txt",
		Content:    "hello\n",
		CreateOnly: true,
	}); !errors.Is(err, workspace.ErrVersionConflict) {
		t.Fatalf("WriteFile CreateOnly on dangling symlink = %v, want ErrVersionConflict", err)
	}

	// Plain WriteFile on a dangling symlink must return ErrInvalidInput (never ErrFileNotFound)
	// and must not create the missing target path.
	if _, err := env.mgr.WriteFile(ctx, workspace.WriteFileRequest{
		SessionID: sess.ID,
		Path:      "dangling.txt",
		Content:   "hello\n",
	}); !errors.Is(err, workspace.ErrInvalidInput) || errors.Is(err, workspace.ErrFileNotFound) {
		t.Fatalf("WriteFile on dangling symlink = %v, want ErrInvalidInput (not ErrFileNotFound)", err)
	}
	if _, err := os.Stat(filepath.Join(wsDir, "sub")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("WriteFile on dangling symlink unexpectedly created sub/ (err=%v)", err)
	}

	// Writing beneath a dangling directory symlink must also fail with ErrInvalidInput without creating missing_dir.
	if _, err := env.mgr.WriteFile(ctx, workspace.WriteFileRequest{
		SessionID: sess.ID,
		Path:      "broken_dir/child.txt",
		Content:   "hello\n",
	}); !errors.Is(err, workspace.ErrInvalidInput) {
		t.Fatalf("WriteFile under dangling dir symlink = %v, want ErrInvalidInput", err)
	}
	if _, err := os.Stat(filepath.Join(wsDir, "missing_dir")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("WriteFile under dangling dir symlink created missing_dir (err=%v)", err)
	}
}

func TestInvariant8_MultipleManagersShareProcessWidePathLocks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := openTestEnv(t)
	proj, sess := createProjectAndSession(t, env.store)

	mgr2, err := workspace.NewManager(env.store)
	if err != nil {
		t.Fatalf("NewManager second instance: %v", err)
	}

	wsDir := t.TempDir()
	targetPath := writeDiskFile(t, wsDir, "multi_mgr.txt", "base\n")
	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, wsDir, workspace.WithTrusted(true)); err != nil {
		t.Fatalf("BindProjectDir: %v", err)
	}
	r0, err := env.mgr.ReadFile(ctx, workspace.ReadFileRequest{SessionID: sess.ID, Path: "multi_mgr.txt"})
	if err != nil {
		t.Fatalf("ReadFile initial: %v", err)
	}

	const workers = 16
	start := make(chan struct{})
	var (
		wg        sync.WaitGroup
		succeeded atomic.Int32
		conflicts atomic.Int32
		winner    string
		winnerMu  sync.Mutex
	)
	for i := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			<-start
			m := env.mgr
			if id%2 == 1 {
				m = mgr2
			}
			body := fmt.Sprintf("manager-winner-%02d\n", id)
			_, werr := m.WriteFile(ctx, workspace.WriteFileRequest{
				SessionID:       sess.ID,
				Path:            "multi_mgr.txt",
				Content:         body,
				ExpectedVersion: r0.Version,
			})
			switch {
			case werr == nil:
				succeeded.Add(1)
				winnerMu.Lock()
				winner = body
				winnerMu.Unlock()
			case errors.Is(werr, workspace.ErrVersionConflict):
				conflicts.Add(1)
			default:
				t.Errorf("worker %d unexpected error: %v", id, werr)
			}
		}(i)
	}
	close(start)
	wg.Wait()

	if succeeded.Load() != 1 || conflicts.Load() != workers-1 {
		t.Fatalf("multi-manager race: succeeded=%d conflicts=%d, want 1 / %d", succeeded.Load(), conflicts.Load(), workers-1)
	}
	if got := readDiskFile(t, targetPath); got != winner {
		t.Fatalf("disk content = %q, want single winner %q", got, winner)
	}
}
