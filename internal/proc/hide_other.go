//go:build !windows

package proc

import "os/exec"

// HideWindow arranges for cmd to start without a visible console window when
// the current process has no console of its own. It is a no-op outside
// Windows.
func HideWindow(cmd *exec.Cmd) {}
