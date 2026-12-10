package main

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/secret"
)

func TestMain(m *testing.M) {
	secret.UseMemoryForTest(nil)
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
