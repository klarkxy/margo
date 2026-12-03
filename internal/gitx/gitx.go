package gitx

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/klarkxy/margo/internal/proc"
	"github.com/klarkxy/margo/internal/store"
)

// Command returns a git command for dir with Margo's hardening (design 4.5).
func Command(ctx context.Context, dir string, args ...string) (*exec.Cmd, error) {
	cache, err := store.CacheDir()
	if err != nil {
		return nil, fmt.Errorf("resolve Margo's cache dir for git hardening: %w", err)
	}
	hooksDir := filepath.Join(cache, "state", "nohooks")
	if err := os.MkdirAll(hooksDir, 0o755); err != nil {
		var pe *os.PathError
		if errors.As(err, &pe) {
			err = pe.Err
		}
		return nil, fmt.Errorf("create empty git hooks directory in Margo's cache dir: %w", err)
	}
	all := []string{"-c", "core.quotepath=off", "-c", "core.hooksPath=" + hooksDir, "-C", dir}
	all = append(all, args...)
	cmd := exec.CommandContext(ctx, "git", all...)
	proc.HideWindow(cmd)
	cmd.Env = append(os.Environ(), "GIT_LFS_SKIP_SMUDGE=1")
	return cmd, nil
}
