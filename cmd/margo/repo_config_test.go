package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/store"
)

func initRepoWithRemote(t *testing.T, remote string) string {
	t.Helper()
	dir := t.TempDir()
	runGitCommand(t, dir, "init")
	if remote != "" {
		runGitCommand(t, dir, "remote", "add", "origin", remote)
	}
	return dir
}

func TestMatchRepoEntryForReviewPrefersPathOverRemote(t *testing.T) {
	repoDir := initRepoWithRemote(t, "https://github.com/Owner/RemoteRepo.git")
	subdir := filepath.Join(repoDir, "sub", "dir")
	if err := os.MkdirAll(subdir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := store.Config{Repos: []store.RepoConfig{
		{Name: "owner/remoterepo"},
		{Name: "owner/pathrepo", Path: repoDir},
	}}
	entry, err := runner.MatchRepoEntryForReview(context.Background(), cfg, subdir)
	if err != nil {
		t.Fatal(err)
	}
	if entry == nil || entry.Name != "owner/pathrepo" {
		t.Fatalf("path entry not preferred: %#v", entry)
	}
}

func TestMatchRepoEntryForReviewUsesRemoteName(t *testing.T) {
	repoDir := initRepoWithRemote(t, "git@github.com:Owner/Repo.git")
	cfg := store.Config{Repos: []store.RepoConfig{{Name: "OWNER/REPO"}}}
	entry, err := runner.MatchRepoEntryForReview(context.Background(), cfg, repoDir)
	if err != nil {
		t.Fatal(err)
	}
	if entry == nil || entry.Name != "OWNER/REPO" {
		t.Fatalf("remote entry not matched: %#v", entry)
	}
}

func TestMatchRepoEntryForReviewReturnsNilWithoutMatch(t *testing.T) {
	repoDir := initRepoWithRemote(t, "https://github.com/Owner/Repo.git")
	cfg := store.Config{Repos: []store.RepoConfig{{Name: "other/repo"}, {Path: filepath.Join(repoDir, "missing")}}}
	entry, err := runner.MatchRepoEntryForReview(context.Background(), cfg, repoDir)
	if err != nil {
		t.Fatal(err)
	}
	if entry != nil {
		t.Fatalf("unexpected entry: %#v", entry)
	}
}
