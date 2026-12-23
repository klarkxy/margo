//go:build !windows

package api

import (
	"os/exec"
	"syscall"
)

func configureServiceProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

func startDetachedService(newCmd func() *exec.Cmd) (*exec.Cmd, bool, error) {
	cmd := newCmd()
	configureServiceProcess(cmd)
	if err := cmd.Start(); err != nil {
		return nil, false, err
	}
	return cmd, false, nil
}
