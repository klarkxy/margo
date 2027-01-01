package source

import (
	"os"
	"testing"

	"github.com/klarkxy/margo/internal/secret"
)

func TestMain(m *testing.M) {
	secret.UseMemoryForTest(nil)
	dir, err := os.MkdirTemp("", "margo-testhome")
	if err == nil {
		for _, key := range []string{"APPDATA", "LOCALAPPDATA", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "HOME", "USERPROFILE"} {
			_ = os.Setenv(key, dir)
		}
	}
	code := m.Run()
	waitWorktreeTrims()
	if err == nil {
		_ = os.RemoveAll(dir)
	}
	os.Exit(code)
}
