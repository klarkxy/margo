package source

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func initRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	runGit(t, dir, "init")
	runGit(t, dir, "config", "user.email", "margo@example.invalid")
	runGit(t, dir, "config", "user.name", "Margo")
	return dir
}

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %s", args, out)
	}
}

func writeFile(t *testing.T, dir, path, text string) {
	t.Helper()
	full := filepath.Join(dir, filepath.FromSlash(path))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestPrepareWorktreeIncludesTrackedAndUntrackedChanges(t *testing.T) {
	dir := initRepo(t)
	writeFile(t, dir, "AGENTS.md", "base rules\n")
	writeFile(t, dir, "a.txt", "one\n")
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "initial")
	writeFile(t, dir, "a.txt", "one\ntwo\n")
	writeFile(t, dir, "new.txt", "new\n")
	input, cleanup, err := Prepare(context.Background(), Options{RepoDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if input.Mode != ModeWorktree || input.RepoDir != dir || input.MainDir != dir {
		t.Fatalf("bad worktree input: %#v", input)
	}
	paths := map[string]bool{}
	for _, f := range input.Diff.Reviewed() {
		paths[f.Path] = true
	}
	if !paths["a.txt"] || !paths["new.txt"] {
		t.Fatalf("missing tracked or untracked change: %#v", paths)
	}
	if len(input.Rules) != 1 || input.Rules[0].Path != "AGENTS.md" {
		t.Fatalf("rules not loaded from base: %#v", input.Rules)
	}
}

func TestPrepareRangeUsesDetachedWorktreeAndCleansUp(t *testing.T) {
	dir := initRepo(t)
	writeFile(t, dir, "a.txt", "one\n")
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "base")
	cmd := exec.Command("git", "rev-parse", "HEAD")
	cmd.Dir = dir
	baseBytes, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	base := string(baseBytes[:40])
	writeFile(t, dir, "a.txt", "one\ntwo\n")
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "head")
	input, cleanup, err := Prepare(context.Background(), Options{RepoDir: dir, Base: base, Head: "HEAD"})
	if err != nil {
		t.Fatal(err)
	}
	if input.Mode != ModeRange || input.RepoDir == dir || input.MainDir != dir {
		t.Fatalf("bad range input: %#v", input)
	}
	if _, err := os.Stat(filepath.Join(input.RepoDir, "a.txt")); err != nil {
		t.Fatalf("head file missing in temporary worktree: %v", err)
	}
	if len(input.Diff.Reviewed()) != 1 || input.Diff.Reviewed()[0].Path != "a.txt" {
		t.Fatalf("bad range diff: %#v", input.Diff)
	}
	worktree := input.RepoDir
	cleanup()
	if _, err := os.Stat(worktree); !os.IsNotExist(err) {
		t.Fatalf("temporary worktree was not removed: %v", err)
	}
}

func TestPrepareWorktreeWithoutCommitsUsesEmptyTree(t *testing.T) {
	dir := initRepo(t)
	writeFile(t, dir, "a.txt", "one\n")
	runGit(t, dir, "add", ".")
	input, cleanup, err := Prepare(context.Background(), Options{RepoDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if input.Base != emptyTree {
		t.Fatalf("base %s is not the empty tree", input.Base)
	}
	if len(input.Diff.Reviewed()) != 1 || input.Diff.Reviewed()[0].Status != "added" {
		t.Fatalf("bad no-commit diff: %#v", input.Diff)
	}
}

func TestLargeUntrackedFileExcludedBeforeReading(t *testing.T) {
	dir := initRepo(t)
	writeFile(t, dir, "a.txt", "one\n")
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "initial")
	big := make([]byte, 1024*1024+1)
	for i := range big {
		big[i] = 'x'
	}
	if err := os.WriteFile(filepath.Join(dir, "big.txt"), big, 0o600); err != nil {
		t.Fatal(err)
	}
	input, cleanup, err := Prepare(context.Background(), Options{RepoDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	for _, f := range input.Diff.Files {
		if f.Path == "big.txt" {
			if f.ExcludedReason != "size limit" || len(f.Hunks) != 0 {
				t.Fatalf("bad big file: %#v", f)
			}
			return
		}
	}
	t.Fatal("big untracked file missing")
}
