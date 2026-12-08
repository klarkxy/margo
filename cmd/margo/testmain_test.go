package main

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/api"
)

// TestMain isolates the user configuration and cache directories for the
// whole package: tests resolve repository worktrees and debug artifacts
// through the user cache, and must never touch the real directories of a
// running service.
//
// It also stubs ensureService: the test binary ignores the "serve" argument
// and would rerun this suite as a detached process, so no test may start a
// real service. Tests that need a service inject their own stub.
func TestMain(m *testing.M) {
	ensureService = func(context.Context, string, time.Duration) (*api.Client, error) {
		return nil, api.ErrNotRunning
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
