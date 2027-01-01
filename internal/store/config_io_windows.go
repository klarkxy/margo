//go:build windows

package store

import (
	"errors"
	"os"
	"sync"
	"time"

	"golang.org/x/sys/windows"
)

// Go's Windows readers do not share delete access. Keep the file handle
// lifetime separate from the final rename. The writer's .lock still serializes
// saves across processes. Readers never need a writable lock.
var configReplaceMu sync.RWMutex

func readConfigBytes(path string) ([]byte, error) {
	return readWithSharingRetry(path, func(path string) ([]byte, error) {
		configReplaceMu.RLock()
		defer configReplaceMu.RUnlock()
		return os.ReadFile(path)
	})
}

// ReadSnapshotFile tolerates the short sharing conflict while a writer
// atomically replaces a checkpoint, without acquiring the config lock.
func ReadSnapshotFile(path string) ([]byte, error) {
	return readWithSharingRetry(path, os.ReadFile)
}

func readWithSharingRetry(path string, read func(string) ([]byte, error)) ([]byte, error) {
	for attempt := 0; ; attempt++ {
		data, err := read(path)
		if err == nil {
			return data, nil
		}
		if !retryConfigIO(err, attempt, false) {
			return nil, err
		}
	}
}

func replaceConfigFile(tmp, target string, checkRevision func() error) error {
	for attempt := 0; ; attempt++ {
		// Check after waiting for existing readers on every attempt. The
		// revision probe reads directly, without acquiring a shared lock.
		configReplaceMu.Lock()
		err := checkRevision()
		replacing := err == nil
		if replacing {
			err = os.Rename(tmp, target)
		}
		configReplaceMu.Unlock()
		if err == nil || !retryConfigIO(err, attempt, replacing) {
			return err
		}
	}
}

// Other processes can briefly block the open, a read, or replacement. Windows
// also reports ACCESS_DENIED for a rename over an open destination. Never
// retry access denial on reads. Six sleeps total 63 ms before timer rounding.
func retryConfigIO(err error, attempt int, replacing bool) bool {
	if attempt >= 6 {
		return false
	}
	if !errors.Is(err, windows.ERROR_SHARING_VIOLATION) && !errors.Is(err, windows.ERROR_LOCK_VIOLATION) &&
		(!replacing || !errors.Is(err, windows.ERROR_ACCESS_DENIED)) {
		return false
	}
	time.Sleep(time.Millisecond << attempt)
	return true
}
