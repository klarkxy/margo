//go:build windows

package perf

import (
	"runtime"
	"syscall"
	"time"
	"unsafe"
)

var kernel32 = syscall.NewLazyDLL("kernel32.dll")

var (
	procGetSystemTimes       = kernel32.NewProc("GetSystemTimes")
	procGetProcessTimes      = kernel32.NewProc("GetProcessTimes")
	procGetProcessMemoryInfo = kernel32.NewProc("K32GetProcessMemoryInfo")
)

func filetimeToUint64(ft syscall.Filetime) uint64 {
	return uint64(ft.HighDateTime)<<32 | uint64(ft.LowDateTime)
}

func readSystemCPU() sysCPU {
	var idle, kernel, user syscall.Filetime
	r, _, _ := procGetSystemTimes.Call(
		uintptr(unsafe.Pointer(&idle)),
		uintptr(unsafe.Pointer(&kernel)),
		uintptr(unsafe.Pointer(&user)))
	if r == 0 {
		return sysCPU{}
	}
	// FILETIME units are 100ns; only the ratio matters. The kernel time
	// includes the idle time on Windows.
	k, u, i := filetimeToUint64(kernel), filetimeToUint64(user), filetimeToUint64(idle)
	total := float64(k + u)
	busy := total - float64(i)
	if busy < 0 {
		busy = 0
	}
	return sysCPU{busy: busy, total: total, ok: true}
}

func readProcessCPU() time.Duration {
	var creation, exit, kernel, user syscall.Filetime
	handle, err := syscall.GetCurrentProcess()
	if err != nil {
		return 0
	}
	r, _, _ := procGetProcessTimes.Call(
		uintptr(handle),
		uintptr(unsafe.Pointer(&creation)),
		uintptr(unsafe.Pointer(&exit)),
		uintptr(unsafe.Pointer(&kernel)),
		uintptr(unsafe.Pointer(&user)))
	if r == 0 {
		return 0
	}
	ticks := filetimeToUint64(kernel) + filetimeToUint64(user)
	return time.Duration(ticks) * 100 * time.Nanosecond
}

type processMemoryCounters struct {
	cb                         uint32
	pageFaultCount             uint32
	peakWorkingSetSize         uintptr
	workingSetSize             uintptr
	quotaPeakPagedPoolUsage    uintptr
	quotaPagedPoolUsage        uintptr
	quotaPeakNonPagedPoolUsage uintptr
	quotaNonPagedPoolUsage     uintptr
	pagefileUsage              uintptr
	peakPagefileUsage          uintptr
}

func readMemoryBytes() uint64 {
	handle, err := syscall.GetCurrentProcess()
	if err != nil {
		return runtimeMemBytes()
	}
	var counters processMemoryCounters
	counters.cb = uint32(unsafe.Sizeof(counters))
	r, _, _ := procGetProcessMemoryInfo.Call(
		uintptr(handle),
		uintptr(unsafe.Pointer(&counters)),
		uintptr(counters.cb))
	if r == 0 {
		return runtimeMemBytes()
	}
	return uint64(counters.workingSetSize)
}

func runtimeMemBytes() uint64 {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return ms.Sys
}

func platformReaders() osReaders {
	return osReaders{
		systemCPU:   readSystemCPU,
		processCPU:  readProcessCPU,
		memoryBytes: readMemoryBytes,
	}
}
