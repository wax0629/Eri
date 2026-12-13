//go:build windows

package main

import (
	"fmt"
	"os/exec"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const windowsStillActiveExitCode = 259 // STILL_ACTIVE

type platformHandle struct {
	job windows.Handle
}

func preparePlatformProcess(cmd *exec.Cmd) (platformHandle, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return platformHandle{}, err
	}

	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
		BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{
			LimitFlags: windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE,
		},
	}
	if _, err := windows.SetInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
	); err != nil {
		_ = windows.CloseHandle(job)
		return platformHandle{}, err
	}

	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.CREATE_NEW_PROCESS_GROUP,
	}
	return platformHandle{job: job}, nil
}

func (h *platformHandle) afterStart(cmd *exec.Cmd) error {
	if h.job == 0 || cmd == nil || cmd.Process == nil {
		return nil
	}
	pid := cmd.Process.Pid
	procHandle, err := windows.OpenProcess(
		windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE,
		false,
		uint32(pid),
	)
	if err != nil {
		h.cleanup()
		if !isWindowsProcessRunning(pid) {
			return nil
		}
		_ = cmd.Process.Kill()
		return fmt.Errorf("open child process %d for job assignment: %w", pid, err)
	}
	defer func() { _ = windows.CloseHandle(procHandle) }()

	if err := windows.AssignProcessToJobObject(h.job, procHandle); err != nil {
		h.cleanup()
		if !isWindowsProcessRunning(pid) {
			return nil
		}
		_ = cmd.Process.Kill()
		return fmt.Errorf("assign child process %d to job object: %w", pid, err)
	}
	return nil
}

func (h *platformHandle) stop(cmd *exec.Cmd, pid int, done <-chan struct{}, grace time.Duration) {
	select {
	case <-done:
		// Closing the Job Object with KILL_ON_JOB_CLOSE cleans up any descendants
		// that may still be running after the root process exited.
		h.cleanup()
		return
	default:
	}

	if grace > 0 && h.interrupt(pid) == nil {
		timer := time.NewTimer(grace)
		select {
		case <-done:
			timer.Stop()
			h.cleanup()
			return
		case <-timer.C:
		}
	}

	h.forceKill(cmd)
	<-done
	h.cleanup()
}

func (h *platformHandle) interrupt(pid int) error {
	if pid <= 0 {
		return windows.ERROR_INVALID_PARAMETER
	}
	return windows.GenerateConsoleCtrlEvent(windows.CTRL_BREAK_EVENT, uint32(pid))
}

func (h *platformHandle) forceKill(cmd *exec.Cmd) {
	if h.job != 0 {
		err := windows.TerminateJobObject(h.job, 1)
		h.cleanup()
		if err == nil {
			return
		}
	}
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}

func (h *platformHandle) cleanup() {
	if h.job != 0 {
		_ = windows.CloseHandle(h.job)
		h.job = 0
	}
}

func isWindowsProcessRunning(pid int) bool {
	if pid <= 0 {
		return false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return false
	}
	defer func() { _ = windows.CloseHandle(h) }()

	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err != nil {
		return false
	}
	return code == windowsStillActiveExitCode
}
