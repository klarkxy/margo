package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/klarkxy/margo/internal/gitx"
)

var commitID = regexp.MustCompile("^[0-9a-fA-F]{7,64}$")

// Git's repository-selection variables take precedence over -C and can
// redirect even "git init" or "git add" away from the private snapshot.
func checkSnapshotEnv() error {
	for _, name := range []string{"GIT_DIR", "GIT_COMMON_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_SHALLOW_FILE"} {
		if os.Getenv(name) != "" {
			return fmt.Errorf("offline evaluation requires %s to be unset", name)
		}
	}
	return nil
}

// Pin legacy branch and tag names before dropping the source's refs. Disable
// lazy fetching even when the user supplied a partial clone.
func localCommit(ctx context.Context, repo, rev string) (string, error) {
	if rev == "" || strings.HasPrefix(rev, "-") {
		return "", fmt.Errorf("invalid local revision %q", rev)
	}
	cmd, err := gitx.Command(ctx, repo, "rev-parse", "--verify", "--end-of-options", rev+"^{commit}")
	if err != nil {
		return "", err
	}
	cmd.Env = append(cmd.Env, "GIT_NO_LAZY_FETCH=1", "GIT_ALLOW_PROTOCOL=")
	out, err := cmd.Output()
	id := strings.TrimSpace(string(out))
	if err != nil || !commitID.MatchString(id) || (len(id) != 40 && len(id) != 64) {
		return "", fmt.Errorf("missing local commit %q (offline)", rev)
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
		return filepath.EvalSymlinks(abs)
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
	if repo == "" || strings.ContainsAny(repo, "\r\n") || strings.Contains(repo, "://") || strings.HasPrefix(strings.ReplaceAll(repo, "\\", "/"), "//") {
		return "", nil, fmt.Errorf("offline evaluation requires a local repository")
	}
	if _, err := os.Stat(filepath.Join(repo, ".git")); err != nil {
		return "", nil, fmt.Errorf("offline repository unavailable: %w", err)
	}
	if err := checkSnapshotPath(repoRoot, filepath.Join(repo, ".git")); err != nil {
		return "", nil, err
	}
	common, err := gitOutput(ctx, repo, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", nil, err
	}
	if !filepath.IsAbs(common) || strings.ContainsAny(common, "\r\n") {
		return "", nil, fmt.Errorf("invalid local Git directory")
	}
	for _, p := range []string{common, filepath.Join(common, "objects")} {
		if err := checkSnapshotPath(repoRoot, p); err != nil {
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
