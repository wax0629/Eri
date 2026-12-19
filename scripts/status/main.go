// Command status aggregates Eri's local worktrees, remote GitHub slices/PRs,
// and pkg/modules/* code realization metrics into a read-only terminal or JSON view.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

type statusReport struct {
	GeneratedAt     string          `json:"generated_at"`
	Repo            string          `json:"repo,omitempty"`
	GitHubAvailable bool            `json:"github_available"`
	GitHubWarning   string          `json:"github_warning,omitempty"`
	Slices          []sliceStatus   `json:"slices"`
	StandaloneOpen  []issueRef      `json:"standalone_open"`
	Worktrees       []worktreeEntry `json:"worktrees"`
	RemoteOnlyPRs   []prSummary     `json:"remote_only_prs"`
	Modules         []moduleMetrics `json:"modules"`
	Tools           moduleMetrics   `json:"tools"`
	Actions         []string        `json:"actions"`
}

type sliceStatus struct {
	Number           int        `json:"number"`
	Title            string     `json:"title"`
	Milestone        string     `json:"milestone,omitempty"`
	ParentNumber     int        `json:"parent_number,omitempty"`
	Labels           []string   `json:"labels,omitempty"`
	Completed        int        `json:"completed"`
	Total            int        `json:"total"`
	Percent          int        `json:"percent"`
	ReadyForAccept   bool       `json:"ready_for_acceptance"`
	OpenSubIssues    []issueRef `json:"open_sub_issues,omitempty"`
	HasAutoProgress  bool       `json:"has_auto_progress"`
	TrackingAnchorOK bool       `json:"tracking_anchor_ok"`
}

type issueRef struct {
	Number    int      `json:"number"`
	Title     string   `json:"title"`
	State     string   `json:"state,omitempty"`
	Milestone string   `json:"milestone,omitempty"`
	Labels    []string `json:"labels,omitempty"`
}

type worktreeEntry struct {
	Name          string `json:"name"`
	Path          string `json:"path"`
	Branch        string `json:"branch"`
	Head          string `json:"head"`
	IsMain        bool   `json:"is_main"`
	DirtyCount    int    `json:"dirty_count"`
	AheadMain     int    `json:"ahead_main"`
	BehindMain    int    `json:"behind_main"`
	PRNumber      int    `json:"pr_number,omitempty"`
	PRState       string `json:"pr_state,omitempty"`
	PRDraft       bool   `json:"pr_draft,omitempty"`
	PRCI          string `json:"pr_ci,omitempty"`
	PRTitle       string `json:"pr_title,omitempty"`
	StatusSummary string `json:"status_summary"`
}

type prSummary struct {
	Number  int    `json:"number"`
	Branch  string `json:"branch"`
	State   string `json:"state"`
	IsDraft bool   `json:"is_draft"`
	CI      string `json:"ci"`
	Title   string `json:"title"`
}

type moduleMetrics struct {
	Name      string `json:"name"`
	ProdFiles int    `json:"prod_files"`
	TestFiles int    `json:"test_files"`
	ProdLOC   int    `json:"prod_loc"`
	Status    string `json:"status"`
}

type options struct {
	root    string
	asJSON  bool
	offline bool
}

func main() {
	var opts options
	flag.StringVar(&opts.root, "root", ".", "repository root directory")
	flag.BoolVar(&opts.asJSON, "json", false, "output structured JSON")
	flag.BoolVar(&opts.offline, "offline", false, "skip remote GitHub queries")
	flag.Parse()

	if err := run(opts, os.Stdout); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "status failed: %v\n", err)
		os.Exit(1)
	}
}

func run(opts options, w io.Writer) error {
	absRoot, err := filepath.Abs(opts.root)
	if err != nil {
		return fmt.Errorf("resolve root: %w", err)
	}

	rep := statusReport{
		GeneratedAt: time.Now().UTC().Format(time.RFC3339),
	}

	repoSlug, err := detectGitHubRepo(absRoot)
	if err == nil {
		rep.Repo = repoSlug
	}

	var allPRs []prSummary
	if !opts.offline && rep.Repo != "" {
		owner, name, ok := strings.Cut(rep.Repo, "/")
		if ok {
			slices, standalone, ghErr := fetchGitHubIssues(absRoot, owner, name)
			if ghErr != nil {
				rep.GitHubWarning = ghErr.Error()
			} else {
				rep.GitHubAvailable = true
				rep.Slices = slices
				rep.StandaloneOpen = standalone
				prs, prErr := fetchGitHubPRs(absRoot, rep.Repo)
				if prErr != nil {
					rep.GitHubWarning = prErr.Error()
				} else {
					allPRs = prs
				}
			}
		}
	} else if opts.offline {
		rep.GitHubWarning = "offline mode (--offline)"
	}

	wts, err := inspectWorktrees(absRoot)
	if err != nil {
		return err
	}
	rep.Worktrees, rep.RemoteOnlyPRs = correlateWorktreesAndPRs(wts, allPRs)

	mods, err := scanModules(filepath.Join(absRoot, "pkg", "modules"))
	if err != nil {
		return err
	}
	rep.Modules = mods

	toolsMetrics, err := scanSinglePackageDir("pkg/tools", filepath.Join(absRoot, "pkg", "tools"))
	if err == nil {
		rep.Tools = toolsMetrics
	}

	rep.Actions = collectActions(&rep)

	if opts.asJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(rep)
	}
	return renderText(w, &rep)
}

func detectGitHubRepo(root string) (string, error) {
	out, err := runCmd(root, "git", "remote", "get-url", "origin")
	if err != nil {
		return "", err
	}
	return parseGitHubRemote(strings.TrimSpace(out))
}

func parseGitHubRemote(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	s = strings.TrimSuffix(s, ".git")
	switch {
	case strings.HasPrefix(s, "https://github.com/"):
		s = strings.TrimPrefix(s, "https://github.com/")
	case strings.HasPrefix(s, "http://github.com/"):
		s = strings.TrimPrefix(s, "http://github.com/")
	case strings.HasPrefix(s, "git@github.com:"):
		s = strings.TrimPrefix(s, "git@github.com:")
	case strings.HasPrefix(s, "ssh://git@github.com/"):
		s = strings.TrimPrefix(s, "ssh://git@github.com/")
	default:
		return "", fmt.Errorf("unsupported origin remote %q", raw)
	}
	parts := strings.Split(strings.Trim(s, "/"), "/")
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		return "", fmt.Errorf("invalid github remote %q", raw)
	}
	return parts[0] + "/" + parts[1], nil
}

type ghIssuesGraphQL struct {
	Data struct {
		Repository struct {
			Issues struct {
				Nodes []ghIssueNode `json:"nodes"`
			} `json:"issues"`
		} `json:"repository"`
	} `json:"data"`
}

type ghIssueNode struct {
	Number    int    `json:"number"`
	Title     string `json:"title"`
	Body      string `json:"body"`
	State     string `json:"state"`
	Milestone *struct {
		Title string `json:"title"`
	} `json:"milestone"`
	Labels struct {
		Nodes []struct {
			Name string `json:"name"`
		} `json:"nodes"`
	} `json:"labels"`
	Parent *struct {
		Number int `json:"number"`
	} `json:"parent"`
	SubIssuesSummary struct {
		Total            int `json:"total"`
		Completed        int `json:"completed"`
		PercentCompleted int `json:"percentCompleted"`
	} `json:"subIssuesSummary"`
	SubIssues struct {
		Nodes []struct {
			Number int    `json:"number"`
			Title  string `json:"title"`
			State  string `json:"state"`
		} `json:"nodes"`
	} `json:"subIssues"`
}

const issuesGraphQLQuery = `query($owner: String!, $name: String!) {
  repository(owner: $owner, name: $name) {
    issues(states: OPEN, first: 100, orderBy: {field: CREATED_AT, direction: ASC}) {
      nodes {
        number
        title
        body
        state
        milestone { title }
        labels(first: 10) { nodes { name } }
        parent { number }
        subIssuesSummary { total completed percentCompleted }
        subIssues(first: 50) { nodes { number title state } }
      }
    }
  }
}`

func fetchGitHubIssues(root, owner, name string) ([]sliceStatus, []issueRef, error) {
	out, err := runCmd(
		root,
		"gh", "api", "graphql",
		"-f", "query="+issuesGraphQLQuery,
		"-f", "owner="+owner,
		"-f", "name="+name,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("gh api graphql unavailable: %w", err)
	}
	return parseGitHubIssuesJSON([]byte(out))
}

func parseGitHubIssuesJSON(raw []byte) ([]sliceStatus, []issueRef, error) {
	var resp ghIssuesGraphQL
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, nil, fmt.Errorf("decode issues graphql: %w", err)
	}

	var slices []sliceStatus
	var standalone []issueRef

	for _, n := range resp.Data.Repository.Issues.Nodes {
		labels := make([]string, 0, len(n.Labels.Nodes))
		isResolution := false
		for _, l := range n.Labels.Nodes {
			labels = append(labels, l.Name)
			if l.Name == "Resolution" {
				isResolution = true
			}
		}
		milestone := ""
		if n.Milestone != nil {
			milestone = n.Milestone.Title
		}

		isSlice := !isResolution && (n.SubIssuesSummary.Total > 0 || strings.HasPrefix(n.Title, "Slice "))
		if isSlice {
			st := sliceStatus{
				Number:           n.Number,
				Title:            n.Title,
				Milestone:        milestone,
				Labels:           labels,
				Completed:        n.SubIssuesSummary.Completed,
				Total:            n.SubIssuesSummary.Total,
				Percent:          n.SubIssuesSummary.PercentCompleted,
				ReadyForAccept:   n.SubIssuesSummary.Total > 0 && n.SubIssuesSummary.Completed == n.SubIssuesSummary.Total,
				HasAutoProgress:  strings.Contains(n.Body, "<!-- eri:auto-progress:start -->"),
				TrackingAnchorOK: strings.Contains(n.Body, "<!-- eri:auto-progress:start -->") && strings.Contains(n.Body, "<!-- eri:auto-progress:end -->"),
			}
			if n.Parent != nil {
				st.ParentNumber = n.Parent.Number
			}
			for _, sub := range n.SubIssues.Nodes {
				if strings.EqualFold(sub.State, "OPEN") {
					st.OpenSubIssues = append(st.OpenSubIssues, issueRef{
						Number: sub.Number,
						Title:  sub.Title,
						State:  sub.State,
					})
				}
			}
			slices = append(slices, st)
			continue
		}

		if n.Parent == nil && !isResolution {
			standalone = append(standalone, issueRef{
				Number:    n.Number,
				Title:     n.Title,
				State:     n.State,
				Milestone: milestone,
				Labels:    labels,
			})
		}
	}

	sort.Slice(slices, func(i, j int) bool { return slices[i].Number < slices[j].Number })
	sort.Slice(standalone, func(i, j int) bool { return standalone[i].Number < standalone[j].Number })
	return slices, standalone, nil
}

type ghPRNode struct {
	Number            int    `json:"number"`
	Title             string `json:"title"`
	State             string `json:"state"`
	IsDraft           bool   `json:"isDraft"`
	HeadRefName       string `json:"headRefName"`
	StatusCheckRollup []struct {
		Status     string `json:"status"`
		Conclusion string `json:"conclusion"`
		State      string `json:"state"`
	} `json:"statusCheckRollup"`
}

func fetchGitHubPRs(root, repo string) ([]prSummary, error) {
	out, err := runCmd(
		root,
		"gh", "pr", "list",
		"--repo", repo,
		"--state", "all",
		"--limit", "100",
		"--json", "number,title,state,isDraft,headRefName,statusCheckRollup",
	)
	if err != nil {
		return nil, fmt.Errorf("gh pr list unavailable: %w", err)
	}
	return parseGitHubPRsJSON([]byte(out))
}

func parseGitHubPRsJSON(raw []byte) ([]prSummary, error) {
	var nodes []ghPRNode
	if err := json.Unmarshal(raw, &nodes); err != nil {
		return nil, fmt.Errorf("decode pr list: %w", err)
	}
	res := make([]prSummary, 0, len(nodes))
	for _, n := range nodes {
		res = append(res, prSummary{
			Number:  n.Number,
			Branch:  n.HeadRefName,
			State:   strings.ToUpper(n.State),
			IsDraft: n.IsDraft,
			CI:      summarizeCheckRollup(n.StatusCheckRollup),
			Title:   n.Title,
		})
	}
	return res, nil
}

func summarizeCheckRollup(checks []struct {
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	State      string `json:"state"`
}) string {
	if len(checks) == 0 {
		return "NONE"
	}
	hasPending := false
	for _, c := range checks {
		concl := strings.ToUpper(c.Conclusion)
		state := strings.ToUpper(c.State)
		status := strings.ToUpper(c.Status)
		switch {
		case concl == "FAILURE" || concl == "TIMED_OUT" || concl == "CANCELLED" || concl == "ACTION_REQUIRED" || state == "FAILURE" || state == "ERROR":
			return "FAIL"
		case status == "IN_PROGRESS" || status == "QUEUED" || status == "PENDING" || state == "PENDING" || state == "EXPECTED" || (concl == "" && state == ""):
			hasPending = true
		}
	}
	if hasPending {
		return "PENDING"
	}
	return "PASS"
}

func inspectWorktrees(root string) ([]worktreeEntry, error) {
	out, err := runCmd(root, "git", "worktree", "list", "--porcelain")
	if err != nil {
		return nil, fmt.Errorf("git worktree list: %w", err)
	}
	entries := parseWorktreePorcelain(out)
	for i := range entries {
		wt := &entries[i]
		if stOut, err := runCmd(wt.Path, "git", "status", "--porcelain"); err == nil {
			for _, line := range strings.Split(strings.TrimRight(stOut, "\n"), "\n") {
				if strings.TrimSpace(line) != "" {
					wt.DirtyCount++
				}
			}
		}
		if !wt.IsMain && wt.Branch != "" {
			if revOut, err := runCmd(wt.Path, "git", "rev-list", "--left-right", "--count", "main...HEAD"); err == nil {
				fields := strings.Fields(revOut)
				if len(fields) == 2 {
					wt.BehindMain, _ = strconv.Atoi(fields[0])
					wt.AheadMain, _ = strconv.Atoi(fields[1])
				}
			}
		}
	}
	return entries, nil
}

func parseWorktreePorcelain(raw string) []worktreeEntry {
	var entries []worktreeEntry
	blocks := strings.Split(strings.TrimSpace(raw), "\n\n")
	for idx, block := range blocks {
		if strings.TrimSpace(block) == "" {
			continue
		}
		var e worktreeEntry
		for _, line := range strings.Split(block, "\n") {
			switch {
			case strings.HasPrefix(line, "worktree "):
				e.Path = strings.TrimSpace(strings.TrimPrefix(line, "worktree "))
				e.Name = filepath.Base(e.Path)
			case strings.HasPrefix(line, "HEAD "):
				head := strings.TrimSpace(strings.TrimPrefix(line, "HEAD "))
				if len(head) > 7 {
					head = head[:7]
				}
				e.Head = head
			case strings.HasPrefix(line, "branch "):
				ref := strings.TrimSpace(strings.TrimPrefix(line, "branch "))
				e.Branch = strings.TrimPrefix(ref, "refs/heads/")
			}
		}
		if idx == 0 || e.Branch == "main" {
			e.IsMain = true
		}
		entries = append(entries, e)
	}
	return entries
}

func correlateWorktreesAndPRs(wts []worktreeEntry, prs []prSummary) ([]worktreeEntry, []prSummary) {
	byBranch := make(map[string]prSummary, len(prs))
	for _, pr := range prs {
		prev, exists := byBranch[pr.Branch]
		if !exists {
			byBranch[pr.Branch] = pr
			continue
		}
		// Prefer OPEN PR over MERGED/CLOSED; otherwise prefer highest PR number.
		if (pr.State == "OPEN" && prev.State != "OPEN") || (pr.State == prev.State && pr.Number > prev.Number) {
			byBranch[pr.Branch] = pr
		}
	}

	matchedBranches := make(map[string]bool)
	out := make([]worktreeEntry, len(wts))
	for i, wt := range wts {
		if wt.IsMain {
			if wt.DirtyCount > 0 {
				wt.StatusSummary = fmt.Sprintf("MAIN DIRTY (%d files)", wt.DirtyCount)
			} else {
				wt.StatusSummary = "MAIN CLEAN"
			}
			out[i] = wt
			continue
		}
		matchedBranches[wt.Branch] = true
		if pr, ok := byBranch[wt.Branch]; ok {
			wt.PRNumber = pr.Number
			wt.PRState = pr.State
			wt.PRDraft = pr.IsDraft
			wt.PRCI = pr.CI
			wt.PRTitle = pr.Title
			switch pr.State {
			case "MERGED":
				if wt.DirtyCount > 0 {
					wt.StatusSummary = fmt.Sprintf("MERGED #%d (DIRTY %d files - review before clean)", pr.Number, wt.DirtyCount)
				} else {
					wt.StatusSummary = fmt.Sprintf("MERGED #%d -> safe to clean", pr.Number)
				}
			case "OPEN":
				stateTag := "OPEN"
				if pr.IsDraft {
					stateTag = "DRAFT"
				}
				dirtyTag := ""
				if wt.DirtyCount > 0 {
					dirtyTag = fmt.Sprintf(", dirty=%d", wt.DirtyCount)
				}
				wt.StatusSummary = fmt.Sprintf("%s #%d (CI:%s%s)", stateTag, pr.Number, pr.CI, dirtyTag)
			default:
				wt.StatusSummary = fmt.Sprintf("%s #%d", pr.State, pr.Number)
			}
		} else {
			dirtyTag := "clean"
			if wt.DirtyCount > 0 {
				dirtyTag = fmt.Sprintf("dirty=%d", wt.DirtyCount)
			}
			wt.StatusSummary = fmt.Sprintf("LOCAL WIP (no PR, +%d/-%d vs main, %s)", wt.AheadMain, wt.BehindMain, dirtyTag)
		}
		out[i] = wt
	}

	var remoteOnly []prSummary
	for _, pr := range prs {
		if pr.State == "OPEN" && !matchedBranches[pr.Branch] {
			remoteOnly = append(remoteOnly, pr)
		}
	}
	sort.Slice(remoteOnly, func(i, j int) bool { return remoteOnly[i].Number < remoteOnly[j].Number })
	return out, remoteOnly
}

func scanModules(modulesDir string) ([]moduleMetrics, error) {
	entries, err := os.ReadDir(modulesDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read %s: %w", modulesDir, err)
	}
	var mods []moduleMetrics
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		m, err := scanSinglePackageDir(entry.Name(), filepath.Join(modulesDir, entry.Name()))
		if err != nil {
			return nil, err
		}
		mods = append(mods, m)
	}
	sort.Slice(mods, func(i, j int) bool {
		if mods[i].ProdLOC != mods[j].ProdLOC {
			return mods[i].ProdLOC > mods[j].ProdLOC
		}
		return mods[i].Name < mods[j].Name
	})
	return mods, nil
}

func scanSinglePackageDir(name, dir string) (moduleMetrics, error) {
	m := moduleMetrics{Name: name}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() || !strings.HasSuffix(d.Name(), ".go") {
			return nil
		}
		if strings.HasSuffix(d.Name(), "_test.go") {
			m.TestFiles++
			return nil
		}
		m.ProdFiles++
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		m.ProdLOC += countLines(data)
		return nil
	})
	if err != nil {
		return moduleMetrics{}, fmt.Errorf("scan %s: %w", dir, err)
	}
	if m.ProdLOC <= 30 && m.TestFiles == 0 {
		m.Status = "stub"
	} else {
		m.Status = "active"
	}
	return m, nil
}

func countLines(b []byte) int {
	if len(b) == 0 {
		return 0
	}
	n := bytes.Count(b, []byte{'\n'})
	if b[len(b)-1] != '\n' {
		n++
	}
	return n
}

func collectActions(rep *statusReport) []string {
	var actions []string
	for _, s := range rep.Slices {
		if s.ReadyForAccept {
			actions = append(actions, fmt.Sprintf("ACCEPTANCE: #%d (%s) reached %d/%d (100%%) - verify criteria & close", s.Number, truncate(s.Title, 44), s.Completed, s.Total))
		}
	}
	for _, wt := range rep.Worktrees {
		if wt.IsMain && wt.DirtyCount > 0 {
			actions = append(actions, fmt.Sprintf("HYGIENE: main worktree has %d uncommitted/untracked entries", wt.DirtyCount))
		}
		if !wt.IsMain && wt.PRState == "MERGED" {
			if wt.DirtyCount > 0 {
				actions = append(actions, fmt.Sprintf("CLEANUP: worktree %s (PR #%d MERGED) is dirty (%d files) - inspect before removing", wt.Name, wt.PRNumber, wt.DirtyCount))
			} else {
				actions = append(actions, fmt.Sprintf("CLEANUP: remove merged worktree %s (PR #%d) & local branch %s", wt.Name, wt.PRNumber, wt.Branch))
			}
		}
		if !wt.IsMain && wt.PRState == "OPEN" && wt.PRCI == "FAIL" {
			actions = append(actions, fmt.Sprintf("CI FAIL: PR #%d (%s) has failing checks", wt.PRNumber, wt.Name))
		}
	}
	return actions
}

func renderText(w io.Writer, rep *statusReport) error {
	_, _ = fmt.Fprintf(w, "Eri Project Status  (%s", rep.GeneratedAt)
	if rep.Repo != "" {
		_, _ = fmt.Fprintf(w, " · %s", rep.Repo)
	}
	_, _ = fmt.Fprintln(w, ")")
	_, _ = fmt.Fprintln(w, strings.Repeat("=", 76))

	_, _ = fmt.Fprintln(w, "\n[1] Active Slices (GitHub Sub-Issues)")
	switch {
	case !rep.GitHubAvailable:
		_, _ = fmt.Fprintf(w, "  (GitHub unavailable: %s)\n", rep.GitHubWarning)
	case len(rep.Slices) == 0:
		_, _ = fmt.Fprintln(w, "  (no open slice issues)")
	default:
		for _, s := range rep.Slices {
			bar := progressBar(s.Completed, s.Total, 10)
			flagTag := ""
			if s.ReadyForAccept {
				flagTag = "  [READY FOR ACCEPTANCE]"
			} else if len(s.OpenSubIssues) > 0 {
				nums := make([]string, 0, len(s.OpenSubIssues))
				for _, sub := range s.OpenSubIssues {
					nums = append(nums, fmt.Sprintf("#%d", sub.Number))
				}
				flagTag = "  open: " + strings.Join(nums, ", ")
			}
			ms := s.Milestone
			if ms == "" {
				ms = "-"
			}
			_, _ = fmt.Fprintf(w, "  #%-4d [%s] %2d/%-2d (%3d%%) [%-9s] %s%s\n",
				s.Number, bar, s.Completed, s.Total, s.Percent, truncate(ms, 9), truncate(s.Title, 42), flagTag)
		}
		if len(rep.StandaloneOpen) > 0 {
			_, _ = fmt.Fprintf(w, "  Standalone open issues (%d): ", len(rep.StandaloneOpen))
			refs := make([]string, 0, len(rep.StandaloneOpen))
			for _, it := range rep.StandaloneOpen {
				refs = append(refs, fmt.Sprintf("#%d", it.Number))
			}
			_, _ = fmt.Fprintln(w, strings.Join(refs, ", "))
		}
	}

	_, _ = fmt.Fprintln(w, "\n[2] Local Worktrees <-> Remote PRs")
	for _, wt := range rep.Worktrees {
		label := wt.Name
		if wt.IsMain {
			label = "main (" + wt.Name + ")"
		}
		_, _ = fmt.Fprintf(w, "  %-30s %-26s %s\n", truncate(label, 30), truncate(wt.Branch, 26), wt.StatusSummary)
	}
	if len(rep.RemoteOnlyPRs) > 0 {
		_, _ = fmt.Fprintln(w, "  Remote open PRs without local worktree:")
		for _, pr := range rep.RemoteOnlyPRs {
			_, _ = fmt.Fprintf(w, "    #%-4d %-26s CI:%-7s %s\n", pr.Number, truncate(pr.Branch, 26), pr.CI, truncate(pr.Title, 40))
		}
	}

	_, _ = fmt.Fprintln(w, "\n[3] Code Realization (pkg/modules/* & pkg/tools)")
	maxLOC := 1
	for _, m := range rep.Modules {
		if m.ProdLOC > maxLOC {
			maxLOC = m.ProdLOC
		}
	}
	if rep.Tools.Name != "" {
		_, _ = fmt.Fprintf(w, "  %-14s [%s] %2d prod / %2d test  (%5d LOC)  [%s]\n",
			rep.Tools.Name, progressBar(minInt(rep.Tools.ProdLOC, maxLOC), maxLOC, 10),
			rep.Tools.ProdFiles, rep.Tools.TestFiles, rep.Tools.ProdLOC, rep.Tools.Status)
	}
	for _, m := range rep.Modules {
		barVal := m.ProdLOC
		if m.Status == "stub" {
			barVal = 0
		}
		_, _ = fmt.Fprintf(w, "  %-14s [%s] %2d prod / %2d test  (%5d LOC)  [%s]\n",
			m.Name, progressBar(barVal, maxLOC, 10),
			m.ProdFiles, m.TestFiles, m.ProdLOC, m.Status)
	}

	_, _ = fmt.Fprintln(w, "\n[4] Action Items")
	if len(rep.Actions) == 0 {
		_, _ = fmt.Fprintln(w, "  None - all worktrees and slices look tidy.")
	} else {
		for _, a := range rep.Actions {
			_, _ = fmt.Fprintf(w, "  * %s\n", a)
		}
	}
	return nil
}

func progressBar(done, total, width int) string {
	if width <= 0 {
		return ""
	}
	if total <= 0 {
		return strings.Repeat(".", width)
	}
	filled := (done * width) / total
	if done > 0 && filled == 0 {
		filled = 1
	}
	if filled > width {
		filled = width
	}
	return strings.Repeat("#", filled) + strings.Repeat(".", width-filled)
}

func truncate(s string, maxRunes int) string {
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	if maxRunes <= 3 {
		return string(r[:maxRunes])
	}
	return string(r[:maxRunes-3]) + "..."
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func runCmd(dir, name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", errors.New(msg)
	}
	return stdout.String(), nil
}
