package runner

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/store"
)

func runRunnerGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %s", args, out)
	}
	return strings.TrimSpace(string(out))
}

func setupReviewPRRepo(t *testing.T) (localDir, baseSHA, headSHA string) {
	t.Helper()
	root := t.TempDir()
	remote := filepath.Join(root, "remote.git")
	seed := filepath.Join(root, "seed")
	local := filepath.Join(root, "local")
	if err := os.MkdirAll(remote, 0o755); err != nil {
		t.Fatal(err)
	}
	runRunnerGit(t, remote, "init", "--bare")
	if err := os.MkdirAll(seed, 0o755); err != nil {
		t.Fatal(err)
	}
	runRunnerGit(t, seed, "init")
	runRunnerGit(t, seed, "config", "user.email", "test@example.com")
	runRunnerGit(t, seed, "config", "user.name", "test")
	if err := os.WriteFile(filepath.Join(seed, "x.go"), []byte("package x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runRunnerGit(t, seed, "add", "x.go")
	runRunnerGit(t, seed, "commit", "-m", "base")
	baseSHA = runRunnerGit(t, seed, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(seed, "x.go"), []byte("package x\n\n// head\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runRunnerGit(t, seed, "commit", "-am", "head")
	headSHA = runRunnerGit(t, seed, "rev-parse", "HEAD")
	runRunnerGit(t, seed, "remote", "add", "origin", remote)
	runRunnerGit(t, seed, "push", "origin", baseSHA+":refs/heads/main")
	runRunnerGit(t, seed, "push", "origin", headSHA+":refs/pull/7/head")
	if err := os.MkdirAll(local, 0o755); err != nil {
		t.Fatal(err)
	}
	runRunnerGit(t, local, "init")
	runRunnerGit(t, local, "remote", "add", "origin", "https://github.com/o/r")
	runRunnerGit(t, local, "config", "url."+filepath.ToSlash(remote)+".insteadOf", "https://github.com/o/r")
	return local, baseSHA, headSHA
}

func TestReviewPRReturnsPartialResultOnReviewError(t *testing.T) {
	local, baseSHA, headSHA := setupReviewPRRepo(t)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/repos/o/r/pulls/7" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"number":7,"title":"title","body":"body","state":"open","draft":false,"html_url":"https://example.test/o/r/pull/7","user":{"login":"alice"},"head":{"sha":%q},"base":{"sha":%q,"ref":"main"}}`, headSHA, baseSHA)
	}))
	defer ts.Close()
	restore := store.SetCacheDirForTest(t.TempDir())
	defer restore()
	db, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	logDir := filepath.Join(t.TempDir(), "review-logs")
	oldExecuteReview := executeReview
	executeReview = func(context.Context, store.Config, ReviewOptions, *source.ReviewInput) (review.Result, error) {
		return review.Result{LogDir: logDir}, errors.New("injected review failure")
	}
	defer func() { executeReview = oldExecuteReview }()
	cfg := store.Config{Model: "fake", Repos: []store.RepoConfig{{Name: "o/r", Path: local}}}
	result, err := ReviewPR(context.Background(), Deps{Config: cfg, DB: db, GitHub: &gh.Client{BaseURL: ts.URL, HTTP: ts.Client()}}, PRRequest{Owner: "o", Repo: "r", Number: 7})
	if err == nil || !strings.Contains(err.Error(), "injected review failure") {
		t.Fatalf("error %v", err)
	}
	if result.Review.LogDir != logDir {
		t.Fatalf("partial review %#v", result.Review)
	}
	if result.Model != "fake" || result.ModelSource != "config" {
		t.Fatalf("partial model fields %#v", result)
	}
}
