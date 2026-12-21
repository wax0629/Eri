//go:build eval_agent

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const baselineSchemaVersion = 1

type runnerOptions struct {
	Model, Thinking, CaseFilter, SliceLabel     string
	K, MaxSteps                                 int
	BudgetUSD                                   float64
	Timeout                                     time.Duration
	UpdateBaseline                              bool
	RepoRoot, BinPath, BaselinesPath, ReportDir string
}

type trialResult struct {
	TrialIndex    int            `json:"trial_index"`
	Passed        bool           `json:"passed"`
	SkippedBudget bool           `json:"skipped_budget,omitempty"`
	Canceled      bool           `json:"canceled,omitempty"`
	InfraError    bool           `json:"infra_error,omitempty"`
	Steps         int            `json:"steps"`
	LatencyMS     int64          `json:"latency_ms"`
	TokensIn      int64          `json:"tokens_in"`
	TokensOut     int64          `json:"tokens_out"`
	CostUSD       *float64       `json:"cost_usd"`
	KnownCostUSD  float64        `json:"known_cost_usd,omitempty"`
	CostStatus    string         `json:"cost_status"`
	Reason        string         `json:"reason"`
	Note          string         `json:"note,omitempty"`
	Runs          []runEvidence  `json:"runs,omitempty"`
	Metrics       map[string]any `json:"metrics,omitempty"`
}

type caseAggregate struct {
	ID                  string        `json:"id"`
	Category            string        `json:"category"`
	PlannedTrials       int           `json:"planned_trials"`
	ExecutedTrials      int           `json:"executed_trials"`
	PassedTrials        int           `json:"passed_trials"`
	FailedTrials        int           `json:"failed_trials"`
	SkippedBudgetTrials int           `json:"skipped_budget_trials,omitempty"`
	CanceledTrials      int           `json:"canceled_trials,omitempty"`
	InfraErrorTrials    int           `json:"infra_error_trials,omitempty"`
	PassRate            float64       `json:"pass_rate"`
	AnyPassed           bool          `json:"any_passed"`
	AvgSteps            float64       `json:"avg_steps"`
	AvgLatencyMS        int64         `json:"avg_latency_ms"`
	AvgCostUSD          *float64      `json:"avg_cost_usd"`
	CostStatus          string        `json:"cost_status"`
	Note                string        `json:"note,omitempty"`
	Trials              []trialResult `json:"trials"`
}

type evalSummary struct {
	PlannedTrials       int      `json:"planned_trials"`
	ExecutedTrials      int      `json:"executed_trials"`
	TotalTrials         int      `json:"total_trials"`
	PassedTrials        int      `json:"passed_trials"`
	FailedTrials        int      `json:"failed_trials"`
	SkippedBudgetTrials int      `json:"skipped_budget_trials,omitempty"`
	CanceledTrials      int      `json:"canceled_trials,omitempty"`
	InfraErrorTrials    int      `json:"infra_error_trials,omitempty"`
	PassRate            float64  `json:"pass_rate"`
	PassAtKRate         float64  `json:"pass_at_k_rate"`
	AvgSteps            float64  `json:"avg_steps"`
	AvgLatencyMS        int64    `json:"avg_latency_ms"`
	TotalCostUSD        *float64 `json:"total_cost_usd"`
	KnownCostUSD        float64  `json:"known_cost_usd,omitempty"`
	AvgCostUSD          *float64 `json:"avg_cost_usd"`
	CostStatus          string   `json:"cost_status"`
	BudgetUSD           float64  `json:"budget_usd"`
	BudgetHalted        bool     `json:"budget_halted"`
}

type evalReport struct {
	Timestamp time.Time       `json:"timestamp"`
	Commit    string          `json:"commit"`
	Source    string          `json:"config_source"`
	Track     trackKey        `json:"track"`
	K         int             `json:"k"`
	MaxSteps  int             `json:"max_steps"`
	Timeout   string          `json:"timeout"`
	Summary   evalSummary     `json:"summary"`
	Diff      baselineDiff    `json:"baseline_diff"`
	Cases     []caseAggregate `json:"cases"`
}

type baselinesFile struct {
	SchemaVersion int             `json:"schema_version"`
	Entries       []baselineEntry `json:"entries"`
}

type baselineEntry struct {
	Commit        string             `json:"commit"`
	Slice         string             `json:"slice,omitempty"`
	RecordedAt    string             `json:"recorded_at"`
	ModelID       string             `json:"model_id"`
	WireAPI       string             `json:"wire_api"`
	ThinkingLevel string             `json:"thinking_level"`
	PassRate      float64            `json:"pass_rate"`
	PassAtKRate   float64            `json:"pass_at_k_rate,omitempty"`
	AvgSteps      float64            `json:"avg_steps"`
	AvgLatencyMS  int64              `json:"avg_latency_ms"`
	AvgCostUSD    *float64           `json:"avg_cost_usd"`
	CostStatus    string             `json:"cost_status"`
	CasePass      map[string]float64 `json:"case_pass,omitempty"`
}

type baselineDiff struct {
	Found             bool               `json:"found"`
	OverallComparable bool               `json:"overall_comparable"`
	BaseCommit        string             `json:"base_commit,omitempty"`
	PassRateDelta     float64            `json:"pass_rate_delta"`
	AvgStepsDelta     float64            `json:"avg_steps_delta"`
	AvgCostUSDDelta   *float64           `json:"avg_cost_usd_delta"`
	CasePassDelta     map[string]float64 `json:"case_pass_delta,omitempty"`
}

func runEvalSuite(ctx context.Context, opts runnerOptions, cfg *resolvedConfig, cases []evalCase) evalReport {
	now := time.Now().UTC()
	budgetActive := cfg.HasPricing && opts.BudgetUSD > 0
	anyUnk := !cfg.HasPricing
	var batchSpend float64
	var budgetHalted, anyEst bool
	var plannedT, execT, passedT, failedT, skippedT, canceledT, infraT, totalSteps int
	var totalLat int64
	var executedCases, anyPassedCases int
	aggs := make([]caseAggregate, 0, len(cases))
	extraEnv := append([]string(nil), cfg.PassEnv...)
	if gocache := strings.TrimSpace(os.Getenv("GOCACHE")); gocache != "" {
		extraEnv = append(extraEnv, "GOCACHE="+gocache)
	}
	for _, c := range cases {
		agg := caseAggregate{ID: c.ID, Category: c.Category, PlannedTrials: opts.K, Trials: make([]trialResult, 0, opts.K)}
		var stepSum int
		var latSum int64
		var costSum float64
		var costUnk, costEst bool
		for trial := 1; trial <= opts.K; trial++ {
			plannedT++
			if ctx.Err() != nil {
				canceledT++
				agg.CanceledTrials++
				agg.Trials = append(agg.Trials, trialResult{
					TrialIndex: trial, Canceled: true, CostStatus: "unknown",
					Reason: fmt.Sprintf("canceled before trial start: %v", ctx.Err()),
				})
				continue
			}
			if opts.BudgetUSD > 0 && batchSpend >= opts.BudgetUSD {
				budgetHalted = true
				skippedT++
				agg.SkippedBudgetTrials++
				agg.Trials = append(agg.Trials, trialResult{
					TrialIndex: trial, SkippedBudget: true, CostStatus: "unknown",
					Reason: fmt.Sprintf("budget cap reached ($%.4f >= $%.2f); skipped", batchSpend, opts.BudgetUSD),
				})
				continue
			}
			remBudget := 0.0
			if opts.BudgetUSD > 0 {
				remBudget = opts.BudgetUSD - batchSpend
			}
			tr, degraded, trialHalted := executeTrial(ctx, opts, cfg, c, trial, budgetActive, remBudget, extraEnv)
			if degraded {
				budgetActive, anyUnk = false, true
			}
			if trialHalted {
				budgetHalted = true
			}
			agg.Trials = append(agg.Trials, tr)
			if tr.Canceled {
				canceledT++
				agg.CanceledTrials++
			}
			if tr.InfraError {
				infraT++
				agg.InfraErrorTrials++
			}
			agg.ExecutedTrials++
			execT++
			if tr.Passed {
				agg.PassedTrials++
				passedT++
			} else {
				agg.FailedTrials++
				failedT++
			}
			stepSum, totalSteps = stepSum+tr.Steps, totalSteps+tr.Steps
			latSum, totalLat = latSum+tr.LatencyMS, totalLat+tr.LatencyMS
			if tr.CostStatus == "unknown" || tr.CostUSD == nil {
				costUnk, anyUnk = true, true
				batchSpend += tr.KnownCostUSD
			} else {
				costEst, anyEst = costEst || tr.CostStatus == "estimated", anyEst || tr.CostStatus == "estimated"
				costSum += *tr.CostUSD
				batchSpend += *tr.CostUSD
			}
			if opts.BudgetUSD > 0 && batchSpend > opts.BudgetUSD {
				budgetHalted = true
			}
			if agg.Note == "" && tr.Note != "" {
				agg.Note = tr.Note
			} else if agg.Note == "" && !tr.Passed {
				agg.Note = redactAndTrim(tr.Reason, cfg.Secrets, 60)
			}
		}
		if agg.ExecutedTrials > 0 {
			executedCases++
			agg.PassRate = float64(agg.PassedTrials) / float64(agg.ExecutedTrials)
			agg.AnyPassed = agg.PassedTrials > 0
			if agg.AnyPassed {
				anyPassedCases++
			}
			agg.AvgSteps = float64(stepSum) / float64(agg.ExecutedTrials)
			agg.AvgLatencyMS = latSum / int64(agg.ExecutedTrials)
		}
		agg.CostStatus, agg.AvgCostUSD = aggregateCost(costSum, agg.ExecutedTrials, costUnk, costEst)
		aggs = append(aggs, agg)
	}
	sum := evalSummary{
		PlannedTrials:       plannedT,
		ExecutedTrials:      execT,
		TotalTrials:         plannedT,
		PassedTrials:        passedT,
		FailedTrials:        failedT,
		SkippedBudgetTrials: skippedT,
		CanceledTrials:      canceledT,
		InfraErrorTrials:    infraT,
		KnownCostUSD:        batchSpend,
		BudgetUSD:           opts.BudgetUSD,
		BudgetHalted:        budgetHalted,
	}
	if execT > 0 {
		sum.PassRate = float64(passedT) / float64(execT)
		sum.AvgSteps = float64(totalSteps) / float64(execT)
		sum.AvgLatencyMS = totalLat / int64(execT)
	}
	if executedCases > 0 {
		sum.PassAtKRate = float64(anyPassedCases) / float64(executedCases)
	}
	if sum.CostStatus, sum.AvgCostUSD = aggregateCost(batchSpend, execT, anyUnk, anyEst); sum.CostStatus != "unknown" {
		total := batchSpend
		sum.TotalCostUSD = &total
	}
	return evalReport{
		Timestamp: now, Commit: resolveGitShortCommit(opts.RepoRoot), Source: cfg.Source,
		Track: cfg.Track, K: opts.K, MaxSteps: opts.MaxSteps, Timeout: opts.Timeout.String(), Summary: sum, Cases: aggs,
	}
}

func executeTrial(ctx context.Context, opts runnerOptions, cfg *resolvedConfig, c evalCase, idx int, budgetActive bool, rem float64, extraEnv []string) (trialResult, bool, bool) {
	trialCtx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()
	start := time.Now()
	degraded := false
	budgetHalted := false

	var totalSteps int
	var totalIn, totalOut int64
	var totalKnownCost float64
	var allRuns []runEvidence
	var anyUnknown bool

	for attempt := 0; attempt < 2; attempt++ {
		remSteps := opts.MaxSteps
		if opts.MaxSteps > 0 {
			remSteps = max(0, opts.MaxSteps-totalSteps)
		}
		knownCap := 0.0
		if opts.BudgetUSD > 0 && rem-totalKnownCost > 0 {
			knownCap = rem - totalKnownCost
		}
		serverBudget := 0.0
		if budgetActive && knownCap > 0 {
			serverBudget = knownCap
		}
		res := runIsolatedTrial(trialCtx, opts, cfg, c, remSteps, serverBudget, knownCap, extraEnv)
		for i := range res.Runs {
			res.Runs[i].Attempt = attempt + 1
		}
		allRuns = append(allRuns, res.Runs...)
		totalSteps += res.Steps
		totalIn += res.TokensIn
		totalOut += res.TokensOut
		attemptKnown := res.KnownCostUSD
		if res.CostStatus != "unknown" && res.CostUSD != nil {
			attemptKnown = *res.CostUSD
		} else {
			anyUnknown = true
		}
		totalKnownCost += attemptKnown

		// Enforce combined trial step/budget limits across all attempts & runs.
		if opts.BudgetUSD > 0 && rem > 0 && (res.BudgetExceeded || totalKnownCost > rem) {
			budgetHalted = true
			res.BudgetExceeded = true
			if res.Passed {
				res.Passed = false
				res.Reason = fmt.Sprintf("trial spend $%.4f exceeded remaining budget $%.4f", totalKnownCost, rem)
			}
		}
		if opts.MaxSteps > 0 && totalSteps > opts.MaxSteps && res.Passed {
			res.Passed = false
			res.Reason = fmt.Sprintf("trial total steps=%d exceeded --max-steps=%d", totalSteps, opts.MaxSteps)
		}

		// Retry once without --max-budget ONLY when attempt 0 hit pure unknown-cost fail-closed
		// without side effects, hard-invariant violations, infra errors, step exhaustion, budget overrun, or timeout/cancel.
		canRetry := attempt == 0 && budgetActive && res.UnknownCostHalt &&
			!res.BudgetExceeded && !res.HadSideEffect && !res.HardInvariantFailed &&
			!res.InfraError && !res.Canceled && trialCtx.Err() == nil &&
			(opts.MaxSteps <= 0 || totalSteps < opts.MaxSteps) &&
			(rem <= 0 || totalKnownCost < rem)
		if canRetry {
			budgetActive = false
			degraded = true
			anyUnknown = true
			continue
		}

		finalStatus := res.CostStatus
		finalCost := res.CostUSD
		if degraded || anyUnknown || finalStatus == "" || finalStatus == "unknown" || finalCost == nil {
			finalStatus = "unknown"
			finalCost = nil
		} else {
			sum := totalKnownCost
			finalCost = &sum
		}
		note := res.Note
		if degraded {
			note = strings.TrimSpace("cost: unknown fallback " + note)
		}
		return trialResult{
			TrialIndex:   idx,
			Passed:       res.Passed,
			Canceled:     res.Canceled || errors.Is(ctx.Err(), context.Canceled),
			InfraError:   res.InfraError,
			Steps:        totalSteps,
			LatencyMS:    time.Since(start).Milliseconds(),
			TokensIn:     totalIn,
			TokensOut:    totalOut,
			CostUSD:      finalCost,
			KnownCostUSD: totalKnownCost,
			CostStatus:   finalStatus,
			Reason:       redactSecrets(res.Reason, cfg.Secrets),
			Note:         redactSecrets(note, cfg.Secrets),
			Runs:         allRuns,
			Metrics:      res.Metrics,
		}, degraded, budgetHalted
	}
	return trialResult{TrialIndex: idx, CostStatus: "unknown", InfraError: true, Reason: "unexpected trial exit", Runs: allRuns}, degraded, budgetHalted
}

func runIsolatedTrial(trialCtx context.Context, opts runnerOptions, cfg *resolvedConfig, c evalCase, maxSteps int, serverMaxBudgetUSD, knownBudgetCapUSD float64, extraEnv []string) caseRunResult {
	tmpRoot, err := os.MkdirTemp("", "eri-eval-agent-*")
	if err != nil {
		return caseRunResult{Reason: err.Error(), CostStatus: "unknown", InfraError: true}
	}
	defer func() { _ = os.RemoveAll(tmpRoot) }()
	homeDir, userHomeDir, workDir := filepath.Join(tmpRoot, "home"), filepath.Join(tmpRoot, "userhome"), filepath.Join(tmpRoot, "work")
	if err := errors.Join(cfg.materializeHome(homeDir), os.MkdirAll(userHomeDir, 0o700), os.MkdirAll(workDir, 0o700)); err != nil {
		return caseRunResult{Reason: err.Error(), CostStatus: "unknown", InfraError: true}
	}
	res := c.Run(trialCtx, caseEnv{
		RepoRoot: opts.RepoRoot, BinPath: opts.BinPath, HomeDir: homeDir, UserHomeDir: userHomeDir, WorkDir: workDir,
		ModelRef: cfg.ModelRef, Thinking: cfg.Track.ThinkingLevel, MaxSteps: maxSteps,
		ServerMaxBudgetUSD: serverMaxBudgetUSD, KnownBudgetCapUSD: knownBudgetCapUSD,
		ExtraEnv: extraEnv, Secrets: cfg.Secrets,
	})
	if err := verifyHomeSecretsAndPerms(homeDir, res.ServerLogs, cfg.Secrets, res.ServerStarted); err != nil {
		res.Passed = false
		res.HardInvariantFailed = true
		res.Reason = err.Error()
	}
	return res
}

func aggregateCost(sum float64, count int, unk, est bool) (string, *float64) {
	if count == 0 || unk {
		return "unknown", nil
	}
	avg := sum / float64(count)
	if est {
		return "estimated", &avg
	}
	return "exact", &avg
}

func canUpdateBaseline(rep evalReport) (bool, string) {
	s := rep.Summary
	switch {
	case s.PlannedTrials == 0 || s.ExecutedTrials == 0:
		return false, "no trials executed"
	case s.CanceledTrials > 0:
		return false, fmt.Sprintf("%d trial(s) canceled", s.CanceledTrials)
	case s.BudgetHalted || s.SkippedBudgetTrials > 0:
		return false, fmt.Sprintf("budget halted (%d trial(s) skipped)", s.SkippedBudgetTrials)
	case s.InfraErrorTrials > 0:
		return false, fmt.Sprintf("%d trial(s) hit infrastructure error", s.InfraErrorTrials)
	case s.ExecutedTrials < s.PlannedTrials:
		return false, fmt.Sprintf("incomplete run (%d/%d trials executed)", s.ExecutedTrials, s.PlannedTrials)
	default:
		return true, ""
	}
}

func loadBaselines(path string) (baselinesFile, error) {
	bf := baselinesFile{SchemaVersion: baselineSchemaVersion, Entries: []baselineEntry{}}
	//nolint:gosec // Reading repository evals/baselines.json path.
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return bf, nil
	}
	if err != nil {
		return bf, err
	}
	if err := json.Unmarshal(raw, &bf); err != nil {
		return bf, fmt.Errorf("parse %s: %w", path, err)
	}
	if bf.SchemaVersion == 0 {
		bf.SchemaVersion = baselineSchemaVersion
	}
	return bf, nil
}

func saveBaselinesAtomic(path string, bf baselinesFile) error {
	bf.SchemaVersion = max(bf.SchemaVersion, baselineSchemaVersion)
	if bf.Entries == nil {
		bf.Entries = []baselineEntry{}
	}
	raw, err := json.MarshalIndent(bf, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "baselines-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	_, wErr := tmp.Write(append(raw, '\n'))
	if err := errors.Join(wErr, tmp.Chmod(0o600), tmp.Close()); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

func sameCaseSet(a, b map[string]float64) bool {
	if len(a) == 0 || len(a) != len(b) {
		return false
	}
	for k := range a {
		if _, ok := b[k]; !ok {
			return false
		}
	}
	return true
}

func compareWithBaseline(bf baselinesFile, cur baselineEntry) baselineDiff {
	curTrack := normalizeTrack(cur.ModelID, cur.WireAPI, cur.ThinkingLevel)
	// Prefer latest same-track entry with identical case set so subset runs never shadow full-suite baselines.
	matchIdx := -1
	fallbackIdx := -1
	for i := len(bf.Entries) - 1; i >= 0; i-- {
		prev := bf.Entries[i]
		if normalizeTrack(prev.ModelID, prev.WireAPI, prev.ThinkingLevel) != curTrack {
			continue
		}
		if sameCaseSet(cur.CasePass, prev.CasePass) {
			matchIdx = i
			break
		}
		if fallbackIdx < 0 {
			fallbackIdx = i
		}
	}
	idx := matchIdx
	if idx < 0 {
		idx = fallbackIdx
	}
	if idx < 0 {
		return baselineDiff{}
	}
	prev := bf.Entries[idx]
	sameCases := matchIdx >= 0
	diff := baselineDiff{
		Found:             true,
		OverallComparable: sameCases,
		BaseCommit:        prev.Commit,
		CasePassDelta:     map[string]float64{},
	}
	if sameCases {
		diff.PassRateDelta = cur.PassRate - prev.PassRate
		diff.AvgStepsDelta = cur.AvgSteps - prev.AvgSteps
		if cur.AvgCostUSD != nil && prev.AvgCostUSD != nil {
			d := *cur.AvgCostUSD - *prev.AvgCostUSD
			diff.AvgCostUSDDelta = &d
		}
	}
	for id, pr := range cur.CasePass {
		if prevPR, ok := prev.CasePass[id]; ok {
			diff.CasePassDelta[id] = pr - prevPR
		}
	}
	return diff
}

func buildBaselineEntry(rep evalReport, sliceLabel string) baselineEntry {
	cp := make(map[string]float64, len(rep.Cases))
	for _, c := range rep.Cases {
		if c.ExecutedTrials > 0 {
			cp[c.ID] = c.PassRate
		}
	}
	return baselineEntry{
		Commit: rep.Commit, Slice: sliceLabel, RecordedAt: rep.Timestamp.UTC().Format(time.RFC3339),
		ModelID: rep.Track.ModelID, WireAPI: rep.Track.WireAPI, ThinkingLevel: rep.Track.ThinkingLevel,
		PassRate: rep.Summary.PassRate, PassAtKRate: rep.Summary.PassAtKRate,
		AvgSteps: rep.Summary.AvgSteps, AvgLatencyMS: rep.Summary.AvgLatencyMS,
		AvgCostUSD: rep.Summary.AvgCostUSD, CostStatus: rep.Summary.CostStatus, CasePass: cp,
	}
}

func formatCost(usd *float64, status string) string {
	if status == "unknown" || usd == nil {
		return "cost: unknown"
	}
	return fmt.Sprintf("$%.4f", *usd)
}

func formatCostDelta(d *float64) string {
	if d == nil {
		return "n/a (cost: unknown)"
	}
	if *d < 0 {
		return fmt.Sprintf("-$%.4f", -*d)
	}
	return fmt.Sprintf("+$%.4f", *d)
}

func formatCasePassAtK(c caseAggregate) string {
	if c.ExecutedTrials == 0 {
		return "n/a"
	}
	if c.AnyPassed {
		return "PASS"
	}
	return "FAIL"
}

func formatCaseRateCell(c caseAggregate) string {
	cell := fmt.Sprintf("%d/%d", c.PassedTrials, c.ExecutedTrials)
	if c.SkippedBudgetTrials > 0 || c.CanceledTrials > 0 {
		cell += fmt.Sprintf("(%d)", c.PlannedTrials)
	}
	return cell
}

func renderTerminalSummary(w io.Writer, rep evalReport, jsonPath, mdPath string) {
	_, _ = fmt.Fprintf(w, "\n=== Eri Agent Eval (%s | %s | thinking=%s | commit=%s | k=%d) ===\n", rep.Track.ModelID, rep.Track.WireAPI, rep.Track.ThinkingLevel, rep.Commit, rep.K)
	guard := fmt.Sprintf("%s / $%.2f", formatCost(rep.Summary.TotalCostUSD, rep.Summary.CostStatus), rep.Summary.BudgetUSD)
	if rep.Summary.CostStatus == "unknown" {
		guard = fmt.Sprintf("cost: unknown (known=$%.4f, fallback)", rep.Summary.KnownCostUSD)
	}
	_, _ = fmt.Fprintf(w, "Guardrail: %s (max-steps=%d, timeout=%s, halted=%v)\n%-30s %-14s %-10s %-7s %-6s %-9s %-14s %s\n",
		guard, rep.MaxSteps, rep.Timeout, rep.Summary.BudgetHalted, "CASE", "CATEGORY", "PASS_RATE", "PASS@K", "STEPS", "LATENCY", "COST", "NOTES")
	for _, c := range rep.Cases {
		note := c.Note
		if d, ok := rep.Diff.CasePassDelta[c.ID]; ok {
			note = strings.TrimSpace(fmt.Sprintf("Δpass=%+.0f%% %s", d*100, note))
		}
		_, _ = fmt.Fprintf(w, "%-30s %-14s %-10s %-7s %-6.1f %-9s %-14s %s\n",
			c.ID, c.Category, formatCaseRateCell(c), formatCasePassAtK(c), c.AvgSteps, fmt.Sprintf("%dms", c.AvgLatencyMS), formatCost(c.AvgCostUSD, c.CostStatus), note)
	}
	_, _ = fmt.Fprintf(w, "Overall: %d/%d executed passed (%.1f%%, pass@k=%.1f%%, skipped=%d, canceled=%d), avg_steps=%.1f, avg_latency=%dms, %s\n",
		rep.Summary.PassedTrials, rep.Summary.ExecutedTrials, rep.Summary.PassRate*100, rep.Summary.PassAtKRate*100,
		rep.Summary.SkippedBudgetTrials, rep.Summary.CanceledTrials, rep.Summary.AvgSteps, rep.Summary.AvgLatencyMS,
		formatCost(rep.Summary.TotalCostUSD, rep.Summary.CostStatus))
	switch {
	case !rep.Diff.Found:
		_, _ = fmt.Fprintf(w, "Baseline Diff: none for track (%s, %s, %s)\n", rep.Track.ModelID, rep.Track.WireAPI, rep.Track.ThinkingLevel)
	case !rep.Diff.OverallComparable:
		_, _ = fmt.Fprintf(w, "Baseline Diff (vs %s): overall n/a (case set changed; %d shared case(s) diffed)\n", rep.Diff.BaseCommit, len(rep.Diff.CasePassDelta))
	default:
		_, _ = fmt.Fprintf(w, "Baseline Diff (vs %s): pass=%+.1f%%, steps=%+.1f, avg_cost=%s\n", rep.Diff.BaseCommit, rep.Diff.PassRateDelta*100, rep.Diff.AvgStepsDelta, formatCostDelta(rep.Diff.AvgCostUSDDelta))
	}
	if jsonPath != "" || mdPath != "" {
		_, _ = fmt.Fprintf(w, "Reports: %s | %s\n", jsonPath, mdPath)
	}
}

func writeReports(reportDir string, rep evalReport, secrets []string) (string, string, error) {
	if err := os.MkdirAll(reportDir, 0o750); err != nil {
		return "", "", err
	}
	runToken := rep.Timestamp.UTC().Format("20060102-150405.000") + "-" + strings.ToLower(randHex(2))
	base := filepath.Join(reportDir, runToken+"-"+sanitizeFileToken(rep.Track.ModelID))
	rawJSON, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return "", "", err
	}
	var md strings.Builder
	fmt.Fprintf(&md, "# Eri Agent Eval Report\n\n- **Commit**: `%s` | **Track**: `%s` / `%s` / `thinking=%s`\n- **Trials**: executed `%d/%d`, passed `%d` (`%.1f%%`), pass@k `%.1f%%`, skipped `%d`, canceled `%d`\n- **Cost**: %s (known `$%.4f`, budget `$%.2f`, halted=%v)\n",
		rep.Commit, rep.Track.ModelID, rep.Track.WireAPI, rep.Track.ThinkingLevel,
		rep.Summary.ExecutedTrials, rep.Summary.PlannedTrials, rep.Summary.PassedTrials, rep.Summary.PassRate*100, rep.Summary.PassAtKRate*100,
		rep.Summary.SkippedBudgetTrials, rep.Summary.CanceledTrials,
		formatCost(rep.Summary.TotalCostUSD, rep.Summary.CostStatus), rep.Summary.KnownCostUSD, rep.Summary.BudgetUSD, rep.Summary.BudgetHalted)
	if rep.Diff.Found {
		if rep.Diff.OverallComparable {
			fmt.Fprintf(&md, "- **Baseline Diff** (vs `%s`): pass `%+.1f%%`, steps `%+.1f`, avg_cost `%s`\n", rep.Diff.BaseCommit, rep.Diff.PassRateDelta*100, rep.Diff.AvgStepsDelta, formatCostDelta(rep.Diff.AvgCostUSDDelta))
		} else {
			fmt.Fprintf(&md, "- **Baseline Diff** (vs `%s`): overall `n/a` (case set changed; %d shared case(s))\n", rep.Diff.BaseCommit, len(rep.Diff.CasePassDelta))
		}
	}
	fmt.Fprintf(&md, "\n| Case | Category | Pass Rate | Pass@K | Steps | Latency | Cost | Notes |\n| --- | --- | --- | :---: | ---: | ---: | --- | --- |\n")
	for _, c := range rep.Cases {
		fmt.Fprintf(&md, "| `%s` | `%s` | %s | %s | %.1f | %dms | %s | %s |\n",
			c.ID, c.Category, formatCaseRateCell(c), formatCasePassAtK(c), c.AvgSteps, c.AvgLatencyMS, formatCost(c.AvgCostUSD, c.CostStatus), strings.ReplaceAll(c.Note, "|", "/"))
	}
	jsonPath, mdPath := base+".json", base+".md"
	//nolint:gosec // Report filename uses sanitized model token inside .runtime/eval-reports.
	if err := errors.Join(
		os.WriteFile(jsonPath, []byte(redactSecrets(string(rawJSON)+"\n", secrets)), 0o600),
		os.WriteFile(mdPath, []byte(redactSecrets(md.String(), secrets)), 0o600),
	); err != nil {
		return "", "", err
	}
	return jsonPath, mdPath, nil
}

func sanitizeFileToken(s string) string {
	out := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			return r
		}
		return '_'
	}, s)
	if out == "" {
		return "model"
	}
	return out
}

func resolveGitShortCommit(repoRoot string) string {
	cmd := exec.Command("git", "rev-parse", "--short", "HEAD")
	cmd.Dir = repoRoot
	if out, err := cmd.Output(); err == nil {
		return strings.TrimSpace(string(out))
	}
	return "unknown"
}
