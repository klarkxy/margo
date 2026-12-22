package review

import (
	"os"
	"testing"

	"github.com/klarkxy/margo/internal/ptcworker"
)

func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == ptcworker.Entry {
		if ptcworker.Main() != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	dir, err := os.MkdirTemp("", "margo-testhome")
	if err == nil {
		for _, key := range []string{"APPDATA", "LOCALAPPDATA", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "HOME", "USERPROFILE"} {
			_ = os.Setenv(key, dir)
		}
	}
	code := m.Run()
	if err == nil {
		_ = os.RemoveAll(dir)
	}
	os.Exit(code)
}
