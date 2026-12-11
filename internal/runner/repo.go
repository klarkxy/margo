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
	"time"

	"github.com/gofrs/flock"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/gitx"
	"github.com/klarkxy/margo/internal/perf"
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
	out, err := perf.Output(ctx, cmd)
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

var repoCloneURL = func(owner, repo string) string {
	return "https://github.com/" + owner + "/" + repo + ".git"
}

func CachedRepoDir(owner, repo string) (string, error) {
	cache, err := store.CacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(cache, "repos", safePathSegment(owner), safePathSegment(repo)), nil
}

func cachedRepoDir(owner, repo string) (string, error) {
	return CachedRepoDir(owner, repo)
}

var windowsReservedNames = map[string]bool{
	"con": true, "prn": true, "aux": true, "nul": true,
	"com1": true, "com2": true, "com3": true, "com4": true, "com5": true,
	"com6": true, "com7": true, "com8": true, "com9": true,
	"lpt1": true, "lpt2": true, "lpt3": true, "lpt4": true, "lpt5": true,
	"lpt6": true, "lpt7": true, "lpt8": true, "lpt9": true,
}

func safePathSegment(name string) string {
	lower := strings.ToLower(name)
	if windowsReservedNames[lower] {
		return "_" + lower
	}
	return strings.TrimRight(lower, ". ") + strings.Repeat("_", len(lower)-len(strings.TrimRight(lower, ". ")))
}

func validGitHubName(s string) bool {
	if s == "" || s == "." || s == ".." {
		return false
	}
	for _, c := range s {
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-' {
			continue
		}
		return false
	}
	return true
}

func ensureCachedRepoClone(ctx context.Context, owner, repo string) (string, error) {
	dir, err := cachedRepoDir(owner, repo)
	if err != nil {
		return "", err
	}
	gitDir := filepath.Join(dir, ".git")
	if _, err := os.Stat(gitDir); err == nil {
		return dir, nil
	}
	parent := filepath.Dir(dir)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return "", err
	}
	lock := flock.New(dir + ".lock")
	locked, err := lock.TryLockContext(ctx, 100*time.Millisecond)
	if err != nil {
		return "", err
	}
	if !locked {
		return "", fmt.Errorf("failed to acquire repo cache lock: %s", dir+".lock")
	}
	defer lock.Unlock()
	if _, err := os.Stat(gitDir); err == nil {
		return dir, nil
	}
	if _, err := os.Stat(dir); err == nil {
		return "", fmt.Errorf("cached repo path %s exists but is not a git clone", dir)
	}
	if entries, err := os.ReadDir(parent); err == nil {
		prefix := "." + strings.ToLower(repo) + ".clone-"
		for _, entry := range entries {
			if entry.IsDir() && strings.HasPrefix(entry.Name(), prefix) {
				_ = os.RemoveAll(filepath.Join(parent, entry.Name()))
			}
		}
	}
	var tmp string
	for attempt := 0; attempt < 2; attempt++ {
		tmp, err = os.MkdirTemp(parent, "." + strings.ToLower(repo) + ".clone-")
		if err != nil {
			return "", err
		}
		args := []string{"clone", repoCloneURL(owner, repo), tmp}
		cmd, cmdErr := gitx.Command(ctx, parent, args...)
		if cmdErr != nil {
			_ = os.RemoveAll(tmp)
			return "", cmdErr
		}
		out, runErr := perf.CombinedOutput(ctx, cmd)
		if runErr == nil {
			break
		}
		_ = os.RemoveAll(tmp)
		message := strings.TrimSpace(string(out))
		if attempt == 0 && ctx.Err() == nil && gitx.IsAuthFailure(message) {
			gitx.InvalidateCloneTokenCache()
			continue
		}
		if message == "" {
			message = runErr.Error()
		}
		cloneErr := fmt.Errorf("git clone %s/%s: %s (credentials come from gh; run gh auth login or gh auth setup-git for private repositories)", owner, repo, message)
		if ctx.Err() == nil && gitx.IsTransientOutput(message) {
			return "", &gitx.TransientError{Err: cloneErr}
		}
		return "", cloneErr
	}
	if err := os.Rename(tmp, dir); err != nil {
		_ = os.RemoveAll(tmp)
		return "", err
	}
	return dir, nil
}

func ResolveRepoDir(ctx context.Context, cfg store.Config, owner, repo string) (string, error) {
	dir, _, err := resolveRepoAndRemote(ctx, cfg, owner, repo)
	return dir, err
}

func resolveRepoAndRemote(ctx context.Context, cfg store.Config, owner, repo string) (string, string, error) {
	if !validGitHubName(owner) || !validGitHubName(repo) {
		return "", "", fmt.Errorf("invalid GitHub owner or repo name %q", owner+"/"+repo)
	}
	name := owner + "/" + repo
	entry := FindRepoEntryByName(cfg, owner, repo)
	if entry != nil && strings.TrimSpace(entry.Path) != "" {
		return entry.Path, "", nil
	}
	cwd, err := os.Getwd()
	if err == nil {
		if remote, err := MatchingRemote(ctx, cwd, owner, repo); err == nil {
			return cwd, remote, nil
		}
	}
	if cfg.Watch.HasOwner(owner) {
		dir, err := ensureCachedRepoClone(ctx, owner, repo)
		return dir, "", err
	}
	if entry != nil && strings.TrimSpace(entry.Path) == "" {
		return "", "", fmt.Errorf("config.json repos entry for %s has an empty path", name)
	}
	return "", "", fmt.Errorf("no local clone for %s; add it to config.json repos or run margo pr from that clone", name)
}

func GitTopLevel(ctx context.Context, dir string) (string, error) {
	cmd, err := gitx.Command(ctx, dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", err
	}
	out, err := perf.Output(ctx, cmd)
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

func ResolveLocalRepoIdentity(ctx context.Context, cfg store.Config, dir string) (*store.RepoConfig, string, string, error) {
	top, err := GitTopLevel(ctx, dir)
	if err != nil {
		return nil, "", "", err
	}
	var matched *store.RepoConfig
	for i := range cfg.Repos {
		if cfg.Repos[i].Path != "" && SameRepoPath(cfg.Repos[i].Path, top) {
			matched = &cfg.Repos[i]
			break
		}
	}
	remotes, err := GitRemoteEntries(ctx, top)
	if err != nil {
		return nil, "", "", err
	}
	if matched == nil {
		for i := range cfg.Repos {
			owner, repo, ok := SplitRepoName(cfg.Repos[i].Name)
			if !ok {
				continue
			}
			for _, remote := range remotes {
				if gh.MatchRemote(remote.URL, owner, repo) {
					matched = &cfg.Repos[i]
					break
				}
			}
			if matched != nil {
				break
			}
		}
	}
	repoName := ""
	if matched != nil {
		if owner, repo, ok := SplitRepoName(matched.Name); ok {
			repoName = owner + "/" + repo
		}
	}
	if repoName == "" {
		for _, remote := range remotes {
			if remote.Name == "origin" {
				if owner, repo, ok := gh.ParseRemote(remote.URL); ok {
					repoName = owner + "/" + repo
					break
				}
			}
		}
	}
	if repoName == "" {
		for _, remote := range remotes {
			if owner, repo, ok := gh.ParseRemote(remote.URL); ok {
				repoName = owner + "/" + repo
				break
			}
		}
	}
	return matched, repoName, top, nil
}
