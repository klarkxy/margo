package ptcworker

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

func p09Peak(box isolation) (uint64, error) {
	b, err := os.ReadFile(filepath.Join(string(box.(workerCgroup)), "memory.peak"))
	if err != nil {
		return 0, err
	}
	return strconv.ParseUint(strings.TrimSpace(string(b)), 10, 64)
}
