//go:build !linux

package ptcworker

// Windows os/exec limits inheritance to the configured standard handles.
// Other Unix targets (including macOS and BSD) rely on the parent setting
// close-on-exec on unrelated descriptors. Only Linux sweeps inherited FDs.
func closeInherited() error { return nil }
