package workspace_test

import (
	"fmt"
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

	t.Run("large_diff_exceeding_myers_bound_falls_back_cleanly", func(t *testing.T) {
		var oldB, newB strings.Builder
		for i := range 2200 {
			_, _ = fmt.Fprintf(&oldB, "old-%04d\n", i)
			_, _ = fmt.Fprintf(&newB, "new-%04d\n", i)
		}
		d := workspace.BuildUnifiedDiff("huge.txt", oldB.String(), newB.String(), false)
		if d.AddedLines != 2200 || d.RemovedLines != 2200 || !strings.Contains(d.Patch, "@@ -1,2200 +1,2200 @@") {
			t.Fatalf("unexpected huge diff fallback: added=%d removed=%d", d.AddedLines, d.RemovedLines)
		}
	})
}
