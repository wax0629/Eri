//go:build windows

package main

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	modKernel32Test           = windows.NewLazySystemDLL("kernel32.dll")
	procGetConsoleProcessList = modKernel32Test.NewProc("GetConsoleProcessList")
)

func isProcessAlive(pid int) bool {
	return isWindowsProcessRunning(pid)
}

func canDeliverGracefulInterrupt() bool {
	var pids [1]uint32
	n, _, _ := procGetConsoleProcessList.Call(uintptr(unsafe.Pointer(&pids[0])), uintptr(len(pids)))
	return n > 0
}
