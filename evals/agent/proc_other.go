//go:build eval_agent && windows

package main

import (
	"os/exec"
	"time"
)

func configureProcessGroup(cmd *exec.Cmd) {
	cmd.WaitDelay = 500 * time.Millisecond
}
