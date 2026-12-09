//go:build !windows

package source

import (
	"fmt"
	"os"
	"syscall"
)

func ensurePrivateDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("worktree directory %s must not be a symlink", dir)
	}
	if !info.IsDir() {
		return fmt.Errorf("worktree path %s is not a directory", dir)
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		euid := uint32(os.Geteuid())
		if st.Uid != euid {
			return fmt.Errorf("worktree directory %s is owned by uid %d, want %d", dir, st.Uid, euid)
		}
	}
	if info.Mode().Perm() != 0o700 {
		if err := os.Chmod(dir, 0o700); err != nil {
			return fmt.Errorf("restrict worktree directory %s permissions: %w", dir, err)
		}
		info, err = os.Lstat(dir)
		if err != nil {
			return err
		}
	}
	if info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("worktree directory %s permissions %#o allow non-owner access", dir, info.Mode().Perm())
	}
	return nil
}
