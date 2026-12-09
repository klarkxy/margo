//go:build !windows

package state

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

// replaceFile atomically replaces dst with the fully written temp file and
// fsyncs the parent directory so the rename itself is durable.
func replaceFile(tmp, dst string) error {
	if err := os.Rename(tmp, dst); err != nil {
		return err
	}
	return syncDir(filepath.Dir(dst))
}

// RenameFile renames src to dst and fsyncs the destination directory.
func RenameFile(src, dst string) error {
	return replaceFile(src, dst)
}

func syncDir(dirPath string) error {
	dir, err := os.Open(dirPath)
	if err != nil {
		return err
	}
	syncErr := dir.Sync()
	closeErr := dir.Close()
	if syncErr != nil {
		if errors.Is(syncErr, syscall.EINVAL) || errors.Is(syncErr, syscall.ENOTSUP) {
			return closeErr
		}
		return syncErr
	}
	return closeErr
}
