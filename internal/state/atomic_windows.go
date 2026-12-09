package state

import (
	"errors"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/windows"
)

// windowsExtendedPath prefixes paths at or above the legacy MAX_PATH directory
// threshold with \\?\ (or \\?\UNC\ for network shares) so MoveFileEx works on
// deep directory trees.
func windowsExtendedPath(p string) string {
	if strings.HasPrefix(p, `\\?\`) || strings.HasPrefix(p, `\\.\`) {
		return p
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	abs = filepath.Clean(abs)
	if len(abs) < 248 {
		return p
	}
	if strings.HasPrefix(abs, `\\`) {
		return `\\?\UNC\` + strings.TrimPrefix(abs, `\\`)
	}
	return `\\?\` + abs
}

// MoveFileEx with MOVEFILE_WRITE_THROUGH flushes to disk; Windows antivirus
// scanners and indexers can cause transient sharing or lock violations.
func replaceFile(tmp, dst string) error {
	from, err := windows.UTF16PtrFromString(windowsExtendedPath(tmp))
	if err != nil {
		return err
	}
	to, err := windows.UTF16PtrFromString(windowsExtendedPath(dst))
	if err != nil {
		return err
	}
	backoff := 10 * time.Millisecond
	for attempt := 0; ; attempt++ {
		err = windows.MoveFileEx(from, to, windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH)
		if err == nil {
			return nil
		}
		if attempt >= 10 || !retriableReplaceError(err) {
			return err
		}
		time.Sleep(backoff)
		backoff *= 2
		if backoff > 200*time.Millisecond {
			backoff = 200 * time.Millisecond
		}
	}
}

func RenameFile(src, dst string) error {
	return replaceFile(src, dst)
}

func syncDir(string) error {
	return nil
}

func retriableReplaceError(err error) bool {
	return errors.Is(err, windows.ERROR_SHARING_VIOLATION) ||
		errors.Is(err, windows.ERROR_ACCESS_DENIED) ||
		errors.Is(err, windows.ERROR_LOCK_VIOLATION)
}
