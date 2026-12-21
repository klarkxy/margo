package ptcworker

import (
	"errors"
	"os"
	"strconv"
	"syscall"
)

// A service launched with inherited descriptors can pass them through exec
// even with no ExtraFiles. Preserve Go's own close-on-exec descriptors.
func closeInherited() error {
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		fd, err := strconv.Atoi(entry.Name())
		if err != nil {
			return err
		}
		if fd < 3 {
			continue
		}
		flags, _, errno := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), syscall.F_GETFD, 0)
		if errors.Is(errno, syscall.EBADF) {
			continue
		} // ReadDir closed its directory.
		if errno != 0 {
			return errno
		}
		if flags&syscall.FD_CLOEXEC == 0 {
			if err := syscall.Close(fd); err != nil {
				return err
			}
		}
	}
	return nil
}
