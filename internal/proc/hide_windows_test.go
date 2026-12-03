//go:build windows

package proc

import (
	"os/exec"
	"syscall"
	"testing"
)

func stubConsole(t *testing.T, owned bool) {
	t.Helper()
	original := hasConsole
	hasConsole = func() bool { return owned }
	t.Cleanup(func() { hasConsole = original })
}

func TestHideWindowWithoutConsole(t *testing.T) {
	stubConsole(t, false)
	cmd := exec.Command("git", "status")
	HideWindow(cmd)
	if cmd.SysProcAttr == nil {
		t.Fatal("SysProcAttr is nil")
	}
	if !cmd.SysProcAttr.HideWindow {
		t.Fatal("HideWindow is false")
	}
	if cmd.SysProcAttr.CreationFlags&createNoWindow == 0 {
		t.Fatalf("CREATE_NO_WINDOW missing from CreationFlags: %#x", cmd.SysProcAttr.CreationFlags)
	}
}

func TestHideWindowWithConsoleLeavesFlagsUntouched(t *testing.T) {
	stubConsole(t, true)
	cmd := exec.Command("git", "status")
	HideWindow(cmd)
	if cmd.SysProcAttr != nil {
		t.Fatalf("SysProcAttr was modified despite the console: %#v", cmd.SysProcAttr)
	}
}

func TestHideWindowPreservesExistingCreationFlags(t *testing.T) {
	stubConsole(t, false)
	const createNewProcessGroup = 0x00000200
	cmd := exec.Command("git", "status")
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createNewProcessGroup}
	HideWindow(cmd)
	if cmd.SysProcAttr.CreationFlags&createNewProcessGroup == 0 {
		t.Fatalf("existing CreationFlags lost: %#x", cmd.SysProcAttr.CreationFlags)
	}
	if cmd.SysProcAttr.CreationFlags&createNoWindow == 0 {
		t.Fatalf("CREATE_NO_WINDOW missing from CreationFlags: %#x", cmd.SysProcAttr.CreationFlags)
	}
	if !cmd.SysProcAttr.HideWindow {
		t.Fatal("HideWindow is false")
	}
}

func TestHideWindowWithConsoleKeepsExistingFlags(t *testing.T) {
	stubConsole(t, true)
	const createNewProcessGroup = 0x00000200
	cmd := exec.Command("git", "status")
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createNewProcessGroup}
	HideWindow(cmd)
	if cmd.SysProcAttr.CreationFlags != createNewProcessGroup {
		t.Fatalf("CreationFlags changed despite the console: %#x", cmd.SysProcAttr.CreationFlags)
	}
	if cmd.SysProcAttr.HideWindow {
		t.Fatal("HideWindow was set despite the console")
	}
}
