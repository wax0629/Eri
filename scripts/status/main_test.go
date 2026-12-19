package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseGitHubRemote(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{"https://github.com/wax0629/Eri.git", "wax0629/Eri"},
		{"https://github.com/wax0629/Eri", "wax0629/Eri"},
		{"git@github.com:wax0629/Eri.git", "wax0629/Eri"},
		{"ssh://git@github.com/wax0629/Eri.git", "wax0629/Eri"},
	}
	for _, tc := range cases {
		got, err := parseGitHubRemote(tc.raw)
		if err != nil || got != tc.want {
			t.Fatalf("parseGitHubRemote(%q) = (%q, %v), want %q", tc.raw, got, err, tc.want)
		}
	}
	if _, err := parseGitHubRemote("https://example.com/foo/bar.git"); err == nil {
		t.Fatal("expected error for non-github remote")
	}
}

func TestParseGitHubIssuesJSON(t *testing.T) {
	raw := []byte(`{
	  "data": {
	    "repository": {
	      "issues": {
	        "nodes": [
	          {
	            "number": 5,
	            "title": "Proposal: Arch",
	            "body": "baseline",
	            "state": "OPEN",
	            "labels": {"nodes": [{"name": "Resolution"}]},
	            "subIssuesSummary": {"total": 0, "completed": 0, "percentCompleted": 0}
	          },
	          {
	            "number": 6,
	            "title": "Proposal: Eng Spec",
	            "body": "permanent baseline",
	            "state": "OPEN",
	            "labels": {"nodes": [{"name": "Resolution"}]},
	            "subIssuesSummary": {"total": 10, "completed": 10, "percentCompleted": 100}
	          },
	          {
	            "number": 152,
	            "title": "Slice 2B: Local Exec",
	            "body": "<!-- eri:auto-progress:start -->\n<!-- eri:auto-progress:end -->",
	            "state": "OPEN",
	            "milestone": {"title": "Preview 2"},
	            "parent": {"number": 165},
	            "subIssuesSummary": {"total": 7, "completed": 7, "percentCompleted": 100},
	            "subIssues": {"nodes": [{"number": 155, "title": "done", "state": "CLOSED"}]}
	          },
	          {
	            "number": 166,
	            "title": "Slice 2C: Reliability",
	            "body": "no anchors yet",
	            "state": "OPEN",
	            "milestone": {"title": "V1"},
	            "parent": {"number": 165},
	            "subIssuesSummary": {"total": 6, "completed": 4, "percentCompleted": 66},
	            "subIssues": {"nodes": [
	              {"number": 181, "title": "host", "state": "OPEN"},
	              {"number": 177, "title": "done", "state": "CLOSED"}
	            ]}
	          },
	          {
	            "number": 191,
	            "title": "fix(web): ssrf",
	            "body": "bug",
	            "state": "OPEN",
	            "labels": {"nodes": [{"name": "bug"}]},
	            "subIssuesSummary": {"total": 0, "completed": 0, "percentCompleted": 0}
	          }
	        ]
	      }
	    }
	  }
	}`)

	slices, standalone, err := parseGitHubIssuesJSON(raw)
	if err != nil {
		t.Fatalf("parseGitHubIssuesJSON: %v", err)
	}
	if len(slices) != 2 {
		t.Fatalf("got %d slices, want 2", len(slices))
	}
	if !slices[0].ReadyForAccept || !slices[0].TrackingAnchorOK {
		t.Fatalf("expected #152 ready for acceptance with anchor OK: %+v", slices[0])
	}
	if slices[1].ReadyForAccept || len(slices[1].OpenSubIssues) != 1 || slices[1].OpenSubIssues[0].Number != 181 {
		t.Fatalf("unexpected #166 slice status: %+v", slices[1])
	}
	if len(standalone) != 1 || standalone[0].Number != 191 {
		t.Fatalf("expected only #191 standalone (Resolution #5 excluded), got: %+v", standalone)
	}
}

func TestCorrelateWorktreesAndPRs(t *testing.T) {
	porcelain := strings.Join([]string{
		"worktree /repo/eri",
		"HEAD abcdef1234567890",
		"branch refs/heads/main",
		"",
		"worktree /repo/eri/.worktrees/pr186-web",
		"HEAD 1111111222222222",
		"branch refs/heads/feat/2b-web",
		"",
		"worktree /repo/eri/.worktrees/wip-local",
		"HEAD 3333333444444444",
		"branch refs/heads/fix/local",
	}, "\n")

	wts := parseWorktreePorcelain(porcelain)
	if len(wts) != 3 || !wts[0].IsMain || wts[1].Branch != "feat/2b-web" {
		t.Fatalf("unexpected parsed worktrees: %+v", wts)
	}
	wts[2].AheadMain = 2

	prs := []prSummary{
		{Number: 186, Branch: "feat/2b-web", State: "MERGED", CI: "PASS", Title: "web worktree"},
		{Number: 199, Branch: "feat/remote-only", State: "OPEN", CI: "FAIL", Title: "remote pr"},
	}

	correlated, remoteOnly := correlateWorktreesAndPRs(wts, prs)
	if !strings.Contains(correlated[1].StatusSummary, "MERGED #186 -> safe to clean") {
		t.Fatalf("unexpected merged status summary: %q", correlated[1].StatusSummary)
	}
	if !strings.Contains(correlated[2].StatusSummary, "LOCAL WIP") {
		t.Fatalf("unexpected wip status summary: %q", correlated[2].StatusSummary)
	}
	if len(remoteOnly) != 1 || remoteOnly[0].Number != 199 {
		t.Fatalf("expected remoteOnly PR #199, got: %+v", remoteOnly)
	}

	rep := statusReport{Worktrees: correlated}
	actions := collectActions(&rep)
	if len(actions) != 1 || !strings.Contains(actions[0], "CLEANUP: remove merged worktree pr186-web") {
		t.Fatalf("unexpected actions: %+v", actions)
	}
}

func TestScanModulesAndOfflineRun(t *testing.T) {
	dir := t.TempDir()
	stubDir := filepath.Join(dir, "alpha")
	activeDir := filepath.Join(dir, "beta")
	if err := os.MkdirAll(stubDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(activeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stubDir, "doc.go"), []byte("package alpha\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(activeDir, "svc.go"), []byte(strings.Repeat("// line\n", 40)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(activeDir, "svc_test.go"), []byte("package beta\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	mods, err := scanModules(dir)
	if err != nil {
		t.Fatalf("scanModules: %v", err)
	}
	if len(mods) != 2 || mods[0].Name != "beta" || mods[0].Status != "active" || mods[1].Name != "alpha" || mods[1].Status != "stub" {
		t.Fatalf("unexpected modules: %+v", mods)
	}

	// Verify offline JSON run against current real repository.
	var buf bytes.Buffer
	if err := run(options{root: filepath.Join("..", ".."), asJSON: true, offline: true}, &buf); err != nil {
		t.Fatalf("offline run failed: %v", err)
	}
	var decoded statusReport
	if err := json.Unmarshal(buf.Bytes(), &decoded); err != nil {
		t.Fatalf("invalid json output: %v", err)
	}
	if len(decoded.Modules) == 0 || len(decoded.Worktrees) == 0 {
		t.Fatalf("expected non-empty modules and worktrees: %+v", decoded)
	}
}
