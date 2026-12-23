package runner

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/followup"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/sink"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func TestPreparePRReviewShortCircuitsZeroNetDiff(t *testing.T) {
	local, base0, head := setupReviewPRRepo(t)
	remote := repoCloneURL("o", "r")

	// Squash-merge the same change onto main so merging head into baseTip has zero net diff.
	runRunnerGit(t, local, "fetch", remote, "refs/heads/main", "refs/pull/7/head")
	runRunnerGit(t, local, "checkout", "-B", "main", base0)
	if err := os.WriteFile(filepath.Join(local, "x.go"), []byte("package x\n\nfunc F() int { return 1 }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Copy exact file state from head onto main.
	content := runRunnerGit(t, local, "show", head+":x.go")
	if err := os.WriteFile(filepath.Join(local, "x.go"), []byte(content+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runRunnerGit(t, local, "add", "x.go")
	runRunnerGit(t, local, "-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "-m", "squash merge")
	baseTip := runRunnerGit(t, local, "rev-parse", "HEAD")
	runRunnerGit(t, local, "push", remote, "main:refs/heads/main")
	if baseTip == base0 {
		t.Fatal("expected baseTip to advance past base0")
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/r/pulls/7":
			fmt.Fprintf(w, `{"number":7,"state":"open","title":"Dup PR","html_url":"https://example.test/o/r/pull/7","user":{"login":"alice"},"head":{"sha":%q},"base":{"repo":{"full_name":"o/r"},"sha":%q,"ref":"main"}}`, head, baseTip)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	oldExec := executeReview
	defer func() { executeReview = oldExec }()
	calls := 0
	executeReview = func(context.Context, store.Config, ReviewOptions, *source.ReviewInput) (review.Result, error) {
		calls++
		return review.Result{}, nil
	}

	deps := Deps{
		Config: store.Config{Model: "fake", Language: "en", Repos: []store.RepoConfig{{Name: "o/r"}}},
		Ledger: openBookLedger(t),
		GitHub: &gh.Client{BaseURL: server.URL, HTTP: server.Client()},
	}
	res, err := PreparePRReview(context.Background(), deps, PRRequest{Owner: "o", Repo: "r", Number: 7})
	if err != nil {
		t.Fatal(err)
	}
	if calls != 0 {
		t.Fatalf("executeReview called %d times, want 0 (short-circuit)", calls)
	}
	if res.SkippedNoOp {
		t.Fatal("zero net diff should emit deterministic needs-decision draft, not SkippedNoOp")
	}
	if res.Draft.HeadSHA != head || res.Draft.Assessment == nil || res.Draft.Assessment.Verdict != sink.VerdictNeedsDecision {
		t.Fatalf("draft = %+v", res.Draft)
	}
	if got := sink.Verdict(res.Draft, nil); got != sink.VerdictNeedsDecision {
		t.Fatalf("sink.Verdict = %q, want %q", got, sink.VerdictNeedsDecision)
	}
	if res.Draft.IsIncomplete() {
		t.Fatal("zero-net-diff draft must not be marked incomplete")
	}
	if len(res.Draft.Warnings) == 0 || !strings.Contains(res.Draft.Warnings[0], "Zero net diff") {
		t.Fatalf("warnings = %v, want zero net diff warning", res.Draft.Warnings)
	}
}

func TestPreparePRReviewSkipsNoOpIncrementalWatchRun(t *testing.T) {
	local, base0, h1 := setupReviewPRRepo(t)
	remote := repoCloneURL("o", "r")

	// Advance main with an unrelated file, then merge main into the PR branch -> h2.
	runRunnerGit(t, local, "fetch", remote, "refs/heads/main", "refs/pull/7/head")
	runRunnerGit(t, local, "checkout", "-B", "main", base0)
	if err := os.WriteFile(filepath.Join(local, "unrelated.txt"), []byte("main update\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runRunnerGit(t, local, "add", "unrelated.txt")
	runRunnerGit(t, local, "-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "-m", "main update")
	baseTip := runRunnerGit(t, local, "rev-parse", "HEAD")
	runRunnerGit(t, local, "push", remote, "main:refs/heads/main")

	runRunnerGit(t, local, "checkout", "-b", "pr-merged", h1)
	runRunnerGit(t, local, "-c", "user.name=test", "-c", "user.email=test@example.com", "merge", "--no-edit", "main")
	h2 := runRunnerGit(t, local, "rev-parse", "HEAD")
	runRunnerGit(t, local, "push", remote, h2+":refs/pull/7/head")

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/r/pulls/7":
			fmt.Fprintf(w, `{"number":7,"state":"open","title":"Feature","html_url":"https://example.test/o/r/pull/7","user":{"login":"alice"},"head":{"sha":%q},"base":{"repo":{"full_name":"o/r"},"sha":%q,"ref":"main"}}`, h2, baseTip)
		case "/repos/o/r/pulls/7/comments":
			_, _ = w.Write([]byte(`[]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	book := openBookLedger(t)
	baseline := store.Draft{Owner: "o", Repo: "r", Number: 7, BaseSHA: base0, HeadSHA: h1, Model: "fake"}
	if err := book.SaveDraft(&baseline); err != nil {
		t.Fatal(err)
	}
	if err := book.MarkDraftPosted(baseline.ID, store.PostRecord{ReviewID: 1, PostedAt: time.Now(), Verdict: sink.VerdictApproved}); err != nil {
		t.Fatal(err)
	}

	oldExec := executeReview
	defer func() { executeReview = oldExec }()
	calls := 0
	executeReview = func(context.Context, store.Config, ReviewOptions, *source.ReviewInput) (review.Result, error) {
		calls++
		return review.Result{}, nil
	}

	deps := Deps{
		Config: store.Config{Model: "fake", Language: "en", Repos: []store.RepoConfig{{Name: "o/r"}}},
		Ledger: book,
		GitHub: &gh.Client{BaseURL: server.URL, HTTP: server.Client()},
	}

	// 1. Watch run (SkipNoOp: true) with 0 changed PR files and 0 open priors -> skipped!
	res, err := PreparePRReview(context.Background(), deps, PRRequest{Owner: "o", Repo: "r", Number: 7, SkipNoOp: true})
	if err != nil {
		t.Fatal(err)
	}
	if !res.SkippedNoOp || calls != 0 || res.Draft.HeadSHA != "" {
		t.Fatalf("watch no-op = (skipped=%v calls=%d draftHead=%q), want (true, 0, empty)", res.SkippedNoOp, calls, res.Draft.HeadSHA)
	}

	// 2. Manual run (SkipNoOp: false) -> still executes and returns a draft!
	res, err = PreparePRReview(context.Background(), deps, PRRequest{Owner: "o", Repo: "r", Number: 7, SkipNoOp: false})
	if err != nil {
		t.Fatal(err)
	}
	if res.SkippedNoOp || calls != 1 || res.Draft.HeadSHA != h2 {
		t.Fatalf("manual run = (skipped=%v calls=%d draftHead=%q), want (false, 1, %q)", res.SkippedNoOp, calls, res.Draft.HeadSHA, h2)
	}

	// 3. Open prior finding on UNTOUCHED file (x.go did not change between h1 and h2) with 0 replies -> still skipped!
	f := postTestFinding()
	f.Path = "x.go"
	f.Evidence = nil
	row := store.PRFinding{Repo: "o/r", Number: 7, Finding: f, CommentID: 42, PostedDraftID: baseline.ID, Status: store.PRFindingOpen, LastCheckedHead: h1}
	if err := book.UpsertPRFindings([]store.PRFinding{row}); err != nil {
		t.Fatal(err)
	}
	calls = 0
	res, err = PreparePRReview(context.Background(), deps, PRRequest{Owner: "o", Repo: "r", Number: 7, SkipNoOp: true})
	if err != nil {
		t.Fatal(err)
	}
	if !res.SkippedNoOp || calls != 0 {
		t.Fatalf("untouched prior finding = (skipped=%v calls=%d), want (true, 0)", res.SkippedNoOp, calls)
	}

	// 4. Pending /margo recheck trigger on that finding MUST NOT be skipped!
	q := followup.Recheck{
		PR:        state.NewPRKey("o", "r", 7),
		Head:      h2,
		DraftID:   baseline.ID,
		RootID:    42,
		FindingID: f.ID,
		Triggers:  []followup.Trigger{{CommentID: 99, Body: "/margo recheck"}},
	}
	calls = 0
	res, err = PreparePRReview(context.Background(), deps, PRRequest{Owner: "o", Repo: "r", Number: 7, SkipNoOp: true, Pending: []followup.Recheck{q}})
	if err != nil {
		t.Fatal(err)
	}
	if res.SkippedNoOp || calls != 1 {
		t.Fatalf("pending recheck = (skipped=%v calls=%d), want (false, 1)", res.SkippedNoOp, calls)
	}

	// 5. Open prior finding referencing evidence file touched by main merge (unrelated.txt) MUST run recheck!
	row.Finding.Evidence = []finding.Ref{{Path: "unrelated.txt", StartLine: 1, EndLine: 1, Note: "caller"}}
	if err := book.UpsertPRFindings([]store.PRFinding{row}); err != nil {
		t.Fatal(err)
	}
	calls = 0
	res, err = PreparePRReview(context.Background(), deps, PRRequest{Owner: "o", Repo: "r", Number: 7, SkipNoOp: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.SkippedNoOp || calls != 1 {
		t.Fatalf("touched evidence file = (skipped=%v calls=%d), want (false, 1)", res.SkippedNoOp, calls)
	}

	// 6. Conflicting branch MUST NOT be skipped as no-op even with 0 changed PR files.
	conflictInput := &source.ReviewInput{
		Since:       h1,
		Anchor:      &diff.Set{},
		Diff:        &diff.Set{},
		MergeStatus: source.MergeStatusConflict,
	}
	if isNoOpIncremental(context.Background(), PRRequest{SkipNoOp: true}, conflictInput, nil, false) {
		t.Fatal("conflicting PR must not be skipped as no-op incremental")
	}
	// 7. Failed pull-comment read with open prior findings MUST NOT skip as no-op.
	cleanIncremental := &source.ReviewInput{
		Since:  h1,
		Anchor: &diff.Set{},
		Diff:   &diff.Set{},
	}
	if isNoOpIncremental(context.Background(), PRRequest{SkipNoOp: true}, cleanIncremental, []source.PriorFinding{{Finding: f}}, true) {
		t.Fatal("failed discussion read with open prior findings must not skip as no-op")
	}
}

func TestPreparePRReviewPassesBaseRefAndGeneratedGlobsAndDetectsConflict(t *testing.T) {
	local, base0, head := setupReviewPRRepo(t)
	remote := repoCloneURL("o", "r")

	// Add a custom bundle file on the PR head so GeneratedGlobs plumbing is exercised end-to-end.
	runRunnerGit(t, local, "fetch", remote, "refs/heads/main", "refs/pull/7/head")
	runRunnerGit(t, local, "checkout", "-B", "pr-head", head)
	if err := os.MkdirAll(filepath.Join(local, "ds-bot"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(local, "ds-bot", "client.js"), []byte("console.log('bundle');\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runRunnerGit(t, local, "add", "ds-bot/client.js")
	runRunnerGit(t, local, "-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "-m", "add bundle")
	head = runRunnerGit(t, local, "rev-parse", "HEAD")
	runRunnerGit(t, local, "push", remote, head+":refs/pull/7/head")

	// Edit the same file on main to produce a real merge conflict.
	runRunnerGit(t, local, "checkout", "-B", "main", base0)
	if err := os.WriteFile(filepath.Join(local, "x.go"), []byte("package x\n\nfunc F() int { return 999 }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runRunnerGit(t, local, "add", "x.go")
	runRunnerGit(t, local, "-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "-m", "conflicting main edit")
	baseTip := runRunnerGit(t, local, "rev-parse", "HEAD")
	runRunnerGit(t, local, "push", remote, "main:refs/heads/main")

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/r/pulls/7":
			fmt.Fprintf(w, `{"number":7,"state":"open","title":"Conflict PR","mergeable":false,"mergeable_state":"dirty","html_url":"https://example.test/o/r/pull/7","user":{"login":"alice"},"head":{"sha":%q},"base":{"repo":{"full_name":"o/r"},"sha":%q,"ref":"main"}}`, head, baseTip)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	oldExec := executeReview
	defer func() { executeReview = oldExec }()
	var gotInput *source.ReviewInput
	executeReview = func(_ context.Context, _ store.Config, _ ReviewOptions, in *source.ReviewInput) (review.Result, error) {
		gotInput = in
		return review.Result{
			Assessment: &finding.Assessment{Verdict: sink.VerdictNeedsDecision, Summary: "conflict"},
			Warnings:   []string{"Merge conflict detected"},
		}, nil
	}

	deps := Deps{
		Config: store.Config{
			Model:    "fake",
			Language: "en",
			Repos:    []store.RepoConfig{{Name: "o/r", GeneratedGlobs: []string{"ds-bot/client.js"}}},
		},
		Ledger: openBookLedger(t),
		GitHub: &gh.Client{BaseURL: server.URL, HTTP: server.Client()},
	}
	res, err := PreparePRReview(context.Background(), deps, PRRequest{Owner: "o", Repo: "r", Number: 7})
	if err != nil {
		t.Fatal(err)
	}
	if gotInput == nil {
		t.Fatal("executeReview was not called")
	}
	if gotInput.BaseRef != "main" || gotInput.BaseTip != baseTip || gotInput.BehindBase != 1 {
		t.Fatalf("input base metadata = (ref=%q tip=%q behind=%d), want (main, %q, 1)", gotInput.BaseRef, gotInput.BaseTip, gotInput.BehindBase, baseTip)
	}
	if gotInput.MergeStatus != source.MergeStatusConflict {
		t.Fatalf("MergeStatus = %q, want %q", gotInput.MergeStatus, source.MergeStatusConflict)
	}
	foundGenerated := false
	for _, f := range gotInput.Diff.Excluded() {
		if f.Path == "ds-bot/client.js" && f.ExcludedReason == diff.ExclusionGenerated {
			foundGenerated = true
		}
	}
	if !foundGenerated {
		t.Fatalf("expected ds-bot/client.js excluded via GeneratedGlobs, got %+v", gotInput.Diff.Excluded())
	}
	if got := sink.Verdict(res.Draft, nil); got != sink.VerdictNeedsDecision {
		t.Fatalf("sink.Verdict = %q, want %q", got, sink.VerdictNeedsDecision)
	}
}
