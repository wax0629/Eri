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

const (
	procWinPollInterval   = 10 * time.Millisecond
	procWinPostKillWindow = 250 * time.Millisecond
)

type procWinJobBasicAccountingInfo struct {
	TotalUserTime             int64
	TotalKernelTime           int64
	ThisPeriodTotalUserTime   int64
	ThisPeriodTotalKernelTime int64
	TotalPageFaultCount       uint32
	TotalProcesses            uint32
	ActiveProcesses           uint32
	TotalTerminatedProcesses  uint32
}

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

func procWinBaseName(p string) string {
	idx := strings.LastIndexAny(p, `\/`)
	if idx >= 0 {
		return p[idx+1:]
	}
	return p
}

func procWinIsCmdShell(shellBin string, shellArgs []string) bool {
	base := strings.ToLower(procWinBaseName(strings.TrimSpace(shellBin)))
	if base != "cmd" && base != "cmd.exe" {
		return false
	}
	return len(shellArgs) == 1 && strings.EqualFold(strings.TrimSpace(shellArgs[0]), "/c")
}

func procPrepareCmd(shellBin string, shellArgs []string, command, cwd string, env []string) *exec.Cmd {
	var cmd *exec.Cmd
	sysAttr := &syscall.SysProcAttr{
		CreationFlags: windows.CREATE_NEW_PROCESS_GROUP,
	}

	if procWinIsCmdShell(shellBin, shellArgs) {
		// #nosec G204 -- ProcessManager intentionally executes caller-provided shell commands via cmd.exe.
		cmd = exec.Command(shellBin)
		exeArg := cmd.Path
		if exeArg == "" {
			exeArg = shellBin
		}
		// Pass the command verbatim via /d /s /c "..." so syscall.EscapeArg never corrupts embedded quotes.
		sysAttr.CmdLine = syscall.EscapeArg(exeArg) + ` /d /s /c "` + command + `"`
	} else {
		args := make([]string, 0, len(shellArgs)+1)
		args = append(args, slices.Clone(shellArgs)...)
		args = append(args, command)

		// #nosec G204 -- ProcessManager intentionally executes caller-provided shell commands via the configured shell.
		cmd = exec.Command(shellBin, args...)
	}

	cmd.Dir = cwd
	if len(env) > 0 {
		cmd.Env = env
	}
	cmd.SysProcAttr = sysAttr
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

func procGroupAlive(h *procPlatformHandle) bool {
	if h == nil {
		return false
	}
	h.mu.Lock()
	job := h.job
	h.mu.Unlock()
	return procWinJobAlive(job)
}

func procWinJobAlive(job windows.Handle) bool {
	if job == 0 {
		return false
	}
	var info procWinJobBasicAccountingInfo
	// #nosec G103 -- required by golang.org/x/sys/windows.QueryInformationJobObject API.
	if err := windows.QueryInformationJobObject(
		job,
		windows.JobObjectBasicAccountingInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
		nil,
	); err != nil {
		return false
	}
	return info.ActiveProcesses > 0
}

func procWinIsWaitDone(waitDone <-chan struct{}) bool {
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

func procWinWaitGroupGone(ctx context.Context, job windows.Handle, waitDone <-chan struct{}) bool {
	if procWinIsWaitDone(waitDone) && !procWinJobAlive(job) {
		return true
	}

	ticker := time.NewTicker(procWinPollInterval)
	defer ticker.Stop()

	for {
		if !procWinIsWaitDone(waitDone) {
			select {
			case <-waitDone:
				if !procWinJobAlive(job) {
					return true
				}
			case <-ctx.Done():
				return procWinIsWaitDone(waitDone) && !procWinJobAlive(job)
			}
			continue
		}

		if !procWinJobAlive(job) {
			return true
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return !procWinJobAlive(job)
		}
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
		graceCtx, cancel := context.WithTimeout(c, grace)
		gracefulSent := false
		if pid <= math.MaxUint32 {
			if err := windows.GenerateConsoleCtrlEvent(windows.CTRL_BREAK_EVENT, uint32(pid)); err == nil {
				gracefulSent = true
			}
		}
		if !gracefulSent && !procWinIsWaitDone(waitDone) {
			if err := procWinRunTaskkill(graceCtx, pid, false); err == nil {
				gracefulSent = true
			}
		}
		if gracefulSent && procWinWaitGroupGone(graceCtx, job, waitDone) {
			cancel()
			return nil
		}
		cancel()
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
	if pid > 0 && !procWinIsWaitDone(waitDone) && (job == 0 || killErr != nil) {
		killCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		if err := procWinRunTaskkill(killCtx, pid, true); err != nil && killErr == nil {
			killErr = err
		}
		cancel()
	}

	postCtx, cancel := context.WithTimeout(context.Background(), procWinPostKillWindow)
	defer cancel()
	_ = procWinWaitGroupGone(postCtx, job, waitDone)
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
