package runner

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/gofrs/flock"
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

var repoCloneURL = func(owner, repo string) string {
	return "https://github.com/" + owner + "/" + repo + ".git"
}

// githubTokenForClone resolves a GitHub token for HTTPS clones through the
// gh CLI, so private discovered repositories clone without an interactive
// credential prompt. It is a variable so tests can stub it.
var githubTokenForClone = func(ctx context.Context) string {
	cmd := exec.CommandContext(ctx, "gh", "auth", "token")
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func basicAuth(token string) string {
	return base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
}

func watchOwnerConfigured(cfg store.Config, owner string) bool {
	for _, configured := range cfg.Watch.Owners {
		if strings.EqualFold(strings.TrimSpace(configured), owner) {
			return true
		}
	}
	return false
}

// CachedRepoDir is the cache clone location for an owner/repo pair. The
// path segments are sanitized so Windows reserved device names and trailing
// dots cannot produce invalid or colliding directories.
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

// validGitHubName reports whether s is a plausible GitHub owner or repo name:
// ASCII alphanumerics, dot, underscore and hyphen only, never empty, "." or
// "..". Inputs that fail this check must never reach the filesystem.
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
	if err := lock.Lock(); err != nil {
		return "", err
	}
	defer lock.Unlock()
	if _, err := os.Stat(gitDir); err == nil {
		return dir, nil
	}
	if _, err := os.Stat(dir); err == nil {
		return "", fmt.Errorf("cached repo path %s exists but is not a git clone", dir)
	}
	// Clean up residue of interrupted earlier clones while holding the lock.
	if entries, err := os.ReadDir(parent); err == nil {
		prefix := "." + strings.ToLower(repo) + ".clone-"
		for _, entry := range entries {
			if entry.IsDir() && strings.HasPrefix(entry.Name(), prefix) {
				_ = os.RemoveAll(filepath.Join(parent, entry.Name()))
			}
		}
	}
	tmp, err := os.MkdirTemp(parent, "."+strings.ToLower(repo)+".clone-")
	if err != nil {
		return "", err
	}
	args := []string{"clone", repoCloneURL(owner, repo), tmp}
	cmd, err := gitx.Command(ctx, parent, args...)
	if err != nil {
		_ = os.RemoveAll(tmp)
		return "", err
	}
	cmd.Env = append(cmd.Env, "GIT_TERMINAL_PROMPT=0")
	if token := githubTokenForClone(ctx); token != "" {
		cmd.Env = append(cmd.Env,
			"GIT_CONFIG_COUNT=1",
			"GIT_CONFIG_KEY_0=http.https://github.com/.extraheader",
			"GIT_CONFIG_VALUE_0=AUTHORIZATION: basic "+basicAuth(token),
		)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		_ = os.RemoveAll(tmp)
		message := strings.TrimSpace(string(out))
		if message == "" {
			message = err.Error()
		}
		return "", fmt.Errorf("git clone %s/%s: %s (credentials come from gh; run gh auth login or gh auth setup-git for private repositories)", owner, repo, message)
	}
	if err := os.Rename(tmp, dir); err != nil {
		_ = os.RemoveAll(tmp)
		return "", err
	}
	return dir, nil
}

func ResolveRepoDir(ctx context.Context, cfg store.Config, owner, repo string) (string, error) {
	if !validGitHubName(owner) || !validGitHubName(repo) {
		return "", fmt.Errorf("invalid GitHub owner or repo name %q", owner+"/"+repo)
	}
	name := owner + "/" + repo
	entry := FindRepoEntryByName(cfg, owner, repo)
	if entry != nil && strings.TrimSpace(entry.Path) != "" {
		return entry.Path, nil
	}
	cwd, err := os.Getwd()
	if err == nil {
		if _, err := MatchingRemote(ctx, cwd, owner, repo); err == nil {
			return cwd, nil
		}
	}
	if watchOwnerConfigured(cfg, owner) {
		return ensureCachedRepoClone(ctx, owner, repo)
	}
	if entry != nil && strings.TrimSpace(entry.Path) == "" {
		return "", fmt.Errorf("config.json repos entry for %s has an empty path", name)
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
