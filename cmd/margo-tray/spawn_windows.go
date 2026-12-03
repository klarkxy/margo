//go:build windows

package main

import (
	"os/exec"

	"github.com/klarkxy/margo/internal/proc"
)

const createNewProcessGroup = 0x00000200

func configureServiceProcess(cmd *exec.Cmd) {
	proc.HideWindow(cmd)
	cmd.SysProcAttr.CreationFlags |= createNewProcessGroup
}
