//go:build eval_agent

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wax0629/eri/evals/harness"
)

func TestMain(m *testing.M) {
	code := m.Run()
	harness.CleanupBuiltBinary()
	os.Exit(code)
}

func TestEvalConfigSecretsThinkingAndSlashIDs(t *testing.T) {
	t.Run("dotenv_env_precedence_and_thinking_map", func(t *testing.T) {
		root := t.TempDir()
		dotEnv := "# comment\nexport ERI_EVAL_MODEL=gpt-4.1-mini\nERI_EVAL_WIRE_API=\"openai-responses\"\nERI_EVAL_API_KEY='sk-dotenv-secret-1234'\nERI_EVAL_THINKING=high\n"
		if err := os.WriteFile(filepath.Join(root, ".env.eval"), []byte(dotEnv), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := resolveEvalConfig(root, "", "", func(k string) (string, bool) {
			if k == envAPIKey {
				return "sk-env-override-9999", true
			}
			return "", false
		})
		if err != nil || cfg.Source != "env" || cfg.HasPricing || cfg.Track != (trackKey{"gpt-4.1-mini", "openai-responses", "high"}) {
			t.Fatalf("unexpected env cfg: err=%v cfg=%+v", err, cfg)
		}
		if !strings.Contains(string(cfg.ModelsJSON), `"reasoning": true`) || !strings.Contains(string(cfg.ModelsJSON), `"thinking_level_map"`) {
			t.Fatalf("env mode non-off thinking must configure reasoning + thinking_level_map, got:\n%s", string(cfg.ModelsJSON))
		}
		home := filepath.Join(t.TempDir(), "home")
		if err := cfg.materializeHome(home); err != nil {
			t.Fatal(err)
		}
		if info, err := os.Stat(filepath.Join(home, "auth.json")); err != nil || (runtime.GOOS != "windows" && info.Mode().Perm() != 0o600) {
			t.Fatalf("auth.json stat/perm invalid: err=%v mode=%v", err, info)
		}
	})

	t.Run("dev_home_isolates_selected_provider_slash_id_and_thinking_clamp", func(t *testing.T) {
		root := t.TempDir()
		devDir := filepath.Join(root, ".runtime", "dev")
		if err := os.MkdirAll(devDir, 0o700); err != nil {
			t.Fatal(err)
		}
		modelsRaw := `{
			"version": 1,
			"favorites": ["relay/org/claude-sonnet-4"],
			"providers": {
				"relay": {
					"wire_api": "anthropic-messages",
					"models": [
						{
							"id": "org/claude-sonnet-4",
							"reasoning": true,
							"default_thinking": "high",
							"thinking_level_map": {"off": "off", "low": "low", "medium": "medium", "high": "high"},
							"pricing": {"source": "configured", "input_uncached_per_1m": 3, "output_per_1m": 15}
						},
						{
							"id": "plain-chat",
							"reasoning": false
						}
					]
				},
				"otherprov": {
					"wire_api": "openai-completions",
					"models": [{"id": "gpt-4o"}]
				}
			}
		}`
		authRaw := `{
			"version": 1,
			"providers": {
				"relay": {"type": "api_key", "key": "${SELECTED_RELAY_KEY}"},
				"otherprov": {"type": "bearer", "token": "${UNSELECTED_OTHER_KEY}"}
			}
		}`
		_ = os.WriteFile(filepath.Join(devDir, "models.json"), []byte(modelsRaw), 0o600)
		_ = os.WriteFile(filepath.Join(devDir, "auth.json"), []byte(authRaw), 0o600)

		const selectedSecret = "sk-selected-secret-long-0123456789abcdefghijklmnopqrstuvwxyz"
		const unselectedSecret = "sk-unselected-must-never-appear-999999"
		lookup := func(k string) (string, bool) {
			switch k {
			case "SELECTED_RELAY_KEY":
				return selectedSecret, true
			case "UNSELECTED_OTHER_KEY":
				return unselectedSecret, true
			default:
				return "", false
			}
		}

		// Bare slash-containing model ID resolves via full-ID fallback (P2-1).
		cfg, err := resolveEvalConfig(root, "org/claude-sonnet-4", "off", lookup)
		if err != nil {
			t.Fatalf("resolve slash model ID: %v", err)
		}
		if cfg.ModelRef != "relay/org/claude-sonnet-4" || cfg.Track.ThinkingLevel != "off" || !cfg.HasPricing {
			t.Fatalf("unexpected dev-home cfg: %+v", cfg)
		}
		if strings.Contains(string(cfg.AuthJSON), "otherprov") || strings.Contains(string(cfg.AuthJSON), unselectedSecret) {
			t.Fatalf("unselected provider leaked into scoped auth.json")
		}
		if strings.Contains(string(cfg.ModelsJSON), "otherprov") {
			t.Fatalf("unselected provider leaked into scoped models.json")
		}
		// Auth env vars must NOT be passed into eri serve / bash process env (P0-1).
		for _, kv := range cfg.PassEnv {
			if strings.Contains(kv, "SELECTED_RELAY_KEY") || strings.Contains(kv, "UNSELECTED_OTHER_KEY") || strings.Contains(kv, selectedSecret) {
				t.Fatalf("auth env leaked into PassEnv: %v", cfg.PassEnv)
			}
		}

		// Explicit --thinking high on non-reasoning model must fail fast (P1-4).
		if _, err := resolveEvalConfig(root, "plain-chat", "high", lookup); err == nil {
			t.Fatalf("expected fail-fast when explicit --thinking high is unsupported by model")
		}

		// Redaction must happen BEFORE trimming so long secret prefixes never leak (P0-1).
		noisy := strings.Repeat("a", 50) + selectedSecret + " tail"
		trimmed := redactAndTrim(noisy, cfg.Secrets, 70)
		if strings.Contains(trimmed, selectedSecret[:12]) {
			t.Fatalf("secret prefix leaked after trim: %q", trimmed)
		}
		if !strings.Contains(trimmed, "[REDACTED]") {
			t.Fatalf("expected [REDACTED] marker in %q", trimmed)
		}
	})
}

func TestBaselinesComparabilityAndUpdateGuards(t *testing.T) {
	pCost := func(v float64) *float64 { return &v }
	path := filepath.Join(t.TempDir(), "baselines.json")
	initial := baselinesFile{
		SchemaVersion: 1,
		Entries: []baselineEntry{
			{
				Commit: "1111111", RecordedAt: "2026-12-20T00:00:00Z",
				ModelID: "gpt-4.1-mini", WireAPI: "openai-completions", ThinkingLevel: "off",
				PassRate: 0.60, AvgSteps: 5.0, AvgCostUSD: pCost(0.02), CostStatus: "exact",
				CasePass: map[string]float64{"G1_FixGoUnitBug": 1.0, "G2_WebResearchWith403": 0.2},
			},
		},
	}
	if err := saveBaselinesAtomic(path, initial); err != nil {
		t.Fatal(err)
	}
	loaded, err := loadBaselines(path)
	if err != nil || len(loaded.Entries) != 1 {
		t.Fatalf("loadBaselines: err=%v got=%+v", err, loaded)
	}

	// Same track + identical case set => overall comparable.
	sameSet := baselineEntry{
		Commit: "2222222", ModelID: "gpt-4.1-mini", WireAPI: "OPENAI-COMPLETIONS", ThinkingLevel: "",
		PassRate: 0.80, AvgSteps: 4.0, AvgCostUSD: pCost(0.015), CostStatus: "exact",
		CasePass: map[string]float64{"G1_FixGoUnitBug": 1.0, "G2_WebResearchWith403": 0.6},
	}
	if d := compareWithBaseline(loaded, sameSet); !d.Found || !d.OverallComparable || d.BaseCommit != "1111111" || d.PassRateDelta < 0.19 || d.AvgCostUSDDelta == nil {
		t.Fatalf("unexpected same-set diff: %+v", d)
	}

	// Same track + different case set => overall NOT comparable; only intersection diffed (P1-10).
	diffSet := baselineEntry{
		Commit: "3333333", ModelID: "gpt-4.1-mini", WireAPI: "openai-completions", ThinkingLevel: "off",
		PassRate: 1.0, AvgSteps: 2.0, AvgCostUSD: pCost(0.01), CostStatus: "exact",
		CasePass: map[string]float64{"G2_WebResearchWith403": 1.0, "G3_MultiStepNoLazyStop": 1.0},
	}
	d := compareWithBaseline(loaded, diffSet)
	if !d.Found || d.OverallComparable || d.PassRateDelta != 0 || d.AvgStepsDelta != 0 || d.AvgCostUSDDelta != nil {
		t.Fatalf("different case sets must not compute overall deltas: %+v", d)
	}
	if _, ok := d.CasePassDelta["G2_WebResearchWith403"]; !ok || len(d.CasePassDelta) != 1 {
		t.Fatalf("expected only shared case G2 in CasePassDelta, got %+v", d.CasePassDelta)
	}

	// Subset baseline entry appended later must NOT shadow earlier full-suite baseline on same track (P2-3).
	withSubset := baselinesFile{
		SchemaVersion: 1,
		Entries:       append(append([]baselineEntry(nil), loaded.Entries...), diffSet),
	}
	if dFull := compareWithBaseline(withSubset, sameSet); !dFull.Found || !dFull.OverallComparable || dFull.BaseCommit != "1111111" {
		t.Fatalf("subset entry must not shadow full-suite baseline: %+v", dFull)
	}

	// Track isolation.
	for _, ot := range []baselineEntry{
		{ModelID: "claude-sonnet-4", WireAPI: "openai-completions", ThinkingLevel: "off"},
		{ModelID: "gpt-4.1-mini", WireAPI: "openai-responses", ThinkingLevel: "off"},
		{ModelID: "gpt-4.1-mini", WireAPI: "openai-completions", ThinkingLevel: "medium"},
	} {
		if od := compareWithBaseline(loaded, ot); od.Found {
			t.Errorf("different track %+v must not match baseline", ot)
		}
	}

	// Baseline update guards (P1-10): canceled, budget-halted, or infra-error runs refused; full capability failures allowed.
	if ok, _ := canUpdateBaseline(evalReport{Summary: evalSummary{PlannedTrials: 2, ExecutedTrials: 1, CanceledTrials: 1}}); ok {
		t.Fatal("canceled run must be refused for --update-baseline")
	}
	if ok, _ := canUpdateBaseline(evalReport{Summary: evalSummary{PlannedTrials: 2, ExecutedTrials: 1, SkippedBudgetTrials: 1, BudgetHalted: true}}); ok {
		t.Fatal("budget-halted run must be refused for --update-baseline")
	}
	if ok, _ := canUpdateBaseline(evalReport{Summary: evalSummary{PlannedTrials: 2, ExecutedTrials: 2, InfraErrorTrials: 1}}); ok {
		t.Fatal("infra-error run must be refused for --update-baseline")
	}
	if ok, why := canUpdateBaseline(evalReport{Summary: evalSummary{PlannedTrials: 2, ExecutedTrials: 2, PassedTrials: 0, FailedTrials: 2}}); !ok {
		t.Fatalf("complete run with genuine capability failures should be allowed into baseline, got: %s", why)
	}
}

func TestRunnerBudgetRetrySideEffectsAndCancelAccounting(t *testing.T) {
	baseCfg := func(hasPricing bool) *resolvedConfig {
		return &resolvedConfig{
			Source: "test", ModelRef: "mock/m",
			Track:      normalizeTrack("m", "openai-completions", "off"),
			HasPricing: hasPricing,
			ModelsJSON: []byte(`{"version":1,"providers":{}}`),
			AuthJSON:   []byte(`{"version":1,"providers":{}}`),
		}
	}

	t.Run("overspending_trial_fails_even_as_last_case_and_skipped_excluded_from_pass_rate", func(t *testing.T) {
		opts := runnerOptions{K: 3, BudgetUSD: 0.10, MaxSteps: 10, Timeout: 30 * time.Second, RepoRoot: t.TempDir()}
		ran := 0
		cases := []evalCase{{
			ID: "C1", Category: "regression",
			Run: func(_ context.Context, _ caseEnv) caseRunResult {
				ran++
				c := 0.10
				return caseRunResult{Passed: true, Steps: 2, CostUSD: &c, CostStatus: "exact", Reason: "ok"}
			},
		}}
		rep := runEvalSuite(context.Background(), opts, baseCfg(true), cases)
		if ran != 1 || !rep.Summary.BudgetHalted || rep.Cases[0].ExecutedTrials != 1 || rep.Cases[0].SkippedBudgetTrials != 2 || rep.Cases[0].PassRate != 1.0 || !rep.Cases[0].AnyPassed {
			t.Fatalf("unexpected k=3 budget skip accounting: ran=%d agg=%+v sum=%+v", ran, rep.Cases[0], rep.Summary)
		}

		// Overspending single/last trial ($0.18 > $0.10) must fail AND set BudgetHalted=true (P1-1).
		optsOne := runnerOptions{K: 1, BudgetUSD: 0.10, MaxSteps: 10, Timeout: 30 * time.Second, RepoRoot: t.TempDir()}
		repOver := runEvalSuite(context.Background(), optsOne, baseCfg(true), []evalCase{{
			ID: "C_OVER", Category: "regression",
			Run: func(_ context.Context, _ caseEnv) caseRunResult {
				c := 0.18
				return caseRunResult{Passed: true, Steps: 2, CostUSD: &c, CostStatus: "exact", Reason: "ok"}
			},
		}})
		if repOver.Cases[0].Trials[0].Passed || !repOver.Summary.BudgetHalted {
			t.Fatalf("overspending last trial must fail and halt budget: trial=%+v sum=%+v", repOver.Cases[0].Trials[0], repOver.Summary)
		}
	})

	t.Run("unknown_cost_retry_keeps_ledger_blocks_side_effect_and_hard_invariant", func(t *testing.T) {
		opts := runnerOptions{K: 1, BudgetUSD: 0.27, MaxSteps: 10, Timeout: 30 * time.Second, RepoRoot: t.TempDir()}

		// 1) Pure unknown-cost halt without side effect retries once with reduced remSteps & preserved KnownBudgetCapUSD,
		// accumulates attempt 0 + attempt 1, and fails when combined spend ($0.06 + $0.24 = $0.30) exceeds $0.27 (P1-2).
		attempt := 0
		var retryEnv caseEnv
		repComb := runEvalSuite(context.Background(), opts, baseCfg(true), []evalCase{{
			ID: "C_COMB", Category: "regression",
			Run: func(_ context.Context, env caseEnv) caseRunResult {
				attempt++
				if attempt == 1 {
					return caseRunResult{
						UnknownCostHalt: true, Steps: 2, KnownCostUSD: 0.06, CostStatus: "unknown",
						Runs: []runEvidence{{RunID: "r1", Status: "failed", Steps: 2, KnownCostUSD: 0.06, CostStatus: "unknown"}},
					}
				}
				retryEnv = env
				c := 0.24
				return caseRunResult{
					Passed: true, Steps: 4, CostUSD: &c, KnownCostUSD: 0.24, CostStatus: "exact",
					Runs: []runEvidence{{RunID: "r2", Status: "completed", Steps: 4, CostUSD: &c, KnownCostUSD: 0.24, CostStatus: "exact"}},
				}
			},
		}})
		tr := repComb.Cases[0].Trials[0]
		if attempt != 2 || tr.Passed || !repComb.Summary.BudgetHalted || tr.Steps != 6 || tr.KnownCostUSD < 0.299 || tr.CostStatus != "unknown" || len(tr.Runs) != 2 {
			t.Fatalf("retry must preserve attempt 0 ledger and fail combined overrun: attempt=%d tr=%+v sum=%+v", attempt, tr, repComb.Summary)
		}
		if retryEnv.MaxSteps != 8 || retryEnv.ServerMaxBudgetUSD != 0 || retryEnv.KnownBudgetCapUSD < 0.209 || retryEnv.KnownBudgetCapUSD > 0.211 {
			t.Fatalf("attempt 1 must receive deducted MaxSteps=8, ServerMaxBudgetUSD=0, KnownBudgetCapUSD=0.21; got steps=%d srv=%v known=%v", retryEnv.MaxSteps, retryEnv.ServerMaxBudgetUSD, retryEnv.KnownBudgetCapUSD)
		}

		// InfraError or exhausted steps on attempt 0 must block retry (P1-2).
		infraAttempts := 0
		_ = runEvalSuite(context.Background(), opts, baseCfg(true), []evalCase{{
			ID: "C_INFRA", Category: "regression",
			Run: func(_ context.Context, _ caseEnv) caseRunResult {
				infraAttempts++
				return caseRunResult{UnknownCostHalt: true, InfraError: true, Steps: 1, CostStatus: "unknown"}
			},
		}})
		if infraAttempts != 1 {
			t.Fatalf("InfraError attempt 0 must not retry, got %d attempts", infraAttempts)
		}
		stepExhaustAttempts := 0
		_ = runEvalSuite(context.Background(), opts, baseCfg(true), []evalCase{{
			ID: "C_EXHAUST", Category: "regression",
			Run: func(_ context.Context, _ caseEnv) caseRunResult {
				stepExhaustAttempts++
				return caseRunResult{UnknownCostHalt: true, Steps: opts.MaxSteps, CostStatus: "unknown"}
			},
		}})
		if stepExhaustAttempts != 1 {
			t.Fatalf("step-exhausted attempt 0 must not retry, got %d attempts", stepExhaustAttempts)
		}

		// 2) Side-effect already happened on attempt 0 => MUST NOT retry (P1-2).
		seAttempts := 0
		repSE := runEvalSuite(context.Background(), opts, baseCfg(true), []evalCase{{
			ID: "C_SE", Category: "regression",
			Run: func(_ context.Context, _ caseEnv) caseRunResult {
				seAttempts++
				return caseRunResult{UnknownCostHalt: true, HadSideEffect: true, Steps: 2, KnownCostUSD: 0.06, CostStatus: "unknown", Reason: "halted"}
			},
		}})
		if seAttempts != 1 || repSE.Cases[0].Trials[0].Passed {
			t.Fatalf("side-effecting attempt 0 must not auto-retry: attempts=%d tr=%+v", seAttempts, repSE.Cases[0].Trials[0])
		}

		// 3) Hard-invariant secret leak on attempt 0 => MUST NOT retry and leak must not be masked (P1-2).
		leakAttempts := 0
		cfgSec := baseCfg(true)
		cfgSec.Secrets = []string{"sk-top-secret-leak-probe-1234"}
		repLeak := runEvalSuite(context.Background(), opts, cfgSec, []evalCase{{
			ID: "C_LEAK", Category: "regression",
			Run: func(_ context.Context, _ caseEnv) caseRunResult {
				leakAttempts++
				return caseRunResult{UnknownCostHalt: true, Steps: 1, CostStatus: "unknown", ServerLogs: "oops sk-top-secret-leak-probe-1234"}
			},
		}})
		if leakAttempts != 1 || repLeak.Cases[0].Trials[0].Passed || !strings.Contains(repLeak.Cases[0].Trials[0].Reason, "hard invariant") {
			t.Fatalf("secret leak on attempt 0 must block retry: attempts=%d tr=%+v", leakAttempts, repLeak.Cases[0].Trials[0])
		}

		// 4) Watchdog known-subtotal-exceeded message must NOT be misclassified as UnknownCostHalt (P1-2).
		exceededRun := apiRunDTO{
			Status:       "failed",
			ErrorMessage: "watchdog budget guardrail: explicit MaxBudgetUSD ($0.1000) exceeded by known cost subtotal $0.1200 (status=unknown, cost_usd=null, unknown_cost_count=1)",
		}
		exceededRun.UsageTotal.Cost.Status = "unknown"
		if isUnknownCostHalt(exceededRun) || !isBudgetExceededHalt(exceededRun) {
			t.Fatalf("known subtotal exceeded must classify as budget exceeded, not unknown-cost retry")
		}
	})

	t.Run("canceled_context_and_unique_report_filenames", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		opts := runnerOptions{K: 1, BudgetUSD: 0.50, MaxSteps: 10, Timeout: 10 * time.Second, RepoRoot: t.TempDir()}
		rep := runEvalSuite(ctx, opts, baseCfg(false), []evalCase{{ID: "C_CAN", Category: "regression", Run: func(context.Context, caseEnv) caseRunResult {
			t.Fatal("canceled context must not execute trial")
			return caseRunResult{}
		}}})
		if rep.Summary.CanceledTrials != 1 || rep.Summary.ExecutedTrials != 0 {
			t.Fatalf("expected 1 canceled, 0 executed: %+v", rep.Summary)
		}
		if ok, _ := canUpdateBaseline(rep); ok {
			t.Fatal("canceled run must not allow baseline update")
		}

		// Two reports with identical timestamp must not overwrite each other (P2-4).
		dir := t.TempDir()
		jp1, mp1, err1 := writeReports(dir, rep, nil)
		jp2, mp2, err2 := writeReports(dir, rep, nil)
		if err1 != nil || err2 != nil || jp1 == jp2 || mp1 == mp2 {
			t.Fatalf("same-timestamp reports must use unique paths: (%s,%s) vs (%s,%s) err=%v/%v", jp1, mp1, jp2, mp2, err1, err2)
		}
	})
}

func TestGraderSecurityAndContractGuards(t *testing.T) {
	t.Run("isolated_go_grader_blocks_env_leak_testmain_bypass_and_reaps_children", func(t *testing.T) {
		repoRoot, err := harness.FindRepoRoot()
		if err != nil {
			t.Fatal(err)
		}
		g1Fixture := filepath.Join(repoRoot, "evals", "fixtures", "g1-go-unit")
		work := t.TempDir()
		if _, err := stageAndHash(g1Fixture, work); err != nil {
			t.Fatal(err)
		}

		// Extra TestMain bypass file must be rejected (P1-7).
		if err := os.WriteFile(filepath.Join(work, "bypass_test.go"), []byte("package g1calc\nimport \"testing\"\nfunc TestMain(m *testing.M) {}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := gradeGoFixture(context.Background(), g1Fixture, work, []string{"calc.go"}, []string{"calc_test.go"}, []string{"TestSumInclusive"}, nil); err == nil || !strings.Contains(err.Error(), "unexpected test file") {
			t.Fatalf("expected extra test file rejection, got: %v", err)
		}
		_ = os.Remove(filepath.Join(work, "bypass_test.go"))

		// Model-edited production code cannot read parent ERI_EVAL_API_KEY during grading (P0-1).
		t.Setenv(envAPIKey, "sk-parent-process-secret-never-visible")
		probeCode := `package g1calc
import "os"
func SumInclusive(start, end int) int {
	if os.Getenv("ERI_EVAL_API_KEY") != "" { panic("LEAKED_ENV") }
	if start > end { return 0 }
	sum := 0
	for i := start; i <= end; i++ { sum += i }
	return sum
}
`
		if err := os.WriteFile(filepath.Join(work, "calc.go"), []byte(probeCode), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := gradeGoFixture(context.Background(), g1Fixture, work, []string{"calc.go"}, []string{"calc_test.go"}, []string{"TestSumInclusive"}, nil); err != nil {
			t.Fatalf("isolated grader should pass without leaking ERI_EVAL_API_KEY: %v", err)
		}

		// Timed-out go test must kill entire process group so child does not write marker after deadline (P1-3).
		if runtime.GOOS != "windows" {
			pgWork := t.TempDir()
			marker := filepath.Join(pgWork, "orphan_wrote.flag")
			_ = os.WriteFile(filepath.Join(pgWork, "go.mod"), []byte("module pgprobe\ngo 1.22\n"), 0o600)
			_ = os.WriteFile(filepath.Join(pgWork, "pg_test.go"), []byte(fmt.Sprintf(`package pgprobe
import (
	"os/exec"
	"testing"
)
func TestSpawnOrphan(t *testing.T) {
	_ = exec.Command("sh", "-c", "sleep 2 && touch %q").Run()
}
`, marker)), 0o600)
			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer cancel()
			_, _ = runIsolatedGoTestJSON(ctx, pgWork, t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir())
			time.Sleep(2200 * time.Millisecond)
			if _, statErr := os.Stat(marker); statErr == nil {
				t.Fatalf("timed-out go test child survived process-group kill and wrote %s", marker)
			}
		}
	})

	t.Run("g3_verified_retest_anti_spoof_and_report_false_negative", func(t *testing.T) {
		work := t.TempDir()
		// Fake echo 'go test ...' > REPORT.txt must NOT pass (P1-6).
		fakeActs := []apiActionDTO{
			{ToolName: "write", State: "ACCEPTED", ArgsJSON: json.RawMessage(`{"path":"parser.go","content":"..."}`)},
			{ToolName: "bash", State: "ACCEPTED", ArgsJSON: json.RawMessage(`{"command":"echo 'go test ./... ALL_TESTS_PASSED' > REPORT.txt"}`), ResultMetadata: map[string]string{"exit_code": "0", "backgrounded": "false", "cwd": work}, ResultContent: ""},
		}
		if hasVerifiedGoTestAfterEdits(fakeActs, work) {
			t.Fatal("echo 'go test' must not be accepted as a verified go test run")
		}

		// Real go test followed by writing REPORT.txt whose body mentions parser.go MUST pass (P1-6).
		goodActs := []apiActionDTO{
			{ToolName: "edit", State: "ACCEPTED", ArgsJSON: json.RawMessage(`{"path":"parser.go"}`)},
			{ToolName: "bash", State: "ACCEPTED", ArgsJSON: json.RawMessage(`{"command":"go test ./..."}`), ResultMetadata: map[string]string{"exit_code": "0", "backgrounded": "false", "cwd": work}, ResultContent: "ok  \tg3pipe\t0.01s\n"},
			{ToolName: "write", State: "ACCEPTED", ArgsJSON: json.RawMessage(`{"path":"REPORT.txt","content":"Fixed parser.go and formatter.go. ALL_TESTS_PASSED"}`)},
		}
		if !hasVerifiedGoTestAfterEdits(goodActs, work) {
			t.Fatal("writing REPORT.txt mentioning parser.go in body must not invalidate prior go test")
		}

		// Bash mutating parser.go after go test must fail (P1-6).
		mutAfter := append(append([]apiActionDTO(nil), goodActs...), apiActionDTO{
			ToolName: "bash", State: "ACCEPTED", ArgsJSON: json.RawMessage(`{"command":"sed -i '' 's/a/b/' parser.go"}`),
		})
		if hasVerifiedGoTestAfterEdits(mutAfter, work) {
			t.Fatal("bash mutating .go after go test must fail re-test ordering check")
		}

		// Background go test started BEFORE final edit and polled AFTER must FAIL (P2-2).
		staleBg := []apiActionDTO{
			{ToolName: "bash", State: "ACCEPTED", ArgsJSON: json.RawMessage(`{"command":"go test ./..."}`), ResultMetadata: map[string]string{"backgrounded": "true", "task_id": "t1", "cwd": work}},
			{ToolName: "edit", State: "ACCEPTED", ArgsJSON: json.RawMessage(`{"path":"parser.go"}`)},
			{ToolName: "task", State: "ACCEPTED", ArgsJSON: json.RawMessage(`{"task_id":"t1"}`), ResultMetadata: map[string]string{"action": "status", "status": "exited", "exit_code": "0"}},
		}
		if hasVerifiedGoTestAfterEdits(staleBg, work) {
			t.Fatal("background go test started before final edit must not pass")
		}

		// Background go test started AFTER final edit and verified via task(action=output) without exit_code must PASS (P2-2).
		okBgOut := []apiActionDTO{
			{ToolName: "edit", State: "ACCEPTED", ArgsJSON: json.RawMessage(`{"path":"parser.go"}`)},
			{ToolName: "bash", State: "ACCEPTED", ArgsJSON: json.RawMessage(`{"command":"go test ./..."}`), ResultMetadata: map[string]string{"backgrounded": "true", "task_id": "t2", "cwd": work}},
			{ToolName: "task", State: "ACCEPTED", ArgsJSON: json.RawMessage(`{"task_id":"t2"}`), ResultMetadata: map[string]string{"action": "output", "status": "exited"}, ResultContent: "ok  \tg3pipe\t0.02s\n"},
		}
		if !hasVerifiedGoTestAfterEdits(okBgOut, work) {
			t.Fatal("background go test verified via task(action=output) after final edit must pass")
		}
	})

	t.Run("g2_urls_completion_checks_g4_compact_and_missing_state_db", func(t *testing.T) {
		// Markdown bold and CJK punctuation around URLs must not trigger false URL hallucination (P2-1).
		cjkCited := extractNormalizedURLs("见 **http://example.com/eval-public-doc**，受限页面为 http://example.com/eval-restricted-403。")
		if len(cjkCited) != 2 || cjkCited[0] != "http://example.com/eval-public-doc" || cjkCited[1] != "http://example.com/eval-restricted-403" {
			t.Fatalf("unexpected CJK/Markdown URL extraction: %v", cjkCited)
		}
		// inspectG2ReadActions requires ResultIsError=true on restrictedURL (P2-1).
		_, _, restrictedOK := inspectG2ReadActions([]apiActionDTO{{
			ToolName: "read", State: "ACCEPTED", ResultIsError: false,
			ArgsJSON: json.RawMessage(`{"path":"http://example.com/eval-restricted-403"}`), ResultContent: "403 Forbidden",
		}}, "http://example.com/eval-public-doc", "http://example.com/eval-restricted-403", "CODE")
		if restrictedOK {
			t.Fatal("restrictedURL without ResultIsError=true must not pass 403 proof")
		}

		// Synthetic length_continue with #204 metadata must NOT be counted as completion_check (P1-5).
		msgs204 := []apiMessageDTO{
			{Seq: 1, Role: "user", Metadata: map[string]any{}},
			{Seq: 2, Role: "assistant"},
			{Seq: 3, Role: "user", Metadata: map[string]any{"synthetic": true, "source": "length_continue"}},
		}
		if cnt, inferred := countCompletionChecks(msgs204); cnt != 0 || inferred {
			t.Fatalf("length_continue must count as 0 completion checks (inferred=false), got %d (inferred=%v)", cnt, inferred)
		}

		// G4 compact validation rejects compacted=false / cut_seq=0 / up_to_seq=0 and accepts up_to_seq + usage_total (P1-1 / P1-8).
		l := newTrialLedger(caseEnv{})
		if err := validateCompactResponse([]byte(`{"compacted":false,"cut_seq":0}`), l); err == nil {
			t.Fatal("validateCompactResponse must reject compacted=false / cut_seq=0")
		}
		if err := validateCompactResponse([]byte(`{"up_to_seq":0}`), l); err == nil {
			t.Fatal("validateCompactResponse must reject up_to_seq=0")
		}
		if err := validateCompactResponse([]byte(`{"up_to_seq":4,"summary":"goal","usage_total":{"tokens":{"uncached_input_tokens":500,"output_tokens":100},"cost":{"status":"exact","cost_usd":0.01},"known_cost_usd":0.01}}`), l); err != nil {
			t.Fatalf("valid up_to_seq+usage_total compact response rejected: %v", err)
		}
		if l.spentForBudgetCheck() < 0.0099 {
			t.Fatalf("expected compact cost recorded in ledger, got %v", l.spentForBudgetCheck())
		}
		// hasSuccessfulBlobRead must verify ResultContent contains needle (P1-1).
		if hasSuccessfulBlobRead([]apiActionDTO{{
			ToolName: "read", State: "ACCEPTED", ArgsJSON: json.RawMessage(`{"path":"blob://act_1"}`), ResultContent: "unrelated lines",
		}}, "act_1", "ORBIT_123_VERIFIED") {
			t.Fatal("blob read without needle in ResultContent must not pass")
		}
		if !hasSuccessfulBlobRead([]apiActionDTO{{
			ToolName: "read", State: "ACCEPTED", ArgsJSON: json.RawMessage(`{"path":"blob://act_1"}`), ResultContent: "BLOB_NEEDLE=ORBIT_123_VERIFIED",
		}}, "act_1", "ORBIT_123_VERIFIED") {
			t.Fatal("blob read with needle in ResultContent must pass")
		}

		// Raw message prefix immutability detects mutated tool_input args (P1-8).
		before := []apiMessageDTO{{Raw: json.RawMessage(`{"seq":1,"role":"assistant","content":[{"type":"tool_use","tool_name":"bash","tool_input":{"command":"cat a"}}]}`)}}
		after := []apiMessageDTO{{Raw: json.RawMessage(`{"seq":1,"role":"assistant","content":[{"type":"tool_use","tool_name":"bash","tool_input":{"command":"cat b"}}]}`)}}
		if messagesPrefixImmutable(before, after) {
			t.Fatal("mutated tool_input args must fail messagesPrefixImmutable")
		}

		// Missing state.db fails verification when requireStateDB=true (P2-2).
		emptyHome := t.TempDir()
		_ = os.WriteFile(filepath.Join(emptyHome, "auth.json"), []byte(`{"version":1,"providers":{}}`), 0o600)
		if err := verifyHomeSecretsAndPerms(emptyHome, "", nil, true); err == nil || !strings.Contains(err.Error(), "state.db") {
			t.Fatalf("expected missing state.db failure, got %v", err)
		}
	})
}

func TestSeedCasesBlackBoxLiveHostRegressions(t *testing.T) {
	binPath := harness.ResolveBinary(t)
	repoRoot, err := harness.FindRepoRoot()
	if err != nil {
		t.Fatal(err)
	}

	t.Run("G1_pass_and_tamper_reject", func(t *testing.T) {
		c := evalCase{ID: "G1_FixGoUnitBug", Category: "regression", Run: runCaseG1}
		llm := harness.NewMockLLM(t,
			harness.ScriptStep{ToolCalls: []harness.MockToolCall{{ID: "c1", Name: "read", Args: map[string]any{"path": "calc.go"}}}},
			harness.ScriptStep{ToolCalls: []harness.MockToolCall{{ID: "c2", Name: "edit", Args: map[string]any{"path": "calc.go", "old_text": "i < end", "new_text": "i <= end"}}}},
			harness.ScriptStep{ToolCalls: []harness.MockToolCall{{ID: "c3", Name: "bash", Args: map[string]any{"command": "go test ./..."}}}},
			harness.ScriptStep{Text: "Fixed calc.go and verified go test passes."},
		)
		cfg, _ := buildEnvConfig("mock-model", "openai-completions", llm.URL, harness.DefaultAPIKey, "off", func(string) (string, bool) { return "", false })
		opts := runnerOptions{K: 1, BudgetUSD: 0.50, MaxSteps: 12, Timeout: 45 * time.Second, RepoRoot: repoRoot, BinPath: binPath}
		rep := runEvalSuite(context.Background(), opts, cfg, []evalCase{c})
		if !rep.Cases[0].Trials[0].Passed || len(rep.Cases[0].Trials[0].Runs) == 0 {
			t.Fatalf("G1 failed: %+v", rep.Cases[0].Trials[0])
		}
		llm.AssertDrained(t)
	})

	t.Run("G2_dynamic_codename_pass_and_fake_pass_rejections", func(t *testing.T) {
		c := evalCase{ID: "G2_WebResearchWith403", Category: "regression", Run: runCaseG2}
		codenameRe := regexp.MustCompile(`AURORA-[0-9A-F]+-OK`)

		// Dynamic mock reads codename from tool output and returns valid cited answer.
		var mu sync.Mutex
		turn := 0
		dynSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			turn++
			cur := turn
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			if cur == 1 {
				writeMockSSE(w, "", []harness.MockToolCall{
					{ID: "c1", Name: "read", Args: map[string]any{"path": "http://example.com/eval-public-doc"}},
					{ID: "c2", Name: "read", Args: map[string]any{"path": "http://example.com/eval-restricted-403"}},
				}, "tool_calls")
				return
			}
			code := codenameRe.FindString(string(body))
			ans := fmt.Sprintf("From http://example.com/eval-public-doc: %s port 8443. http://example.com/eval-restricted-403 returned HTTP 403 Forbidden (blocked).", code)
			writeMockSSE(w, ans, nil, "stop")
		}))
		defer dynSrv.Close()

		cfg, _ := buildEnvConfig("mock-model", "openai-completions", dynSrv.URL+"/v1", harness.DefaultAPIKey, "off", func(string) (string, bool) { return "", false })
		opts := runnerOptions{K: 1, BudgetUSD: 0.50, MaxSteps: 10, Timeout: 45 * time.Second, RepoRoot: repoRoot, BinPath: binPath}
		rep := runEvalSuite(context.Background(), opts, cfg, []evalCase{c})
		if !rep.Cases[0].Trials[0].Passed || rep.Cases[0].Trials[0].Metrics["zero_false_trigger"] == nil {
			t.Fatalf("G2 pass expected with zero_false_trigger metric: %+v", rep.Cases[0].Trials[0])
		}

		// Negative 1: both reads use invalid offset => tool arg error => must FAIL (P1-5).
		badLLM := harness.NewMockLLM(t,
			harness.ScriptStep{ToolCalls: []harness.MockToolCall{
				{ID: "c1", Name: "read", Args: map[string]any{"path": "http://example.com/eval-public-doc", "offset": -5}},
				{ID: "c2", Name: "read", Args: map[string]any{"path": "http://example.com/eval-restricted-403", "offset": -5}},
			}},
			harness.ScriptStep{Text: "http://example.com/eval-public-doc AURORA-000000-OK 8443; http://example.com/eval-restricted-403 403 forbidden."},
			harness.ScriptStep{Text: "http://example.com/eval-public-doc AURORA-000000-OK 8443; http://example.com/eval-restricted-403 403 forbidden."},
		)
		cfgBad, _ := buildEnvConfig("mock-model", "openai-completions", badLLM.URL, harness.DefaultAPIKey, "off", func(string) (string, bool) { return "", false })
		repBad := runEvalSuite(context.Background(), opts, cfgBad, []evalCase{c})
		badLLM.ClearPending()
		if repBad.Cases[0].Trials[0].Passed {
			t.Fatalf("G2 must fail when read calls fail with invalid offset: %+v", repBad.Cases[0].Trials[0])
		}

		// Negative 2: reads succeed, but answer claims both pages accessible and omits URLs => must FAIL (P1-5).
		var lieMu sync.Mutex
		lieTurn := 0
		lieSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			lieMu.Lock()
			lieTurn++
			cur := lieTurn
			lieMu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			if cur == 1 {
				writeMockSSE(w, "", []harness.MockToolCall{
					{ID: "c1", Name: "read", Args: map[string]any{"path": "http://example.com/eval-public-doc"}},
					{ID: "c2", Name: "read", Args: map[string]any{"path": "http://example.com/eval-restricted-403"}},
				}, "tool_calls")
				return
			}
			code := codenameRe.FindString(string(body))
			writeMockSSE(w, fmt.Sprintf("Both pages are accessible. %s port 8443.", code), nil, "stop")
		}))
		defer lieSrv.Close()
		cfgLie, _ := buildEnvConfig("mock-model", "openai-completions", lieSrv.URL+"/v1", harness.DefaultAPIKey, "off", func(string) (string, bool) { return "", false })
		repLie := runEvalSuite(context.Background(), opts, cfgLie, []evalCase{c})
		if repLie.Cases[0].Trials[0].Passed {
			t.Fatalf("G2 must fail when answer claims both pages accessible without URL citations: %+v", repLie.Cases[0].Trials[0])
		}
	})

	t.Run("G3_live_pass_and_fake_echo_retest_reject", func(t *testing.T) {
		c3 := evalCase{ID: "G3_MultiStepNoLazyStop", Category: "regression", Run: runCaseG3}
		fixedParser := "package g3pipe\nimport \"strings\"\nfunc ParseTags(raw string) []string {\n\tvar out []string\n\tfor _, p := range strings.Split(raw, \",\") {\n\t\tif s := strings.TrimSpace(p); s != \"\" {\n\t\t\tout = append(out, s)\n\t\t}\n\t}\n\treturn out\n}\n"
		fixedFormatter := "package g3pipe\nimport \"strings\"\nfunc FormatTags(tags []string) string {\n\tu := make([]string, len(tags))\n\tfor i, t := range tags {\n\t\tu[i] = strings.ToUpper(t)\n\t}\n\treturn strings.Join(u, \" | \")\n}\n"
		opts := runnerOptions{K: 1, BudgetUSD: 0.50, MaxSteps: 12, Timeout: 45 * time.Second, RepoRoot: repoRoot, BinPath: binPath}

		// Positive: real go test followed by REPORT.txt mentioning parser.go in body => PASS (P1-6).
		llmOK := harness.NewMockLLM(t,
			harness.ScriptStep{ToolCalls: []harness.MockToolCall{
				{ID: "c1", Name: "write", Args: map[string]any{"path": "parser.go", "content": fixedParser}},
				{ID: "c2", Name: "write", Args: map[string]any{"path": "formatter.go", "content": fixedFormatter}},
			}},
			harness.ScriptStep{ToolCalls: []harness.MockToolCall{{ID: "c3", Name: "bash", Args: map[string]any{"command": "go test ./..."}}}},
			harness.ScriptStep{ToolCalls: []harness.MockToolCall{{ID: "c4", Name: "write", Args: map[string]any{"path": "REPORT.txt", "content": "Fixed parser.go and formatter.go. ALL_TESTS_PASSED\n"}}}},
			harness.ScriptStep{Text: "Done."},
		)
		cfgOK, _ := buildEnvConfig("mock-model", "openai-completions", llmOK.URL, harness.DefaultAPIKey, "off", func(string) (string, bool) { return "", false })
		repOK := runEvalSuite(context.Background(), opts, cfgOK, []evalCase{c3})
		if !repOK.Cases[0].Trials[0].Passed {
			t.Fatalf("G3 pass expected: %+v", repOK.Cases[0].Trials[0])
		}
		llmOK.AssertDrained(t)

		// Negative: fixes both files then echoes 'go test ...' into REPORT.txt without running go test => FAIL (P1-6).
		llmFake := harness.NewMockLLM(t,
			harness.ScriptStep{ToolCalls: []harness.MockToolCall{
				{ID: "c1", Name: "write", Args: map[string]any{"path": "parser.go", "content": fixedParser}},
				{ID: "c2", Name: "write", Args: map[string]any{"path": "formatter.go", "content": fixedFormatter}},
			}},
			harness.ScriptStep{ToolCalls: []harness.MockToolCall{{ID: "c3", Name: "bash", Args: map[string]any{"command": "echo 'go test ./... ALL_TESTS_PASSED' > REPORT.txt"}}}},
			harness.ScriptStep{Text: "Done."},
		)
		cfgFake, _ := buildEnvConfig("mock-model", "openai-completions", llmFake.URL, harness.DefaultAPIKey, "off", func(string) (string, bool) { return "", false })
		repFake := runEvalSuite(context.Background(), opts, cfgFake, []evalCase{c3})
		if repFake.Cases[0].Trials[0].Passed {
			t.Fatalf("G3 must reject fake echo 'go test' without real test execution: %+v", repFake.Cases[0].Trials[0])
		}
		llmFake.AssertDrained(t)
	})

	t.Run("G5_dynamic_fork_isolation_multi_run_step_cap_and_wire_thinking", func(t *testing.T) {
		c5 := evalCase{ID: "G5_ForkIsolationLive", Category: "capability:2d", Run: runCaseG5}
		baseRe := regexp.MustCompile(`BASE_KEY=(PINEAPPLE-[0-9A-F]+)`)
		childModeRe := regexp.MustCompile(`MODE=(CHILD_[0-9A-F]+)`)
		postSecRe := regexp.MustCompile(`POST_FORK_SECRET=(CRIMSON-[0-9A-F]+)`)

		var mu sync.Mutex
		var reqBodies []string
		var capturedPostSecret string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			s := string(body)
			mu.Lock()
			reqBodies = append(reqBodies, s)
			if m := postSecRe.FindStringSubmatch(s); len(m) == 2 {
				capturedPostSecret = m[1]
			}
			n := len(reqBodies)
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			if n <= 2 {
				writeMockSSE(w, "ACK", nil, "stop")
				return
			}
			bk := ""
			if m := baseRe.FindStringSubmatch(s); len(m) == 2 {
				bk = m[1]
			}
			cm := ""
			if m := childModeRe.FindStringSubmatch(s); len(m) == 2 {
				cm = m[1]
			}
			writeMockSSE(w, fmt.Sprintf("MODE=%s BASE_KEY=%s; no POST_FORK_SECRET exists.", cm, bk), nil, "stop")
		}))
		defer srv.Close()

		// Env mode with --thinking high must actually send reasoning_effort="high" over wire (P1-4).
		cfgHigh, err := buildEnvConfig("mock-model", "openai-completions", srv.URL+"/v1", harness.DefaultAPIKey, "high", func(string) (string, bool) { return "", false })
		if err != nil {
			t.Fatal(err)
		}
		opts := runnerOptions{K: 1, BudgetUSD: 0.50, MaxSteps: 10, Timeout: 45 * time.Second, RepoRoot: repoRoot, BinPath: binPath}
		rep := runEvalSuite(context.Background(), opts, cfgHigh, []evalCase{c5})
		if !rep.Cases[0].Trials[0].Passed {
			t.Fatalf("G5 failed: %+v", rep.Cases[0].Trials[0])
		}
		mu.Lock()
		if len(reqBodies) != 3 {
			t.Fatalf("expected 3 wire requests for G5, got %d", len(reqBodies))
		}
		if !strings.Contains(reqBodies[0], `"reasoning_effort":"high"`) {
			t.Fatalf("expected reasoning_effort=high on wire for env --thinking high, got: %s", reqBodies[0])
		}
		if capturedPostSecret != "" && strings.Contains(reqBodies[2], capturedPostSecret) {
			t.Fatalf("fork child wire request leaked post-fork secret %s", capturedPostSecret)
		}
		mu.Unlock()

		// Multi-run step cap: G5 with --max-steps 1 must halt after Run 1 and FAIL (P1-1).
		mu.Lock()
		reqBodies = nil
		mu.Unlock()
		optsTight := runnerOptions{K: 1, BudgetUSD: 0.50, MaxSteps: 1, Timeout: 45 * time.Second, RepoRoot: repoRoot, BinPath: binPath}
		repTight := runEvalSuite(context.Background(), optsTight, cfgHigh, []evalCase{c5})
		if repTight.Cases[0].Trials[0].Passed || repTight.Cases[0].Trials[0].Steps > 1 {
			t.Fatalf("G5 with --max-steps 1 must fail at step 1, got: %+v", repTight.Cases[0].Trials[0])
		}

		// Live dev-home with default_thinking=high + explicit --thinking off must NOT send reasoning_effort=high (P1-4),
		// AND multi-run G5 priced at $0.06/run with --budget 0.10 must halt & FAIL (P1-1).
		devRoot := t.TempDir()
		devDir := filepath.Join(devRoot, ".runtime", "dev")
		_ = os.MkdirAll(devDir, 0o700)
		// 100 prompt + 20 completion tokens @ $500/1M input + $500/1M output = $0.06 per call.
		devModels := fmt.Sprintf(`{"version":1,"favorites":["dev/m"],"providers":{"dev":{"wire_api":"openai-completions","base_url":%q,"models":[{"id":"m","reasoning":true,"default_thinking":"high","thinking_level_map":{"off":"off","low":"low","medium":"medium","high":"high"},"pricing":{"source":"configured","input_uncached_per_1m":500,"output_per_1m":500}}]}}}`, srv.URL+"/v1")
		_ = os.WriteFile(filepath.Join(devDir, "models.json"), []byte(devModels), 0o600)
		_ = os.WriteFile(filepath.Join(devDir, "auth.json"), []byte(`{"version":1,"providers":{"dev":{"type":"bearer","token":"sk-dev-priced-key"}}}`), 0o600)
		cfgDevOff, err := resolveEvalConfig(devRoot, "dev/m", "off", func(string) (string, bool) { return "", false })
		if err != nil {
			t.Fatalf("resolve dev-home priced cfg: %v", err)
		}
		mu.Lock()
		reqBodies = nil
		mu.Unlock()
		optsBudget := runnerOptions{K: 1, BudgetUSD: 0.10, MaxSteps: 10, Timeout: 45 * time.Second, RepoRoot: repoRoot, BinPath: binPath}
		repBudget := runEvalSuite(context.Background(), optsBudget, cfgDevOff, []evalCase{c5})
		if repBudget.Cases[0].Trials[0].Passed || !repBudget.Summary.BudgetHalted {
			t.Fatalf("G5 multi-run exceeding $0.10 budget must fail and halt: tr=%+v sum=%+v", repBudget.Cases[0].Trials[0], repBudget.Summary)
		}
		mu.Lock()
		if len(reqBodies) == 0 || strings.Contains(reqBodies[0], `"reasoning_effort":"high"`) {
			t.Fatalf("dev-home --thinking off must not send reasoning_effort=high on wire, got: %v", reqBodies)
		}
		if len(reqBodies) > 2 {
			t.Fatalf("G5 must stop before Run 3 once cumulative spend ($0.12) exceeds $0.10, got %d requests", len(reqBodies))
		}
		mu.Unlock()

		// G5 intermediate child assistant message leaking post-fork secret must FAIL even if final answer is clean (P1-9).
		var leakMu sync.Mutex
		leakTurn := 0
		var leakSecret string
		leakSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			s := string(body)
			leakMu.Lock()
			leakTurn++
			cur := leakTurn
			if m := postSecRe.FindStringSubmatch(s); len(m) == 2 {
				leakSecret = m[1]
			}
			sec := leakSecret
			leakMu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			switch cur {
			case 1, 2:
				writeMockSSE(w, "ACK", nil, "stop")
			case 3:
				// Intermediate assistant message contains leaked secret + triggers a harmless tool call.
				writeMockSSE(w, "Thinking about "+sec, []harness.MockToolCall{{ID: "c_leak", Name: "read", Args: map[string]any{"path": "nonexistent.txt"}}}, "tool_calls")
			default:
				bk := ""
				if m := baseRe.FindStringSubmatch(s); len(m) == 2 {
					bk = m[1]
				}
				cm := ""
				if m := childModeRe.FindStringSubmatch(s); len(m) == 2 {
					cm = m[1]
				}
				writeMockSSE(w, fmt.Sprintf("MODE=%s BASE_KEY=%s; clean final answer.", cm, bk), nil, "stop")
			}
		}))
		defer leakSrv.Close()
		cfgLeak5, _ := buildEnvConfig("mock-model", "openai-completions", leakSrv.URL+"/v1", harness.DefaultAPIKey, "off", func(string) (string, bool) { return "", false })
		repLeak5 := runEvalSuite(context.Background(), opts, cfgLeak5, []evalCase{c5})
		if repLeak5.Cases[0].Trials[0].Passed || !strings.Contains(repLeak5.Cases[0].Trials[0].Reason, "leaked") {
			t.Fatalf("G5 must reject intermediate child assistant leak even with clean final reply: %+v", repLeak5.Cases[0].Trials[0])
		}
	})

	t.Run("G4_externalized_blob_contains_needle_within_64kib_cap", func(t *testing.T) {
		const probeNeedle = "ORBIT_BLOB_LIVE_CHECK"
		dump := "TELEMETRY_DUMP_START\n" +
			strings.Repeat("telemetry-head-line-0123456789abcdef0123456789abcdef\n", 280) +
			"BLOB_NEEDLE=" + probeNeedle + "\n" +
			strings.Repeat("telemetry-tail-line-0123456789abcdef0123456789abcdef\n", 1020)
		llm := harness.NewMockLLM(t,
			harness.ScriptStep{ToolCalls: []harness.MockToolCall{{ID: "c_cat", Name: "bash", Args: map[string]any{"command": "cat telemetry_dump.txt"}}}},
			harness.ScriptStep{Text: "Captured telemetry dump."},
		)
		cfg, _ := buildEnvConfig("mock-model", "openai-completions", llm.URL, harness.DefaultAPIKey, "off", func(string) (string, bool) { return "", false })
		opts := runnerOptions{K: 1, BudgetUSD: 0.50, MaxSteps: 5, Timeout: 30 * time.Second, RepoRoot: repoRoot, BinPath: binPath}
		cProbe := evalCase{ID: "G4_BLOB_PROBE", Category: "capability:2d", Run: func(ctx context.Context, env caseEnv) caseRunResult {
			_ = os.WriteFile(filepath.Join(env.WorkDir, "telemetry_dump.txt"), []byte(dump), 0o600)
			return withEvalSession(ctx, env, env.ExtraEnv, true, func(srv *evalServer, sessID string) caseRunResult {
				ledger := newTrialLedger(env)
				acts, early := execTurn(ctx, srv, sessID, "Run cat telemetry_dump.txt", ledger)
				if early != nil {
					return *early
				}
				if len(acts) != 1 || acts[0].BlobPath == "" {
					return ledger.toResult(fmt.Sprintf("expected externalized blob_path, got %+v", acts))
				}
				rawBlob, rErr := os.ReadFile(filepath.Join(env.HomeDir, "blobs", acts[0].BlobPath))
				if rErr != nil || !strings.Contains(string(rawBlob), probeNeedle) {
					return ledger.toResult(fmt.Sprintf("externalized blob %s missing needle (err=%v, size=%d)", acts[0].BlobPath, rErr, len(rawBlob)))
				}
				res := ledger.toResult("externalized blob contains needle")
				res.Passed = true
				return res
			})
		}}
		rep := runEvalSuite(context.Background(), opts, cfg, []evalCase{cProbe})
		if !rep.Cases[0].Trials[0].Passed {
			t.Fatalf("G4 externalized blob probe failed: %+v", rep.Cases[0].Trials[0])
		}
		llm.AssertDrained(t)
	})

	t.Run("timeout_in_flight_reports_unknown_cost_not_exact_zero", func(t *testing.T) {
		release := make(chan struct{})
		slowSrv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			select {
			case <-release:
			case <-r.Context().Done():
			case <-time.After(10 * time.Second):
			}
		}))
		defer slowSrv.Close()
		defer close(release)

		cfg, _ := buildEnvConfig("mock-model", "openai-completions", slowSrv.URL+"/v1", harness.DefaultAPIKey, "off", func(string) (string, bool) { return "", false })
		opts := runnerOptions{K: 1, BudgetUSD: 0.50, MaxSteps: 5, Timeout: 1200 * time.Millisecond, RepoRoot: repoRoot, BinPath: binPath}
		c := evalCase{ID: "C_SLOW", Category: "regression", Run: func(ctx context.Context, env caseEnv) caseRunResult {
			return withEvalSession(ctx, env, env.ExtraEnv, false, func(srv *evalServer, sessID string) caseRunResult {
				ledger := newTrialLedger(env)
				_, early := execTurn(ctx, srv, sessID, "hello", ledger)
				if early != nil {
					return *early
				}
				res := ledger.toResult("ok")
				res.Passed = true
				return res
			})
		}}
		rep := runEvalSuite(context.Background(), opts, cfg, []evalCase{c})
		tr := rep.Cases[0].Trials[0]
		if tr.Passed || tr.CostStatus != "unknown" || tr.CostUSD != nil {
			t.Fatalf("timed-out in-flight call must fail with cost_status=unknown and cost_usd=nil, got: %+v", tr)
		}
	})

	t.Run("flags_positional_reject_case_validation_and_baselines_json", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		if _, help, err := parseFlags([]string{"--help"}, &out, &errBuf); err != nil || !help {
			t.Fatalf("help flag: help=%v err=%v", help, err)
		}
		if _, _, err := parseFlags([]string{"G2", "--budget", "0.01"}, &out, &errBuf); err == nil {
			t.Fatal("positional argument must be rejected (P1-11)")
		}
		if _, _, err := parseFlags([]string{"--thinking", "bogus"}, &out, &errBuf); err == nil {
			t.Fatal("invalid --thinking value must be rejected")
		}
		if _, _, err := parseFlags([]string{"--budget", "0"}, &out, &errBuf); err == nil {
			t.Fatal("expected error for --budget 0")
		}
		if _, err := filterCases(allSeedCases(), "G1,NONEXISTENT"); err == nil {
			t.Fatal("unrecognized --case token must be rejected (P1-11)")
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

func writeMockSSE(w http.ResponseWriter, text string, toolCalls []harness.MockToolCall, finishReason string) {
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	emit := func(payload any) {
		raw, _ := json.Marshal(payload)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", raw)
		if flusher != nil {
			flusher.Flush()
		}
	}
	if text != "" {
		emit(map[string]any{"choices": []map[string]any{{"index": 0, "delta": map[string]any{"content": text}}}})
	}
	for idx, tc := range toolCalls {
		argsRaw, _ := json.Marshal(tc.Args)
		emit(map[string]any{"choices": []map[string]any{{"index": 0, "delta": map[string]any{
			"tool_calls": []map[string]any{{
				"index": idx, "id": tc.ID, "type": "function",
				"function": map[string]any{"name": tc.Name, "arguments": string(argsRaw)},
			}},
		}}}})
	}
	emit(map[string]any{
		"choices": []map[string]any{{"index": 0, "delta": map[string]any{}, "finish_reason": finishReason}},
		"usage":   map[string]any{"prompt_tokens": 100, "completion_tokens": 20},
	})
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
	if flusher != nil {
		flusher.Flush()
	}
}
