package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/klarkxy/margo/internal/gitx"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/pathx"
)

var commitID = regexp.MustCompile("^[0-9a-fA-F]{7,64}$")

// Only unavailable input permits a patch fallback. Configuration failures
// and rejected repository boundaries must reach the caller.
var errSnapshotUnavailable = errors.New("offline snapshot unavailable")

// Git's repository-selection variables take precedence over -C and can
// redirect even "git init" or "git add" away from the private snapshot.
func checkSnapshotEnv() error {
	for _, name := range []string{
		"GIT_DIR", "GIT_COMMON_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY",
		"GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_SHALLOW_FILE", "GIT_NAMESPACE",
		"GIT_CONFIG_PARAMETERS",
	} {
		if os.Getenv(name) != "" {
			return fmt.Errorf("offline evaluation requires %s to be unset", name)
		}
	}
	// Hosts may provide HTTP and credential settings even for offline
	// commands. They cannot redirect local paths or refs. Inspect names only.
	if count := os.Getenv("GIT_CONFIG_COUNT"); count != "" {
		n, err := strconv.Atoi(count)
		if err != nil || n < 0 {
			return fmt.Errorf("invalid GIT_CONFIG_COUNT")
		}
		for i := 0; i < n; i++ {
			key := strings.ToLower(os.Getenv("GIT_CONFIG_KEY_" + strconv.Itoa(i)))
			if !strings.HasPrefix(key, "http.") && !strings.HasPrefix(key, "credential.") {
				return fmt.Errorf("offline evaluation rejects GIT_CONFIG_COUNT overrides for local Git settings")
			}
		}
	}
	return nil
}

// Only stdout contains revisions or paths. Git also writes diagnostics and
// trace events to stderr on success. Never let a partial clone fetch objects.
func gitOutput(ctx context.Context, dir string, args ...string) (string, error) {
	cmd, err := gitx.Command(ctx, dir, args...)
	if err != nil {
		return "", err
	}
	cmd.Env = append(cmd.Env, "GIT_NO_LAZY_FETCH=1", "GIT_ALLOW_PROTOCOL=")
	out, err := cmd.Output()
	if err != nil {
		if exit, ok := err.(*exec.ExitError); ok {
			if msg := strings.TrimSpace(string(exit.Stderr)); msg != "" {
				err = fmt.Errorf("%w: %s", err, llm.SanitizeErrorText(msg))
			}
		}
		return "", fmt.Errorf("git %s: %w", args[0], err)
	}
	return strings.TrimSpace(string(out)), nil
}

// Pin legacy branch and tag names before dropping the source's refs.
func localCommit(ctx context.Context, repo, rev string) (string, error) {
	if rev == "" || strings.HasPrefix(rev, "-") {
		return "", fmt.Errorf("invalid local revision %q", rev)
	}
	id, err := gitOutput(ctx, repo, "rev-parse", "--verify", "--end-of-options", rev+"^{commit}")
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && ctx.Err() == nil {
			return "", fmt.Errorf("%w: resolve revision %q: %w", errSnapshotUnavailable, rev, err)
		}
		return "", err
	}
	if !commitID.MatchString(id) || (len(id) != 40 && len(id) != 64) {
		return "", fmt.Errorf("invalid local commit output for %q", rev)
	}
	return id, nil
}

// A checkout may be a directory link, or its .git file may point to a
// different repository. Check real paths before borrowing any objects.
func checkSnapshotPath(root, name string) error {
	if root == "" {
		return nil
	}
	resolve := func(p string) (string, error) {
		abs, err := filepath.Abs(p)
		if err != nil {
			return "", err
		}
		return pathx.EvalLinks(abs)
	}
	base, err := resolve(root)
	if err != nil {
		return err
	}
	target, err := resolve(name)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(base, target)
	if err != nil || !filepath.IsLocal(rel) {
		return fmt.Errorf("offline Git path %q is outside --repo-root", name)
	}
	return nil
}

// localSnapshot borrows objects only. source.Prepare can prune or create
// worktrees, even for a range. Keep its refs, worktree metadata and hooks
// separate from the supplied repository. No remote or setup command is copied.
func localSnapshot(ctx context.Context, repo, repoRoot string, c *Case) (string, func(), error) {
	if err := checkSnapshotEnv(); err != nil {
		return "", nil, err
	}
	if repo == "" || strings.Contains(repo, "://") {
		return "", nil, fmt.Errorf("%w: a local repository is required", errSnapshotUnavailable)
	}
	if strings.ContainsAny(repo, "\r\n") || strings.HasPrefix(strings.ReplaceAll(repo, "\\", "/"), "//") {
		return "", nil, fmt.Errorf("invalid offline repository path")
	}
	if err := checkSnapshotPath(repoRoot, repo); err != nil && !os.IsNotExist(err) {
		return "", nil, err
	}
	if _, err := os.Stat(filepath.Join(repo, ".git")); err != nil {
		if os.IsNotExist(err) {
			return "", nil, fmt.Errorf("%w: %w", errSnapshotUnavailable, err)
		}
		return "", nil, err
	}
	if err := checkSnapshotPath(repoRoot, filepath.Join(repo, ".git")); err != nil {
		return "", nil, err
	}
	dirs, err := gitOutput(ctx, repo, "rev-parse", "--path-format=absolute", "--absolute-git-dir", "--git-common-dir")
	if err != nil {
		return "", nil, err
	}
	admin, common, ok := strings.Cut(strings.ReplaceAll(dirs, "\r\n", "\n"), "\n")
	if !ok || !filepath.IsAbs(admin) || !filepath.IsAbs(common) || strings.ContainsAny(admin+common, "\r\n") {
		return "", nil, fmt.Errorf("invalid local Git directory")
	}
	for _, p := range []string{admin, common, filepath.Join(common, "objects")} {
		if err := checkSnapshotPath(repoRoot, p); err != nil {
			return "", nil, err
		}
	}
	if repoRoot != "" {
		// Git follows alternates recursively. Bound the source object store
		// before resolving any revisions, even if an alternate is relative.
		alternates := filepath.Join(common, "objects", "info", "alternates")
		if _, err := os.Lstat(alternates); err == nil {
			return "", nil, fmt.Errorf("--repo-root requires a self-contained Git object store (found objects/info/alternates)")
		} else if !os.IsNotExist(err) {
			return "", nil, err
		}
	}
	base, err := localCommit(ctx, repo, c.Base)
	if err != nil {
		return "", nil, err
	}
	head, err := localCommit(ctx, repo, c.Head)
	if err != nil {
		return "", nil, err
	}
	dir, err := os.MkdirTemp("", "margo-eval-snapshot-*")
	if err != nil {
		return "", nil, err
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	fail := func(err error) (string, func(), error) {
		cleanup()
		return "", nil, err
	}
	format := "sha1"
	if len(head) == 64 {
		format = "sha256"
	}
	if err := git(ctx, dir, "init", "--quiet", "--template=", "--object-format="+format); err != nil {
		return fail(err)
	}
	objects := filepath.ToSlash(filepath.Join(common, "objects"))
	if err := os.WriteFile(filepath.Join(dir, ".git", "objects", "info", "alternates"), []byte(objects+"\n"), 0o600); err != nil {
		return fail(err)
	}
	// The official AACR snapshots have truncated history. Without the shallow
	// boundaries, merge-base may walk beyond the objects in the archive.
	shallowPath := filepath.Join(common, "shallow")
	if _, err := os.Lstat(shallowPath); err == nil {
		if err := checkSnapshotPath(repoRoot, shallowPath); err != nil {
			return fail(err)
		}
	}
	shallow, err := os.ReadFile(shallowPath)
	if err == nil {
		if err := os.WriteFile(filepath.Join(dir, ".git", "shallow"), shallow, 0o600); err != nil {
			return fail(err)
		}
	} else if !os.IsNotExist(err) {
		return fail(err)
	}
	c.Base, c.Head = base, head
	return dir, cleanup, nil
}
