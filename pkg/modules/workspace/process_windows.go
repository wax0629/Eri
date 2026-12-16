//go:build windows

package workspace

import (
	"context"
	"math"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const procWinPostKillWindow = 250 * time.Millisecond

type procPlatformHandle struct {
	mu  sync.Mutex
	pid int
	job windows.Handle
}

func procDefaultShell() (string, []string) {
	if comspec := strings.TrimSpace(os.Getenv("COMSPEC")); comspec != "" {
		return comspec, []string{"/C"}
	}
	return "cmd.exe", []string{"/C"}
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
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.CREATE_NEW_PROCESS_GROUP,
	}
	return cmd
}

func procAttachPlatform(cmd *exec.Cmd) *procPlatformHandle {
	if cmd == nil || cmd.Process == nil || cmd.Process.Pid <= 0 {
		return &procPlatformHandle{}
	}
	h := &procPlatformHandle{pid: cmd.Process.Pid}
	if job, ok := procWinAttachJobObject(cmd.Process.Pid); ok {
		h.job = job
	}
	return h
}

func procWinAttachJobObject(pid int) (windows.Handle, bool) {
	if pid <= 0 || pid > math.MaxUint32 {
		return 0, false
	}
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, false
	}

	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	// #nosec G103 -- required by golang.org/x/sys/windows.SetInformationJobObject API.
	if _, err := windows.SetInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
	); err != nil {
		_ = windows.CloseHandle(job)
		return 0, false
	}

	procHandle, err := windows.OpenProcess(
		windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE,
		false,
		uint32(pid),
	)
	if err != nil {
		_ = windows.CloseHandle(job)
		return 0, false
	}
	defer func() { _ = windows.CloseHandle(procHandle) }()

	if err := windows.AssignProcessToJobObject(job, procHandle); err != nil {
		_ = windows.CloseHandle(job)
		return 0, false
	}
	return job, true
}

func procReleasePlatform(h *procPlatformHandle) {
	if h == nil {
		return
	}
	h.mu.Lock()
	job := h.job
	h.job = 0
	h.pid = 0
	h.mu.Unlock()
	if job != 0 {
		_ = windows.CloseHandle(job)
	}
}

func procKillGroup(ctx context.Context, h *procPlatformHandle, grace time.Duration, waitDone <-chan struct{}) error {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	pid := h.pid
	job := h.job
	h.mu.Unlock()
	if pid <= 0 && job == 0 {
		return nil
	}

	c := ctxOrBG(ctx)

	if grace > 0 && c.Err() == nil && pid > 0 {
		// Request graceful process tree shutdown first.
		graceCtx, cancel := context.WithTimeout(c, grace)
		_ = procWinRunTaskkill(graceCtx, pid, false)
		select {
		case <-waitDone:
			cancel()
			if job != 0 {
				// Ensure no detached child/grandchild survives in the job object.
				_ = windows.TerminateJobObject(job, 1)
			}
			return nil
		case <-graceCtx.Done():
			cancel()
		}
	}

	return procWinForceKillTree(pid, job, waitDone)
}

func procWinForceKillTree(pid int, job windows.Handle, waitDone <-chan struct{}) error {
	var killErr error
	if job != 0 {
		if err := windows.TerminateJobObject(job, 1); err != nil {
			killErr = err
		}
	}
	if pid > 0 && (job == 0 || killErr != nil) {
		killCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		if err := procWinRunTaskkill(killCtx, pid, true); err != nil && killErr == nil {
			killErr = err
		}
		cancel()
	}

	if waitDone != nil {
		timer := time.NewTimer(procWinPostKillWindow)
		defer timer.Stop()
		select {
		case <-waitDone:
		case <-timer.C:
		}
	}
	return killErr
}

func procWinRunTaskkill(ctx context.Context, pid int, force bool) error {
	args := []string{"/T", "/PID", strconv.Itoa(pid)}
	if force {
		args = append([]string{"/F"}, args...)
	}
	// #nosec G204 -- taskkill invocation uses fixed flags and an integer PID.
	cmd := exec.CommandContext(ctx, "taskkill", args...)
	return cmd.Run()
}
