//go:build !windows

package state

import (
	"os"
	"path/filepath"
)

// replaceFile atomically replaces dst with the fully written temp file and
// fsyncs the parent directory so the rename itself is durable.
func replaceFile(tmp, dst string) error {
	if err := os.Rename(tmp, dst); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(dst))
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	return dir.Sync()
}
