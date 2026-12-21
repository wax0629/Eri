//go:build eval_agent

// Command agent runs on-demand live-model Agent Eval suites for Eri.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/wax0629/eri/evals/harness"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := runCLI(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	harness.CleanupBuiltBinary()
	os.Exit(code)
}

func runCLI(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fail := func(code int, err error) int {
		_, _ = fmt.Fprintf(stderr, "evals/agent: %v\n", err)
		return code
	}
	opts, help, err := parseFlags(args, stdout, stderr)
	if help {
		return 0
	}
	if err != nil {
		return fail(2, err)
	}
	if opts.RepoRoot, err = harness.FindRepoRoot(); err != nil {
		return fail(1, err)
	}
	opts.BaselinesPath = filepath.Join(opts.RepoRoot, "evals", "baselines.json")
	opts.ReportDir = filepath.Join(opts.RepoRoot, ".runtime", "eval-reports")

	selected, err := filterCases(allSeedCases(), opts.CaseFilter)
	if err != nil {
		return fail(2, err)
	}
	cfg, err := resolveEvalConfig(opts.RepoRoot, opts.Model, opts.Thinking, os.LookupEnv)
	if err != nil {
		return fail(1, err)
	}
	if opts.BinPath, err = harness.ResolveBinaryPath(); err != nil {
		return fail(1, err)
	}

	rep := runEvalSuite(ctx, opts, cfg, selected)
	bf, err := loadBaselines(opts.BaselinesPath)
	if err != nil {
		return fail(1, err)
	}
	entry := buildBaselineEntry(rep, opts.SliceLabel)
	rep.Diff = compareWithBaseline(bf, entry)

	jp, mp, err := writeReports(opts.ReportDir, rep, cfg.Secrets)
	if err != nil {
		return fail(1, err)
	}
	renderTerminalSummary(stdout, rep, jp, mp)

	if opts.UpdateBaseline {
		ok, why := canUpdateBaseline(rep)
		if !ok {
			return fail(1, fmt.Errorf("refusing --update-baseline for incomplete/aborted eval run: %s", why))
		}
		bf.Entries = append(bf.Entries, entry)
		if err := saveBaselinesAtomic(opts.BaselinesPath, bf); err != nil {
			return fail(1, err)
		}
		_, _ = fmt.Fprintf(stdout, "Updated baseline: %s (track=%s)\n", opts.BaselinesPath, cfg.Track.String())
	}
	if rep.Summary.BudgetHalted || rep.Summary.CanceledTrials > 0 || rep.Summary.InfraErrorTrials > 0 || rep.Summary.PassedTrials < rep.Summary.PlannedTrials {
		return 1
	}
	return 0
}

func parseFlags(args []string, stdout, stderr io.Writer) (runnerOptions, bool, error) {
	fs := flag.NewFlagSet("eval-agent", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var o runnerOptions
	fs.StringVar(&o.Model, "model", "", "model ref or ID override")
	fs.StringVar(&o.Thinking, "thinking", "", "thinking level override (off|low|medium|high|xhigh|max|ultra)")
	fs.IntVar(&o.K, "k", 1, "trials per case (>= 1)")
	fs.StringVar(&o.CaseFilter, "case", "", "comma-separated case IDs, prefixes, or categories")
	fs.Float64Var(&o.BudgetUSD, "budget", 0.50, "total USD budget cap when pricing is known (> 0)")
	fs.IntVar(&o.MaxSteps, "max-steps", 15, "max agent loop steps per trial (> 0)")
	fs.DurationVar(&o.Timeout, "timeout", 3*time.Minute, "per-trial timeout (> 0)")
	fs.BoolVar(&o.UpdateBaseline, "update-baseline", false, "explicitly append numeric result to evals/baselines.json")
	fs.StringVar(&o.SliceLabel, "slice", "", "optional slice label recorded with --update-baseline")
	fs.Usage = func() {
		_, _ = fmt.Fprintln(stdout, "Usage: task eval:agent -- [flags]")
		fs.SetOutput(stdout)
		fs.PrintDefaults()
		fs.SetOutput(stderr)
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return runnerOptions{}, true, nil
		}
		return runnerOptions{}, false, err
	}
	if fs.NArg() > 0 {
		return runnerOptions{}, false, fmt.Errorf("unexpected positional arguments %v (use flags like --case)", fs.Args())
	}
	if o.Thinking != "" && !isValidThinkingLevel(o.Thinking) {
		return runnerOptions{}, false, fmt.Errorf("invalid --thinking %q (allowed: %s)", o.Thinking, strings.Join(thinkingOrder, "|"))
	}
	if o.K < 1 || o.MaxSteps <= 0 || o.Timeout <= 0 || math.IsNaN(o.BudgetUSD) || math.IsInf(o.BudgetUSD, 0) || o.BudgetUSD <= 0 {
		return runnerOptions{}, false, errors.New("flags --k (>=1), --budget (>0), --max-steps (>0), and --timeout (>0) must be valid positive values")
	}
	return o, false, nil
}
