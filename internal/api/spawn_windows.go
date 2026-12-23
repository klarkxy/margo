//go:build windows

package api

import (
	"errors"
	"os/exec"
	"syscall"
)

const (
	createBreakawayFromJob = 0x01000000
	createNoWindow         = 0x08000000
	createNewProcessGroup  = 0x00000200
)

func configureServiceProcess(cmd *exec.Cmd) {
	configureServiceProcessFlags(cmd, createNoWindow|createNewProcessGroup|createBreakawayFromJob)
}

func configureServiceProcessFlags(cmd *exec.Cmd, flags uint32) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.HideWindow = true
	cmd.SysProcAttr.CreationFlags |= flags
}

func startDetachedService(newCmd func() *exec.Cmd) (*exec.Cmd, bool, error) {
	return startDetachedServiceWith(newCmd, func(cmd *exec.Cmd) error { return cmd.Start() })
}

func startDetachedServiceWith(newCmd func() *exec.Cmd, start func(*exec.Cmd) error) (*exec.Cmd, bool, error) {
	cmd := newCmd()
	configureServiceProcess(cmd)
	err := start(cmd)
	if err == nil {
		return cmd, false, nil
	}
	if !errors.Is(err, syscall.ERROR_ACCESS_DENIED) {
		return nil, false, err
	}
	// A caller inside a Windows job object that does not grant
	// JOB_OBJECT_LIMIT_BREAKAWAY_OK gets ERROR_ACCESS_DENIED when requesting
	// CREATE_BREAKAWAY_FROM_JOB. Retry without breakaway rather than failing.
	fallback := newCmd()
	configureServiceProcessFlags(fallback, createNoWindow|createNewProcessGroup)
	if fallbackErr := start(fallback); fallbackErr != nil {
		return nil, true, fallbackErr
	}
	return fallback, true, nil
}
