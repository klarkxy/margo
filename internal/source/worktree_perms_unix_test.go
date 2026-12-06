//go:build !windows

package source

import (
	"os"
	"path/filepath"
	"testing"
)

func TestEnsurePrivateDirCreatesAndTightensPermissions(t *testing.T) {
	base := t.TempDir()

	// New directory gets 0700.
	fresh := filepath.Join(base, "worktrees-fresh")
	if err := ensurePrivateDir(fresh); err != nil {
		t.Fatalf("ensurePrivateDir fresh: %v", err)
	}
	info, err := os.Lstat(fresh)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o700 {
		t.Fatalf("fresh dir perms = %#o, want 0700", got)
	}

	// Pre-existing 0755 directory is tightened to 0700.
	loose := filepath.Join(base, "worktrees-loose")
	if err := os.MkdirAll(loose, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(loose, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := ensurePrivateDir(loose); err != nil {
		t.Fatalf("ensurePrivateDir loose: %v", err)
	}
	info, err = os.Lstat(loose)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o700 {
		t.Fatalf("tightened dir perms = %#o, want 0700", got)
	}
}

func TestEnsurePrivateDirRejectsSymlinkAndFile(t *testing.T) {
	base := t.TempDir()
	target := filepath.Join(base, "real")
	if err := os.MkdirAll(target, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "worktrees-link")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	if err := ensurePrivateDir(link); err == nil {
		t.Fatal("expected ensurePrivateDir to reject symlink")
	}

	regular := filepath.Join(base, "worktrees-file")
	if err := os.WriteFile(regular, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ensurePrivateDir(regular); err == nil {
		t.Fatal("expected ensurePrivateDir to reject regular file")
	}
}
