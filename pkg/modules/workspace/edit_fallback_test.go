package workspace_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/wax0629/eri/pkg/modules/workspace"
)

func TestEditFile_CRLFFallbackPreservesLineEndings(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name           string
		initial        string
		oldText        string
		newText        string
		wantDisk       string
		wantRemoved    int
		wantAdded      int
		wantPureCRLF   bool
		wantNoDoubleCR bool
		wantPureLF     bool
	}{
		{
			name:           "multiline LF edit on CRLF file keeps full CRLF and clean diff",
			initial:        "alpha\r\nbeta\r\ngamma\r\ndelta\r\n",
			oldText:        "beta\ngamma",
			newText:        "beta\nGAMMA_1\nGAMMA_2",
			wantDisk:       "alpha\r\nbeta\r\nGAMMA_1\r\nGAMMA_2\r\ndelta\r\n",
			wantRemoved:    1,
			wantAdded:      2,
			wantPureCRLF:   true,
			wantNoDoubleCR: true,
		},
		{
			name:           "single line with trailing LF consumes full CRLF without orphan CR",
			initial:        "one\r\ntwo\r\nthree\r\n",
			oldText:        "two\n",
			newText:        "TWO_A\nTWO_B\n",
			wantDisk:       "one\r\nTWO_A\r\nTWO_B\r\nthree\r\n",
			wantRemoved:    1,
			wantAdded:      2,
			wantPureCRLF:   true,
			wantNoDoubleCR: true,
		},
		{
			name:           "leading LF consumes preceding CRLF cleanly without CRCRLF",
			initial:        "one\r\ntwo\r\nthree\r\n",
			oldText:        "\ntwo\nthree",
			newText:        "\nTWO\nTHREE",
			wantDisk:       "one\r\nTWO\r\nTHREE\r\n",
			wantRemoved:    2,
			wantAdded:      2,
			wantPureCRLF:   true,
			wantNoDoubleCR: true,
		},
		{
			name:           "leading and trailing LF deletion consumes both CRLFs without orphan CR",
			initial:        "one\r\ntwo\r\nthree\r\n",
			oldText:        "\ntwo\n",
			newText:        "",
			wantDisk:       "onethree\r\n",
			wantRemoved:    3,
			wantAdded:      1,
			wantPureCRLF:   true,
			wantNoDoubleCR: true,
		},
		{
			name:           "delete matched CRLF lines via empty new_text",
			initial:        "head\r\nremove1\r\nremove2\r\ntail\r\n",
			oldText:        "remove1\nremove2\n",
			newText:        "",
			wantDisk:       "head\r\ntail\r\n",
			wantRemoved:    2,
			wantAdded:      0,
			wantPureCRLF:   true,
			wantNoDoubleCR: true,
		},
		{
			name:           "collapse multiple CRLF lines into single line",
			initial:        "head\r\na\r\nb\r\ntail\r\n",
			oldText:        "a\nb",
			newText:        "ab",
			wantDisk:       "head\r\nab\r\ntail\r\n",
			wantRemoved:    2,
			wantAdded:      1,
			wantPureCRLF:   true,
			wantNoDoubleCR: true,
		},
		{
			name:           "UTF-8 BOM and multibyte characters preserved with CRLF",
			initial:        "\xef\xbb\xbf标题\r\n第一行\r\n第二行\r\n结尾\r\n",
			oldText:        "第一行\n第二行",
			newText:        "第一行-改\n第二行-改",
			wantDisk:       "\xef\xbb\xbf标题\r\n第一行-改\r\n第二行-改\r\n结尾\r\n",
			wantRemoved:    2,
			wantAdded:      2,
			wantPureCRLF:   true,
			wantNoDoubleCR: true,
		},
		{
			name:         "standalone CR before CRLF maps byte offsets accurately",
			initial:      "progress\r\r\nold1\r\nold2\r\ndone\r\n",
			oldText:      "old1\nold2",
			newText:      "new1\nnew2",
			wantDisk:     "progress\r\r\nnew1\r\nnew2\r\ndone\r\n",
			wantRemoved:  2,
			wantAdded:    2,
			wantPureCRLF: true,
		},
		{
			name:        "LF file edited with CRLF old_text and new_text aligns back to LF",
			initial:     "alpha\nbeta\ngamma\n",
			oldText:     "beta\r\ngamma",
			newText:     "BETA\r\nGAMMA",
			wantDisk:    "alpha\nBETA\nGAMMA\n",
			wantRemoved: 2,
			wantAdded:   2,
			wantPureLF:  true,
		},
		{
			name:           "mixed CRLF and LF inside new_text never produces CRCRLF",
			initial:        "start\r\nold1\r\nold2\r\nend\r\n",
			oldText:        "old1\nold2",
			newText:        "new1\r\nnew2\nnew3",
			wantDisk:       "start\r\nnew1\r\nnew2\r\nnew3\r\nend\r\n",
			wantRemoved:    2,
			wantAdded:      3,
			wantPureCRLF:   true,
			wantNoDoubleCR: true,
		},
		{
			name:           "CRLF file without trailing newline at EOF",
			initial:        "line1\r\nline2",
			oldText:        "line1\nline2",
			newText:        "LINE1\nLINE2",
			wantDisk:       "LINE1\r\nLINE2",
			wantRemoved:    2,
			wantAdded:      2,
			wantPureCRLF:   true,
			wantNoDoubleCR: true,
		},
		{
			name:           "blank CRLF lines matched via LF newlines only",
			initial:        "a\r\n\r\nb\r\n",
			oldText:        "\n\n",
			newText:        "\n",
			wantDisk:       "a\r\nb\r\n",
			wantRemoved:    1,
			wantAdded:      0,
			wantPureCRLF:   true,
			wantNoDoubleCR: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			env := openTestEnv(t)
			proj, sess := createProjectAndSession(t, env.store)
			wsDir := t.TempDir()
			diskPath := writeDiskFile(t, wsDir, "target.txt", tc.initial)
			if _, err := env.mgr.BindProjectDir(ctx, proj.ID, wsDir); err != nil {
				t.Fatalf("BindProjectDir: %v", err)
			}

			r0, err := env.mgr.ReadFile(ctx, workspace.ReadFileRequest{SessionID: sess.ID, Path: "target.txt"})
			if err != nil {
				t.Fatalf("ReadFile initial: %v", err)
			}

			ed, err := env.mgr.EditFile(ctx, workspace.EditFileRequest{
				SessionID:       sess.ID,
				Path:            "target.txt",
				OldText:         tc.oldText,
				NewText:         tc.newText,
				ExpectedVersion: r0.Version,
			})
			if err != nil {
				t.Fatalf("EditFile: %v", err)
			}
			if !ed.LineEndingNormalized {
				t.Fatalf("LineEndingNormalized = false, want true")
			}
			if ed.Replacements != 1 {
				t.Fatalf("Replacements = %d, want 1", ed.Replacements)
			}
			if ed.PreviousVersion != r0.Version || ed.Version != workspace.ContentVersion([]byte(tc.wantDisk)) {
				t.Fatalf("version mismatch: prev=%q cur=%q want=%q", ed.PreviousVersion, ed.Version, workspace.ContentVersion([]byte(tc.wantDisk)))
			}
			if ed.Diff.RemovedLines != tc.wantRemoved || ed.Diff.AddedLines != tc.wantAdded {
				t.Fatalf("diff lines = (-%d, +%d), want (-%d, +%d)\npatch:\n%s",
					ed.Diff.RemovedLines, ed.Diff.AddedLines, tc.wantRemoved, tc.wantAdded, ed.Diff.Patch)
			}

			gotDisk := readDiskFile(t, diskPath)
			if gotDisk != tc.wantDisk {
				t.Fatalf("disk content = %q, want %q", gotDisk, tc.wantDisk)
			}
			if tc.wantPureCRLF && strings.Contains(strings.ReplaceAll(gotDisk, "\r\n", ""), "\n") {
				t.Fatalf("expected pure CRLF file, found bare LF in %q", gotDisk)
			}
			if tc.wantNoDoubleCR && strings.Contains(gotDisk, "\r\r\n") {
				t.Fatalf("found malformed CRCRLF sequence in %q", gotDisk)
			}
			if tc.wantPureLF && strings.Contains(gotDisk, "\r") {
				t.Fatalf("expected pure LF file, found CR in %q", gotDisk)
			}
		})
	}
}

func TestEditPath_CRLFFallbackOnHostPath(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := openTestEnv(t)
	_, sess := createProjectAndSession(t, env.store)

	outsideDir := t.TempDir()
	outsideFile := writeDiskFile(t, outsideDir, "windows.ini", "[core]\r\nmode=dev\r\nretries=3\r\n")

	r0, err := env.mgr.ReadPath(ctx, workspace.ReadFileRequest{SessionID: sess.ID, Path: outsideFile})
	if err != nil {
		t.Fatalf("ReadPath: %v", err)
	}

	ed, err := env.mgr.EditPath(ctx, workspace.EditFileRequest{
		SessionID:       sess.ID,
		Path:            outsideFile,
		OldText:         "mode=dev\nretries=3",
		NewText:         "mode=prod\nretries=5",
		ExpectedVersion: r0.Version,
	})
	if err != nil {
		t.Fatalf("EditPath CRLF fallback: %v", err)
	}
	if !ed.LineEndingNormalized || ed.Replacements != 1 {
		t.Fatalf("unexpected EditPath result: %+v", ed)
	}
	want := "[core]\r\nmode=prod\r\nretries=5\r\n"
	if got := readDiskFile(t, filepath.Clean(outsideFile)); got != want {
		t.Fatalf("disk content = %q, want %q", got, want)
	}
}

func TestEditFile_Tier1ExactMatchTakesPrecedenceAndJSONCompatibility(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := openTestEnv(t)
	proj, sess := createProjectAndSession(t, env.store)
	wsDir := t.TempDir()
	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, wsDir); err != nil {
		t.Fatalf("BindProjectDir: %v", err)
	}

	// 1. Mixed file containing both CRLF and LF copies: Tier 1 exact match hits the unique LF copy
	// directly without triggering Tier 2 or falsely reporting ambiguity.
	mixedPath := writeDiskFile(t, wsDir, "mixed.txt", "foo\r\nbar\r\n---\nfoo\nbar\n")
	edExact, err := env.mgr.EditFile(ctx, workspace.EditFileRequest{
		SessionID: sess.ID,
		Path:      "mixed.txt",
		OldText:   "foo\nbar",
		NewText:   "FOO\nBAR",
	})
	if err != nil {
		t.Fatalf("EditFile Tier 1 exact match on mixed file: %v", err)
	}
	if edExact.LineEndingNormalized || edExact.Replacements != 1 {
		t.Fatalf("expected Tier 1 exact match (LineEndingNormalized=false), got %+v", edExact)
	}
	if got := readDiskFile(t, mixedPath); got != "foo\r\nbar\r\n---\nFOO\nBAR\n" {
		t.Fatalf("mixed.txt = %q, want untouched CRLF block and edited LF block", got)
	}

	// JSON compatibility: Tier 1 omits top-level line_ending_normalized via omitempty.
	rawTier1, err := json.Marshal(edExact)
	if err != nil {
		t.Fatalf("json.Marshal Tier 1: %v", err)
	}
	var tier1Fields map[string]json.RawMessage
	if err := json.Unmarshal(rawTier1, &tier1Fields); err != nil {
		t.Fatalf("json.Unmarshal Tier 1: %v", err)
	}
	if _, exists := tier1Fields["line_ending_normalized"]; exists {
		t.Fatalf("Tier 1 JSON unexpectedly included top-level line_ending_normalized: %s", rawTier1)
	}

	// 2. Explicit CRLF -> LF conversion passes Tier 1 exact match and writes LF literally.
	convertPath := writeDiskFile(t, wsDir, "convert.txt", "a\r\nb\r\n")
	edConvert, err := env.mgr.EditFile(ctx, workspace.EditFileRequest{
		SessionID: sess.ID,
		Path:      "convert.txt",
		OldText:   "a\r\nb",
		NewText:   "a\nb",
	})
	if err != nil {
		t.Fatalf("EditFile explicit CRLF->LF: %v", err)
	}
	if edConvert.LineEndingNormalized {
		t.Fatalf("explicit CRLF->LF should take Tier 1, got LineEndingNormalized=true")
	}
	if got := readDiskFile(t, convertPath); got != "a\nb\r\n" {
		t.Fatalf("convert.txt = %q, want %q", got, "a\nb\r\n")
	}

	// 3. Single-line edit without newlines on CRLF file takes Tier 1.
	crlfPath := writeDiskFile(t, wsDir, "single.txt", "alpha\r\nbeta\r\n")
	edSingle, err := env.mgr.EditFile(ctx, workspace.EditFileRequest{
		SessionID: sess.ID,
		Path:      "single.txt",
		OldText:   "beta",
		NewText:   "BETA",
	})
	if err != nil {
		t.Fatalf("EditFile single-line on CRLF: %v", err)
	}
	if edSingle.LineEndingNormalized || readDiskFile(t, crlfPath) != "alpha\r\nBETA\r\n" {
		t.Fatalf("single-line edit on CRLF = (%+v, disk=%q)", edSingle, readDiskFile(t, crlfPath))
	}

	// 4. Tier 2 JSON explicitly records top-level line_ending_normalized as boolean true.
	edFallback, err := env.mgr.EditFile(ctx, workspace.EditFileRequest{
		SessionID: sess.ID,
		Path:      "single.txt",
		OldText:   "alpha\nBETA",
		NewText:   "ALPHA\nBETA2",
	})
	if err != nil {
		t.Fatalf("EditFile Tier 2: %v", err)
	}
	rawTier2, err := json.Marshal(edFallback)
	if err != nil {
		t.Fatalf("json.Marshal Tier 2: %v", err)
	}
	var tier2Fields map[string]json.RawMessage
	if err := json.Unmarshal(rawTier2, &tier2Fields); err != nil {
		t.Fatalf("json.Unmarshal Tier 2: %v", err)
	}
	rawFlag, exists := tier2Fields["line_ending_normalized"]
	if !exists {
		t.Fatalf("Tier 2 JSON missing top-level line_ending_normalized: %s", rawTier2)
	}
	var normalizedFlag bool
	if err := json.Unmarshal(rawFlag, &normalizedFlag); err != nil || !normalizedFlag {
		t.Fatalf("Tier 2 JSON top-level line_ending_normalized = %s (err=%v), want boolean true", rawFlag, err)
	}
}

func TestEditFile_MixedLineEndingsPreserveUntouchedRegionsAndTieBreakers(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		initial  string
		oldText  string
		newText  string
		wantDisk string
	}{
		{
			name:     "untouched LF header and footer preserved while CRLF matched block stays CRLF",
			initial:  "h1\nh2\nh3\nh4\nbody1\r\nbody2\r\nf1\nf2\n",
			oldText:  "body1\nbody2\n",
			newText:  "BODY1\nBODY2\n",
			wantDisk: "h1\nh2\nh3\nh4\nBODY1\r\nBODY2\r\nf1\nf2\n",
		},
		{
			name:     "untouched CRLF header and footer preserved while LF matched block stays LF",
			initial:  "h1\r\nh2\r\nh3\r\nbody1\nbody2\nf1\r\nf2\r\n",
			oldText:  "body1\r\nbody2\r\n",
			newText:  "BODY1\r\nBODY2\r\n",
			wantDisk: "h1\r\nh2\r\nh3\r\nBODY1\nBODY2\nf1\r\nf2\r\n",
		},
		{
			name:     "tied matched span falls back to file-dominant CRLF",
			initial:  "a\r\nb\nc\r\nd\r\n",
			oldText:  "a\nb\n",
			newText:  "A\nB\n",
			wantDisk: "A\r\nB\r\nc\r\nd\r\n",
		},
		{
			name:     "tied matched span falls back to file-dominant LF",
			initial:  "a\r\nb\nc\nd\n",
			oldText:  "a\nb\n",
			newText:  "A\nB\n",
			wantDisk: "A\nB\nc\nd\n",
		},
		{
			name:     "tied matched span and tied file break tie by first newline CRLF",
			initial:  "a\r\nb\n",
			oldText:  "a\nb\n",
			newText:  "A\nB\n",
			wantDisk: "A\r\nB\r\n",
		},
		{
			name:     "tied matched span and tied file break tie by first newline LF",
			initial:  "a\nb\r\n",
			oldText:  "a\nb\n",
			newText:  "A\nB\n",
			wantDisk: "A\nB\n",
		},
		{
			name:     "tied matched span and tied file use whole-file first newline LF over matched-span first CRLF",
			initial:  "h\na\r\nb\nend\r\n",
			oldText:  "a\nb\n",
			newText:  "A\nB\n",
			wantDisk: "h\nA\nB\nend\r\n",
		},
		{
			name:     "tied matched span and tied file use whole-file first newline CRLF over matched-span first LF",
			initial:  "h\r\na\nb\r\nend\n",
			oldText:  "a\nb\n",
			newText:  "A\nB\n",
			wantDisk: "h\r\nA\r\nB\r\nend\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			env := openTestEnv(t)
			proj, sess := createProjectAndSession(t, env.store)
			wsDir := t.TempDir()
			diskPath := writeDiskFile(t, wsDir, "mixed.txt", tc.initial)
			if _, err := env.mgr.BindProjectDir(ctx, proj.ID, wsDir); err != nil {
				t.Fatalf("BindProjectDir: %v", err)
			}

			ed, err := env.mgr.EditFile(ctx, workspace.EditFileRequest{
				SessionID: sess.ID,
				Path:      "mixed.txt",
				OldText:   tc.oldText,
				NewText:   tc.newText,
			})
			if err != nil {
				t.Fatalf("EditFile: %v", err)
			}
			if !ed.LineEndingNormalized || ed.Replacements != 1 {
				t.Fatalf("unexpected result: %+v", ed)
			}
			if got := readDiskFile(t, diskPath); got != tc.wantDisk {
				t.Fatalf("disk content = %q, want %q", got, tc.wantDisk)
			}
		})
	}
}

func TestEditFile_CRLFFallbackAmbiguityAndOverlappingChecks(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		initial string
		oldText string
		newText string
	}{
		{
			name:    "two disjoint CRLF matches without ReplaceAll",
			initial: "x\r\ny\r\nmid\r\nx\r\ny\r\n",
			oldText: "x\ny",
			newText: "X\nY",
		},
		{
			name:    "two mixed-line-ending matches when Tier 1 finds 0",
			initial: "a\r\nb\nc\r\n---\na\nb\r\nc\n",
			oldText: "a\nb\nc",
			newText: "A\nB\nC",
		},
		{
			name:    "overlapping multi-line CRLF matches",
			initial: "a\r\na\r\na\r\n",
			oldText: "a\na\n",
			newText: "b\nb\n",
		},
		{
			name:    "overlapping blank-line CRLF matches",
			initial: "\r\n\r\n\r\n",
			oldText: "\n\n",
			newText: "\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			env := openTestEnv(t)
			proj, sess := createProjectAndSession(t, env.store)
			wsDir := t.TempDir()
			diskPath := writeDiskFile(t, wsDir, "ambig.txt", tc.initial)
			if _, err := env.mgr.BindProjectDir(ctx, proj.ID, wsDir); err != nil {
				t.Fatalf("BindProjectDir: %v", err)
			}

			_, err := env.mgr.EditFile(ctx, workspace.EditFileRequest{
				SessionID:  sess.ID,
				Path:       "ambig.txt",
				OldText:    tc.oldText,
				NewText:    tc.newText,
				ReplaceAll: false,
			})
			if !errors.Is(err, workspace.ErrEditTargetAmbiguous) {
				t.Fatalf("EditFile err = %v, want ErrEditTargetAmbiguous", err)
			}
			if got := readDiskFile(t, diskPath); got != tc.initial {
				t.Fatalf("disk modified on ambiguous edit: got %q, want %q", got, tc.initial)
			}
		})
	}
}

func TestEditFile_CRLFFallbackReplaceAllAndSizeLimits(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := openTestEnv(t)
	proj, sess := createProjectAndSession(t, env.store)
	wsDir := t.TempDir()
	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, wsDir); err != nil {
		t.Fatalf("BindProjectDir: %v", err)
	}

	// 1. Pure CRLF ReplaceAll replaces all occurrences and preserves pure CRLF.
	purePath := writeDiskFile(t, wsDir, "pure.txt", "k=1\r\nv=old\r\n---\r\nk=1\r\nv=old\r\nend\r\n")
	edPure, err := env.mgr.EditFile(ctx, workspace.EditFileRequest{
		SessionID:  sess.ID,
		Path:       "pure.txt",
		OldText:    "k=1\nv=old",
		NewText:    "k=1\nv=new\nextra=true",
		ReplaceAll: true,
	})
	if err != nil {
		t.Fatalf("ReplaceAll pure CRLF: %v", err)
	}
	wantPure := "k=1\r\nv=new\r\nextra=true\r\n---\r\nk=1\r\nv=new\r\nextra=true\r\nend\r\n"
	if !edPure.LineEndingNormalized || edPure.Replacements != 2 || readDiskFile(t, purePath) != wantPure {
		t.Fatalf("ReplaceAll pure CRLF = (%+v, disk=%q), want 2 replacements and %q", edPure, readDiskFile(t, purePath), wantPure)
	}

	// 2. Mixed file ReplaceAll preserves untouched LF/CRLF regions and each matched block's local style.
	mixedInit := "lf-head\nfoo\r\nbar\r\nmid-lf\nfoo\r\nbar\r\ntail-lf\n"
	mixedPath := writeDiskFile(t, wsDir, "mixed_all.txt", mixedInit)
	edMixed, err := env.mgr.EditFile(ctx, workspace.EditFileRequest{
		SessionID:  sess.ID,
		Path:       "mixed_all.txt",
		OldText:    "foo\nbar",
		NewText:    "FOO\nBAR",
		ReplaceAll: true,
	})
	if err != nil {
		t.Fatalf("ReplaceAll mixed: %v", err)
	}
	wantMixed := "lf-head\nFOO\r\nBAR\r\nmid-lf\nFOO\r\nBAR\r\ntail-lf\n"
	if !edMixed.LineEndingNormalized || edMixed.Replacements != 2 || readDiskFile(t, mixedPath) != wantMixed {
		t.Fatalf("ReplaceAll mixed = (%+v, disk=%q), want %q", edMixed, readDiskFile(t, mixedPath), wantMixed)
	}

	// 3. Mixed file where one matched block is CRLF-dominant and another is LF-dominant (Tier 1 finds 0).
	perSpanInit := "h\na\r\nb\r\nc\n---\na\nb\nc\r\nt\n"
	perSpanPath := writeDiskFile(t, wsDir, "per_span.txt", perSpanInit)
	edPerSpan, err := env.mgr.EditFile(ctx, workspace.EditFileRequest{
		SessionID:  sess.ID,
		Path:       "per_span.txt",
		OldText:    "a\r\nb\nc", // Neither occurrence matches literally.
		NewText:    "X\nY\nZ",
		ReplaceAll: true,
	})
	if err != nil {
		t.Fatalf("ReplaceAll per-span style: %v", err)
	}
	wantPerSpan := "h\nX\r\nY\r\nZ\n---\nX\nY\nZ\r\nt\n"
	if !edPerSpan.LineEndingNormalized || edPerSpan.Replacements != 2 || readDiskFile(t, perSpanPath) != wantPerSpan {
		t.Fatalf("ReplaceAll per-span = (%+v, disk=%q), want %q", edPerSpan, readDiskFile(t, perSpanPath), wantPerSpan)
	}

	// 4. Overlapping pattern with ReplaceAll uses left-to-right non-overlapping semantics.
	overlapPath := writeDiskFile(t, wsDir, "overlap.txt", "a\r\na\r\na\r\n")
	edOverlap, err := env.mgr.EditFile(ctx, workspace.EditFileRequest{
		SessionID:  sess.ID,
		Path:       "overlap.txt",
		OldText:    "a\na\n",
		NewText:    "b\nb\n",
		ReplaceAll: true,
	})
	if err != nil {
		t.Fatalf("ReplaceAll overlapping CRLF: %v", err)
	}
	if !edOverlap.LineEndingNormalized || edOverlap.Replacements != 1 || readDiskFile(t, overlapPath) != "b\r\nb\r\na\r\n" {
		t.Fatalf("ReplaceAll overlapping = (%+v, disk=%q)", edOverlap, readDiskFile(t, overlapPath))
	}

	// 5. OOM / maxWriteBytes pre-check under Tier 2 ReplaceAll amplification.
	smallMgr, err := workspace.NewManager(env.store, workspace.WithMaxWriteBytes(128))
	if err != nil {
		t.Fatalf("NewManager smallMgr: %v", err)
	}
	ampInit := strings.Repeat("x\r\n", 30) // 90 bytes
	ampPath := writeDiskFile(t, wsDir, "amp.txt", ampInit)
	if _, err := smallMgr.EditFile(ctx, workspace.EditFileRequest{
		SessionID:  sess.ID,
		Path:       "amp.txt",
		OldText:    "x\n",
		NewText:    "1234567890\n",
		ReplaceAll: true,
	}); !errors.Is(err, workspace.ErrFileTooLarge) {
		t.Fatalf("ReplaceAll amplifying CRLF = %v, want ErrFileTooLarge", err)
	}
	if got := readDiskFile(t, ampPath); got != ampInit {
		t.Fatalf("amp.txt modified despite ErrFileTooLarge")
	}

	// 6. Exact CRLF expansion boundary: LF replacement fits limit, but CRLF-aligned bytes exceed limit by 1.
	// File "a\r\nb\r\n" (6 bytes), replace "a\nb" (4 bytes orig) with "1\n2\n3\n4" (7 bytes LF -> 10 bytes CRLF).
	// Final length = 6 - 4 + 10 = 12 bytes, whereas LF-only length would be 9 bytes.
	exactMgr, err := workspace.NewManager(env.store, workspace.WithMaxWriteBytes(11))
	if err != nil {
		t.Fatalf("NewManager exactMgr: %v", err)
	}
	boundInit := "a\r\nb\r\n"
	boundPath := writeDiskFile(t, wsDir, "bound.txt", boundInit)
	for _, replaceAll := range []bool{false, true} {
		_, err := exactMgr.EditFile(ctx, workspace.EditFileRequest{
			SessionID:  sess.ID,
			Path:       "bound.txt",
			OldText:    "a\nb",
			NewText:    "1\n2\n3\n4",
			ReplaceAll: replaceAll,
		})
		if !errors.Is(err, workspace.ErrFileTooLarge) {
			t.Fatalf("CRLF expansion boundary (replaceAll=%v) = %v, want ErrFileTooLarge", replaceAll, err)
		}
		if got := readDiskFile(t, boundPath); got != boundInit {
			t.Fatalf("bound.txt modified on replaceAll=%v despite ErrFileTooLarge", replaceAll)
		}
	}

	// 7. Adjacent matches whose normalized start/end fall directly on folded CRLF positions
	// verify advanceOrig uses strict "<" (so preceding '\r' is consumed with no stray "\r\r\n").
	adjPath := writeDiskFile(t, wsDir, "adj_crlf.txt", "a\r\nx\r\ny\r\nx\r\ny\r\n")
	edAdj, err := env.mgr.EditFile(ctx, workspace.EditFileRequest{
		SessionID:  sess.ID,
		Path:       "adj_crlf.txt",
		OldText:    "\nx\ny",
		NewText:    "\nX\nY",
		ReplaceAll: true,
	})
	if err != nil {
		t.Fatalf("ReplaceAll adjacent folded CRLF boundaries: %v", err)
	}
	wantAdj := "a\r\nX\r\nY\r\nX\r\nY\r\n"
	if !edAdj.LineEndingNormalized || edAdj.Replacements != 2 || readDiskFile(t, adjPath) != wantAdj {
		t.Fatalf("ReplaceAll adjacent boundaries = (%+v, disk=%q), want 2 replacements and %q", edAdj, readDiskFile(t, adjPath), wantAdj)
	}

	// 8. Shrinking ReplaceAll on a file larger than maxWriteBytes: verifies negative deltas
	// interact safely with emittedSoFar early exit and exact post-CRLF limit enforcement.
	shrinkMgr, err := workspace.NewManager(env.store, workspace.WithMaxWriteBytes(20))
	if err != nil {
		t.Fatalf("NewManager shrinkMgr: %v", err)
	}
	shrinkInit := strings.Repeat("long\r\n", 5) // 30 bytes > 20-byte write limit
	shrinkPath := writeDiskFile(t, wsDir, "shrink.txt", shrinkInit)
	if _, err := shrinkMgr.EditFile(ctx, workspace.EditFileRequest{
		SessionID:  sess.ID,
		Path:       "shrink.txt",
		OldText:    "long\n",
		NewText:    "abc\n", // 5 * len("abc\r\n") = 25 bytes > 20
		ReplaceAll: true,
	}); !errors.Is(err, workspace.ErrFileTooLarge) {
		t.Fatalf("ReplaceAll shrinking above limit = %v, want ErrFileTooLarge", err)
	}
	if got := readDiskFile(t, shrinkPath); got != shrinkInit {
		t.Fatalf("shrink.txt modified despite ErrFileTooLarge: %q", got)
	}
	edShrink, err := shrinkMgr.EditFile(ctx, workspace.EditFileRequest{
		SessionID:  sess.ID,
		Path:       "shrink.txt",
		OldText:    "long\n",
		NewText:    "ab\n", // 5 * len("ab\r\n") = 20 bytes == limit
		ReplaceAll: true,
	})
	if err != nil {
		t.Fatalf("ReplaceAll shrinking to exact limit: %v", err)
	}
	wantShrink := strings.Repeat("ab\r\n", 5)
	if !edShrink.LineEndingNormalized || edShrink.Replacements != 5 || readDiskFile(t, shrinkPath) != wantShrink {
		t.Fatalf("ReplaceAll shrinking = (%+v, disk=%q), want 5 replacements and %q", edShrink, readDiskFile(t, shrinkPath), wantShrink)
	}
}

func TestEditFile_CRLFFallbackRejectsUnsafeFuzzyMatchesAndNoOp(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		initial string
		oldText string
		newText string
	}{
		{
			name:    "trailing spaces mismatch is not fuzzily matched",
			initial: "line1  \r\nline2\r\n",
			oldText: "line1\nline2",
			newText: "LINE1\nLINE2",
		},
		{
			name:    "Unicode curly quotes mismatch is not fuzzily matched",
			initial: "msg = “hello”\r\nnext\r\n",
			oldText: "msg = \"hello\"\nnext",
			newText: "msg = \"world\"\nnext",
		},
		{
			name:    "indentation mismatch is not fuzzily matched",
			initial: "\tfunc main()\r\n\t{}\r\n",
			oldText: "    func main()\n    {}",
			newText: "    func run()\n    {}",
		},
		{
			name:    "no-op LF-to-CRLF request on already-CRLF file returns not found",
			initial: "a\r\nb\r\n",
			oldText: "a\nb",
			newText: "a\r\nb",
		},
		{
			name:    "no-op CRLF-to-LF request on already-LF file returns not found",
			initial: "a\nb\n",
			oldText: "a\r\nb",
			newText: "a\nb",
		},
		{
			name:    "nonexistent target in CRLF file returns not found",
			initial: "alpha\r\nbeta\r\n",
			oldText: "gamma\ndelta",
			newText: "GAMMA\nDELTA",
		},
		{
			name:    "pure LF file with nonexistent LF target takes fast exit",
			initial: "alpha\nbeta\n",
			oldText: "gamma\ndelta",
			newText: "GAMMA\nDELTA",
		},
		{
			name:    "single-line missing target in CRLF file takes zero-alloc fast exit",
			initial: "alpha\r\nbeta\r\n",
			oldText: "missingSymbol",
			newText: "replacedSymbol",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			env := openTestEnv(t)
			proj, sess := createProjectAndSession(t, env.store)
			wsDir := t.TempDir()
			diskPath := writeDiskFile(t, wsDir, "strict.txt", tc.initial)
			if _, err := env.mgr.BindProjectDir(ctx, proj.ID, wsDir); err != nil {
				t.Fatalf("BindProjectDir: %v", err)
			}

			_, err := env.mgr.EditFile(ctx, workspace.EditFileRequest{
				SessionID: sess.ID,
				Path:      "strict.txt",
				OldText:   tc.oldText,
				NewText:   tc.newText,
			})
			if !errors.Is(err, workspace.ErrEditTargetNotFound) {
				t.Fatalf("EditFile err = %v, want ErrEditTargetNotFound", err)
			}
			if got := readDiskFile(t, diskPath); got != tc.initial {
				t.Fatalf("disk modified on rejected edit: got %q, want %q", got, tc.initial)
			}
		})
	}
}

func TestInvariant8_CRLFFallbackVersionLockConcurrencyAndBinaryGuard(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := openTestEnv(t)
	proj, sess := createProjectAndSession(t, env.store)
	wsDir := t.TempDir()
	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, wsDir); err != nil {
		t.Fatalf("BindProjectDir: %v", err)
	}

	// Binary file containing CRLF is still rejected with ErrBinaryFile before matching.
	writeDiskFile(t, wsDir, "bin_crlf.dat", "a\r\nb\x00c\r\n")
	if _, err := env.mgr.EditFile(ctx, workspace.EditFileRequest{
		SessionID: sess.ID,
		Path:      "bin_crlf.dat",
		OldText:   "a\nb",
		NewText:   "A\nB",
	}); !errors.Is(err, workspace.ErrBinaryFile) {
		t.Fatalf("EditFile binary with CRLF = %v, want ErrBinaryFile", err)
	}

	// Stale ExpectedVersion is rejected with ErrVersionConflict before Tier 2 writes.
	diskPath := writeDiskFile(t, wsDir, "shared_crlf.txt", "header\r\ncount=0\r\nfooter\r\n")
	r0, err := env.mgr.ReadFile(ctx, workspace.ReadFileRequest{SessionID: sess.ID, Path: "shared_crlf.txt"})
	if err != nil {
		t.Fatalf("ReadFile initial: %v", err)
	}
	if _, err := env.mgr.EditFile(ctx, workspace.EditFileRequest{
		SessionID:       sess.ID,
		Path:            "shared_crlf.txt",
		OldText:         "header\ncount=0",
		NewText:         "header\ncount=999",
		ExpectedVersion: "sha256:stale",
	}); !errors.Is(err, workspace.ErrVersionConflict) {
		t.Fatalf("EditFile stale version on CRLF = %v, want ErrVersionConflict", err)
	}

	// Concurrent Tier 2 edits sharing the same ExpectedVersion serialize cleanly: strictly 1 wins.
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
			res, err := env.mgr.EditFile(ctx, workspace.EditFileRequest{
				SessionID:       sess.ID,
				Path:            "shared_crlf.txt",
				OldText:         "header\ncount=0",
				NewText:         fmt.Sprintf("header\ncount=%d", id+1),
				ExpectedVersion: r0.Version,
			})
			switch {
			case err == nil:
				if !res.LineEndingNormalized {
					mu.Lock()
					if otherErr == nil {
						otherErr = fmt.Errorf("winner %d expected LineEndingNormalized=true", id)
					}
					mu.Unlock()
					return
				}
				succeeded.Add(1)
				mu.Lock()
				winnerTxt = fmt.Sprintf("header\r\ncount=%d\r\nfooter\r\n", id+1)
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
		t.Fatalf("unexpected concurrent CRLF edit error: %v", otherErr)
	}
	if succeeded.Load() != 1 || conflicts.Load() != workers-1 {
		t.Fatalf("concurrent CRLF edit: succeeded=%d conflicts=%d, want 1 / %d", succeeded.Load(), conflicts.Load(), workers-1)
	}
	if got := readDiskFile(t, diskPath); got != winnerTxt {
		t.Fatalf("disk content = %q, want %q", got, winnerTxt)
	}
}
