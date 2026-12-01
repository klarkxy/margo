package gitx

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/store"
)

func TestCommandHardening(t *testing.T) {
	cache := t.TempDir()
	restore := store.SetCacheDirForTest(cache)
	defer restore()
	dir := t.TempDir()
	cmd, err := Command(context.Background(), dir, "status", "--short")
	if err != nil {
		t.Fatal(err)
	}
	hooksDir := filepath.Join(cache, "state", "nohooks")
	wantArgs := []string{"git", "-c", "core.quotepath=off", "-c", "core.hooksPath=" + hooksDir, "-C", dir, "status", "--short"}
	if !reflect.DeepEqual(cmd.Args, wantArgs) {
		t.Fatalf("args:\n got %#v\nwant %#v", cmd.Args, wantArgs)
	}
	entries, err := os.ReadDir(hooksDir)
	if err != nil {
		t.Fatalf("hooks dir missing: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("hooks dir is not empty: %#v", entries)
	}
	found := false
	for _, env := range cmd.Env {
		if env == "GIT_LFS_SKIP_SMUDGE=1" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("GIT_LFS_SKIP_SMUDGE=1 missing from env: %#v", cmd.Env)
	}
}

func TestCommandMkdirErrorDoesNotRevealCachePath(t *testing.T) {
	cache := t.TempDir()
	if err := os.WriteFile(filepath.Join(cache, "state"), []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	restore := store.SetCacheDirForTest(cache)
	defer restore()
	_, err := Command(context.Background(), t.TempDir(), "status")
	if err == nil {
		t.Fatal("expected mkdir error")
	}
	if !strings.Contains(err.Error(), "git hooks directory") {
		t.Fatalf("error missing context: %q", err.Error())
	}
	if strings.Contains(err.Error(), cache) {
		t.Fatalf("error contains cache path %q: %q", cache, err.Error())
	}
}
