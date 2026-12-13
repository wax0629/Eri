//go:build !windows

package main

import (
	"errors"
	"os/exec"
	"syscall"
)

type platformHandle struct{}

func preparePlatformProcess(cmd *exec.Cmd) (platformHandle, error) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid: true,
	}
	return platformHandle{}, nil
}

func (h *platformHandle) afterStart(_ *exec.Cmd) {}

func (h *platformHandle) interrupt(pid int) error {
	if pid <= 0 {
		return errors.New("invalid process id")
	}
	// Send SIGTERM to the entire process group (-pgid). Both cmd/eri and Node/Vite
	// handle SIGTERM gracefully to release locks, ports, and child workers.
	err := syscall.Kill(-pid, syscall.SIGTERM)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}

func (h *platformHandle) forceKill(cmd *exec.Cmd, pid int) {
	if pid > 0 {
		if err := syscall.Kill(-pid, syscall.SIGKILL); err == nil || errors.Is(err, syscall.ESRCH) {
			return
		}
	}
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}

func (h *platformHandle) cleanup() {}
