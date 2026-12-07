//go:build !windows

package api

func isSharingViolation(error) bool {
	return false
}
