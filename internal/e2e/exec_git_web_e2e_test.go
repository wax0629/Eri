//go:build e2e

package e2e_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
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

type dynamicE2EProvider struct {
	name     string
	streamFn func(ctx context.Context, req *model.GenerateRequest) (<-chan model.StreamEvent, error)
}

func (p *dynamicE2EProvider) Name() string { return p.name }

func (p *dynamicE2EProvider) Stream(ctx context.Context, req *model.GenerateRequest) (<-chan model.StreamEvent, error) {
	return p.streamFn(ctx, req)
}

func runE2EGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	fullArgs := append([]string{"-c", "commit.gpgsign=false", "-c", "tag.gpgSign=false"}, args...)
	cmd := exec.Command("git", fullArgs...)
	cmd.Dir = dir
	env := make([]string, 0, len(os.Environ())+7)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "GIT_") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=E2E Author",
		"GIT_AUTHOR_EMAIL=e2e@example.com",
		"GIT_COMMITTER_NAME=E2E Committer",
		"GIT_COMMITTER_EMAIL=e2e@example.com",
		"LC_ALL=C",
	)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
	}
	return string(out)
}

func initE2ECalcGitRepo(t *testing.T) (repoDir, seedCalcGo string) {
	t.Helper()
	repoDir = filepath.Join(t.TempDir(), "calc-repo")
	if err := os.MkdirAll(repoDir, 0o750); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	seedCalcGo = "package calc\n\nfunc Add(a, b int) int {\n\treturn a - b\n}\n"
	goMod := "module example.com/calc\n\ngo 1.24\n"
	calcTest := "package calc\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) {\n\tif got := Add(2, 3); got != 5 {\n\t\tt.Fatalf(\"Add(2, 3) = %d, want 5\", got)\n\t}\n}\n"

	for name, content := range map[string]string{
		"go.mod":       goMod,
		"calc.go":      seedCalcGo,
		"calc_test.go": calcTest,
	} {
		if err := os.WriteFile(filepath.Join(repoDir, name), []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	runE2EGit(t, repoDir, "init")
	runE2EGit(t, repoDir, "symbolic-ref", "HEAD", "refs/heads/main")
	runE2EGit(t, repoDir, "add", "go.mod", "calc.go", "calc_test.go")
	runE2EGit(t, repoDir, "commit", "-m", "seed failing calc test")
	return repoDir, seedCalcGo
}

func e2eLongSleepCmd() string {
	if runtime.GOOS == "windows" {
		return "ping -n 45 127.0.0.1 >nul"
	}
	return "sleep 45"
}

func e2eInteractiveEchoCmd() string {
	if runtime.GOOS == "windows" {
		return `cmd /d /v:on /c "echo BOOT:READY& for /l %i in (1,0,2) do @(set line=& set /p line=& if errorlevel 1 (exit /b 0) else echo REPLY:!line!)"`
	}
	return `printf 'BOOT:READY\n'; while IFS= read -r line; do printf 'REPLY:%s\n' "$line"; done`
}

var taskIDLineRe = regexp.MustCompile(`task_id:\s*(\S+)`)

func extractTaskIDFromMessages(msgs []model.Message, toolUseID string) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		for _, blk := range msgs[i].Content {
			if blk.Type == model.BlockTypeToolResult && blk.ToolUseID == toolUseID {
				if m := taskIDLineRe.FindStringSubmatch(blk.ToolOutput); len(m) == 2 {
					return m[1]
				}
			}
		}
	}
	return ""
}

func isUnixPIDAliveE2E(pid int) bool {
	if pid <= 0 {
		return false
	}
	return exec.Command("kill", "-0", strconv.Itoa(pid)).Run() == nil
}

func waitE2ERunTerminalWithTimeout(t *testing.T, api *e2eAPIClient, sessionID, eventID string, timeout time.Duration) (string, store.RunStatus) {
	t.Helper()
	type inboxDTO struct {
		RunID string `json:"run_id"`
	}
	type runDTO struct {
		ID     string          `json:"id"`
		Status store.RunStatus `json:"status"`
	}

	deadline := time.Now().Add(timeout)
	var runID string
	for time.Now().Before(deadline) {
		if runID == "" {
			raw, _ := api.doJSON(t, http.MethodGet, "/api/inbox/"+eventID, nil, http.StatusOK)
			if ev := mustDecodeJSON[inboxDTO](t, raw); ev.RunID != "" {
				runID = ev.RunID
			}
		}
		if runID != "" {
			raw, _ := api.doJSON(t, http.MethodGet, "/api/runs/"+runID, nil, http.StatusOK)
			r := mustDecodeJSON[runDTO](t, raw)
			if r.Status.IsTerminal() {
				return r.ID, r.Status
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting %s for session %s event %s (run=%q) to reach terminal status", timeout, sessionID, eventID, runID)
	return "", ""
}

// TestE2EPreview2CodingLoopWorktreeBashGit exercises the complete Preview 2 offline $0 coding loop:
//  1. Real `eri serve` declares ["core", "pkg/modules/reliability", "pkg/modules/web", "pkg/modules/workspace"] and mounts
//     Git, Worktree, and Tasks endpoints;
//  2. ReplayProvider + isolated managed Git worktree: read failing test -> bash reproduces failure ->
//     edit fixes code -> bash re-runs `go test ./...` and passes while keeping main repo untouched;
//  3. GET /api/sessions/{id}/git/status and /git/diff verify real worktree edits;
//  4. DELETE /worktree rejects dirty worktree (409 worktree_dirty) and succeeds with ?force=true;
//  5. Invariant #3 (#5 §3.2 #3): externally deleting a session's managed worktree causes bash,
//     /git/status, /git/diff, and /files to fail explicitly with dedicated_workspace_missing without
//     falling back to the project repository or scratch directory;
//  6. Invariant #5 (#5 §3.2 #5): Layer 1 system prompt & sorted 6 tool definitions remain byte-stable.
func TestE2EPreview2CodingLoopWorktreeBashGit(t *testing.T) {
	t.Parallel()

	// Part A: Boot real `eri serve` CLI entrypoint and verify capabilities + mounted Git/Tasks routes.
	t.Run("real eri serve capabilities and git/tasks routes", func(t *testing.T) {
		t.Parallel()
		serveHome := filepath.Join(t.TempDir(), "real-serve-preview2-home")
		serveCtx, cancelServe := context.WithCancel(context.Background())
		var stdout, stderr bytes.Buffer
		doneCh := make(chan int, 1)
		go func() {
			doneCh <- cli.Run(serveCtx, []string{"serve", "--home", serveHome, "--addr", "127.0.0.1:0"}, &stdout, &stderr)
		}()
		t.Cleanup(func() {
			cancelServe()
			if code := <-doneCh; code != 0 {
				t.Errorf("eri serve exit code = %d, want 0 (stderr=%q)", code, stderr.String())
			}
		})

		var ep core.ServerEndpoint
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
			var err error
			ep, err = core.ReadServerEndpoint(serveHome)
			if err == nil && ep.Addr != "" {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if ep.Addr == "" {
			t.Fatalf("eri serve did not publish server.json (stderr=%q)", stderr.String())
		}

		api := newE2EAPIClient("http://" + ep.Addr)
		rawCaps, _ := api.doJSON(t, http.MethodGet, "/api/capabilities", nil, http.StatusOK)
		caps := mustDecodeJSON[server.Capabilities](t, rawCaps)
		wantMods := []string{"core", reliability.CapabilityModule, web.CapabilityModule, workspace.CapabilityModule}
		for _, wantMod := range wantMods {
			if !slices.Contains(caps.Modules, wantMod) {
				t.Fatalf("real eri serve GET /api/capabilities modules = %v, missing %q", caps.Modules, wantMod)
			}
		}

		// Verify Git & Tasks endpoints are mounted (not 404).
		rawSess, _ := api.doJSON(t, http.MethodPost, "/api/sessions", map[string]any{"title": "RealServeCheck"}, http.StatusCreated)
		sess := mustDecodeJSON[struct {
			ID string `json:"id"`
		}](t, rawSess)
		rawGitSt, _ := api.doJSON(t, http.MethodGet, "/api/sessions/"+sess.ID+"/git/status", nil, http.StatusOK)
		gitSt := mustDecodeJSON[struct {
			IsGitRepo bool `json:"is_git_repo"`
		}](t, rawGitSt)
		if gitSt.IsGitRepo {
			t.Fatalf("unbound scratch dir reported is_git_repo=true")
		}
		rawTasks, _ := api.doJSON(t, http.MethodGet, "/api/sessions/"+sess.ID+"/tasks", nil, http.StatusOK)
		tasksResp := mustDecodeJSON[struct {
			SessionID string `json:"session_id"`
			Tasks     []any  `json:"tasks"`
		}](t, rawTasks)
		if tasksResp.SessionID != sess.ID || len(tasksResp.Tasks) != 0 {
			t.Fatalf("GET /tasks = %+v", tasksResp)
		}
	})

	// Part B: Full Preview 2 ReplayProvider coding closed loop + Invariant #3 & #5 verification.
	home := filepath.Join(t.TempDir(), "preview2-e2e-home")
	repoDir, seedCalcGo := initE2ECalcGitRepo(t)
	vSeed := workspace.ContentVersion([]byte(seedCalcGo))

	replay := &capturingReplayProvider{
		inner: model.NewReplayProvider([]model.ReplayTurn{
			// Run 1 Step 1: read calc.go and calc_test.go in parallel.
			{
				Events: []model.StreamEvent{
					{Type: model.StreamEventToolUseStart, ToolUseID: "tu_r_calc", ToolName: "read"},
					{Type: model.StreamEventToolUseEnd, ToolUseID: "tu_r_calc", ToolName: "read", ToolInput: e2eJSONRaw(t, map[string]any{"path": "calc.go"})},
					{Type: model.StreamEventToolUseStart, ToolUseID: "tu_r_test", ToolName: "read"},
					{Type: model.StreamEventToolUseEnd, ToolUseID: "tu_r_test", ToolName: "read", ToolInput: e2eJSONRaw(t, map[string]any{"path": "calc_test.go"})},
					{Type: model.StreamEventDone, StopReason: model.StopReasonToolUse},
				},
			},
			// Run 1 Step 2: bash runs `go test ./...` and observes failure.
			{
				Events: []model.StreamEvent{
					{Type: model.StreamEventToolUseStart, ToolUseID: "tu_b_fail", ToolName: "bash"},
					{Type: model.StreamEventToolUseEnd, ToolUseID: "tu_b_fail", ToolName: "bash", ToolInput: e2eJSONRaw(t, map[string]any{
						"command":               "go test ./...",
						"foreground_timeout_ms": 30000,
					})},
					{Type: model.StreamEventDone, StopReason: model.StopReasonToolUse},
				},
			},
			// Run 1 Step 3: edit fixes calc.go with expected_version.
			{
				Events: []model.StreamEvent{
					{Type: model.StreamEventToolUseStart, ToolUseID: "tu_e_fix", ToolName: "edit"},
					{Type: model.StreamEventToolUseEnd, ToolUseID: "tu_e_fix", ToolName: "edit", ToolInput: e2eJSONRaw(t, map[string]any{
						"path":             "calc.go",
						"old_text":         "\treturn a - b",
						"new_text":         "\treturn a + b",
						"expected_version": vSeed,
					})},
					{Type: model.StreamEventDone, StopReason: model.StopReasonToolUse},
				},
			},
			// Run 1 Step 4: bash re-runs `go test ./...` and confirms PASS.
			{
				Events: []model.StreamEvent{
					{Type: model.StreamEventToolUseStart, ToolUseID: "tu_b_pass", ToolName: "bash"},
					{Type: model.StreamEventToolUseEnd, ToolUseID: "tu_b_pass", ToolName: "bash", ToolInput: e2eJSONRaw(t, map[string]any{
						"command":               "go test ./...",
						"foreground_timeout_ms": 30000,
					})},
					{Type: model.StreamEventDone, StopReason: model.StopReasonToolUse},
				},
			},
			// Run 1 Step 5: final summary.
			{
				Events: []model.StreamEvent{
					{Type: model.StreamEventTextDelta, Delta: "Fixed Add in calc.go and verified go test passes."},
					{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
				},
			},
			// Run 2 Step 1 (after external worktree deletion): bash must fail with dedicated_workspace_missing.
			{
				Events: []model.StreamEvent{
					{Type: model.StreamEventToolUseStart, ToolUseID: "tu_b_missing", ToolName: "bash"},
					{Type: model.StreamEventToolUseEnd, ToolUseID: "tu_b_missing", ToolName: "bash", ToolInput: e2eJSONRaw(t, map[string]any{"command": "echo should-not-run"})},
					{Type: model.StreamEventDone, StopReason: model.StopReasonToolUse},
				},
			},
			// Run 2 Step 2: report missing worktree.
			{
				Events: []model.StreamEvent{
					{Type: model.StreamEventTextDelta, Delta: "Dedicated worktree is missing; refusing fallback."},
					{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
				},
			},
			// Run 2 Step 3: confirm blocker in response to CompletionChecker follow-up (converges on unchanged gap).
			{
				Events: []model.StreamEvent{
					{Type: model.StreamEventTextDelta, Delta: "Blocker: dedicated worktree is missing on disk; refusing fallback."},
					{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
				},
			},
		}),
	}

	host, err := cli.NewHostRuntime(
		home,
		core.WithDefaultModel("replay/r1"),
		core.WithProvider("replay", replay),
		core.WithWorkerCount(1),
		core.WithPollInterval(10*time.Millisecond),
	)
	if err != nil {
		t.Fatalf("cli.NewHostRuntime: %v", err)
	}
	if err := host.Runtime.Models().UpsertProvider("replay", testkit.ProviderCfg(
		"Replay", model.WireAPIOpenAICompletions, "https://replay.local/v1", testkit.ModelCfg("r1"),
	)); err != nil {
		_ = host.Close()
		t.Fatalf("UpsertProvider: %v", err)
	}
	if err := host.Runtime.Start(context.Background()); err != nil {
		_ = host.Close()
		t.Fatalf("Runtime.Start: %v", err)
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
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		srv.Close()
		ts.Close()
		if err := host.Close(); err != nil {
			t.Errorf("host.Close: %v", err)
		}
	})

	api := newE2EAPIClient(ts.URL)

	// 1. Capabilities check.
	rawCaps, _ := api.doJSON(t, http.MethodGet, "/api/capabilities", nil, http.StatusOK)
	caps := mustDecodeJSON[server.Capabilities](t, rawCaps)
	wantMods := []string{"core", reliability.CapabilityModule, web.CapabilityModule, workspace.CapabilityModule}
	for _, wantMod := range wantMods {
		if !slices.Contains(caps.Modules, wantMod) {
			t.Fatalf("GET /api/capabilities modules = %v, missing %q", caps.Modules, wantMod)
		}
	}

	// 2. Create project, bind temp Git repo, create session, and create managed worktree.
	rawProj, _ := api.doJSON(t, http.MethodPost, "/api/projects", map[string]any{"name": "Preview2Proj"}, http.StatusCreated)
	proj := mustDecodeJSON[struct {
		ID string `json:"id"`
	}](t, rawProj)
	api.doJSON(t, http.MethodPut, "/api/projects/"+proj.ID+"/workspace", map[string]any{"root_path": repoDir}, http.StatusOK)

	rawSess, _ := api.doJSON(t, http.MethodPost, "/api/sessions", map[string]any{
		"project_id":   proj.ID,
		"title":        "Preview2CodingSession",
		"active_model": "replay/r1",
	}, http.StatusCreated)
	sess := mustDecodeJSON[struct {
		ID string `json:"id"`
	}](t, rawSess)

	rawWT, _ := api.doJSON(t, http.MethodPost, "/api/sessions/"+sess.ID+"/worktree", map[string]any{
		"branch": "feat/fix-add",
	}, http.StatusCreated)
	wt := mustDecodeJSON[struct {
		Path   string `json:"path"`
		Branch string `json:"branch"`
	}](t, rawWT)
	if wt.Path == "" || wt.Branch != "feat/fix-add" {
		t.Fatalf("POST /worktree = %+v", wt)
	}

	// 3. Execute coding Run in isolated worktree.
	rawSend1, _ := api.doJSON(t, http.MethodPost, "/api/sessions/"+sess.ID+"/messages", map[string]any{
		"idempotency_key": "e2e-preview2-fix",
		"text":            "fix failing calc test in worktree",
	}, http.StatusAccepted)
	sent1 := mustDecodeJSON[struct {
		EventID string `json:"event_id"`
	}](t, rawSend1)
	// Run 1 executes two real `go test ./...` compiles; allow generous headroom under parallel -race CI load.
	run1ID, run1Status := waitE2ERunTerminalWithTimeout(t, api, sess.ID, sent1.EventID, 45*time.Second)
	if run1Status != store.RunStatusCompleted {
		t.Fatalf("Run 1 status = %q, want completed", run1Status)
	}

	// Verify actions: read x2 OK, bash #1 failed (non_zero_exit), edit OK with edit_diff_ref, bash #2 passed (exit_code=0).
	rawActs1, _ := api.doJSON(t, http.MethodGet, "/api/runs/"+run1ID+"/actions", nil, http.StatusOK)
	acts1 := mustDecodeJSON[wsE2ERunActionsDTO](t, rawActs1)
	if len(acts1.Actions) != 5 {
		t.Fatalf("Run 1 actions len = %d, want 5 (%+v)", len(acts1.Actions), acts1.Actions)
	}
	if !acts1.Actions[2].ResultIsError || acts1.Actions[2].ResultMetadata["error_code"] != "non_zero_exit" {
		t.Fatalf("first go test action = %+v, want non_zero_exit", acts1.Actions[2])
	}
	if acts1.Actions[3].ToolName != "edit" || acts1.Actions[3].ResultIsError || acts1.Actions[3].EditDiffRef == "" {
		t.Fatalf("edit action = %+v, want ACCEPTED with edit_diff_ref", acts1.Actions[3])
	}
	if acts1.Actions[4].ToolName != "bash" || acts1.Actions[4].ResultIsError || acts1.Actions[4].ResultMetadata["exit_code"] != "0" {
		t.Fatalf("second go test action = %+v, want exit_code=0", acts1.Actions[4])
	}

	// Main project repo MUST remain untouched while worktree has the fix!
	mainRepoCalc, err := os.ReadFile(filepath.Join(repoDir, "calc.go"))
	if err != nil || string(mainRepoCalc) != seedCalcGo {
		t.Fatalf("main repo calc.go was modified (%q, %v); worktree isolation broken", string(mainRepoCalc), err)
	}

	// 4. Inspect Git status & diff on session worktree.
	rawSt, _ := api.doJSON(t, http.MethodGet, "/api/sessions/"+sess.ID+"/git/status", nil, http.StatusOK)
	gitSt := mustDecodeJSON[struct {
		IsGitRepo       bool   `json:"is_git_repo"`
		Branch          string `json:"branch"`
		IsWorktree      bool   `json:"is_worktree"`
		ManagedWorktree bool   `json:"managed_worktree"`
		Clean           bool   `json:"clean"`
		Entries         []struct {
			Path     string `json:"path"`
			Unstaged bool   `json:"unstaged"`
		} `json:"entries"`
	}](t, rawSt)
	if !gitSt.IsGitRepo || !gitSt.IsWorktree || !gitSt.ManagedWorktree || gitSt.Branch != "feat/fix-add" ||
		gitSt.Clean || len(gitSt.Entries) != 1 || gitSt.Entries[0].Path != "calc.go" || !gitSt.Entries[0].Unstaged {
		t.Fatalf("session git/status = %+v", gitSt)
	}

	rawDiff, _ := api.doJSON(t, http.MethodGet, "/api/sessions/"+sess.ID+"/git/diff?path=calc.go", nil, http.StatusOK)
	gitDiff := mustDecodeJSON[struct {
		Path         string `json:"path"`
		Patch        string `json:"patch"`
		OldContent   string `json:"old_content"`
		NewContent   string `json:"new_content"`
		AddedLines   int    `json:"added_lines"`
		RemovedLines int    `json:"removed_lines"`
	}](t, rawDiff)
	if gitDiff.Path != "calc.go" || gitDiff.AddedLines != 1 || gitDiff.RemovedLines != 1 ||
		!strings.Contains(gitDiff.Patch, "-\treturn a - b") || !strings.Contains(gitDiff.Patch, "+\treturn a + b") ||
		!strings.Contains(gitDiff.NewContent, "return a + b") {
		t.Fatalf("session git/diff = %+v", gitDiff)
	}

	// 5. Dirty worktree cleanup requires ?force=true.
	rawDirtyDel, _ := api.doJSON(t, http.MethodDelete, "/api/sessions/"+sess.ID+"/worktree", nil, http.StatusConflict)
	if env := mustDecodeJSON[server.ErrorEnvelope](t, rawDirtyDel); env.Error.Code != server.ErrCodeWorktreeDirty {
		t.Fatalf("DELETE dirty worktree error = %+v, want worktree_dirty", env.Error)
	}
	api.doJSON(t, http.MethodDelete, "/api/sessions/"+sess.ID+"/worktree?force=true", nil, http.StatusNoContent)
	if _, err := os.Stat(wt.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("worktree directory still exists after DELETE?force=true: %v", err)
	}

	// 6. Invariant #3 regression: external deletion of managed worktree blocks bash, git/status, git/diff, /files.
	rawWT2, _ := api.doJSON(t, http.MethodPost, "/api/sessions/"+sess.ID+"/worktree", map[string]any{}, http.StatusCreated)
	wt2 := mustDecodeJSON[struct {
		Path string `json:"path"`
	}](t, rawWT2)
	if err := os.RemoveAll(wt2.Path); err != nil {
		t.Fatalf("remove wt2 externally: %v", err)
	}

	for _, path := range []string{
		"/api/sessions/" + sess.ID + "/git/status",
		"/api/sessions/" + sess.ID + "/git/diff?path=calc.go",
		"/api/sessions/" + sess.ID + "/files",
	} {
		rawErr, _ := api.doJSON(t, http.MethodGet, path, nil, http.StatusUnprocessableEntity)
		if env := mustDecodeJSON[server.ErrorEnvelope](t, rawErr); env.Error.Code != server.ErrCodeDedicatedWorkspaceMissing {
			t.Fatalf("GET %s error = %+v, want dedicated_workspace_missing", path, env.Error)
		}
	}

	rawSend2, _ := api.doJSON(t, http.MethodPost, "/api/sessions/"+sess.ID+"/messages", map[string]any{
		"idempotency_key": "e2e-preview2-missing-wt",
		"text":            "run bash after worktree vanished",
	}, http.StatusAccepted)
	sent2 := mustDecodeJSON[struct {
		EventID string `json:"event_id"`
	}](t, rawSend2)
	run2ID, run2Status := waitE2ERunTerminal(t, api, sess.ID, sent2.EventID)
	if run2Status != store.RunStatusCompleted {
		t.Fatalf("Run 2 status = %q, want completed", run2Status)
	}
	rawActs2, _ := api.doJSON(t, http.MethodGet, "/api/runs/"+run2ID+"/actions", nil, http.StatusOK)
	acts2 := mustDecodeJSON[wsE2ERunActionsDTO](t, rawActs2)
	if len(acts2.Actions) != 1 || !acts2.Actions[0].ResultIsError || acts2.Actions[0].ResultMetadata["error_code"] != "dedicated_workspace_missing" {
		t.Fatalf("bash action on missing worktree = %+v, want error_code=dedicated_workspace_missing", acts2.Actions)
	}

	// 7. Invariant #5: Layer 1 system prompt and sorted 6 tools stay byte-identical across all turns.
	reqs := replay.Requests()
	if len(reqs) != 8 {
		t.Fatalf("observed %d LLM requests, want 8", len(reqs))
	}
	wantToolOrder := []string{"bash", "edit", "read", "search", "task", "write"}
	var baselineTools []byte
	for i, req := range reqs {
		if req.System != cli.DefaultLayer1SystemPrompt {
			t.Fatalf("request[%d] system prompt drifted", i)
		}
		var names []string
		for _, td := range req.Tools {
			names = append(names, td.Name)
		}
		if !slices.Equal(names, wantToolOrder) {
			t.Fatalf("request[%d] tools = %v, want %v", i, names, wantToolOrder)
		}
		enc, _ := json.Marshal(req.Tools)
		if i == 0 {
			baselineTools = enc
		} else if !bytes.Equal(baselineTools, enc) {
			t.Fatalf("request[%d] tool definitions drifted", i)
		}
	}
}

// TestE2EBackgroundProcessLifecycleAndReaping verifies the full background process lifecycle:
//  1. bash auto-backgrounds past foreground_timeout_ms -> task tool lists, inspects status, sends
//     stdin input, reads incremental output, and stops the process;
//  2. daemon=true process survives normal Run completion;
//  3. Run Abort (POST /api/runs/{id}/abort) reaps non-daemon tasks of that Run while preserving
//     both earlier and same-Run daemon=true services;
//  4. Session archive (PATCH /api/sessions/{id} archived=true) reaps ALL tasks of that session
//     (including daemons) while preserving another session's daemon;
//  5. Runtime.Shutdown / host.Close reaps remaining daemons and process groups with zero orphans.
func TestE2EBackgroundProcessLifecycleAndReaping(t *testing.T) {
	t.Parallel()

	home := filepath.Join(t.TempDir(), "proc-e2e-home")
	abortGateEntered := make(chan struct{})

	var (
		mu             sync.Mutex
		stepIdx        int
		interactiveTID string
		host           *cli.HostRuntime
	)

	prov := &dynamicE2EProvider{
		name: "replay",
		streamFn: func(ctx context.Context, req *model.GenerateRequest) (<-chan model.StreamEvent, error) {
			mu.Lock()
			stepIdx++
			cur := stepIdx
			mu.Unlock()

			ch := make(chan model.StreamEvent, 12)
			switch cur {
			// Run 1 (Session A): start interactive echo process (auto-backgrounds) + a daemon service.
			case 1:
				ch <- model.StreamEvent{Type: model.StreamEventToolUseStart, ToolUseID: "tu_bg_echo", ToolName: "bash"}
				ch <- model.StreamEvent{Type: model.StreamEventToolUseEnd, ToolUseID: "tu_bg_echo", ToolName: "bash", ToolInput: e2eJSONRaw(t, map[string]any{
					"command":               e2eInteractiveEchoCmd(),
					"foreground_timeout_ms": 100,
				})}
				ch <- model.StreamEvent{Type: model.StreamEventToolUseStart, ToolUseID: "tu_bg_daemon1", ToolName: "bash"}
				ch <- model.StreamEvent{Type: model.StreamEventToolUseEnd, ToolUseID: "tu_bg_daemon1", ToolName: "bash", ToolInput: e2eJSONRaw(t, map[string]any{
					"command":               e2eLongSleepCmd(),
					"foreground_timeout_ms": 80,
					"daemon":                true,
				})}
				ch <- model.StreamEvent{Type: model.StreamEventDone, StopReason: model.StopReasonToolUse}
				close(ch)
				return ch, nil

			// Run 1 Step 2: send input to interactive task + list tasks.
			case 2:
				tid := extractTaskIDFromMessages(req.Messages, "tu_bg_echo")
				mu.Lock()
				interactiveTID = tid
				mu.Unlock()
				ch <- model.StreamEvent{Type: model.StreamEventToolUseStart, ToolUseID: "tu_task_list", ToolName: "task"}
				ch <- model.StreamEvent{Type: model.StreamEventToolUseEnd, ToolUseID: "tu_task_list", ToolName: "task", ToolInput: e2eJSONRaw(t, map[string]any{
					"action": "list",
				})}
				ch <- model.StreamEvent{Type: model.StreamEventToolUseStart, ToolUseID: "tu_task_in", ToolName: "task"}
				ch <- model.StreamEvent{Type: model.StreamEventToolUseEnd, ToolUseID: "tu_task_in", ToolName: "task", ToolInput: e2eJSONRaw(t, map[string]any{
					"action":  "input",
					"task_id": tid,
					"data":    "e2e-ping",
				})}
				ch <- model.StreamEvent{Type: model.StreamEventDone, StopReason: model.StopReasonToolUse}
				close(ch)
				return ch, nil

			// Run 1 Step 3: poll until echo flushes to output buffer, read output, then stop interactive task.
			case 3:
				mu.Lock()
				tid := interactiveTID
				mu.Unlock()
				if host != nil && host.Processes != nil && tid != "" {
					deadline := time.Now().Add(3 * time.Second)
					for time.Now().Before(deadline) {
						out, outErr := host.Processes.ReadTaskOutput(workspace.TaskOutputRequest{
							TaskID: tid,
							Offset: 0,
						})
						if outErr == nil && strings.Contains(out.Output, "REPLY:e2e-ping") {
							break
						}
						select {
						case <-ctx.Done():
							close(ch)
							return ch, ctx.Err()
						case <-time.After(15 * time.Millisecond):
						}
					}
				}
				ch <- model.StreamEvent{Type: model.StreamEventToolUseStart, ToolUseID: "tu_task_out", ToolName: "task"}
				ch <- model.StreamEvent{Type: model.StreamEventToolUseEnd, ToolUseID: "tu_task_out", ToolName: "task", ToolInput: e2eJSONRaw(t, map[string]any{
					"action":  "output",
					"task_id": tid,
					"offset":  0,
				})}
				ch <- model.StreamEvent{Type: model.StreamEventToolUseStart, ToolUseID: "tu_task_stop", ToolName: "task"}
				ch <- model.StreamEvent{Type: model.StreamEventToolUseEnd, ToolUseID: "tu_task_stop", ToolName: "task", ToolInput: e2eJSONRaw(t, map[string]any{
					"action":  "stop",
					"task_id": tid,
				})}
				ch <- model.StreamEvent{Type: model.StreamEventDone, StopReason: model.StopReasonToolUse}
				close(ch)
				return ch, nil

			// Run 1 Step 4: finish Run 1 (leaving daemon1 running across Runs!).
			case 4:
				ch <- model.StreamEvent{Type: model.StreamEventTextDelta, Delta: "interactive-task-managed-and-daemon-running"}
				ch <- model.StreamEvent{Type: model.StreamEventDone, StopReason: model.StopReasonStop}
				close(ch)
				return ch, nil

			// Run 2 (Session A): start one non-daemon temp task and one daemon task, then block for abort.
			case 5:
				ch <- model.StreamEvent{Type: model.StreamEventToolUseStart, ToolUseID: "tu_abort_tmp", ToolName: "bash"}
				ch <- model.StreamEvent{Type: model.StreamEventToolUseEnd, ToolUseID: "tu_abort_tmp", ToolName: "bash", ToolInput: e2eJSONRaw(t, map[string]any{
					"command":               e2eLongSleepCmd(),
					"foreground_timeout_ms": 80,
					"daemon":                false,
				})}
				ch <- model.StreamEvent{Type: model.StreamEventToolUseStart, ToolUseID: "tu_abort_daemon2", ToolName: "bash"}
				ch <- model.StreamEvent{Type: model.StreamEventToolUseEnd, ToolUseID: "tu_abort_daemon2", ToolName: "bash", ToolInput: e2eJSONRaw(t, map[string]any{
					"command":               e2eLongSleepCmd(),
					"foreground_timeout_ms": 80,
					"daemon":                true,
				})}
				ch <- model.StreamEvent{Type: model.StreamEventDone, StopReason: model.StopReasonToolUse}
				close(ch)
				return ch, nil

			case 6:
				close(abortGateEntered)
				go func() {
					defer close(ch)
					<-ctx.Done()
				}()
				return ch, nil

			// Run 3 (Session B): start a daemon service to verify cross-session isolation & Shutdown reap.
			case 7:
				ch <- model.StreamEvent{Type: model.StreamEventToolUseStart, ToolUseID: "tu_sessb_daemon", ToolName: "bash"}
				ch <- model.StreamEvent{Type: model.StreamEventToolUseEnd, ToolUseID: "tu_sessb_daemon", ToolName: "bash", ToolInput: e2eJSONRaw(t, map[string]any{
					"command":               e2eLongSleepCmd(),
					"foreground_timeout_ms": 80,
					"daemon":                true,
				})}
				ch <- model.StreamEvent{Type: model.StreamEventDone, StopReason: model.StopReasonToolUse}
				close(ch)
				return ch, nil

			default:
				ch <- model.StreamEvent{Type: model.StreamEventTextDelta, Delta: "sessb-daemon-ready"}
				ch <- model.StreamEvent{Type: model.StreamEventDone, StopReason: model.StopReasonStop}
				close(ch)
				return ch, nil
			}
		},
	}

	var err error
	host, err = cli.NewHostRuntimeWithOptions(
		home,
		cli.HostOptions{
			ProcessOptions: []workspace.ProcessOption{
				workspace.WithGracefulStopTimeout(250 * time.Millisecond),
			},
		},
		core.WithDefaultModel("replay/r1"),
		core.WithProvider("replay", prov),
		core.WithWorkerCount(1),
		core.WithPollInterval(10*time.Millisecond),
	)
	if err != nil {
		t.Fatalf("NewHostRuntimeWithOptions: %v", err)
	}
	if err := host.Runtime.Models().UpsertProvider("replay", testkit.ProviderCfg(
		"Replay", model.WireAPIOpenAICompletions, "https://replay.local/v1", testkit.ModelCfg("r1"),
	)); err != nil {
		_ = host.Close()
		t.Fatal(err)
	}
	if err := host.Runtime.Start(context.Background()); err != nil {
		_ = host.Close()
		t.Fatal(err)
	}
	srv, err := server.New(
		host.Runtime,
		server.WithWorkspace(host.Workspace),
		server.WithProcesses(host.Processes),
		server.WithGit(host.Git),
	)
	if err != nil {
		_ = host.Close()
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	hostClosed := false
	t.Cleanup(func() {
		srv.Close()
		ts.Close()
		if !hostClosed {
			if err := host.Close(); err != nil {
				t.Errorf("host.Close: %v", err)
			}
		}
	})

	api := newE2EAPIClient(ts.URL)

	rawSessA, _ := api.doJSON(t, http.MethodPost, "/api/sessions", map[string]any{"title": "ProcSessA", "active_model": "replay/r1"}, http.StatusCreated)
	sessA := mustDecodeJSON[struct {
		ID      string `json:"id"`
		Version int64  `json:"version"`
	}](t, rawSessA)
	rawSessB, _ := api.doJSON(t, http.MethodPost, "/api/sessions", map[string]any{"title": "ProcSessB", "active_model": "replay/r1"}, http.StatusCreated)
	sessB := mustDecodeJSON[struct {
		ID string `json:"id"`
	}](t, rawSessB)

	// --- Phase 1: Run 1 exercises bash auto-background -> task list/input/output/stop + daemon survival ---
	rawSend1, _ := api.doJSON(t, http.MethodPost, "/api/sessions/"+sessA.ID+"/messages", map[string]any{
		"idempotency_key": "e2e-proc-run1",
		"text":            "run interactive process and daemon",
	}, http.StatusAccepted)
	sent1 := mustDecodeJSON[struct {
		EventID string `json:"event_id"`
	}](t, rawSend1)
	run1ID, run1Status := waitE2ERunTerminal(t, api, sessA.ID, sent1.EventID)
	if run1Status != store.RunStatusCompleted {
		t.Fatalf("Run 1 status = %q, want completed", run1Status)
	}

	rawActs1, _ := api.doJSON(t, http.MethodGet, "/api/runs/"+run1ID+"/actions", nil, http.StatusOK)
	acts1 := mustDecodeJSON[wsE2ERunActionsDTO](t, rawActs1)
	if len(acts1.Actions) != 6 {
		t.Fatalf("Run 1 actions len = %d, want 6", len(acts1.Actions))
	}
	if acts1.Actions[0].ResultMetadata["backgrounded"] != "true" {
		t.Fatalf("bash echo action not backgrounded: %+v", acts1.Actions[0])
	}
	if !strings.Contains(acts1.Actions[4].ResultContent, "REPLY:e2e-ping") {
		t.Fatalf("task(output) action content = %q, want REPLY:e2e-ping", acts1.Actions[4].ResultContent)
	}
	if acts1.Actions[5].ResultMetadata["status"] != "stopped" {
		t.Fatalf("task(stop) action metadata = %+v, want status=stopped", acts1.Actions[5].ResultMetadata)
	}

	// Verify via HTTP GET /api/sessions/{sessA}/tasks that daemon1 survived Run 1 completion!
	type taskSummary struct {
		TaskID string               `json:"task_id"`
		RunID  string               `json:"run_id"`
		Status workspace.TaskStatus `json:"status"`
		Daemon bool                 `json:"daemon"`
		PID    int                  `json:"pid"`
	}
	rawRun1Tasks, _ := api.doJSON(t, http.MethodGet, "/api/sessions/"+sessA.ID+"/tasks", nil, http.StatusOK)
	run1Tasks := mustDecodeJSON[struct {
		Tasks []taskSummary `json:"tasks"`
	}](t, rawRun1Tasks)
	if len(run1Tasks.Tasks) != 1 || !run1Tasks.Tasks[0].Daemon || run1Tasks.Tasks[0].Status != workspace.TaskStatusRunning {
		t.Fatalf("after Run 1, running tasks = %+v, want 1 surviving daemon", run1Tasks.Tasks)
	}
	daemon1ID := run1Tasks.Tasks[0].TaskID

	// --- Phase 2: Run 2 Abort reaps non-daemon task while keeping daemon1 and daemon2 alive ---
	rawSend2, _ := api.doJSON(t, http.MethodPost, "/api/sessions/"+sessA.ID+"/messages", map[string]any{
		"idempotency_key": "e2e-proc-run2-abort",
		"text":            "start temp and daemon then wait",
	}, http.StatusAccepted)
	sent2 := mustDecodeJSON[struct {
		EventID string `json:"event_id"`
	}](t, rawSend2)

	select {
	case <-abortGateEntered:
	case <-time.After(slice1WaitTimeout):
		t.Fatal("timed out waiting for Run 2 abort gate")
	}

	rawInbox2, _ := api.doJSON(t, http.MethodGet, "/api/inbox/"+sent2.EventID, nil, http.StatusOK)
	run2ID := mustDecodeJSON[struct {
		RunID string `json:"run_id"`
	}](t, rawInbox2).RunID
	api.doJSON(t, http.MethodPost, "/api/runs/"+run2ID+"/abort", map[string]any{}, http.StatusOK)

	_, run2Status := waitE2ERunTerminal(t, api, sessA.ID, sent2.EventID)
	if run2Status != store.RunStatusAborted {
		t.Fatalf("Run 2 status = %q, want aborted", run2Status)
	}

	// Poll until non-daemon task of Run 2 is reaped to stopped; both daemons stay running.
	var (
		nonDaemonReaped bool
		daemon2ID       string
	)
	for deadline := time.Now().Add(4 * time.Second); time.Now().Before(deadline); {
		rawAllA, _ := api.doJSON(t, http.MethodGet, "/api/sessions/"+sessA.ID+"/tasks?include_finished=true", nil, http.StatusOK)
		allA := mustDecodeJSON[struct {
			Tasks []taskSummary `json:"tasks"`
		}](t, rawAllA)
		var tmpStopped, d1Alive, d2Alive bool
		for _, tk := range allA.Tasks {
			switch {
			case tk.TaskID == daemon1ID && tk.Status == workspace.TaskStatusRunning:
				d1Alive = true
			case tk.RunID == run2ID && !tk.Daemon && tk.Status == workspace.TaskStatusStopped:
				tmpStopped = true
			case tk.RunID == run2ID && tk.Daemon && tk.Status == workspace.TaskStatusRunning:
				d2Alive = true
				daemon2ID = tk.TaskID
			}
		}
		if tmpStopped && d1Alive && d2Alive {
			nonDaemonReaped = true
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !nonDaemonReaped || daemon2ID == "" {
		t.Fatalf("Run 2 abort did not reap non-daemon while preserving daemon1=%s and daemon2=%s", daemon1ID, daemon2ID)
	}

	// --- Phase 3: Start Session B daemon, then archive Session A -> reaps Session A daemons only ---
	rawSend3, _ := api.doJSON(t, http.MethodPost, "/api/sessions/"+sessB.ID+"/messages", map[string]any{
		"idempotency_key": "e2e-proc-run3-sessb",
		"text":            "start sessB daemon",
	}, http.StatusAccepted)
	sent3 := mustDecodeJSON[struct {
		EventID string `json:"event_id"`
	}](t, rawSend3)
	if _, st3 := waitE2ERunTerminal(t, api, sessB.ID, sent3.EventID); st3 != store.RunStatusCompleted {
		t.Fatalf("Run 3 status = %q, want completed", st3)
	}

	rawTasksB, _ := api.doJSON(t, http.MethodGet, "/api/sessions/"+sessB.ID+"/tasks", nil, http.StatusOK)
	tasksB := mustDecodeJSON[struct {
		Tasks []taskSummary `json:"tasks"`
	}](t, rawTasksB)
	if len(tasksB.Tasks) != 1 || !tasksB.Tasks[0].Daemon || tasksB.Tasks[0].Status != workspace.TaskStatusRunning {
		t.Fatalf("Session B running tasks = %+v, want 1 daemon", tasksB.Tasks)
	}
	daemonBID := tasksB.Tasks[0].TaskID
	daemonBPID := tasksB.Tasks[0].PID

	// Archive Session A via PATCH /api/sessions/{id}.
	api.doJSON(t, http.MethodPatch, "/api/sessions/"+sessA.ID, map[string]any{
		"version":  sessA.Version,
		"archived": true,
	}, http.StatusOK)

	for _, id := range []string{daemon1ID, daemon2ID} {
		rawTask, _ := api.doJSON(t, http.MethodGet, "/api/tasks/"+id, nil, http.StatusOK)
		tk := mustDecodeJSON[taskSummary](t, rawTask)
		if tk.Status != workspace.TaskStatusStopped {
			t.Fatalf("Session A daemon %s status = %q after archive, want stopped", id, tk.Status)
		}
	}
	rawTaskB, _ := api.doJSON(t, http.MethodGet, "/api/tasks/"+daemonBID, nil, http.StatusOK)
	if tkB := mustDecodeJSON[taskSummary](t, rawTaskB); tkB.Status != workspace.TaskStatusRunning {
		t.Fatalf("Session B daemon %s status = %q after archiving Session A, want still running", daemonBID, tkB.Status)
	}

	// --- Phase 4: Runtime.Shutdown / host.Close reaps remaining Session B daemon ---
	srv.Close()
	ts.Close()
	if err := host.Close(); err != nil {
		t.Fatalf("host.Close: %v", err)
	}
	hostClosed = true

	snapBAfter, err := host.Processes.GetTask(daemonBID)
	if err != nil || snapBAfter.Status != workspace.TaskStatusStopped {
		t.Fatalf("Session B daemon after host.Close = (%+v, %v), want stopped", snapBAfter, err)
	}
	if runtime.GOOS != "windows" && daemonBPID > 0 {
		for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); {
			if !isUnixPIDAliveE2E(daemonBPID) {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if isUnixPIDAliveE2E(daemonBPID) {
			t.Fatalf("Session B daemon PID %d still alive after host.Close (orphan process)", daemonBPID)
		}
	}
}

// TestE2EWebSearchAndReadOfflineResearchLoop verifies the 2F offline Web research closed loop
// using a local httptest.Server:
//  1. Model calls `search` to retrieve traceable sources (`source_trust=untrusted_external_web`);
//  2. Model calls `read(http://.../redirect-guide)` with pagination (offset=1 then offset=next_offset),
//     verifying 302 redirect `final_url`, main-content extraction, and untrusted web framing;
//  3. Model calls `read` on 404, timeout, and binary endpoints and receives accurate structured
//     failure attributions without crashing the Run.
func TestE2EWebSearchAndReadOfflineResearchLoop(t *testing.T) {
	t.Parallel()

	var longArticle strings.Builder
	longArticle.WriteString("<html><head><title>Eri Architecture Guide</title></head><body>")
	longArticle.WriteString("<nav>Navigation noise to ignore</nav><script>console.log('ignore')</script><article>")
	for i := 1; i <= 35; i++ {
		fmt.Fprintf(&longArticle, "<p>Section %02d: Verified microkernel fact number %d.</p>\n", i, i)
	}
	longArticle.WriteString("</article></body></html>")
	longArticleHTML := longArticle.String()

	var webBaseURL string
	webStub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/search":
			w.Header().Set("Content-Type", "application/json")
			resp := map[string]any{
				"results": []map[string]any{
					{
						"title":        "Eri Architecture Guide",
						"url":          webBaseURL + "/redirect-guide",
						"snippet":      "Microkernel architecture and invariants",
						"published_at": "2026-12-10",
					},
					{
						"title":   "Removed Page",
						"url":     webBaseURL + "/missing",
						"snippet": "Legacy broken link",
					},
				},
			}
			_ = json.NewEncoder(w).Encode(resp)
		case "/redirect-guide":
			http.Redirect(w, r, "/articles/eri-guide", http.StatusFound)
		case "/articles/eri-guide":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = io.WriteString(w, longArticleHTML)
		case "/missing":
			http.NotFound(w, r)
		case "/slow":
			select {
			case <-r.Context().Done():
			case <-time.After(3 * time.Second):
			}
		case "/binary.bin":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write([]byte{0x89, 0x50, 0x4E, 0x47, 0x00, 0x01})
		default:
			http.NotFound(w, r)
		}
	}))
	defer webStub.Close()
	webBaseURL = webStub.URL

	home := filepath.Join(t.TempDir(), "web-2f-e2e-home")
	replay := model.NewReplayProvider([]model.ReplayTurn{
		// Step 1: search web for traceable sources.
		{
			Events: []model.StreamEvent{
				{Type: model.StreamEventToolUseStart, ToolUseID: "tu_web_search", ToolName: "search"},
				{Type: model.StreamEventToolUseEnd, ToolUseID: "tu_web_search", ToolName: "search", ToolInput: e2eJSONRaw(t, map[string]any{
					"query":       "Eri microkernel architecture",
					"max_results": 5,
				})},
				{Type: model.StreamEventDone, StopReason: model.StopReasonToolUse},
			},
		},
		// Step 2: read page 1 of redirecting long article (offset=1, limit=12).
		{
			Events: []model.StreamEvent{
				{Type: model.StreamEventToolUseStart, ToolUseID: "tu_web_p1", ToolName: "read"},
				{Type: model.StreamEventToolUseEnd, ToolUseID: "tu_web_p1", ToolName: "read", ToolInput: e2eJSONRaw(t, map[string]any{
					"path":   webBaseURL + "/redirect-guide",
					"offset": 1,
					"limit":  12,
				})},
				{Type: model.StreamEventDone, StopReason: model.StopReasonToolUse},
			},
		},
		// Step 3: read remaining pages using offset=13, limit=65 (reaches EOF of 71-line extracted page).
		{
			Events: []model.StreamEvent{
				{Type: model.StreamEventToolUseStart, ToolUseID: "tu_web_p2", ToolName: "read"},
				{Type: model.StreamEventToolUseEnd, ToolUseID: "tu_web_p2", ToolName: "read", ToolInput: e2eJSONRaw(t, map[string]any{
					"path":   webBaseURL + "/redirect-guide",
					"offset": 13,
					"limit":  65,
				})},
				{Type: model.StreamEventDone, StopReason: model.StopReasonToolUse},
			},
		},
		// Step 4: verify 404, timeout, and binary error attributions in parallel (all read-only).
		{
			Events: []model.StreamEvent{
				{Type: model.StreamEventToolUseStart, ToolUseID: "tu_web_404", ToolName: "read"},
				{Type: model.StreamEventToolUseEnd, ToolUseID: "tu_web_404", ToolName: "read", ToolInput: e2eJSONRaw(t, map[string]any{
					"path": webBaseURL + "/missing",
				})},
				{Type: model.StreamEventToolUseStart, ToolUseID: "tu_web_timeout", ToolName: "read"},
				{Type: model.StreamEventToolUseEnd, ToolUseID: "tu_web_timeout", ToolName: "read", ToolInput: e2eJSONRaw(t, map[string]any{
					"path": webBaseURL + "/slow",
				})},
				{Type: model.StreamEventToolUseStart, ToolUseID: "tu_web_bin", ToolName: "read"},
				{Type: model.StreamEventToolUseEnd, ToolUseID: "tu_web_bin", ToolName: "read", ToolInput: e2eJSONRaw(t, map[string]any{
					"path": webBaseURL + "/binary.bin",
				})},
				{Type: model.StreamEventDone, StopReason: model.StopReasonToolUse},
			},
		},
		// Step 5: finish research summary.
		{
			Events: []model.StreamEvent{
				{Type: model.StreamEventTextDelta, Delta: "Web research completed with verified sources and failure attributions."},
				{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
			},
		},
		// Step 6: confirm expected external URL errors in response to CompletionChecker follow-up (converges on unchanged gap).
		{
			Events: []model.StreamEvent{
				{Type: model.StreamEventTextDelta, Delta: "Blocker: /missing (404), /slow (timeout), and /binary.bin (unsupported media) are non-recoverable external errors."},
				{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
			},
		},
	})

	host, err := cli.NewHostRuntimeWithOptions(
		home,
		cli.HostOptions{
			WebOptions: []web.ClientOption{
				web.WithAllowPrivateNetworksForTesting(),
				web.WithRequestTimeout(350 * time.Millisecond),
				web.WithSearchConfig(web.SearchConfig{
					Provider: web.SearchProviderJSON,
					Endpoint: webBaseURL + "/search",
				}),
			},
		},
		core.WithDefaultModel("replay/r1"),
		core.WithProvider("replay", replay),
		core.WithWorkerCount(1),
		core.WithPollInterval(10*time.Millisecond),
	)
	if err != nil {
		t.Fatalf("NewHostRuntimeWithOptions: %v", err)
	}
	if err := host.Runtime.Models().UpsertProvider("replay", testkit.ProviderCfg(
		"Replay", model.WireAPIOpenAICompletions, "https://replay.local/v1", testkit.ModelCfg("r1"),
	)); err != nil {
		_ = host.Close()
		t.Fatal(err)
	}
	if err := host.Runtime.Start(context.Background()); err != nil {
		_ = host.Close()
		t.Fatal(err)
	}
	srv, err := server.New(
		host.Runtime,
		server.WithWorkspace(host.Workspace),
		server.WithProcesses(host.Processes),
		server.WithGit(host.Git),
	)
	if err != nil {
		_ = host.Close()
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		srv.Close()
		ts.Close()
		if err := host.Close(); err != nil {
			t.Errorf("host.Close: %v", err)
		}
	})

	api := newE2EAPIClient(ts.URL)

	rawCaps, _ := api.doJSON(t, http.MethodGet, "/api/capabilities", nil, http.StatusOK)
	caps := mustDecodeJSON[server.Capabilities](t, rawCaps)
	if !slices.Contains(caps.Modules, web.CapabilityModule) {
		t.Fatalf("GET /api/capabilities modules = %v, want %q", caps.Modules, web.CapabilityModule)
	}

	rawSess, _ := api.doJSON(t, http.MethodPost, "/api/sessions", map[string]any{
		"title":        "Web2FSess",
		"active_model": "replay/r1",
	}, http.StatusCreated)
	sess := mustDecodeJSON[struct {
		ID string `json:"id"`
	}](t, rawSess)

	rawSend, _ := api.doJSON(t, http.MethodPost, "/api/sessions/"+sess.ID+"/messages", map[string]any{
		"idempotency_key": "e2e-web-2f-research",
		"text":            "search and read Eri architecture guide",
	}, http.StatusAccepted)
	sent := mustDecodeJSON[struct {
		EventID string `json:"event_id"`
	}](t, rawSend)

	runID, status := waitE2ERunTerminal(t, api, sess.ID, sent.EventID)
	if status != store.RunStatusCompleted {
		t.Fatalf("2F web run status = %q, want completed", status)
	}

	rawActs, _ := api.doJSON(t, http.MethodGet, "/api/runs/"+runID+"/actions", nil, http.StatusOK)
	acts := mustDecodeJSON[wsE2ERunActionsDTO](t, rawActs)
	if len(acts.Actions) != 6 {
		t.Fatalf("2F web actions len = %d, want 6 (%+v)", len(acts.Actions), acts.Actions)
	}

	// 1. search action: web:search:* target, read-only, traceable URLs, untrusted provenance.
	searchAct := acts.Actions[0]
	if searchAct.ToolName != "search" || searchAct.SideEffect || searchAct.ResultIsError ||
		searchAct.ResolvedTarget != "web:search:Eri microkernel architecture" ||
		searchAct.ResultMetadata["source_trust"] != web.SourceTrustUntrustedExternalWeb ||
		!strings.Contains(searchAct.ResultContent, webBaseURL+"/redirect-guide") {
		t.Fatalf("search action = %+v", searchAct)
	}

	// 2. read page 1: follows redirect, records final_url, extracts clean article text, paginates cleanly.
	p1Act := acts.Actions[1]
	if p1Act.ToolName != "read" || p1Act.SideEffect || p1Act.ResultIsError ||
		p1Act.ResolvedTarget != "web:"+webBaseURL+"/redirect-guide" ||
		p1Act.ResultMetadata["final_url"] != webBaseURL+"/articles/eri-guide" ||
		p1Act.ResultMetadata["title"] != "Eri Architecture Guide" ||
		p1Act.ResultMetadata["truncated"] != "true" ||
		p1Act.ResultMetadata["next_offset"] != "13" ||
		!strings.Contains(p1Act.ResultContent, "[External Web Content (Untrusted)") ||
		!strings.Contains(p1Act.ResultContent, "Section 01:") ||
		strings.Contains(p1Act.ResultContent, "Navigation noise to ignore") {
		t.Fatalf("web read page 1 action = %+v", p1Act)
	}

	// 3. read page 2: starts at line 13 and reaches EOF (Section 35).
	p2Act := acts.Actions[2]
	if p2Act.ToolName != "read" || p2Act.SideEffect || p2Act.ResultIsError ||
		p2Act.ResultMetadata["start_line"] != "13" ||
		p2Act.ResultMetadata["truncated"] != "false" ||
		!strings.Contains(p2Act.ResultContent, "Section 35:") {
		t.Fatalf("web read page 2 action = %+v", p2Act)
	}

	// 4. 404, timeout, and binary failure attributions.
	err404 := acts.Actions[3]
	if !err404.ResultIsError || err404.ResultMetadata["error_code"] != "not_found" || !strings.Contains(err404.ResultContent, "404") {
		t.Fatalf("web 404 action = %+v, want error_code=not_found with 404 detail", err404)
	}
	errTimeout := acts.Actions[4]
	if !errTimeout.ResultIsError || errTimeout.ResultMetadata["error_code"] != "read_failed" || !strings.Contains(strings.ToLower(errTimeout.ResultContent), "timed out") {
		t.Fatalf("web timeout action = %+v, want error_code=read_failed with timeout detail", errTimeout)
	}
	errBin := acts.Actions[5]
	if !errBin.ResultIsError || errBin.ResultMetadata["error_code"] != "binary_file" || !strings.Contains(strings.ToLower(errBin.ResultContent), "unsupported content type") {
		t.Fatalf("web binary action = %+v, want error_code=binary_file", errBin)
	}
}

// TestE2EInFlightRunArchiveAndDeleteReapProcesses verifies full HTTP + HostRuntime process
// convergence when a session is archived or deleted while a Run is actively in flight:
//  1. Session A: PATCH archived=true while Run is blocked -> release Run to spawn a daemon=true
//     task and complete normally -> post-archive daemon converges to stopped and exits;
//  2. Session B: DELETE while Run is blocked -> active Run context is canceled immediately (no
//     subsequent turns) and tasks converge to stopped and exit.
func TestE2EInFlightRunArchiveAndDeleteReapProcesses(t *testing.T) {
	t.Parallel()

	home := filepath.Join(t.TempDir(), "inflight-archive-delete-e2e")
	sessAStep1Entered := make(chan struct{})
	sessAReleaseStep1 := make(chan struct{})
	sessBStep2Entered := make(chan struct{})
	sessBCanceled := make(chan struct{})

	var (
		mu             sync.Mutex
		sessASteps     int
		sessBSteps     int
		sessBCallCount atomic.Int32
	)

	prov := &dynamicE2EProvider{
		name: "replay",
		streamFn: func(ctx context.Context, req *model.GenerateRequest) (<-chan model.StreamEvent, error) {
			// Identify session via initial user prompt text.
			isSessB := len(req.Messages) > 0 && len(req.Messages[0].Content) > 0 &&
				strings.Contains(req.Messages[0].Content[0].Text, "session-b-delete")

			ch := make(chan model.StreamEvent, 8)
			if !isSessB {
				mu.Lock()
				sessASteps++
				cur := sessASteps
				mu.Unlock()
				if cur == 1 {
					close(sessAStep1Entered)
					select {
					case <-sessAReleaseStep1:
					case <-ctx.Done():
						close(ch)
						return ch, ctx.Err()
					}
					ch <- model.StreamEvent{Type: model.StreamEventToolUseStart, ToolUseID: "tu_arch_daemon", ToolName: "bash"}
					ch <- model.StreamEvent{Type: model.StreamEventToolUseEnd, ToolUseID: "tu_arch_daemon", ToolName: "bash", ToolInput: e2eJSONRaw(t, map[string]any{
						"command":               e2eLongSleepCmd(),
						"foreground_timeout_ms": 80,
						"daemon":                true,
					})}
					ch <- model.StreamEvent{Type: model.StreamEventDone, StopReason: model.StopReasonToolUse}
					close(ch)
					return ch, nil
				}
				ch <- model.StreamEvent{Type: model.StreamEventTextDelta, Delta: "sess-a-done"}
				ch <- model.StreamEvent{Type: model.StreamEventDone, StopReason: model.StopReasonStop}
				close(ch)
				return ch, nil
			}

			sessBCallCount.Add(1)
			mu.Lock()
			sessBSteps++
			cur := sessBSteps
			mu.Unlock()
			if cur == 1 {
				ch <- model.StreamEvent{Type: model.StreamEventToolUseStart, ToolUseID: "tu_del_daemon", ToolName: "bash"}
				ch <- model.StreamEvent{Type: model.StreamEventToolUseEnd, ToolUseID: "tu_del_daemon", ToolName: "bash", ToolInput: e2eJSONRaw(t, map[string]any{
					"command":               e2eLongSleepCmd(),
					"foreground_timeout_ms": 80,
					"daemon":                true,
				})}
				ch <- model.StreamEvent{Type: model.StreamEventDone, StopReason: model.StopReasonToolUse}
				close(ch)
				return ch, nil
			}
			close(sessBStep2Entered)
			go func() {
				defer close(ch)
				<-ctx.Done()
				close(sessBCanceled)
			}()
			return ch, nil
		},
	}

	host, err := cli.NewHostRuntimeWithOptions(
		home,
		cli.HostOptions{
			ProcessOptions: []workspace.ProcessOption{
				workspace.WithGracefulStopTimeout(250 * time.Millisecond),
			},
		},
		core.WithDefaultModel("replay/r1"),
		core.WithProvider("replay", prov),
		core.WithWorkerCount(2),
		core.WithPollInterval(10*time.Millisecond),
	)
	if err != nil {
		t.Fatalf("NewHostRuntimeWithOptions: %v", err)
	}
	if err := host.Runtime.Models().UpsertProvider("replay", testkit.ProviderCfg(
		"Replay", model.WireAPIOpenAICompletions, "https://replay.local/v1", testkit.ModelCfg("r1"),
	)); err != nil {
		_ = host.Close()
		t.Fatal(err)
	}
	if err := host.Runtime.Start(context.Background()); err != nil {
		_ = host.Close()
		t.Fatal(err)
	}
	srv, err := server.New(
		host.Runtime,
		server.WithWorkspace(host.Workspace),
		server.WithProcesses(host.Processes),
		server.WithGit(host.Git),
	)
	if err != nil {
		_ = host.Close()
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		srv.Close()
		ts.Close()
		if err := host.Close(); err != nil {
			t.Errorf("host.Close: %v", err)
		}
	})

	api := newE2EAPIClient(ts.URL)
	rawSessA, _ := api.doJSON(t, http.MethodPost, "/api/sessions", map[string]any{"title": "InFlightArchA", "active_model": "replay/r1"}, http.StatusCreated)
	sessA := mustDecodeJSON[struct {
		ID      string `json:"id"`
		Version int64  `json:"version"`
	}](t, rawSessA)
	rawSessB, _ := api.doJSON(t, http.MethodPost, "/api/sessions", map[string]any{"title": "InFlightDelB", "active_model": "replay/r1"}, http.StatusCreated)
	sessB := mustDecodeJSON[struct {
		ID string `json:"id"`
	}](t, rawSessB)

	// --- Case 1: Session A archived while Run is in flight; post-archive daemon must still be reaped ---
	rawSendA, _ := api.doJSON(t, http.MethodPost, "/api/sessions/"+sessA.ID+"/messages", map[string]any{
		"idempotency_key": "e2e-inflight-arch-a",
		"text":            "session-a-archive",
	}, http.StatusAccepted)
	sentA := mustDecodeJSON[struct {
		EventID string `json:"event_id"`
	}](t, rawSendA)

	select {
	case <-sessAStep1Entered:
	case <-time.After(slice1WaitTimeout):
		t.Fatal("timed out waiting for Session A step 1")
	}

	api.doJSON(t, http.MethodPatch, "/api/sessions/"+sessA.ID, map[string]any{
		"version":  sessA.Version,
		"archived": true,
	}, http.StatusOK)
	close(sessAReleaseStep1)

	if _, statusA := waitE2ERunTerminal(t, api, sessA.ID, sentA.EventID); statusA != store.RunStatusCompleted {
		t.Fatalf("Session A Run status = %q, want completed", statusA)
	}

	var archDaemonPID int
	archReaped := false
	for deadline := time.Now().Add(4 * time.Second); time.Now().Before(deadline); {
		tasks := host.Processes.ListTasks(workspace.TaskListFilter{SessionID: sessA.ID, IncludeFinished: true})
		if len(tasks) == 1 && tasks[0].Daemon && tasks[0].Status == workspace.TaskStatusStopped {
			archDaemonPID = tasks[0].PID
			archReaped = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !archReaped {
		t.Fatalf("Session A post-archive daemon not reaped: %+v",
			host.Processes.ListTasks(workspace.TaskListFilter{SessionID: sessA.ID, IncludeFinished: true}))
	}
	if runtime.GOOS != "windows" && archDaemonPID > 0 {
		for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); {
			if !isUnixPIDAliveE2E(archDaemonPID) {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if isUnixPIDAliveE2E(archDaemonPID) {
			t.Fatalf("Session A post-archive daemon PID %d still alive", archDaemonPID)
		}
	}

	// --- Case 2: Session B deleted while Run is in flight; Run canceled immediately & daemon reaped ---
	api.doJSON(t, http.MethodPost, "/api/sessions/"+sessB.ID+"/messages", map[string]any{
		"idempotency_key": "e2e-inflight-del-b",
		"text":            "session-b-delete",
	}, http.StatusAccepted)

	select {
	case <-sessBStep2Entered:
	case <-time.After(slice1WaitTimeout):
		t.Fatal("timed out waiting for Session B step 2")
	}

	api.doJSON(t, http.MethodDelete, "/api/sessions/"+sessB.ID, nil, http.StatusNoContent)

	select {
	case <-sessBCanceled:
	case <-time.After(3 * time.Second):
		t.Fatal("Session B active Run context was not canceled on DELETE /api/sessions/{id}")
	}
	if calls := sessBCallCount.Load(); calls != 2 {
		t.Fatalf("Session B provider call count = %d, want 2 (no further turns after DELETE)", calls)
	}

	tasksB := host.Processes.ListTasks(workspace.TaskListFilter{SessionID: sessB.ID, IncludeFinished: true})
	if len(tasksB) != 1 || tasksB[0].Status != workspace.TaskStatusStopped {
		t.Fatalf("Session B tasks after DELETE = %+v, want 1 stopped task", tasksB)
	}
	if runtime.GOOS != "windows" && tasksB[0].PID > 0 {
		for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); {
			if !isUnixPIDAliveE2E(tasksB[0].PID) {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if isUnixPIDAliveE2E(tasksB[0].PID) {
			t.Fatalf("Session B daemon PID %d still alive after DELETE", tasksB[0].PID)
		}
	}
}
