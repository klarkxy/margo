//go:build !windows

package perf

import (
	"os"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func readSystemCPU() sysCPU {
	if runtime.GOOS != "linux" {
		return sysCPU{}
	}
	data, err := os.ReadFile("/proc/stat")
	if err != nil {
		return sysCPU{}
	}
	for _, line := range strings.SplitN(string(data), "\n", 2) {
		if !strings.HasPrefix(line, "cpu ") {
			continue
		}
		fields := strings.Fields(line)[1:]
		var total, busy float64
		for i, f := range fields {
			v, err := strconv.ParseFloat(f, 64)
			if err != nil {
				return sysCPU{}
			}
			total += v
			// idle(3) and iowait(4) do not count as busy.
			if i != 3 && i != 4 {
				busy += v
			}
		}
		return sysCPU{busy: busy, total: total, ok: true}
	}
	return sysCPU{}
}

func readProcessCPU() time.Duration {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return 0
	}
	return time.Duration(ru.Utime.Sec+ru.Stime.Sec)*time.Second +
		time.Duration(ru.Utime.Usec+ru.Stime.Usec)*time.Microsecond
}

func readMemoryBytes() uint64 {
	if runtime.GOOS == "linux" {
		if data, err := os.ReadFile("/proc/self/statm"); err == nil {
			fields := strings.Fields(string(data))
			if len(fields) >= 2 {
				if pages, err := strconv.ParseUint(fields[1], 10, 64); err == nil {
					return pages * uint64(os.Getpagesize())
				}
			}
		}
	}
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
