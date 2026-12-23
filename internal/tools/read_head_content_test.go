package tools

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestReadHeadContentReturnsCachedFileAfterDeadlineExpires(t *testing.T) {
	dir := t.TempDir()
	const want = "package p\nfunc cached() {}\n"
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte(want), 0o600); err != nil {
		t.Fatal(err)
	}
	env := Env{RepoDir: dir, Worktree: true}.WithReadCache()

	got, err := env.ReadHeadContent(context.Background(), "a.go")
	if err != nil || got != want {
		t.Fatalf("initial ReadHeadContent = (%q, %v), want (%q, nil)", got, err, want)
	}

	expired, cancel := context.WithCancel(context.Background())
	cancel()

	got, err = env.ReadHeadContent(expired, "a.go")
	if err != nil || got != want {
		t.Fatalf("cached ReadHeadContent after deadline = (%q, %v), want (%q, nil)", got, err, want)
	}

	if _, err := env.ReadHeadContent(expired, "uncached.go"); err == nil {
		t.Fatal("expected error for uncached file on expired context")
	}
}
