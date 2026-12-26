package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

var commitID = regexp.MustCompile("^[0-9a-fA-F]{7,64}$")

// localSnapshot borrows objects only. source.Prepare can prune or create
// worktrees, even for a range. Keep its refs, worktree metadata and hooks
// separate from the supplied repository. No remote or setup command is copied.
func localSnapshot(ctx context.Context, repo, base, head string) (string, func(), error) {
	if !commitID.MatchString(base) || !commitID.MatchString(head) {
		return "", nil, fmt.Errorf("offline evaluation requires hexadecimal base and head commit IDs")
	}
	if repo == "" || strings.ContainsAny(repo, "\r\n") || strings.Contains(repo, "://") || strings.HasPrefix(strings.ReplaceAll(repo, "\\", "/"), "//") {
		return "", nil, fmt.Errorf("offline evaluation requires a local repository")
	}
	if _, err := os.Stat(filepath.Join(repo, ".git")); err != nil {
		return "", nil, fmt.Errorf("offline repository unavailable: %w", err)
	}
	common, err := gitOutput(ctx, repo, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", nil, err
	}
	if !filepath.IsAbs(common) || strings.ContainsAny(common, "\r\n") {
		return "", nil, fmt.Errorf("invalid local Git directory")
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
	if err := git(ctx, dir, "init", "--quiet", "--template="); err != nil {
		return fail(err)
	}
	objects := filepath.ToSlash(filepath.Join(common, "objects"))
	if err := os.WriteFile(filepath.Join(dir, ".git", "objects", "info", "alternates"), []byte(objects+"\n"), 0o600); err != nil {
		return fail(err)
	}
	// The official AACR snapshots have truncated history. Without the shallow
	// boundaries, merge-base may walk beyond the objects in the archive.
	shallow, err := os.ReadFile(filepath.Join(common, "shallow"))
	if err == nil {
		if err := os.WriteFile(filepath.Join(dir, ".git", "shallow"), shallow, 0o600); err != nil {
			return fail(err)
		}
	} else if !os.IsNotExist(err) {
		return fail(err)
	}
	if !hasGitCommits(ctx, dir, base, head) {
		return fail(fmt.Errorf("missing base or head commit in local repository %q (offline)", repo))
	}
	return dir, cleanup, nil
}
