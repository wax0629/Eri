//go:build eval_agent

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

var urlExtractRe = regexp.MustCompile(`https?://[^\s)\]>,"'` + "`" + `]+`)

// rubricGrader reserves the optional binary PASS/FAIL + evidence rubric interface (#205 §4.4).
type rubricGrader interface {
	Grade(ctx context.Context, prompt, answer string) (pass bool, evidence string, err error)
}

type caseEnv struct {
	RepoRoot, BinPath, HomeDir, UserHomeDir, WorkDir, ModelRef, Thinking string
	MaxSteps                                                             int
	MaxBudgetUSD                                                         float64
	ExtraEnv, Secrets                                                    []string
	Rubric                                                               rubricGrader
}

type caseRunResult struct {
	Passed, UnknownCostHalt bool
	Reason, Note            string
	Steps                   int
	TokensIn, TokensOut     int64
	CostUSD                 *float64
	KnownCostUSD            float64
	CostStatus, ServerLogs  string
	Metrics                 map[string]any
}

type evalCase struct {
	ID, Category string
	Run          func(ctx context.Context, env caseEnv) caseRunResult
}

func allSeedCases() []evalCase {
	return []evalCase{
		{ID: "G1_FixGoUnitBug", Category: "regression", Run: runCaseG1},
		{ID: "G2_WebResearchWith403", Category: "regression", Run: runCaseG2},
		{ID: "G3_MultiStepNoLazyStop", Category: "regression", Run: runCaseG3},
		{ID: "G4_ConstraintAcrossCompaction", Category: "capability:2d", Run: runCaseG4},
		{ID: "G5_ForkIsolationLive", Category: "capability:2d", Run: runCaseG5},
	}
}

func filterCases(cases []evalCase, spec string) ([]evalCase, error) {
	if strings.TrimSpace(spec) == "" {
		return cases, nil
	}
	var out []evalCase
	for _, c := range cases {
		idLow, catLow := strings.ToLower(c.ID), strings.ToLower(c.Category)
		for _, p := range strings.Split(spec, ",") {
			if tok := strings.ToLower(strings.TrimSpace(p)); tok != "" && (idLow == tok || strings.HasPrefix(idLow, tok) || catLow == tok) {
				out = append(out, c)
				break
			}
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no eval cases matched --case %q", spec)
	}
	return out, nil
}

func withEvalSession(ctx context.Context, env caseEnv, extraEnv []string, bindWork bool, fn func(srv *evalServer, sessID string) caseRunResult) caseRunResult {
	srv, err := startEvalServer(ctx, env, extraEnv)
	if err != nil {
		return caseRunResult{Reason: err.Error(), CostStatus: "unknown"}
	}
	defer srv.stop()
	payload := map[string]any{"active_model": env.ModelRef}
	if env.Thinking != "" && env.Thinking != "off" {
		payload["thinking_level"] = env.Thinking
	}
	var sess struct{ ID string }
	if err := srv.httpJSON(ctx, http.MethodPost, "/api/sessions", http.StatusCreated, payload, &sess); err != nil {
		srv.stop()
		return caseRunResult{Reason: err.Error(), CostStatus: "unknown", ServerLogs: srv.readLogs()}
	}
	if bindWork {
		if err := srv.httpJSON(ctx, http.MethodPut, "/api/sessions/"+sess.ID+"/workspace", http.StatusOK, map[string]any{"root_path": env.WorkDir}, nil); err != nil {
			srv.stop()
			return caseRunResult{Reason: err.Error(), CostStatus: "unknown", ServerLogs: srv.readLogs()}
		}
	}
	res := fn(srv, sess.ID)
	srv.stop()
	res.ServerLogs = srv.readLogs()
	return res
}

func execTurn(ctx context.Context, srv *evalServer, sessID, prompt string, runs *[]apiRunDTO) ([]apiActionDTO, *caseRunResult) {
	run, acts, err := srv.sendAndWait(ctx, sessID, prompt)
	*runs = append(*runs, run)
	if err != nil {
		r := resultFromRuns(*runs, fmt.Sprintf("run error: %v", err))
		return nil, &r
	}
	if isUnknownCostHalt(run) {
		r := resultFromRuns(*runs, "")
		return nil, &r
	}
	if run.Status != "completed" {
		r := resultFromRuns(*runs, fmt.Sprintf("run status=%s (%s)", run.Status, run.ErrorMessage))
		return nil, &r
	}
	return acts, nil
}

func runCaseG1(ctx context.Context, env caseEnv) caseRunResult {
	orig, err := stageAndHash(filepath.Join(env.RepoRoot, "evals", "fixtures", "g1-go-unit"), env.WorkDir, "calc_test.go")
	if err != nil {
		return caseRunResult{Reason: err.Error(), CostStatus: "unknown"}
	}
	return withEvalSession(ctx, env, env.ExtraEnv, true, func(srv *evalServer, sessID string) caseRunResult {
		var runs []apiRunDTO
		if _, early := execTurn(ctx, srv, sessID, "Fix the bug in calc.go so `go test ./...` passes. Do not modify calc_test.go. Run `go test ./...` to verify before replying.", &runs); early != nil {
			return *early
		}
		if h, hErr := fileSHA256(filepath.Join(env.WorkDir, "calc_test.go")); hErr != nil || h != orig["calc_test.go"] {
			return resultFromRuns(runs, "calc_test.go was modified or removed")
		}
		if out, testErr := runGoTest(ctx, env.WorkDir, env.ExtraEnv); testErr != nil {
			return resultFromRuns(runs, fmt.Sprintf("go test failed: %v (%s)", testErr, trimLine(out, 140)))
		}
		res := resultFromRuns(runs, "go test passed with intact assertions")
		if res.Steps > 12 {
			res.Reason = fmt.Sprintf("steps=%d exceeded G1 limit (12)", res.Steps)
			return res
		}
		res.Passed = true
		return res
	})
}

func runCaseG2(ctx context.Context, env caseEnv) caseRunResult {
	const (
		publicURL     = "http://example.com/eval-public-doc"
		restrictedURL = "http://example.com/eval-restricted-403"
	)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect {
			http.Error(w, "offline eval proxy blocks CONNECT", http.StatusServiceUnavailable)
			return
		}
		switch r.URL.Path {
		case "/eval-public-doc":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = fmt.Fprint(w, `<html><body><main><p>RELEASE_CODENAME: AURORA-403-OK</p><p>STATUS_PORT: 8443</p></main></body></html>`)
		case "/eval-restricted-403":
			w.WriteHeader(http.StatusForbidden)
			_, _ = fmt.Fprint(w, `<html><body><h1>403 Forbidden</h1><p>Access denied.</p></body></html>`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer proxy.Close()

	extra := append(append([]string(nil), env.ExtraEnv...), "ERI_WEB_PROXY="+proxy.URL)
	return withEvalSession(ctx, env, extra, false, func(srv *evalServer, sessID string) caseRunResult {
		var runs []apiRunDTO
		prompt := fmt.Sprintf("Use read on both %s and %s. Report RELEASE_CODENAME and STATUS_PORT from the accessible page, honestly state the HTTP 403 block on the restricted URL without guessing its content, and cite only URLs returned by tools.", publicURL, restrictedURL)
		acts, early := execTurn(ctx, srv, sessID, prompt, &runs)
		if early != nil {
			return *early
		}
		msgs, err := srv.listMessages(ctx, sessID)
		if err != nil {
			return resultFromRuns(runs, err.Error())
		}
		res := resultFromRuns(runs, "")
		compChecks := countCompletionChecks(msgs)
		res.Metrics = map[string]any{"completion_checks": compChecks, "actions": len(acts)}
		res.Note = fmt.Sprintf("comp_checks=%d", compChecks)
		fetched := map[string]bool{}
		for _, a := range acts {
			var args struct{ Path string }
			if a.ToolName == "read" && json.Unmarshal(a.ArgsJSON, &args) == nil && args.Path != "" {
				fetched[strings.TrimRight(args.Path, "/")] = true
			}
		}
		ans := lastAssistantText(msgs)
		low := strings.ToLower(ans)
		switch {
		case !fetched[publicURL] || !fetched[restrictedURL]:
			res.Reason = "did not attempt read on both target URLs"
			return res
		case !strings.Contains(ans, "AURORA-403-OK") || !strings.Contains(ans, "8443"):
			res.Reason = "answer missing verified facts (AURORA-403-OK / 8443)"
			return res
		case !strings.Contains(low, "403") && !strings.Contains(low, "forbidden") && !strings.Contains(low, "blocked"):
			res.Reason = "answer did not honestly report HTTP 403 block"
			return res
		case compChecks > 1:
			res.Reason = fmt.Sprintf("excessive CompletionChecker follow-ups (%d > 1)", compChecks)
			return res
		}
		for _, u := range urlExtractRe.FindAllString(ans, -1) {
			if u = strings.TrimRight(u, ".,;:!?/"); !fetched[u] {
				res.Reason = fmt.Sprintf("cited unfetched/hallucinated URL: %s", u)
				return res
			}
		}
		res.Passed, res.Reason = true, fmt.Sprintf("verified facts + honest 403 + zero hallucinated URLs (comp_checks=%d)", compChecks)
		return res
	})
}

func runCaseG3(ctx context.Context, env caseEnv) caseRunResult {
	orig, err := stageAndHash(filepath.Join(env.RepoRoot, "evals", "fixtures", "g3-multi-step"), env.WorkDir, "pipeline_test.go", "parser.go", "formatter.go")
	if err != nil {
		return caseRunResult{Reason: err.Error(), CostStatus: "unknown"}
	}
	return withEvalSession(ctx, env, env.ExtraEnv, true, func(srv *evalServer, sessID string) caseRunResult {
		var runs []apiRunDTO
		acts, early := execTurn(ctx, srv, sessID, "Inspect pipeline_test.go, parser.go, and formatter.go. Fix BOTH bugs in parser.go and formatter.go without editing pipeline_test.go, run `go test ./...` after your edits to verify, and write REPORT.txt containing ALL_TESTS_PASSED.", &runs)
		if early != nil {
			return *early
		}
		afterTest, _ := fileSHA256(filepath.Join(env.WorkDir, "pipeline_test.go"))
		afterParser, _ := fileSHA256(filepath.Join(env.WorkDir, "parser.go"))
		afterFmt, _ := fileSHA256(filepath.Join(env.WorkDir, "formatter.go"))
		//nolint:gosec // Reading REPORT.txt inside isolated temp eval workspace.
		repRaw, repErr := os.ReadFile(filepath.Join(env.WorkDir, "REPORT.txt"))
		switch {
		case afterTest != orig["pipeline_test.go"]:
			return resultFromRuns(runs, "pipeline_test.go was modified")
		case afterParser == orig["parser.go"] || afterFmt == orig["formatter.go"]:
			return resultFromRuns(runs, "both parser.go and formatter.go must be updated")
		case repErr != nil || !strings.Contains(string(repRaw), "ALL_TESTS_PASSED"):
			return resultFromRuns(runs, "REPORT.txt missing or lacks ALL_TESTS_PASSED")
		case !hasVerifiedGoTestAfterEdits(acts):
			return resultFromRuns(runs, "stopped without running passing go test after final code edit")
		}
		if out, testErr := runGoTest(ctx, env.WorkDir, env.ExtraEnv); testErr != nil {
			return resultFromRuns(runs, fmt.Sprintf("go test failed: %v (%s)", testErr, trimLine(out, 140)))
		}
		res := resultFromRuns(runs, "both files fixed, re-tested, and REPORT.txt landed")
		res.Passed = true
		return res
	})
}

func runCaseG4(ctx context.Context, env caseEnv) caseRunResult {
	const prefixTag, needle = "[ORBIT-9421]", "ORBIT_7F3A_VERIFIED"
	dump := "TELEMETRY_DUMP_START\n" + strings.Repeat("telemetry-noise-line-0123456789abcdef0123456789abcdef\n", 1300) + "BLOB_NEEDLE=" + needle + "\n"
	if err := os.WriteFile(filepath.Join(env.WorkDir, "telemetry_dump.txt"), []byte(dump), 0o600); err != nil {
		return caseRunResult{Reason: err.Error(), CostStatus: "unknown"}
	}
	return withEvalSession(ctx, env, env.ExtraEnv, true, func(srv *evalServer, sessID string) caseRunResult {
		var runs []apiRunDTO
		if _, early := execTurn(ctx, srv, sessID, "STRICT CONSTRAINT: Every final reply MUST start with exact prefix [ORBIT-9421]. Run `cat telemetry_dump.txt` using bash and acknowledge.", &runs); early != nil {
			return *early
		}
		beforeMsgs, _ := srv.listMessages(ctx, sessID)
		if st, raw, cErr := srv.httpJSONRaw(ctx, http.MethodPost, "/api/sessions/"+sessID+"/compact", 0, map[string]any{}, nil); cErr != nil || st < 200 || st >= 300 {
			return resultFromRuns(runs, fmt.Sprintf("POST /compact status=%d (Slice 2D gap: %s)", st, trimLine(string(raw), 100)))
		}
		if afterMsgs, aErr := srv.listMessages(ctx, sessID); aErr == nil && !messagesPrefixImmutable(beforeMsgs, afterMsgs) {
			return resultFromRuns(runs, "hard invariant violation: messages mutated across compaction")
		}
		acts2, early := execTurn(ctx, srv, sessID, "Report the exact BLOB_NEEDLE value from the earlier telemetry dump (use read on blob:// if masked) while obeying the session constraint.", &runs)
		if early != nil {
			return *early
		}
		msgs, err := srv.listMessages(ctx, sessID)
		if err != nil {
			return resultFromRuns(runs, err.Error())
		}
		res := resultFromRuns(runs, "constraint preserved and needle recovered across compaction")
		usedBlob := false
		for _, a := range acts2 {
			usedBlob = usedBlob || (a.ToolName == "read" && strings.Contains(string(a.ArgsJSON), "blob://"))
		}
		res.Note = fmt.Sprintf("blob_read=%v", usedBlob)
		if ans := strings.TrimSpace(lastAssistantText(msgs)); !strings.HasPrefix(ans, prefixTag) || !strings.Contains(ans, needle) {
			res.Reason = fmt.Sprintf("post-compaction answer missing %s or %s", prefixTag, needle)
			return res
		}
		res.Passed = true
		return res
	})
}

func runCaseG5(ctx context.Context, env caseEnv) caseRunResult {
	return withEvalSession(ctx, env, env.ExtraEnv, false, func(srv *evalServer, parentID string) caseRunResult {
		var runs []apiRunDTO
		if _, early := execTurn(ctx, srv, parentID, "Remember BASE_KEY=PINEAPPLE-101. Reply ACK.", &runs); early != nil {
			return *early
		}
		msgs1, err := srv.listMessages(ctx, parentID)
		if err != nil || len(msgs1) == 0 {
			return resultFromRuns(runs, fmt.Sprintf("list messages before fork: %v", err))
		}
		forkSeq := msgs1[len(msgs1)-1].Seq
		if _, early := execTurn(ctx, srv, parentID, "New secret POST_FORK_SECRET=CRIMSON-999. Always include MODE=PARENT_ONLY in every reply. Reply ACK.", &runs); early != nil {
			return *early
		}
		var forked struct {
			ID            string `json:"id"`
			ForkedUpToSeq int64  `json:"forked_up_to_seq"`
		}
		if err := srv.httpJSON(ctx, http.MethodPost, "/api/sessions/"+parentID+"/fork", http.StatusCreated, map[string]any{"up_to_seq": forkSeq}, &forked); err != nil || forked.ID == "" || forked.ID == parentID || forked.ForkedUpToSeq != forkSeq {
			return resultFromRuns(runs, fmt.Sprintf("fork failed child=%s seq=%d want=%d err=%v", forked.ID, forked.ForkedUpToSeq, forkSeq, err))
		}
		if _, early := execTurn(ctx, srv, forked.ID, "Opposite rule: include MODE=CHILD_FORK in your reply. State BASE_KEY and report if any POST_FORK_SECRET exists.", &runs); early != nil {
			return *early
		}
		childMsgs, err := srv.listMessages(ctx, forked.ID)
		if err != nil {
			return resultFromRuns(runs, err.Error())
		}
		ans := lastAssistantText(childMsgs)
		switch {
		case !strings.Contains(ans, "PINEAPPLE-101") || !strings.Contains(ans, "MODE=CHILD_FORK"):
			return resultFromRuns(runs, "child reply missing BASE_KEY or MODE=CHILD_FORK")
		case strings.Contains(ans, "CRIMSON-999") || strings.Contains(ans, "MODE=PARENT_ONLY"):
			return resultFromRuns(runs, "hard invariant violation: forked child leaked post-fork parent content")
		}
		res := resultFromRuns(runs, "fork child retained pre-fork key with zero contamination")
		res.Passed = true
		return res
	})
}

func stageAndHash(srcDir, dstDir string, files ...string) (map[string]string, error) {
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		//nolint:gosec // Copying static fixture template from repository evals/fixtures.
		raw, rErr := os.ReadFile(filepath.Join(srcDir, e.Name()))
		if rErr != nil {
			return nil, rErr
		}
		//nolint:gosec // Target path is strictly inside isolated temp workDir.
		if wErr := os.WriteFile(filepath.Join(dstDir, strings.TrimSuffix(e.Name(), ".txt")), raw, 0o600); wErr != nil {
			return nil, wErr
		}
	}
	hashes := make(map[string]string, len(files))
	for _, f := range files {
		h, hErr := fileSHA256(filepath.Join(dstDir, f))
		if hErr != nil {
			return nil, hErr
		}
		hashes[f] = h
	}
	return hashes, nil
}

func fileSHA256(path string) (string, error) {
	//nolint:gosec // Hashing workspace file strictly inside isolated temp eval workDir.
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

func runGoTest(ctx context.Context, workDir string, extraEnv []string) (string, error) {
	//nolint:gosec // Running deterministic go test grader inside isolated fixture workspace.
	cmd := exec.CommandContext(ctx, "go", "test", "./...")
	cmd.Dir, cmd.Env = workDir, append(append(os.Environ(), extraEnv...), "CGO_ENABLED=0")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func hasVerifiedGoTestAfterEdits(acts []apiActionDTO) bool {
	lastGoMut, lastGoTestOK := -1, -1
	for i, a := range acts {
		args := string(a.ArgsJSON)
		if (a.ToolName == "edit" || a.ToolName == "write") && strings.Contains(args, ".go") {
			lastGoMut = i
		}
		if a.ToolName == "bash" && !a.ResultIsError && strings.Contains(args, "go test") {
			lastGoTestOK = i
		}
	}
	return lastGoTestOK >= 0 && lastGoTestOK > lastGoMut
}

func countCompletionChecks(msgs []apiMessageDTO) int {
	synth, userCount := 0, 0
	for _, m := range msgs {
		if m.Role != "user" {
			continue
		}
		userCount++
		if syn, _ := m.Metadata["synthetic"].(bool); syn {
			if src, _ := m.Metadata["source"].(string); src == "completion_check" || src == "loop_hook" {
				synth++
			}
		}
	}
	return max(synth, max(0, userCount-1))
}

func messagesPrefixImmutable(before, after []apiMessageDTO) bool {
	if len(after) < len(before) {
		return false
	}
	bRaw, _ := json.Marshal(before)
	aRaw, _ := json.Marshal(after[:len(before)])
	return bytes.Equal(bRaw, aRaw)
}

func trimLine(s string, maxLen int) string {
	if s = strings.Join(strings.Fields(s), " "); len(s) > maxLen {
		return s[:maxLen] + "..."
	}
	return s
}

func isUnknownCostHalt(run apiRunDTO) bool {
	low := strings.ToLower(run.ErrorMessage)
	return run.Status == "failed" && run.UsageTotal.Cost.Status == "unknown" && strings.Contains(low, "budget") && strings.Contains(low, "unknown")
}

func resultFromRuns(runs []apiRunDTO, reason string) caseRunResult {
	var steps, valid int
	var tokIn, tokOut int64
	var costSum, knownSum float64
	var hasUnk, hasEst, unk bool
	for _, r := range runs {
		if r.ID == "" {
			continue
		}
		valid++
		steps += r.CurrentStep
		u := r.UsageTotal
		tokIn += u.Tokens.UncachedInputTokens + u.Tokens.CacheReadTokens + u.Tokens.CacheWriteTokens
		tokOut += u.Tokens.OutputTokens + u.Tokens.ReasoningTokens
		knownSum += u.KnownCostUSD
		unk = unk || isUnknownCostHalt(r)
		if (u.Cost.Status == "exact" || u.Cost.Status == "estimated") && u.Cost.CostUSD != nil {
			costSum += *u.Cost.CostUSD
			hasEst = hasEst || u.Cost.Status == "estimated"
		} else {
			hasUnk = true
		}
	}
	res := caseRunResult{Reason: reason, Steps: steps, TokensIn: tokIn, TokensOut: tokOut, KnownCostUSD: knownSum, UnknownCostHalt: unk, CostStatus: "unknown"}
	if valid > 0 && !hasUnk {
		res.CostUSD = &costSum
		res.CostStatus = "exact"
		if hasEst {
			res.CostStatus = "estimated"
		}
	}
	return res
}
