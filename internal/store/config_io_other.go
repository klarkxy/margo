//go:build !windows

package store

import "os"

// ReadSnapshotFile reads a snapshot that may be atomically replaced.
func ReadSnapshotFile(path string) ([]byte, error) {
	return os.ReadFile(path)
}

func readConfigBytes(path string) ([]byte, error) {
	return os.ReadFile(path)
}

func replaceConfigFile(tmp, target string, checkRevision func() error) error {
	if err := checkRevision(); err != nil {
		return err
	}
	return os.Rename(tmp, target)
}
