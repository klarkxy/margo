//go:build !windows

package main

import (
	"os/exec"
	"syscall"
)

func configureServiceProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}
