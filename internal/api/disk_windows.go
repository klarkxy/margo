package api

import "golang.org/x/sys/windows"

func diskSpace(dir string) (uint64, uint64) {
	ptr, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return 0, 0
	}
	var free, total uint64
	if windows.GetDiskFreeSpaceEx(ptr, &free, &total, nil) != nil {
		return 0, 0
	}
	return free, total
}
