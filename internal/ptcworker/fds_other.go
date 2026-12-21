//go:build !linux

package ptcworker

// Windows os/exec restricts inheritance to the standard pipe handles and NUL.
func closeInherited() error { return nil }
