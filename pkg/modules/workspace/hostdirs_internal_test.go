package workspace

import (
	"slices"
	"strings"
	"testing"
)

func TestSortHostDirCandidatesTieBreak(t *testing.T) {
	t.Parallel()

	raw := []string{".beta", ".Alpha", "beta", "alpha", "Alpha", ".alpha", "Beta"}
	cands := make([]hostDirCandidate, len(raw))
	for i, name := range raw {
		cands[i] = hostDirCandidate{
			name:      name,
			lowerName: strings.ToLower(name),
			hidden:    strings.HasPrefix(name, "."),
		}
	}
	sortHostDirCandidates(cands)

	got := make([]string, len(cands))
	for i, c := range cands {
		got[i] = c.name
	}
	want := []string{"Alpha", "alpha", "Beta", "beta", ".Alpha", ".alpha", ".beta"}
	if !slices.Equal(got, want) {
		t.Fatalf("sorted = %v, want %v", got, want)
	}
}
