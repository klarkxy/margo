//go:build !windows

package proc

import "syscall"

func SetLowPriority(low bool) error {
	nice := 0
	if low {
		nice = 10
	}
	return syscall.Setpriority(syscall.PRIO_PROCESS, 0, nice)
}
