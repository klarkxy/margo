//go:build !windows

package proc

import "syscall"

// SetLowPriority nices the current process to 10 (or back to 0). Raising the
// priority back to 0 may fail without privileges; the error is returned so
// the caller can log it once.
func SetLowPriority(low bool) error {
	nice := 0
	if low {
		nice = 10
	}
	return syscall.Setpriority(syscall.PRIO_PROCESS, 0, nice)
}
