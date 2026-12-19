package reliability_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/wax0629/eri/internal/testkit"
	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
	"github.com/wax0629/eri/pkg/modules/reliability"
)

func wdOpenStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("store.Open() error: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func wdCreateSessionAndRun(t *testing.T, st *store.Store, title string) (store.Session, store.Run) {
	t.Helper()
	ctx := context.Background()
	sess, err := st.CreateSession(ctx, store.Session{Title: title})
	if err != nil {
		t.Fatalf("CreateSession(%q) error: %v", title, err)
	}
	run, err := st.CreateRun(ctx, store.Run{
		SessionID: sess.ID,
		Status:    store.RunStatusRunning,
		Epoch:     1,
	})
	if err != nil {
		t.Fatalf("CreateRun() error: %v", err)
	}
	return sess, run
}

type wdStepActionSpec struct {
	ToolName       string
	ResolvedTarget string
	ArgsJSON       string
	SideEffect     bool
	State          store.ActionState
	ResultSummary  string
	ErrorMessage   string
	ResultContent  string
	ResultIsError  bool
	ResultMetadata map[string]string
	EditDiffRef    string
}

func wdCommitStepActions(t *testing.T, st *store.Store, run *store.Run, stepNo int, specs ...wdStepActionSpec) {
	t.Helper()
	if err := wdTryCommitStepActions(st, run, stepNo, specs...); err != nil {
		t.Fatal(err)
	}
}

func wdTryCommitStepActions(st *store.Store, run *store.Run, stepNo int, specs ...wdStepActionSpec) error {
	ctx := context.Background()
	blocks := make([]model.ContentBlock, len(specs))
	actions := make([]store.Action, len(specs))
	for i, sp := range specs {
		toolUseID := fmt.Sprintf("tu_%s_%d_%d", run.ID, stepNo, i)
		args := sp.ArgsJSON
		if args == "" {
			args = "{}"
		}
		blocks[i] = testkit.ToolUseBlock(toolUseID, sp.ToolName, args)
		actions[i] = store.Action{
			ToolUseID:      toolUseID,
			ToolName:       sp.ToolName,
			ResolvedTarget: sp.ResolvedTarget,
			ArgsJSON:       json.RawMessage(args),
			SideEffect:     sp.SideEffect,
		}
	}

	_, committed, err := st.CommitAssistantStepActions(ctx, store.CommitStepActionsParams{
		RunID:         run.ID,
		ExpectedEpoch: run.Epoch,
		StepNo:        stepNo,
		Message: store.StoredMessage{
			Role:       model.RoleAssistant,
			Content:    blocks,
			StopReason: model.StopReasonToolUse,
		},
		Actions:    actions,
		UsageTotal: &run.UsageTotal,
	})
	if err != nil {
		return fmt.Errorf("CommitAssistantStepActions(step=%d): %w", stepNo, err)
	}

	for i, act := range committed {
		sp := specs[i]
		targetState := sp.State
		if targetState == "" {
			targetState = store.ActionStateAccepted
		}
		switch targetState {
		case store.ActionStatePending:
			continue
		case store.ActionStateRunning:
			if _, err := st.TransitionActionState(ctx, store.TransitionActionParams{
				ActionID:      act.ID,
				ExpectedEpoch: run.Epoch,
				ToState:       store.ActionStateRunning,
			}); err != nil {
				return fmt.Errorf("TransitionActionState(running): %w", err)
			}
			continue
		case store.ActionStateBlocked:
			if _, err := st.TransitionActionState(ctx, store.TransitionActionParams{
				ActionID:       act.ID,
				ExpectedEpoch:  run.Epoch,
				ToState:        store.ActionStateBlocked,
				ErrorMessage:   sp.ErrorMessage,
				ResultContent:  sp.ResultContent,
				ResultIsError:  true,
				ResultMetadata: sp.ResultMetadata,
			}); err != nil {
				return fmt.Errorf("TransitionActionState(BLOCKED): %w", err)
			}
		case store.ActionStateAccepted, store.ActionStateUnknown:
			if _, err := st.TransitionActionState(ctx, store.TransitionActionParams{
				ActionID:      act.ID,
				ExpectedEpoch: run.Epoch,
				ToState:       store.ActionStateRunning,
			}); err != nil {
				return fmt.Errorf("TransitionActionState(running): %w", err)
			}
			if _, err := st.TransitionActionState(ctx, store.TransitionActionParams{
				ActionID:       act.ID,
				ExpectedEpoch:  run.Epoch,
				ToState:        targetState,
				ResultSummary:  sp.ResultSummary,
				ErrorMessage:   sp.ErrorMessage,
				ResultContent:  sp.ResultContent,
				ResultIsError:  sp.ResultIsError,
				ResultMetadata: sp.ResultMetadata,
				EditDiffRef:    sp.EditDiffRef,
			}); err != nil {
				return fmt.Errorf("TransitionActionState(%s): %w", targetState, err)
			}
		default:
			return fmt.Errorf("unsupported action state %q in test helper", targetState)
		}
	}
	run.CurrentStep = stepNo
	return nil
}

func wdUsageWithCost(source model.PricingSource, costUSD float64) model.UsageSummary {
	summary := model.NewUsageSummary()
	// 1M uncached input tokens at rate = costUSD gives exact USD cost equal to costUSD.
	summary.Add(model.NewUsageRecord(
		model.UsagePurposeMain,
		testkit.UsageNoCache(1_000_000, 0, 0),
		testkit.Pricing(source, costUSD, 0, 0, 0),
	))
	return summary
}

func TestWatchdogConfigValidation(t *testing.T) {
	t.Parallel()

	st := wdOpenStore(t)

	badConfigs := []struct {
		name string
		cfg  reliability.WatchdogConfig
	}{
		{name: "nil store", cfg: reliability.WatchdogConfig{}},
		{name: "negative stall threshold", cfg: reliability.WatchdogConfig{Store: st, StallThreshold: -1}},
		{name: "stall threshold one", cfg: reliability.WatchdogConfig{Store: st, StallThreshold: 1}},
		{name: "negative post-correction threshold", cfg: reliability.WatchdogConfig{Store: st, PostCorrectionThreshold: -1}},
		{name: "negative max steps", cfg: reliability.WatchdogConfig{Store: st, MaxSteps: -2}},
		{name: "negative max budget", cfg: reliability.WatchdogConfig{Store: st, MaxBudgetUSD: -0.01}},
		{name: "NaN max budget", cfg: reliability.WatchdogConfig{Store: st, MaxBudgetUSD: math.NaN()}},
		{name: "+Inf max budget", cfg: reliability.WatchdogConfig{Store: st, MaxBudgetUSD: math.Inf(1)}},
		{name: "-Inf max budget", cfg: reliability.WatchdogConfig{Store: st, MaxBudgetUSD: math.Inf(-1)}},
		{name: "invalid unknown cost policy", cfg: reliability.WatchdogConfig{Store: st, UnknownCostPolicy: reliability.WatchdogUnknownCostPolicy("ignore")}},
	}
	for _, tc := range badConfigs {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := reliability.NewWatchdog(tc.cfg); !errors.Is(err, reliability.ErrInvalidWatchdogConfig) {
				t.Fatalf("NewWatchdog(%s) error = %v, want ErrInvalidWatchdogConfig", tc.name, err)
			}
		})
	}

	if !reliability.WatchdogUnknownCostHalt.IsValid() || !reliability.WatchdogUnknownCostWarn.IsValid() {
		t.Fatalf("built-in WatchdogUnknownCostPolicy constants must be valid")
	}
	if reliability.WatchdogUnknownCostPolicy("").IsValid() || reliability.WatchdogUnknownCostPolicy("allow").IsValid() {
		t.Fatalf("invalid WatchdogUnknownCostPolicy unexpectedly reported valid")
	}

	var nilWD *reliability.Watchdog
	if _, err := nilWD.BeforeStep(context.Background(), core.StepHookContext{}); !errors.Is(err, reliability.ErrInvalidWatchdogConfig) {
		t.Fatalf("nil Watchdog.BeforeStep error = %v, want ErrInvalidWatchdogConfig", err)
	}
	if dec, err := nilWD.BeforeRunEnd(context.Background(), core.RunEndHookContext{}); err != nil || dec.Kind != core.LoopDecisionProceed {
		t.Fatalf("nil Watchdog.BeforeRunEnd = (%+v, %v), want proceed/nil", dec, err)
	}
	if nilWD.TrackedRuns() != 0 {
		t.Fatalf("nil Watchdog.TrackedRuns() = %d, want 0", nilWD.TrackedRuns())
	}
	nilWD.ForgetRun("run_any")
	if err := nilWD.Close(context.Background()); err != nil {
		t.Fatalf("nil Watchdog.Close() error = %v", err)
	}

	wd, err := reliability.NewWatchdog(reliability.WatchdogConfig{Store: st})
	if err != nil {
		t.Fatalf("NewWatchdog() error: %v", err)
	}
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := wd.BeforeStep(canceledCtx, core.StepHookContext{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("BeforeStep(canceled) error = %v, want context.Canceled", err)
	}
	if _, err := wd.BeforeRunEnd(canceledCtx, core.RunEndHookContext{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("BeforeRunEnd(canceled) error = %v, want context.Canceled", err)
	}
}

func TestWatchdogLongProgressingTaskDoesNotFalseHalt(t *testing.T) {
	t.Parallel()

	t.Run("45_step_interleaved_edit_and_decreasing_test_failures", func(t *testing.T) {
		t.Parallel()

		st := wdOpenStore(t)
		sess, run := wdCreateSessionAndRun(t, st, "45-step repair")
		wd, err := reliability.NewWatchdog(reliability.WatchdogConfig{
			Store:          st,
			StallThreshold: 3,
		})
		if err != nil {
			t.Fatalf("NewWatchdog() error: %v", err)
		}

		ctx := context.Background()
		stepNo := 1
		// 15 cycles x 3 steps = 45 steps: run tests (decreasing failures) -> read file -> edit file.
		for cycle := 15; cycle >= 1; cycle-- {
			// Step A: same test command repeated, but failure count decreases and failing test changes.
			dec, err := wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: run, StepNo: stepNo})
			if err != nil || dec.Kind != core.LoopDecisionProceed {
				t.Fatalf("cycle %d test BeforeStep(step=%d) = (%+v, %v), want proceed", cycle, stepNo, dec, err)
			}
			wdCommitStepActions(t, st, &run, stepNo, wdStepActionSpec{
				ToolName:       "bash",
				ResolvedTarget: "bash:go test ./...",
				ArgsJSON:       `{"command":"go test ./..."}`,
				SideEffect:     true,
				ResultIsError:  true,
				ErrorMessage:   fmt.Sprintf("FAIL: %d tests failed (TestCase_%02d)", cycle, cycle),
				ResultContent:  fmt.Sprintf("status: failed\nexit_code: 1\nduration_ms: %d\n---\n--- FAIL: TestCase_%02d (0.%02ds)\nFAIL: %d tests remaining", 100+cycle, cycle, cycle, cycle),
				ResultMetadata: map[string]string{"exit_code": "1", "duration_ms": fmt.Sprintf("%d", 100+cycle)},
			})
			stepNo++

			// Step B: read the next failing module.
			dec, err = wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: run, StepNo: stepNo})
			if err != nil || dec.Kind != core.LoopDecisionProceed {
				t.Fatalf("cycle %d read BeforeStep(step=%d) = (%+v, %v), want proceed", cycle, stepNo, dec, err)
			}
			wdCommitStepActions(t, st, &run, stepNo, wdStepActionSpec{
				ToolName:       "read",
				ResolvedTarget: fmt.Sprintf("pkg/mod_%02d.go", cycle),
				ArgsJSON:       fmt.Sprintf(`{"path":"pkg/mod_%02d.go"}`, cycle),
				SideEffect:     false,
				ResultContent:  fmt.Sprintf("package mod%02d // buggy version", cycle),
			})
			stepNo++

			// Step C: edit a different file/location.
			dec, err = wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: run, StepNo: stepNo})
			if err != nil || dec.Kind != core.LoopDecisionProceed {
				t.Fatalf("cycle %d edit BeforeStep(step=%d) = (%+v, %v), want proceed", cycle, stepNo, dec, err)
			}
			wdCommitStepActions(t, st, &run, stepNo, wdStepActionSpec{
				ToolName:       "edit",
				ResolvedTarget: fmt.Sprintf("pkg/mod_%02d.go", cycle),
				ArgsJSON:       fmt.Sprintf(`{"path":"pkg/mod_%02d.go","old_text":"bug_%d","new_text":"fix_%d"}`, cycle, cycle, cycle),
				SideEffect:     true,
				ResultContent:  fmt.Sprintf("status: edited\ntarget: pkg/mod_%02d.go", cycle),
				EditDiffRef:    fmt.Sprintf("diff_%02d", cycle),
			})
			stepNo++
		}

		// Final step 46: verification check after all 45 steps still proceeds cleanly.
		dec, err := wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: run, StepNo: stepNo})
		if err != nil || dec.Kind != core.LoopDecisionProceed {
			t.Fatalf("final BeforeStep(step=%d) = (%+v, %v), want proceed", stepNo, dec, err)
		}
		if wd.TrackedRuns() != 1 {
			t.Fatalf("TrackedRuns() = %d, want 1 before BeforeRunEnd", wd.TrackedRuns())
		}
		endDec, err := wd.BeforeRunEnd(ctx, core.RunEndHookContext{Session: sess, Run: run, StepNo: stepNo})
		if err != nil || endDec.Kind != core.LoopDecisionProceed {
			t.Fatalf("BeforeRunEnd() = (%+v, %v), want proceed", endDec, err)
		}
		if wd.TrackedRuns() != 0 {
			t.Fatalf("TrackedRuns() = %d after BeforeRunEnd, want 0", wd.TrackedRuns())
		}
	})

	t.Run("42_consecutive_same_test_command_with_decreasing_failures", func(t *testing.T) {
		t.Parallel()

		st := wdOpenStore(t)
		sess, run := wdCreateSessionAndRun(t, st, "42-step same command decreasing failures")
		wd, err := reliability.NewWatchdog(reliability.WatchdogConfig{
			Store:          st,
			StallThreshold: 3,
		})
		if err != nil {
			t.Fatalf("NewWatchdog() error: %v", err)
		}

		ctx := context.Background()
		for step := 1; step <= 42; step++ {
			dec, err := wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: run, StepNo: step})
			if err != nil || dec.Kind != core.LoopDecisionProceed {
				t.Fatalf("step %d BeforeStep() = (%+v, %v), want proceed", step, dec, err)
			}
			remaining := 43 - step
			wdCommitStepActions(t, st, &run, step, wdStepActionSpec{
				ToolName:       "bash",
				ResolvedTarget: "bash:go test ./...",
				ArgsJSON:       `{"command":"go test ./..."}`,
				SideEffect:     true,
				ResultIsError:  true,
				ResultContent:  fmt.Sprintf("status: failed\nexit_code: 1\nduration_ms: 120\n---\nFAIL: %d tests failed", remaining),
				ResultMetadata: map[string]string{"exit_code": "1", "duration_ms": "120"},
			})
		}
		// Step 43 still sees decreasing error progress from step 42.
		if dec, err := wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: run, StepNo: 43}); err != nil || dec.Kind != core.LoopDecisionProceed {
			t.Fatalf("step 43 BeforeStep() = (%+v, %v), want proceed", dec, err)
		}
	})
}

func TestWatchdogTwoStageSoftCorrectionThenHalt(t *testing.T) {
	t.Parallel()

	st := wdOpenStore(t)
	sess, run := wdCreateSessionAndRun(t, st, "stall soft-correct then halt")
	run.UsageTotal = wdUsageWithCost(model.PricingSourceConfigured, 0.25)

	wd, err := reliability.NewWatchdog(reliability.WatchdogConfig{
		Store:                   st,
		StallThreshold:          3,
		PostCorrectionThreshold: 3,
		MaxSteps:                20,
		MaxBudgetUSD:            1.00,
	})
	if err != nil {
		t.Fatalf("NewWatchdog() error: %v", err)
	}

	ctx := context.Background()

	// Steps 1-2: legitimate completed progress on two different files.
	for step, path := range []string{"pkg/a.go", "pkg/b.go"} {
		stepNo := step + 1
		if dec, err := wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: run, StepNo: stepNo}); err != nil || dec.Kind != core.LoopDecisionProceed {
			t.Fatalf("progress step %d BeforeStep = (%+v, %v), want proceed", stepNo, dec, err)
		}
		wdCommitStepActions(t, st, &run, stepNo, wdStepActionSpec{
			ToolName:       "edit",
			ResolvedTarget: path,
			ArgsJSON:       fmt.Sprintf(`{"path":%q,"old_text":"old","new_text":"new"}`, path),
			SideEffect:     true,
			ResultContent:  "status: edited",
			EditDiffRef:    fmt.Sprintf("diff_%d", stepNo),
		})
	}

	// Steps 3-5: 3 consecutive identical failing test runs with volatile timing noise and different JSON formatting.
	stalledArgs := []string{
		`{"command": "go test ./pkg/auth", "cwd": "."}`,
		`{"cwd":".","command":"go test ./pkg/auth"}`,
		`{"command":"go test ./pkg/auth", "cwd":"."}`,
	}
	for i, args := range stalledArgs {
		stepNo := 3 + i
		dec, err := wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: run, StepNo: stepNo})
		if err != nil || dec.Kind != core.LoopDecisionProceed {
			t.Fatalf("stall buildup step %d BeforeStep = (%+v, %v), want proceed", stepNo, dec, err)
		}
		wdCommitStepActions(t, st, &run, stepNo, wdStepActionSpec{
			ToolName:       "bash",
			ResolvedTarget: "bash:go test ./pkg/auth",
			ArgsJSON:       args,
			SideEffect:     true,
			ResultIsError:  true,
			ResultContent: fmt.Sprintf(
				"status: failed\nexit_code: 1\nduration_ms: %d\n---\n2026-12-17T10:00:%02dZ --- FAIL: TestAuth (0.%02ds)\n    auth_test.go:18: expected 200, got 401\nFAIL\tpkg/auth\t0.14%ds",
				120+i*37, 10+i, 4+i, i,
			),
			ResultMetadata: map[string]string{"exit_code": "1", "duration_ms": fmt.Sprintf("%d", 120+i*37)},
		})
	}

	// BeforeStep(6): Stage 1 soft correction must fire with repeated action, recent error, MaxSteps & MaxBudgetUSD headroom.
	softDec, err := wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: run, StepNo: 6})
	if err != nil {
		t.Fatalf("BeforeStep(6) error: %v", err)
	}
	if softDec.Kind != core.LoopDecisionContinueWithPrompt {
		t.Fatalf("BeforeStep(6) kind = %q, want %q (decision=%+v)", softDec.Kind, core.LoopDecisionContinueWithPrompt, softDec)
	}
	for _, wantSubstr := range []string{
		"bash(bash:go test ./pkg/auth)",
		"auth_test.go:18: expected 200, got 401",
		"step 6/20 (15 remaining)",
		"spent $0.2500 / $1.0000 ($0.7500 remaining, status=exact)",
	} {
		if !strings.Contains(softDec.Prompt, wantSubstr) {
			t.Fatalf("soft-correction prompt missing %q:\n%s", wantSubstr, softDec.Prompt)
		}
	}

	// Steps 6-8: model ignores soft correction and keeps repeating the same failing test.
	for i := range 3 {
		stepNo := 6 + i
		if i > 0 {
			// Steps 7 and 8 are inside the 3-step post-correction window and should observe without re-prompting or premature halt.
			dec, err := wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: run, StepNo: stepNo})
			if err != nil || dec.Kind != core.LoopDecisionProceed {
				t.Fatalf("post-correction observe step %d BeforeStep = (%+v, %v), want proceed", stepNo, dec, err)
			}
		}
		wdCommitStepActions(t, st, &run, stepNo, wdStepActionSpec{
			ToolName:       "bash",
			ResolvedTarget: "bash:go test ./pkg/auth",
			ArgsJSON:       `{"command":"go test ./pkg/auth","cwd":"."}`,
			SideEffect:     true,
			ResultIsError:  true,
			ResultContent:  fmt.Sprintf("status: failed\nexit_code: 1\nduration_ms: %d\n---\n--- FAIL: TestAuth (0.05s)\n    auth_test.go:18: expected 200, got 401\nFAIL\tpkg/auth\t0.21%ds", 210+i, i),
			ResultMetadata: map[string]string{"exit_code": "1", "duration_ms": fmt.Sprintf("%d", 210+i)},
		})
	}

	// BeforeStep(9): Stage 2 circuit breaker must halt and report stall evidence + completed progress.
	haltDec, err := wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: run, StepNo: 9})
	if err != nil {
		t.Fatalf("BeforeStep(9) error: %v", err)
	}
	if haltDec.Kind != core.LoopDecisionHalt {
		t.Fatalf("BeforeStep(9) kind = %q, want %q (decision=%+v)", haltDec.Kind, core.LoopDecisionHalt, haltDec)
	}
	for _, wantSubstr := range []string{
		"watchdog circuit breaker",
		"bash(bash:go test ./pkg/auth)",
		"auth_test.go:18: expected 200, got 401",
		"edit(pkg/a.go)",
		"edit(pkg/b.go)",
	} {
		if !strings.Contains(haltDec.Reason, wantSubstr) {
			t.Fatalf("halt reason missing %q:\n%s", wantSubstr, haltDec.Reason)
		}
	}
	if wd.TrackedRuns() != 0 {
		t.Fatalf("TrackedRuns() = %d after halt, want 0 (state cleaned up)", wd.TrackedRuns())
	}
}

func TestWatchdogRecoveryAfterSoftCorrectionResetsCounters(t *testing.T) {
	t.Parallel()

	st := wdOpenStore(t)
	sess, run := wdCreateSessionAndRun(t, st, "recovery resets counters")
	wd, err := reliability.NewWatchdog(reliability.WatchdogConfig{
		Store:                   st,
		StallThreshold:          3,
		PostCorrectionThreshold: 2,
	})
	if err != nil {
		t.Fatalf("NewWatchdog() error: %v", err)
	}

	ctx := context.Background()
	// Steps 1-3: repeated failing bash triggers Stage 1 soft correction at BeforeStep(4).
	for step := 1; step <= 3; step++ {
		if dec, err := wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: run, StepNo: step}); err != nil || dec.Kind != core.LoopDecisionProceed {
			t.Fatalf("step %d BeforeStep = (%+v, %v), want proceed", step, dec, err)
		}
		wdCommitStepActions(t, st, &run, step, wdStepActionSpec{
			ToolName:       "bash",
			ResolvedTarget: "bash:go test ./...",
			ArgsJSON:       `{"command":"go test ./..."}`,
			SideEffect:     true,
			ResultIsError:  true,
			ErrorMessage:   "undefined: Foo",
			ResultContent:  "undefined: Foo",
		})
	}
	dec4, err := wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: run, StepNo: 4})
	if err != nil || dec4.Kind != core.LoopDecisionContinueWithPrompt {
		t.Fatalf("BeforeStep(4) = (%+v, %v), want continue_with_prompt", dec4, err)
	}

	// Step 4: model switches strategy and makes real progress by editing code.
	wdCommitStepActions(t, st, &run, 4, wdStepActionSpec{
		ToolName:       "edit",
		ResolvedTarget: "pkg/foo.go",
		ArgsJSON:       `{"path":"pkg/foo.go","old_text":"Bar","new_text":"Foo"}`,
		SideEffect:     true,
		ResultContent:  "status: edited",
		EditDiffRef:    "diff_fix_foo",
	})
	dec5, err := wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: run, StepNo: 5})
	if err != nil || dec5.Kind != core.LoopDecisionProceed {
		t.Fatalf("BeforeStep(5) after recovery = (%+v, %v), want proceed", dec5, err)
	}

	// Steps 5-7: a brand-new stall episode later in the Run must start from a clean slate
	// (Proceed on steps 6 & 7, then fresh Stage 1 soft correction on step 8, NOT premature Halt).
	for step := 5; step <= 7; step++ {
		if step > 5 {
			dec, err := wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: run, StepNo: step})
			if err != nil || dec.Kind != core.LoopDecisionProceed {
				t.Fatalf("new episode step %d BeforeStep = (%+v, %v), want proceed", step, dec, err)
			}
		}
		wdCommitStepActions(t, st, &run, step, wdStepActionSpec{
			ToolName:       "bash",
			ResolvedTarget: "bash:go vet ./...",
			ArgsJSON:       `{"command":"go vet ./..."}`,
			SideEffect:     true,
			ResultIsError:  true,
			ErrorMessage:   "vet: printf format mismatch",
			ResultContent:  "vet: printf format mismatch",
		})
	}
	dec8, err := wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: run, StepNo: 8})
	if err != nil || dec8.Kind != core.LoopDecisionContinueWithPrompt {
		t.Fatalf("BeforeStep(8) after fresh stall episode = (%+v, %v), want continue_with_prompt (not premature halt)", dec8, err)
	}
}

func TestWatchdogSameErrorTweakedArgsAndCycleDetection(t *testing.T) {
	t.Parallel()

	t.Run("same_error_signature_with_tweaked_args_halts_after_post_correction", func(t *testing.T) {
		t.Parallel()

		st := wdOpenStore(t)
		sess, run := wdCreateSessionAndRun(t, st, "same error tweaked args")
		wd, err := reliability.NewWatchdog(reliability.WatchdogConfig{
			Store:                   st,
			StallThreshold:          3,
			PostCorrectionThreshold: 1,
		})
		if err != nil {
			t.Fatalf("NewWatchdog() error: %v", err)
		}

		ctx := context.Background()
		for step := 1; step <= 3; step++ {
			if dec, err := wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: run, StepNo: step}); err != nil || dec.Kind != core.LoopDecisionProceed {
				t.Fatalf("step %d BeforeStep = (%+v, %v), want proceed", step, dec, err)
			}
			wdCommitStepActions(t, st, &run, step, wdStepActionSpec{
				ToolName:       "edit",
				ResolvedTarget: "pkg/a.go",
				ArgsJSON:       fmt.Sprintf(`{"path":"pkg/a.go","old_text":"attempt_%d","new_text":"fixed"}`, step),
				SideEffect:     true,
				ResultIsError:  true,
				ErrorMessage:   "old_text was not found in pkg/a.go",
				ResultContent:  "old_text was not found in pkg/a.go",
				ResultMetadata: map[string]string{"error_code": "match_not_found"},
			})
		}

		softDec, err := wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: run, StepNo: 4})
		if err != nil || softDec.Kind != core.LoopDecisionContinueWithPrompt {
			t.Fatalf("BeforeStep(4) = (%+v, %v), want continue_with_prompt", softDec, err)
		}
		if !strings.Contains(softDec.Prompt, "old_text was not found in pkg/a.go") {
			t.Fatalf("soft-correction prompt missing error excerpt: %s", softDec.Prompt)
		}

		// One more failed attempt with same error triggers halt because PostCorrectionThreshold=1.
		wdCommitStepActions(t, st, &run, 4, wdStepActionSpec{
			ToolName:       "edit",
			ResolvedTarget: "pkg/a.go",
			ArgsJSON:       `{"path":"pkg/a.go","old_text":"attempt_4","new_text":"fixed"}`,
			SideEffect:     true,
			ResultIsError:  true,
			ErrorMessage:   "old_text was not found in pkg/a.go",
			ResultContent:  "old_text was not found in pkg/a.go",
			ResultMetadata: map[string]string{"error_code": "match_not_found"},
		})
		haltDec, err := wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: run, StepNo: 5})
		if err != nil || haltDec.Kind != core.LoopDecisionHalt {
			t.Fatalf("BeforeStep(5) = (%+v, %v), want halt", haltDec, err)
		}
		if !strings.Contains(haltDec.Reason, "completed_progress=none") {
			t.Fatalf("halt reason should report completed_progress=none when no progress occurred: %s", haltDec.Reason)
		}
	})

	t.Run("alternating_ab_ab_no_progress_cycle", func(t *testing.T) {
		t.Parallel()

		st := wdOpenStore(t)
		sess, run := wdCreateSessionAndRun(t, st, "ab-ab cycle")
		wd, err := reliability.NewWatchdog(reliability.WatchdogConfig{
			Store:                   st,
			StallThreshold:          3,
			PostCorrectionThreshold: 2,
		})
		if err != nil {
			t.Fatalf("NewWatchdog() error: %v", err)
		}

		ctx := context.Background()
		readSpec := wdStepActionSpec{
			ToolName:       "read",
			ResolvedTarget: "pkg/a.go",
			ArgsJSON:       `{"path":"pkg/a.go"}`,
			SideEffect:     false,
			ResultContent:  "package a\nfunc broken() {}",
		}
		testSpec := wdStepActionSpec{
			ToolName:       "bash",
			ResolvedTarget: "bash:go test ./...",
			ArgsJSON:       `{"command":"go test ./..."}`,
			SideEffect:     true,
			ResultIsError:  true,
			ResultContent:  "FAIL: TestBroken",
		}

		// Steps 1-2: first time seeing read & test -> new.
		// Steps 3-5: repeating read -> test -> read with identical outcomes -> 3 consecutive no-progress steps.
		cycle := []wdStepActionSpec{readSpec, testSpec, readSpec, testSpec, readSpec}
		for i, sp := range cycle {
			stepNo := i + 1
			if dec, err := wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: run, StepNo: stepNo}); err != nil || dec.Kind != core.LoopDecisionProceed {
				t.Fatalf("step %d BeforeStep = (%+v, %v), want proceed", stepNo, dec, err)
			}
			wdCommitStepActions(t, st, &run, stepNo, sp)
		}

		dec6, err := wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: run, StepNo: 6})
		if err != nil || dec6.Kind != core.LoopDecisionContinueWithPrompt {
			t.Fatalf("BeforeStep(6) on A-B-A-B cycle = (%+v, %v), want continue_with_prompt", dec6, err)
		}
		if !strings.Contains(dec6.Prompt, "unchanged result") {
			t.Fatalf("prompt for unchanged read cycle should mention unchanged result: %s", dec6.Prompt)
		}
	})
}

func TestWatchdogExplicitMaxStepsAndMaxBudgetUSD(t *testing.T) {
	t.Parallel()

	t.Run("explicit_max_steps_halts_when_exceeded", func(t *testing.T) {
		t.Parallel()

		st := wdOpenStore(t)
		sess, run := wdCreateSessionAndRun(t, st, "max steps")
		wd, err := reliability.NewWatchdog(reliability.WatchdogConfig{
			Store:    st,
			MaxSteps: 3,
		})
		if err != nil {
			t.Fatalf("NewWatchdog() error: %v", err)
		}

		ctx := context.Background()
		for step := 1; step <= 3; step++ {
			dec, err := wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: run, StepNo: step})
			if err != nil || dec.Kind != core.LoopDecisionProceed {
				t.Fatalf("step %d BeforeStep = (%+v, %v), want proceed", step, dec, err)
			}
			wdCommitStepActions(t, st, &run, step, wdStepActionSpec{
				ToolName:       "read",
				ResolvedTarget: fmt.Sprintf("f%d.go", step),
				ArgsJSON:       fmt.Sprintf(`{"path":"f%d.go"}`, step),
				ResultContent:  fmt.Sprintf("content %d", step),
			})
		}

		haltDec, err := wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: run, StepNo: 4})
		if err != nil || haltDec.Kind != core.LoopDecisionHalt {
			t.Fatalf("BeforeStep(4) with MaxSteps=3 = (%+v, %v), want halt", haltDec, err)
		}
		if !strings.Contains(haltDec.Reason, "MaxSteps limit (3)") {
			t.Fatalf("halt reason missing MaxSteps limit details: %s", haltDec.Reason)
		}
		if wd.TrackedRuns() != 0 {
			t.Fatalf("TrackedRuns() = %d after MaxSteps halt, want 0", wd.TrackedRuns())
		}
	})

	t.Run("explicit_max_budget_halts_on_exact_and_estimated_cost", func(t *testing.T) {
		t.Parallel()

		st := wdOpenStore(t)
		sess, run := wdCreateSessionAndRun(t, st, "max budget")
		wd, err := reliability.NewWatchdog(reliability.WatchdogConfig{
			Store:        st,
			MaxBudgetUSD: 0.50,
		})
		if err != nil {
			t.Fatalf("NewWatchdog() error: %v", err)
		}

		ctx := context.Background()
		// Empty identity (0 calls): proceeds.
		if dec, err := wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: run, StepNo: 1}); err != nil || dec.Kind != core.LoopDecisionProceed {
			t.Fatalf("step 1 empty usage BeforeStep = (%+v, %v), want proceed", dec, err)
		}

		// Under exact budget: proceeds.
		run.UsageTotal = wdUsageWithCost(model.PricingSourceConfigured, 0.49)
		if dec, err := wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: run, StepNo: 2}); err != nil || dec.Kind != core.LoopDecisionProceed {
			t.Fatalf("step 2 $0.49 exact BeforeStep = (%+v, %v), want proceed", dec, err)
		}

		// At exact budget ($0.50 >= $0.50): halts.
		run.UsageTotal = wdUsageWithCost(model.PricingSourceConfigured, 0.50)
		decExact, err := wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: run, StepNo: 3})
		if err != nil || decExact.Kind != core.LoopDecisionHalt {
			t.Fatalf("step 3 $0.50 exact BeforeStep = (%+v, %v), want halt", decExact, err)
		}
		if !strings.Contains(decExact.Reason, "status=exact") || !strings.Contains(decExact.Reason, "$0.5000") {
			t.Fatalf("exact budget halt reason unexpected: %s", decExact.Reason)
		}

		// Estimated cost exceeding budget also halts.
		_, runEst := wdCreateSessionAndRun(t, st, "max budget estimated")
		runEst.UsageTotal = wdUsageWithCost(model.PricingSourceEstimated, 0.55)
		decEst, err := wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: runEst, StepNo: 2})
		if err != nil || decEst.Kind != core.LoopDecisionHalt {
			t.Fatalf("estimated $0.55 BeforeStep = (%+v, %v), want halt", decEst, err)
		}
		if !strings.Contains(decEst.Reason, "status=estimated") {
			t.Fatalf("estimated budget halt reason missing status=estimated: %s", decEst.Reason)
		}
	})
}

// TestWatchdogInvariant6UnknownCostNeverTreatedAsZero is the named regression test for
// Issue #5 §3.2 Invariant #6: when MaxBudgetUSD > 0 and Run.UsageTotal has CostStatusUnknown
// (CostUSD == nil), Watchdog must never silently treat unknown cost as $0.
func TestWatchdogInvariant6UnknownCostNeverTreatedAsZero(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	t.Run("default_halt_policy_refuses_to_treat_unknown_cost_as_zero", func(t *testing.T) {
		t.Parallel()

		st := wdOpenStore(t)
		sess, run := wdCreateSessionAndRun(t, st, "invariant 6 halt")
		// Record a model call whose pricing is missing -> Cost.Status=unknown, Cost.CostUSD=nil, KnownCostUSD=0.
		run.UsageTotal = model.NewUsageSummary()
		run.UsageTotal.Add(model.NewUsageRecord(
			model.UsagePurposeMain,
			testkit.UsageNoCache(50_000, 10_000, 0),
			nil,
		))
		if run.UsageTotal.Cost.Status != model.CostStatusUnknown || run.UsageTotal.Cost.CostUSD != nil {
			t.Fatalf("precondition failed: expected unknown nil cost, got %+v", run.UsageTotal.Cost)
		}

		wd, err := reliability.NewWatchdog(reliability.WatchdogConfig{
			Store:        st,
			MaxBudgetUSD: 1.00,
			// UnknownCostPolicy omitted -> defaults to WatchdogUnknownCostHalt.
		})
		if err != nil {
			t.Fatalf("NewWatchdog() error: %v", err)
		}

		dec, err := wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: run, StepNo: 2})
		if err != nil {
			t.Fatalf("BeforeStep() error: %v", err)
		}
		if dec.Kind != core.LoopDecisionHalt {
			t.Fatalf("BeforeStep() with unknown cost and MaxBudgetUSD=$1.00 = %+v, want halt (must NOT treat unknown as $0)", dec)
		}
		for _, want := range []string{"status=unknown", "cost_usd=null", "known_cost_usd=$0.0000", "unknown_cost_count=1"} {
			if !strings.Contains(dec.Reason, want) {
				t.Fatalf("halt reason missing %q: %s", want, dec.Reason)
			}
		}
	})

	t.Run("warn_policy_surfaces_limitation_and_still_halts_when_known_subtotal_exceeds_budget", func(t *testing.T) {
		t.Parallel()

		st := wdOpenStore(t)
		sess, run := wdCreateSessionAndRun(t, st, "invariant 6 warn")
		// Mixed calls: one known $0.20 call + one unknown call -> total Cost is unknown (nil), KnownCostUSD = $0.20.
		run.UsageTotal = wdUsageWithCost(model.PricingSourceConfigured, 0.20)
		run.UsageTotal.Add(model.NewUsageRecord(model.UsagePurposeMain, testkit.UsageNoCache(20_000, 5_000, 0), nil))

		wd, err := reliability.NewWatchdog(reliability.WatchdogConfig{
			Store:             st,
			MaxBudgetUSD:      1.00,
			UnknownCostPolicy: reliability.WatchdogUnknownCostWarn,
		})
		if err != nil {
			t.Fatalf("NewWatchdog() error: %v", err)
		}

		// Under known subtotal ($0.20 < $1.00): must NOT silently Proceed; must inject budget limitation notice.
		warnDec, err := wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: run, StepNo: 2})
		if err != nil {
			t.Fatalf("BeforeStep(warn) error: %v", err)
		}
		if warnDec.Kind != core.LoopDecisionContinueWithPrompt {
			t.Fatalf("BeforeStep(warn) kind = %q, want %q", warnDec.Kind, core.LoopDecisionContinueWithPrompt)
		}
		for _, want := range []string{"status=unknown", "cost_usd=null", "known_cost_usd=$0.2000", "unknown_cost_count=1", "NOT $0"} {
			if !strings.Contains(warnDec.Prompt, want) {
				t.Fatalf("warn prompt missing %q:\n%s", want, warnDec.Prompt)
			}
		}

		// Add another known $0.85 call so KnownCostUSD=$1.05 >= MaxBudgetUSD=$1.00 while Cost is still unknown.
		run.UsageTotal.Add(model.NewUsageRecord(
			model.UsagePurposeMain,
			testkit.UsageNoCache(1_000_000, 0, 0),
			testkit.Pricing(model.PricingSourceConfigured, 0.85, 0, 0, 0),
		))
		haltDec, err := wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: run, StepNo: 3})
		if err != nil {
			t.Fatalf("BeforeStep(known subtotal exceeded) error: %v", err)
		}
		if haltDec.Kind != core.LoopDecisionHalt {
			t.Fatalf("BeforeStep(known subtotal $1.05 >= $1.00) = %+v, want halt even under warn policy", haltDec)
		}
		if !strings.Contains(haltDec.Reason, "known cost subtotal $1.0500") {
			t.Fatalf("halt reason missing known subtotal details: %s", haltDec.Reason)
		}
	})

	t.Run("corrupted_non_finite_cost_never_treated_as_zero", func(t *testing.T) {
		t.Parallel()

		st := wdOpenStore(t)
		sess, run := wdCreateSessionAndRun(t, st, "invariant 6 corrupted")
		wd, err := reliability.NewWatchdog(reliability.WatchdogConfig{
			Store:             st,
			MaxBudgetUSD:      1.00,
			UnknownCostPolicy: reliability.WatchdogUnknownCostWarn,
		})
		if err != nil {
			t.Fatalf("NewWatchdog() error: %v", err)
		}

		nanVal := math.NaN()
		run.UsageTotal = model.UsageSummary{
			CallCount:    1,
			KnownCostUSD: nanVal,
			Cost:         model.Cost{CostUSD: &nanVal, Status: model.CostStatusExact},
		}
		dec, err := wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: run, StepNo: 2})
		if err != nil || dec.Kind != core.LoopDecisionHalt {
			t.Fatalf("BeforeStep(NaN cost) = (%+v, %v), want halt", dec, err)
		}
	})

	t.Run("no_budget_limit_allows_unknown_cost_without_false_warning", func(t *testing.T) {
		t.Parallel()

		st := wdOpenStore(t)
		sess, run := wdCreateSessionAndRun(t, st, "no budget unknown cost")
		run.UsageTotal = model.NewUsageSummary()
		run.UsageTotal.Add(model.NewUsageRecord(model.UsagePurposeMain, testkit.UsageNoCache(10_000, 1_000, 0), nil))

		wd, err := reliability.NewWatchdog(reliability.WatchdogConfig{Store: st})
		if err != nil {
			t.Fatalf("NewWatchdog() error: %v", err)
		}
		dec, err := wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: run, StepNo: 2})
		if err != nil || dec.Kind != core.LoopDecisionProceed {
			t.Fatalf("BeforeStep(MaxBudgetUSD=0, unknown cost) = (%+v, %v), want proceed", dec, err)
		}
	})
}

func TestWatchdogMemoryCleanupAndClose(t *testing.T) {
	t.Parallel()

	st := wdOpenStore(t)
	wd, err := reliability.NewWatchdog(reliability.WatchdogConfig{Store: st})
	if err != nil {
		t.Fatalf("NewWatchdog() error: %v", err)
	}

	ctx := context.Background()
	runs := make([]store.Run, 6)
	var sess store.Session
	for i := range runs {
		sess, runs[i] = wdCreateSessionAndRun(t, st, fmt.Sprintf("cleanup_%d", i))
		if _, err := wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: runs[i], StepNo: 1}); err != nil {
			t.Fatalf("BeforeStep(%d) error: %v", i, err)
		}
	}
	if got := wd.TrackedRuns(); got != 6 {
		t.Fatalf("TrackedRuns() = %d, want 6", got)
	}

	for i := range 3 {
		dec, err := wd.BeforeRunEnd(ctx, core.RunEndHookContext{Session: sess, Run: runs[i], StepNo: 1})
		if err != nil || dec.Kind != core.LoopDecisionProceed {
			t.Fatalf("BeforeRunEnd(%d) = (%+v, %v), want proceed", i, dec, err)
		}
	}
	if got := wd.TrackedRuns(); got != 3 {
		t.Fatalf("TrackedRuns() after 3 BeforeRunEnd = %d, want 3", got)
	}

	wd.ForgetRun(runs[3].ID)
	wd.ForgetRun("")
	if got := wd.TrackedRuns(); got != 2 {
		t.Fatalf("TrackedRuns() after ForgetRun = %d, want 2", got)
	}

	if err := wd.Close(ctx); err != nil {
		t.Fatalf("Close() error: %v", err)
	}
	if got := wd.TrackedRuns(); got != 0 {
		t.Fatalf("TrackedRuns() after Close = %d, want 0", got)
	}
}

func TestWatchdogConcurrentRunsRace(t *testing.T) {
	t.Parallel()

	st := wdOpenStore(t)
	wd, err := reliability.NewWatchdog(reliability.WatchdogConfig{
		Store:                   st,
		StallThreshold:          3,
		PostCorrectionThreshold: 2,
		MaxBudgetUSD:            5.00,
	})
	if err != nil {
		t.Fatalf("NewWatchdog() error: %v", err)
	}

	const workers = 16
	sessions := make([]store.Session, workers)
	runs := make([]store.Run, workers)
	for i := range workers {
		sessions[i], runs[i] = wdCreateSessionAndRun(t, st, fmt.Sprintf("concurrent_%d", i))
	}

	ctx := context.Background()
	start := make(chan struct{})
	var wg sync.WaitGroup
	errCh := make(chan error, workers)

	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			sess := sessions[idx]
			run := runs[idx]
			run.UsageTotal = wdUsageWithCost(model.PricingSourceConfigured, 0.10)

			if idx%2 == 0 {
				// Even workers: 8 progressing steps, zero false stalls, clean BeforeRunEnd.
				for step := 1; step <= 8; step++ {
					dec, err := wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: run, StepNo: step})
					if err != nil {
						errCh <- fmt.Errorf("worker %d step %d error: %w", idx, step, err)
						return
					}
					if dec.Kind != core.LoopDecisionProceed {
						errCh <- fmt.Errorf("worker %d step %d got %q, want proceed", idx, step, dec.Kind)
						return
					}
					if err := wdTryCommitStepActions(st, &run, step, wdStepActionSpec{
						ToolName:       "edit",
						ResolvedTarget: fmt.Sprintf("worker_%d_file_%d.go", idx, step),
						ArgsJSON:       fmt.Sprintf(`{"path":"worker_%d_file_%d.go","old_text":"a","new_text":"b"}`, idx, step),
						SideEffect:     true,
						ResultContent:  fmt.Sprintf("edited step %d", step),
						EditDiffRef:    fmt.Sprintf("diff_%d_%d", idx, step),
					}); err != nil {
						errCh <- fmt.Errorf("worker %d step %d commit error: %w", idx, step, err)
						return
					}
					_ = wd.TrackedRuns()
				}
				endDec, err := wd.BeforeRunEnd(ctx, core.RunEndHookContext{Session: sess, Run: run, StepNo: 8})
				if err != nil || endDec.Kind != core.LoopDecisionProceed {
					errCh <- fmt.Errorf("worker %d BeforeRunEnd = (%+v, %w)", idx, endDec, err)
					return
				}
				return
			}

			// Odd workers: 3 stalled steps -> soft correction at step 4 -> 2 more stalled steps -> halt at step 6.
			sawSoft := false
			sawHalt := false
			for step := 1; step <= 6; step++ {
				dec, err := wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: run, StepNo: step})
				if err != nil {
					errCh <- fmt.Errorf("stalled worker %d step %d error: %w", idx, step, err)
					return
				}
				switch step {
				case 4:
					if dec.Kind != core.LoopDecisionContinueWithPrompt {
						errCh <- fmt.Errorf("stalled worker %d step 4 kind = %q, want continue_with_prompt", idx, dec.Kind)
						return
					}
					sawSoft = true
				case 6:
					if dec.Kind != core.LoopDecisionHalt {
						errCh <- fmt.Errorf("stalled worker %d step 6 kind = %q, want halt", idx, dec.Kind)
						return
					}
					sawHalt = true
					continue
				default:
					if dec.Kind != core.LoopDecisionProceed {
						errCh <- fmt.Errorf("stalled worker %d step %d kind = %q, want proceed", idx, step, dec.Kind)
						return
					}
				}
				if err := wdTryCommitStepActions(st, &run, step, wdStepActionSpec{
					ToolName:       "bash",
					ResolvedTarget: fmt.Sprintf("bash:go test ./pkg/w%d", idx),
					ArgsJSON:       fmt.Sprintf(`{"command":"go test ./pkg/w%d"}`, idx),
					SideEffect:     true,
					ResultIsError:  true,
					ResultContent:  fmt.Sprintf("FAIL: worker %d stuck error", idx),
				}); err != nil {
					errCh <- fmt.Errorf("stalled worker %d step %d commit error: %w", idx, step, err)
					return
				}
			}
			if !sawSoft || !sawHalt {
				errCh <- fmt.Errorf("stalled worker %d sawSoft=%v sawHalt=%v", idx, sawSoft, sawHalt)
			}
		}(i)
	}

	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	if got := wd.TrackedRuns(); got != 0 {
		t.Fatalf("TrackedRuns() after all concurrent runs finished = %d, want 0", got)
	}
}

type wdFailingTool struct{}

func (wdFailingTool) Name() string        { return "probe" }
func (wdFailingTool) Description() string { return "test probe tool" }
func (wdFailingTool) Schema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"cmd":{"type":"string"}},"required":["cmd"]}`)
}
func (wdFailingTool) SideEffect() core.SideEffect { return core.SideEffectMutating }
func (wdFailingTool) Execute(_ context.Context, _ core.Call) (core.Result, error) {
	return core.Result{
		Output:  "probe failed: port 8080 refused",
		IsError: true,
	}, nil
}

type wdRecordingProvider struct {
	mu       sync.Mutex
	requests []*model.GenerateRequest
	calls    int
}

func (p *wdRecordingProvider) Name() string { return "wd-replay" }

func (p *wdRecordingProvider) Stream(ctx context.Context, req *model.GenerateRequest) (<-chan model.StreamEvent, error) {
	p.mu.Lock()
	p.calls++
	callNo := p.calls
	p.requests = append(p.requests, req.Clone())
	p.mu.Unlock()

	toolUse := testkit.ToolUseBlock(fmt.Sprintf("call_%d", callNo), "probe", `{"cmd":"check"}`)
	replay := model.NewReplayProvider([]model.ReplayTurn{{
		Events: []model.StreamEvent{
			{Type: model.StreamEventToolUseStart, ToolUseID: toolUse.ToolUseID, ToolName: toolUse.ToolName},
			{Type: model.StreamEventToolUseDelta, ToolUseID: toolUse.ToolUseID, Delta: string(toolUse.ToolInput)},
			{Type: model.StreamEventToolUseEnd, ToolUseID: toolUse.ToolUseID, ToolName: toolUse.ToolName, ToolInput: toolUse.ToolInput},
			{Type: model.StreamEventUsage, Usage: testkit.UsageNoCache(1000, 100, 0)},
			{Type: model.StreamEventDone, StopReason: model.StopReasonToolUse},
		},
	}})
	return replay.Stream(ctx, req)
}

func TestWatchdogCoreRuntimeLoopIntegration(t *testing.T) {
	t.Parallel()

	homeDir := t.TempDir()
	st, err := store.Open(filepath.Join(homeDir, "state.db"))
	if err != nil {
		t.Fatalf("store.Open() error: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	wd, err := reliability.NewWatchdog(reliability.WatchdogConfig{
		Store:                   st,
		StallThreshold:          3,
		PostCorrectionThreshold: 2,
		MaxSteps:                10,
	})
	if err != nil {
		t.Fatalf("NewWatchdog() error: %v", err)
	}

	spec := testkit.Spec("wd-replay", model.WireAPIOpenAICompletions, "test-model")
	spec.Pricing = testkit.Pricing(model.PricingSourceConfigured, 1.0, 0.1, 0.2, 2.0)
	prov := &wdRecordingProvider{}

	rt, err := core.New(
		core.WithHome(homeDir),
		core.WithStore(st),
		core.WithTools(wdFailingTool{}),
		core.WithLoopHooks(wd),
		core.WithProvider("wd-replay", prov),
		core.WithModelSpec("wd-replay/test-model", spec),
		core.WithDefaultModel("wd-replay/test-model"),
		core.WithMaxSteps(20),
	)
	if err != nil {
		t.Fatalf("core.New() error: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	ctx := context.Background()
	sess, err := st.CreateSession(ctx, store.Session{Title: "runtime watchdog integration", ActiveModel: "wd-replay/test-model"})
	if err != nil {
		t.Fatalf("CreateSession() error: %v", err)
	}
	if _, err := st.AppendMessage(ctx, store.StoredMessage{
		SessionID: sess.ID,
		Role:      model.RoleUser,
		Content:   []model.ContentBlock{testkit.TextBlock("run probe until healthy")},
	}); err != nil {
		t.Fatalf("AppendMessage() error: %v", err)
	}
	run, err := st.CreateRun(ctx, store.Run{SessionID: sess.ID, Status: store.RunStatusQueued})
	if err != nil {
		t.Fatalf("CreateRun() error: %v", err)
	}

	out, err := rt.ExecuteRun(ctx, run, core.RunExecOptions{})
	if err != nil {
		t.Fatalf("ExecuteRun() error: %v", err)
	}
	if out.Status != store.RunStatusFailed {
		t.Fatalf("ExecuteRun() status = %q, want %q (error=%q)", out.Status, store.RunStatusFailed, out.ErrorMessage)
	}
	if !strings.Contains(out.ErrorMessage, "watchdog circuit breaker") || !strings.Contains(out.ErrorMessage, "port 8080 refused") {
		t.Fatalf("ExecuteRun() ErrorMessage = %q, want watchdog circuit breaker reason", out.ErrorMessage)
	}

	// Verify Stage 1 injected ephemeral Layer 4 soft-correction prompt into step 4's GenerateRequest
	// without mutating persisted SQLite messages.
	prov.mu.Lock()
	reqs := append([]*model.GenerateRequest(nil), prov.requests...)
	prov.mu.Unlock()
	if len(reqs) != 5 {
		t.Fatalf("provider call count = %d, want 5 (3 stall + 2 post-correction before halt on step 6)", len(reqs))
	}
	step4LastMsg := reqs[3].Messages[len(reqs[3].Messages)-1]
	if step4LastMsg.Role != model.RoleUser || len(step4LastMsg.Content) == 0 || !strings.Contains(step4LastMsg.Content[0].Text, "[Watchdog Soft Correction]") {
		t.Fatalf("step 4 Layer 4 prompt missing Watchdog soft correction: %+v", step4LastMsg)
	}

	persistedMsgs, err := st.ListMessages(ctx, sess.ID)
	if err != nil {
		t.Fatalf("ListMessages() error: %v", err)
	}
	for _, m := range persistedMsgs {
		for _, blk := range m.Content {
			if strings.Contains(blk.Text, "[Watchdog Soft Correction]") {
				t.Fatalf("ephemeral Layer 4 soft correction leaked into persisted messages: %+v", m)
			}
		}
	}
	if wd.TrackedRuns() != 0 {
		t.Fatalf("TrackedRuns() = %d after runtime halt, want 0", wd.TrackedRuns())
	}
}

func TestWatchdogStallIgnoresPerActionDiffRefAndBlobHeader(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	t.Run("repeated_identical_write_with_per_action_edit_diff_ref", func(t *testing.T) {
		t.Parallel()

		st := wdOpenStore(t)
		sess, run := wdCreateSessionAndRun(t, st, "write diff ref stall")
		wd, err := reliability.NewWatchdog(reliability.WatchdogConfig{
			Store:                   st,
			StallThreshold:          3,
			PostCorrectionThreshold: 1,
		})
		if err != nil {
			t.Fatalf("NewWatchdog() error: %v", err)
		}

		for step := 1; step <= 3; step++ {
			if dec, err := wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: run, StepNo: step}); err != nil || dec.Kind != core.LoopDecisionProceed {
				t.Fatalf("step %d BeforeStep = (%+v, %v), want proceed", step, dec, err)
			}
			diffRef := fmt.Sprintf("act_%d", step)
			wdCommitStepActions(t, st, &run, step, wdStepActionSpec{
				ToolName:       "write",
				ResolvedTarget: "pkg/a.go",
				ArgsJSON:       `{"path":"pkg/a.go","content":"package a\n"}`,
				SideEffect:     true,
				EditDiffRef:    diffRef,
				ResultContent:  fmt.Sprintf("status: updated\ntarget: pkg/a.go\nbytes_written: 10\nedit_diff_ref: %s", diffRef),
				ResultMetadata: map[string]string{"target": "pkg/a.go", "edit_diff_ref": diffRef},
			})
		}

		softDec, err := wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: run, StepNo: 4})
		if err != nil || softDec.Kind != core.LoopDecisionContinueWithPrompt {
			t.Fatalf("BeforeStep(4) = (%+v, %v), want continue_with_prompt", softDec, err)
		}

		wdCommitStepActions(t, st, &run, 4, wdStepActionSpec{
			ToolName:       "write",
			ResolvedTarget: "pkg/a.go",
			ArgsJSON:       `{"path":"pkg/a.go","content":"package a\n"}`,
			SideEffect:     true,
			EditDiffRef:    "act_4",
			ResultContent:  "status: updated\ntarget: pkg/a.go\nbytes_written: 10\nedit_diff_ref: act_4",
			ResultMetadata: map[string]string{"target": "pkg/a.go", "edit_diff_ref": "act_4"},
		})

		haltDec, err := wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: run, StepNo: 5})
		if err != nil || haltDec.Kind != core.LoopDecisionHalt {
			t.Fatalf("BeforeStep(5) = (%+v, %v), want halt", haltDec, err)
		}
	})

	t.Run("alternating_edit_ab_ba_cycle_with_per_action_edit_diff_ref", func(t *testing.T) {
		t.Parallel()

		st := wdOpenStore(t)
		sess, run := wdCreateSessionAndRun(t, st, "edit flip-flop stall")
		wd, err := reliability.NewWatchdog(reliability.WatchdogConfig{
			Store:                   st,
			StallThreshold:          3,
			PostCorrectionThreshold: 1,
		})
		if err != nil {
			t.Fatalf("NewWatchdog() error: %v", err)
		}

		editSpec := func(step int, oldText, newText string) wdStepActionSpec {
			diffRef := fmt.Sprintf("act_%d", step)
			return wdStepActionSpec{
				ToolName:       "edit",
				ResolvedTarget: "pkg/a.go",
				ArgsJSON:       fmt.Sprintf(`{"path":"pkg/a.go","old_text":%q,"new_text":%q}`, oldText, newText),
				SideEffect:     true,
				EditDiffRef:    diffRef,
				ResultContent:  fmt.Sprintf("status: edited\ntarget: pkg/a.go\nedit_diff_ref: %s\n---\n-%s\n+%s", diffRef, oldText, newText),
				ResultMetadata: map[string]string{"target": "pkg/a.go", "edit_diff_ref": diffRef},
			}
		}

		// Steps 1-2: first time seeing A->B and B->A.
		// Steps 3-5: alternating A->B -> B->A -> A->B with fresh EditDiffRef each step.
		for step := 1; step <= 5; step++ {
			if dec, err := wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: run, StepNo: step}); err != nil || dec.Kind != core.LoopDecisionProceed {
				t.Fatalf("step %d BeforeStep = (%+v, %v), want proceed", step, dec, err)
			}
			if step%2 == 1 {
				wdCommitStepActions(t, st, &run, step, editSpec(step, "A", "B"))
			} else {
				wdCommitStepActions(t, st, &run, step, editSpec(step, "B", "A"))
			}
		}

		softDec, err := wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: run, StepNo: 6})
		if err != nil || softDec.Kind != core.LoopDecisionContinueWithPrompt {
			t.Fatalf("BeforeStep(6) = (%+v, %v), want continue_with_prompt", softDec, err)
		}

		wdCommitStepActions(t, st, &run, 6, editSpec(6, "B", "A"))
		haltDec, err := wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: run, StepNo: 7})
		if err != nil || haltDec.Kind != core.LoopDecisionHalt {
			t.Fatalf("BeforeStep(7) = (%+v, %v), want halt", haltDec, err)
		}
	})

	t.Run("large_output_bash_failure_with_per_action_blob_action_id_header", func(t *testing.T) {
		t.Parallel()

		st := wdOpenStore(t)
		sess, run := wdCreateSessionAndRun(t, st, "blob header stall")
		wd, err := reliability.NewWatchdog(reliability.WatchdogConfig{
			Store:                   st,
			StallThreshold:          3,
			PostCorrectionThreshold: 1,
		})
		if err != nil {
			t.Fatalf("NewWatchdog() error: %v", err)
		}

		commitBlobFail := func(step int) {
			blobID := fmt.Sprintf("act_%d", step)
			wdCommitStepActions(t, st, &run, step, wdStepActionSpec{
				ToolName:       "bash",
				ResolvedTarget: "bash:go test -v ./...",
				ArgsJSON:       `{"command":"go test -v ./..."}`,
				SideEffect:     true,
				ResultIsError:  true,
				ResultContent: fmt.Sprintf(
					"status: failed\nexit_code: 1\nduration_ms: %d\ntruncated: true\nblob_action_id: %s\n---\n--- FAIL: TestLargeSuite (0.%02ds)\n    suite_test.go:42: invariant mismatch",
					500+step*13, blobID, 10+step,
				),
				ResultMetadata: map[string]string{
					"exit_code":      "1",
					"duration_ms":    fmt.Sprintf("%d", 500+step*13),
					"truncated":      "true",
					"blob_action_id": blobID,
				},
			})
		}

		for step := 1; step <= 3; step++ {
			if dec, err := wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: run, StepNo: step}); err != nil || dec.Kind != core.LoopDecisionProceed {
				t.Fatalf("step %d BeforeStep = (%+v, %v), want proceed", step, dec, err)
			}
			commitBlobFail(step)
		}

		softDec, err := wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: run, StepNo: 4})
		if err != nil || softDec.Kind != core.LoopDecisionContinueWithPrompt {
			t.Fatalf("BeforeStep(4) = (%+v, %v), want continue_with_prompt", softDec, err)
		}

		commitBlobFail(4)
		haltDec, err := wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: run, StepNo: 5})
		if err != nil || haltDec.Kind != core.LoopDecisionHalt {
			t.Fatalf("BeforeStep(5) = (%+v, %v), want halt", haltDec, err)
		}
		if !strings.Contains(haltDec.Reason, "completed_progress=none") {
			t.Fatalf("halt reason must report completed_progress=none (not falsely count blob_action_id churn as progress): %s", haltDec.Reason)
		}
	})
}

func TestWatchdogDiagnosticReadDoesNotResetSoftCorrection(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	t.Run("single_read_during_soft_correction_keeps_stage2_armed", func(t *testing.T) {
		t.Parallel()

		st := wdOpenStore(t)
		sess, run := wdCreateSessionAndRun(t, st, "diagnostic read preserves soft correction")
		wd, err := reliability.NewWatchdog(reliability.WatchdogConfig{
			Store:                   st,
			StallThreshold:          3,
			PostCorrectionThreshold: 2,
		})
		if err != nil {
			t.Fatalf("NewWatchdog() error: %v", err)
		}

		failingBash := wdStepActionSpec{
			ToolName:       "bash",
			ResolvedTarget: "bash:go test ./pkg/auth",
			ArgsJSON:       `{"command":"go test ./pkg/auth"}`,
			SideEffect:     true,
			ResultIsError:  true,
			ResultContent:  "status: failed\nexit_code: 1\n---\nauth_test.go:18: expected 200, got 401",
			ResultMetadata: map[string]string{"exit_code": "1"},
		}

		for step := 1; step <= 3; step++ {
			if dec, err := wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: run, StepNo: step}); err != nil || dec.Kind != core.LoopDecisionProceed {
				t.Fatalf("step %d BeforeStep = (%+v, %v), want proceed", step, dec, err)
			}
			wdCommitStepActions(t, st, &run, step, failingBash)
		}

		softDec, err := wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: run, StepNo: 4})
		if err != nil || softDec.Kind != core.LoopDecisionContinueWithPrompt {
			t.Fatalf("BeforeStep(4) = (%+v, %v), want continue_with_prompt", softDec, err)
		}

		// Step 4: unseen read-only diagnosis should neither penalize nor reset softCorrected.
		wdCommitStepActions(t, st, &run, 4, wdStepActionSpec{
			ToolName:       "read",
			ResolvedTarget: "pkg/auth/auth.go",
			ArgsJSON:       `{"path":"pkg/auth/auth.go","offset":1,"limit":50}`,
			SideEffect:     false,
			State:          store.ActionStateAccepted,
			ResultContent:  "package auth\nfunc Check() int { return 401 }",
		})
		if dec5, err := wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: run, StepNo: 5}); err != nil || dec5.Kind != core.LoopDecisionProceed {
			t.Fatalf("BeforeStep(5) after diagnostic read = (%+v, %v), want proceed", dec5, err)
		}

		// Steps 5-6: repeating the same failing test must count toward PostCorrectionThreshold=2 and Halt on step 7.
		wdCommitStepActions(t, st, &run, 5, failingBash)
		if dec6, err := wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: run, StepNo: 6}); err != nil || dec6.Kind != core.LoopDecisionProceed {
			t.Fatalf("BeforeStep(6) = (%+v, %v), want proceed", dec6, err)
		}

		wdCommitStepActions(t, st, &run, 6, failingBash)
		haltDec, err := wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: run, StepNo: 7})
		if err != nil || haltDec.Kind != core.LoopDecisionHalt {
			t.Fatalf("BeforeStep(7) = (%+v, %v), want halt (must escalate to Stage 2, not loop Stage 1)", haltDec, err)
		}
	})

	t.Run("sustained_two_new_readonly_steps_clear_soft_correction_for_research_runs", func(t *testing.T) {
		t.Parallel()

		st := wdOpenStore(t)
		sess, run := wdCreateSessionAndRun(t, st, "sustained read-only pivot")
		wd, err := reliability.NewWatchdog(reliability.WatchdogConfig{
			Store:                   st,
			StallThreshold:          3,
			PostCorrectionThreshold: 1,
		})
		if err != nil {
			t.Fatalf("NewWatchdog() error: %v", err)
		}

		stuckRead := wdStepActionSpec{
			ToolName:       "read",
			ResolvedTarget: "pkg/a.go",
			ArgsJSON:       `{"path":"pkg/a.go"}`,
			SideEffect:     false,
			ResultContent:  "package a",
		}
		for step := 1; step <= 3; step++ {
			if dec, err := wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: run, StepNo: step}); err != nil || dec.Kind != core.LoopDecisionProceed {
				t.Fatalf("step %d BeforeStep = (%+v, %v), want proceed", step, dec, err)
			}
			wdCommitStepActions(t, st, &run, step, stuckRead)
		}
		if dec4, err := wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: run, StepNo: 4}); err != nil || dec4.Kind != core.LoopDecisionContinueWithPrompt {
			t.Fatalf("BeforeStep(4) = (%+v, %v), want continue_with_prompt", dec4, err)
		}

		// Two consecutive unseen read-only steps represent a genuine research pivot and clear softCorrected.
		wdCommitStepActions(t, st, &run, 4, wdStepActionSpec{
			ToolName:       "read",
			ResolvedTarget: "pkg/b.go",
			ArgsJSON:       `{"path":"pkg/b.go"}`,
			SideEffect:     false,
			ResultContent:  "package b",
		})
		if dec5, err := wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: run, StepNo: 5}); err != nil || dec5.Kind != core.LoopDecisionProceed {
			t.Fatalf("BeforeStep(5) = (%+v, %v), want proceed", dec5, err)
		}
		wdCommitStepActions(t, st, &run, 5, wdStepActionSpec{
			ToolName:       "read",
			ResolvedTarget: "pkg/c.go",
			ArgsJSON:       `{"path":"pkg/c.go"}`,
			SideEffect:     false,
			ResultContent:  "package c",
		})
		if dec6, err := wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: run, StepNo: 6}); err != nil || dec6.Kind != core.LoopDecisionProceed {
			t.Fatalf("BeforeStep(6) = (%+v, %v), want proceed", dec6, err)
		}

		// A brand-new stall episode later must get a fresh Stage 1 prompt, not immediate Halt.
		newStuck := wdStepActionSpec{
			ToolName:       "read",
			ResolvedTarget: "pkg/d.go",
			ArgsJSON:       `{"path":"pkg/d.go"}`,
			SideEffect:     false,
			ResultContent:  "package d",
		}
		for step := 6; step <= 8; step++ {
			if step > 6 {
				if dec, err := wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: run, StepNo: step}); err != nil || dec.Kind != core.LoopDecisionProceed {
					t.Fatalf("step %d BeforeStep = (%+v, %v), want proceed", step, dec, err)
				}
			}
			wdCommitStepActions(t, st, &run, step, newStuck)
		}
		if dec9, err := wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: run, StepNo: 9}); err != nil || dec9.Kind != core.LoopDecisionContinueWithPrompt {
			t.Fatalf("BeforeStep(9) = (%+v, %v), want continue_with_prompt", dec9, err)
		}
	})
}

func TestWatchdogBeforeRunEndContinuationPreservesStallState(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	t.Run("before_run_end_then_steer_or_hook_continuation_preserves_soft_correction", func(t *testing.T) {
		t.Parallel()

		st := wdOpenStore(t)
		sess, run := wdCreateSessionAndRun(t, st, "before_run_end continuation")
		wd, err := reliability.NewWatchdog(reliability.WatchdogConfig{
			Store:                   st,
			StallThreshold:          3,
			PostCorrectionThreshold: 1,
		})
		if err != nil {
			t.Fatalf("NewWatchdog() error: %v", err)
		}

		failingBash := wdStepActionSpec{
			ToolName:       "bash",
			ResolvedTarget: "bash:go test ./pkg/auth",
			ArgsJSON:       `{"command":"go test ./pkg/auth"}`,
			SideEffect:     true,
			ResultIsError:  true,
			ResultContent:  "FAIL: TestAuth",
		}

		for step := 1; step <= 3; step++ {
			if dec, err := wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: run, StepNo: step}); err != nil || dec.Kind != core.LoopDecisionProceed {
				t.Fatalf("step %d BeforeStep = (%+v, %v), want proceed", step, dec, err)
			}
			wdCommitStepActions(t, st, &run, step, failingBash)
		}

		softDec, err := wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: run, StepNo: 4})
		if err != nil || softDec.Kind != core.LoopDecisionContinueWithPrompt {
			t.Fatalf("BeforeStep(4) = (%+v, %v), want continue_with_prompt", softDec, err)
		}

		// Step 4 produces text-only stop (0 actions) and enters BeforeRunEnd; retired from active TrackedRuns.
		endDec, err := wd.BeforeRunEnd(ctx, core.RunEndHookContext{Session: sess, Run: run, StepNo: 4})
		if err != nil || endDec.Kind != core.LoopDecisionProceed {
			t.Fatalf("BeforeRunEnd(4) = (%+v, %v), want proceed", endDec, err)
		}
		if got := wd.TrackedRuns(); got != 0 {
			t.Fatalf("TrackedRuns() after BeforeRunEnd = %d, want 0", got)
		}

		// Boundary Steer or another LoopHook continues the same Run at Step 5.
		// BeforeStep(5) must NOT replay a stale soft-correction prompt after the zero-action Step 4.
		dec5, err := wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: run, StepNo: 5})
		if err != nil || dec5.Kind != core.LoopDecisionProceed {
			t.Fatalf("BeforeStep(5) after BeforeRunEnd continuation = (%+v, %v), want proceed", dec5, err)
		}
		if got := wd.TrackedRuns(); got != 1 {
			t.Fatalf("TrackedRuns() after continuation re-entry = %d, want 1", got)
		}

		// Step 5 repeats the same failing bash -> preserved softCorrected state must trigger Stage 2 Halt at Step 6.
		wdCommitStepActions(t, st, &run, 5, failingBash)
		haltDec, err := wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: run, StepNo: 6})
		if err != nil || haltDec.Kind != core.LoopDecisionHalt {
			t.Fatalf("BeforeStep(6) = (%+v, %v), want halt", haltDec, err)
		}
		if got := wd.TrackedRuns(); got != 0 {
			t.Fatalf("TrackedRuns() after halt = %d, want 0", got)
		}
	})

	t.Run("cold_rebuild_after_zero_action_step_does_not_replay_stale_soft_correction", func(t *testing.T) {
		t.Parallel()

		st := wdOpenStore(t)
		sess, run := wdCreateSessionAndRun(t, st, "cold rebuild zero action step")
		wd, err := reliability.NewWatchdog(reliability.WatchdogConfig{
			Store:                   st,
			StallThreshold:          3,
			PostCorrectionThreshold: 1,
		})
		if err != nil {
			t.Fatalf("NewWatchdog() error: %v", err)
		}

		failingBash := wdStepActionSpec{
			ToolName:       "bash",
			ResolvedTarget: "bash:go test ./pkg/auth",
			ArgsJSON:       `{"command":"go test ./pkg/auth"}`,
			SideEffect:     true,
			ResultIsError:  true,
			ResultContent:  "FAIL: TestAuth",
		}
		for step := 1; step <= 3; step++ {
			wdCommitStepActions(t, st, &run, step, failingBash)
		}
		// Simulate cold start / eviction right before Step 5 after a zero-action Step 4.
		wd.ForgetRun(run.ID)
		dec5, err := wd.BeforeStep(ctx, core.StepHookContext{Session: sess, Run: run, StepNo: 5})
		if err != nil || dec5.Kind != core.LoopDecisionProceed {
			t.Fatalf("BeforeStep(5) cold rebuild after zero-action Step 4 = (%+v, %v), want proceed", dec5, err)
		}
	})
}

type wdContextHookFunc func(context.Context, core.ContextHookInput) (core.ContextContribution, error)

func (f wdContextHookFunc) BuildContext(ctx context.Context, in core.ContextHookInput) (core.ContextContribution, error) {
	return f(ctx, in)
}

func TestWatchdog_PostContextCompactionBudgetGuardrails(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// $1.00 / 1M input -> 20,000 input tokens = $0.02 exact.
	pricing := testkit.Pricing(model.PricingSourceConfigured, 1.0, 0.1, 0.2, 2.0)
	spec := testkit.Spec("wd-replay", model.WireAPIOpenAICompletions, "test-model")
	spec.Pricing = pricing

	t.Run("halts_before_main_inference_when_compaction_exceeds_budget", func(t *testing.T) {
		t.Parallel()

		homeDir := t.TempDir()
		st, err := store.Open(filepath.Join(homeDir, "state.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })

		wd, err := reliability.NewWatchdog(reliability.WatchdogConfig{
			Store:        st,
			MaxBudgetUSD: 0.01,
		})
		if err != nil {
			t.Fatal(err)
		}

		compRec := model.NewUsageRecord(
			model.UsagePurposeCompaction,
			&model.Usage{UncachedInputTokens: 20000, OutputTokens: 0}, // $0.02 > $0.01 budget
			pricing,
		)
		replay := model.NewReplayProvider([]model.ReplayTurn{{
			Events: []model.StreamEvent{
				{Type: model.StreamEventTextDelta, Delta: "should never run"},
				{Type: model.StreamEventUsage, Usage: &model.Usage{UncachedInputTokens: 20000, OutputTokens: 0}},
				{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
			},
		}}, model.WithReplayName("wd-replay"))

		rt, err := core.New(
			core.WithHome(homeDir),
			core.WithStore(st),
			core.WithLoopHooks(wd),
			core.WithContextHooks(wdContextHookFunc(func(_ context.Context, _ core.ContextHookInput) (core.ContextContribution, error) {
				return core.ContextContribution{ExtraUsageRecords: []model.UsageRecord{compRec}}, nil
			})),
			core.WithProvider("*", replay),
			core.WithModelSpec("wd-replay/test-model", spec),
			core.WithDefaultModel("wd-replay/test-model"),
		)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rt.Close() }()

		sess, run := wdCreateSessionAndRun(t, st, "compaction exceeds budget")
		out, err := rt.ExecuteRun(ctx, run, core.RunExecOptions{})
		if err != nil {
			t.Fatalf("ExecuteRun: %v", err)
		}
		if out.Status != store.RunStatusFailed {
			t.Fatalf("status = %q, want failed (err=%q)", out.Status, out.ErrorMessage)
		}
		if !strings.Contains(out.ErrorMessage, "budget") {
			t.Fatalf("ErrorMessage = %q, want budget circuit-breaker reason", out.ErrorMessage)
		}
		if len(replay.Calls()) != 0 {
			t.Fatalf("main provider called %d times, want 0 after compaction exhausted budget", len(replay.Calls()))
		}
		if out.UsageTotal.CallCount != 1 || out.UsageTotal.Cost.CostUSD == nil ||
			math.IsNaN(*out.UsageTotal.Cost.CostUSD) || math.IsInf(*out.UsageTotal.Cost.CostUSD, 0) ||
			math.Abs(*out.UsageTotal.Cost.CostUSD-0.02) > 1e-9 {
			t.Fatalf("UsageTotal = %+v, want CallCount=1 finite CostUSD=0.02", out.UsageTotal)
		}
		_ = sess
	})

	t.Run("unknown_cost_policy_halt_and_warn_on_compaction_usage", func(t *testing.T) {
		t.Parallel()

		unknownCompRec := model.NewUsageRecord(
			model.UsagePurposeCompaction,
			&model.Usage{UncachedInputTokens: 5000, OutputTokens: 200},
			nil, // unknown pricing -> CostStatusUnknown
		)

		// 1. UnknownCostHalt must halt before main inference.
		homeHalt := t.TempDir()
		stHalt, err := store.Open(filepath.Join(homeHalt, "state.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = stHalt.Close() })
		wdHalt, err := reliability.NewWatchdog(reliability.WatchdogConfig{
			Store:             stHalt,
			MaxBudgetUSD:      1.00,
			UnknownCostPolicy: reliability.WatchdogUnknownCostHalt,
		})
		if err != nil {
			t.Fatal(err)
		}
		replayHalt := model.NewReplayProvider([]model.ReplayTurn{{
			Events: []model.StreamEvent{{Type: model.StreamEventTextDelta, Delta: "never"}, {Type: model.StreamEventDone, StopReason: model.StopReasonStop}},
		}}, model.WithReplayName("wd-replay"))
		rtHalt, err := core.New(
			core.WithHome(homeHalt),
			core.WithStore(stHalt),
			core.WithLoopHooks(wdHalt),
			core.WithContextHooks(wdContextHookFunc(func(_ context.Context, _ core.ContextHookInput) (core.ContextContribution, error) {
				return core.ContextContribution{ExtraUsageRecords: []model.UsageRecord{unknownCompRec}}, nil
			})),
			core.WithProvider("*", replayHalt),
			core.WithModelSpec("wd-replay/test-model", spec),
			core.WithDefaultModel("wd-replay/test-model"),
		)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rtHalt.Close() }()

		_, runHalt := wdCreateSessionAndRun(t, stHalt, "unknown halt")
		outHalt, err := rtHalt.ExecuteRun(ctx, runHalt, core.RunExecOptions{})
		if err != nil {
			t.Fatalf("ExecuteRun(halt): %v", err)
		}
		if outHalt.Status != store.RunStatusFailed || len(replayHalt.Calls()) != 0 {
			t.Fatalf("unknown halt = (status=%q, calls=%d), want (failed, 0)", outHalt.Status, len(replayHalt.Calls()))
		}

		// 2. UnknownCostWarn must inject a Layer 4 budget notice and allow main inference to proceed.
		homeWarn := t.TempDir()
		stWarn, err := store.Open(filepath.Join(homeWarn, "state.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = stWarn.Close() })
		wdWarn, err := reliability.NewWatchdog(reliability.WatchdogConfig{
			Store:             stWarn,
			MaxBudgetUSD:      1.00,
			UnknownCostPolicy: reliability.WatchdogUnknownCostWarn,
		})
		if err != nil {
			t.Fatal(err)
		}
		replayWarn := model.NewReplayProvider([]model.ReplayTurn{{
			Events: []model.StreamEvent{
				{Type: model.StreamEventTextDelta, Delta: "ok"},
				{Type: model.StreamEventUsage, Usage: &model.Usage{UncachedInputTokens: 1000, OutputTokens: 100}},
				{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
			},
		}}, model.WithReplayName("wd-replay"))
		rtWarn, err := core.New(
			core.WithHome(homeWarn),
			core.WithStore(stWarn),
			core.WithLoopHooks(wdWarn),
			core.WithContextHooks(wdContextHookFunc(func(_ context.Context, _ core.ContextHookInput) (core.ContextContribution, error) {
				return core.ContextContribution{ExtraUsageRecords: []model.UsageRecord{unknownCompRec}}, nil
			})),
			core.WithProvider("*", replayWarn),
			core.WithModelSpec("wd-replay/test-model", spec),
			core.WithDefaultModel("wd-replay/test-model"),
		)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rtWarn.Close() }()

		_, runWarn := wdCreateSessionAndRun(t, stWarn, "unknown warn")
		outWarn, err := rtWarn.ExecuteRun(ctx, runWarn, core.RunExecOptions{})
		if err != nil {
			t.Fatalf("ExecuteRun(warn): %v", err)
		}
		if outWarn.Status != store.RunStatusCompleted || len(replayWarn.Calls()) != 1 {
			t.Fatalf("unknown warn = (status=%q, calls=%d), want (completed, 1)", outWarn.Status, len(replayWarn.Calls()))
		}
		reqMsgs := replayWarn.Calls()[0].Request.Messages
		lastMsg := reqMsgs[len(reqMsgs)-1]
		if lastMsg.Role != model.RoleUser || len(lastMsg.Content) == 0 || !strings.Contains(lastMsg.Content[0].Text, "unknown") {
			t.Fatalf("expected Layer 4 unknown-cost warning injected into main request, got %+v", lastMsg)
		}
	})

	t.Run("deduplicates_and_merges_layer4_unknown_cost_warn_across_before_step_and_after_context", func(t *testing.T) {
		t.Parallel()

		homeDir := t.TempDir()
		st, err := store.Open(filepath.Join(homeDir, "state.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		wd, err := reliability.NewWatchdog(reliability.WatchdogConfig{
			Store:             st,
			MaxBudgetUSD:      1.00,
			UnknownCostPolicy: reliability.WatchdogUnknownCostWarn,
		})
		if err != nil {
			t.Fatal(err)
		}

		unknownCompRec := model.NewUsageRecord(
			model.UsagePurposeCompaction,
			&model.Usage{UncachedInputTokens: 5000, OutputTokens: 100},
			nil,
		)
		replay := model.NewReplayProvider([]model.ReplayTurn{{
			Events: []model.StreamEvent{
				{Type: model.StreamEventTextDelta, Delta: "ok"},
				{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
			},
		}}, model.WithReplayName("wd-replay"))
		rt, err := core.New(
			core.WithHome(homeDir),
			core.WithStore(st),
			core.WithLoopHooks(wd),
			core.WithContextHooks(wdContextHookFunc(func(_ context.Context, _ core.ContextHookInput) (core.ContextContribution, error) {
				return core.ContextContribution{
					Layer4Entries:     []string{"env snapshot"},
					ExtraUsageRecords: []model.UsageRecord{unknownCompRec},
				}, nil
			})),
			core.WithProvider("*", replay),
			core.WithModelSpec("wd-replay/test-model", spec),
			core.WithDefaultModel("wd-replay/test-model"),
		)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rt.Close() }()

		sess, run := wdCreateSessionAndRun(t, st, "dedup warn")
		if _, err := st.AppendMessage(ctx, store.StoredMessage{
			SessionID: sess.ID, Role: model.RoleUser,
			Content: []model.ContentBlock{testkit.TextBlock("hello")},
		}); err != nil {
			t.Fatal(err)
		}
		// Seed Run.UsageTotal with prior unknown cost so BOTH BeforeStep and AfterContextBuild
		// emit the WatchdogUnknownCostWarn notice on step 1.
		run.UsageTotal.Add(unknownCompRec)
		run, err = st.AcquireRunLease(ctx, run.ID, run.Epoch)
		if err != nil {
			t.Fatal(err)
		}
		run, err = st.UpdateRunProgress(ctx, run.ID, run.Epoch, 0, run.UsageTotal)
		if err != nil {
			t.Fatal(err)
		}

		out, err := rt.ExecuteRun(ctx, run, core.RunExecOptions{})
		if err != nil || out.Status != store.RunStatusCompleted {
			t.Fatalf("ExecuteRun = (%+v, %v), want completed", out, err)
		}
		if len(replay.Calls()) != 1 {
			t.Fatalf("calls = %d, want 1", len(replay.Calls()))
		}
		req := replay.Calls()[0].Request
		// Expect exactly 2 messages: [Layer 3 "hello", single merged Layer 4 user message].
		if len(req.Messages) != 2 {
			t.Fatalf("messages count = %d, want 2 (no split second Layer 4 message): %+v", len(req.Messages), req.Messages)
		}
		layer4Text := req.Messages[1].Content[0].Text
		if !strings.Contains(layer4Text, "env snapshot") {
			t.Fatalf("Layer 4 missing env snapshot: %q", layer4Text)
		}
		if got := strings.Count(layer4Text, "[Watchdog Budget Notice]"); got != 1 {
			t.Fatalf("Watchdog Budget Notice count = %d, want 1 (deduplicated); text=%q", got, layer4Text)
		}
	})
}
