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
	Steps         int            `json:"steps"`
	LatencyMS     int64          `json:"latency_ms"`
	TokensIn      int64          `json:"tokens_in"`
	TokensOut     int64          `json:"tokens_out"`
	CostUSD       *float64       `json:"cost_usd"`
	KnownCostUSD  float64        `json:"known_cost_usd,omitempty"`
	CostStatus    string         `json:"cost_status"`
	Reason        string         `json:"reason"`
	Note          string         `json:"note,omitempty"`
	Metrics       map[string]any `json:"metrics,omitempty"`
}

type caseAggregate struct {
	ID           string        `json:"id"`
	Category     string        `json:"category"`
	PassedTrials int           `json:"passed_trials"`
	PassRate     float64       `json:"pass_rate"`
	AvgSteps     float64       `json:"avg_steps"`
	AvgLatencyMS int64         `json:"avg_latency_ms"`
	AvgCostUSD   *float64      `json:"avg_cost_usd"`
	CostStatus   string        `json:"cost_status"`
	Note         string        `json:"note,omitempty"`
	Trials       []trialResult `json:"trials"`
}

type evalSummary struct {
	TotalTrials  int      `json:"total_trials"`
	PassedTrials int      `json:"passed_trials"`
	PassRate     float64  `json:"pass_rate"`
	AvgSteps     float64  `json:"avg_steps"`
	AvgLatencyMS int64    `json:"avg_latency_ms"`
	TotalCostUSD *float64 `json:"total_cost_usd"`
	AvgCostUSD   *float64 `json:"avg_cost_usd"`
	CostStatus   string   `json:"cost_status"`
	BudgetUSD    float64  `json:"budget_usd"`
	BudgetHalted bool     `json:"budget_halted"`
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
	AvgSteps      float64            `json:"avg_steps"`
	AvgLatencyMS  int64              `json:"avg_latency_ms"`
	AvgCostUSD    *float64           `json:"avg_cost_usd"`
	CostStatus    string             `json:"cost_status"`
	CasePass      map[string]float64 `json:"case_pass,omitempty"`
}

type baselineDiff struct {
	Found           bool               `json:"found"`
	BaseCommit      string             `json:"base_commit,omitempty"`
	PassRateDelta   float64            `json:"pass_rate_delta"`
	AvgStepsDelta   float64            `json:"avg_steps_delta"`
	AvgCostUSDDelta *float64           `json:"avg_cost_usd_delta"`
	CasePassDelta   map[string]float64 `json:"case_pass_delta,omitempty"`
}

func runEvalSuite(ctx context.Context, opts runnerOptions, cfg *resolvedConfig, cases []evalCase) evalReport {
	now, budgetActive, anyUnk := time.Now().UTC(), cfg.HasPricing && opts.BudgetUSD > 0, !cfg.HasPricing
	var batchSpend float64
	var budgetHalted, anyEst bool
	var totalT, passedT, execT, totalSteps int
	var totalLat int64
	aggs := make([]caseAggregate, 0, len(cases))
	extraEnv := append([]string(nil), cfg.PassEnv...)
	if gocache := strings.TrimSpace(os.Getenv("GOCACHE")); gocache != "" {
		extraEnv = append(extraEnv, "GOCACHE="+gocache)
	}
	for _, c := range cases {
		agg := caseAggregate{ID: c.ID, Category: c.Category, Trials: make([]trialResult, 0, opts.K)}
		var stepSum, execN int
		var latSum int64
		var costSum float64
		var costUnk, costEst bool
		for trial := 1; trial <= opts.K; trial++ {
			totalT++
			if opts.BudgetUSD > 0 && batchSpend >= opts.BudgetUSD {
				budgetHalted = true
				agg.Trials = append(agg.Trials, trialResult{TrialIndex: trial, SkippedBudget: true, CostStatus: "unknown", Reason: fmt.Sprintf("budget cap reached ($%.4f >= $%.2f); skipped", batchSpend, opts.BudgetUSD)})
				continue
			}
			tr, degraded := executeTrial(ctx, opts, cfg, c, trial, budgetActive, opts.BudgetUSD-batchSpend, extraEnv)
			if degraded {
				budgetActive, anyUnk = false, true
			}
			agg.Trials = append(agg.Trials, tr)
			execN, execT = execN+1, execT+1
			if tr.Passed {
				agg.PassedTrials, passedT = agg.PassedTrials+1, passedT+1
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
			if agg.Note == "" && tr.Note != "" {
				agg.Note = tr.Note
			} else if agg.Note == "" && !tr.Passed {
				agg.Note = trimLine(tr.Reason, 60)
			}
		}
		if len(agg.Trials) > 0 {
			agg.PassRate = float64(agg.PassedTrials) / float64(len(agg.Trials))
		}
		if execN > 0 {
			agg.AvgSteps, agg.AvgLatencyMS = float64(stepSum)/float64(execN), latSum/int64(execN)
		}
		agg.CostStatus, agg.AvgCostUSD = aggregateCost(costSum, execN, costUnk, costEst)
		aggs = append(aggs, agg)
	}
	sum := evalSummary{TotalTrials: totalT, PassedTrials: passedT, BudgetUSD: opts.BudgetUSD, BudgetHalted: budgetHalted}
	if totalT > 0 {
		sum.PassRate = float64(passedT) / float64(totalT)
	}
	if execT > 0 {
		sum.AvgSteps, sum.AvgLatencyMS = float64(totalSteps)/float64(execT), totalLat/int64(execT)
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

func executeTrial(ctx context.Context, opts runnerOptions, cfg *resolvedConfig, c evalCase, idx int, budgetActive bool, rem float64, extraEnv []string) (trialResult, bool) {
	degraded := false
	for attempt := 0; attempt < 2; attempt++ {
		passBudget := 0.0
		if budgetActive && rem > 0 {
			passBudget = rem
		}
		start := time.Now()
		res := runIsolatedTrial(ctx, opts, cfg, c, passBudget, extraEnv)
		// Retry once without --max-budget if runtime hits fail-closed unknown cost (#205 §4.2).
		if attempt == 0 && budgetActive && res.UnknownCostHalt {
			budgetActive, degraded = false, true
			continue
		}
		note := res.Note
		if degraded {
			note = strings.TrimSpace("cost: unknown fallback " + note)
		}
		return trialResult{
			TrialIndex: idx, Passed: res.Passed, Steps: res.Steps, LatencyMS: time.Since(start).Milliseconds(),
			TokensIn: res.TokensIn, TokensOut: res.TokensOut, CostUSD: res.CostUSD,
			KnownCostUSD: res.KnownCostUSD, CostStatus: res.CostStatus,
			Reason: redactSecrets(res.Reason, cfg.Secrets), Note: redactSecrets(note, cfg.Secrets), Metrics: res.Metrics,
		}, degraded
	}
	return trialResult{TrialIndex: idx, CostStatus: "unknown", Reason: "unexpected trial exit"}, degraded
}

func runIsolatedTrial(ctx context.Context, opts runnerOptions, cfg *resolvedConfig, c evalCase, maxBudgetUSD float64, extraEnv []string) caseRunResult {
	tmpRoot, err := os.MkdirTemp("", "eri-eval-agent-*")
	if err != nil {
		return caseRunResult{Reason: err.Error(), CostStatus: "unknown"}
	}
	defer func() { _ = os.RemoveAll(tmpRoot) }()
	homeDir, userHomeDir, workDir := filepath.Join(tmpRoot, "home"), filepath.Join(tmpRoot, "userhome"), filepath.Join(tmpRoot, "work")
	if err := errors.Join(cfg.materializeHome(homeDir), os.MkdirAll(userHomeDir, 0o700), os.MkdirAll(workDir, 0o700)); err != nil {
		return caseRunResult{Reason: err.Error(), CostStatus: "unknown"}
	}
	trialCtx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()
	res := c.Run(trialCtx, caseEnv{
		RepoRoot: opts.RepoRoot, BinPath: opts.BinPath, HomeDir: homeDir, UserHomeDir: userHomeDir, WorkDir: workDir,
		ModelRef: cfg.ModelRef, Thinking: cfg.Track.ThinkingLevel, MaxSteps: opts.MaxSteps, MaxBudgetUSD: maxBudgetUSD,
		ExtraEnv: extraEnv, Secrets: cfg.Secrets,
	})
	if err := verifyHomeSecretsAndPerms(homeDir, res.ServerLogs, cfg.Secrets); err != nil {
		res.Passed, res.Reason = false, err.Error()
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

func compareWithBaseline(bf baselinesFile, cur baselineEntry) baselineDiff {
	curTrack := normalizeTrack(cur.ModelID, cur.WireAPI, cur.ThinkingLevel)
	for i := len(bf.Entries) - 1; i >= 0; i-- {
		prev := bf.Entries[i]
		if normalizeTrack(prev.ModelID, prev.WireAPI, prev.ThinkingLevel) != curTrack {
			continue
		}
		diff := baselineDiff{Found: true, BaseCommit: prev.Commit, PassRateDelta: cur.PassRate - prev.PassRate, AvgStepsDelta: cur.AvgSteps - prev.AvgSteps, CasePassDelta: map[string]float64{}}
		if cur.AvgCostUSD != nil && prev.AvgCostUSD != nil {
			d := *cur.AvgCostUSD - *prev.AvgCostUSD
			diff.AvgCostUSDDelta = &d
		}
		for id, pr := range cur.CasePass {
			if prevPR, ok := prev.CasePass[id]; ok {
				diff.CasePassDelta[id] = pr - prevPR
			}
		}
		return diff
	}
	return baselineDiff{}
}

func buildBaselineEntry(rep evalReport, sliceLabel string) baselineEntry {
	cp := make(map[string]float64, len(rep.Cases))
	for _, c := range rep.Cases {
		cp[c.ID] = c.PassRate
	}
	return baselineEntry{
		Commit: rep.Commit, Slice: sliceLabel, RecordedAt: rep.Timestamp.UTC().Format(time.RFC3339),
		ModelID: rep.Track.ModelID, WireAPI: rep.Track.WireAPI, ThinkingLevel: rep.Track.ThinkingLevel,
		PassRate: rep.Summary.PassRate, AvgSteps: rep.Summary.AvgSteps, AvgLatencyMS: rep.Summary.AvgLatencyMS,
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

func renderTerminalSummary(w io.Writer, rep evalReport, jsonPath, mdPath string) {
	_, _ = fmt.Fprintf(w, "\n=== Eri Agent Eval (%s | %s | thinking=%s | commit=%s | k=%d) ===\n", rep.Track.ModelID, rep.Track.WireAPI, rep.Track.ThinkingLevel, rep.Commit, rep.K)
	guard := fmt.Sprintf("%s / $%.2f", formatCost(rep.Summary.TotalCostUSD, rep.Summary.CostStatus), rep.Summary.BudgetUSD)
	if rep.Summary.CostStatus == "unknown" {
		guard = "cost: unknown (fallback)"
	}
	_, _ = fmt.Fprintf(w, "Guardrail: %s (max-steps=%d, timeout=%s, halted=%v)\n%-30s %-14s %-8s %-6s %-9s %-14s %s\n", guard, rep.MaxSteps, rep.Timeout, rep.Summary.BudgetHalted, "CASE", "CATEGORY", "PASS@K", "STEPS", "LATENCY", "COST", "NOTES")
	for _, c := range rep.Cases {
		note := c.Note
		if d, ok := rep.Diff.CasePassDelta[c.ID]; ok {
			note = strings.TrimSpace(fmt.Sprintf("Δpass=%+.0f%% %s", d*100, note))
		}
		_, _ = fmt.Fprintf(w, "%-30s %-14s %-8s %-6.1f %-9s %-14s %s\n", c.ID, c.Category, fmt.Sprintf("%d/%d", c.PassedTrials, len(c.Trials)), c.AvgSteps, fmt.Sprintf("%dms", c.AvgLatencyMS), formatCost(c.AvgCostUSD, c.CostStatus), note)
	}
	_, _ = fmt.Fprintf(w, "Overall: %d/%d trials passed (%.1f%%), avg_steps=%.1f, avg_latency=%dms, %s\n", rep.Summary.PassedTrials, rep.Summary.TotalTrials, rep.Summary.PassRate*100, rep.Summary.AvgSteps, rep.Summary.AvgLatencyMS, formatCost(rep.Summary.TotalCostUSD, rep.Summary.CostStatus))
	if rep.Diff.Found {
		_, _ = fmt.Fprintf(w, "Baseline Diff (vs %s): pass=%+.1f%%, steps=%+.1f, avg_cost=%s\n", rep.Diff.BaseCommit, rep.Diff.PassRateDelta*100, rep.Diff.AvgStepsDelta, formatCostDelta(rep.Diff.AvgCostUSDDelta))
	} else {
		_, _ = fmt.Fprintf(w, "Baseline Diff: none for track (%s, %s, %s)\n", rep.Track.ModelID, rep.Track.WireAPI, rep.Track.ThinkingLevel)
	}
	if jsonPath != "" || mdPath != "" {
		_, _ = fmt.Fprintf(w, "Reports: %s | %s\n", jsonPath, mdPath)
	}
}

func writeReports(reportDir string, rep evalReport, secrets []string) (string, string, error) {
	if err := os.MkdirAll(reportDir, 0o750); err != nil {
		return "", "", err
	}
	base := filepath.Join(reportDir, rep.Timestamp.UTC().Format("20060102-150405")+"-"+sanitizeFileToken(rep.Track.ModelID))
	rawJSON, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return "", "", err
	}
	var md strings.Builder
	fmt.Fprintf(&md, "# Eri Agent Eval Report\n\n- **Commit**: `%s` | **Track**: `%s` / `%s` / `thinking=%s`\n- **Cost**: %s (budget `$%.2f`, halted=%v)\n",
		rep.Commit, rep.Track.ModelID, rep.Track.WireAPI, rep.Track.ThinkingLevel, formatCost(rep.Summary.TotalCostUSD, rep.Summary.CostStatus), rep.Summary.BudgetUSD, rep.Summary.BudgetHalted)
	if rep.Diff.Found {
		fmt.Fprintf(&md, "- **Baseline Diff** (vs `%s`): pass `%+.1f%%`, steps `%+.1f`, avg_cost `%s`\n", rep.Diff.BaseCommit, rep.Diff.PassRateDelta*100, rep.Diff.AvgStepsDelta, formatCostDelta(rep.Diff.AvgCostUSDDelta))
	}
	fmt.Fprintf(&md, "\n| Case | Category | Pass@K | Steps | Latency | Cost | Notes |\n| --- | --- | --- | ---: | ---: | --- | --- |\n")
	for _, c := range rep.Cases {
		fmt.Fprintf(&md, "| `%s` | `%s` | %d/%d | %.1f | %dms | %s | %s |\n", c.ID, c.Category, c.PassedTrials, len(c.Trials), c.AvgSteps, c.AvgLatencyMS, formatCost(c.AvgCostUSD, c.CostStatus), strings.ReplaceAll(c.Note, "|", "/"))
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
