//go:build unix

package workspace

import (
	"context"
	"errors"
	"os/exec"
	"slices"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	procUnixPollInterval   = 10 * time.Millisecond
	procUnixPostKillWindow = 250 * time.Millisecond
)

type procPlatformHandle struct {
	mu   sync.Mutex
	pgid int
}

func procDefaultShell() (string, []string) {
	return "/bin/sh", []string{"-c"}
}

func procPrepareCmd(shellBin string, shellArgs []string, command, cwd string, env []string) *exec.Cmd {
	args := make([]string, 0, len(shellArgs)+1)
	args = append(args, slices.Clone(shellArgs)...)
	args = append(args, command)

	// #nosec G204 -- ProcessManager intentionally executes caller-provided shell commands via the configured shell.
	cmd := exec.Command(shellBin, args...)
	cmd.Dir = cwd
	if len(env) > 0 {
		cmd.Env = env
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return cmd
}

func procAttachPlatform(cmd *exec.Cmd) *procPlatformHandle {
	if cmd == nil || cmd.Process == nil || cmd.Process.Pid <= 0 {
		return &procPlatformHandle{}
	}
	return &procPlatformHandle{pgid: cmd.Process.Pid}
}

func procReleasePlatform(h *procPlatformHandle) {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.pgid = 0
	h.mu.Unlock()
}

func procGroupAlive(h *procPlatformHandle) bool {
	if h == nil {
		return false
	}
	h.mu.Lock()
	pgid := h.pgid
	h.mu.Unlock()
	return procUnixGroupAlive(pgid)
}

func procKillGroup(ctx context.Context, h *procPlatformHandle, grace time.Duration, waitDone <-chan struct{}) error {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	pgid := h.pgid
	h.mu.Unlock()
	if pgid <= 0 {
		return nil
	}

	c := ctxOrBG(ctx)

	// If no grace period or caller context is already done, escalate directly to SIGKILL.
	if grace <= 0 || c.Err() != nil {
		return procUnixForceKillGroup(pgid, waitDone)
	}

	// Send graceful SIGTERM to the entire process group (-pgid).
	if err := unix.Kill(-pgid, unix.SIGTERM); err != nil && !errors.Is(err, unix.ESRCH) {
		return procUnixForceKillGroup(pgid, waitDone)
	}

	if procUnixWaitGroupGone(c, pgid, grace, waitDone) {
		return nil
	}
	return procUnixForceKillGroup(pgid, waitDone)
}

func procUnixForceKillGroup(pgid int, waitDone <-chan struct{}) error {
	var killErr error
	if err := unix.Kill(-pgid, unix.SIGKILL); err != nil && !errors.Is(err, unix.ESRCH) {
		killErr = err
	}
	if !procUnixIsWaitDone(waitDone) {
		// Defensive fallback to the leader PID only before cmd.Wait has reaped it.
		_ = unix.Kill(pgid, unix.SIGKILL)
	}

	_ = procUnixWaitGroupGone(context.Background(), pgid, procUnixPostKillWindow, waitDone)
	return killErr
}

func procUnixWaitGroupGone(ctx context.Context, pgid int, maxWait time.Duration, waitDone <-chan struct{}) bool {
	if procUnixIsWaitDone(waitDone) && !procUnixGroupAlive(pgid) {
		return true
	}

	deadline := time.NewTimer(maxWait)
	defer deadline.Stop()
	ticker := time.NewTicker(procUnixPollInterval)
	defer ticker.Stop()

	for {
		if !procUnixIsWaitDone(waitDone) {
			select {
			case <-waitDone:
				if !procUnixGroupAlive(pgid) {
					return true
				}
			case <-ctx.Done():
				return procUnixIsWaitDone(waitDone) && !procUnixGroupAlive(pgid)
			case <-deadline.C:
				return procUnixIsWaitDone(waitDone) && !procUnixGroupAlive(pgid)
			}
			continue
		}

		if !procUnixGroupAlive(pgid) {
			return true
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return !procUnixGroupAlive(pgid)
		case <-deadline.C:
			return !procUnixGroupAlive(pgid)
		}
	}
}

func procUnixIsWaitDone(waitDone <-chan struct{}) bool {
	if waitDone == nil {
		return true
	}
	select {
	case <-waitDone:
		return true
	default:
		return false
	}
}

func procUnixGroupAlive(pgid int) bool {
	if pgid <= 0 {
		return false
	}
	err := unix.Kill(-pgid, 0)
	return err == nil || errors.Is(err, unix.EPERM)
}
