//go:build windows

package api

import (
	"os/exec"
	"testing"
)

func TestConfigureServiceProcessDetachesOnWindows(t *testing.T) {
	cmd := exec.Command("margo.exe", "serve")
	configureServiceProcess(cmd)
	if cmd.SysProcAttr == nil {
		t.Fatal("SysProcAttr is nil")
	}
	if !cmd.SysProcAttr.HideWindow {
		t.Error("HideWindow = false, want true")
	}
	wantFlags := uint32(createNoWindow | createNewProcessGroup)
	if cmd.SysProcAttr.CreationFlags&wantFlags != wantFlags {
		t.Errorf("CreationFlags = 0x%x, want bits 0x%x set", cmd.SysProcAttr.CreationFlags, wantFlags)
	}
}
