//go:build windows

package proc

import "syscall"

const (
	belowNormalPriorityClass = 0x4000
	normalPriorityClass      = 0x20
)

var setPriorityClass = syscall.NewLazyDLL("kernel32.dll").NewProc("SetPriorityClass")

// SetLowPriority lowers (or restores) the priority class of the current
// process. Child processes such as git inherit BELOW_NORMAL automatically,
// so one call at service startup covers every subprocess margo spawns.
func SetLowPriority(low bool) error {
	class := uintptr(normalPriorityClass)
	if low {
		class = belowNormalPriorityClass
	}
	handle, err := syscall.GetCurrentProcess()
	if err != nil {
		return err
	}
	r, _, callErr := setPriorityClass.Call(uintptr(handle), class)
	if r == 0 {
		return callErr
	}
	return nil
}
