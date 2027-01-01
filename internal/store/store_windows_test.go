//go:build windows

package store

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestUserDirGuardWindowsCaseInsensitiveTempDir(t *testing.T) {
	dir := t.TempDir()
	testUserDirGuard("cache", strings.ToUpper(dir))
	testUserDirGuard("config", filepath.Join(strings.ToLower(dir), "nonexistent", "margo"))
}
