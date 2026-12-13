package main

import (
	"context"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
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

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if !isProcessAlive(grandchildPID) {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("grandchild process %d is still alive after managed process Stop", grandchildPID)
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

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && isProcessAlive(pid) {
		time.Sleep(20 * time.Millisecond)
	}
	if isProcessAlive(pid) {
		t.Fatalf("child process %d is still alive after Stop", pid)
	}

	// On Unix, SIGTERM to -pgid always delivers gracefully.
	// On Windows, CTRL_BREAK_EVENT delivers gracefully whenever a console is attached;
	// in headless runners without an attached console, Stop falls back to Job termination.
	if runtime.GOOS != "windows" {
		if stopErr != nil {
			t.Fatalf("expected clean exit on Unix graceful Stop, got %v", stopErr)
		}
		if _, err := os.Stat(gracefulFile); err != nil {
			t.Fatalf("expected graceful shutdown marker file on Unix: %v", err)
		}
	} else if _, err := os.Stat(gracefulFile); err == nil && stopErr != nil {
		t.Fatalf("graceful marker written but Stop returned error: %v", stopErr)
	}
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
