package ptcworker

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

func p09Peak(box isolation) (uint64, error) {
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	err := windows.QueryInformationJobObject(box.(workerJob).job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)), nil)
	return uint64(info.PeakProcessMemoryUsed), err
}
