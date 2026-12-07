//go:build windows

package proc

import (
	"syscall"
	"testing"
)

var getPriorityClass = syscall.NewLazyDLL("kernel32.dll").NewProc("GetPriorityClass")

func currentPriorityClass(t *testing.T) uintptr {
	t.Helper()
	handle, err := syscall.GetCurrentProcess()
	if err != nil {
		t.Fatal(err)
	}
	r, _, callErr := getPriorityClass.Call(uintptr(handle))
	if r == 0 {
		t.Fatalf("GetPriorityClass: %v", callErr)
	}
	return r
}

func TestSetLowPriorityWindows(t *testing.T) {
	original := currentPriorityClass(t)
	t.Cleanup(func() {
		handle, err := syscall.GetCurrentProcess()
		if err != nil {
			return
		}
		_, _, _ = setPriorityClass.Call(uintptr(handle), original)
	})
	if err := SetLowPriority(true); err != nil {
		t.Fatalf("set low: %v", err)
	}
	if got := currentPriorityClass(t); got != belowNormalPriorityClass {
		t.Fatalf("priority class = %#x, want BELOW_NORMAL %#x", got, belowNormalPriorityClass)
	}
	if err := SetLowPriority(false); err != nil {
		t.Fatalf("restore normal: %v", err)
	}
	if got := currentPriorityClass(t); got != normalPriorityClass {
		t.Fatalf("priority class = %#x, want NORMAL %#x", got, normalPriorityClass)
	}
}
