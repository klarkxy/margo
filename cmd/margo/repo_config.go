package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/gitx"
	"github.com/klarkxy/margo/internal/store"
)

func findRepoEntryByName(cfg store.Config, owner, repo string) *store.RepoConfig {
	name := owner + "/" + repo
	for i := range cfg.Repos {
		if strings.EqualFold(cfg.Repos[i].Name, name) {
			return &cfg.Repos[i]
		}
	}
	return nil
}

func gitTopLevel(ctx context.Context, dir string) (string, error) {
	cmd, err := gitx.Command(ctx, dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", err
	}
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		message := err.Error()
		if errors.As(err, &exitErr) {
			if stderr := strings.TrimSpace(string(exitErr.Stderr)); stderr != "" {
				message = stderr
			}
		}
		return "", fmt.Errorf("git rev-parse --show-toplevel: %s", message)
	}
	return strings.TrimSpace(string(out)), nil
}

func canonicalRepoPath(path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	path = filepath.Clean(path)
	if evaluated, err := filepath.EvalSymlinks(path); err == nil {
		path = filepath.Clean(evaluated)
	}
	if runtime.GOOS == "windows" {
		path = strings.ToLower(path)
	}
	return path
}

func sameRepoPath(a, b string) bool {
	return canonicalRepoPath(a) == canonicalRepoPath(b)
}

func splitRepoName(name string) (string, string, bool) {
	owner, repo, ok := strings.Cut(name, "/")
	if !ok || owner == "" || repo == "" || strings.Contains(repo, "/") {
		return "", "", false
	}
	return owner, repo, true
}

func matchRepoEntryForReview(ctx context.Context, cfg store.Config, dir string) (*store.RepoConfig, error) {
	top, err := gitTopLevel(ctx, dir)
	if err != nil {
		return nil, err
	}
	for i := range cfg.Repos {
		if cfg.Repos[i].Path != "" && sameRepoPath(cfg.Repos[i].Path, top) {
			return &cfg.Repos[i], nil
		}
	}
	remotes, err := gitRemoteEntries(ctx, top)
	if err != nil {
		return nil, err
	}
	for i := range cfg.Repos {
		owner, repo, ok := splitRepoName(cfg.Repos[i].Name)
		if !ok {
			continue
		}
		for _, remote := range remotes {
			if gh.MatchRemote(remote.URL, owner, repo) {
				return &cfg.Repos[i], nil
			}
		}
	}
	return nil, nil
}

func pathExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
