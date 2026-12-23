//go:build !windows

package api

import (
	"os/exec"
	"syscall"
)

func configureServiceProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

func startDetachedService(newCmd func() *exec.Cmd) (*exec.Cmd, error) {
	cmd := newCmd()
	configureServiceProcess(cmd)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return cmd, nil
}
