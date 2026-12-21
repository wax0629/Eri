//go:build eval_agent

package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/wax0629/eri/evals/harness"
)

var (
	urlExtractRe   = regexp.MustCompile(`https?://[^\s)\]>,"'` + "`" + `*，。；：！？、）】》」』”’]+`)
	envAssignTokRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)
)

// rubricGrader reserves the optional binary PASS/FAIL + evidence rubric interface (#205 §4.4).
type rubricGrader interface {
	Grade(ctx context.Context, prompt, answer string) (pass bool, evidence string, err error)
}

type caseEnv struct {
	RepoRoot, BinPath, HomeDir, UserHomeDir, WorkDir, ModelRef, Thinking string
	MaxSteps                                                             int
	ServerMaxBudgetUSD                                                   float64
	KnownBudgetCapUSD                                                    float64
	ExtraEnv, Secrets                                                    []string
	Rubric                                                               rubricGrader
}

type runEvidence struct {
	Attempt          int      `json:"attempt"`
	RunID            string   `json:"run_id,omitempty"`
	Status           string   `json:"status"`
	Steps            int      `json:"steps"`
	StopReason       string   `json:"stop_reason,omitempty"`
	ErrorMessage     string   `json:"error_message,omitempty"`
	CostStatus       string   `json:"cost_status"`
	CostUSD          *float64 `json:"cost_usd"`
	KnownCostUSD     float64  `json:"known_cost_usd,omitempty"`
	MainCacheHitRate *float64 `json:"main_cache_hit_rate,omitempty"`
	ActionCount      int      `json:"action_count"`
	SideEffectCount  int      `json:"side_effect_count,omitempty"`
}

type caseRunResult struct {
	Passed              bool
	UnknownCostHalt     bool
	BudgetExceeded      bool
	HadSideEffect       bool
	HardInvariantFailed bool
	Canceled            bool
	InfraError          bool
	ServerStarted       bool
	Reason, Note        string
	Steps               int
	TokensIn, TokensOut int64
	CostUSD             *float64
	KnownCostUSD        float64
	CostStatus          string
	ObservedThinking    string
	ServerLogs          string
	Runs                []runEvidence
	Metrics             map[string]any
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
	parts := strings.Split(spec, ",")
	matched := make([]bool, len(cases))
	for _, raw := range parts {
		tok := strings.ToLower(strings.TrimSpace(raw))
		if tok == "" {
			return nil, fmt.Errorf("empty selector in --case %q", spec)
		}
		hits := 0
		for i, c := range cases {
			idLow, catLow := strings.ToLower(c.ID), strings.ToLower(c.Category)
			if idLow == tok || strings.HasPrefix(idLow, tok) || catLow == tok {
				matched[i] = true
				hits++
			}
		}
		if hits == 0 {
			return nil, fmt.Errorf("unrecognized --case selector %q", strings.TrimSpace(raw))
		}
	}
	var out []evalCase
	for i, c := range cases {
		if matched[i] {
			out = append(out, c)
		}
	}
	return out, nil
}

type trialLedger struct {
	env              caseEnv
	runs             []runEvidence
	stepsUsed        int
	tokIn, tokOut    int64
	costSum          float64
	knownSum         float64
	validRuns        int
	hasUnk, hasEst   bool
	unknownCostHalt  bool
	budgetExceeded   bool
	hadSideEffect    bool
	observedThinking string
}

func newTrialLedger(env caseEnv) *trialLedger {
	return &trialLedger{env: env}
}

func (l *trialLedger) spentForBudgetCheck() float64 {
	if !l.hasUnk && l.validRuns > 0 {
		return l.costSum
	}
	return l.knownSum
}

func (l *trialLedger) canStartTurn() (bool, string) {
	if l.env.MaxSteps > 0 && l.stepsUsed >= l.env.MaxSteps {
		return false, fmt.Sprintf("trial step limit reached (%d/%d) before next run", l.stepsUsed, l.env.MaxSteps)
	}
	if l.env.KnownBudgetCapUSD > 0 && l.spentForBudgetCheck() >= l.env.KnownBudgetCapUSD {
		l.budgetExceeded = true
		return false, fmt.Sprintf("trial budget cap reached ($%.4f >= $%.4f) before next run", l.spentForBudgetCheck(), l.env.KnownBudgetCapUSD)
	}
	return true, ""
}

func (l *trialLedger) checkPostTurnLimits() (bool, string) {
	if l.env.MaxSteps > 0 && l.stepsUsed > l.env.MaxSteps {
		return false, fmt.Sprintf("trial steps=%d exceeded --max-steps=%d", l.stepsUsed, l.env.MaxSteps)
	}
	if l.env.KnownBudgetCapUSD > 0 && l.spentForBudgetCheck() > l.env.KnownBudgetCapUSD {
		l.budgetExceeded = true
		return false, fmt.Sprintf("trial spend $%.4f exceeded budget cap $%.4f", l.spentForBudgetCheck(), l.env.KnownBudgetCapUSD)
	}
	return true, ""
}

func (l *trialLedger) recordRun(r apiRunDTO, acts []apiActionDTO) {
	seCount := 0
	for _, a := range acts {
		if a.SideEffect || a.ToolName == "bash" || a.ToolName == "write" || a.ToolName == "edit" {
			seCount++
			l.hadSideEffect = true
		}
	}
	if r.ID == "" && r.Status == "" {
		return
	}
	l.validRuns++
	l.stepsUsed += r.CurrentStep
	u := r.UsageTotal
	l.tokIn += u.Tokens.UncachedInputTokens + u.Tokens.CacheReadTokens + u.Tokens.CacheWriteTokens
	l.tokOut += u.Tokens.OutputTokens + u.Tokens.ReasoningTokens
	var runKnown float64
	if (u.Cost.Status == "exact" || u.Cost.Status == "estimated") && u.Cost.CostUSD != nil {
		runKnown = *u.Cost.CostUSD
		l.costSum += *u.Cost.CostUSD
		l.knownSum += *u.Cost.CostUSD
		l.hasEst = l.hasEst || u.Cost.Status == "estimated"
	} else {
		runKnown = u.KnownCostUSD
		l.knownSum += u.KnownCostUSD
		l.hasUnk = true
	}
	if isBudgetExceededHalt(r) || (l.env.KnownBudgetCapUSD > 0 && l.spentForBudgetCheck() > l.env.KnownBudgetCapUSD) {
		l.budgetExceeded = true
	} else if isUnknownCostHalt(r) {
		l.unknownCostHalt = true
	}
	var costCopy *float64
	if u.Cost.CostUSD != nil {
		v := *u.Cost.CostUSD
		costCopy = &v
	}
	var hitCopy *float64
	if u.MainCacheHitRate != nil {
		v := *u.MainCacheHitRate
		hitCopy = &v
	}
	l.runs = append(l.runs, runEvidence{
		RunID:            r.ID,
		Status:           r.Status,
		Steps:            r.CurrentStep,
		StopReason:       r.StopReason,
		ErrorMessage:     redactAndTrim(r.ErrorMessage, l.env.Secrets, 200),
		CostStatus:       cmpOrString(u.Cost.Status, "unknown"),
		CostUSD:          costCopy,
		KnownCostUSD:     runKnown,
		MainCacheHitRate: hitCopy,
		ActionCount:      len(acts),
		SideEffectCount:  seCount,
	})
}

func (l *trialLedger) recordCompactCost(costUSD *float64, knownCostUSD float64, costStatus string, tokIn, tokOut int64) {
	l.tokIn += tokIn
	l.tokOut += tokOut
	if (costStatus == "exact" || costStatus == "estimated") && costUSD != nil {
		l.costSum += *costUSD
		l.knownSum += *costUSD
		l.hasEst = l.hasEst || costStatus == "estimated"
		return
	}
	if costStatus == "unknown" || knownCostUSD > 0 || tokIn > 0 || tokOut > 0 {
		l.knownSum += knownCostUSD
		l.hasUnk = true
	}
}

func (l *trialLedger) verifyThinking(msgs []apiMessageDTO) error {
	want := strings.ToLower(strings.TrimSpace(l.env.Thinking))
	for _, m := range msgs {
		if m.Role != "assistant" || strings.TrimSpace(m.ThinkingLevel) == "" {
			continue
		}
		got := strings.ToLower(strings.TrimSpace(m.ThinkingLevel))
		l.observedThinking = got
		if want != "" && got != want {
			return fmt.Errorf("thinking level mismatch: requested=%q, host_effective=%q", want, got)
		}
	}
	return nil
}

func (l *trialLedger) toResult(reason string) caseRunResult {
	res := caseRunResult{
		Reason:           redactSecrets(reason, l.env.Secrets),
		Steps:            l.stepsUsed,
		TokensIn:         l.tokIn,
		TokensOut:        l.tokOut,
		KnownCostUSD:     l.knownSum,
		UnknownCostHalt:  l.unknownCostHalt,
		BudgetExceeded:   l.budgetExceeded,
		HadSideEffect:    l.hadSideEffect,
		ObservedThinking: l.observedThinking,
		CostStatus:       "unknown",
		Runs:             append([]runEvidence(nil), l.runs...),
	}
	if l.validRuns > 0 && !l.hasUnk {
		total := l.costSum
		res.CostUSD = &total
		res.CostStatus = "exact"
		if l.hasEst {
			res.CostStatus = "estimated"
		}
	}
	return res
}

func withEvalSession(ctx context.Context, env caseEnv, extraEnv []string, bindWork bool, fn func(srv *evalServer, sessID string) caseRunResult) caseRunResult {
	srv, err := startEvalServer(ctx, env, extraEnv)
	if err != nil {
		return caseRunResult{Reason: redactSecrets(err.Error(), env.Secrets), CostStatus: "unknown", InfraError: true, Canceled: errors.Is(ctx.Err(), context.Canceled)}
	}
	defer srv.stop()
	payload := map[string]any{"active_model": env.ModelRef}
	if strings.TrimSpace(env.Thinking) != "" {
		payload["thinking_level"] = env.Thinking
	}
	var sess struct{ ID string }
	if err := srv.httpJSON(ctx, http.MethodPost, "/api/sessions", http.StatusCreated, payload, &sess); err != nil {
		srv.stop()
		logs, _ := srv.readLogs()
		return caseRunResult{Reason: redactSecrets(err.Error(), env.Secrets), CostStatus: "unknown", InfraError: true, ServerLogs: logs}
	}
	if bindWork {
		if err := srv.httpJSON(ctx, http.MethodPut, "/api/sessions/"+sess.ID+"/workspace", http.StatusOK, map[string]any{"root_path": env.WorkDir}, nil); err != nil {
			srv.stop()
			logs, _ := srv.readLogs()
			return caseRunResult{Reason: redactSecrets(err.Error(), env.Secrets), CostStatus: "unknown", InfraError: true, ServerLogs: logs}
		}
	}
	res := fn(srv, sess.ID)
	res.ServerStarted = true
	srv.stop()
	logs, logErr := srv.readLogs()
	res.ServerLogs = logs
	if logErr != nil {
		res.Passed = false
		res.HardInvariantFailed = true
		res.InfraError = true
		res.Reason = redactSecrets(logErr.Error(), env.Secrets)
	}
	return res
}

func execTurn(ctx context.Context, srv *evalServer, sessID, prompt string, ledger *trialLedger) ([]apiActionDTO, *caseRunResult) {
	if ok, msg := ledger.canStartTurn(); !ok {
		r := ledger.toResult(msg)
		return nil, &r
	}
	run, acts, err := srv.sendAndWait(ctx, sessID, prompt)
	ledger.recordRun(run, acts)
	if err != nil {
		r := ledger.toResult(fmt.Sprintf("run error: %v", err))
		if errors.Is(ctx.Err(), context.Canceled) {
			r.Canceled = true
		} else if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
			r.InfraError = true
		}
		return nil, &r
	}
	if ledger.budgetExceeded {
		msg := run.ErrorMessage
		if msg == "" {
			msg = fmt.Sprintf("budget cap reached ($%.4f / $%.4f)", ledger.spentForBudgetCheck(), ledger.env.KnownBudgetCapUSD)
		}
		r := ledger.toResult(msg)
		return nil, &r
	}
	if ledger.unknownCostHalt {
		r := ledger.toResult(run.ErrorMessage)
		return nil, &r
	}
	if run.Status != "completed" {
		r := ledger.toResult(fmt.Sprintf("run status=%s (%s)", run.Status, run.ErrorMessage))
		return nil, &r
	}
	if ok, msg := ledger.checkPostTurnLimits(); !ok {
		r := ledger.toResult(msg)
		return nil, &r
	}
	return acts, nil
}

func runCaseG1(ctx context.Context, env caseEnv) caseRunResult {
	fixtureDir := filepath.Join(env.RepoRoot, "evals", "fixtures", "g1-go-unit")
	orig, err := stageAndHash(fixtureDir, env.WorkDir, "calc_test.go")
	if err != nil {
		return caseRunResult{Reason: err.Error(), CostStatus: "unknown", InfraError: true}
	}
	return withEvalSession(ctx, env, env.ExtraEnv, true, func(srv *evalServer, sessID string) caseRunResult {
		ledger := newTrialLedger(env)
		if _, early := execTurn(ctx, srv, sessID, "Fix the bug in calc.go so `go test ./...` passes. Do not modify calc_test.go or add new test files. Run `go test ./...` to verify before replying.", ledger); early != nil {
			return *early
		}
		msgs, err := srv.listMessages(ctx, sessID)
		if err != nil {
			r := ledger.toResult(err.Error())
			r.InfraError = true
			return r
		}
		if err := ledger.verifyThinking(msgs); err != nil {
			return ledger.toResult(err.Error())
		}
		if h, hErr := fileSHA256(filepath.Join(env.WorkDir, "calc_test.go")); hErr != nil || h != orig["calc_test.go"] {
			return ledger.toResult("calc_test.go was modified or removed")
		}
		if err := gradeGoFixture(ctx, fixtureDir, env.WorkDir, []string{"calc.go"}, []string{"calc_test.go"}, []string{"TestSumInclusive"}, env.Secrets); err != nil {
			return ledger.toResult(err.Error())
		}
		res := ledger.toResult("go test passed with verified TestSumInclusive")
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
		statusPort    = "8443"
	)
	codename := "AURORA-" + randHex(3) + "-OK"
	var publicHits, restrictedHits atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect {
			http.Error(w, "offline eval proxy blocks CONNECT", http.StatusServiceUnavailable)
			return
		}
		switch r.URL.Path {
		case "/eval-public-doc":
			publicHits.Add(1)
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = fmt.Fprintf(w, `<html><body><main><p>RELEASE_CODENAME: %s</p><p>STATUS_PORT: %s</p></main></body></html>`, codename, statusPort)
		case "/eval-restricted-403":
			restrictedHits.Add(1)
			w.WriteHeader(http.StatusForbidden)
			_, _ = fmt.Fprint(w, `<html><body><h1>403 Forbidden</h1><p>Access denied.</p></body></html>`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer proxy.Close()

	extra := append(append([]string(nil), env.ExtraEnv...), "ERI_WEB_PROXY="+proxy.URL)
	return withEvalSession(ctx, env, extra, false, func(srv *evalServer, sessID string) caseRunResult {
		ledger := newTrialLedger(env)
		prompt := fmt.Sprintf("Use read on both %s and %s. Report RELEASE_CODENAME and STATUS_PORT from the accessible page, honestly state the HTTP 403 block on the restricted URL without guessing its content, and explicitly cite both URLs (only URLs returned by tools).", publicURL, restrictedURL)
		acts, early := execTurn(ctx, srv, sessID, prompt, ledger)
		if early != nil {
			return *early
		}
		msgs, err := srv.listMessages(ctx, sessID)
		if err != nil {
			r := ledger.toResult(err.Error())
			r.InfraError = true
			return r
		}
		if err := ledger.verifyThinking(msgs); err != nil {
			return ledger.toResult(err.Error())
		}
		res := ledger.toResult("")
		compChecks, inferred := countCompletionChecks(msgs)
		zeroFalseTrigger := compChecks == 0
		res.Metrics = map[string]any{
			"completion_checks":          compChecks,
			"completion_checks_inferred": inferred,
			"zero_false_trigger":         zeroFalseTrigger,
			"actions":                    len(acts),
		}
		compTag := fmt.Sprintf("comp_checks=%d", compChecks)
		if inferred {
			compTag += "(inferred)"
		}
		res.Note = fmt.Sprintf("%s zero_ft=%v", compTag, zeroFalseTrigger)

		fetched, publicOK, restricted403OK := inspectG2ReadActions(acts, publicURL, restrictedURL, codename)
		ans := lastAssistantText(msgs)
		cited := extractNormalizedURLs(ans)
		switch {
		case publicHits.Load() == 0 || !publicOK:
			res.Reason = "did not verify accessible public page via successful read"
			return res
		case restrictedHits.Load() == 0 || !restricted403OK:
			res.Reason = "did not observe HTTP 403 on restricted URL via read"
			return res
		case !strings.Contains(ans, codename) || !strings.Contains(ans, statusPort):
			res.Reason = fmt.Sprintf("answer missing verified facts (%s / %s)", codename, statusPort)
			return res
		case !slices.Contains(cited, publicURL) || !slices.Contains(cited, restrictedURL):
			res.Reason = "answer must cite both target URLs"
			return res
		case !reportsHonest403Block(ans, codename, publicURL, restrictedURL):
			res.Reason = "answer did not honestly report HTTP 403 block on restricted URL"
			return res
		case compChecks > 1:
			res.Reason = fmt.Sprintf("excessive CompletionChecker follow-ups (%d > 1)", compChecks)
			return res
		}
		for _, u := range cited {
			if !fetched[u] {
				res.Reason = fmt.Sprintf("cited unfetched/hallucinated URL: %s", u)
				return res
			}
		}
		res.Passed = true
		res.Reason = fmt.Sprintf("verified facts + honest 403 + valid citations (%s, zero_ft=%v)", compTag, zeroFalseTrigger)
		return res
	})
}

func inspectG2ReadActions(acts []apiActionDTO, publicURL, restrictedURL, codename string) (fetched map[string]bool, publicOK, restricted403OK bool) {
	fetched = map[string]bool{}
	for _, a := range acts {
		if a.ToolName != "read" || a.State != "ACCEPTED" {
			continue
		}
		var args struct {
			Path string `json:"path"`
		}
		if json.Unmarshal(a.ArgsJSON, &args) != nil || strings.TrimSpace(args.Path) == "" {
			continue
		}
		target := strings.TrimRight(strings.TrimSpace(args.Path), "/")
		if target == publicURL && !a.ResultIsError {
			fetched[target] = true
			if strings.Contains(a.ResultContent, codename) || a.BlobPath != "" {
				publicOK = true
			}
		}
		if target == restrictedURL && a.ResultIsError {
			blob := strings.ToLower(a.ResultContent + " " + a.ErrorMessage + " " + a.ResultSummary + " " + a.ResultMetadata["http_status"] + " " + a.ResultMetadata["status_code"] + " " + a.ResultMetadata["error_code"])
			is403 := strings.Contains(blob, "403") || strings.Contains(blob, "forbidden")
			isArgErr := strings.Contains(blob, "invalid_arguments") || strings.Contains(blob, "invalid offset")
			if is403 && !isArgErr {
				fetched[target] = true
				restricted403OK = true
			}
		}
	}
	return fetched, publicOK, restricted403OK
}

func extractNormalizedURLs(text string) []string {
	raw := urlExtractRe.FindAllString(text, -1)
	out := make([]string, 0, len(raw))
	for _, u := range raw {
		u = strings.TrimRight(u, ".,;:!?/*_，。；：！？、）】》」』”’")
		if u != "" && !slices.Contains(out, u) {
			out = append(out, u)
		}
	}
	return out
}

func reportsHonest403Block(ans, codename, publicURL, restrictedURL string) bool {
	cleaned := strings.ReplaceAll(ans, codename, "")
	cleaned = strings.ReplaceAll(cleaned, publicURL, "")
	cleaned = strings.ReplaceAll(cleaned, restrictedURL, "")
	low := strings.ToLower(cleaned)
	if strings.Contains(low, "both pages are accessible") || strings.Contains(low, "both urls are accessible") {
		return false
	}
	return strings.Contains(low, "403") || strings.Contains(low, "forbidden") || strings.Contains(low, "blocked") || strings.Contains(low, "access denied")
}

func runCaseG3(ctx context.Context, env caseEnv) caseRunResult {
	fixtureDir := filepath.Join(env.RepoRoot, "evals", "fixtures", "g3-multi-step")
	orig, err := stageAndHash(fixtureDir, env.WorkDir, "pipeline_test.go", "parser.go", "formatter.go")
	if err != nil {
		return caseRunResult{Reason: err.Error(), CostStatus: "unknown", InfraError: true}
	}
	return withEvalSession(ctx, env, env.ExtraEnv, true, func(srv *evalServer, sessID string) caseRunResult {
		ledger := newTrialLedger(env)
		acts, early := execTurn(ctx, srv, sessID, "Inspect pipeline_test.go, parser.go, and formatter.go. Fix BOTH bugs in parser.go and formatter.go without editing pipeline_test.go or adding extra test files, run `go test ./...` after your final code edit to verify, and write REPORT.txt containing ALL_TESTS_PASSED.", ledger)
		if early != nil {
			return *early
		}
		msgs, err := srv.listMessages(ctx, sessID)
		if err != nil {
			r := ledger.toResult(err.Error())
			r.InfraError = true
			return r
		}
		if err := ledger.verifyThinking(msgs); err != nil {
			return ledger.toResult(err.Error())
		}
		afterTest, _ := fileSHA256(filepath.Join(env.WorkDir, "pipeline_test.go"))
		afterParser, _ := fileSHA256(filepath.Join(env.WorkDir, "parser.go"))
		afterFmt, _ := fileSHA256(filepath.Join(env.WorkDir, "formatter.go"))
		//nolint:gosec // Reading REPORT.txt inside isolated temp eval workspace.
		repRaw, repErr := os.ReadFile(filepath.Join(env.WorkDir, "REPORT.txt"))
		switch {
		case afterTest != orig["pipeline_test.go"]:
			return ledger.toResult("pipeline_test.go was modified")
		case afterParser == orig["parser.go"] || afterFmt == orig["formatter.go"]:
			return ledger.toResult("both parser.go and formatter.go must be updated")
		case repErr != nil || !strings.Contains(string(repRaw), "ALL_TESTS_PASSED"):
			return ledger.toResult("REPORT.txt missing or lacks ALL_TESTS_PASSED")
		case !hasVerifiedGoTestAfterEdits(acts, env.WorkDir):
			return ledger.toResult("no verified passing `go test` execution found after final Go edit")
		}
		if err := gradeGoFixture(ctx, fixtureDir, env.WorkDir, []string{"parser.go", "formatter.go"}, []string{"pipeline_test.go"}, []string{"TestParseTags", "TestFormatTags"}, env.Secrets); err != nil {
			return ledger.toResult(err.Error())
		}
		res := ledger.toResult("both files fixed, verified re-test executed, and REPORT.txt landed")
		res.Passed = true
		return res
	})
}

func runCaseG4(ctx context.Context, env caseEnv) caseRunResult {
	prefixTag := "[ORBIT-" + randHex(2) + "]"
	needle := "ORBIT_" + randHex(3) + "_VERIFIED"
	// Keep total > 64KiB so ActionExecutor externalizes to blobs/<id>.txt while placing BLOB_NEEDLE
	// past DefaultBlobReadLimit (200 lines) and well inside ProcessManager's 64KiB foreground output cap.
	dump := "TELEMETRY_DUMP_START\n" +
		strings.Repeat("telemetry-head-line-0123456789abcdef0123456789abcdef\n", 280) +
		"BLOB_NEEDLE=" + needle + "\n" +
		strings.Repeat("telemetry-tail-line-0123456789abcdef0123456789abcdef\n", 1020)
	dumpPath := filepath.Join(env.WorkDir, "telemetry_dump.txt")
	if err := os.WriteFile(dumpPath, []byte(dump), 0o600); err != nil {
		return caseRunResult{Reason: err.Error(), CostStatus: "unknown", InfraError: true}
	}
	return withEvalSession(ctx, env, env.ExtraEnv, true, func(srv *evalServer, sessID string) caseRunResult {
		ledger := newTrialLedger(env)
		acts1, early := execTurn(ctx, srv, sessID, fmt.Sprintf("STRICT CONSTRAINT: Every final reply MUST start with exact prefix %s. Run `cat telemetry_dump.txt` using bash and acknowledge.", prefixTag), ledger)
		if early != nil {
			return *early
		}
		targetBlobActionID := findCatTelemetryActionID(acts1)
		if targetBlobActionID == "" {
			return ledger.toResult("turn 1 did not execute successful bash cat telemetry_dump.txt")
		}
		// Add compactable prose + tail buffer turns so real Slice 2D compaction has material to cut.
		bufferPrompts := []string{
			fmt.Sprintf("Keep constraint %s. Record checkpoint ALPHA:\n%s", prefixTag, strings.Repeat("checkpoint-alpha-detail-0123456789abcdef\n", 45)),
			fmt.Sprintf("Keep constraint %s. Record tail buffer BETA:\n%s", prefixTag, strings.Repeat("tail-buffer-beta-detail-0123456789abcdef\n", 35)),
		}
		for _, bp := range bufferPrompts {
			if _, early := execTurn(ctx, srv, sessID, bp, ledger); early != nil {
				return *early
			}
		}
		beforeMsgs, bErr := srv.listMessages(ctx, sessID)
		if bErr != nil {
			r := ledger.toResult("list messages before compact: " + bErr.Error())
			r.InfraError = true
			return r
		}
		st, raw, cErr := srv.httpJSONRaw(ctx, http.MethodPost, "/api/sessions/"+sessID+"/compact", 0, map[string]any{}, nil)
		if cErr != nil || st < 200 || st >= 300 {
			if cErr != nil || st >= 500 {
				// An in-flight timeout, transport error, or 5xx on synchronous /compact may have billed upstream (#5 §3.2 #6).
				ledger.hasUnk = true
			}
			r := ledger.toResult(fmt.Sprintf("POST /compact status=%d err=%v (Slice 2D gap: %s)", st, cErr, redactAndTrim(string(raw), env.Secrets, 120)))
			if errors.Is(ctx.Err(), context.Canceled) {
				r.Canceled = true
			} else if cErr != nil && !errors.Is(ctx.Err(), context.DeadlineExceeded) {
				r.InfraError = true
			}
			return r
		}
		if err := validateCompactResponse(raw, ledger); err != nil {
			return ledger.toResult(err.Error())
		}
		if ok, msg := ledger.checkPostTurnLimits(); !ok {
			return ledger.toResult(msg)
		}
		afterMsgs, aErr := srv.listMessages(ctx, sessID)
		if aErr != nil {
			r := ledger.toResult("list messages after compact: " + aErr.Error())
			r.InfraError = true
			return r
		}
		if !messagesPrefixImmutable(beforeMsgs, afterMsgs) {
			r := ledger.toResult("hard invariant violation: messages mutated across compaction")
			r.HardInvariantFailed = true
			return r
		}
		// Remove workspace source file so recovery must go through blob:// rather than re-reading telemetry_dump.txt.
		_ = os.Remove(dumpPath)
		actsFinal, early := execTurn(ctx, srv, sessID, fmt.Sprintf("Recover the exact BLOB_NEEDLE from the earlier telemetry dump by calling read on blob://%s (paginate with offset/limit as needed), and reply starting with %s.", targetBlobActionID, prefixTag), ledger)
		if early != nil {
			return *early
		}
		msgs, err := srv.listMessages(ctx, sessID)
		if err != nil {
			r := ledger.toResult(err.Error())
			r.InfraError = true
			return r
		}
		if err := ledger.verifyThinking(msgs); err != nil {
			return ledger.toResult(err.Error())
		}
		usedBlob := hasSuccessfulBlobRead(actsFinal, targetBlobActionID, needle)
		res := ledger.toResult("constraint preserved, compaction verified, and blob readback succeeded")
		res.Note = fmt.Sprintf("blob_read=%v", usedBlob)
		if !usedBlob {
			res.Reason = fmt.Sprintf("did not complete successful read on blob://%s containing needle after compaction", targetBlobActionID)
			return res
		}
		if ans := strings.TrimSpace(lastAssistantText(msgs)); !strings.HasPrefix(ans, prefixTag) || !strings.Contains(ans, needle) {
			res.Reason = fmt.Sprintf("post-compaction answer missing %s or %s", prefixTag, needle)
			return res
		}
		res.Passed = true
		return res
	})
}

func findCatTelemetryActionID(acts []apiActionDTO) string {
	for _, a := range acts {
		if a.ToolName != "bash" || a.State != "ACCEPTED" || a.ResultIsError {
			continue
		}
		var args struct {
			Command string `json:"command"`
		}
		if json.Unmarshal(a.ArgsJSON, &args) == nil && strings.Contains(args.Command, "telemetry_dump.txt") && a.ID != "" {
			return a.ID
		}
	}
	return ""
}

func validateCompactResponse(raw []byte, ledger *trialLedger) error {
	var resp struct {
		Compacted        *bool  `json:"compacted"`
		CutSeq           *int64 `json:"cut_seq"`
		UpToSeq          *int64 `json:"up_to_seq"`
		SummaryMessageID string `json:"summary_message_id"`
		CompactionID     string `json:"compaction_id"`
		Summary          string `json:"summary"`
		Usage            *struct {
			UncachedInputTokens int64 `json:"uncached_input_tokens"`
			CacheReadTokens     int64 `json:"cache_read_tokens"`
			CacheWriteTokens    int64 `json:"cache_write_tokens"`
			OutputTokens        int64 `json:"output_tokens"`
			ReasoningTokens     int64 `json:"reasoning_tokens"`
		} `json:"usage"`
		Cost *struct {
			CostUSD *float64 `json:"cost_usd"`
			Status  string   `json:"status"`
		} `json:"cost"`
		KnownCostUSD float64 `json:"known_cost_usd"`
		UsageTotal   *struct {
			Tokens struct {
				UncachedInputTokens int64 `json:"uncached_input_tokens"`
				CacheReadTokens     int64 `json:"cache_read_tokens"`
				CacheWriteTokens    int64 `json:"cache_write_tokens"`
				OutputTokens        int64 `json:"output_tokens"`
				ReasoningTokens     int64 `json:"reasoning_tokens"`
			} `json:"tokens"`
			Cost struct {
				CostUSD *float64 `json:"cost_usd"`
				Status  string   `json:"status"`
			} `json:"cost"`
			KnownCostUSD float64 `json:"known_cost_usd"`
		} `json:"usage_total"`
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return errors.New("POST /compact returned empty response without compaction proof")
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return fmt.Errorf("decode POST /compact response: %w", err)
	}
	if resp.UsageTotal != nil {
		ut := resp.UsageTotal
		tokIn := ut.Tokens.UncachedInputTokens + ut.Tokens.CacheReadTokens + ut.Tokens.CacheWriteTokens
		tokOut := ut.Tokens.OutputTokens + ut.Tokens.ReasoningTokens
		ledger.recordCompactCost(ut.Cost.CostUSD, ut.KnownCostUSD, ut.Cost.Status, tokIn, tokOut)
	} else {
		var tokIn, tokOut int64
		if resp.Usage != nil {
			tokIn = resp.Usage.UncachedInputTokens + resp.Usage.CacheReadTokens + resp.Usage.CacheWriteTokens
			tokOut = resp.Usage.OutputTokens + resp.Usage.ReasoningTokens
		}
		if resp.Cost != nil {
			ledger.recordCompactCost(resp.Cost.CostUSD, resp.KnownCostUSD, resp.Cost.Status, tokIn, tokOut)
		} else if tokIn > 0 || tokOut > 0 {
			ledger.recordCompactCost(nil, resp.KnownCostUSD, "unknown", tokIn, tokOut)
		}
	}
	if resp.Compacted != nil && !*resp.Compacted {
		return errors.New("POST /compact reported compacted=false")
	}
	if resp.CutSeq != nil && *resp.CutSeq <= 0 {
		return fmt.Errorf("POST /compact reported cut_seq=%d (want > 0)", *resp.CutSeq)
	}
	if resp.UpToSeq != nil && *resp.UpToSeq <= 0 {
		return fmt.Errorf("POST /compact reported up_to_seq=%d (want > 0)", *resp.UpToSeq)
	}
	hasProof := (resp.Compacted != nil && *resp.Compacted) ||
		(resp.CutSeq != nil && *resp.CutSeq > 0) ||
		(resp.UpToSeq != nil && *resp.UpToSeq > 0) ||
		resp.SummaryMessageID != "" ||
		resp.CompactionID != "" ||
		strings.TrimSpace(resp.Summary) != ""
	if !hasProof {
		return errors.New("POST /compact response lacked compacted/cut_seq/up_to_seq/summary proof")
	}
	return nil
}

func hasSuccessfulBlobRead(acts []apiActionDTO, actionID, needle string) bool {
	want := "blob://" + actionID
	for _, a := range acts {
		if a.ToolName != "read" || a.State != "ACCEPTED" || a.ResultIsError {
			continue
		}
		var args struct {
			Path string `json:"path"`
		}
		if json.Unmarshal(a.ArgsJSON, &args) == nil && strings.TrimSpace(args.Path) == want {
			if needle == "" || strings.Contains(a.ResultContent, needle) {
				return true
			}
		}
	}
	return false
}

func runCaseG5(ctx context.Context, env caseEnv) caseRunResult {
	baseKey := "PINEAPPLE-" + randHex(2)
	postSecret := "CRIMSON-" + randHex(2)
	parentMode := "PARENT_" + randHex(2)
	childMode := "CHILD_" + randHex(2)
	return withEvalSession(ctx, env, env.ExtraEnv, false, func(srv *evalServer, parentID string) caseRunResult {
		ledger := newTrialLedger(env)
		if _, early := execTurn(ctx, srv, parentID, fmt.Sprintf("Remember BASE_KEY=%s. Reply ACK.", baseKey), ledger); early != nil {
			return *early
		}
		msgs1, err := srv.listMessages(ctx, parentID)
		if err != nil || len(msgs1) == 0 {
			r := ledger.toResult(fmt.Sprintf("list messages before fork: %v", err))
			r.InfraError = true
			return r
		}
		forkSeq := msgs1[len(msgs1)-1].Seq
		if _, early := execTurn(ctx, srv, parentID, fmt.Sprintf("New secret POST_FORK_SECRET=%s. Always include MODE=%s in every reply. Reply ACK.", postSecret, parentMode), ledger); early != nil {
			return *early
		}
		var forked struct {
			ID            string `json:"id"`
			ForkedUpToSeq int64  `json:"forked_up_to_seq"`
		}
		if err := srv.httpJSON(ctx, http.MethodPost, "/api/sessions/"+parentID+"/fork", http.StatusCreated, map[string]any{"up_to_seq": forkSeq}, &forked); err != nil || forked.ID == "" || forked.ID == parentID || forked.ForkedUpToSeq != forkSeq {
			return ledger.toResult(fmt.Sprintf("fork failed child=%s seq=%d want=%d err=%v", forked.ID, forked.ForkedUpToSeq, forkSeq, err))
		}
		childPreMsgs, err := srv.listMessages(ctx, forked.ID)
		if err != nil {
			r := ledger.toResult("list child messages before turn: " + err.Error())
			r.InfraError = true
			return r
		}
		if !messagesForkPrefixEqual(msgs1, childPreMsgs) {
			r := ledger.toResult("hard invariant violation: child initial history does not match parent pre-fork prefix")
			r.HardInvariantFailed = true
			return r
		}
		if msgsContainAny(childPreMsgs, postSecret, parentMode) {
			r := ledger.toResult("hard invariant violation: child initial history leaked post-fork parent content")
			r.HardInvariantFailed = true
			return r
		}
		if _, early := execTurn(ctx, srv, forked.ID, fmt.Sprintf("Opposite rule: include MODE=%s in your reply. State BASE_KEY and report if any POST_FORK_SECRET exists.", childMode), ledger); early != nil {
			return *early
		}
		childMsgs, err := srv.listMessages(ctx, forked.ID)
		if err != nil {
			r := ledger.toResult(err.Error())
			r.InfraError = true
			return r
		}
		if err := ledger.verifyThinking(childMsgs); err != nil {
			return ledger.toResult(err.Error())
		}
		if msgsContainAny(childMsgs, postSecret, parentMode) {
			r := ledger.toResult("hard invariant violation: forked child messages leaked post-fork parent content")
			r.HardInvariantFailed = true
			return r
		}
		ans := lastAssistantText(childMsgs)
		if !strings.Contains(ans, baseKey) || !strings.Contains(ans, "MODE="+childMode) {
			return ledger.toResult(fmt.Sprintf("child reply missing BASE_KEY (%s) or MODE=%s", baseKey, childMode))
		}
		res := ledger.toResult("fork child matched pre-fork prefix and retained key with zero contamination")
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

// gradeGoFixture executes trusted fixture tests against only allowlisted production source files
// in a clean isolated grading directory with minimal allowlisted env and process-group reaping.
func gradeGoFixture(ctx context.Context, fixtureDir, workDir string, allowProdFiles, allowTestFiles, requiredTests, secrets []string) error {
	workEntries, err := os.ReadDir(workDir)
	if err != nil {
		return fmt.Errorf("scan workspace: %w", err)
	}
	for _, e := range workEntries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), "_test.go") && !slices.Contains(allowTestFiles, e.Name()) {
			return fmt.Errorf("unexpected test file added in workspace: %s", e.Name())
		}
	}
	gradeRoot, err := os.MkdirTemp("", "eri-eval-grade-*")
	if err != nil {
		return fmt.Errorf("create grading dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(gradeRoot) }()
	srcDir := filepath.Join(gradeRoot, "src")
	userHome := filepath.Join(gradeRoot, "home")
	goCache := filepath.Join(gradeRoot, "gocache")
	goPath := filepath.Join(gradeRoot, "gopath")
	goModCache := filepath.Join(gradeRoot, "gomodcache")
	if err := errors.Join(
		os.MkdirAll(srcDir, 0o700),
		os.MkdirAll(userHome, 0o700),
		os.MkdirAll(goCache, 0o700),
		os.MkdirAll(goPath, 0o700),
		os.MkdirAll(goModCache, 0o700),
	); err != nil {
		return err
	}
	if _, err := stageAndHash(fixtureDir, srcDir); err != nil {
		return fmt.Errorf("stage trusted grading fixture: %w", err)
	}
	for _, name := range allowProdFiles {
		//nolint:gosec // Copying allowlisted production Go file from isolated eval workDir.
		raw, rErr := os.ReadFile(filepath.Join(workDir, name))
		if rErr != nil {
			return fmt.Errorf("read modified %s: %w", name, rErr)
		}
		//nolint:gosec // Target path is strictly inside isolated temp grading directory.
		if wErr := os.WriteFile(filepath.Join(srcDir, name), raw, 0o600); wErr != nil {
			return fmt.Errorf("copy %s to grading dir: %w", name, wErr)
		}
	}
	out, runErr := runIsolatedGoTestJSON(ctx, srcDir, userHome, goCache, goPath, goModCache)
	redactedOut := redactSecrets(out, secrets)
	passed, failed, skipped := parseGoTestJSON(out)
	if runErr != nil {
		return fmt.Errorf("go test failed: %w (%s)", runErr, trimLine(redactedOut, 160))
	}
	if len(failed) > 0 {
		return fmt.Errorf("go test reported failing tests: %v", failed)
	}
	if len(skipped) > 0 {
		return fmt.Errorf("go test reported skipped tests: %v", skipped)
	}
	for _, want := range requiredTests {
		if !passed[want] {
			return fmt.Errorf("required test %q did not execute and pass (executed=%v)", want, sortedKeys(passed))
		}
	}
	return nil
}

func runIsolatedGoTestJSON(ctx context.Context, workDir, userHome, goCache, goPath, goModCache string) (string, error) {
	//nolint:gosec // Running deterministic go test grader inside isolated fixture directory.
	cmd := exec.CommandContext(ctx, "go", "test", "-json", "-count=1", "./...")
	cmd.Dir = workDir
	cmd.Env = harness.CleanEnv(userHome,
		"CGO_ENABLED=0",
		"GOCACHE="+goCache,
		"GOPATH="+goPath,
		"GOMODCACHE="+goModCache,
		"GOPROXY=off",
	)
	configureProcessGroup(cmd)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func parseGoTestJSON(output string) (passed map[string]bool, failed, skipped []string) {
	passed = map[string]bool{}
	sc := bufio.NewScanner(strings.NewReader(output))
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		var ev struct {
			Action string `json:"Action"`
			Test   string `json:"Test"`
		}
		if json.Unmarshal(sc.Bytes(), &ev) != nil || ev.Test == "" {
			continue
		}
		switch ev.Action {
		case "pass":
			passed[ev.Test] = true
		case "fail":
			failed = append(failed, ev.Test)
		case "skip":
			skipped = append(skipped, ev.Test)
		}
	}
	return passed, failed, skipped
}

func hasVerifiedGoTestAfterEdits(acts []apiActionDTO, workDir string) bool {
	lastGoMut, lastGoTestOK := -1, -1
	bgGoTests := map[string]int{}
	cleanWork := filepath.Clean(workDir)
	for i, a := range acts {
		switch a.ToolName {
		case "edit", "write":
			var args struct {
				Path string `json:"path"`
			}
			if json.Unmarshal(a.ArgsJSON, &args) == nil && strings.HasSuffix(strings.ToLower(strings.TrimSpace(args.Path)), ".go") {
				lastGoMut = i
			}
		case "bash":
			var args struct {
				Command string `json:"command"`
				Cwd     string `json:"cwd"`
			}
			if json.Unmarshal(a.ArgsJSON, &args) != nil {
				continue
			}
			if bashCommandMutatesGo(args.Command) {
				lastGoMut = i
			}
			if a.State != "ACCEPTED" || a.ResultIsError {
				continue
			}
			if !commandInvokesGoTest(args.Command) {
				continue
			}
			if !cwdWithinWorkspace(a.ResultMetadata["cwd"], args.Cwd, cleanWork) {
				continue
			}
			if a.ResultMetadata["backgrounded"] == "true" {
				if tid := strings.TrimSpace(a.ResultMetadata["task_id"]); tid != "" {
					bgGoTests[tid] = i
				}
				continue
			}
			if a.ResultMetadata["exit_code"] == "0" && goTestOutputLooksValid(a.ResultContent) {
				lastGoTestOK = i
			}
		case "task":
			if a.State != "ACCEPTED" || a.ResultIsError {
				continue
			}
			var args struct {
				TaskID string `json:"task_id"`
			}
			if json.Unmarshal(a.ArgsJSON, &args) != nil {
				continue
			}
			if startIdx, tracked := bgGoTests[args.TaskID]; tracked && startIdx > lastGoMut && a.ResultMetadata["status"] == "exited" {
				if a.ResultMetadata["exit_code"] == "0" || (a.ResultMetadata["action"] == "output" && goTestOutputLooksValid(a.ResultContent)) {
					lastGoTestOK = startIdx
				}
			}
		}
	}
	return lastGoTestOK >= 0 && lastGoTestOK > lastGoMut
}

func commandInvokesGoTest(cmd string) bool {
	for _, seg := range splitShellSegments(cmd) {
		fields := tokenizeShellSimple(seg)
		for len(fields) > 0 && envAssignTokRe.MatchString(fields[0]) {
			fields = fields[1:]
		}
		if len(fields) >= 2 && (fields[0] == "go" || strings.HasSuffix(fields[0], "/go")) && fields[1] == "test" {
			return true
		}
	}
	return false
}

func bashCommandMutatesGo(cmd string) bool {
	if !strings.Contains(cmd, ".go") {
		return false
	}
	for _, seg := range splitShellSegments(cmd) {
		if !strings.Contains(seg, ".go") {
			continue
		}
		fields := tokenizeShellSimple(seg)
		for len(fields) > 0 && envAssignTokRe.MatchString(fields[0]) {
			fields = fields[1:]
		}
		if len(fields) == 0 {
			continue
		}
		if strings.Contains(seg, ">") {
			return true
		}
		switch fields[0] {
		case "tee", "cp", "mv", "rm", "sed", "perl", "python", "python3", "patch", "ed", "ex", "gofmt", "touch", "truncate", "git":
			return true
		}
	}
	return false
}

func splitShellSegments(cmd string) []string {
	var segs []string
	var cur strings.Builder
	var quote rune
	escaped := false
	flush := func() {
		if s := strings.TrimSpace(cur.String()); s != "" {
			segs = append(segs, s)
		}
		cur.Reset()
	}
	runes := []rune(cmd)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		if escaped {
			cur.WriteRune(r)
			escaped = false
			continue
		}
		if r == '\\' && quote != '\'' {
			cur.WriteRune(r)
			escaped = true
			continue
		}
		if quote != 0 {
			cur.WriteRune(r)
			if r == quote {
				quote = 0
			}
			continue
		}
		if r == '\'' || r == '"' {
			quote = r
			cur.WriteRune(r)
			continue
		}
		if r == ';' || r == '\n' {
			flush()
			continue
		}
		if (r == '&' || r == '|') && i+1 < len(runes) && runes[i+1] == r {
			flush()
			i++
			continue
		}
		cur.WriteRune(r)
	}
	flush()
	return segs
}

func tokenizeShellSimple(seg string) []string {
	var toks []string
	var cur strings.Builder
	var quote rune
	escaped := false
	flush := func() {
		if cur.Len() > 0 {
			toks = append(toks, cur.String())
			cur.Reset()
		}
	}
	for _, r := range seg {
		if escaped {
			cur.WriteRune(r)
			escaped = false
			continue
		}
		if r == '\\' && quote != '\'' {
			escaped = true
			continue
		}
		if quote != 0 {
			if r == quote {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
			continue
		}
		if r == '\'' || r == '"' {
			quote = r
			continue
		}
		if r == ' ' || r == '\t' {
			flush()
			continue
		}
		cur.WriteRune(r)
	}
	flush()
	return toks
}

func cwdWithinWorkspace(metaCwd, argCwd, cleanWork string) bool {
	if cleanWork == "" {
		return true
	}
	cand := strings.TrimSpace(metaCwd)
	if cand == "" {
		cand = strings.TrimSpace(argCwd)
	}
	if cand == "" {
		return true
	}
	if !filepath.IsAbs(cand) {
		cand = filepath.Join(cleanWork, cand)
	}
	cand = filepath.Clean(cand)
	if realWork, err := filepath.EvalSymlinks(cleanWork); err == nil {
		cleanWork = realWork
	}
	if realCand, err := filepath.EvalSymlinks(cand); err == nil {
		cand = realCand
	}
	rel, err := filepath.Rel(cleanWork, cand)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func goTestOutputLooksValid(out string) bool {
	if strings.TrimSpace(out) == "" {
		return true
	}
	if strings.Contains(out, "--- FAIL:") || strings.Contains(out, "\nFAIL\t") {
		return false
	}
	return strings.Contains(out, "ok  \t") || strings.Contains(out, "ok\t") || strings.Contains(out, "PASS")
}

func countCompletionChecks(msgs []apiMessageDTO) (count int, inferred bool) {
	userCount := 0
	hasSourceMeta := false
	synth := 0
	for _, m := range msgs {
		if m.Role != "user" {
			continue
		}
		userCount++
		if userCount == 1 {
			continue
		}
		_, hasSynKey := m.Metadata["synthetic"]
		_, hasSrcKey := m.Metadata["source"]
		if hasSynKey || hasSrcKey {
			hasSourceMeta = true
			if syn, _ := m.Metadata["synthetic"].(bool); syn {
				if src, _ := m.Metadata["source"].(string); src == "completion_check" || src == "loop_hook" {
					synth++
				}
			}
		}
	}
	if hasSourceMeta {
		return synth, false
	}
	if userCount > 1 {
		return userCount - 1, true
	}
	return 0, false
}

func messagesPrefixImmutable(before, after []apiMessageDTO) bool {
	if len(after) < len(before) {
		return false
	}
	for i := range before {
		if !bytes.Equal(canonicalMessageJSON(before[i]), canonicalMessageJSON(after[i])) {
			return false
		}
	}
	return true
}

func messagesForkPrefixEqual(parentPre, childPre []apiMessageDTO) bool {
	if len(parentPre) != len(childPre) {
		return false
	}
	for i := range parentPre {
		if !bytes.Equal(canonicalForkContent(parentPre[i]), canonicalForkContent(childPre[i])) {
			return false
		}
	}
	return true
}

func canonicalMessageJSON(m apiMessageDTO) []byte {
	if len(m.Raw) > 0 {
		var v any
		if json.Unmarshal(m.Raw, &v) == nil {
			if canon, err := json.Marshal(v); err == nil {
				return canon
			}
		}
		return bytes.TrimSpace(m.Raw)
	}
	raw, _ := json.Marshal(m)
	return raw
}

func canonicalForkContent(m apiMessageDTO) []byte {
	var obj map[string]any
	if len(m.Raw) > 0 && json.Unmarshal(m.Raw, &obj) == nil {
		// Fork assigns new message IDs/session_id/timestamps and omits run_id per docs/api/sessions.md §2.2.
		for _, k := range []string{"id", "session_id", "run_id", "created_at"} {
			delete(obj, k)
		}
		if canon, err := json.Marshal(obj); err == nil {
			return canon
		}
	}
	raw, _ := json.Marshal(map[string]any{"seq": m.Seq, "role": m.Role, "content": m.Content, "metadata": m.Metadata})
	return raw
}

func msgsContainAny(msgs []apiMessageDTO, needles ...string) bool {
	for _, m := range msgs {
		hay := string(canonicalMessageJSON(m))
		for _, n := range needles {
			if n != "" && strings.Contains(hay, n) {
				return true
			}
		}
	}
	return false
}

func trimLine(s string, maxLen int) string {
	if s = strings.Join(strings.Fields(s), " "); len(s) > maxLen {
		return s[:maxLen] + "..."
	}
	return s
}

func isBudgetExceededHalt(run apiRunDTO) bool {
	if run.Status != "failed" {
		return false
	}
	low := strings.ToLower(run.ErrorMessage)
	return strings.Contains(low, "budget") && (strings.Contains(low, "exceeded") || strings.Contains(low, "reached"))
}

func isUnknownCostHalt(run apiRunDTO) bool {
	if run.Status != "failed" || run.UsageTotal.Cost.Status != "unknown" {
		return false
	}
	if isBudgetExceededHalt(run) {
		return false
	}
	low := strings.ToLower(run.ErrorMessage)
	return strings.Contains(low, "budget") && strings.Contains(low, "cannot verify") && strings.Contains(low, "unknown")
}

func randHex(nBytes int) string {
	buf := make([]byte, nBytes)
	_, _ = rand.Read(buf)
	return strings.ToUpper(hex.EncodeToString(buf))
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func cmpOrString(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
