package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/klarkxy/margo/internal/store"
)

func TestCLIHelpAndUsageBeforeStartup(t *testing.T) {
	configDir, cacheDir := t.TempDir(), t.TempDir()
	t.Cleanup(store.SetConfigDirForTest(configDir))
	t.Cleanup(store.SetCacheDirForTest(cacheDir))
	if err := os.WriteFile(filepath.Join(configDir, "config.json"), []byte("invalid config"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, command := range [][]string{
		nil, {"review"}, {"pr", "o/r#1"}, {"drafts", "id"}, {"post", "id"},
		{"drafts", "preview", "id"},
		{"discard", "id"}, {"jobs"}, {"jobs", "wait", "1"}, {"jobs", "retry"}, {"jobs", "discard"},
		{"serve"}, {"serve", "status"}, {"providers"}, {"providers", "add"}, {"providers", "test"}, {"pools"}, {"pools", "add"}, {"pools", "remove"}, {"models"}, {"repos"}, {"repos", "list"}, {"repos", "set"}, {"repos", "clear"}, {"config", "limits"}, {"doctor", "model"},
	} {
		for _, help := range []string{"-h", "--help"} {
			args := append(slices.Clone(command), help)
			if code := run(args); code != 0 {
				t.Errorf("%v exited %d, want 0", args, code)
			}
		}
	}
	if code := run([]string{"help"}); code != 0 {
		t.Errorf("help exited %d, want 0", code)
	}
	for _, args := range [][]string{
		{"help", "unexpected"},
		{"review", "unexpected", "--bogus"}, {"review", "--bogus"}, {"models", "unexpected"},
		{"doctor", "a", "b"}, {"doctor", "a", "--bogus"}, {"discard", "id", "--bogus"},
		{"jobs", "invalid"}, {"jobs", "wait", "0"}, {"pr", "o/r#1", "--model"},
		{"serve", "status", "extra"}, {"providers", "bogus"}, {"pools", "bogus"}, {"repos", "bogus"},
	} {
		if code := run(args); code != 2 {
			t.Errorf("%v exited %d, want 2", args, code)
		}
	}
	if _, err := os.Stat(filepath.Join(cacheDir, "state")); !os.IsNotExist(err) {
		t.Fatalf("help or usage error accessed database state: %v", err)
	}
}

func TestInterspersedFlagArgsPreservesTerminator(t *testing.T) {
	args := []string{"--model", "x", "--", "--json"}
	if got := interspersedFlagArgs(args, map[string]bool{"model": true}); !slices.Equal(got, args) {
		t.Errorf("got %q, want %q", got, args)
	}
}
