package runner

import (
	"bytes"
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

type RemoteEntry struct {
	Name string
	URL  string
}

func GitRemoteEntries(ctx context.Context, dir string) ([]RemoteEntry, error) {
	cmd, err := gitx.Command(ctx, dir, "config", "--get-regexp", `^remote\..*\.url$`)
	if err != nil {
		return nil, err
	}
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 && len(bytes.TrimSpace(exitErr.Stderr)) == 0 {
			return nil, nil
		}
		message := err.Error()
		if exitErr != nil {
			if stderr := strings.TrimSpace(string(exitErr.Stderr)); stderr != "" {
				message = stderr
			}
		}
		return nil, fmt.Errorf("git config remote urls: %s", message)
	}
	var remotes []RemoteEntry
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line == "" {
			continue
		}
		key, value, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		name := strings.TrimSuffix(strings.TrimPrefix(key, "remote."), ".url")
		remotes = append(remotes, RemoteEntry{Name: name, URL: value})
	}
	return remotes, nil
}

func MatchingRemote(ctx context.Context, dir, owner, repo string) (string, error) {
	remotes, err := GitRemoteEntries(ctx, dir)
	if err != nil {
		return "", err
	}
	for _, remote := range remotes {
		if gh.MatchRemote(remote.URL, owner, repo) {
			return remote.Name, nil
		}
	}
	return "", fmt.Errorf("no git remote in %s points at github.com/%s/%s", dir, owner, repo)
}

func FindRepoEntryByName(cfg store.Config, owner, repo string) *store.RepoConfig {
	name := owner + "/" + repo
	for i := range cfg.Repos {
		if strings.EqualFold(cfg.Repos[i].Name, name) {
			return &cfg.Repos[i]
		}
	}
	return nil
}

func ResolveRepoDir(ctx context.Context, cfg store.Config, owner, repo string) (string, error) {
	name := owner + "/" + repo
	if entry := FindRepoEntryByName(cfg, owner, repo); entry != nil {
		if entry.Path == "" {
			return "", fmt.Errorf("config.json repos entry for %s has an empty path", name)
		}
		return entry.Path, nil
	}
	cwd, err := os.Getwd()
	if err == nil {
		if _, err := MatchingRemote(ctx, cwd, owner, repo); err == nil {
			return cwd, nil
		}
	}
	return "", fmt.Errorf("no local clone for %s; add it to config.json repos or run margo pr from that clone", name)
}

func GitTopLevel(ctx context.Context, dir string) (string, error) {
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

func SameRepoPath(a, b string) bool {
	return canonicalRepoPath(a) == canonicalRepoPath(b)
}

func SplitRepoName(name string) (string, string, bool) {
	owner, repo, ok := strings.Cut(name, "/")
	if !ok || owner == "" || repo == "" || strings.Contains(repo, "/") {
		return "", "", false
	}
	return owner, repo, true
}

func MatchRepoEntryForReview(ctx context.Context, cfg store.Config, dir string) (*store.RepoConfig, error) {
	top, err := GitTopLevel(ctx, dir)
	if err != nil {
		return nil, err
	}
	for i := range cfg.Repos {
		if cfg.Repos[i].Path != "" && SameRepoPath(cfg.Repos[i].Path, top) {
			return &cfg.Repos[i], nil
		}
	}
	remotes, err := GitRemoteEntries(ctx, top)
	if err != nil {
		return nil, err
	}
	for i := range cfg.Repos {
		owner, repo, ok := SplitRepoName(cfg.Repos[i].Name)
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
