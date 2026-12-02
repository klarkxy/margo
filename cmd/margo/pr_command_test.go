package main

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/store"
)

func runGitCommand(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %s", args, out)
	}
}

func TestRemoteEntriesAndMatchingRemote(t *testing.T) {
	dir := t.TempDir()
	runGitCommand(t, dir, "init")
	runGitCommand(t, dir, "remote", "add", "upstream", "https://github.com/other/project.git")
	runGitCommand(t, dir, "remote", "add", "origin", "git@github.com:Owner/Repo.git")
	entries, err := runner.GitRemoteEntries(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("remote entries: %#v", entries)
	}
	remote, err := runner.MatchingRemote(context.Background(), dir, "owner", "repo")
	if err != nil {
		t.Fatal(err)
	}
	if remote != "origin" {
		t.Fatalf("matched remote %q", remote)
	}
	if _, err := runner.MatchingRemote(context.Background(), dir, "owner", "missing"); err == nil {
		t.Fatal("expected no matching remote")
	}
}

func TestResolveRepoDirPrefersConfigThenCwdRemote(t *testing.T) {
	dir := t.TempDir()
	runGitCommand(t, dir, "init")
	runGitCommand(t, dir, "remote", "add", "origin", "https://github.com/Owner/Repo.git")
	t.Chdir(dir)
	got, err := runner.ResolveRepoDir(context.Background(), store.Config{}, "owner", "repo")
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Clean(got) != filepath.Clean(dir) {
		t.Fatalf("cwd fallback resolved %q want %q", got, dir)
	}
	cfg := store.Config{Repos: []store.RepoConfig{{Name: "owner/repo", Path: "configured-path"}}}
	got, err = runner.ResolveRepoDir(context.Background(), cfg, "OWNER", "REPO")
	if err != nil {
		t.Fatal(err)
	}
	if got != "configured-path" {
		t.Fatalf("config entry did not take precedence: %q", got)
	}
	_, err = runner.ResolveRepoDir(context.Background(), store.Config{}, "owner", "missing")
	if err == nil || !strings.Contains(err.Error(), "config.json repos") {
		t.Fatalf("missing repo error does not mention config.json repos: %v", err)
	}
}

func TestInterspersedFlagArgs(t *testing.T) {
	got := interspersedFlagArgs([]string{"owner/repo#1", "--model", "x", "-v", "--effort=high", "--plan", "survey", "--timeout", "30m"}, map[string]bool{"model": true, "effort": true, "plan": true, "timeout": true})
	want := []string{"--model", "x", "-v", "--effort=high", "--plan", "survey", "--timeout", "30m", "owner/repo#1"}
	if len(got) != len(want) {
		t.Fatalf("got %q", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %q want %q", got, want)
		}
	}
}

func TestPRQueueWithoutService(t *testing.T) {
	cleanup := store.SetCacheDirForTest(t.TempDir())
	defer cleanup()
	restoreConfig := store.SetConfigDirForTest(t.TempDir())
	defer restoreConfig()
	if code := run([]string{"pr", "owner/repo#1", "--queue", "--model", "m"}); code != 1 {
		t.Fatalf("exit = %d", code)
	}
}
