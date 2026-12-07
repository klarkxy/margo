//go:build windows

package store

import (
	"path/filepath"
	"testing"
)

func TestStateDirWindowsMatchesLegacyCacheState(t *testing.T) {
	cache := filepath.Join(t.TempDir(), "cache")
	undo := SetCacheDirForTest(cache)
	defer undo()
	resetStateResolution()
	dir, err := StateDir()
	if err != nil {
		t.Fatal(err)
	}
	if dir != filepath.Join(cache, "state") {
		t.Fatalf("dir = %q", dir)
	}
}
