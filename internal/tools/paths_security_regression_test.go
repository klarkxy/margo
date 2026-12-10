package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSecureJoinRejectsDanglingSymlinkOutsideRepo(t *testing.T) {
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(base, "outside", "future.txt")
	link := filepath.Join(repo, "dangling.txt")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	env := Env{RepoDir: repo}
	_, err := env.secureJoin(repo, "dangling.txt")
	if err == nil {
		t.Fatalf("expected dangling symlink escaping repo to be rejected")
	}
	if !strings.Contains(err.Error(), "escapes") {
		t.Fatalf("expected escape policy error, got: %v", err)
	}
}

func TestSecureJoinSanitizesResolveErrorHostPath(t *testing.T) {
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	a := filepath.Join(repo, "loop_a")
	b := filepath.Join(repo, "loop_b")
	if err := os.Symlink(b, a); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	if err := os.Symlink(a, b); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	env := Env{RepoDir: repo}
	_, err := env.secureJoin(repo, "loop_a")
	if err == nil {
		t.Fatalf("expected symlink loop error")
	}
	if strings.Contains(err.Error(), repo) {
		t.Fatalf("expected host repo path to be sanitized, got: %v", err)
	}
}
