package source

import (
	"os"
	"testing"
)

// TestMain isolates the user configuration and cache directories for the
// whole package: tests resolve repository worktrees and debug artifacts
// through the user cache, and must never touch the real directories of a
// running service.
func TestMain(m *testing.M) {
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
