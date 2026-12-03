//go:build windows

package proc

import (
	"os/exec"
	"syscall"
)

const createNoWindow = 0x08000000

// HideWindow arranges for cmd to start without a visible console window.
// The GUI-subsystem margo-tray serve process has no console of its own for
// children to inherit, so every console subprocess it spawns would otherwise
// get a fresh console window that flashes on screen.
func HideWindow(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.HideWindow = true
	cmd.SysProcAttr.CreationFlags |= createNoWindow
}
