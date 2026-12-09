package builtin_test

import (
	"io/fs"
	"testing"

	"github.com/wax0629/eri/internal/builtin"
)

func TestSkillsFS(t *testing.T) {
	t.Parallel()

	fsys, err := builtin.SkillsFS()
	if err != nil {
		t.Fatalf("SkillsFS() unexpected error: %v", err)
	}
	entries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		t.Fatalf("ReadDir(.) unexpected error: %v", err)
	}
	if len(entries) == 0 {
		t.Fatal("SkillsFS() returned empty directory; expected at least placeholder entry")
	}
}
