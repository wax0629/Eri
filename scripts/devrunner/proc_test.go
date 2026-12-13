package main

import (
	"context"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestHelperProcess is invoked as a subprocess by proc_test.go via os.Executable().
func TestHelperProcess(_ *testing.T) {
	mode := os.Getenv("GO_WANT_DEVRUNNER_HELPER")
	if mode == "" {
		return
	}

	switch mode {
	case "graceful":
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		readyFile := os.Getenv("HELPER_READY_FILE")
		gracefulFile := os.Getenv("HELPER_GRACEFUL_FILE")
		if readyFile != "" {
			_ = os.WriteFile(readyFile, []byte(strconv.Itoa(os.Getpid())), 0o600)
		}
		select {
		case <-ctx.Done():
			if gracefulFile != "" {
				_ = os.WriteFile(gracefulFile, []byte("ok"), 0o600)
			}
			stop()
			os.Exit(0)
		case <-time.After(20 * time.Second):
			stop()
			os.Exit(3)
		}

	case "tree":
		// Ignore interrupt/SIGTERM so Stop(shortGrace) must escalate to Job Object / -pgid SIGKILL.
		ch := make(chan os.Signal, 2)
		signal.Notify(ch, os.Interrupt, syscall.SIGTERM)

		exe, err := os.Executable()
		if err != nil {
			os.Exit(4)
		}
		child := exec.Command(exe, "-test.run=TestHelperProcess")
		child.Env = append(os.Environ(), "GO_WANT_DEVRUNNER_HELPER=grandchild")
		if err := child.Start(); err != nil {
			os.Exit(5)
		}

		readyFile := os.Getenv("HELPER_READY_FILE")
		if readyFile != "" {
			_ = os.WriteFile(readyFile, []byte(strconv.Itoa(os.Getpid())), 0o600)
		}
		time.Sleep(30 * time.Second)
		os.Exit(0)

	case "root-exit-early":
		exe, err := os.Executable()
		if err != nil {
			os.Exit(4)
		}
		child := exec.Command(exe, "-test.run=TestHelperProcess")
		child.Env = append(os.Environ(), "GO_WANT_DEVRUNNER_HELPER=grandchild")
		if err := child.Start(); err != nil {
			os.Exit(5)
		}
		// Wait briefly until the grandchild has written its PID file, then exit root cleanly
		// while leaving the grandchild alive in the same process group / Job Object.
		pidFile := os.Getenv("HELPER_GRANDCHILD_PID_FILE")
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if data, err := os.ReadFile(pidFile); err == nil && len(strings.TrimSpace(string(data))) > 0 {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		os.Exit(0)

	case "grandchild":
		ch := make(chan os.Signal, 2)
		signal.Notify(ch, os.Interrupt, syscall.SIGTERM)
		pidFile := os.Getenv("HELPER_GRANDCHILD_PID_FILE")
		if pidFile != "" {
			_ = os.WriteFile(pidFile, []byte(strconv.Itoa(os.Getpid())), 0o600)
		}
		time.Sleep(30 * time.Second)
		os.Exit(0)
	}
}

func TestManagedProcess_TreeTerminationCleansGrandchild(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	tmpDir := t.TempDir()
	readyFile := filepath.Join(tmpDir, "ready.pid")
	grandchildPIDFile := filepath.Join(tmpDir, "grandchild.pid")

	proc, err := startManagedProcess(processSpec{
		name: exe,
		args: []string{"-test.run=TestHelperProcess"},
		env: append(os.Environ(),
			"GO_WANT_DEVRUNNER_HELPER=tree",
			"HELPER_READY_FILE="+readyFile,
			"HELPER_GRANDCHILD_PID_FILE="+grandchildPIDFile,
		),
	})
	if err != nil {
		t.Fatalf("startManagedProcess: %v", err)
	}
	defer func() { _ = proc.Stop(100 * time.Millisecond) }()

	waitForFileContent(t, readyFile, 5*time.Second)
	grandchildPIDStr := waitForFileContent(t, grandchildPIDFile, 5*time.Second)
	grandchildPID, err := strconv.Atoi(strings.TrimSpace(grandchildPIDStr))
	if err != nil || grandchildPID <= 0 {
		t.Fatalf("invalid grandchild PID %q: %v", grandchildPIDStr, err)
	}
	if !isProcessAlive(grandchildPID) {
		t.Fatalf("expected grandchild PID %d to be alive before Stop", grandchildPID)
	}

	_ = proc.Stop(100 * time.Millisecond)

	waitForProcessExit(t, grandchildPID, 3*time.Second)
}

func TestManagedProcess_RootExitsEarlyStillCleansGrandchild(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	tmpDir := t.TempDir()
	grandchildPIDFile := filepath.Join(tmpDir, "grandchild.pid")

	proc, err := startManagedProcess(processSpec{
		name: exe,
		args: []string{"-test.run=TestHelperProcess"},
		env: append(os.Environ(),
			"GO_WANT_DEVRUNNER_HELPER=root-exit-early",
			"HELPER_GRANDCHILD_PID_FILE="+grandchildPIDFile,
		),
	})
	if err != nil {
		t.Fatalf("startManagedProcess: %v", err)
	}
	defer func() { _ = proc.Stop(100 * time.Millisecond) }()

	// Wait for the root process to exit on its own while the grandchild stays alive.
	select {
	case <-proc.Done():
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for root-exit-early process to exit")
	}

	grandchildPIDStr := waitForFileContent(t, grandchildPIDFile, 5*time.Second)
	grandchildPID, err := strconv.Atoi(strings.TrimSpace(grandchildPIDStr))
	if err != nil || grandchildPID <= 0 {
		t.Fatalf("invalid grandchild PID %q: %v", grandchildPIDStr, err)
	}
	if !isProcessAlive(grandchildPID) {
		t.Fatalf("expected grandchild PID %d to remain alive after root exited", grandchildPID)
	}

	_ = proc.Stop(100 * time.Millisecond)

	waitForProcessExit(t, grandchildPID, 3*time.Second)
}

func TestManagedProcess_GracefulStop(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	tmpDir := t.TempDir()
	readyFile := filepath.Join(tmpDir, "ready.pid")
	gracefulFile := filepath.Join(tmpDir, "graceful.ok")

	proc, err := startManagedProcess(processSpec{
		name: exe,
		args: []string{"-test.run=TestHelperProcess"},
		env: append(os.Environ(),
			"GO_WANT_DEVRUNNER_HELPER=graceful",
			"HELPER_READY_FILE="+readyFile,
			"HELPER_GRACEFUL_FILE="+gracefulFile,
		),
	})
	if err != nil {
		t.Fatalf("startManagedProcess: %v", err)
	}

	pidStr := waitForFileContent(t, readyFile, 5*time.Second)
	pid, err := strconv.Atoi(strings.TrimSpace(pidStr))
	if err != nil || pid <= 0 {
		t.Fatalf("invalid child PID %q: %v", pidStr, err)
	}

	stopErr := proc.Stop(2 * time.Second)
	waitForProcessExit(t, pid, 2*time.Second)

	if canDeliverGracefulInterrupt() {
		if stopErr != nil {
			t.Fatalf("expected clean graceful exit when console/signal delivery is available, got %v", stopErr)
		}
		if _, err := os.Stat(gracefulFile); err != nil {
			t.Fatalf("expected graceful shutdown marker file %s to exist: %v", gracefulFile, err)
		}
		return
	}

	// Headless Windows runner without an attached console: CTRL_BREAK_EVENT cannot be
	// delivered, so Stop must fall back to Job termination (non-nil exit error, no graceful marker).
	if stopErr == nil {
		t.Fatalf("expected non-nil termination error from Job fallback when no console is attached")
	}
}

func waitForProcessExit(t *testing.T, pid int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if !isProcessAlive(pid) {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("process %d is still alive after %s", pid, timeout)
}

func waitForFileContent(t *testing.T, path string, timeout time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(path)
		if err == nil && len(strings.TrimSpace(string(data))) > 0 {
			return string(data)
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for non-empty file %s", path)
	return ""
}
