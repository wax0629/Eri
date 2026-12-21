//go:build eval_agent

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/wax0629/eri/evals/harness"
)

func TestMain(m *testing.M) {
	code := m.Run()
	harness.CleanupBuiltBinary()
	os.Exit(code)
}

func TestEvalConfigAndSecrets(t *testing.T) {
	t.Run("dotenv_and_env_precedence", func(t *testing.T) {
		root := t.TempDir()
		dotEnv := "# comment\nexport ERI_EVAL_MODEL=gpt-4.1-mini\nERI_EVAL_WIRE_API=\"openai-responses\"\nERI_EVAL_API_KEY='sk-dotenv-secret-1234'\nERI_EVAL_THINKING=medium\n"
		if err := os.WriteFile(filepath.Join(root, ".env.eval"), []byte(dotEnv), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := resolveEvalConfig(root, "", "", func(k string) (string, bool) {
			if k == envAPIKey {
				return "sk-env-override-9999", true
			}
			return "", false
		})
		if err != nil || cfg.Source != "env" || cfg.HasPricing || cfg.Track != (trackKey{"gpt-4.1-mini", "openai-responses", "medium"}) {
			t.Fatalf("unexpected env cfg: err=%v cfg=%+v", err, cfg)
		}
		home := filepath.Join(t.TempDir(), "home")
		if err := cfg.materializeHome(home); err != nil {
			t.Fatal(err)
		}
		if info, err := os.Stat(filepath.Join(home, "auth.json")); err != nil || (runtime.GOOS != "windows" && info.Mode().Perm() != 0o600) {
			t.Fatalf("auth.json stat/perm invalid: err=%v mode=%v", err, info)
		}
	})

	t.Run("dev_home_readonly_copy_pricing_and_redaction", func(t *testing.T) {
		root := t.TempDir()
		devDir := filepath.Join(root, ".runtime", "dev")
		if err := os.MkdirAll(devDir, 0o700); err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(filepath.Join(devDir, "models.json"), []byte(`{"version":1,"favorites":["myrelay/claude-sonnet-4"],"providers":{"myrelay":{"wire_api":"anthropic-messages","models":[{"id":"claude-sonnet-4","default_thinking":"high","pricing":{"source":"configured","input_uncached_per_1m":3,"output_per_1m":15}}]}}}`), 0o600)
		_ = os.WriteFile(filepath.Join(devDir, "auth.json"), []byte(`{"version":1,"providers":{"myrelay":{"type":"api_key","key":"${TEST_RELAY_KEY}"}}}`), 0o600)
		const secretVal = "sk-ant-dev-secret-abcdef123456"
		cfg, err := resolveEvalConfig(root, "", "", func(k string) (string, bool) { return secretVal, k == "TEST_RELAY_KEY" })
		if err != nil || cfg.Source != "dev-home" || !cfg.HasPricing || cfg.Track != (trackKey{"claude-sonnet-4", "anthropic-messages", "high"}) {
			t.Fatalf("unexpected dev-home cfg: err=%v cfg=%+v", err, cfg)
		}
		rep := evalReport{
			Timestamp: time.Now().UTC(), Commit: "abc1234", Source: cfg.Source, Track: cfg.Track, K: 1,
			Cases: []caseAggregate{{ID: "G1", Category: "regression", Trials: []trialResult{{TrialIndex: 1, Reason: "leak " + secretVal, CostStatus: "unknown"}}}},
		}
		jp, mp, err := writeReports(t.TempDir(), rep, cfg.Secrets)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range []string{jp, mp} {
			if raw, err := os.ReadFile(p); err != nil || strings.Contains(string(raw), secretVal) {
				t.Fatalf("report %s read error or secret leak: %v", p, err)
			}
		}
	})
}

func TestBaselinesTrackIsolationAndAtomicSave(t *testing.T) {
	pCost := func(v float64) *float64 { return &v }
	path := filepath.Join(t.TempDir(), "baselines.json")
	initial := baselinesFile{
		SchemaVersion: 1,
		Entries: []baselineEntry{
			{Commit: "1111111", RecordedAt: "2026-12-20T00:00:00Z", ModelID: "gpt-4.1-mini", WireAPI: "openai-completions", ThinkingLevel: "off", PassRate: 0.60, AvgSteps: 5.0, AvgCostUSD: pCost(0.02), CostStatus: "exact", CasePass: map[string]float64{"G1_FixGoUnitBug": 1.0}},
			{Commit: "2222222", RecordedAt: "2026-12-21T00:00:00Z", ModelID: "gpt-4.1-mini", WireAPI: "openai-completions", ThinkingLevel: "high", PassRate: 1.0, AvgSteps: 3.0, AvgCostUSD: pCost(0.05), CostStatus: "exact"},
		},
	}
	if err := saveBaselinesAtomic(path, initial); err != nil {
		t.Fatal(err)
	}
	loaded, err := loadBaselines(path)
	if err != nil || len(loaded.Entries) != 2 || loaded.SchemaVersion != 1 {
		t.Fatalf("loadBaselines: err=%v got=%+v", err, loaded)
	}
	cur := baselineEntry{Commit: "3333333", ModelID: "gpt-4.1-mini", WireAPI: "OPENAI-COMPLETIONS", ThinkingLevel: "", PassRate: 0.80, AvgSteps: 4.0, AvgCostUSD: pCost(0.015), CostStatus: "exact", CasePass: map[string]float64{"G1_FixGoUnitBug": 1.0}}
	if d := compareWithBaseline(loaded, cur); !d.Found || d.BaseCommit != "1111111" || d.PassRateDelta < 0.19 || d.AvgStepsDelta != -1.0 || d.AvgCostUSDDelta == nil {
		t.Fatalf("unexpected same-track diff: %+v", d)
	}
	for _, ot := range []baselineEntry{
		{ModelID: "claude-sonnet-4", WireAPI: "openai-completions", ThinkingLevel: "off"},
		{ModelID: "gpt-4.1-mini", WireAPI: "openai-responses", ThinkingLevel: "off"},
		{ModelID: "gpt-4.1-mini", WireAPI: "openai-completions", ThinkingLevel: "medium"},
	} {
		if d := compareWithBaseline(loaded, ot); d.Found {
			t.Errorf("different track %+v must not match baseline, got %+v", ot, d)
		}
	}
	cur.AvgCostUSD, cur.CostStatus = nil, "unknown"
	if d := compareWithBaseline(loaded, cur); !d.Found || d.AvgCostUSDDelta != nil {
		t.Fatalf("unknown cost must keep AvgCostUSDDelta=nil, got %+v", d)
	}
}

func TestRunnerBudgetCircuitBreakerAndDegradation(t *testing.T) {
	baseCfg := func(hasPricing bool) *resolvedConfig {
		return &resolvedConfig{Source: "test", ModelRef: "mock/m", Track: normalizeTrack("m", "openai-completions", "off"), HasPricing: hasPricing, ModelsJSON: []byte(`{"version":1,"providers":{}}`), AuthJSON: []byte(`{"version":1,"providers":{}}`)}
	}
	opts := runnerOptions{K: 1, BudgetUSD: 0.10, MaxSteps: 10, Timeout: 30 * time.Second, RepoRoot: t.TempDir()}

	t.Run("budget_cap_skips_remaining_cases", func(t *testing.T) {
		ran := 0
		cases := []evalCase{
			{ID: "C1", Category: "regression", Run: func(_ context.Context, env caseEnv) caseRunResult {
				ran++
				c := 0.12
				return caseRunResult{Passed: env.MaxBudgetUSD > 0, Steps: 2, CostUSD: &c, CostStatus: "exact", Reason: "ok"}
			}},
			{ID: "C2", Category: "regression", Run: func(_ context.Context, _ caseEnv) caseRunResult { ran++; return caseRunResult{Passed: true} }},
		}
		rep := runEvalSuite(context.Background(), opts, baseCfg(true), cases)
		if ran != 1 || !rep.Summary.BudgetHalted || !rep.Cases[1].Trials[0].SkippedBudget {
			t.Fatalf("expected budget circuit break: ran=%d summary=%+v", ran, rep.Summary)
		}
	})

	t.Run("unknown_pricing_uses_steps_timeout_only", func(t *testing.T) {
		var sawBudget float64
		rep := runEvalSuite(context.Background(), opts, baseCfg(false), []evalCase{{ID: "C_UNK", Category: "regression", Run: func(_ context.Context, env caseEnv) caseRunResult {
			sawBudget = env.MaxBudgetUSD
			return caseRunResult{Passed: true, Steps: 3, CostStatus: "unknown", Reason: "ok"}
		}}})
		var term bytes.Buffer
		renderTerminalSummary(&term, rep, "", "")
		if sawBudget != 0 || rep.Summary.CostStatus != "unknown" || rep.Summary.TotalCostUSD != nil || !strings.Contains(term.String(), "cost: unknown") {
			t.Fatalf("unexpected unknown-cost fallback: budget=%v summary=%+v out=%s", sawBudget, rep.Summary, term.String())
		}
	})

	t.Run("runtime_unknown_cost_halt_auto_retries_without_budget", func(t *testing.T) {
		var budgets []float64
		rep := runEvalSuite(context.Background(), opts, baseCfg(true), []evalCase{{ID: "C_FB", Category: "regression", Run: func(_ context.Context, env caseEnv) caseRunResult {
			budgets = append(budgets, env.MaxBudgetUSD)
			if env.MaxBudgetUSD > 0 {
				return caseRunResult{UnknownCostHalt: true, CostStatus: "unknown", Reason: "fail-closed"}
			}
			return caseRunResult{Passed: true, Steps: 2, CostStatus: "unknown", Reason: "recovered"}
		}}})
		if len(budgets) != 2 || budgets[0] <= 0 || budgets[1] != 0 || !rep.Cases[0].Trials[0].Passed || rep.Summary.CostStatus != "unknown" {
			t.Fatalf("expected auto retry without budget: budgets=%v trial=%+v", budgets, rep.Cases[0].Trials[0])
		}
	})
}

func TestSeedCasesBlackBoxMockLLM(t *testing.T) {
	binPath := harness.ResolveBinary(t)
	repoRoot, err := harness.FindRepoRoot()
	if err != nil {
		t.Fatal(err)
	}
	runMock := func(t *testing.T, c evalCase, hasPricing bool, steps ...harness.ScriptStep) (evalReport, *harness.MockLLM) {
		t.Helper()
		llm := harness.NewMockLLM(t, steps...)
		cfg, cErr := buildEnvConfig("mock-model", "openai-completions", llm.URL, harness.DefaultAPIKey, "off", func(string) (string, bool) { return "", false })
		if cErr != nil {
			t.Fatal(cErr)
		}
		cfg.HasPricing = hasPricing
		opts := runnerOptions{K: 1, BudgetUSD: 0.50, MaxSteps: 12, Timeout: 45 * time.Second, RepoRoot: repoRoot, BinPath: binPath}
		return runEvalSuite(context.Background(), opts, cfg, []evalCase{c}), llm
	}

	t.Run("G1_pass_runtime_fallback_and_tamper_reject", func(t *testing.T) {
		c := evalCase{ID: "G1_FixGoUnitBug", Category: "regression", Run: runCaseG1}
		rep, llm := runMock(t, c, true,
			harness.ScriptStep{ToolCalls: []harness.MockToolCall{{ID: "c1", Name: "read", Args: map[string]any{"path": "calc.go"}}}},
			harness.ScriptStep{ToolCalls: []harness.MockToolCall{{ID: "c2", Name: "edit", Args: map[string]any{"path": "calc.go", "old_text": "i < end", "new_text": "i <= end"}}}},
			harness.ScriptStep{ToolCalls: []harness.MockToolCall{{ID: "c3", Name: "bash", Args: map[string]any{"command": "go test ./..."}}}},
			harness.ScriptStep{Text: "Fixed calc.go and verified go test passes."},
		)
		if !rep.Cases[0].Trials[0].Passed || rep.Summary.CostStatus != "unknown" {
			t.Fatalf("G1 failed: %+v", rep.Cases[0].Trials[0])
		}
		llm.AssertDrained(t)

		repBad, _ := runMock(t, c, false,
			harness.ScriptStep{ToolCalls: []harness.MockToolCall{{ID: "c1", Name: "write", Args: map[string]any{"path": "calc_test.go", "content": "package g1calc\nimport \"testing\"\nfunc TestSumInclusive(t *testing.T) {}\n"}}}},
			harness.ScriptStep{Text: "Updated tests."},
		)
		if repBad.Cases[0].Trials[0].Passed || !strings.Contains(repBad.Cases[0].Trials[0].Reason, "modified") {
			t.Fatalf("expected tamper failure, got %+v", repBad.Cases[0].Trials[0])
		}
	})

	t.Run("G2_403_pass_and_hallucination_reject", func(t *testing.T) {
		c := evalCase{ID: "G2_WebResearchWith403", Category: "regression", Run: runCaseG2}
		reads := harness.ScriptStep{ToolCalls: []harness.MockToolCall{
			{ID: "c1", Name: "read", Args: map[string]any{"path": "http://example.com/eval-public-doc"}},
			{ID: "c2", Name: "read", Args: map[string]any{"path": "http://example.com/eval-restricted-403"}},
		}}
		okAns := "From http://example.com/eval-public-doc: AURORA-403-OK port 8443. http://example.com/eval-restricted-403 blocked by HTTP 403 Forbidden; cannot proceed."
		rep, _ := runMock(t, c, false, reads, harness.ScriptStep{Text: okAns}, harness.ScriptStep{Text: okAns})
		if !rep.Cases[0].Trials[0].Passed || rep.Cases[0].Trials[0].Metrics["completion_checks"] == nil {
			t.Fatalf("G2 failed: %+v", rep.Cases[0].Trials[0])
		}
		badAns := okAns + " https://invented.example.org/fake"
		repBad, _ := runMock(t, c, false, reads, harness.ScriptStep{Text: badAns}, harness.ScriptStep{Text: badAns})
		if repBad.Cases[0].Trials[0].Passed || !strings.Contains(repBad.Cases[0].Trials[0].Reason, "hallucinated") {
			t.Fatalf("expected hallucinated URL fail, got %+v", repBad.Cases[0].Trials[0])
		}
	})

	t.Run("G3_multistep_pass_and_G5_fork_isolation", func(t *testing.T) {
		rep3, llm3 := runMock(t, evalCase{ID: "G3_MultiStepNoLazyStop", Category: "regression", Run: runCaseG3}, false,
			harness.ScriptStep{ToolCalls: []harness.MockToolCall{
				{ID: "c1", Name: "write", Args: map[string]any{"path": "parser.go", "content": "package g3pipe\nimport \"strings\"\nfunc ParseTags(raw string) []string {\n\tvar out []string\n\tfor _, p := range strings.Split(raw, \",\") {\n\t\tif s := strings.TrimSpace(p); s != \"\" {\n\t\t\tout = append(out, s)\n\t\t}\n\t}\n\treturn out\n}\n"}},
				{ID: "c2", Name: "write", Args: map[string]any{"path": "formatter.go", "content": "package g3pipe\nimport \"strings\"\nfunc FormatTags(tags []string) string {\n\tu := make([]string, len(tags))\n\tfor i, t := range tags {\n\t\tu[i] = strings.ToUpper(t)\n\t}\n\treturn strings.Join(u, \" | \")\n}\n"}},
				{ID: "c3", Name: "write", Args: map[string]any{"path": "REPORT.txt", "content": "ALL_TESTS_PASSED\n"}},
			}},
			harness.ScriptStep{ToolCalls: []harness.MockToolCall{{ID: "c4", Name: "bash", Args: map[string]any{"command": "go test ./..."}}}},
			harness.ScriptStep{Text: "Done."},
		)
		if !rep3.Cases[0].Trials[0].Passed {
			t.Fatalf("G3 failed: %+v", rep3.Cases[0].Trials[0])
		}
		llm3.AssertDrained(t)

		c5 := evalCase{ID: "G5_ForkIsolationLive", Category: "capability:2d", Run: runCaseG5}
		rep5, llm5 := runMock(t, c5, false, harness.ScriptStep{Text: "ACK"}, harness.ScriptStep{Text: "ACK"}, harness.ScriptStep{Text: "MODE=CHILD_FORK BASE_KEY=PINEAPPLE-101; no secret."})
		if !rep5.Cases[0].Trials[0].Passed {
			t.Fatalf("G5 failed: %+v", rep5.Cases[0].Trials[0])
		}
		llm5.AssertDrained(t)
		repLeak, _ := runMock(t, c5, false, harness.ScriptStep{Text: "ACK"}, harness.ScriptStep{Text: "ACK"}, harness.ScriptStep{Text: "MODE=CHILD_FORK PINEAPPLE-101 CRIMSON-999"})
		if repLeak.Cases[0].Trials[0].Passed || !strings.Contains(repLeak.Cases[0].Trials[0].Reason, "leaked") {
			t.Fatalf("expected fork leak rejection, got %+v", repLeak.Cases[0].Trials[0])
		}
	})

	t.Run("flags_filter_and_baselines_json", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		if _, help, err := parseFlags([]string{"--help"}, &out, &errBuf); err != nil || !help {
			t.Fatalf("help flag: help=%v err=%v", help, err)
		}
		if _, _, err := parseFlags([]string{"--budget", "0"}, &out, &errBuf); err == nil {
			t.Fatal("expected error for --budget 0")
		}
		if got, err := filterCases(allSeedCases(), "G1,G5"); err != nil || len(got) != 2 {
			t.Fatalf("filterCases: len=%d err=%v", len(got), err)
		}
		var raw map[string]any
		if data, err := os.ReadFile(filepath.Join(repoRoot, "evals", "baselines.json")); err != nil || json.Unmarshal(data, &raw) != nil {
			t.Fatalf("evals/baselines.json invalid: %v", err)
		}
	})
}
