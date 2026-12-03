//go:build windows

package gitx

import (
	"context"
	"syscall"
	"testing"

	"github.com/klarkxy/margo/internal/store"
)

var testGetConsoleWindow = syscall.NewLazyDLL("kernel32.dll").NewProc("GetConsoleWindow")

func TestCommandHidesWindow(t *testing.T) {
	restore := store.SetCacheDirForTest(t.TempDir())
	defer restore()
	cmd, err := Command(context.Background(), t.TempDir(), "status")
	if err != nil {
		t.Fatal(err)
	}
	h, _, _ := testGetConsoleWindow.Call()
	if h != 0 {
		if cmd.SysProcAttr != nil {
			t.Fatalf("SysProcAttr was modified although this process owns a console: %#v", cmd.SysProcAttr)
		}
		return
	}
	if cmd.SysProcAttr == nil || cmd.SysProcAttr.CreationFlags&0x08000000 == 0 {
		t.Fatalf("CREATE_NO_WINDOW missing from git command in a console-less process: %#v", cmd.SysProcAttr)
	}
}
