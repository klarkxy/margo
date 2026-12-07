package api

import (
	"errors"
	"syscall"
)

// isSharingViolation reports whether err is a Windows sharing violation,
// which a concurrent reader hits while serve.json is atomically replaced.
func isSharingViolation(err error) bool {
	return errors.Is(err, syscall.Errno(32)) || errors.Is(err, syscall.Errno(33))
}
