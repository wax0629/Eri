package workspace

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestSortHostDirCandidatesTieBreak(t *testing.T) {
	t.Parallel()

	raw := []string{".beta", ".Alpha", "beta", "alpha", "Alpha", ".alpha", "Beta"}
	cands := make([]hostDirCandidate, len(raw))
	for i, name := range raw {
		cands[i] = hostDirCandidate{name: name, lowerName: strings.ToLower(name), hidden: strings.HasPrefix(name, ".")}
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

func TestExpandHomeDirRawForSep(t *testing.T) {
	t.Parallel()

	if got := expandHomeDirRawForSep("/Users/alice", `~/foo\bar`, '/'); got != `/Users/alice/foo\bar` {
		t.Fatalf("unix backslash = %q", got)
	}
	if got := expandHomeDirRawForSep("/Users/alice", "~/alias/..", '/'); got != "/Users/alice/alias/.." {
		t.Fatalf("unix dotdot must not collapse = %q", got)
	}
	if got := expandHomeDirRawForSep(`C:\Users\alice`, `~\foo\bar`, '\\'); got != `C:\Users\alice\foo\bar` {
		t.Fatalf("windows expand = %q", got)
	}
}

func TestClassifyHostFSErrFallbacks(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		err     error
		wantErr error
	}{
		{"read-only fs text", errors.New("mkdir /x: read-only file system"), ErrPermissionDenied},
		{"write protected text", errors.New("media is write protected"), ErrPermissionDenied},
		{"windows invalid dir text", errors.New("directory name is invalid"), ErrNotDirectory},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := classifyHostFSErr(tc.err); !errors.Is(got, tc.wantErr) {
				t.Fatalf("classifyHostFSErr(%v) = %v, want %v", tc.err, got, tc.wantErr)
			}
		})
	}
}
