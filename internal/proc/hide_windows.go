//go:build windows

package proc

import (
	"os/exec"
	"syscall"
)

const createNoWindow = 0x08000000

var getConsoleWindow = syscall.NewLazyDLL("kernel32.dll").NewProc("GetConsoleWindow")

var hasConsole = func() bool {
	h, _, _ := getConsoleWindow.Call()
	return h != 0
}

// A Windows GUI-subsystem process has no console for children to inherit, so
// every console subprocess it spawns would otherwise get a fresh console
// window that flashes on screen. Console processes keep their console so
// children inherit it instead of opening a new window and can still prompt on
// the terminal.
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
