//go:build windows

package gitx

import (
	"context"
	"testing"

	"github.com/klarkxy/margo/internal/store"
)

func TestCommandHidesWindow(t *testing.T) {
	restore := store.SetCacheDirForTest(t.TempDir())
	defer restore()
	cmd, err := Command(context.Background(), t.TempDir(), "status")
	if err != nil {
		t.Fatal(err)
	}
	if cmd.SysProcAttr == nil || cmd.SysProcAttr.CreationFlags&0x08000000 == 0 {
		t.Fatalf("CREATE_NO_WINDOW missing from git command: %#v", cmd.SysProcAttr)
	}
}
