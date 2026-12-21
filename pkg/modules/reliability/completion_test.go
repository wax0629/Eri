package reliability_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/wax0629/eri/internal/testkit"
	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
	"github.com/wax0629/eri/pkg/modules/reliability"
)

type compTestTool struct {
	name       string
	sideEffect core.SideEffect
	calls      atomic.Int32
	execFn     func(context.Context, core.Call) (core.Result, error)
}

func (t *compTestTool) Name() string                { return t.name }
func (t *compTestTool) Description() string         { return t.name }
func (t *compTestTool) Schema() json.RawMessage     { return json.RawMessage(`{"type":"object"}`) }
func (t *compTestTool) SideEffect() core.SideEffect { return t.sideEffect }
func (t *compTestTool) Execute(ctx context.Context, call core.Call) (core.Result, error) {
	t.calls.Add(1)
	if t.execFn != nil {
		return t.execFn(ctx, call)
	}
	return core.Result{Output: t.name + "-ok"}, nil
}

func openTestStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("store.Close: %v", err)
		}
	})
	return st
}

func seedSessionAndRun(t *testing.T, st *store.Store) (store.Session, store.Run) {
	t.Helper()
	ctx := context.Background()
	sess, err := st.CreateSession(ctx, store.Session{Title: "completion-test"})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	run, err := st.CreateRun(ctx, store.Run{SessionID: sess.ID, Status: store.RunStatusRunning})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	return sess, run
}

type actionSeed struct {
	StepNo         int
	ToolName       string
	ResolvedTarget string
	ArgsJSON       string
	SideEffect     bool
	State          store.ActionState
	ResultIsError  bool
	ErrorMessage   string
	ResultSummary  string
	ResultContent  string
}

func commitSeedActions(t *testing.T, st *store.Store, run store.Run, seeds ...actionSeed) {
	t.Helper()
	ctx := context.Background()
	byStep := make(map[int][]actionSeed)
	var stepOrder []int
	for _, s := range seeds {
		if _, exists := byStep[s.StepNo]; !exists {
			stepOrder = append(stepOrder, s.StepNo)
		}
		byStep[s.StepNo] = append(byStep[s.StepNo], s)
	}

	for _, stepNo := range stepOrder {
		stepSeeds := byStep[stepNo]
		actions := make([]store.Action, 0, len(stepSeeds))
		blocks := make([]model.ContentBlock, 0, len(stepSeeds))
		for idx, s := range stepSeeds {
			toolUseID := fmt.Sprintf("tu_s%d_%d", stepNo, idx)
			args := s.ArgsJSON
			if args == "" {
				args = `{}`
			}
			actions = append(actions, store.Action{
				ToolUseID:      toolUseID,
				ToolName:       s.ToolName,
				ResolvedTarget: s.ResolvedTarget,
				ArgsJSON:       json.RawMessage(args),
				SideEffect:     s.SideEffect,
			})
			blocks = append(blocks, testkit.ToolUseBlock(toolUseID, s.ToolName, args))
		}
		_, committed, err := st.CommitAssistantStepActions(ctx, store.CommitStepActionsParams{
			RunID:         run.ID,
			ExpectedEpoch: run.Epoch,
			StepNo:        stepNo,
			Message: store.StoredMessage{
				Role:       model.RoleAssistant,
				StopReason: model.StopReasonToolUse,
				Content:    blocks,
			},
			Actions: actions,
		})
		if err != nil {
			t.Fatalf("CommitAssistantStepActions(step=%d): %v", stepNo, err)
		}
		for i, act := range committed {
			s := stepSeeds[i]
			switch s.State {
			case "", store.ActionStatePending:
				continue
			case store.ActionStateBlocked:
				if _, err := st.TransitionActionState(ctx, store.TransitionActionParams{
					ActionID:      act.ID,
					ExpectedEpoch: run.Epoch,
					ToState:       store.ActionStateBlocked,
					ErrorMessage:  s.ErrorMessage,
					ResultSummary: s.ResultSummary,
					ResultContent: s.ResultContent,
					ResultIsError: true,
				}); err != nil {
					t.Fatalf("TransitionActionState(BLOCKED): %v", err)
				}
			case store.ActionStateAccepted, store.ActionStateUnknown:
				if _, err := st.TransitionActionState(ctx, store.TransitionActionParams{
					ActionID:      act.ID,
					ExpectedEpoch: run.Epoch,
					ToState:       store.ActionStateRunning,
				}); err != nil {
					t.Fatalf("TransitionActionState(running): %v", err)
				}
				if _, err := st.TransitionActionState(ctx, store.TransitionActionParams{
					ActionID:      act.ID,
					ExpectedEpoch: run.Epoch,
					ToState:       s.State,
					ErrorMessage:  s.ErrorMessage,
					ResultSummary: s.ResultSummary,
					ResultContent: s.ResultContent,
					ResultIsError: s.ResultIsError,
				}); err != nil {
					t.Fatalf("TransitionActionState(%s): %v", s.State, err)
				}
			case store.ActionStateRunning:
				if _, err := st.TransitionActionState(ctx, store.TransitionActionParams{
					ActionID:      act.ID,
					ExpectedEpoch: run.Epoch,
					ToState:       store.ActionStateRunning,
				}); err != nil {
					t.Fatalf("TransitionActionState(running): %v", err)
				}
			}
		}
	}
}

func makeEndCtx(sess store.Session, run store.Run, stepNo, maxSteps int, text string) core.RunEndHookContext {
	var blocks []model.ContentBlock
	if text != "" {
		blocks = append(blocks, testkit.TextBlock(text))
	}
	return core.RunEndHookContext{
		Session:  sess,
		Run:      run,
		StepNo:   stepNo,
		MaxSteps: maxSteps,
		LastMessage: model.Message{
			Role:       model.RoleAssistant,
			StopReason: model.StopReasonStop,
			Content:    blocks,
		},
	}
}

func turnEvents(stop model.StopReason, blocks ...model.ContentBlock) model.ReplayTurn {
	var evs []model.StreamEvent
	for _, b := range blocks {
		switch b.Type {
		case model.BlockTypeText:
			evs = append(evs, model.StreamEvent{Type: model.StreamEventTextDelta, Delta: b.Text})
		case model.BlockTypeToolUse:
			evs = append(evs, model.StreamEvent{
				Type: model.StreamEventToolUseStart, ToolUseID: b.ToolUseID, ToolName: b.ToolName,
			})
			evs = append(evs, model.StreamEvent{
				Type: model.StreamEventToolUseEnd, ToolUseID: b.ToolUseID, ToolName: b.ToolName, ToolInput: b.ToolInput,
			})
		}
	}
	evs = append(evs, model.StreamEvent{Type: model.StreamEventDone, StopReason: stop})
	return model.ReplayTurn{Events: evs}
}

func TestNewCompletionChecker_ConfigValidationAndTypes(t *testing.T) {
	t.Parallel()
	st := openTestStore(t)

	cases := []struct {
		name    string
		cfg     reliability.CompletionConfig
		wantErr error
	}{
		{
			name:    "nil_store_rejected",
			cfg:     reliability.CompletionConfig{},
			wantErr: store.ErrInvalidInput,
		},
		{
			name:    "negative_max_checks_rejected",
			cfg:     reliability.CompletionConfig{Store: st, MaxChecks: -1},
			wantErr: store.ErrInvalidInput,
		},
		{
			name:    "negative_recent_steps_rejected",
			cfg:     reliability.CompletionConfig{Store: st, RecentSteps: -2},
			wantErr: store.ErrInvalidInput,
		},
		{
			name:    "negative_max_tracked_runs_rejected",
			cfg:     reliability.CompletionConfig{Store: st, MaxTrackedRuns: -3},
			wantErr: store.ErrInvalidInput,
		},
		{
			name: "valid_defaults",
			cfg:  reliability.CompletionConfig{Store: st},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			checker, err := reliability.NewCompletionChecker(tc.cfg)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("NewCompletionChecker err = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("NewCompletionChecker unexpected err: %v", err)
			}
			dec, err := checker.BeforeStep(context.Background(), core.StepHookContext{StepNo: 1, MaxSteps: 10})
			if err != nil {
				t.Fatalf("BeforeStep err: %v", err)
			}
			if dec.Kind != core.LoopDecisionProceed {
				t.Fatalf("BeforeStep decision = %q, want %q", dec.Kind, core.LoopDecisionProceed)
			}
		})
	}

	for _, kind := range []reliability.CompletionGapKind{
		reliability.CompletionGapRunningTask,
		reliability.CompletionGapUnresolvedActionError,
		reliability.CompletionGapUnfinishedText,
	} {
		if !kind.IsValid() {
			t.Fatalf("expected %q to be valid", kind)
		}
	}
	if reliability.CompletionGapKind("bogus").IsValid() {
		t.Fatal("expected bogus CompletionGapKind to be invalid")
	}

	testkit.AssertJSONRoundtrip(t, reliability.CompletionCheckResult{
		RunID:       "run_1",
		StepNo:      2,
		Fingerprint: "abc",
		CheckCount:  1,
		MaxChecks:   2,
		Gaps: []reliability.CompletionGap{{
			Kind:     reliability.CompletionGapRunningTask,
			Key:      "task:tsk_1",
			Summary:  "task still running",
			Evidence: `command="go test ./..."`,
		}},
	})
}

func TestCompletionChecker_RunningTasksAndDaemonFiltering(t *testing.T) {
	t.Parallel()
	st := openTestStore(t)
	sess, run := seedSessionAndRun(t, st)

	t.Run("non_daemon_running_task_triggers_continue_with_prompt", func(t *testing.T) {
		inspector := reliability.RunningTaskInspectorFunc(func(_ context.Context, sessionID, runID string) ([]reliability.RunningTask, error) {
			if sessionID != sess.ID || runID != run.ID {
				t.Fatalf("inspector called with (%q, %q), want (%q, %q)", sessionID, runID, sess.ID, run.ID)
			}
			return []reliability.RunningTask{
				{TaskID: "tsk_test", SessionID: sess.ID, RunID: run.ID, Command: "go test ./...", Daemon: false},
			}, nil
		})
		checker, err := reliability.NewCompletionChecker(reliability.CompletionConfig{
			Store: st,
			Tasks: inspector,
		})
		if err != nil {
			t.Fatal(err)
		}

		res, dec, err := checker.Check(context.Background(), makeEndCtx(sess, run, 2, 10, "All done."))
		if err != nil {
			t.Fatalf("Check err: %v", err)
		}
		if dec.Kind != core.LoopDecisionContinueWithPrompt {
			t.Fatalf("decision = %q, want %q", dec.Kind, core.LoopDecisionContinueWithPrompt)
		}
		if res.AllowedToEnd || res.CheckCount != 1 || len(res.Gaps) != 1 {
			t.Fatalf("unexpected result: %+v", res)
		}
		if res.Gaps[0].Kind != reliability.CompletionGapRunningTask {
			t.Fatalf("gap kind = %q, want %q", res.Gaps[0].Kind, reliability.CompletionGapRunningTask)
		}
		if !strings.Contains(dec.Prompt, "tsk_test") || !strings.Contains(dec.Prompt, "go test ./...") {
			t.Fatalf("prompt missing task evidence: %q", dec.Prompt)
		}
	})

	t.Run("daemon_true_and_other_run_tasks_do_not_block_completion", func(t *testing.T) {
		inspector := reliability.RunningTaskInspectorFunc(func(_ context.Context, _, _ string) ([]reliability.RunningTask, error) {
			return []reliability.RunningTask{
				{TaskID: "tsk_dev_server", SessionID: sess.ID, RunID: run.ID, Command: "npm run dev", Daemon: true},
				{TaskID: "tsk_other_run", SessionID: sess.ID, RunID: "run_other", Command: "go test ./...", Daemon: false},
				{TaskID: "tsk_other_sess", SessionID: "sess_other", RunID: "", Command: "make build", Daemon: false},
			}, nil
		})
		checker, err := reliability.NewCompletionChecker(reliability.CompletionConfig{
			Store: st,
			Tasks: inspector,
		})
		if err != nil {
			t.Fatal(err)
		}

		res, dec, err := checker.Check(context.Background(), makeEndCtx(sess, run, 2, 10, "Dev server started and verified."))
		if err != nil {
			t.Fatalf("Check err: %v", err)
		}
		if dec.Kind != core.LoopDecisionProceed || !res.AllowedToEnd || res.ConvergeReason != "no_gaps" {
			t.Fatalf("expected daemon/foreign tasks to pass cleanly, got dec=%+v res=%+v", dec, res)
		}
	})

	t.Run("inspector_error_propagates", func(t *testing.T) {
		wantErr := errors.New("process manager unavailable")
		checker, err := reliability.NewCompletionChecker(reliability.CompletionConfig{
			Store: st,
			Tasks: reliability.RunningTaskInspectorFunc(func(_ context.Context, _, _ string) ([]reliability.RunningTask, error) {
				return nil, wantErr
			}),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := checker.BeforeRunEnd(context.Background(), makeEndCtx(sess, run, 2, 10, "Done.")); !errors.Is(err, wantErr) {
			t.Fatalf("BeforeRunEnd err = %v, want %v", err, wantErr)
		}
	})
}

func TestCompletionChecker_ActionErrorsAndResolution(t *testing.T) {
	t.Parallel()

	t.Run("unresolved_bash_error_after_only_edit_triggers_continue", func(t *testing.T) {
		st := openTestStore(t)
		sess, run := seedSessionAndRun(t, st)
		commitSeedActions(t, st, run,
			actionSeed{StepNo: 1, ToolName: "bash", ArgsJSON: `{"command":"go test ./..."}`, SideEffect: true, State: store.ActionStateAccepted, ResultIsError: true, ErrorMessage: "exit status 1: FAIL TestFoo"},
			actionSeed{StepNo: 2, ToolName: "edit", ResolvedTarget: "/repo/foo.go", SideEffect: true, State: store.ActionStateAccepted, ResultIsError: false},
		)

		checker, err := reliability.NewCompletionChecker(reliability.CompletionConfig{Store: st})
		if err != nil {
			t.Fatal(err)
		}
		res, dec, err := checker.Check(context.Background(), makeEndCtx(sess, run, 3, 10, "Fixed foo.go."))
		if err != nil {
			t.Fatal(err)
		}
		if dec.Kind != core.LoopDecisionContinueWithPrompt {
			t.Fatalf("decision = %q, want %q", dec.Kind, core.LoopDecisionContinueWithPrompt)
		}
		if len(res.Gaps) != 1 || res.Gaps[0].Kind != reliability.CompletionGapUnresolvedActionError {
			t.Fatalf("unexpected gaps: %+v", res.Gaps)
		}
		if !strings.Contains(dec.Prompt, "bash") || !strings.Contains(dec.Prompt, "FAIL TestFoo") {
			t.Fatalf("prompt missing error evidence: %q", dec.Prompt)
		}
	})

	t.Run("subsequent_successful_bash_resolves_prior_failure", func(t *testing.T) {
		st := openTestStore(t)
		sess, run := seedSessionAndRun(t, st)
		commitSeedActions(t, st, run,
			actionSeed{StepNo: 1, ToolName: "bash", SideEffect: true, State: store.ActionStateAccepted, ResultIsError: true, ErrorMessage: "exit status 1"},
			actionSeed{StepNo: 2, ToolName: "edit", ResolvedTarget: "/repo/foo.go", SideEffect: true, State: store.ActionStateAccepted, ResultIsError: false},
			actionSeed{StepNo: 3, ToolName: "bash", SideEffect: true, State: store.ActionStateAccepted, ResultIsError: false},
		)

		checker, err := reliability.NewCompletionChecker(reliability.CompletionConfig{Store: st})
		if err != nil {
			t.Fatal(err)
		}
		dec, err := checker.BeforeRunEnd(context.Background(), makeEndCtx(sess, run, 4, 10, "All tests now pass."))
		if err != nil {
			t.Fatal(err)
		}
		if dec.Kind != core.LoopDecisionProceed {
			t.Fatalf("decision = %q, want %q", dec.Kind, core.LoopDecisionProceed)
		}
	})

	t.Run("file_mutation_resolution_is_target_scoped", func(t *testing.T) {
		st := openTestStore(t)
		sess, run := seedSessionAndRun(t, st)
		commitSeedActions(t, st, run,
			actionSeed{StepNo: 1, ToolName: "edit", ResolvedTarget: "/repo/a.go", SideEffect: true, State: store.ActionStateAccepted, ResultIsError: true, ErrorMessage: "anchor not found in a.go"},
			actionSeed{StepNo: 1, ToolName: "edit", ResolvedTarget: "/repo/b.go", SideEffect: true, State: store.ActionStateAccepted, ResultIsError: true, ErrorMessage: "anchor not found in b.go"},
			actionSeed{StepNo: 2, ToolName: "write", ResolvedTarget: "/repo/a.go", SideEffect: true, State: store.ActionStateAccepted, ResultIsError: false},
		)

		checker, err := reliability.NewCompletionChecker(reliability.CompletionConfig{Store: st})
		if err != nil {
			t.Fatal(err)
		}
		res, dec, err := checker.Check(context.Background(), makeEndCtx(sess, run, 3, 10, "Updated files."))
		if err != nil {
			t.Fatal(err)
		}
		if dec.Kind != core.LoopDecisionContinueWithPrompt {
			t.Fatalf("decision = %q, want %q", dec.Kind, core.LoopDecisionContinueWithPrompt)
		}
		if len(res.Gaps) != 1 || !strings.Contains(res.Gaps[0].Summary, "/repo/b.go") {
			t.Fatalf("expected only /repo/b.go unresolved, got %+v", res.Gaps)
		}
	})

	t.Run("old_errors_outside_recent_steps_and_blocked_or_unknown_do_not_trigger", func(t *testing.T) {
		st := openTestStore(t)
		sess, run := seedSessionAndRun(t, st)
		commitSeedActions(t, st, run,
			// Step 1 error falls outside RecentSteps=2 once step 4 completes.
			actionSeed{StepNo: 1, ToolName: "bash", SideEffect: true, State: store.ActionStateAccepted, ResultIsError: true, ErrorMessage: "stale error"},
			// Policy-denied BLOCKED action must not force retry (unauthorized).
			actionSeed{StepNo: 3, ToolName: "write", ResolvedTarget: "/etc/secret", SideEffect: true, State: store.ActionStateBlocked, ErrorMessage: "denied by policy"},
			// Crash-interrupted UNKNOWN side-effect action must NEVER be auto-retried (Invariant #2).
			actionSeed{StepNo: 4, ToolName: "bash", SideEffect: true, State: store.ActionStateUnknown, ResultIsError: true, ErrorMessage: "side effect unknown"},
		)

		checker, err := reliability.NewCompletionChecker(reliability.CompletionConfig{
			Store:       st,
			RecentSteps: 2,
		})
		if err != nil {
			t.Fatal(err)
		}
		dec, err := checker.BeforeRunEnd(context.Background(), makeEndCtx(sess, run, 5, 10, "Reported status."))
		if err != nil {
			t.Fatal(err)
		}
		if dec.Kind != core.LoopDecisionProceed {
			t.Fatalf("decision = %q, want %q", dec.Kind, core.LoopDecisionProceed)
		}
	})

	t.Run("same_step_sibling_success_never_masks_failure_regardless_of_action_order", func(t *testing.T) {
		orders := []struct {
			name  string
			seeds []actionSeed
		}{
			{
				name: "fail_then_success_same_step",
				seeds: []actionSeed{
					{StepNo: 1, ToolName: "bash", ArgsJSON: `{"command":"go test ./pkg/a"}`, SideEffect: true, State: store.ActionStateAccepted, ResultIsError: true, ErrorMessage: "FAIL pkg/a"},
					{StepNo: 1, ToolName: "bash", ArgsJSON: `{"command":"go test ./pkg/b"}`, SideEffect: true, State: store.ActionStateAccepted, ResultIsError: false},
				},
			},
			{
				name: "success_then_fail_same_step",
				seeds: []actionSeed{
					{StepNo: 1, ToolName: "bash", ArgsJSON: `{"command":"go test ./pkg/b"}`, SideEffect: true, State: store.ActionStateAccepted, ResultIsError: false},
					{StepNo: 1, ToolName: "bash", ArgsJSON: `{"command":"go test ./pkg/a"}`, SideEffect: true, State: store.ActionStateAccepted, ResultIsError: true, ErrorMessage: "FAIL pkg/a"},
				},
			},
		}

		for _, tc := range orders {
			t.Run(tc.name, func(t *testing.T) {
				st := openTestStore(t)
				sess, run := seedSessionAndRun(t, st)
				commitSeedActions(t, st, run, tc.seeds...)

				checker, err := reliability.NewCompletionChecker(reliability.CompletionConfig{Store: st})
				if err != nil {
					t.Fatal(err)
				}
				res, dec, err := checker.Check(context.Background(), makeEndCtx(sess, run, 2, 10, "Done."))
				if err != nil {
					t.Fatal(err)
				}
				if dec.Kind != core.LoopDecisionContinueWithPrompt {
					t.Fatalf("decision = %q, want %q", dec.Kind, core.LoopDecisionContinueWithPrompt)
				}
				if len(res.Gaps) != 1 || res.Gaps[0].Kind != reliability.CompletionGapUnresolvedActionError {
					t.Fatalf("unexpected gaps: %+v", res.Gaps)
				}
				if !strings.Contains(res.Gaps[0].Evidence, "FAIL pkg/a") {
					t.Fatalf("gap evidence = %q, want FAIL pkg/a", res.Gaps[0].Evidence)
				}
			})
		}
	})

	t.Run("probe_read_enoent_resolved_by_subsequent_write_to_same_path", func(t *testing.T) {
		st := openTestStore(t)
		sess, run := seedSessionAndRun(t, st)
		commitSeedActions(t, st, run,
			actionSeed{StepNo: 1, ToolName: "read", ResolvedTarget: "/repo/new.json", ArgsJSON: `{"path":"/repo/new.json"}`, State: store.ActionStateAccepted, ResultIsError: true, ErrorMessage: "ENOENT: file not found"},
			actionSeed{StepNo: 2, ToolName: "write", ResolvedTarget: "/repo/new.json", ArgsJSON: `{"path":"/repo/new.json"}`, SideEffect: true, State: store.ActionStateAccepted, ResultIsError: false},
		)

		checker, err := reliability.NewCompletionChecker(reliability.CompletionConfig{Store: st})
		if err != nil {
			t.Fatal(err)
		}
		res, dec, err := checker.Check(context.Background(), makeEndCtx(sess, run, 3, 10, "Created /repo/new.json."))
		if err != nil {
			t.Fatal(err)
		}
		if dec.Kind != core.LoopDecisionProceed || res.ConvergeReason != "no_gaps" {
			t.Fatalf("expected probe read + same-path write to converge cleanly, got dec=%+v res=%+v", dec, res)
		}
	})
}

func TestCompletionChecker_TextGapHeuristics(t *testing.T) {
	t.Parallel()
	st := openTestStore(t)

	cases := []struct {
		name        string
		text        string
		disableText bool
		wantKind    core.LoopDecisionKind
		wantSubstr  string
	}{
		{
			name:       "unchecked_markdown_checkbox_triggers_continue",
			text:       "Progress:\n- [x] Implemented types\n- [ ] Run go test -race",
			wantKind:   core.LoopDecisionContinueWithPrompt,
			wantSubstr: "Run go test -race",
		},
		{
			name:       "chinese_inline_unfinished_triggers_continue",
			text:       "已完成代码改动。\n未完成：补充并发竞态单测",
			wantKind:   core.LoopDecisionContinueWithPrompt,
			wantSubstr: "补充并发竞态单测",
		},
		{
			name:       "bold_inline_todo_triggers_continue",
			text:       "**TODO:** verify coverage threshold",
			wantKind:   core.LoopDecisionContinueWithPrompt,
			wantSubstr: "verify coverage threshold",
		},
		{
			name:       "unfinished_heading_list_triggers_continue",
			text:       "## Remaining tasks\n1. Update API error mapping\n2. Re-run linter",
			wantKind:   core.LoopDecisionContinueWithPrompt,
			wantSubstr: "Update API error mapping",
		},
		{
			name:       "commonmark_blank_lines_under_unfinished_heading_triggers_continue",
			text:       "## Remaining tasks\n\n1. Update API error mapping\n\n2. Re-run linter",
			wantKind:   core.LoopDecisionContinueWithPrompt,
			wantSubstr: "Re-run linter",
		},
		{
			name:       "bold_heading_with_outer_colon_and_blank_line_triggers_continue",
			text:       "**未完成**：\n\n- 补充并发单测",
			wantKind:   core.LoopDecisionContinueWithPrompt,
			wantSubstr: "补充并发单测",
		},
		{
			name:       "inline_todo_preserves_inline_code_backticks",
			text:       "TODO: `go test -race ./...`",
			wantKind:   core.LoopDecisionContinueWithPrompt,
			wantSubstr: "`go test -race ./...`",
		},
		{
			name:       "inline_triple_backtick_span_does_not_open_fence",
			text:       "```go test ./...``` failed earlier.\n- [ ] Fix failing test",
			wantKind:   core.LoopDecisionContinueWithPrompt,
			wantSubstr: "Fix failing test",
		},
		{
			name:     "four_backtick_outer_fence_ignores_nested_three_backticks",
			text:     "````markdown\n```text\n- [ ] nested example\n```\n- [ ] still inside outer fence\n````\nAll done.",
			wantKind: core.LoopDecisionProceed,
		},
		{
			name:     "backtick_code_enum_pending_not_treated_as_unfinished",
			text:     "State transitions:\n- `pending`: queued before execution\n- `ACCEPTED`: persisted result",
			wantKind: core.LoopDecisionProceed,
		},
		{
			name:       "non_blocking_prose_and_code_block_permission_denied_do_not_mask_checkbox",
			text:       "已完成非阻塞通道改造。\n```go\nreturn errors.New(\"permission denied\")\n```\n- [ ] 补充竞态测试",
			wantKind:   core.LoopDecisionContinueWithPrompt,
			wantSubstr: "补充竞态测试",
		},
		{
			name:     "checked_boxes_only_allow_completion",
			text:     "- [x] Implemented types\n- [X] Verified tests",
			wantKind: core.LoopDecisionProceed,
		},
		{
			name:     "fenced_code_block_checkbox_ignored",
			text:     "Example checklist:\n```markdown\n- [ ] sample unchecked item\nTODO: sample\n```\nAll requested changes are finished.",
			wantKind: core.LoopDecisionProceed,
		},
		{
			name:     "none_marker_in_remaining_section_ignored",
			text:     "## 未完成项\n\n- 无\n\n其他说明：\n- 已同步更新文档\nRemaining: None.",
			wantKind: core.LoopDecisionProceed,
		},
		{
			name:     "explicit_blocker_in_english_allows_completion",
			text:     "Completed local edits. Remaining:\n- [ ] Deploy to production\nUnable to proceed: missing API key, please provide credentials.",
			wantKind: core.LoopDecisionProceed,
		},
		{
			name:     "explicit_blocker_in_chinese_allows_completion",
			text:     "已完成代码实现。\n未完成：推送至生产集群（受阻：权限不足，需要您提供访问令牌）。",
			wantKind: core.LoopDecisionProceed,
		},
		{
			name:        "disabled_text_heuristic_ignores_checkbox",
			text:        "- [ ] Run unit tests",
			disableText: true,
			wantKind:    core.LoopDecisionProceed,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sess, run := seedSessionAndRun(t, st)
			checker, err := reliability.NewCompletionChecker(reliability.CompletionConfig{
				Store:                   st,
				DisableTextGapHeuristic: tc.disableText,
			})
			if err != nil {
				t.Fatal(err)
			}
			dec, err := checker.BeforeRunEnd(context.Background(), makeEndCtx(sess, run, 1, 10, tc.text))
			if err != nil {
				t.Fatalf("BeforeRunEnd err: %v", err)
			}
			if dec.Kind != tc.wantKind {
				t.Fatalf("decision = %q, want %q (prompt=%q)", dec.Kind, tc.wantKind, dec.Prompt)
			}
			if tc.wantSubstr != "" && !strings.Contains(dec.Prompt, tc.wantSubstr) {
				t.Fatalf("prompt %q does not contain %q", dec.Prompt, tc.wantSubstr)
			}
		})
	}
}

func TestCompletionChecker_ConvergenceCapsAndCleanup(t *testing.T) {
	t.Parallel()

	t.Run("unchanged_gap_fingerprint_converges_immediately_and_cleans_up", func(t *testing.T) {
		st := openTestStore(t)
		sess, run := seedSessionAndRun(t, st)
		checker, err := reliability.NewCompletionChecker(reliability.CompletionConfig{
			Store:     st,
			MaxChecks: 5,
			Tasks: reliability.RunningTaskInspectorFunc(func(_ context.Context, _, _ string) ([]reliability.RunningTask, error) {
				return []reliability.RunningTask{
					{TaskID: "tsk_stuck", SessionID: sess.ID, RunID: run.ID, Command: "sleep 60"},
				}, nil
			}),
		})
		if err != nil {
			t.Fatal(err)
		}

		res1, dec1, err := checker.Check(context.Background(), makeEndCtx(sess, run, 2, 10, "Stopping."))
		if err != nil {
			t.Fatal(err)
		}
		if dec1.Kind != core.LoopDecisionContinueWithPrompt || res1.CheckCount != 1 {
			t.Fatalf("first check got dec=%+v res=%+v", dec1, res1)
		}
		if checker.TrackedRuns() != 1 {
			t.Fatalf("TrackedRuns = %d, want 1", checker.TrackedRuns())
		}

		res2, dec2, err := checker.Check(context.Background(), makeEndCtx(sess, run, 3, 10, "Still stopping."))
		if err != nil {
			t.Fatal(err)
		}
		if dec2.Kind != core.LoopDecisionProceed || !res2.AllowedToEnd || res2.ConvergeReason != "unchanged_gaps" {
			t.Fatalf("second check should converge on unchanged gaps, got dec=%+v res=%+v", dec2, res2)
		}
		if res2.Fingerprint != res1.Fingerprint {
			t.Fatalf("fingerprints differed: %q vs %q", res2.Fingerprint, res1.Fingerprint)
		}
		if checker.TrackedRuns() != 0 {
			t.Fatalf("TrackedRuns after convergence = %d, want 0", checker.TrackedRuns())
		}
	})

	t.Run("following_prompt_blocker_template_preserves_fingerprint_and_converges_immediately", func(t *testing.T) {
		st := openTestStore(t)
		sess, run := seedSessionAndRun(t, st)
		commitSeedActions(t, st, run,
			actionSeed{StepNo: 1, ToolName: "bash", ArgsJSON: `{"command":"go test -tags integration ./..."}`, SideEffect: true, State: store.ActionStateAccepted, ResultIsError: true, ErrorMessage: "connect: local Postgres not running"},
		)
		checker, err := reliability.NewCompletionChecker(reliability.CompletionConfig{
			Store:     st,
			MaxChecks: 3,
		})
		if err != nil {
			t.Fatal(err)
		}

		res1, dec1, err := checker.Check(context.Background(), makeEndCtx(sess, run, 2, 10, "Local edits finished."))
		if err != nil {
			t.Fatal(err)
		}
		if dec1.Kind != core.LoopDecisionContinueWithPrompt || res1.CheckCount != 1 {
			t.Fatalf("check 1 got dec=%+v res=%+v", dec1, res1)
		}

		// Model follows the follow-up prompt template and reports Completed / Remaining / Blocker.
		blockerReply := "Completed: local edits\nRemaining:\n- Run integration suite\nBlocker: local Postgres service is not installed"
		res2, dec2, err := checker.Check(context.Background(), makeEndCtx(sess, run, 3, 10, blockerReply))
		if err != nil {
			t.Fatal(err)
		}
		if dec2.Kind != core.LoopDecisionProceed || !res2.AllowedToEnd || res2.ConvergeReason != "unchanged_gaps" {
			t.Fatalf("check 2 should converge immediately on unchanged_gaps, got dec=%+v res=%+v", dec2, res2)
		}
		if res2.CheckCount != 1 || res2.Fingerprint != res1.Fingerprint {
			t.Fatalf("expected checkCount=1 and identical fingerprint, got res1=%+v res2=%+v", res1, res2)
		}
		if checker.TrackedRuns() != 0 {
			t.Fatalf("TrackedRuns = %d, want 0", checker.TrackedRuns())
		}
	})

	t.Run("changing_gaps_converge_at_max_checks_cap", func(t *testing.T) {
		st := openTestStore(t)
		sess, run := seedSessionAndRun(t, st)
		var callNo atomic.Int32
		checker, err := reliability.NewCompletionChecker(reliability.CompletionConfig{
			Store:     st,
			MaxChecks: 2,
			Tasks: reliability.RunningTaskInspectorFunc(func(_ context.Context, _, _ string) ([]reliability.RunningTask, error) {
				n := callNo.Add(1)
				return []reliability.RunningTask{
					{TaskID: fmt.Sprintf("tsk_%d", n), SessionID: sess.ID, RunID: run.ID, Command: "go test ./..."},
				}, nil
			}),
		})
		if err != nil {
			t.Fatal(err)
		}

		for i := 1; i <= 2; i++ {
			res, dec, err := checker.Check(context.Background(), makeEndCtx(sess, run, i, 10, "Done."))
			if err != nil {
				t.Fatal(err)
			}
			if dec.Kind != core.LoopDecisionContinueWithPrompt || res.CheckCount != i {
				t.Fatalf("check %d got dec=%+v res=%+v", i, dec, res)
			}
		}

		res3, dec3, err := checker.Check(context.Background(), makeEndCtx(sess, run, 3, 10, "Done."))
		if err != nil {
			t.Fatal(err)
		}
		if dec3.Kind != core.LoopDecisionProceed || !res3.AllowedToEnd || res3.ConvergeReason != "max_checks_reached" {
			t.Fatalf("3rd check should converge at max_checks, got dec=%+v res=%+v", dec3, res3)
		}
		if checker.TrackedRuns() != 0 {
			t.Fatalf("TrackedRuns after max_checks = %d, want 0", checker.TrackedRuns())
		}
	})

	t.Run("max_steps_boundary_and_context_cancel_and_bounded_eviction", func(t *testing.T) {
		st := openTestStore(t)
		sess, run := seedSessionAndRun(t, st)
		checker, err := reliability.NewCompletionChecker(reliability.CompletionConfig{
			Store:          st,
			MaxTrackedRuns: 4,
			Tasks: reliability.RunningTaskInspectorFunc(func(_ context.Context, _, runID string) ([]reliability.RunningTask, error) {
				return []reliability.RunningTask{
					{TaskID: "tsk_" + runID, SessionID: sess.ID, RunID: runID, Command: "go test"},
				}, nil
			}),
		})
		if err != nil {
			t.Fatal(err)
		}

		// At StepNo == MaxSteps, must allow ending cleanly instead of triggering max-steps failure.
		res, dec, err := checker.Check(context.Background(), makeEndCtx(sess, run, 10, 10, "Done."))
		if err != nil {
			t.Fatal(err)
		}
		if dec.Kind != core.LoopDecisionProceed || res.ConvergeReason != "max_steps_reached" {
			t.Fatalf("expected max_steps_reached proceed, got dec=%+v res=%+v", dec, res)
		}

		// Canceled context propagates error.
		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := checker.BeforeRunEnd(canceledCtx, makeEndCtx(sess, run, 1, 10, "Done.")); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled ctx err = %v, want context.Canceled", err)
		}

		// Bounded eviction caps tracked runs when Runs never converge or call ForgetRun.
		for i := 0; i < 12; i++ {
			_, r := seedSessionAndRun(t, st)
			if _, err := checker.BeforeRunEnd(context.Background(), makeEndCtx(sess, r, 1, 10, "Done.")); err != nil {
				t.Fatalf("BeforeRunEnd(%d): %v", i, err)
			}
		}
		if got := checker.TrackedRuns(); got > 4 {
			t.Fatalf("TrackedRuns = %d, exceeds MaxTrackedRuns=4", got)
		}

		// Nil receiver safety.
		var nilChecker *reliability.CompletionChecker
		if dec, err := nilChecker.BeforeRunEnd(context.Background(), makeEndCtx(sess, run, 1, 10, "Done.")); err != nil || dec.Kind != core.LoopDecisionProceed {
			t.Fatalf("nil checker got dec=%+v err=%v", dec, err)
		}
		nilChecker.ForgetRun(run.ID)
		if nilChecker.TrackedRuns() != 0 {
			t.Fatal("nil checker TrackedRuns must be 0")
		}
	})
}

func TestCompletionChecker_ConcurrentRunsIsolationAndMemoryCleanup(t *testing.T) {
	t.Parallel()
	st := openTestStore(t)

	const numRuns = 32
	sessions := make([]store.Session, numRuns)
	runs := make([]store.Run, numRuns)
	for i := 0; i < numRuns; i++ {
		sessions[i], runs[i] = seedSessionAndRun(t, st)
	}

	var mu sync.Mutex
	activeTasks := make(map[string][]reliability.RunningTask, numRuns)
	for i := 0; i < numRuns; i++ {
		activeTasks[runs[i].ID] = []reliability.RunningTask{{
			TaskID:    fmt.Sprintf("tsk_%d", i),
			SessionID: sessions[i].ID,
			RunID:     runs[i].ID,
			Command:   fmt.Sprintf("go test ./pkg/p%d", i),
		}}
	}

	checker, err := reliability.NewCompletionChecker(reliability.CompletionConfig{
		Store:     st,
		MaxChecks: 3,
		Tasks: reliability.RunningTaskInspectorFunc(func(_ context.Context, _, runID string) ([]reliability.RunningTask, error) {
			mu.Lock()
			defer mu.Unlock()
			out := make([]reliability.RunningTask, len(activeTasks[runID]))
			copy(out, activeTasks[runID])
			return out, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	errCh := make(chan error, numRuns)
	for i := 0; i < numRuns; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			sess, run := sessions[idx], runs[idx]
			ctx := context.Background()

			// Check 1: must continue because this run has its own running non-daemon task.
			res1, dec1, err := checker.Check(ctx, makeEndCtx(sess, run, 1, 10, "Almost done."))
			if err != nil {
				errCh <- fmt.Errorf("run %d check1: %w", idx, err)
				return
			}
			if dec1.Kind != core.LoopDecisionContinueWithPrompt || res1.CheckCount != 1 {
				errCh <- fmt.Errorf("run %d check1: got dec=%v count=%d", idx, dec1.Kind, res1.CheckCount)
				return
			}

			switch idx % 3 {
			case 0:
				// Unchanged task -> must converge on unchanged_gaps.
				res2, dec2, err := checker.Check(ctx, makeEndCtx(sess, run, 2, 10, "Stopping anyway."))
				if err != nil {
					errCh <- fmt.Errorf("run %d check2 unchanged: %w", idx, err)
					return
				}
				if dec2.Kind != core.LoopDecisionProceed || res2.ConvergeReason != "unchanged_gaps" {
					errCh <- fmt.Errorf("run %d check2 unchanged: got dec=%v reason=%q", idx, dec2.Kind, res2.ConvergeReason)
					return
				}
			case 1:
				// Task completes -> must converge on no_gaps.
				mu.Lock()
				delete(activeTasks, run.ID)
				mu.Unlock()
				res2, dec2, err := checker.Check(ctx, makeEndCtx(sess, run, 2, 10, "Task finished."))
				if err != nil {
					errCh <- fmt.Errorf("run %d check2 resolved: %w", idx, err)
					return
				}
				if dec2.Kind != core.LoopDecisionProceed || res2.ConvergeReason != "no_gaps" {
					errCh <- fmt.Errorf("run %d check2 resolved: got dec=%v reason=%q", idx, dec2.Kind, res2.ConvergeReason)
					return
				}
			case 2:
				// Aborted externally -> ForgetRun releases state cleanly.
				checker.ForgetRun(run.ID)
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	if got := checker.TrackedRuns(); got != 0 {
		t.Fatalf("TrackedRuns after concurrent completion & cleanup = %d, want 0", got)
	}
}

func TestCompletionChecker_RuntimeLoopAndBoundarySteerInvariant7(t *testing.T) {
	t.Parallel()
	spec := testkit.Spec("anthropic", model.WireAPIAnthropicMessages, "claude-sonnet-4-5")

	t.Run("same_run_recovery_after_failed_tool_before_premature_stop", func(t *testing.T) {
		st := openTestStore(t)
		checker, err := reliability.NewCompletionChecker(reliability.CompletionConfig{Store: st})
		if err != nil {
			t.Fatal(err)
		}

		var bashRuns atomic.Int32
		bashTool := &compTestTool{
			name:       "bash",
			sideEffect: core.SideEffectMutating,
			execFn: func(_ context.Context, _ core.Call) (core.Result, error) {
				if bashRuns.Add(1) == 1 {
					return core.Result{Output: "exit status 1: FAIL TestWidget", IsError: true}, nil
				}
				return core.Result{Output: "ok TestWidget"}, nil
			},
		}

		prov := model.NewReplayProvider([]model.ReplayTurn{
			// Step 1: bash fails.
			turnEvents(model.StopReasonToolUse, testkit.ToolUseBlock("call_1", "bash", `{"command":"go test ./..."}`)),
			// Step 2: model prematurely stops without fixing/re-running bash -> CompletionChecker injects follow-up.
			turnEvents(model.StopReasonStop, testkit.TextBlock("I inspected the output and am done.")),
			// Step 3: model re-runs bash -> succeeds.
			turnEvents(model.StopReasonToolUse, testkit.ToolUseBlock("call_2", "bash", `{"command":"go test ./..."}`)),
			// Step 4: model stops cleanly -> CompletionChecker allows completion.
			turnEvents(model.StopReasonStop, testkit.TextBlock("All tests now pass.")),
		})

		rt, err := core.New(
			core.WithStore(st),
			core.WithDefaultModel("anthropic/claude-sonnet-4-5"),
			core.WithModelSpec("anthropic/claude-sonnet-4-5", spec),
			core.WithProvider("anthropic", prov),
			core.WithTools(bashTool),
			core.WithLoopHooks(checker),
		)
		if err != nil {
			t.Fatalf("NewRuntime: %v", err)
		}
		t.Cleanup(func() { _ = rt.Shutdown(context.Background()) })

		ctx := context.Background()
		sess, err := st.CreateSession(ctx, store.Session{Title: "runtime-loop-recovery"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.AppendMessage(ctx, store.StoredMessage{
			SessionID: sess.ID, Role: model.RoleUser, Content: []model.ContentBlock{testkit.TextBlock("Run tests and fix failures")},
		}); err != nil {
			t.Fatal(err)
		}
		run, err := st.CreateRun(ctx, store.Run{SessionID: sess.ID, Status: store.RunStatusQueued})
		if err != nil {
			t.Fatal(err)
		}

		finalRun, err := rt.ExecuteRun(ctx, run, core.RunExecOptions{})
		if err != nil {
			t.Fatalf("ExecuteRun: %v", err)
		}
		if finalRun.Status != store.RunStatusCompleted {
			t.Fatalf("final status = %q, want %q (err=%q)", finalRun.Status, store.RunStatusCompleted, finalRun.ErrorMessage)
		}
		if finalRun.CurrentStep != 4 {
			t.Fatalf("final step = %d, want 4", finalRun.CurrentStep)
		}
		if bashRuns.Load() != 2 {
			t.Fatalf("bash calls = %d, want 2", bashRuns.Load())
		}
		if checker.TrackedRuns() != 0 {
			t.Fatalf("TrackedRuns after completed run = %d, want 0", checker.TrackedRuns())
		}
	})

	t.Run("invariant_7_boundary_steer_after_before_run_end_processed_exactly_once", func(t *testing.T) {
		st := openTestStore(t)
		checker, err := reliability.NewCompletionChecker(reliability.CompletionConfig{Store: st})
		if err != nil {
			t.Fatal(err)
		}

		prov := model.NewReplayProvider([]model.ReplayTurn{
			// Step 1: clean stop -> CompletionChecker passes -> TryBeginFinalize injects boundary steer.
			turnEvents(model.StopReasonStop, testkit.TextBlock("Initial answer complete.")),
			// Step 2: handles boundary steer -> CompletionChecker passes -> TryBeginFinalize allows completion.
			turnEvents(model.StopReasonStop, testkit.TextBlock("Handled boundary steer.")),
		})

		rt, err := core.New(
			core.WithStore(st),
			core.WithDefaultModel("anthropic/claude-sonnet-4-5"),
			core.WithModelSpec("anthropic/claude-sonnet-4-5", spec),
			core.WithProvider("anthropic", prov),
			core.WithLoopHooks(checker),
		)
		if err != nil {
			t.Fatalf("NewRuntime: %v", err)
		}
		t.Cleanup(func() { _ = rt.Shutdown(context.Background()) })

		ctx := context.Background()
		sess, err := st.CreateSession(ctx, store.Session{Title: "invariant-7"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.AppendMessage(ctx, store.StoredMessage{
			SessionID: sess.ID, Role: model.RoleUser, Content: []model.ContentBlock{testkit.TextBlock("Start")},
		}); err != nil {
			t.Fatal(err)
		}
		run, err := st.CreateRun(ctx, store.Run{SessionID: sess.ID, Status: store.RunStatusQueued})
		if err != nil {
			t.Fatal(err)
		}
		boundaryEv, _, err := st.EnqueueEvent(ctx, store.InboxEvent{
			IdempotencyKey: "boundary-steer-once",
			SessionID:      sess.ID,
			Type:           "steer",
			Payload:        []byte(`{"text":"Also include summary"}`),
		})
		if err != nil {
			t.Fatal(err)
		}

		var finalizeCalls atomic.Int32
		finalRun, err := rt.ExecuteRun(ctx, run, core.RunExecOptions{
			TryBeginFinalize: func() ([]core.SteerInput, bool) {
				if finalizeCalls.Add(1) == 1 {
					return []core.SteerInput{{EventID: boundaryEv.ID, Text: "Also include summary"}}, false
				}
				return nil, true
			},
		})
		if err != nil {
			t.Fatalf("ExecuteRun: %v", err)
		}
		if finalRun.Status != store.RunStatusCompleted || finalRun.CurrentStep != 2 {
			t.Fatalf("finalRun status=%q step=%d, want completed step=2", finalRun.Status, finalRun.CurrentStep)
		}
		if finalizeCalls.Load() != 2 {
			t.Fatalf("TryBeginFinalize calls = %d, want 2", finalizeCalls.Load())
		}

		msgs, err := st.ListMessages(ctx, sess.ID)
		if err != nil {
			t.Fatal(err)
		}
		steerCount := 0
		for _, m := range msgs {
			if m.Role == model.RoleUser && len(m.Content) == 1 && m.Content[0].Text == "Also include summary" {
				steerCount++
			}
		}
		if steerCount != 1 {
			t.Fatalf("boundary steer persisted %d times, want exactly 1", steerCount)
		}
		if checker.TrackedRuns() != 0 {
			t.Fatalf("TrackedRuns = %d, want 0", checker.TrackedRuns())
		}
	})
}

func TestCompletionChecker_SyntheticMessageSourceMetadata(t *testing.T) {
	t.Parallel()

	st := openTestStore(t)
	checker, err := reliability.NewCompletionChecker(reliability.CompletionConfig{Store: st})
	if err != nil {
		t.Fatal(err)
	}

	sess, run := seedSessionAndRun(t, st)
	commitSeedActions(t, st, run, actionSeed{
		StepNo:        1,
		ToolName:      "read",
		State:         store.ActionStateAccepted,
		ResultIsError: true,
		ErrorMessage:  "open missing.txt: no such file",
	})
	_, directDec, err := checker.Check(context.Background(), makeEndCtx(sess, run, 1, 10, "All done."))
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if directDec.Kind != core.LoopDecisionContinueWithPrompt || directDec.Source != "completion_check" {
		t.Fatalf("Check decision = %+v, want continue_with_prompt with source=%q", directDec, "completion_check")
	}

	rtStore := openTestStore(t)
	rtChecker, err := reliability.NewCompletionChecker(reliability.CompletionConfig{Store: rtStore})
	if err != nil {
		t.Fatal(err)
	}
	failRead := &compTestTool{
		name:       "read",
		sideEffect: core.SideEffectReadOnly,
		execFn: func(context.Context, core.Call) (core.Result, error) {
			return core.Result{Output: "file not found", IsError: true}, nil
		},
	}
	spec := testkit.Spec("anthropic", model.WireAPIAnthropicMessages, "claude-sonnet-4-5")
	prov := model.NewReplayProvider([]model.ReplayTurn{
		turnEvents(model.StopReasonToolUse, testkit.ToolUseBlock("tu_1", "read", `{"path":"missing.txt"}`)),
		turnEvents(model.StopReasonStop, testkit.TextBlock("All done.")),
		turnEvents(model.StopReasonStop, testkit.TextBlock("Blocked by missing file; cannot proceed.")),
	})
	rt, err := core.New(
		core.WithStore(rtStore),
		core.WithDefaultModel("anthropic/claude-sonnet-4-5"),
		core.WithModelSpec("anthropic/claude-sonnet-4-5", spec),
		core.WithProvider("anthropic", prov),
		core.WithTools(failRead),
		core.WithLoopHooks(rtChecker),
	)
	if err != nil {
		t.Fatalf("core.New: %v", err)
	}
	t.Cleanup(func() { _ = rt.Shutdown(context.Background()) })

	ctx := context.Background()
	rtSess, err := rtStore.CreateSession(ctx, store.Session{Title: "completion-metadata"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rtStore.AppendMessage(ctx, store.StoredMessage{
		SessionID: rtSess.ID,
		Role:      model.RoleUser,
		Content:   []model.ContentBlock{testkit.TextBlock("Check missing.txt")},
	}); err != nil {
		t.Fatal(err)
	}
	rtRun, err := rtStore.CreateRun(ctx, store.Run{SessionID: rtSess.ID, Status: store.RunStatusQueued})
	if err != nil {
		t.Fatal(err)
	}
	sub, err := rt.Events().Subscribe(ctx, core.SubscribeOptions{SessionID: rtSess.ID})
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	t.Cleanup(func() { _ = sub.Close() })

	out, err := rt.ExecuteRun(ctx, rtRun, core.RunExecOptions{})
	if err != nil || out.Status != store.RunStatusCompleted {
		t.Fatalf("ExecuteRun = (%+v, %v), want completed", out, err)
	}

	msgs, err := rtStore.ListMessages(ctx, rtSess.ID)
	if err != nil {
		t.Fatal(err)
	}
	var userMsgs []store.StoredMessage
	for _, m := range msgs {
		if m.Role == model.RoleUser {
			userMsgs = append(userMsgs, m)
		}
	}
	if len(userMsgs) != 2 {
		t.Fatalf("user messages = %d, want 2", len(userMsgs))
	}
	assertMetaLiteral := func(label string, raw json.RawMessage, wantSynth bool, wantSource string) {
		t.Helper()
		var obj map[string]any
		if err := json.Unmarshal(raw, &obj); err != nil {
			t.Fatalf("%s invalid metadata JSON %q: %v", label, string(raw), err)
		}
		syn, _ := obj["synthetic"].(bool)
		src, _ := obj["source"].(string)
		if syn != wantSynth || src != wantSource {
			t.Fatalf("%s metadata = %s, want synthetic=%v source=%q", label, string(raw), wantSynth, wantSource)
		}
	}

	assertMetaLiteral("SQLite human", userMsgs[0].Metadata, false, "")
	assertMetaLiteral("SQLite completion_check", userMsgs[1].Metadata, true, "completion_check")

	var sawEvent bool
drain:
	for {
		select {
		case ev := <-sub.Events():
			if ev.Type != core.EventMessageAppended {
				continue
			}
			var data core.MessageEventData
			if err := json.Unmarshal(ev.Data, &data); err == nil && data.Seq == userMsgs[1].Seq {
				assertMetaLiteral("EventMessageAppended completion_check", data.Metadata, true, "completion_check")
				sawEvent = true
			}
		default:
			break drain
		}
	}
	if !sawEvent {
		t.Fatalf("missing EventMessageAppended for completion_check seq=%d", userMsgs[1].Seq)
	}
}
