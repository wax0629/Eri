package workspace_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/wax0629/eri/pkg/modules/workspace"
)

func TestBuildUnifiedDiff_CreateEditAndStability(t *testing.T) {
	t.Parallel()

	t.Run("new_empty_file", func(t *testing.T) {
		d := workspace.BuildUnifiedDiff("empty.txt", "", "", true)
		if !d.IsNewFile || d.AddedLines != 0 || d.RemovedLines != 0 {
			t.Fatalf("unexpected empty create summary: %+v", d)
		}
		if d.Patch != "--- /dev/null\n+++ b/empty.txt\n" {
			t.Fatalf("patch = %q", d.Patch)
		}
		if !strings.HasPrefix(d.EditDiffRef, "diff:create:") {
			t.Fatalf("EditDiffRef = %q, want diff:create:*", d.EditDiffRef)
		}
	})

	t.Run("new_multiline_file", func(t *testing.T) {
		d := workspace.BuildUnifiedDiff("a/b.go", "", "package b\n\nvar X = 1\n", true)
		if !d.IsNewFile || d.AddedLines != 3 || d.RemovedLines != 0 {
			t.Fatalf("unexpected multiline create summary: %+v", d)
		}
		want := "--- /dev/null\n+++ b/a/b.go\n@@ -0,0 +1,3 @@\n+package b\n+\n+var X = 1\n"
		if d.Patch != want {
			t.Fatalf("patch mismatch:\ngot:\n%s\nwant:\n%s", d.Patch, want)
		}
	})

	t.Run("single_line_edit_with_three_lines_context", func(t *testing.T) {
		var oldLines, newLines []string
		for i := 1; i <= 12; i++ {
			line := fmt.Sprintf("line-%02d", i)
			oldLines = append(oldLines, line)
			if i == 6 {
				newLines = append(newLines, "line-06-changed")
			} else {
				newLines = append(newLines, line)
			}
		}
		oldText := strings.Join(oldLines, "\n") + "\n"
		newText := strings.Join(newLines, "\n") + "\n"

		d1 := workspace.BuildUnifiedDiff("main.go", oldText, newText, false)
		d2 := workspace.BuildUnifiedDiff("main.go", oldText, newText, false)
		if d1.EditDiffRef != d2.EditDiffRef || !strings.HasPrefix(d1.EditDiffRef, "diff:edit:") {
			t.Fatalf("EditDiffRef not stable: %q vs %q", d1.EditDiffRef, d2.EditDiffRef)
		}
		altNewText := strings.Replace(newText, "line-06-changed", "line-06-different", 1)
		d3 := workspace.BuildUnifiedDiff("main.go", oldText, altNewText, false)
		if d3.EditDiffRef == d1.EditDiffRef {
			t.Fatalf("different edits produced identical EditDiffRef: %q", d3.EditDiffRef)
		}
		if d1.IsNewFile || d1.AddedLines != 1 || d1.RemovedLines != 1 {
			t.Fatalf("unexpected counts: %+v", d1)
		}
		want := strings.Join([]string{
			"--- a/main.go",
			"+++ b/main.go",
			"@@ -3,7 +3,7 @@",
			" line-03",
			" line-04",
			" line-05",
			"-line-06",
			"+line-06-changed",
			" line-07",
			" line-08",
			" line-09",
			"",
		}, "\n")
		if d1.Patch != want {
			t.Fatalf("patch mismatch:\ngot:\n%s\nwant:\n%s", d1.Patch, want)
		}
	})

	t.Run("multiple_disjoint_hunks", func(t *testing.T) {
		var oldLines, newLines []string
		for i := 1; i <= 20; i++ {
			line := fmt.Sprintf("L%02d", i)
			oldLines = append(oldLines, line)
			switch i {
			case 2:
				newLines = append(newLines, "L02_NEW")
			case 19:
				newLines = append(newLines, "L19_NEW")
			default:
				newLines = append(newLines, line)
			}
		}
		d := workspace.BuildUnifiedDiff("multi.txt", strings.Join(oldLines, "\n")+"\n", strings.Join(newLines, "\n")+"\n", false)
		if strings.Count(d.Patch, "@@ ") != 2 {
			t.Fatalf("expected 2 hunks, got patch:\n%s", d.Patch)
		}
		if d.AddedLines != 2 || d.RemovedLines != 2 {
			t.Fatalf("unexpected counts: %+v", d)
		}
	})

	t.Run("trailing_newline_change_and_no_newline_marker", func(t *testing.T) {
		d := workspace.BuildUnifiedDiff("no_nl.txt", "hello", "hello\n", false)
		if !strings.Contains(d.Patch, "-hello\n\\ No newline at end of file\n+hello\n") {
			t.Fatalf("expected no-newline marker in patch:\n%s", d.Patch)
		}
		dBoth := workspace.BuildUnifiedDiff("no_nl.txt", "a\nb", "a\nc", false)
		if strings.Count(dBoth.Patch, "\\ No newline at end of file\n") != 2 {
			t.Fatalf("expected no-newline marker on both sides:\n%s", dBoth.Patch)
		}
	})

	t.Run("pure_delete_and_identical_content", func(t *testing.T) {
		dDel := workspace.BuildUnifiedDiff("del.txt", "only\n", "", false)
		if dDel.RemovedLines != 1 || dDel.AddedLines != 0 || !strings.Contains(dDel.Patch, "@@ -1,1 +0,0 @@\n-only\n") {
			t.Fatalf("unexpected pure delete diff: %+v", dDel)
		}
		dSame := workspace.BuildUnifiedDiff("same.txt", "keep\n", "keep\n", false)
		if dSame.Patch != "" || dSame.AddedLines != 0 || dSame.RemovedLines != 0 {
			t.Fatalf("unexpected identical diff: %+v", dSame)
		}
	})

	t.Run("no_trailing_newline_append_and_truncate_git_applicable", func(t *testing.T) {
		// Case A: appending a line to a file lacking a trailing newline.
		dAppend := workspace.BuildUnifiedDiff("a.txt", "last_line", "last_line\nadded_line\n", false)
		if dAppend.RemovedLines != 1 || dAppend.AddedLines != 2 {
			t.Fatalf("append counts = +%d/-%d, want +2/-1 (patch:\n%s)", dAppend.AddedLines, dAppend.RemovedLines, dAppend.Patch)
		}
		wantAppendSnippet := "-last_line\n\\ No newline at end of file\n+last_line\n+added_line\n"
		if !strings.Contains(dAppend.Patch, wantAppendSnippet) {
			t.Fatalf("append patch missing expected snippet:\ngot:\n%s\nwant snippet:\n%s", dAppend.Patch, wantAppendSnippet)
		}

		// Case B: deleting the last line and removing the trailing newline from the new final line.
		dTrunc := workspace.BuildUnifiedDiff("a.txt", "line1\nline2\n", "line1", false)
		if dTrunc.RemovedLines != 2 || dTrunc.AddedLines != 1 {
			t.Fatalf("truncate counts = +%d/-%d, want +1/-2 (patch:\n%s)", dTrunc.AddedLines, dTrunc.RemovedLines, dTrunc.Patch)
		}
		wantTruncSnippet := "-line1\n-line2\n+line1\n\\ No newline at end of file\n"
		if !strings.Contains(dTrunc.Patch, wantTruncSnippet) {
			t.Fatalf("truncate patch missing expected snippet:\ngot:\n%s\nwant snippet:\n%s", dTrunc.Patch, wantTruncSnippet)
		}

		if _, err := exec.LookPath("git"); err == nil {
			dirA := t.TempDir()
			writeDiskFile(t, dirA, "a.txt", "last_line")
			applyPatchWithGit(t, dirA, dAppend.Patch)
			if got := readDiskFile(t, filepath.Join(dirA, "a.txt")); got != "last_line\nadded_line\n" {
				t.Fatalf("git apply append result = %q, want %q", got, "last_line\nadded_line\n")
			}

			dirB := t.TempDir()
			writeDiskFile(t, dirB, "a.txt", "line1\nline2\n")
			applyPatchWithGit(t, dirB, dTrunc.Patch)
			if got := readDiskFile(t, filepath.Join(dirB, "a.txt")); got != "line1" {
				t.Fatalf("git apply truncate result = %q, want %q", got, "line1")
			}
		}
	})

	t.Run("header_quotes_tab_filename_unambiguously", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("tab characters are not allowed in Windows filenames")
		}
		d := workspace.BuildUnifiedDiff("x\ty", "same\n", "changed\n", false)
		if !strings.HasPrefix(d.Patch, "--- \"a/x\\ty\"\n+++ \"b/x\\ty\"\n") {
			t.Fatalf("expected quoted tab header in patch:\n%s", d.Patch)
		}
		if _, err := exec.LookPath("git"); err == nil {
			dir := t.TempDir()
			writeDiskFile(t, dir, "x", "same\n")
			writeDiskFile(t, dir, "x\ty", "same\n")
			applyPatchWithGit(t, dir, d.Patch)
			if got := readDiskFile(t, filepath.Join(dir, "x")); got != "same\n" {
				t.Fatalf("unrelated file x was modified by tabbed patch: %q", got)
			}
			if got := readDiskFile(t, filepath.Join(dir, "x\ty")); got != "changed\n" {
				t.Fatalf("target file x\\ty = %q, want changed\\n", got)
			}
		}
	})

	t.Run("large_diff_exceeding_myers_budget_falls_back_cleanly", func(t *testing.T) {
		var oldB, newB strings.Builder
		for i := range 2000 {
			_, _ = fmt.Fprintf(&oldB, "old-%04d\n", i)
			_, _ = fmt.Fprintf(&newB, "new-%04d\n", i)
		}
		d := workspace.BuildUnifiedDiff("huge.txt", oldB.String(), newB.String(), false)
		if d.AddedLines != 2000 || d.RemovedLines != 2000 || !strings.Contains(d.Patch, "@@ -1,2000 +1,2000 @@") {
			t.Fatalf("unexpected huge diff fallback: added=%d removed=%d", d.AddedLines, d.RemovedLines)
		}
		if _, err := exec.LookPath("git"); err == nil {
			dir := t.TempDir()
			writeDiskFile(t, dir, "huge.txt", oldB.String())
			applyPatchWithGit(t, dir, d.Patch)
			if got := readDiskFile(t, filepath.Join(dir, "huge.txt")); got != newB.String() {
				t.Fatalf("git apply large fallback patch did not produce exact new content")
			}
		}
	})
}

func applyPatchWithGit(t *testing.T, dir, patch string) {
	t.Helper()
	patchFile := filepath.Join(t.TempDir(), "change.patch")
	if err := os.WriteFile(patchFile, []byte(patch), 0o600); err != nil {
		t.Fatalf("write patch file: %v", err)
	}
	cmd := exec.Command("git", "apply", "--whitespace=nowarn", patchFile)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git apply failed: %v\noutput: %s\npatch:\n%s", err, string(out), patch)
	}
}
