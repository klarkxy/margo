package runner

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/store"
)

// setupMaxLinesRepo builds a PR whose review scope is two changed lines in
// app.txt plus a 400 line lockfile that the reviewer excludes.
func setupMaxLinesRepo(t *testing.T) (baseSHA, headSHA string) {
	t.Helper()
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	root := t.TempDir()
	remote := filepath.Join(root, "remote.git")
	seed := filepath.Join(root, "seed")
	if err := os.MkdirAll(remote, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(seed, 0o755); err != nil {
		t.Fatal(err)
	}
	runRunnerGit(t, remote, "init", "--bare")
	runRunnerGit(t, seed, "init")
	runRunnerGit(t, seed, "config", "user.email", "test@example.com")
	runRunnerGit(t, seed, "config", "user.name", "test")
	if err := os.WriteFile(filepath.Join(seed, "app.txt"), []byte("one\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runRunnerGit(t, seed, "add", "app.txt")
	runRunnerGit(t, seed, "commit", "-m", "base")
	baseSHA = runRunnerGit(t, seed, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(seed, "app.txt"), []byte("one\ntwo\nthree\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	lock := strings.Repeat("lock\n", 400)
	if err := os.WriteFile(filepath.Join(seed, "pnpm-lock.yaml"), []byte(lock), 0o600); err != nil {
		t.Fatal(err)
	}
	runRunnerGit(t, seed, "add", "-A")
	runRunnerGit(t, seed, "commit", "-m", "head")
	headSHA = runRunnerGit(t, seed, "rev-parse", "HEAD")
	runRunnerGit(t, seed, "remote", "add", "origin", remote)
	runRunnerGit(t, seed, "push", "origin", baseSHA+":refs/heads/main")
	runRunnerGit(t, seed, "push", "origin", headSHA+":refs/pull/7/head")
	oldCloneURL := repoCloneURL
	repoCloneURL = func(owner, repo string) string { return remote }
	t.Cleanup(func() { repoCloneURL = oldCloneURL })
	return baseSHA, headSHA
}

func TestPreparePRReviewSkipsOversizedPRWithoutModelCalls(t *testing.T) {
	baseSHA, headSHA := setupMaxLinesRepo(t)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/repos/o/r/pulls/7" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"number":7,"title":"title","body":"body","state":"open","draft":false,"html_url":"https://example.test/o/r/pull/7","user":{"login":"alice"},"head":{"sha":%q},"base":{"repo":{"full_name":"o/r"},"sha":%q,"ref":"main"}}`, headSHA, baseSHA)
	}))
	defer ts.Close()

	var reviews, streams atomic.Int32
	oldExecuteReview := executeReview
	executeReview = func(ctx context.Context, cfg store.Config, opts ReviewOptions, input *source.ReviewInput) (review.Result, error) {
		reviews.Add(1)
		streamer := &runnerRouteStreamer{handler: func(llm.Request) []llm.Event {
			streams.Add(1)
			return runnerTerminalEvents(`{"findings":[]}`)
		}}
		return review.Run(ctx, review.Options{Input: input, Client: streamer, Model: "fake", Plan: "groups", Language: cfg.Language})
	}
	defer func() { executeReview = oldExecuteReview }()

	cfg := store.Config{Model: "fake", Repos: []store.RepoConfig{{Name: "o/r"}}}
	deps := Deps{Config: cfg, Ledger: openBookLedger(t), GitHub: &gh.Client{BaseURL: ts.URL, HTTP: ts.Client()}}

	// Over the limit: skipped before any model call. The 400 line lockfile is
	// outside the review scope, so the scope is two lines.
	_, err := PreparePRReview(context.Background(), deps, PRRequest{Owner: "o", Repo: "r", Number: 7, MaxLines: 1})
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("err = %v, want ErrTooLarge", err)
	}
	if !strings.Contains(err.Error(), "2 lines, over the 1 line limit") {
		t.Fatalf("error text = %q", err.Error())
	}
	if reviews.Load() != 0 || streams.Load() != 0 {
		t.Fatalf("model client was used: reviews=%d streams=%d", reviews.Load(), streams.Load())
	}

	// Exactly at the limit: the review runs.
	res, err := PreparePRReview(context.Background(), deps, PRRequest{Owner: "o", Repo: "r", Number: 7, MaxLines: 2})
	if err != nil {
		t.Fatalf("equal to the limit must review: %v", err)
	}
	if reviews.Load() == 0 || streams.Load() == 0 {
		t.Fatalf("equal to the limit did not reach the model: reviews=%d streams=%d", reviews.Load(), streams.Load())
	}
	if res.Draft.HeadSHA != headSHA {
		t.Fatalf("draft head = %q, want %q", res.Draft.HeadSHA, headSHA)
	}

	// No limit: the review runs.
	if _, err := PreparePRReview(context.Background(), deps, PRRequest{Owner: "o", Repo: "r", Number: 7}); err != nil {
		t.Fatalf("unlimited review failed: %v", err)
	}
}
