//go:build !windows

package main

import (
	"errors"
	"os/exec"
	"syscall"
	"time"
)

const unixGroupPollInterval = 20 * time.Millisecond

type platformHandle struct{}

func preparePlatformProcess(cmd *exec.Cmd) (platformHandle, error) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid: true,
	}
	return platformHandle{}, nil
}

func (h *platformHandle) afterStart(_ *exec.Cmd) error { return nil }

func (h *platformHandle) stop(cmd *exec.Cmd, pid int, done <-chan struct{}, grace time.Duration) {
	if pid <= 0 {
		<-done
		return
	}

	// Send SIGTERM to the entire process group (-pgid), even if the root process
	// has already exited, so lingering descendants (e.g. Vite after npm exits) are
	// gracefully notified and cleaned up. POSIX keeps the PGID reserved as long as
	// any member process remains alive.
	if grace > 0 && isProcessGroupAlive(pid) {
		_ = syscall.Kill(-pid, syscall.SIGTERM)
		deadline := time.Now().Add(grace)
		ticker := time.NewTicker(unixGroupPollInterval)
		for isProcessGroupAlive(pid) && time.Now().Before(deadline) {
			<-ticker.C
		}
		ticker.Stop()
	}

	if isProcessGroupAlive(pid) {
		if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			if cmd != nil && cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
		}
	}
	<-done
}

func isProcessGroupAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(-pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func (h *platformHandle) cleanup() {}
