//go:build !windows

package proc

import "os/exec"

// HideWindow arranges for cmd to start without a visible console window.
// The GUI-subsystem margo-tray serve process has no console of its own for
// children to inherit, so every console subprocess it spawns would otherwise
// get a fresh console window that flashes on screen. It is a no-op outside
// Windows.
func HideWindow(cmd *exec.Cmd) {}
