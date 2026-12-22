//go:build e2e

package e2e_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wax0629/eri/internal/cli"
	"github.com/wax0629/eri/internal/server"
	"github.com/wax0629/eri/internal/testkit"
	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
	"github.com/wax0629/eri/pkg/modules/reliability"
	"github.com/wax0629/eri/pkg/modules/web"
	"github.com/wax0629/eri/pkg/modules/workspace"
)

func newReliabilityE2EHostAndServer(
	t *testing.T,
	home string,
	hostOpts cli.HostOptions,
	coreOpts ...core.Option,
) (*cli.HostRuntime, *e2eAPIClient, string) {
	t.Helper()
	baseCoreOpts := []core.Option{
		core.WithDefaultModel("replay/r1"),
		core.WithModelSpec("replay/r1", model.ModelSpec{
			Provider: "replay",
			Model:    "r1",
			WireAPI:  model.WireAPIOpenAICompletions,
		}),
	}
	baseCoreOpts = append(baseCoreOpts, coreOpts...)

	host, err := cli.NewHostRuntimeWithOptions(home, hostOpts, baseCoreOpts...)
	if err != nil {
		t.Fatalf("NewHostRuntimeWithOptions: %v", err)
	}
	if err := host.Runtime.Models().UpsertProvider("replay", testkit.ProviderCfg(
		"Replay", model.WireAPIOpenAICompletions, "https://replay.local/v1", testkit.ModelCfg("r1"),
	)); err != nil {
		_ = host.Close()
		t.Fatalf("UpsertProvider: %v", err)
	}
	srv, err := server.New(
		host.Runtime,
		server.WithWorkspace(host.Workspace),
		server.WithProcesses(host.Processes),
		server.WithGit(host.Git),
	)
	if err != nil {
		_ = host.Close()
		t.Fatalf("server.New: %v", err)
	}
	if err := host.Runtime.Start(context.Background()); err != nil {
		srv.Close()
		_ = host.Close()
		t.Fatalf("Runtime.Start: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		srv.Close()
		ts.Close()
		if err := host.Close(); err != nil {
			t.Errorf("host.Close: %v", err)
		}
	})
	return host, newE2EAPIClient(ts.URL), ts.URL
}

func emitE2ESingleTurn(events ...model.StreamEvent) (<-chan model.StreamEvent, error) {
	ch := make(chan model.StreamEvent, len(events))
	for _, ev := range events {
		ch <- ev
	}
	close(ch)
	return ch, nil
}

// TestE2EReliabilityLongTaskExceeds32Steps verifies Slice 2C requirement #1 & #3:
//  1. Standard HostRuntime exposes "pkg/modules/reliability" in GET /api/capabilities and removes
//     the transitional 32-step hard cap (MaxSteps == 0);
//  2. A 40-step continuously progressing long task naturally exceeds 32 steps and completes cleanly
//     with all 39 workspace mutations persisted;
//  3. Explicit core.WithMaxSteps still strictly bounds execution when configured.
func TestE2EReliabilityLongTaskExceeds32Steps(t *testing.T) {
	t.Parallel()

	t.Run("40-step progressing task exceeds 32 steps and completes", func(t *testing.T) {
		t.Parallel()
		const totalSteps = 40
		const writeSteps = totalSteps - 1

		var step atomic.Int32
		prov := &dynamicE2EProvider{
			name: "replay-40-steps",
			streamFn: func(_ context.Context, _ *model.GenerateRequest) (<-chan model.StreamEvent, error) {
				n := int(step.Add(1))
				if n <= writeSteps {
					args := fmt.Sprintf(`{"path":"step_%02d.txt","content":"progress-%02d\n"}`, n, n)
					return emitE2ESingleTurn(
						model.StreamEvent{
							Type:      model.StreamEventToolUseStart,
							ToolUseID: fmt.Sprintf("call_%02d", n),
							ToolName:  "write",
						},
						model.StreamEvent{
							Type:      model.StreamEventToolUseDelta,
							ToolUseID: fmt.Sprintf("call_%02d", n),
							Delta:     args,
						},
						model.StreamEvent{
							Type:      model.StreamEventToolUseEnd,
							ToolUseID: fmt.Sprintf("call_%02d", n),
							ToolInput: json.RawMessage(args),
						},
						model.StreamEvent{Type: model.StreamEventDone, StopReason: model.StopReasonToolUse},
					)
				}
				return emitE2ESingleTurn(
					model.StreamEvent{Type: model.StreamEventTextDelta, Delta: "All 39 files written and verified."},
					model.StreamEvent{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
				)
			},
		}

		home := filepath.Join(t.TempDir(), "long-40-home")
		workDir := filepath.Join(t.TempDir(), "long-40-ws")
		if err := os.MkdirAll(workDir, 0o750); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}

		host, api, _ := newReliabilityE2EHostAndServer(t, home, cli.HostOptions{}, core.WithProvider("replay", prov))
		if got := host.Runtime.MaxSteps(); got != 0 {
			t.Fatalf("default HostRuntime MaxSteps = %d, want 0 (unlimited)", got)
		}

		// Verify GET /api/capabilities declares pkg/modules/reliability alongside core/web/workspace.
		rawCaps, _ := api.doJSON(t, http.MethodGet, "/api/capabilities", nil, http.StatusOK)
		caps := mustDecodeJSON[server.Capabilities](t, rawCaps)
		wantMods := []string{"core", reliability.CapabilityModule, web.CapabilityModule, workspace.CapabilityModule}
		for _, wantMod := range wantMods {
			if !slices.Contains(caps.Modules, wantMod) {
				t.Fatalf("GET /api/capabilities modules = %v, missing %q", caps.Modules, wantMod)
			}
		}

		rawSess, _ := api.doJSON(t, http.MethodPost, "/api/sessions", map[string]any{
			"title":        "Long40Steps",
			"active_model": "replay/r1",
		}, http.StatusCreated)
		sess := mustDecodeJSON[e2eSessionDTO](t, rawSess)
		api.doJSON(t, http.MethodPut, "/api/sessions/"+sess.ID+"/workspace", map[string]any{"root_path": workDir}, http.StatusOK)

		rawSend, _ := api.doJSON(t, http.MethodPost, "/api/sessions/"+sess.ID+"/messages", map[string]any{
			"idempotency_key": "e2e-40-steps",
			"text":            "generate 39 sequential artifacts",
		}, http.StatusAccepted)
		sent := mustDecodeJSON[e2eSendMessageDTO](t, rawSend)

		runID, status := waitE2ERunTerminalWithTimeout(t, api, sess.ID, sent.EventID, 20*time.Second)
		if status != store.RunStatusCompleted {
			rawRun, _ := api.doJSON(t, http.MethodGet, "/api/runs/"+runID, nil, http.StatusOK)
			t.Fatalf("40-step run status = %s, want completed (body=%s)", status, string(rawRun))
		}

		rawRun, _ := api.doJSON(t, http.MethodGet, "/api/runs/"+runID, nil, http.StatusOK)
		runDTO := mustDecodeJSON[e2eRunDTO](t, rawRun)
		if runDTO.CurrentStep != totalSteps {
			t.Fatalf("40-step run current_step = %d, want %d", runDTO.CurrentStep, totalSteps)
		}

		rawActs, _ := api.doJSON(t, http.MethodGet, "/api/runs/"+runID+"/actions", nil, http.StatusOK)
		actsDTO := mustDecodeJSON[e2eRunActionsDTO](t, rawActs)
		if len(actsDTO.Actions) != writeSteps {
			t.Fatalf("actions count = %d, want %d", len(actsDTO.Actions), writeSteps)
		}
		for i, act := range actsDTO.Actions {
			if act.State != store.ActionStateAccepted {
				t.Fatalf("action[%d] state = %s, want ACCEPTED", i, act.State)
			}
		}

		// Spot-check first and 39th files on disk.
		for _, idx := range []int{1, 33, writeSteps} {
			p := filepath.Join(workDir, fmt.Sprintf("step_%02d.txt", idx))
			got, err := os.ReadFile(p)
			if err != nil {
				t.Fatalf("read %s: %v", p, err)
			}
			want := fmt.Sprintf("progress-%02d\n", idx)
			if string(got) != want {
				t.Fatalf("%s content = %q, want %q", p, string(got), want)
			}
		}
	})

	t.Run("explicit MaxSteps cap remains strictly enforced", func(t *testing.T) {
		t.Parallel()
		var step atomic.Int32
		prov := &dynamicE2EProvider{
			name: "replay-explicit-cap",
			streamFn: func(_ context.Context, _ *model.GenerateRequest) (<-chan model.StreamEvent, error) {
				n := int(step.Add(1))
				args := fmt.Sprintf(`{"path":"cap_%d.txt","content":"v%d\n"}`, n, n)
				return emitE2ESingleTurn(
					model.StreamEvent{Type: model.StreamEventToolUseStart, ToolUseID: fmt.Sprintf("cap_%d", n), ToolName: "write"},
					model.StreamEvent{Type: model.StreamEventToolUseDelta, ToolUseID: fmt.Sprintf("cap_%d", n), Delta: args},
					model.StreamEvent{Type: model.StreamEventToolUseEnd, ToolUseID: fmt.Sprintf("cap_%d", n), ToolInput: json.RawMessage(args)},
					model.StreamEvent{Type: model.StreamEventDone, StopReason: model.StopReasonToolUse},
				)
			},
		}

		home := filepath.Join(t.TempDir(), "cap-home")
		host, api, _ := newReliabilityE2EHostAndServer(
			t, home, cli.HostOptions{},
			core.WithMaxSteps(4),
			core.WithProvider("replay", prov),
		)
		if host.Runtime.MaxSteps() != 4 {
			t.Fatalf("explicit MaxSteps = %d, want 4", host.Runtime.MaxSteps())
		}

		rawSess, _ := api.doJSON(t, http.MethodPost, "/api/sessions", map[string]any{
			"title":        "ExplicitCap",
			"active_model": "replay/r1",
		}, http.StatusCreated)
		sess := mustDecodeJSON[e2eSessionDTO](t, rawSess)

		rawSend, _ := api.doJSON(t, http.MethodPost, "/api/sessions/"+sess.ID+"/messages", map[string]any{
			"idempotency_key": "e2e-cap-4",
			"text":            "write endlessly",
		}, http.StatusAccepted)
		sent := mustDecodeJSON[e2eSendMessageDTO](t, rawSend)

		runID, status := waitE2ERunTerminalWithTimeout(t, api, sess.ID, sent.EventID, 10*time.Second)
		if status != store.RunStatusFailed {
			t.Fatalf("capped run status = %s, want failed", status)
		}
		rawRun, _ := api.doJSON(t, http.MethodGet, "/api/runs/"+runID, nil, http.StatusOK)
		runDTO := mustDecodeJSON[e2eRunDTO](t, rawRun)
		if !strings.Contains(runDTO.ErrorMessage, "max steps exceeded (4)") {
			t.Fatalf("capped run error = %q, want 'max steps exceeded (4)'", runDTO.ErrorMessage)
		}
		if got := step.Load(); got != 4 {
			t.Fatalf("provider calls = %d, want 4", got)
		}
	})
}

// TestE2EReliabilityWatchdogSoftCorrectionAndHalt verifies Watchdog's two-stage doom-loop guard:
//  1. Repeated identical non-progressing tool steps first trigger a Stage 1 Layer 4 soft-correction
//     prompt injected into the next model call;
//  2. Continued stall after soft correction triggers the Stage 2 circuit-breaker halt with a clear
//     diagnostic reason persisted on the failed Run.
func TestE2EReliabilityWatchdogSoftCorrectionAndHalt(t *testing.T) {
	t.Parallel()

	var (
		mu       sync.Mutex
		requests []*model.GenerateRequest
	)
	prov := &dynamicE2EProvider{
		name: "replay-stalled",
		streamFn: func(_ context.Context, req *model.GenerateRequest) (<-chan model.StreamEvent, error) {
			mu.Lock()
			n := len(requests) + 1
			requests = append(requests, req.Clone())
			mu.Unlock()

			// Stubbornly repeat the exact same failing read call every step.
			callID := fmt.Sprintf("stall_call_%d", n)
			const readArgs = `{"path":"does_not_exist.txt"}`
			return emitE2ESingleTurn(
				model.StreamEvent{Type: model.StreamEventToolUseStart, ToolUseID: callID, ToolName: "read"},
				model.StreamEvent{Type: model.StreamEventToolUseDelta, ToolUseID: callID, Delta: readArgs},
				model.StreamEvent{Type: model.StreamEventToolUseEnd, ToolUseID: callID, ToolInput: json.RawMessage(readArgs)},
				model.StreamEvent{Type: model.StreamEventDone, StopReason: model.StopReasonToolUse},
			)
		},
	}

	home := filepath.Join(t.TempDir(), "watchdog-home")
	workDir := filepath.Join(t.TempDir(), "watchdog-ws")
	if err := os.MkdirAll(workDir, 0o750); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	// Use default Watchdog thresholds (StallThreshold=3, PostCorrectionThreshold=3).
	_, api, _ := newReliabilityE2EHostAndServer(t, home, cli.HostOptions{}, core.WithProvider("replay", prov))

	rawSess, _ := api.doJSON(t, http.MethodPost, "/api/sessions", map[string]any{
		"title":        "WatchdogStall",
		"active_model": "replay/r1",
	}, http.StatusCreated)
	sess := mustDecodeJSON[e2eSessionDTO](t, rawSess)
	api.doJSON(t, http.MethodPut, "/api/sessions/"+sess.ID+"/workspace", map[string]any{"root_path": workDir}, http.StatusOK)

	rawSend, _ := api.doJSON(t, http.MethodPost, "/api/sessions/"+sess.ID+"/messages", map[string]any{
		"idempotency_key": "e2e-watchdog-stall",
		"text":            "read missing file repeatedly",
	}, http.StatusAccepted)
	sent := mustDecodeJSON[e2eSendMessageDTO](t, rawSend)

	runID, status := waitE2ERunTerminalWithTimeout(t, api, sess.ID, sent.EventID, 15*time.Second)
	if status != store.RunStatusFailed {
		t.Fatalf("stalled run status = %s, want failed", status)
	}

	rawRun, _ := api.doJSON(t, http.MethodGet, "/api/runs/"+runID, nil, http.StatusOK)
	runDTO := mustDecodeJSON[e2eRunDTO](t, rawRun)
	lowerErr := strings.ToLower(runDTO.ErrorMessage)
	if !strings.Contains(lowerErr, "watchdog") || !strings.Contains(lowerErr, "stall") {
		t.Fatalf("watchdog halt error_message = %q, want clear watchdog stall explanation", runDTO.ErrorMessage)
	}

	mu.Lock()
	reqs := slices.Clone(requests)
	mu.Unlock()
	// Steps 1..3 trigger Stage 1 soft correction at BeforeStep(4);
	// Steps 4..6 remain stalled and trigger Stage 2 halt at BeforeStep(7) before calling the LLM.
	if len(reqs) != 6 {
		t.Fatalf("LLM calls before Watchdog halt = %d, want 6", len(reqs))
	}

	reqHasWatchdogCorrection := func(req *model.GenerateRequest) bool {
		for _, msg := range req.Messages {
			for _, blk := range msg.Content {
				if blk.Type == model.BlockTypeText && strings.Contains(strings.ToLower(blk.Text), "watchdog") {
					return true
				}
			}
		}
		return false
	}
	for i := range 3 {
		if reqHasWatchdogCorrection(reqs[i]) {
			t.Fatalf("step %d unexpectedly contained Watchdog soft-correction prompt before stall threshold", i+1)
		}
	}
	if !reqHasWatchdogCorrection(reqs[3]) {
		t.Fatalf("step 4 missing Stage 1 Layer 4 Watchdog soft-correction prompt: %+v", reqs[3].Messages)
	}

	// Verify #5 §3.2 Invariant #5: Layer 1 (System + Tools) remains byte-identical across all 6 steps,
	// and the Stage 1 soft-correction prompt is injected strictly at Layer 4 (final message of step 4).
	baseSystem := reqs[0].System
	baseToolsJSON, err := json.Marshal(reqs[0].Tools)
	if err != nil {
		t.Fatalf("Marshal base tools: %v", err)
	}
	for i, req := range reqs {
		if req.System != baseSystem {
			t.Fatalf("step %d System drifted from Layer 1 baseline", i+1)
		}
		gotToolsJSON, err := json.Marshal(req.Tools)
		if err != nil {
			t.Fatalf("Marshal step %d tools: %v", i+1, err)
		}
		if !bytes.Equal(gotToolsJSON, baseToolsJSON) {
			t.Fatalf("step %d Tools JSON drifted from Layer 1 baseline", i+1)
		}
	}
	lastMsg := reqs[3].Messages[len(reqs[3].Messages)-1]
	lastHasWatchdog := false
	for _, blk := range lastMsg.Content {
		if blk.Type == model.BlockTypeText && strings.Contains(strings.ToLower(blk.Text), "watchdog") {
			lastHasWatchdog = true
		}
	}
	if !lastHasWatchdog {
		t.Fatalf("step 4 soft-correction prompt must appear in the final Layer 4 message, got last=%+v", lastMsg)
	}
	for idx, msg := range reqs[3].Messages[:len(reqs[3].Messages)-1] {
		for _, blk := range msg.Content {
			if blk.Type == model.BlockTypeText && strings.Contains(strings.ToLower(blk.Text), "watchdog") {
				t.Fatalf("step 4 message[%d] unexpectedly mutated earlier history with watchdog text: %+v", idx, msg)
			}
		}
	}
}

// TestE2EReliabilityCrashRecoveryAndUnknownResolve verifies Issue #5 §3.2 Invariant #2 and #181:
//  1. Hard-kill recovery with ACCEPTED + read_only running + pending actions resumes seamlessly
//     without re-executing ACCEPTED actions, auto-rerunning read_only running, and executing pending;
//  2. Hard-kill recovery with side_effect running actions NEVER re-executes them, marks them UNKNOWN,
//     fails the orphan Run, and completes manual verification ("accepted" & "discarded") via
//     POST /api/actions/{id}/resolve with SSE action.updated persistence.
func TestE2EReliabilityCrashRecoveryAndUnknownResolve(t *testing.T) {
	t.Parallel()

	t.Run("ACCEPTED + read_only running + pending resume seamlessly after crash", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		home := filepath.Join(t.TempDir(), "recover-resume-home")
		workDir := filepath.Join(t.TempDir(), "recover-resume-ws")
		if err := os.MkdirAll(workDir, 0o750); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		// Pre-populate a.txt (already modified by ACCEPTED action; sentinel proves zero rerun)
		// and b.txt (target of interrupted read_only running action).
		if err := os.WriteFile(filepath.Join(workDir, "a.txt"), []byte("accepted-sentinel\n"), 0o600); err != nil {
			t.Fatalf("WriteFile a.txt: %v", err)
		}
		if err := os.WriteFile(filepath.Join(workDir, "b.txt"), []byte("read-me-on-recovery\n"), 0o600); err != nil {
			t.Fatalf("WriteFile b.txt: %v", err)
		}

		// Phase 1: Seed crashed SQLite state via a clean store + workspace binding (simulating SIGKILL).
		st, err := store.Open(filepath.Join(home, "state.db"))
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		wsMgr, err := workspace.NewManager(st, workspace.WithScratchRoot(filepath.Join(home, "scratch")))
		if err != nil {
			_ = st.Close()
			t.Fatalf("workspace.NewManager: %v", err)
		}
		if err := st.RegisterMigration(workspace.MigrationNamespace, workspace.Migrations()); err != nil {
			_ = st.Close()
			t.Fatalf("RegisterMigration: %v", err)
		}
		sess, err := st.CreateSession(ctx, store.Session{Title: "CrashResume", ActiveModel: "replay/r1"})
		if err != nil {
			_ = st.Close()
			t.Fatalf("CreateSession: %v", err)
		}
		if _, err := wsMgr.BindSessionDir(ctx, sess.ID, workDir); err != nil {
			_ = st.Close()
			t.Fatalf("BindSessionDir: %v", err)
		}
		if _, err := st.AppendMessage(ctx, store.StoredMessage{
			SessionID: sess.ID,
			StepNo:    1,
			Role:      model.RoleUser,
			Content:   []model.ContentBlock{{Type: model.BlockTypeText, Text: "recover and finish"}},
		}); err != nil {
			_ = st.Close()
			t.Fatalf("AppendMessage user: %v", err)
		}
		run, err := st.CreateRun(ctx, store.Run{SessionID: sess.ID, ToolProfile: string(core.ToolProfileFull), Status: store.RunStatusQueued})
		if err != nil {
			_ = st.Close()
			t.Fatalf("CreateRun: %v", err)
		}
		run, err = st.AcquireRunLease(ctx, run.ID, run.Epoch)
		if err != nil {
			_ = st.Close()
			t.Fatalf("AcquireRunLease: %v", err)
		}
		_, acts, err := st.CommitAssistantStepActions(ctx, store.CommitStepActionsParams{
			RunID:         run.ID,
			ExpectedEpoch: run.Epoch,
			StepNo:        1,
			Message: store.StoredMessage{
				Role: model.RoleAssistant,
				Content: []model.ContentBlock{
					{Type: model.BlockTypeToolUse, ToolUseID: "rec_a", ToolName: "write", ToolInput: json.RawMessage(`{"path":"a.txt","content":"SHOULD_NOT_OVERWRITE"}`)},
					{Type: model.BlockTypeToolUse, ToolUseID: "rec_b", ToolName: "read", ToolInput: json.RawMessage(`{"path":"b.txt"}`)},
					{Type: model.BlockTypeToolUse, ToolUseID: "rec_c", ToolName: "write", ToolInput: json.RawMessage(`{"path":"c.txt","content":"created-from-pending\n"}`)},
				},
			},
			Actions: []store.Action{
				{ToolUseID: "rec_a", ToolName: "write", ResolvedTarget: "a.txt", ArgsJSON: json.RawMessage(`{"path":"a.txt","content":"SHOULD_NOT_OVERWRITE"}`), SideEffect: true},
				{ToolUseID: "rec_b", ToolName: "read", ResolvedTarget: "b.txt", ArgsJSON: json.RawMessage(`{"path":"b.txt"}`), SideEffect: false},
				{ToolUseID: "rec_c", ToolName: "write", ResolvedTarget: "c.txt", ArgsJSON: json.RawMessage(`{"path":"c.txt","content":"created-from-pending\n"}`), SideEffect: true},
			},
		})
		if err != nil {
			_ = st.Close()
			t.Fatalf("CommitAssistantStepActions: %v", err)
		}

		// Action 0: side_effect write already ACCEPTED before crash.
		if _, err := st.TransitionActionState(ctx, store.TransitionActionParams{
			ActionID: acts[0].ID, ExpectedEpoch: run.Epoch, ToState: store.ActionStateRunning,
		}); err != nil {
			_ = st.Close()
			t.Fatalf("TransitionActionState A running: %v", err)
		}
		if _, err := st.TransitionActionState(ctx, store.TransitionActionParams{
			ActionID: acts[0].ID, ExpectedEpoch: run.Epoch, ToState: store.ActionStateAccepted, ResultContent: "a.txt written previously",
		}); err != nil {
			_ = st.Close()
			t.Fatalf("TransitionActionState A accepted: %v", err)
		}

		// Action 1: read_only action interrupted while running -> MUST auto-rerun on recovery.
		if _, err := st.TransitionActionState(ctx, store.TransitionActionParams{
			ActionID: acts[1].ID, ExpectedEpoch: run.Epoch, ToState: store.ActionStateRunning,
		}); err != nil {
			_ = st.Close()
			t.Fatalf("TransitionActionState B running: %v", err)
		}

		// Action 2 remains pending -> MUST execute on recovery.
		if err := st.Close(); err != nil {
			t.Fatalf("st.Close before restart: %v", err)
		}

		// Phase 2: Restart fresh HostRuntime + HTTP Server; orphan Run must recover & complete!
		var (
			reqMu       sync.Mutex
			resumedReqs []*model.GenerateRequest
		)
		prov := &dynamicE2EProvider{
			name: "replay-resume",
			streamFn: func(_ context.Context, req *model.GenerateRequest) (<-chan model.StreamEvent, error) {
				reqMu.Lock()
				resumedReqs = append(resumedReqs, req.Clone())
				reqMu.Unlock()
				return emitE2ESingleTurn(
					model.StreamEvent{Type: model.StreamEventTextDelta, Delta: "Recovered seamlessly after crash."},
					model.StreamEvent{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
				)
			},
		}

		_, api, _ := newReliabilityE2EHostAndServer(t, home, cli.HostOptions{}, core.WithProvider("replay", prov))

		waitForCondition(t, 10*time.Second, "recovered run to complete", func() bool {
			raw, _ := api.doJSON(t, http.MethodGet, "/api/runs/"+run.ID, nil, http.StatusOK)
			r := mustDecodeJSON[e2eRunDTO](t, raw)
			return r.Status == store.RunStatusCompleted
		})

		// Verify a.txt was NOT overwritten (ACCEPTED action reused without rerunning).
		gotA, err := os.ReadFile(filepath.Join(workDir, "a.txt"))
		if err != nil || string(gotA) != "accepted-sentinel\n" {
			t.Fatalf("a.txt after recovery = (%q, %v), want preserved 'accepted-sentinel\\n'", string(gotA), err)
		}
		// Verify c.txt was created by executing the pending action.
		gotC, err := os.ReadFile(filepath.Join(workDir, "c.txt"))
		if err != nil || string(gotC) != "created-from-pending\n" {
			t.Fatalf("c.txt after recovery = (%q, %v), want 'created-from-pending\\n'", string(gotC), err)
		}
		// Verify step 2 LLM request received b.txt content from the re-run read_only action.
		reqMu.Lock()
		gotReqs := slices.Clone(resumedReqs)
		reqMu.Unlock()
		if len(gotReqs) != 1 {
			t.Fatalf("resumed LLM calls = %d, want 1", len(gotReqs))
		}
		sawReadB := false
		for _, m := range gotReqs[0].Messages {
			for _, blk := range m.Content {
				if blk.Type == model.BlockTypeToolResult && blk.ToolUseID == "rec_b" && strings.Contains(blk.ToolOutput, "read-me-on-recovery") {
					sawReadB = true
				}
			}
		}
		if !sawReadB {
			t.Fatalf("resumed model call missing re-executed read_only tool_result for b.txt: %+v", gotReqs[0].Messages)
		}

		rawActs, _ := api.doJSON(t, http.MethodGet, "/api/runs/"+run.ID+"/actions", nil, http.StatusOK)
		actsDTO := mustDecodeJSON[e2eRunActionsDTO](t, rawActs)
		if len(actsDTO.Actions) != 3 {
			t.Fatalf("recovered actions len = %d, want 3", len(actsDTO.Actions))
		}
		for i, a := range actsDTO.Actions {
			if a.State != store.ActionStateAccepted {
				t.Fatalf("recovered action[%d] (%s) state = %s, want ACCEPTED", i, a.ToolUseID, a.State)
			}
		}
	})

	t.Run("side_effect running becomes UNKNOWN with zero rerun and resolves via HTTP API", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		home := filepath.Join(t.TempDir(), "recover-unknown-home")
		workDir := filepath.Join(t.TempDir(), "recover-unknown-ws")
		if err := os.MkdirAll(workDir, 0o750); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		if err := os.WriteFile(filepath.Join(workDir, "danger1.txt"), []byte("untouched-1\n"), 0o600); err != nil {
			t.Fatalf("WriteFile danger1.txt: %v", err)
		}
		if err := os.WriteFile(filepath.Join(workDir, "danger2.txt"), []byte("untouched-2\n"), 0o600); err != nil {
			t.Fatalf("WriteFile danger2.txt: %v", err)
		}

		// Phase 1: Seed two interrupted side_effect=true running actions in SQLite.
		st, err := store.Open(filepath.Join(home, "state.db"))
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		wsMgr, err := workspace.NewManager(st, workspace.WithScratchRoot(filepath.Join(home, "scratch")))
		if err != nil {
			_ = st.Close()
			t.Fatalf("workspace.NewManager: %v", err)
		}
		if err := st.RegisterMigration(workspace.MigrationNamespace, workspace.Migrations()); err != nil {
			_ = st.Close()
			t.Fatalf("RegisterMigration: %v", err)
		}
		sess, err := st.CreateSession(ctx, store.Session{Title: "CrashUnknown", ActiveModel: "replay/r1"})
		if err != nil {
			_ = st.Close()
			t.Fatalf("CreateSession: %v", err)
		}
		if _, err := wsMgr.BindSessionDir(ctx, sess.ID, workDir); err != nil {
			_ = st.Close()
			t.Fatalf("BindSessionDir: %v", err)
		}
		run, err := st.CreateRun(ctx, store.Run{SessionID: sess.ID, ToolProfile: string(core.ToolProfileFull), Status: store.RunStatusQueued})
		if err != nil {
			_ = st.Close()
			t.Fatalf("CreateRun: %v", err)
		}
		run, err = st.AcquireRunLease(ctx, run.ID, run.Epoch)
		if err != nil {
			_ = st.Close()
			t.Fatalf("AcquireRunLease: %v", err)
		}
		_, unkActs, err := st.CommitAssistantStepActions(ctx, store.CommitStepActionsParams{
			RunID:         run.ID,
			ExpectedEpoch: run.Epoch,
			StepNo:        1,
			Message: store.StoredMessage{
				Role: model.RoleAssistant,
				Content: []model.ContentBlock{
					{Type: model.BlockTypeToolUse, ToolUseID: "unk_1", ToolName: "write", ToolInput: json.RawMessage(`{"path":"danger1.txt","content":"RERUN_VIOLATION_1"}`)},
					{Type: model.BlockTypeToolUse, ToolUseID: "unk_2", ToolName: "write", ToolInput: json.RawMessage(`{"path":"danger2.txt","content":"RERUN_VIOLATION_2"}`)},
				},
			},
			Actions: []store.Action{
				{ToolUseID: "unk_1", ToolName: "write", ResolvedTarget: "danger1.txt", ArgsJSON: json.RawMessage(`{"path":"danger1.txt","content":"RERUN_VIOLATION_1"}`), SideEffect: true},
				{ToolUseID: "unk_2", ToolName: "write", ResolvedTarget: "danger2.txt", ArgsJSON: json.RawMessage(`{"path":"danger2.txt","content":"RERUN_VIOLATION_2"}`), SideEffect: true},
			},
		})
		if err != nil {
			_ = st.Close()
			t.Fatalf("CommitAssistantStepActions: %v", err)
		}
		act1, act2 := unkActs[0], unkActs[1]
		if _, err := st.TransitionActionState(ctx, store.TransitionActionParams{
			ActionID: act1.ID, ExpectedEpoch: run.Epoch, ToState: store.ActionStateRunning,
		}); err != nil {
			_ = st.Close()
			t.Fatalf("TransitionActionState 1 running: %v", err)
		}
		if _, err := st.TransitionActionState(ctx, store.TransitionActionParams{
			ActionID: act2.ID, ExpectedEpoch: run.Epoch, ToState: store.ActionStateRunning,
		}); err != nil {
			_ = st.Close()
			t.Fatalf("TransitionActionState 2 running: %v", err)
		}
		if err := st.Close(); err != nil {
			t.Fatalf("st.Close: %v", err)
		}

		// Phase 2: Restart with provider that must NEVER be called.
		var llmCalls atomic.Int32
		prov := &dynamicE2EProvider{
			name: "replay-no-call",
			streamFn: func(_ context.Context, _ *model.GenerateRequest) (<-chan model.StreamEvent, error) {
				llmCalls.Add(1)
				return emitE2ESingleTurn(model.StreamEvent{Type: model.StreamEventDone, StopReason: model.StopReasonStop})
			},
		}

		_, api, baseURL := newReliabilityE2EHostAndServer(t, home, cli.HostOptions{}, core.WithProvider("replay", prov))

		// Orphan Run must be finalized as failed and both side-effect actions marked UNKNOWN (zero rerun).
		rawRun, runHdr := api.doJSON(t, http.MethodGet, "/api/runs/"+run.ID, nil, http.StatusOK)
		runDTO := mustDecodeJSON[e2eRunDTO](t, rawRun)
		if runDTO.Status != store.RunStatusFailed {
			t.Fatalf("unknown-action orphan run status = %s, want failed", runDTO.Status)
		}
		if llmCalls.Load() != 0 {
			t.Fatalf("provider was called %d times on UNKNOWN recovery, want 0", llmCalls.Load())
		}
		for _, pair := range [][2]string{{"danger1.txt", "untouched-1\n"}, {"danger2.txt", "untouched-2\n"}} {
			got, err := os.ReadFile(filepath.Join(workDir, pair[0]))
			if err != nil || string(got) != pair[1] {
				t.Fatalf("Invariant #2 violation: %s = (%q, %v), want %q", pair[0], string(got), err, pair[1])
			}
		}

		rawActs, _ := api.doJSON(t, http.MethodGet, "/api/runs/"+run.ID+"/actions", nil, http.StatusOK)
		actsDTO := mustDecodeJSON[e2eRunActionsDTO](t, rawActs)
		if len(actsDTO.Actions) != 2 || actsDTO.Actions[0].State != store.ActionStateUnknown || actsDTO.Actions[1].State != store.ActionStateUnknown {
			t.Fatalf("recovered actions = %+v, want both UNKNOWN", actsDTO.Actions)
		}

		// Open SSE stream from snapshot watermark to verify live action.updated events upon resolution.
		snap := parseSnapshotCursor(t, runHdr)
		sse, _ := openE2ESSE(t, baseURL, url.Values{
			"after_seq":   {strconv.FormatUint(snap.Seq, 10)},
			"instance_id": {snap.InstanceID},
			"session_id":  {sess.ID},
		}, "")
		t.Cleanup(sse.Close)

		// Validation checks on POST /api/actions/{id}/resolve.
		api.doJSON(t, http.MethodPost, "/api/actions/"+act1.ID+"/resolve", map[string]any{"decision": "accepted", "unknown_field": 1}, http.StatusBadRequest)
		api.doJSON(t, http.MethodPost, "/api/actions/"+act1.ID+"/resolve", map[string]any{"decision": "retry"}, http.StatusBadRequest)
		api.doJSON(t, http.MethodPost, "/api/actions/act_missing/resolve", map[string]any{"decision": "accepted"}, http.StatusNotFound)

		type resolvedActionDTO struct {
			ID             string            `json:"id"`
			State          store.ActionState `json:"state"`
			ResultSummary  string            `json:"result_summary"`
			ErrorMessage   string            `json:"error_message"`
			ResultContent  string            `json:"result_content"`
			ResultIsError  bool              `json:"result_is_error"`
			ResultMetadata map[string]string `json:"result_metadata"`
		}

		// Resolve act1 -> accepted.
		rawRes1, _ := api.doJSON(t, http.MethodPost, "/api/actions/"+act1.ID+"/resolve", map[string]any{
			"decision": "accepted",
			"note":     "verified danger1.txt manually",
		}, http.StatusOK)
		res1 := mustDecodeJSON[resolvedActionDTO](t, rawRes1)
		if res1.State != store.ActionStateAccepted || res1.ResultIsError || res1.ResultSummary != "verified danger1.txt manually" ||
			res1.ResultMetadata["resolution_decision"] != "accepted" || res1.ResultMetadata["resolution_note"] != "verified danger1.txt manually" {
			t.Fatalf("resolved act1 DTO = %+v", res1)
		}
		// Repeating resolution on now-ACCEPTED action must fail with 409 invalid_transition.
		rawDup, _ := api.doJSON(t, http.MethodPost, "/api/actions/"+act1.ID+"/resolve", map[string]any{"decision": "discarded"}, http.StatusConflict)
		dupErr := mustDecodeJSON[server.ErrorEnvelope](t, rawDup)
		if dupErr.Error.Code != server.ErrCodeInvalidTransition {
			t.Fatalf("repeat resolve error code = %q, want %q", dupErr.Error.Code, server.ErrCodeInvalidTransition)
		}

		// Resolve act2 -> discarded (BLOCKED).
		rawRes2, _ := api.doJSON(t, http.MethodPost, "/api/actions/"+act2.ID+"/resolve", map[string]any{
			"decision": "discarded",
			"note":     "discarded danger2.txt",
		}, http.StatusOK)
		res2 := mustDecodeJSON[resolvedActionDTO](t, rawRes2)
		if res2.State != store.ActionStateBlocked || !res2.ResultIsError || res2.ErrorMessage != "discarded danger2.txt" ||
			res2.ResultMetadata["resolution_decision"] != "discarded" || res2.ResultMetadata["resolution_note"] != "discarded danger2.txt" {
			t.Fatalf("resolved act2 DTO = %+v", res2)
		}

		// Verify SSE delivered both action.updated frames.
		seenSSE := map[string]store.ActionState{}
		deadline := time.Now().Add(5 * time.Second)
		for len(seenSSE) < 2 && time.Now().Before(deadline) {
			frame, ok := sse.nextFrame(t, time.Until(deadline))
			if !ok {
				break
			}
			if frame.Event.Type != core.EventActionUpdated {
				continue
			}
			var data core.ActionEventData
			if err := json.Unmarshal(frame.Event.Data, &data); err != nil {
				t.Fatalf("unmarshal ActionEventData: %v", err)
			}
			if data.ActionID == act1.ID || data.ActionID == act2.ID {
				seenSSE[data.ActionID] = data.State
			}
		}
		if seenSSE[act1.ID] != store.ActionStateAccepted || seenSSE[act2.ID] != store.ActionStateBlocked {
			t.Fatalf("SSE action.updated states = %+v, want act1=ACCEPTED act2=BLOCKED", seenSSE)
		}

		// Verify persisted state via GET /api/runs/{id}/actions.
		rawFinalActs, _ := api.doJSON(t, http.MethodGet, "/api/runs/"+run.ID+"/actions", nil, http.StatusOK)
		finalActs := mustDecodeJSON[e2eRunActionsDTO](t, rawFinalActs)
		if finalActs.Actions[0].State != store.ActionStateAccepted || finalActs.Actions[1].State != store.ActionStateBlocked {
			t.Fatalf("persisted final action states = %+v, want [ACCEPTED, BLOCKED]", finalActs.Actions)
		}
	})
}

// TestE2EReliabilityBackgroundTaskWaitFreesWorkerAndWakesOnce verifies Slice 2C background wakeup:
//  1. With core.WithWorkerCount(1), Session A starts a background bash task and calls `task wait`,
//     suspending Run A and releasing the sole scheduler Worker;
//  2. While Session A's background task is still running, Session B submits a message and completes
//     immediately on that same single Worker (proving zero worker starvation);
//  3. When Session A's background task exits, ProcessManager's WithOnTaskChange bridge notifies
//     Runtime.NotifyTaskCompleted, waking original Run A exactly once (idempotent on duplicate
//     notifications) to finish cleanly.
func TestE2EReliabilityBackgroundTaskWaitFreesWorkerAndWakesOnce(t *testing.T) {
	t.Parallel()

	releaseFile := filepath.Join(t.TempDir(), "bg-task-release.flag")
	waitCmd := fmt.Sprintf("while [ ! -f %q ]; do sleep 0.05; done; echo BG_TASK_DONE", releaseFile)
	if runtime.GOOS == "windows" {
		waitCmd = `cmd /c "for /l %i in (1,0,2) do @(if exist "` + releaseFile + `" (echo BG_TASK_DONE & exit /b 0) else (ping -n 1 127.0.0.1 >nul))"`
	}

	var (
		mu             sync.Mutex
		sessACalls     int
		sessBCalls     int
		capturedTaskID string
		step3SawWakeup bool
	)

	prov := &dynamicE2EProvider{
		name: "replay-bg-wait",
		streamFn: func(_ context.Context, req *model.GenerateRequest) (<-chan model.StreamEvent, error) {
			// Distinguish Session A vs Session B by the initial user prompt text.
			isSessionB := false
			for _, m := range req.Messages {
				if m.Role == model.RoleUser {
					for _, blk := range m.Content {
						if blk.Type == model.BlockTypeText && strings.Contains(blk.Text, "SESSION_B_PING") {
							isSessionB = true
						}
					}
				}
			}
			if isSessionB {
				mu.Lock()
				sessBCalls++
				mu.Unlock()
				return emitE2ESingleTurn(
					model.StreamEvent{Type: model.StreamEventTextDelta, Delta: "SESSION_B_PONG"},
					model.StreamEvent{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
				)
			}

			mu.Lock()
			sessACalls++
			callNo := sessACalls
			mu.Unlock()

			switch callNo {
			case 1:
				// Step 1: Launch a slow bash command that detaches into a background task.
				args := e2eJSONRaw(t, map[string]any{
					"command":               waitCmd,
					"foreground_timeout_ms": 50,
				})
				return emitE2ESingleTurn(
					model.StreamEvent{Type: model.StreamEventToolUseStart, ToolUseID: "bg_bash_1", ToolName: "bash"},
					model.StreamEvent{Type: model.StreamEventToolUseDelta, ToolUseID: "bg_bash_1", Delta: string(args)},
					model.StreamEvent{Type: model.StreamEventToolUseEnd, ToolUseID: "bg_bash_1", ToolInput: args},
					model.StreamEvent{Type: model.StreamEventDone, StopReason: model.StopReasonToolUse},
				)
			case 2:
				// Step 2: Extract task_id and call `task wait` to suspend Run A and release the Worker.
				taskID := extractTaskIDFromMessages(req.Messages, "bg_bash_1")
				if taskID == "" {
					return nil, fmt.Errorf("step 2 could not find task_id in tool_result messages")
				}
				mu.Lock()
				capturedTaskID = taskID
				mu.Unlock()
				args := e2eJSONRaw(t, map[string]any{
					"action":  "wait",
					"task_id": taskID,
				})
				return emitE2ESingleTurn(
					model.StreamEvent{Type: model.StreamEventToolUseStart, ToolUseID: "bg_wait_1", ToolName: "task"},
					model.StreamEvent{Type: model.StreamEventToolUseDelta, ToolUseID: "bg_wait_1", Delta: string(args)},
					model.StreamEvent{Type: model.StreamEventToolUseEnd, ToolUseID: "bg_wait_1", ToolInput: args},
					model.StreamEvent{Type: model.StreamEventDone, StopReason: model.StopReasonToolUse},
				)
			default:
				// Step 3 (after targeted wakeup): verify tool_result carries task_completed evidence.
				for _, m := range req.Messages {
					for _, blk := range m.Content {
						if blk.Type == model.BlockTypeToolResult && blk.ToolUseID == "bg_wait_1" &&
							strings.Contains(blk.ToolOutput, "source: task_completed") {
							mu.Lock()
							step3SawWakeup = true
							mu.Unlock()
						}
					}
				}
				return emitE2ESingleTurn(
					model.StreamEvent{Type: model.StreamEventTextDelta, Delta: "Background task completed and Run A resumed cleanly."},
					model.StreamEvent{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
				)
			}
		},
	}

	home := filepath.Join(t.TempDir(), "bg-wait-home")
	host, api, _ := newReliabilityE2EHostAndServer(
		t,
		home,
		cli.HostOptions{
			ProcessOptions: []workspace.ProcessOption{
				workspace.WithDefaultForegroundTimeout(50 * time.Millisecond),
				workspace.WithGracefulStopTimeout(250 * time.Millisecond),
			},
		},
		core.WithWorkerCount(1), // Single Worker strictly proves Run A released the Worker while waiting.
		core.WithProvider("replay", prov),
	)

	rawSessA, _ := api.doJSON(t, http.MethodPost, "/api/sessions", map[string]any{
		"title":        "WaitSessionA",
		"active_model": "replay/r1",
	}, http.StatusCreated)
	sessA := mustDecodeJSON[e2eSessionDTO](t, rawSessA)

	rawSessB, _ := api.doJSON(t, http.MethodPost, "/api/sessions", map[string]any{
		"title":        "ConcurrentSessionB",
		"active_model": "replay/r1",
	}, http.StatusCreated)
	sessB := mustDecodeJSON[e2eSessionDTO](t, rawSessB)

	// Start Run A.
	rawSendA, _ := api.doJSON(t, http.MethodPost, "/api/sessions/"+sessA.ID+"/messages", map[string]any{
		"idempotency_key": "e2e-bg-wait-a",
		"text":            "start background build and wait for it",
	}, http.StatusAccepted)
	sentA := mustDecodeJSON[e2eSendMessageDTO](t, rawSendA)

	// Wait until Run A is suspended in metadata.task_wait (meaning Worker is released).
	type waitRunMeta struct {
		ID       string          `json:"id"`
		Status   store.RunStatus `json:"status"`
		Metadata struct {
			TaskWait *struct {
				TaskID string `json:"task_id"`
			} `json:"task_wait"`
		} `json:"metadata"`
	}
	var runAID string
	waitForCondition(t, 10*time.Second, "Run A to suspend on task_wait", func() bool {
		if runAID == "" {
			rawInbox, _ := api.doJSON(t, http.MethodGet, "/api/inbox/"+sentA.EventID, nil, http.StatusOK)
			ev := mustDecodeJSON[struct {
				RunID string `json:"run_id"`
			}](t, rawInbox)
			runAID = ev.RunID
		}
		if runAID == "" {
			return false
		}
		rawRun, _ := api.doJSON(t, http.MethodGet, "/api/runs/"+runAID, nil, http.StatusOK)
		r := mustDecodeJSON[waitRunMeta](t, rawRun)
		return r.Status == store.RunStatusRunning && r.Metadata.TaskWait != nil && r.Metadata.TaskWait.TaskID != ""
	})

	// While Run A's background task is STILL running, submit Session B and assert it finishes immediately
	// on the single Worker!
	rawSendB, _ := api.doJSON(t, http.MethodPost, "/api/sessions/"+sessB.ID+"/messages", map[string]any{
		"idempotency_key": "e2e-bg-wait-b",
		"text":            "SESSION_B_PING",
	}, http.StatusAccepted)
	sentB := mustDecodeJSON[e2eSendMessageDTO](t, rawSendB)

	runBID, statusB := waitE2ERunTerminalWithTimeout(t, api, sessB.ID, sentB.EventID, 5*time.Second)
	if statusB != store.RunStatusCompleted {
		t.Fatalf("Session B run %s status = %s, want completed while Session A is suspended", runBID, statusB)
	}

	// Confirm Run A is STILL suspended (not prematurely woken) before releasing the background task.
	rawRunAMid, _ := api.doJSON(t, http.MethodGet, "/api/runs/"+runAID, nil, http.StatusOK)
	runAMid := mustDecodeJSON[waitRunMeta](t, rawRunAMid)
	if runAMid.Status != store.RunStatusRunning || runAMid.Metadata.TaskWait == nil {
		t.Fatalf("Run A unexpectedly changed state before task finished: %+v", runAMid)
	}

	// Now release Session A's background task -> ProcessManager WithOnTaskChange bridge wakes Run A!
	if err := os.WriteFile(releaseFile, []byte("done"), 0o600); err != nil {
		t.Fatalf("WriteFile releaseFile: %v", err)
	}

	gotRunAID, statusA := waitE2ERunTerminalWithTimeout(t, api, sessA.ID, sentA.EventID, 10*time.Second)
	if gotRunAID != runAID || statusA != store.RunStatusCompleted {
		t.Fatalf("Run A after wakeup = (%s, %s), want (%s, completed)", gotRunAID, statusA, runAID)
	}

	mu.Lock()
	gotACalls := sessACalls
	gotBCalls := sessBCalls
	taskID := capturedTaskID
	sawWakeup := step3SawWakeup
	mu.Unlock()

	if gotACalls != 3 {
		t.Fatalf("Session A LLM calls = %d, want exactly 3 (bash -> wait -> single wakeup)", gotACalls)
	}
	if gotBCalls != 1 {
		t.Fatalf("Session B LLM calls = %d, want 1", gotBCalls)
	}
	if !sawWakeup {
		t.Fatalf("Run A Step 3 did not receive source: task_completed tool_result")
	}

	// Duplicate NotifyTaskCompleted for the same (task_id, run_id) must be strictly idempotent
	// and never wake or spawn a second Run.
	dupRes, err := host.Runtime.NotifyTaskCompleted(context.Background(), core.TaskCompletionEvent{
		TaskID:    taskID,
		SessionID: sessA.ID,
		RunID:     runAID,
		Status:    string(workspace.TaskStatusExited),
	})
	if err != nil || !dupRes.Duplicate || dupRes.Woken {
		t.Fatalf("duplicate NotifyTaskCompleted = (%+v, %v), want Duplicate=true Woken=false", dupRes, err)
	}

	rawRunsPage, _ := api.doJSON(t, http.MethodGet, "/api/sessions/"+sessA.ID+"/runs", nil, http.StatusOK)
	runsPage := mustDecodeJSON[server.PageResponse[e2eRunDTO]](t, rawRunsPage)
	if len(runsPage.Items) != 1 || runsPage.Items[0].ID != runAID || runsPage.Items[0].Status != store.RunStatusCompleted {
		t.Fatalf("Session A runs = %+v, want single completed Run %s", runsPage.Items, runAID)
	}
}
