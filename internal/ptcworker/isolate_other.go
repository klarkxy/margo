//go:build !linux && !windows

package ptcworker

import "os/exec"

func startLimited(*exec.Cmd) (isolation, error) { return nil, ErrIsolation }
