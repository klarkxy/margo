//go:build windows

package proc

import "syscall"

const (
	belowNormalPriorityClass = 0x4000
	normalPriorityClass      = 0x20
)

var setPriorityClass = syscall.NewLazyDLL("kernel32.dll").NewProc("SetPriorityClass")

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
