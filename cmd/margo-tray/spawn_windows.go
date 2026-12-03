//go:build windows

package main

import (
	"os/exec"
	"syscall"

	"github.com/klarkxy/margo/internal/proc"
)

const createNewProcessGroup = 0x00000200

func configureServiceProcess(cmd *exec.Cmd) {
	proc.HideWindow(cmd)
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= createNewProcessGroup
}
