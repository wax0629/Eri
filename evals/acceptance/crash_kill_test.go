//go:build eval

package acceptance_test

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/wax0629/eri/evals/harness"
)

func TestA3_CrashKillUnknown(t *testing.T) {
	t.Run("resolve_accepted_persists_across_restart", func(t *testing.T) {
		runCrashKillScenario(t, "accepted", "verified marker file on disk", "ACCEPTED", false, true)
	})
	t.Run("resolve_discarded_persists_across_restart", func(t *testing.T) {
		runCrashKillScenario(t, "discarded", "discarded partial side effect after crash", "BLOCKED", true, false)
	})
}

func runCrashKillScenario(t *testing.T, decision, note, wantState string, wantIsError, runFollowupCLI bool) {
	t.Helper()
	llm := harness.NewMockLLM(t)
	home := harness.NewIsolatedHome(t, harness.HomeConfig{BaseURL: llm.URL})

	runLogPath := filepath.Join(home.WorkDir, "side_effect_runs.log")
	startedFlag := filepath.Join(home.WorkDir, "started.flag")
	releaseFlag := filepath.Join(home.WorkDir, "release.flag")
	exitedFlag := filepath.Join(home.WorkDir, "exited.flag")
	pidFile := filepath.Join(home.WorkDir, "child.pid")
	// Registered after NewIsolatedHome so LIFO cleanup releases and reaps the child before t.TempDir removes files.
	t.Cleanup(func() { releaseAndReapChild(t, releaseFlag, exitedFlag, pidFile) })

	cmd := `sh -c 'echo $$ > child.pid && printf "RUN\n" >> side_effect_runs.log && touch started.flag && i=0; while [ $i -lt 300 ] && [ ! -f release.flag ]; do sleep 0.1; i=$((i+1)); done; touch exited.flag'`
	llm.Enqueue(harness.ScriptStep{ToolCalls: []harness.MockToolCall{{
		ID: "call_side_effect_1", Name: "bash",
		Args: map[string]any{"command": cmd, "foreground_timeout_ms": 25000, "timeout_ms": 30000},
	}}})
	if runFollowupCLI {
		llm.Enqueue(harness.ScriptStep{Text: "Post-recovery follow-up complete."})
	}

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
	releaseAndReapChild(t, releaseFlag, exitedFlag, pidFile)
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
	assertActionStillUnknownInDB(t, home.HomeDir, runningActionID)

	var resolved harness.ActionDTO
	st, raw := srv2.DoJSON(t, http.MethodPost, "/api/actions/"+runningActionID+"/resolve", map[string]any{
		"decision": decision,
		"note":     note,
	}, &resolved)
	if st != http.StatusOK || resolved.State != wantState || resolved.ResultIsError != wantIsError ||
		resolved.ResultMetadata["resolution_decision"] != decision ||
		resolved.ResultMetadata["resolution_note"] != note ||
		resolved.ResultMetadata["resolved_at"] == "" ||
		resolved.ResultContent != note {
		t.Fatalf("resolve UNKNOWN failed: status=%d action=%+v body=%s", st, resolved, string(raw))
	}
	if wantIsError && resolved.ErrorMessage != note {
		t.Fatalf("discarded resolve error_message=%q, want %q", resolved.ErrorMessage, note)
	}
	if !wantIsError && resolved.ResultSummary != note {
		t.Fatalf("accepted resolve result_summary=%q, want %q", resolved.ResultSummary, note)
	}
	assertActionResolvedInDB(t, home.HomeDir, runningActionID, wantState, decision, note, wantIsError)

	dupDecision := "discarded"
	if decision == "discarded" {
		dupDecision = "accepted"
	}
	var conflictEnv harness.ErrorEnvelope
	if st, raw := srv2.DoJSON(t, http.MethodPost, "/api/actions/"+runningActionID+"/resolve", map[string]any{"decision": dupDecision, "note": "dup"}, &conflictEnv); st != http.StatusConflict || conflictEnv.Error.Code != "invalid_transition" {
		t.Fatalf("duplicate resolve: status=%d code=%q body=%s, want 409 invalid_transition", st, conflictEnv.Error.Code, string(raw))
	}

	srv2.Stop()
	srv3 := harness.StartServer(t, home)
	reloaded := srv3.ListActions(t, runID)
	if len(reloaded) != 1 || reloaded[0].ID != runningActionID || reloaded[0].State != wantState ||
		reloaded[0].ResultMetadata["resolution_decision"] != decision || reloaded[0].ResultMetadata["resolution_note"] != note {
		t.Fatalf("reloaded actions after second restart = %+v, want persisted %s/%s", reloaded, wantState, decision)
	}
	assertActionResolvedInDB(t, home.HomeDir, runningActionID, wantState, decision, note, wantIsError)
	if st, raw := srv3.DoJSON(t, http.MethodPost, "/api/actions/"+runningActionID+"/resolve", map[string]any{"decision": dupDecision, "note": "dup2"}, &conflictEnv); st != http.StatusConflict || conflictEnv.Error.Code != "invalid_transition" {
		t.Fatalf("duplicate resolve after restart: status=%d code=%q body=%s, want 409 invalid_transition", st, conflictEnv.Error.Code, string(raw))
	}
	if got := len(llm.Requests()); got != llmReqsBeforeRestart {
		t.Errorf("MockLLM received %d extra requests across recovery/resolve/restart window, want 0", got-llmReqsBeforeRestart)
	}
	if got := countNonEmptyLines(t, runLogPath); got != 1 {
		t.Fatalf("side_effect_runs.log lines after second restart = %d, want 1", got)
	}

	var cliLogs string
	if runFollowupCLI {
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
		cliLogs = cliRes.Stdout + "\n" + cliRes.Stderr
	}
	if got := countNonEmptyLines(t, runLogPath); got != 1 {
		t.Fatalf("side_effect_runs.log final line count = %d, want 1", got)
	}
	llm.AssertDrained(t)
	srv3.Stop()
	harness.AssertNoSecretLeak(t, home.APIKey, home.HomeDir, srv1.Logs()+"\n"+srv2.Logs()+"\n"+srv3.Logs()+"\n"+cliLogs)
}

func releaseAndReapChild(t *testing.T, releaseFlag, exitedFlag, pidFile string) {
	t.Helper()
	_ = os.WriteFile(releaseFlag, []byte("stop\n"), 0o600)
	if _, err := os.Stat(pidFile); err != nil {
		return
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(exitedFlag); err == nil {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	// Fallback: forcefully kill the recorded child PID if release.flag did not terminate it in time.
	if raw, err := os.ReadFile(pidFile); err == nil {
		if pid, convErr := strconv.Atoi(strings.TrimSpace(string(raw))); convErr == nil && pid > 0 {
			if proc, findErr := os.FindProcess(pid); findErr == nil {
				_ = proc.Kill()
			}
		}
	}
	t.Errorf("orphaned bash child did not exit within 3s after release.flag")
}

func assertActionStillUnknownInDB(t *testing.T, homeDir, actionID string) {
	t.Helper()
	db := harness.OpenStateDBReadOnly(t, homeDir)
	var state, metaJSON string
	if err := db.QueryRow(`SELECT state, result_metadata_json FROM actions WHERE id = ?`, actionID).Scan(&state, &metaJSON); err != nil {
		t.Fatalf("query action %s after invalid resolve: %v", actionID, err)
	}
	if state != "UNKNOWN" {
		t.Fatalf("action %s state mutated to %q after invalid resolve, want UNKNOWN", actionID, state)
	}
	if strings.Contains(metaJSON, "resolution_decision") {
		t.Fatalf("action %s metadata mutated after invalid resolve: %s", actionID, metaJSON)
	}
}

func assertActionResolvedInDB(t *testing.T, homeDir, actionID, wantState, wantDecision, wantNote string, wantIsError bool) {
	t.Helper()
	db := harness.OpenStateDBReadOnly(t, homeDir)
	var (
		state, summary, errMsg, content, metaJSON, updatedAt string
		isError                                              int
		finishedAt                                           sql.NullString
	)
	if err := db.QueryRow(
		`SELECT state, result_summary, error_message, result_content, result_is_error, result_metadata_json, finished_at, updated_at FROM actions WHERE id = ?`,
		actionID,
	).Scan(&state, &summary, &errMsg, &content, &isError, &metaJSON, &finishedAt, &updatedAt); err != nil {
		t.Fatalf("query resolved action %s from sqlite: %v", actionID, err)
	}
	if state != wantState || (isError == 1) != wantIsError || content != wantNote {
		t.Fatalf("sqlite action %s state=%q is_error=%d content=%q, want %q/%v/%q", actionID, state, isError, content, wantState, wantIsError, wantNote)
	}
	if wantIsError && (errMsg != wantNote || summary != "") {
		t.Fatalf("sqlite discarded action %s error_message=%q summary=%q, want %q/empty", actionID, errMsg, summary, wantNote)
	}
	if !wantIsError && (summary != wantNote || errMsg != "") {
		t.Fatalf("sqlite accepted action %s summary=%q error_message=%q, want %q/empty", actionID, summary, errMsg, wantNote)
	}
	if !finishedAt.Valid || strings.TrimSpace(finishedAt.String) == "" || strings.TrimSpace(updatedAt) == "" {
		t.Fatalf("sqlite resolved action %s missing timestamps: finished_at=%+v updated_at=%q", actionID, finishedAt, updatedAt)
	}
	var meta map[string]string
	if err := json.Unmarshal([]byte(metaJSON), &meta); err != nil {
		t.Fatalf("unmarshal action result_metadata_json: %v", err)
	}
	if meta["resolution_decision"] != wantDecision || meta["resolution_note"] != wantNote || strings.TrimSpace(meta["resolved_at"]) == "" {
		t.Fatalf("sqlite action %s resolution metadata=%v, want decision=%q note=%q and non-empty resolved_at", actionID, meta, wantDecision, wantNote)
	}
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
