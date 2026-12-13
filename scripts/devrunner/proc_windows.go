//go:build windows

package main

import (
	"os/exec"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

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

func (h *platformHandle) afterStart(cmd *exec.Cmd) {
	if h.job == 0 || cmd == nil || cmd.Process == nil {
		return
	}
	procHandle, err := windows.OpenProcess(
		windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE,
		false,
		uint32(cmd.Process.Pid),
	)
	if err != nil {
		h.cleanup()
		return
	}
	defer func() { _ = windows.CloseHandle(procHandle) }()

	if err := windows.AssignProcessToJobObject(h.job, procHandle); err != nil {
		h.cleanup()
	}
}

func (h *platformHandle) interrupt(pid int) error {
	if pid <= 0 {
		return windows.ERROR_INVALID_PARAMETER
	}
	return windows.GenerateConsoleCtrlEvent(windows.CTRL_BREAK_EVENT, uint32(pid))
}

func (h *platformHandle) forceKill(cmd *exec.Cmd, _ int) {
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
