package runner

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func e2eRun(t *testing.T, dir, name string, args ...string) string {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v: %s: %v", name, args, out, err)
	}
	return strings.TrimSpace(string(out))
}

func TestE2EIncrementalReview(t *testing.T) {
	targetRepo := strings.TrimSpace(os.Getenv("MARGO_E2E_REPO"))
	owner, repo, ok := strings.Cut(targetRepo, "/")
	if !ok || owner == "" || repo == "" || strings.Contains(repo, "/") || os.Getenv("MARGO_E2E_MODEL") == "" {
		t.Skip("set MARGO_E2E_REPO=<owner/test-repo> and MARGO_E2E_MODEL")
	}
	ctx := context.Background()
	restoreCache := store.SetCacheDirForTest(t.TempDir())
	defer restoreCache()
	cfg, err := store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	clone := filepath.Join(root, repo)
	e2eRun(t, root, "git", "clone", "https://github.com/"+targetRepo, clone)
	branch := "margo-e2e-" + strconv.FormatInt(time.Now().Unix(), 10)
	e2eRun(t, clone, "git", "checkout", "-b", branch)
	bug := `package e2e

func FirstPositive(values []int) int {
	return values[0]
}
`
	if err := os.WriteFile(filepath.Join(clone, "margo_e2e_bug.go"), []byte(bug), 0o600); err != nil {
		t.Fatal(err)
	}
	e2eRun(t, clone, "git", "add", "margo_e2e_bug.go")
	e2eRun(t, clone, "git", "-c", "user.name=margo-e2e", "-c", "user.email=margo-e2e@example.invalid", "commit", "-m", "add obvious empty slice bug")
	head1 := e2eRun(t, clone, "git", "rev-parse", "HEAD")
	e2eRun(t, clone, "git", "push", "-u", "origin", branch)
	defaultBranch := e2eRun(t, clone, "gh", "repo", "view", targetRepo, "--json", "defaultBranchRef", "-q", ".defaultBranchRef.name")
	out := e2eRun(t, clone, "gh", "pr", "create", "--repo", targetRepo, "--head", branch, "--base", defaultBranch, "--title", "margo e2e "+branch, "--body", "automated margo end-to-end test")
	t.Logf("PR: %s", out)
	number := 0
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if strings.Contains(line, "/pull/") {
			part := line[strings.LastIndex(line, "/pull/")+6:]
			number, _ = strconv.Atoi(strings.TrimSuffix(strings.TrimSpace(part), "/"))
		}
	}
	if number == 0 {
		view := e2eRun(t, clone, "gh", "pr", "view", branch, "--repo", targetRepo, "--json", "number", "--jq", ".number")
		number, _ = strconv.Atoi(view)
	}
	if number == 0 {
		t.Fatal("could not determine PR number")
	}
	t.Cleanup(func() {
		cmd := exec.Command("gh", "pr", "close", strconv.Itoa(number), "--repo", targetRepo, "--delete-branch")
		cmd.Dir = clone
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Logf("cleanup: %s: %v", out, err)
		}
	})
	cfg.Repos = append(cfg.Repos, store.RepoConfig{Name: targetRepo})
	st, err := state.Open(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	db, err := state.OpenBook(st, nil)
	if err != nil {
		t.Fatal(err)
	}
	model := os.Getenv("MARGO_E2E_MODEL")
	deps := Deps{Config: cfg, Ledger: db, Stderr: os.Stderr}
	first, err := reviewPRForTest(ctx, deps, PRRequest{Owner: owner, Repo: repo, Number: number, Model: model})
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Draft.Findings) == 0 {
		t.Fatalf("first review found no findings; logs %s", first.Review.LogDir)
	}
	post1, err := Post(ctx, deps, first.Draft.ID, nil, func(store.Draft, string) bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("first review: %s", post1.HTMLURL)
	rows, err := db.PRFindings(targetRepo, number)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, row := range rows {
		if row.CommentID != 0 {
			found = true
		}
	}
	if !found {
		t.Fatal("pr_findings has no nonzero comment id")
	}
	fix := `package e2e

func FirstPositive(values []int) int {
	if len(values) == 0 {
		return 0
	}
	return values[0]
}
`
	if err := os.WriteFile(filepath.Join(clone, "margo_e2e_bug.go"), []byte(fix), 0o600); err != nil {
		t.Fatal(err)
	}
	e2eRun(t, clone, "git", "add", "margo_e2e_bug.go")
	e2eRun(t, clone, "git", "-c", "user.name=margo-e2e", "-c", "user.email=margo-e2e@example.invalid", "commit", "-m", "fix empty slice bug")
	head2 := e2eRun(t, clone, "git", "rev-parse", "HEAD")
	e2eRun(t, clone, "git", "push", "origin", branch)
	client, err := gh.NewClient(ctx)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(60 * time.Second)
	for {
		pr, err := client.GetPR(ctx, owner, repo, number)
		if err != nil {
			t.Fatal(err)
		}
		if strings.EqualFold(pr.HeadSHA, head2) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("GitHub head still %s, want %s", pr.HeadSHA, head2)
		}
		time.Sleep(2 * time.Second)
	}
	second, err := reviewPRForTest(ctx, deps, PRRequest{Owner: owner, Repo: repo, Number: number, Model: model})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.EqualFold(second.Draft.Since, head1) {
		t.Fatalf("since %q want %q", second.Draft.Since, head1)
	}
	resolved := false
	for _, r := range second.Draft.Rechecks {
		if r.Status == finding.RecheckResolved {
			resolved = true
		}
	}
	if !resolved {
		t.Fatalf("no resolved recheck; logs %s", second.Review.LogDir)
	}
	post2, err := Post(ctx, deps, second.Draft.ID, nil, func(store.Draft, string) bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("second review: %s", post2.HTMLURL)
	if len(post2.Warnings) != 0 {
		t.Fatalf("post warnings %#v", post2.Warnings)
	}
	comments, err := client.ListPullComments(ctx, owner, repo, number)
	if err != nil {
		t.Fatal(err)
	}
	seen := false
	for _, c := range comments {
		if strings.HasPrefix(strings.TrimSpace(c.Body), `<!-- margo {"resolved":`) {
			seen = true
		}
	}
	if !seen {
		t.Fatal("resolved thread reply not found")
	}
	fmt.Println("e2e complete")
}
