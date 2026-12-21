//go:build eval

package acceptance_test

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wax0629/eri/evals/harness"
)

func TestA3_CrashKillUnknown(t *testing.T) {
	llm := harness.NewMockLLM(t)
	home := harness.NewIsolatedHome(t, harness.HomeConfig{BaseURL: llm.URL})

	runLogPath := filepath.Join(home.WorkDir, "side_effect_runs.log")
	startedFlag := filepath.Join(home.WorkDir, "started.flag")
	releaseFlag := filepath.Join(home.WorkDir, "release.flag")
	t.Cleanup(func() { _ = os.WriteFile(releaseFlag, []byte("stop\n"), 0o600) })

	cmd := `sh -c 'printf "RUN\n" >> side_effect_runs.log && touch started.flag && i=0; while [ $i -lt 300 ] && [ ! -f release.flag ]; do sleep 0.1; i=$((i+1)); done'`
	llm.Enqueue(
		harness.ScriptStep{ToolCalls: []harness.MockToolCall{{
			ID: "call_side_effect_1", Name: "bash",
			Args: map[string]any{"command": cmd, "foreground_timeout_ms": 25000, "timeout_ms": 30000},
		}}},
		harness.ScriptStep{Text: "Post-recovery follow-up complete."},
	)

	srv1 := harness.StartServer(t, home)
	sessID := srv1.CreateSession(t, home.ModelRef)
	srv1.BindSessionWorkspace(t, sessID, home.WorkDir)

	sent := srv1.SendMessage(t, sessID, "run blocking side effect")
	runID := sent.RunID
	if runID == "" {
		runID = srv1.WaitInboxClaimedRun(t, sent.EventID, 10*time.Second)
	}

	var runningActionID string
	harness.PollUntil(t, 15*time.Second, "running side_effect bash action", func() bool {
		_, flagErr := os.Stat(startedFlag)
		actions := srv1.ListActions(t, runID)
		if flagErr == nil && len(actions) == 1 && actions[0].State == "running" && actions[0].SideEffect {
			runningActionID = actions[0].ID
			return true
		}
		return false
	})

	srv1.Kill(t)
	_ = os.WriteFile(releaseFlag, []byte("stop\n"), 0o600)
	if got := countNonEmptyLines(t, runLogPath); got != 1 {
		t.Fatalf("side_effect_runs.log lines after kill = %d, want 1", got)
	}

	llmReqsBeforeRestart := len(llm.Requests())
	srv2 := harness.StartServer(t, home)

	var recoveredRun harness.RunDTO
	if st, raw := srv2.DoJSON(t, http.MethodGet, "/api/runs/"+runID, nil, &recoveredRun); st != http.StatusOK || recoveredRun.Status != "failed" {
		t.Fatalf("recovered run status=%d run.status=%q body=%s, want 200 failed", st, recoveredRun.Status, string(raw))
	}

	actions := srv2.ListActions(t, runID)
	if len(actions) != 1 || actions[0].ID != runningActionID || !actions[0].SideEffect || actions[0].State != "UNKNOWN" {
		t.Fatalf("recovered actions = %+v, want single UNKNOWN side_effect action %s", actions, runningActionID)
	}
	if got := countNonEmptyLines(t, runLogPath); got != 1 {
		t.Fatalf("side_effect_runs.log lines after restart = %d, want 1 (zero re-execution)", got)
	}
	if got := len(llm.Requests()); got != llmReqsBeforeRestart {
		t.Errorf("MockLLM received %d extra requests on crash recovery, want 0", got-llmReqsBeforeRestart)
	}

	var errEnv harness.ErrorEnvelope
	if st, raw := srv2.DoJSON(t, http.MethodPost, "/api/actions/"+runningActionID+"/resolve", map[string]any{"decision": "invalid_choice"}, &errEnv); st != http.StatusBadRequest || errEnv.Error.Code != "invalid_input" {
		t.Fatalf("invalid resolve: status=%d code=%q body=%s, want 400 invalid_input", st, errEnv.Error.Code, string(raw))
	}

	var resolved harness.ActionDTO
	st, raw := srv2.DoJSON(t, http.MethodPost, "/api/actions/"+runningActionID+"/resolve", map[string]any{
		"decision": "accepted",
		"note":     "verified marker file on disk",
	}, &resolved)
	if st != http.StatusOK || resolved.State != "ACCEPTED" || resolved.ResultIsError || resolved.ResultMetadata["resolution_decision"] != "accepted" || resolved.ResultSummary != "verified marker file on disk" {
		t.Fatalf("resolve UNKNOWN failed: status=%d action=%+v body=%s", st, resolved, string(raw))
	}

	var conflictEnv harness.ErrorEnvelope
	if st, raw := srv2.DoJSON(t, http.MethodPost, "/api/actions/"+runningActionID+"/resolve", map[string]any{"decision": "discarded", "note": "dup"}, &conflictEnv); st != http.StatusConflict || conflictEnv.Error.Code != "invalid_transition" {
		t.Fatalf("duplicate resolve: status=%d code=%q body=%s, want 409 invalid_transition", st, conflictEnv.Error.Code, string(raw))
	}

	cliRes := harness.RunCLIJSON(t, home, nil, "--session", sessID, "confirm session works after resolve")
	if cliRes.ExitCode != 0 {
		t.Fatalf("eri run --json exit=%d stderr=%s", cliRes.ExitCode, cliRes.Stderr)
	}
	sawFinished := false
	for _, ev := range cliRes.Events {
		if ev.Type == "run.finished" {
			sawFinished = true
		}
	}
	if !sawFinished {
		t.Errorf("expected run.finished NDJSON event from eri run --json, got %d events", len(cliRes.Events))
	}
	if got := countNonEmptyLines(t, runLogPath); got != 1 {
		t.Fatalf("side_effect_runs.log final line count = %d, want 1", got)
	}
	harness.AssertNoSecretLeak(t, home.APIKey, home.HomeDir, srv1.Logs()+"\n"+srv2.Logs()+"\n"+cliRes.Stdout+"\n"+cliRes.Stderr)
}

func countNonEmptyLines(t *testing.T, path string) int {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	count := 0
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.TrimSpace(line) != "" {
			count++
		}
	}
	return count
}
