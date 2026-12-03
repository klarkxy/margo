//go:build windows

package proc

import (
	"os/exec"
	"syscall"
)

const createNoWindow = 0x08000000

var getConsoleWindow = syscall.NewLazyDLL("kernel32.dll").NewProc("GetConsoleWindow")

// hasConsole reports whether the current process owns a console window. It is
// a variable so tests can stub it.
var hasConsole = func() bool {
	h, _, _ := getConsoleWindow.Call()
	return h != 0
}

// HideWindow arranges for cmd to start without a visible console window, but
// only when the current process has no console of its own. The GUI-subsystem
// margo-tray serve process has no console for children to inherit, so every
// console subprocess it spawns would otherwise get a fresh console window
// that flashes on screen. Console processes such as the margo CLI keep their
// console: children inherit it instead of opening a new window, and programs
// like git can still prompt for credentials on the terminal.
func HideWindow(cmd *exec.Cmd) {
	if hasConsole() {
		return
	}
	forceHideWindow(cmd)
}

func forceHideWindow(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.HideWindow = true
	cmd.SysProcAttr.CreationFlags |= createNoWindow
}
