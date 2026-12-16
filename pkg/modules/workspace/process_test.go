package workspace_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/store"
	"github.com/wax0629/eri/pkg/modules/workspace"
)

func newTestProcessManager(t *testing.T, mgr *workspace.Manager, opts ...workspace.ProcessOption) *workspace.ProcessManager {
	t.Helper()
	pm, err := workspace.NewProcessManager(mgr, opts...)
	if err != nil {
		t.Fatalf("NewProcessManager: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = pm.Close(ctx)
	})
	return pm
}

func requireUnixShell(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell process-group test runs on Unix")
	}
}

func waitForPIDFile(t *testing.T, path string, timeout time.Duration) int {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(path)
		if err == nil {
			if s := strings.TrimSpace(string(raw)); s != "" {
				if pid, parseErr := strconv.Atoi(s); parseErr == nil && pid > 0 {
					return pid
				}
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for PID file %s", path)
	return 0
}

func isUnixPIDAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	return exec.Command("kill", "-0", strconv.Itoa(pid)).Run() == nil
}

func assertUnixPIDDead(t *testing.T, pid int, label string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if !isUnixPIDAlive(pid) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("%s (pid=%d) is still alive (orphan process leaked)", label, pid)
}

func waitForTaskStatus(t *testing.T, pm *workspace.ProcessManager, taskID string, want workspace.TaskStatus, timeout time.Duration) workspace.TaskSnapshot {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		snap, err := pm.GetTask(taskID)
		if err != nil {
			t.Fatalf("GetTask(%s): %v", taskID, err)
		}
		if snap.Status == want {
			return snap
		}
		time.Sleep(15 * time.Millisecond)
	}
	snap, _ := pm.GetTask(taskID)
	t.Fatalf("task %s status = %q, want %q after %s", taskID, snap.Status, want, timeout)
	return workspace.TaskSnapshot{}
}

func TestProcessManager_ConfigAndRequestValidation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	if _, err := workspace.NewProcessManager(nil); !errors.Is(err, workspace.ErrInvalidConfig) {
		t.Fatalf("NewProcessManager(nil) = %v, want ErrInvalidConfig", err)
	}
	if _, err := core.New(core.WithHome(t.TempDir()), workspace.ProcessReaperOption(nil)); !errors.Is(err, workspace.ErrInvalidConfig) {
		t.Fatalf("ProcessReaperOption(nil) = %v, want ErrInvalidConfig", err)
	}

	env := openTestEnv(t)
	badOpts := map[string]workspace.ProcessOption{
		"shell_empty":    workspace.WithProcessShell("   "),
		"shell_nul":      workspace.WithProcessShell("/bin/sh", "a\x00b"),
		"fg_zero":        workspace.WithDefaultForegroundTimeout(0),
		"timeout_neg":    workspace.WithDefaultCommandTimeout(-time.Second),
		"grace_zero":     workspace.WithGracefulStopTimeout(0),
		"max_out_zero":   workspace.WithMaxOutputBytes(0),
		"out_limit_zero": workspace.WithDefaultOutputLimitBytes(0),
		"retained_zero":  workspace.WithMaxRetainedTasks(0),
	}
	for name, opt := range badOpts {
		if _, err := workspace.NewProcessManager(env.mgr, opt); !errors.Is(err, workspace.ErrInvalidConfig) {
			t.Fatalf("%s: NewProcessManager = %v, want ErrInvalidConfig", name, err)
		}
	}

	// Nil receiver guards.
	var nilPM *workspace.ProcessManager
	if got := nilPM.ListTasks(workspace.TaskListFilter{}); len(got) != 0 {
		t.Fatalf("nil ListTasks = %v, want empty", got)
	}
	if err := nilPM.Close(ctx); err != nil {
		t.Fatalf("nil Close = %v, want nil", err)
	}
	if _, err := nilPM.GetTask("tsk_x"); !errors.Is(err, workspace.ErrInvalidConfig) {
		t.Fatalf("nil GetTask = %v, want ErrInvalidConfig", err)
	}

	// TaskStatus enum validation.
	for _, st := range []workspace.TaskStatus{
		workspace.TaskStatusRunning,
		workspace.TaskStatusExited,
		workspace.TaskStatusFailed,
		workspace.TaskStatusStopped,
		workspace.TaskStatusTimedOut,
	} {
		if !st.IsValid() {
			t.Fatalf("status %q should be valid", st)
		}
		if wantTerm := st != workspace.TaskStatusRunning; st.IsTerminal() != wantTerm {
			t.Fatalf("status %q IsTerminal() = %v, want %v", st, st.IsTerminal(), wantTerm)
		}
	}
	if workspace.TaskStatus("bogus").IsValid() || workspace.TaskStatus("bogus").IsTerminal() {
		t.Fatalf("bogus status should be invalid and non-terminal")
	}

	pm := newTestProcessManager(t, env.mgr, nil)
	_, sess := createProjectAndSession(t, env.store)

	badReqs := []workspace.CommandRequest{
		{SessionID: "", Command: "echo hi"},
		{SessionID: "bad id", Command: "echo hi"},
		{SessionID: sess.ID, Command: "   "},
		{SessionID: sess.ID, Command: "echo \x00hi"},
		{SessionID: sess.ID, Command: "echo hi", ForegroundTimeout: -time.Millisecond},
		{SessionID: sess.ID, Command: "echo hi", Timeout: -time.Millisecond},
		{SessionID: sess.ID, Command: "echo hi", Cwd: "bad\ncwd"},
		{SessionID: sess.ID, Command: "echo hi", Env: []string{"NOEQUALS"}},
		{SessionID: sess.ID, Command: "echo hi", Env: []string{"=missingkey"}},
		{SessionID: sess.ID, Command: "echo hi", Env: []string{"A=B\x00C"}},
	}
	for i, req := range badReqs {
		if _, err := pm.RunCommand(ctx, req); !errors.Is(err, workspace.ErrCommandInvalid) {
			t.Fatalf("badReq[%d] = %v, want ErrCommandInvalid", i, err)
		}
	}

	// Task lookup & argument errors.
	if _, err := pm.GetTask(""); !errors.Is(err, workspace.ErrInvalidInput) {
		t.Fatalf("GetTask empty = %v, want ErrInvalidInput", err)
	}
	if _, err := pm.GetTask("tsk_missing"); !errors.Is(err, workspace.ErrTaskNotFound) {
		t.Fatalf("GetTask missing = %v, want ErrTaskNotFound", err)
	}
	if _, err := pm.ReadTaskOutput(workspace.TaskOutputRequest{TaskID: "tsk_missing", Offset: -1}); !errors.Is(err, workspace.ErrInvalidInput) {
		t.Fatalf("ReadTaskOutput neg offset = %v, want ErrInvalidInput", err)
	}
	if _, err := pm.ReadTaskOutput(workspace.TaskOutputRequest{TaskID: "tsk_missing", LimitBytes: -1}); !errors.Is(err, workspace.ErrInvalidInput) {
		t.Fatalf("ReadTaskOutput neg limit = %v, want ErrInvalidInput", err)
	}
	if _, err := pm.ReadTaskOutput(workspace.TaskOutputRequest{TaskID: "tsk_missing"}); !errors.Is(err, workspace.ErrTaskNotFound) {
		t.Fatalf("ReadTaskOutput missing = %v, want ErrTaskNotFound", err)
	}
	if err := pm.WriteTaskInput(ctx, "tsk_missing", "hi\n"); !errors.Is(err, workspace.ErrTaskNotFound) {
		t.Fatalf("WriteTaskInput missing = %v, want ErrTaskNotFound", err)
	}
	if _, err := pm.StopTask(ctx, "tsk_missing"); !errors.Is(err, workspace.ErrTaskNotFound) {
		t.Fatalf("StopTask missing = %v, want ErrTaskNotFound", err)
	}
	if err := pm.ReapRunNonDaemons(ctx, ""); !errors.Is(err, workspace.ErrInvalidInput) {
		t.Fatalf("ReapRunNonDaemons empty = %v, want ErrInvalidInput", err)
	}
	if err := pm.ReapSession(ctx, ""); !errors.Is(err, workspace.ErrInvalidInput) {
		t.Fatalf("ReapSession empty = %v, want ErrInvalidInput", err)
	}
}

// TestProcessManager_Invariant3_WorkspaceResolutionAndCwd guards #5 §3.2 #3:
// a missing dedicated session directory or bound project directory must immediately fail
// with ErrDedicatedWorkspaceMissing / ErrWorkspaceMissing without falling back or starting a process.
func TestProcessManager_Invariant3_WorkspaceResolutionAndCwd(t *testing.T) {
	requireUnixShell(t)
	t.Parallel()
	ctx := context.Background()

	root := t.TempDir()
	projDir := filepath.Join(root, "proj")
	dedDir := filepath.Join(root, "dedicated")
	subDir := filepath.Join(projDir, "sub")
	outsideDir := filepath.Join(root, "outside")
	homeDir := filepath.Join(root, "home")
	homeSubDir := filepath.Join(homeDir, "work")
	scratchRoot := filepath.Join(root, "scratch")
	for _, d := range []string{projDir, dedDir, subDir, outsideDir, homeSubDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatalf("MkdirAll(%s): %v", d, err)
		}
	}

	env := openTestEnv(t,
		workspace.WithScratchRoot(scratchRoot),
		workspace.WithUserHomeDir(homeDir),
	)
	pm := newTestProcessManager(t, env.mgr)

	proj, sess := createProjectAndSession(t, env.store)
	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, projDir); err != nil {
		t.Fatalf("BindProjectDir: %v", err)
	}

	// 1. Default cwd resolves to project directory.
	res, err := pm.RunCommand(ctx, workspace.CommandRequest{SessionID: sess.ID, Command: "pwd -P"})
	if err != nil {
		t.Fatalf("RunCommand project default: %v", err)
	}
	wantProjReal, _ := filepath.EvalSymlinks(projDir)
	if strings.TrimSpace(res.Output) != wantProjReal {
		t.Fatalf("project cwd output = %q, want %q", strings.TrimSpace(res.Output), wantProjReal)
	}

	// 2. Relative Cwd resolves inside session workspace.
	res, err = pm.RunCommand(ctx, workspace.CommandRequest{SessionID: sess.ID, Cwd: "sub", Command: "pwd -P"})
	if err != nil {
		t.Fatalf("RunCommand relative cwd: %v", err)
	}
	wantSubReal, _ := filepath.EvalSymlinks(subDir)
	if strings.TrimSpace(res.Output) != wantSubReal {
		t.Fatalf("relative cwd output = %q, want %q", strings.TrimSpace(res.Output), wantSubReal)
	}

	// 3. Dedicated session directory overrides project directory.
	if _, err := env.mgr.BindSessionDir(ctx, sess.ID, dedDir); err != nil {
		t.Fatalf("BindSessionDir: %v", err)
	}
	res, err = pm.RunCommand(ctx, workspace.CommandRequest{SessionID: sess.ID, Command: "pwd -P"})
	if err != nil {
		t.Fatalf("RunCommand dedicated dir: %v", err)
	}
	wantDedReal, _ := filepath.EvalSymlinks(dedDir)
	if strings.TrimSpace(res.Output) != wantDedReal {
		t.Fatalf("dedicated cwd output = %q, want %q", strings.TrimSpace(res.Output), wantDedReal)
	}

	// 4. Invariant #3: remove dedicated directory on disk while project dir & scratch root exist.
	// Neither default Cwd nor relative Cwd may fall back or execute the command.
	if err := os.RemoveAll(dedDir); err != nil {
		t.Fatalf("RemoveAll(dedDir): %v", err)
	}
	sentinel := filepath.Join(root, "must-not-exist")
	for _, cwd := range []string{"", ".", "sub"} {
		_, err := pm.RunCommand(ctx, workspace.CommandRequest{
			SessionID: sess.ID,
			Cwd:       cwd,
			Command:   fmt.Sprintf("touch %q", sentinel),
		})
		if !errors.Is(err, workspace.ErrDedicatedWorkspaceMissing) {
			t.Fatalf("RunCommand(missing dedicated, cwd=%q) = %v, want ErrDedicatedWorkspaceMissing", cwd, err)
		}
		if _, statErr := os.Stat(sentinel); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("process was unexpectedly started when dedicated workspace was missing (cwd=%q)", cwd)
		}
	}

	// 5. Explicit absolute and "~" / "~/..." Cwd overrides follow #148 host-path semantics.
	res, err = pm.RunCommand(ctx, workspace.CommandRequest{SessionID: sess.ID, Cwd: outsideDir, Command: "pwd -P"})
	if err != nil {
		t.Fatalf("RunCommand absolute cwd: %v", err)
	}
	wantOutReal, _ := filepath.EvalSymlinks(outsideDir)
	if strings.TrimSpace(res.Output) != wantOutReal {
		t.Fatalf("absolute cwd output = %q, want %q", strings.TrimSpace(res.Output), wantOutReal)
	}

	res, err = pm.RunCommand(ctx, workspace.CommandRequest{SessionID: sess.ID, Cwd: "~/work", Command: "pwd -P"})
	if err != nil {
		t.Fatalf("RunCommand ~/work cwd: %v", err)
	}
	wantHomeSubReal, _ := filepath.EvalSymlinks(homeSubDir)
	if strings.TrimSpace(res.Output) != wantHomeSubReal {
		t.Fatalf("~/work cwd output = %q, want %q", strings.TrimSpace(res.Output), wantHomeSubReal)
	}

	res, err = pm.RunCommand(ctx, workspace.CommandRequest{SessionID: sess.ID, Cwd: "~", Command: "pwd -P"})
	if err != nil {
		t.Fatalf("RunCommand ~ cwd: %v", err)
	}
	wantHomeReal, _ := filepath.EvalSymlinks(homeDir)
	if strings.TrimSpace(res.Output) != wantHomeReal {
		t.Fatalf("~ cwd output = %q, want %q", strings.TrimSpace(res.Output), wantHomeReal)
	}

	// 6. Missing project directory also returns ErrWorkspaceMissing without falling back to scratch.
	if err := env.mgr.UnbindSessionDir(ctx, sess.ID); err != nil {
		t.Fatalf("UnbindSessionDir: %v", err)
	}
	if err := os.RemoveAll(projDir); err != nil {
		t.Fatalf("RemoveAll(projDir): %v", err)
	}
	if _, err := pm.RunCommand(ctx, workspace.CommandRequest{
		SessionID: sess.ID,
		Command:   fmt.Sprintf("touch %q", sentinel),
	}); !errors.Is(err, workspace.ErrWorkspaceMissing) {
		t.Fatalf("RunCommand(missing project) = %v, want ErrWorkspaceMissing", err)
	}
	if _, statErr := os.Stat(sentinel); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("process was unexpectedly started when project workspace was missing")
	}

	// 7. Unbound standalone session automatically uses scratch directory when WithScratchRoot is set.
	standalone, err := env.store.CreateSession(ctx, store.Session{Title: "scratch-only"})
	if err != nil {
		t.Fatalf("CreateSession standalone: %v", err)
	}
	res, err = pm.RunCommand(ctx, workspace.CommandRequest{SessionID: standalone.ID, Command: "pwd -P"})
	if err != nil {
		t.Fatalf("RunCommand scratch session: %v", err)
	}
	wantScratchReal, _ := filepath.EvalSymlinks(filepath.Join(scratchRoot, standalone.ID))
	if strings.TrimSpace(res.Output) != wantScratchReal {
		t.Fatalf("scratch cwd output = %q, want %q", strings.TrimSpace(res.Output), wantScratchReal)
	}

	// 8. Non-existent, non-directory, and cross-OS Cwd overrides return clear errors.
	if _, err := pm.RunCommand(ctx, workspace.CommandRequest{
		SessionID: standalone.ID,
		Cwd:       filepath.Join(root, "does-not-exist"),
		Command:   "echo hi",
	}); !errors.Is(err, workspace.ErrFileNotFound) {
		t.Fatalf("RunCommand missing cwd = %v, want ErrFileNotFound", err)
	}
	// Create a file for ErrNotDirectory check.
	notADirFile := writeDiskFile(t, outsideDir, "notdir.txt", "x")
	if _, err := pm.RunCommand(ctx, workspace.CommandRequest{
		SessionID: standalone.ID,
		Cwd:       notADirFile,
		Command:   "echo hi",
	}); !errors.Is(err, workspace.ErrNotDirectory) {
		t.Fatalf("RunCommand file cwd = %v, want ErrNotDirectory", err)
	}
	if _, err := pm.RunCommand(ctx, workspace.CommandRequest{
		SessionID: standalone.ID,
		Cwd:       `C:\Windows\System32`,
		Command:   "echo hi",
	}); !errors.Is(err, workspace.ErrCommandInvalid) {
		t.Fatalf("RunCommand cross-OS cwd = %v, want ErrCommandInvalid", err)
	}

	// 9. Unbound session without scratch returns ErrWorkspaceUnbound.
	noScratchEnv := openTestEnv(t)
	noScratchPM := newTestProcessManager(t, noScratchEnv.mgr)
	_, unboundSess := createProjectAndSession(t, noScratchEnv.store)
	if _, err := noScratchPM.RunCommand(ctx, workspace.CommandRequest{
		SessionID: unboundSess.ID,
		Command:   "echo hi",
	}); !errors.Is(err, workspace.ErrWorkspaceUnbound) {
		t.Fatalf("RunCommand unbound without scratch = %v, want ErrWorkspaceUnbound", err)
	}
}

func TestProcessManager_SyncSuccessNonZeroAndTimeout(t *testing.T) {
	requireUnixShell(t)
	t.Parallel()
	ctx := context.Background()

	wsDir := t.TempDir()
	env := openTestEnv(t)
	proj, sess := createProjectAndSession(t, env.store)
	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, wsDir); err != nil {
		t.Fatalf("BindProjectDir: %v", err)
	}
	pm := newTestProcessManager(t, env.mgr, workspace.WithGracefulStopTimeout(200*time.Millisecond))

	// 1. Exit 0 with stdout, stderr, and custom Env.
	res, err := pm.RunCommand(ctx, workspace.CommandRequest{
		SessionID: sess.ID,
		RunID:     "run_1",
		ActionID:  "act_1",
		Command:   `printf 'out:%s\n' "$ERI_TEST_VAR"; printf 'err:line\n' >&2`,
		Env:       []string{"ERI_TEST_VAR=hello-world"},
	})
	if err != nil {
		t.Fatalf("RunCommand sync ok: %v", err)
	}
	if res.Status != workspace.TaskStatusExited || res.Backgrounded || res.ExitCode == nil || *res.ExitCode != 0 {
		t.Fatalf("sync ok result = %+v", res)
	}
	if res.TaskID == "" || res.FinishedAt == nil || res.OutputOffset != 0 || res.NextOffset != res.TotalBytes || res.Truncated {
		t.Fatalf("sync ok metadata = %+v", res)
	}
	if !strings.Contains(res.Output, "out:hello-world") || !strings.Contains(res.Output, "err:line") {
		t.Fatalf("sync ok output = %q", res.Output)
	}

	// 2. Non-zero exit code returns structured result (err == nil) with Status=failed and exact ExitCode.
	failRes, err := pm.RunCommand(ctx, workspace.CommandRequest{
		SessionID: sess.ID,
		Command:   `echo "boom" >&2; exit 7`,
	})
	if err != nil {
		t.Fatalf("RunCommand non-zero exit returned error: %v", err)
	}
	if failRes.Status != workspace.TaskStatusFailed || failRes.Backgrounded || failRes.ExitCode == nil || *failRes.ExitCode != 7 {
		t.Fatalf("non-zero result = %+v", failRes)
	}
	if !strings.Contains(failRes.Output, "boom") {
		t.Fatalf("non-zero output = %q", failRes.Output)
	}

	// 3. Daemon command that fails immediately returns synchronously without backgrounding.
	daemonFail, err := pm.RunCommand(ctx, workspace.CommandRequest{
		SessionID: sess.ID,
		Daemon:    true,
		Command:   `echo "bad config" >&2; exit 3`,
	})
	if err != nil {
		t.Fatalf("RunCommand failing daemon: %v", err)
	}
	if daemonFail.Status != workspace.TaskStatusFailed || daemonFail.Backgrounded || !daemonFail.Daemon || daemonFail.ExitCode == nil || *daemonFail.ExitCode != 3 {
		t.Fatalf("failing daemon result = %+v", daemonFail)
	}

	// 4. Total timeout shorter than foreground timeout terminates synchronously with timed_out.
	pidFile := filepath.Join(wsDir, "timeout_gc.pid")
	toRes, err := pm.RunCommand(ctx, workspace.CommandRequest{
		SessionID:         sess.ID,
		ForegroundTimeout: 5 * time.Second,
		Timeout:           350 * time.Millisecond,
		Command:           fmt.Sprintf(`sleep 30 & echo $! > %q; wait`, pidFile),
	})
	if err != nil {
		t.Fatalf("RunCommand total timeout: %v", err)
	}
	if toRes.Status != workspace.TaskStatusTimedOut || toRes.Backgrounded {
		t.Fatalf("timeout result = %+v, want timed_out foreground", toRes)
	}
	if raw, readErr := os.ReadFile(pidFile); readErr == nil {
		if pid, convErr := strconv.Atoi(strings.TrimSpace(string(raw))); convErr == nil && pid > 0 {
			assertUnixPIDDead(t, pid, "timed-out grandchild")
		}
	}
}

func TestProcessManager_ForegroundCancelKillsProcessGroup(t *testing.T) {
	requireUnixShell(t)
	t.Parallel()
	ctx := context.Background()

	wsDir := t.TempDir()
	env := openTestEnv(t)
	proj, sess := createProjectAndSession(t, env.store)
	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, wsDir); err != nil {
		t.Fatalf("BindProjectDir: %v", err)
	}
	pm := newTestProcessManager(t, env.mgr, workspace.WithGracefulStopTimeout(200*time.Millisecond))

	// Pre-canceled context never starts a process.
	preCanceled, preCancel := context.WithCancel(ctx)
	preCancel()
	if _, err := pm.RunCommand(preCanceled, workspace.CommandRequest{
		SessionID: sess.ID,
		Command:   "echo should-not-run",
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-canceled RunCommand = %v, want context.Canceled", err)
	}

	// Cancel during foreground wait kills the entire process group including grandchildren.
	pidFile := filepath.Join(wsDir, "fg_cancel_gc.pid")
	runCtx, cancel := context.WithCancel(ctx)
	errCh := make(chan error, 1)
	go func() {
		_, err := pm.RunCommand(runCtx, workspace.CommandRequest{
			SessionID:         sess.ID,
			ForegroundTimeout: 10 * time.Second,
			Command:           fmt.Sprintf(`sleep 30 & echo $! > %q; wait`, pidFile),
		})
		errCh <- err
	}()

	gcPID := waitForPIDFile(t, pidFile, 3*time.Second)
	if !isUnixPIDAlive(gcPID) {
		t.Fatalf("grandchild pid %d should be alive before cancellation", gcPID)
	}

	cancel()
	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("RunCommand after foreground cancel = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("RunCommand did not return promptly after foreground context cancel")
	}

	assertUnixPIDDead(t, gcPID, "foreground-canceled grandchild")
	if running := pm.ListTasks(workspace.TaskListFilter{SessionID: sess.ID}); len(running) != 0 {
		t.Fatalf("expected 0 running tasks after foreground cancel, got %+v", running)
	}
}

func TestProcessManager_AutoBackgroundAndUTF8CursorPagination(t *testing.T) {
	requireUnixShell(t)
	t.Parallel()
	ctx := context.Background()

	wsDir := t.TempDir()
	env := openTestEnv(t)
	proj, sess := createProjectAndSession(t, env.store)
	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, wsDir); err != nil {
		t.Fatalf("BindProjectDir: %v", err)
	}
	pm := newTestProcessManager(t, env.mgr, workspace.WithDefaultForegroundTimeout(150*time.Millisecond))

	gateFile := filepath.Join(wsDir, "go.gate")
	cmd := fmt.Sprintf(`printf '第一段🚀\n'; while [ ! -f %q ]; do sleep 0.02; done; printf '第二段世界\n'`, gateFile)
	res, err := pm.RunCommand(ctx, workspace.CommandRequest{
		SessionID:         sess.ID,
		RunID:             "run_bg",
		ForegroundTimeout: 150 * time.Millisecond,
		Command:           cmd,
	})
	if err != nil {
		t.Fatalf("RunCommand auto-background: %v", err)
	}
	if !res.Backgrounded || res.Status != workspace.TaskStatusRunning || res.TaskID == "" || res.ExitCode != nil {
		t.Fatalf("auto-background result = %+v, want backgrounded running", res)
	}
	if !utf8.ValidString(res.Output) {
		t.Fatalf("initial output is not valid UTF-8: %q", res.Output)
	}

	// Unblock the second phase so the background process completes.
	writeDiskFile(t, wsDir, "go.gate", "go")

	// Incrementally paginate with tiny LimitBytes=2 (smaller than 3-byte CJK and 4-byte emoji runes)
	// to verify UTF-8 boundary safety and guaranteed forward progress.
	var collected strings.Builder
	collected.WriteString(res.Output)
	cursor := res.NextOffset
	deadline := time.Now().Add(10 * time.Second)
	for {
		out, err := pm.ReadTaskOutput(workspace.TaskOutputRequest{
			TaskID:     res.TaskID,
			Offset:     cursor,
			LimitBytes: 2,
		})
		if err != nil {
			t.Fatalf("ReadTaskOutput(offset=%d): %v", cursor, err)
		}
		if !utf8.ValidString(out.Output) {
			t.Fatalf("chunk at offset %d is invalid UTF-8: %x", out.Offset, []byte(out.Output))
		}
		collected.WriteString(out.Output)
		cursor = out.NextOffset
		if out.EOF {
			if out.Status != workspace.TaskStatusExited {
				t.Fatalf("EOF status = %q, want exited", out.Status)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out paginating background output; collected so far=%q cursor=%d", collected.String(), cursor)
		}
		if len(out.Output) == 0 {
			time.Sleep(15 * time.Millisecond)
		}
	}

	want := "第一段🚀\n第二段世界\n"
	if collected.String() != want {
		t.Fatalf("reconstructed output = %q, want %q", collected.String(), want)
	}

	// Verify bounded ring buffer incremental circular wrap-around keeps UTF-8 boundaries valid.
	wrapPM := newTestProcessManager(t, env.mgr,
		workspace.WithMaxOutputBytes(20),
		workspace.WithDefaultOutputLimitBytes(8),
	)
	wrapRes, err := wrapPM.RunCommand(ctx, workspace.CommandRequest{
		SessionID: sess.ID,
		Command:   `for i in 1 2 3 4 5 6; do printf '块%d-中文字\n' "$i"; sleep 0.02; done`,
	})
	if err != nil {
		t.Fatalf("RunCommand incremental wrap: %v", err)
	}
	if !wrapRes.Truncated || wrapRes.OutputOffset <= 0 || !utf8.ValidString(wrapRes.Output) {
		t.Fatalf("incremental wrap result = %+v, want Truncated=true, OutputOffset>0, valid UTF-8", wrapRes)
	}
	// Paginate remaining retained bytes with default LimitBytes=8 until EOF.
	var tailBuf strings.Builder
	tailBuf.WriteString(wrapRes.Output)
	tailCursor := wrapRes.NextOffset
	for {
		page, pageErr := wrapPM.ReadTaskOutput(workspace.TaskOutputRequest{
			TaskID: wrapRes.TaskID,
			Offset: tailCursor,
		})
		if pageErr != nil {
			t.Fatalf("ReadTaskOutput wrap tail: %v", pageErr)
		}
		if !utf8.ValidString(page.Output) {
			t.Fatalf("wrap tail page invalid UTF-8: %x", []byte(page.Output))
		}
		tailBuf.WriteString(page.Output)
		tailCursor = page.NextOffset
		if page.EOF {
			break
		}
	}
	if !strings.Contains(tailBuf.String(), "6-中文字") {
		t.Fatalf("wrap tail = %q, want to contain latest line '6-中文字'", tailBuf.String())
	}

	// Offset beyond TotalBytes clamps cleanly and reports EOF for finished tasks.
	pastEOF, err := wrapPM.ReadTaskOutput(workspace.TaskOutputRequest{
		TaskID: wrapRes.TaskID,
		Offset: wrapRes.TotalBytes + 999,
	})
	if err != nil || pastEOF.Output != "" || pastEOF.NextOffset != wrapRes.TotalBytes || !pastEOF.EOF {
		t.Fatalf("ReadTaskOutput past EOF = (%+v, %v)", pastEOF, err)
	}

	// Verify single oversized write ring buffer eviction keeps UTF-8 boundaries valid and sets Truncated=true.
	smallPM := newTestProcessManager(t, env.mgr, workspace.WithMaxOutputBytes(16))
	payload := strings.Repeat("你好世界", 6) // 6 * 12 = 72 bytes (> 16 byte ring buffer)
	evictRes, err := smallPM.RunCommand(ctx, workspace.CommandRequest{
		SessionID: sess.ID,
		Command:   fmt.Sprintf(`printf '%s'`, payload),
	})
	if err != nil {
		t.Fatalf("RunCommand ring buffer overflow: %v", err)
	}
	if !evictRes.Truncated || evictRes.OutputOffset <= 0 || evictRes.TotalBytes != int64(len(payload)) {
		t.Fatalf("eviction result = %+v, want Truncated=true, OutputOffset>0, TotalBytes=%d", evictRes, len(payload))
	}
	if !utf8.ValidString(evictRes.Output) || !strings.HasSuffix(payload, evictRes.Output) {
		t.Fatalf("evicted output = %q (validUTF8=%v), want valid UTF-8 suffix of payload", evictRes.Output, utf8.ValidString(evictRes.Output))
	}

	// Arbitrary mid-rune caller offset also aligns cleanly to the next UTF-8 rune start.
	mid, err := smallPM.ReadTaskOutput(workspace.TaskOutputRequest{
		TaskID:     evictRes.TaskID,
		Offset:     evictRes.OutputOffset + 1,
		LimitBytes: 64,
	})
	if err != nil {
		t.Fatalf("ReadTaskOutput mid-rune: %v", err)
	}
	if !utf8.ValidString(mid.Output) || !mid.EOF {
		t.Fatalf("mid-rune read = %+v, want valid UTF-8 + EOF", mid)
	}
}

func TestProcessManager_WriteTaskInputInteractive(t *testing.T) {
	requireUnixShell(t)
	t.Parallel()
	ctx := context.Background()

	wsDir := t.TempDir()
	env := openTestEnv(t)
	proj, sess := createProjectAndSession(t, env.store)
	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, wsDir); err != nil {
		t.Fatalf("BindProjectDir: %v", err)
	}
	pm := newTestProcessManager(t, env.mgr)

	res, err := pm.RunCommand(ctx, workspace.CommandRequest{
		SessionID:         sess.ID,
		ForegroundTimeout: 120 * time.Millisecond,
		Command:           `IFS= read -r line; printf 'ACK:%s\n' "$line"`,
	})
	if err != nil {
		t.Fatalf("RunCommand interactive: %v", err)
	}
	if !res.Backgrounded || res.Status != workspace.TaskStatusRunning {
		t.Fatalf("interactive command should background while waiting for stdin: %+v", res)
	}

	// Empty write on running task is a valid no-op.
	if err := pm.WriteTaskInput(ctx, res.TaskID, ""); err != nil {
		t.Fatalf("WriteTaskInput empty: %v", err)
	}

	// Pre-canceled WriteTaskInput honors ctx.Err() without writing.
	canceledWrite, cancelWrite := context.WithCancel(ctx)
	cancelWrite()
	if err := pm.WriteTaskInput(canceledWrite, res.TaskID, "ignored\n"); !errors.Is(err, context.Canceled) {
		t.Fatalf("WriteTaskInput canceled ctx = %v, want context.Canceled", err)
	}

	// Write line to stdin and verify clean exit with echoed output.
	if err := pm.WriteTaskInput(ctx, res.TaskID, "hello-eri\n"); err != nil {
		t.Fatalf("WriteTaskInput: %v", err)
	}

	snap := waitForTaskStatus(t, pm, res.TaskID, workspace.TaskStatusExited, 3*time.Second)
	if snap.ExitCode == nil || *snap.ExitCode != 0 {
		t.Fatalf("interactive exit snapshot = %+v, want exit_code=0", snap)
	}
	out, err := pm.ReadTaskOutput(workspace.TaskOutputRequest{TaskID: res.TaskID})
	if err != nil {
		t.Fatalf("ReadTaskOutput: %v", err)
	}
	if strings.TrimSpace(out.Output) != "ACK:hello-eri" || !out.EOF {
		t.Fatalf("interactive output = %+v, want ACK:hello-eri + EOF", out)
	}

	// Writing to a finished task must return ErrTaskNotRunning.
	if err := pm.WriteTaskInput(ctx, res.TaskID, "late\n"); !errors.Is(err, workspace.ErrTaskNotRunning) {
		t.Fatalf("WriteTaskInput after exit = %v, want ErrTaskNotRunning", err)
	}
}

func TestProcessManager_GrandchildReaping_Stop_ReapRun_ReapSession_Close(t *testing.T) {
	requireUnixShell(t)
	t.Parallel()
	ctx := context.Background()

	wsDir := t.TempDir()
	env := openTestEnv(t)
	proj, sess1 := createProjectAndSession(t, env.store)
	sess2, err := env.store.CreateSession(ctx, store.Session{ProjectID: proj.ID, Title: "session-2"})
	if err != nil {
		t.Fatalf("CreateSession sess2: %v", err)
	}
	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, wsDir); err != nil {
		t.Fatalf("BindProjectDir: %v", err)
	}

	pm := newTestProcessManager(t, env.mgr, workspace.WithGracefulStopTimeout(180*time.Millisecond))

	spawnGrandchild := func(sessionID, runID, name string, daemon, ignoreTERM bool) (string, int) {
		t.Helper()
		pidFile := filepath.Join(wsDir, name+".pid")
		var script string
		if ignoreTERM {
			// Grandchild ignores SIGTERM so we verify SIGTERM -> SIGKILL escalation kills it.
			script = fmt.Sprintf(`(trap '' TERM; sleep 60) & echo $! > %q; wait`, pidFile)
		} else {
			script = fmt.Sprintf(`sleep 60 & echo $! > %q; wait`, pidFile)
		}
		res, runErr := pm.RunCommand(ctx, workspace.CommandRequest{
			SessionID:         sessionID,
			RunID:             runID,
			ForegroundTimeout: 100 * time.Millisecond,
			Daemon:            daemon,
			Command:           script,
		})
		if runErr != nil {
			t.Fatalf("spawn %s: %v", name, runErr)
		}
		if !res.Backgrounded || res.Status != workspace.TaskStatusRunning {
			t.Fatalf("spawn %s should be backgrounded running, got %+v", name, res)
		}
		gcPID := waitForPIDFile(t, pidFile, 3*time.Second)
		if !isUnixPIDAlive(gcPID) {
			t.Fatalf("spawn %s grandchild pid=%d is not alive", name, gcPID)
		}
		return res.TaskID, gcPID
	}

	// 1. StopTask kills stubborn SIGTERM-ignoring grandchild via SIGKILL escalation, and is idempotent.
	stopTaskID, stopGCPID := spawnGrandchild(sess1.ID, "run_stop", "stop_stubborn", false, true)
	stopped, err := pm.StopTask(ctx, stopTaskID)
	if err != nil {
		t.Fatalf("StopTask: %v", err)
	}
	if stopped.Status != workspace.TaskStatusStopped || stopped.FinishedAt == nil {
		t.Fatalf("StopTask snapshot = %+v, want stopped", stopped)
	}
	assertUnixPIDDead(t, stopGCPID, "StopTask stubborn grandchild")

	stoppedAgain, err := pm.StopTask(ctx, stopTaskID)
	if err != nil || stoppedAgain.Status != workspace.TaskStatusStopped {
		t.Fatalf("idempotent StopTask = (%+v, %v), want stopped", stoppedAgain, err)
	}

	// 2. ReapRunNonDaemons kills run1 non-daemon (with grandchild) while preserving run1 daemon & run2 non-daemon.
	run1NonDaemonID, run1NonDaemonPID := spawnGrandchild(sess1.ID, "run_1", "r1_nondaemon", false, false)
	run1DaemonID, run1DaemonPID := spawnGrandchild(sess1.ID, "run_1", "r1_daemon", true, false)
	run2NonDaemonID, run2NonDaemonPID := spawnGrandchild(sess1.ID, "run_2", "r2_nondaemon", false, false)
	sess2DaemonID, sess2DaemonPID := spawnGrandchild(sess2.ID, "run_3", "s2_daemon", true, false)

	if err := pm.ReapRunNonDaemons(ctx, "run_1"); err != nil {
		t.Fatalf("ReapRunNonDaemons(run_1): %v", err)
	}
	assertUnixPIDDead(t, run1NonDaemonPID, "run_1 non-daemon grandchild")
	if snap, err := pm.GetTask(run1NonDaemonID); err != nil || snap.Status != workspace.TaskStatusStopped {
		t.Fatalf("run_1 non-daemon task = (%+v, %v), want stopped", snap, err)
	}
	if snap, err := pm.GetTask(run1DaemonID); err != nil || snap.Status != workspace.TaskStatusRunning || !isUnixPIDAlive(run1DaemonPID) {
		t.Fatalf("run_1 daemon must survive ReapRunNonDaemons: snap=%+v err=%v alive=%v", snap, err, isUnixPIDAlive(run1DaemonPID))
	}
	if snap, err := pm.GetTask(run2NonDaemonID); err != nil || snap.Status != workspace.TaskStatusRunning || !isUnixPIDAlive(run2NonDaemonPID) {
		t.Fatalf("run_2 non-daemon must survive ReapRunNonDaemons(run_1): snap=%+v err=%v", snap, err)
	}

	// 3. ReapSession kills ALL tasks in sess1 (including run1 daemon & run2 non-daemon) while preserving sess2.
	if err := pm.ReapSession(ctx, sess1.ID); err != nil {
		t.Fatalf("ReapSession(sess1): %v", err)
	}
	assertUnixPIDDead(t, run1DaemonPID, "sess1 daemon grandchild")
	assertUnixPIDDead(t, run2NonDaemonPID, "sess1 run2 grandchild")
	if running := pm.ListTasks(workspace.TaskListFilter{SessionID: sess1.ID}); len(running) != 0 {
		t.Fatalf("sess1 running tasks after ReapSession = %+v, want empty", running)
	}
	if snap, err := pm.GetTask(sess2DaemonID); err != nil || snap.Status != workspace.TaskStatusRunning || !isUnixPIDAlive(sess2DaemonPID) {
		t.Fatalf("sess2 daemon must survive ReapSession(sess1): snap=%+v err=%v", snap, err)
	}

	// 4. Close kills remaining tasks across all sessions, is idempotent, and rejects new RunCommand calls.
	if err := pm.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	assertUnixPIDDead(t, sess2DaemonPID, "sess2 daemon grandchild after Close")
	if err := pm.Close(ctx); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if _, err := pm.RunCommand(ctx, workspace.CommandRequest{
		SessionID: sess2.ID,
		Command:   "echo after-close",
	}); !errors.Is(err, workspace.ErrProcessManagerClosed) {
		t.Fatalf("RunCommand after Close = %v, want ErrProcessManagerClosed", err)
	}
}

func TestProcessManager_ListTasksFilteringOrderingAndRetention(t *testing.T) {
	requireUnixShell(t)
	t.Parallel()
	ctx := context.Background()

	wsDir := t.TempDir()
	env := openTestEnv(t)
	proj, sess1 := createProjectAndSession(t, env.store)
	sess2, err := env.store.CreateSession(ctx, store.Session{ProjectID: proj.ID, Title: "sess-2"})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, wsDir); err != nil {
		t.Fatalf("BindProjectDir: %v", err)
	}

	pm := newTestProcessManager(t, env.mgr, workspace.WithMaxRetainedTasks(2))

	// Start one long-running task (must never be evicted by finished-task retention cap).
	bgRes, err := pm.RunCommand(ctx, workspace.CommandRequest{
		SessionID:         sess1.ID,
		RunID:             "run_a",
		ForegroundTimeout: 80 * time.Millisecond,
		Command:           "sleep 30",
	})
	if err != nil || !bgRes.Backgrounded {
		t.Fatalf("start bg task = (%+v, %v)", bgRes, err)
	}

	// Run 3 short finished tasks across two sessions and runs -> only the newest 2 finished tasks remain.
	var finIDs []string
	for i, tc := range []struct {
		sessID, runID string
	}{
		{sess1.ID, "run_a"},
		{sess2.ID, "run_b"},
		{sess1.ID, "run_c"},
	} {
		r, runErr := pm.RunCommand(ctx, workspace.CommandRequest{
			SessionID: tc.sessID,
			RunID:     tc.runID,
			Command:   fmt.Sprintf("echo task-%d", i),
		})
		if runErr != nil {
			t.Fatalf("short task %d: %v", i, runErr)
		}
		finIDs = append(finIDs, r.TaskID)
	}

	// Default filter (IncludeFinished=false) returns only the running task.
	runningOnly := pm.ListTasks(workspace.TaskListFilter{})
	if len(runningOnly) != 1 || runningOnly[0].TaskID != bgRes.TaskID {
		t.Fatalf("ListTasks(runningOnly) = %+v, want only %s", runningOnly, bgRes.TaskID)
	}

	// IncludeFinished=true preserves stable creation order and enforces maxRetainedTasks=2 for finished tasks.
	all := pm.ListTasks(workspace.TaskListFilter{IncludeFinished: true})
	if len(all) != 3 {
		t.Fatalf("ListTasks(all) len = %d (%+v), want 3 (1 running + 2 newest finished)", len(all), all)
	}
	if all[0].TaskID != bgRes.TaskID || all[1].TaskID != finIDs[1] || all[2].TaskID != finIDs[2] {
		t.Fatalf("ListTasks(all) order = [%s, %s, %s], want [%s, %s, %s]",
			all[0].TaskID, all[1].TaskID, all[2].TaskID, bgRes.TaskID, finIDs[1], finIDs[2])
	}
	if _, err := pm.GetTask(finIDs[0]); !errors.Is(err, workspace.ErrTaskNotFound) {
		t.Fatalf("oldest evicted task GetTask = %v, want ErrTaskNotFound", err)
	}

	// Filter by SessionID and RunID.
	bySess2 := pm.ListTasks(workspace.TaskListFilter{SessionID: sess2.ID, IncludeFinished: true})
	if len(bySess2) != 1 || bySess2[0].TaskID != finIDs[1] {
		t.Fatalf("ListTasks(sess2) = %+v, want [%s]", bySess2, finIDs[1])
	}
	byRunC := pm.ListTasks(workspace.TaskListFilter{RunID: "run_c", IncludeFinished: true})
	if len(byRunC) != 1 || byRunC[0].TaskID != finIDs[2] {
		t.Fatalf("ListTasks(run_c) = %+v, want [%s]", byRunC, finIDs[2])
	}
}

func TestProcessManager_OnTaskChangeAndCoreShutdownIntegration(t *testing.T) {
	requireUnixShell(t)
	t.Parallel()
	ctx := context.Background()

	homeDir := t.TempDir()
	wsDir := t.TempDir()
	st, err := store.Open(filepath.Join(homeDir, "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	mgr, err := workspace.NewManager(st)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	var (
		cbMu   sync.Mutex
		events = make(map[string][]workspace.TaskStatus)
		doneWG sync.WaitGroup
		pmRef  *workspace.ProcessManager
	)
	doneWG.Add(2) // Expect terminal notifications for 1 sync task + 1 shutdown-reaped daemon task.

	pm, err := workspace.NewProcessManager(
		mgr,
		workspace.WithGracefulStopTimeout(200*time.Millisecond),
		workspace.WithOnTaskChange(func(snap workspace.TaskSnapshot) {
			// Verify callback runs outside ProcessManager locks (calling GetTask/ListTasks must not deadlock).
			if pmRef != nil {
				_, _ = pmRef.GetTask(snap.TaskID)
				_ = pmRef.ListTasks(workspace.TaskListFilter{SessionID: snap.SessionID, IncludeFinished: true})
			}
			cbMu.Lock()
			events[snap.TaskID] = append(events[snap.TaskID], snap.Status)
			cbMu.Unlock()
			if snap.Status.IsTerminal() {
				doneWG.Done()
			}
		}),
	)
	if err != nil {
		t.Fatalf("NewProcessManager: %v", err)
	}
	pmRef = pm

	rt, err := core.New(
		core.WithHome(homeDir),
		core.WithStore(st),
		workspace.ModuleOption(mgr),
		workspace.ProcessReaperOption(pm),
	)
	if err != nil {
		t.Fatalf("core.New with ProcessReaperOption: %v", err)
	}

	proj, sess := createProjectAndSession(t, st)
	if _, err := mgr.BindProjectDir(ctx, proj.ID, wsDir); err != nil {
		t.Fatalf("BindProjectDir: %v", err)
	}

	// 1. Short sync command emits running -> exited in strict order.
	syncRes, err := pm.RunCommand(ctx, workspace.CommandRequest{
		SessionID: sess.ID,
		Command:   "echo ok",
	})
	if err != nil {
		t.Fatalf("RunCommand sync: %v", err)
	}

	// 2. Launch a background daemon with a grandchild process, then call core.Runtime.Shutdown.
	pidFile := filepath.Join(wsDir, "shutdown_gc.pid")
	bgRes, err := pm.RunCommand(ctx, workspace.CommandRequest{
		SessionID:         sess.ID,
		Daemon:            true,
		ForegroundTimeout: 100 * time.Millisecond,
		Command:           fmt.Sprintf(`sleep 60 & echo $! > %q; wait`, pidFile),
	})
	if err != nil || !bgRes.Backgrounded {
		t.Fatalf("RunCommand daemon = (%+v, %v)", bgRes, err)
	}
	gcPID := waitForPIDFile(t, pidFile, 3*time.Second)
	if !isUnixPIDAlive(gcPID) {
		t.Fatalf("daemon grandchild pid=%d should be alive before Runtime.Shutdown", gcPID)
	}

	// Step 2 subprocess reaper must automatically terminate the running background daemon and grandchild.
	shutdownCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := rt.Shutdown(shutdownCtx); err != nil {
		t.Fatalf("Runtime.Shutdown: %v", err)
	}

	assertUnixPIDDead(t, gcPID, "Runtime.Shutdown daemon grandchild")
	snap, err := pm.GetTask(bgRes.TaskID)
	if err != nil || snap.Status != workspace.TaskStatusStopped {
		t.Fatalf("daemon task after Runtime.Shutdown = (%+v, %v), want stopped", snap, err)
	}

	// Wait for terminal callbacks and verify strict running -> terminal ordering for both tasks.
	cbDone := make(chan struct{})
	go func() {
		doneWG.Wait()
		close(cbDone)
	}()
	select {
	case <-cbDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for WithOnTaskChange terminal callbacks")
	}

	cbMu.Lock()
	syncSeq := append([]workspace.TaskStatus(nil), events[syncRes.TaskID]...)
	bgSeq := append([]workspace.TaskStatus(nil), events[bgRes.TaskID]...)
	cbMu.Unlock()

	if len(syncSeq) != 2 || syncSeq[0] != workspace.TaskStatusRunning || syncSeq[1] != workspace.TaskStatusExited {
		t.Fatalf("sync task transitions = %v, want [running exited]", syncSeq)
	}
	if len(bgSeq) != 2 || bgSeq[0] != workspace.TaskStatusRunning || bgSeq[1] != workspace.TaskStatusStopped {
		t.Fatalf("daemon task transitions = %v, want [running stopped]", bgSeq)
	}
}

func TestProcessManager_ConcurrentOperationsRaceFree(t *testing.T) {
	requireUnixShell(t)
	t.Parallel()
	ctx := context.Background()

	wsDir := t.TempDir()
	env := openTestEnv(t)
	proj, sess := createProjectAndSession(t, env.store)
	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, wsDir); err != nil {
		t.Fatalf("BindProjectDir: %v", err)
	}
	pm := newTestProcessManager(t, env.mgr, workspace.WithGracefulStopTimeout(150*time.Millisecond))

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			runID := fmt.Sprintf("run_%d", idx%2)
			res, err := pm.RunCommand(ctx, workspace.CommandRequest{
				SessionID:         sess.ID,
				RunID:             runID,
				ForegroundTimeout: 80 * time.Millisecond,
				Daemon:            idx%3 == 0,
				Command:           fmt.Sprintf(`echo "worker-%d"; sleep 5`, idx),
			})
			if err != nil {
				if !errors.Is(err, workspace.ErrProcessManagerClosed) {
					t.Errorf("worker %d RunCommand: %v", idx, err)
				}
				return
			}
			_, _ = pm.GetTask(res.TaskID)
			_, _ = pm.ReadTaskOutput(workspace.TaskOutputRequest{TaskID: res.TaskID, Offset: 0, LimitBytes: 32})
			_ = pm.ListTasks(workspace.TaskListFilter{SessionID: sess.ID, IncludeFinished: true})
			if idx%2 == 0 {
				_, _ = pm.StopTask(ctx, res.TaskID)
			}
		}(i)
	}

	// Concurrently exercise ReapRunNonDaemons and Close against active launches.
	time.Sleep(60 * time.Millisecond)
	_ = pm.ReapRunNonDaemons(ctx, "run_0")
	wg.Wait()

	if err := pm.Close(ctx); err != nil {
		t.Fatalf("Close after concurrent ops: %v", err)
	}
	if running := pm.ListTasks(workspace.TaskListFilter{}); len(running) != 0 {
		t.Fatalf("running tasks after Close = %+v, want empty", running)
	}
}

func TestProcessManager_BackgroundTimeoutDetachedGrandchildAndCustomShell(t *testing.T) {
	requireUnixShell(t)
	t.Parallel()
	ctx := context.Background()

	wsDir := t.TempDir()
	env := openTestEnv(t)
	proj, sess := createProjectAndSession(t, env.store)
	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, wsDir); err != nil {
		t.Fatalf("BindProjectDir: %v", err)
	}

	// 1. Backgrounded task hitting total Timeout after detaching reaps grandchild and marks timed_out.
	pm := newTestProcessManager(t, env.mgr,
		workspace.WithProcessShell("/bin/sh", "-c"),
		workspace.WithDefaultCommandTimeout(30*time.Second),
		workspace.WithGracefulStopTimeout(150*time.Millisecond),
	)
	bgTimeoutPIDFile := filepath.Join(wsDir, "bg_timeout_gc.pid")
	bgRes, err := pm.RunCommand(ctx, workspace.CommandRequest{
		SessionID:         sess.ID,
		ForegroundTimeout: 80 * time.Millisecond,
		Timeout:           600 * time.Millisecond,
		Command:           fmt.Sprintf(`sleep 30 & echo $! > %q; wait`, bgTimeoutPIDFile),
	})
	if err != nil || !bgRes.Backgrounded {
		t.Fatalf("background timeout launch = (%+v, %v)", bgRes, err)
	}
	gcPID := waitForPIDFile(t, bgTimeoutPIDFile, 5*time.Second)
	snap := waitForTaskStatus(t, pm, bgRes.TaskID, workspace.TaskStatusTimedOut, 5*time.Second)
	if snap.Error == "" {
		t.Fatalf("timed_out snapshot should include error detail: %+v", snap)
	}
	assertUnixPIDDead(t, gcPID, "background timed-out grandchild")

	// 2. Direct shell exits immediately while backgrounded grandchild holds stdout open;
	// StopTask with short context deadline escalates to SIGKILL and leaves zero orphans.
	detachedPIDFile := filepath.Join(wsDir, "detached_gc.pid")
	detRes, err := pm.RunCommand(ctx, workspace.CommandRequest{
		SessionID:         sess.ID,
		ForegroundTimeout: 100 * time.Millisecond,
		Command:           fmt.Sprintf(`(trap '' TERM; sleep 60) & echo $! > %q; echo started`, detachedPIDFile),
	})
	if err != nil || !detRes.Backgrounded {
		t.Fatalf("detached grandchild launch = (%+v, %v)", detRes, err)
	}
	detPID := waitForPIDFile(t, detachedPIDFile, 2*time.Second)
	shortStopCtx, cancelShort := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancelShort()
	stopped, err := pm.StopTask(shortStopCtx, detRes.TaskID)
	if err != nil {
		t.Fatalf("StopTask detached grandchild: %v", err)
	}
	if stopped.Status != workspace.TaskStatusStopped {
		t.Fatalf("StopTask detached grandchild status = %q, want stopped", stopped.Status)
	}
	assertUnixPIDDead(t, detPID, "detached pipe-holding grandchild")

	// 3. Invalid shell binary fails cleanly on cmd.Start() without registering a phantom task.
	badShellPM := newTestProcessManager(t, env.mgr, workspace.WithProcessShell("/nonexistent/eri-shell-missing"))
	if _, err := badShellPM.RunCommand(ctx, workspace.CommandRequest{
		SessionID: sess.ID,
		Command:   "echo hi",
	}); err == nil {
		t.Fatal("RunCommand with missing shell binary unexpectedly succeeded")
	}
	if tasks := badShellPM.ListTasks(workspace.TaskListFilter{IncludeFinished: true}); len(tasks) != 0 {
		t.Fatalf("failed start should leave 0 tasks, got %+v", tasks)
	}
}
