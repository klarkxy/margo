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

func TestRebaseWithOnlyOversizedDeletionIsNotANoOp(t *testing.T) {
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	dir := t.TempDir()
	git := func(args ...string) string { return runRunnerGit(t, dir, args...) }
	git("init", "--quiet")
	write := func(path, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, path), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	commit := func(subject string) string {
		t.Helper()
		git("add", "-A")
		git("-c", "user.name=test", "-c", "user.email=test@example.test", "commit", "-m", subject)
		return git("rev-parse", "HEAD")
	}
	bulk := strings.Repeat("var _ = 1\n", 3000)
	write("legacy.go", "package legacy\n"+bulk)
	base := commit("base")
	write("feature.go", "package feature\n")
	feature := commit("feature")
	git("rm", "legacy.go")
	deleted := commit("remove legacy")
	for _, tc := range []struct {
		name, since           string
		changedBase, wantSkip bool
		previous              map[string]bool
	}{
		{"new deletion", feature, false, false, nil},
		{"same deletion after pure rebase", deleted, false, true, nil},
		{"previously included under old policy", deleted, false, false, map[string]bool{}},
		{"already reported size exclusion", deleted, false, true, map[string]bool{"legacy.go": true}},
		// The last review used a generated glob. Reapplying the current
		// globs to the old commit would show a size exclusion on both sides.
		{"deferred under former generated glob", deleted, false, false, postedSizeExclusions(store.Draft{
			AnchorSizeExcluded: draftSizeExclusions(&source.ReviewInput{DeferredSizePaths: []string{"legacy.go"}}, nil),
			Excluded:           []store.DraftExcluded{{Path: "legacy.go", Reason: diff.ExclusionGenerated}},
		})},
		{"different deletion of the same size", deleted, true, false, map[string]bool{"legacy.go": true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			git("checkout", "--detach", base)
			write("unrelated.go", "package unrelated\n")
			if tc.changedBase {
				write("legacy.go", "package other\n"+bulk)
			}
			newBase := commit("advance base")
			write("feature.go", "package feature\n")
			git("rm", "legacy.go")
			head := commit("rebased feature with deletion")
			git("update-ref", "refs/pull/7/head", head)
			input, cleanup, err := source.PreparePR(t.Context(), source.PROptions{
				RepoDir: dir, Remote: ".", PR: &source.PRRef{Owner: "o", Repo: "r", Number: 7},
				BaseSHA: newBase, HeadSHA: head, Since: tc.since, SinceMergeBase: base, SinceSizeExcluded: tc.previous,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer cleanup()
			if input.IncrementalReason == "" || input.Anchor == nil || !hasBlockingExclusion(input.Anchor) || len(input.Diff.Reviewed()) != 0 {
				t.Fatalf("not an exclusion-only incremental review: reason=%q diff=%+v", input.IncrementalReason, input.Diff)
			}
			if got := isNoOpIncremental(t.Context(), PRRequest{SkipNoOp: true}, input, nil, false); got != tc.wantSkip {
				t.Fatalf("skipped=%v, want %v, exclusions=%v", got, tc.wantSkip, input.Diff.Excluded())
			}
			excluded := input.Diff.Excluded()
			if tc.wantSkip {
				if len(excluded) != 0 {
					t.Fatalf("unchanged exclusion was reopened: %v", excluded)
				}
			} else if len(excluded) != 1 || excluded[0].Path != "legacy.go" || excluded[0].Deleted != 3001 || excluded[0].ExcludedReason != diff.ExclusionSizeLimit {
				t.Fatalf("missing size exclusion: %v", excluded)
			}
		})
	}
}

func TestPostedSizeExclusionReopensNewlyEligibleFile(t *testing.T) {
	// Under the old path-order rule, seven 2,800-line documents left only
	// 400 lines for z.go. The current selector gives z.go priority.
	local, base, _ := setupReviewPRRepo(t)
	remote := repoCloneURL("o", "r")
	git := func(args ...string) string { return runRunnerGit(t, local, args...) }
	write := func(path, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(local, path), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	commit := func(subject string) string {
		t.Helper()
		git("add", "-A")
		git("-c", "user.name=test", "-c", "user.email=test@example.test", "commit", "-m", subject)
		return git("rev-parse", "HEAD")
	}
	git("fetch", remote, "refs/heads/main")
	git("checkout", "--detach", base)
	for i := range 7 {
		write(fmt.Sprintf("doc%d.md", i), strings.Repeat("reference\n", 2800))
	}
	write("z.go", "package z\n"+strings.Repeat("var _ = 1\n", 499))
	posted := commit("original PR")
	runRunnerGit(t, remote, "fetch", local, posted+":refs/heads/previous")
	write("delta.go", "package delta\n")
	linear := commit("new push")
	git("checkout", "--detach", base)
	write("outside.go", "package outside\n")
	newBase := commit("advance base")
	git("-c", "user.name=test", "-c", "user.email=test@example.test", "cherry-pick", posted)
	rebased := git("rev-parse", "HEAD")
	runRunnerGit(t, remote, "fetch", local, newBase+":refs/heads/main")
	oldExec := executeReview
	t.Cleanup(func() { executeReview = oldExec })
	for _, tc := range []struct {
		name, tip, head, excludedPath string
		wantFull                      bool
	}{
		{"linear", base, linear, "z.go", true},
		{"pure rebase", newBase, rebased, "z.go", true},
		{"still excluded", base, linear, "doc6.md", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runRunnerGit(t, remote, "fetch", local, "+"+tc.head+":refs/pull/7/head")
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/repos/o/r/pulls/7" {
					http.NotFound(w, r)
					return
				}
				fmt.Fprintf(w, `{"number":7,"state":"open","title":"Feature","html_url":"https://example.test/o/r/pull/7","user":{"login":"alice"},"head":{"sha":%q},"base":{"repo":{"full_name":"o/r"},"sha":%q,"ref":"main"}}`, tc.head, tc.tip)
			}))
			defer server.Close()
			book := openBookLedger(t)
			baseline := store.Draft{Owner: "o", Repo: "r", Number: 7, BaseSHA: base, HeadSHA: posted, Model: "fake",
				Excluded: []store.DraftExcluded{{Path: tc.excludedPath, Reason: diff.ExclusionSizeLimit}}}
			if err := book.SaveDraft(&baseline); err != nil {
				t.Fatal(err)
			}
			if err := book.MarkDraftPosted(baseline.ID, store.PostRecord{ReviewID: 1, PostedAt: time.Now()}); err != nil {
				t.Fatal(err)
			}
			var captured *source.ReviewInput
			executeReview = func(_ context.Context, _ store.Config, _ ReviewOptions, input *source.ReviewInput) (review.Result, error) {
				captured = input
				return review.Result{}, nil
			}
			deps := Deps{Config: store.Config{Model: "fake", Language: "en", Repos: []store.RepoConfig{{Name: "o/r"}}}, Ledger: book, GitHub: &gh.Client{BaseURL: server.URL, HTTP: server.Client()}}
			res, err := PreparePRReview(t.Context(), deps, PRRequest{Owner: "o", Repo: "r", Number: 7, SkipNoOp: true})
			if err != nil || res.SkippedNoOp || captured == nil {
				t.Fatalf("skipped=%t err=%v", res.SkippedNoOp, err)
			}
			full := captured.Anchor == nil && captured.Since == "" && captured.Base == tc.tip && strings.Contains(captured.FullReason, "size")
			if full != tc.wantFull {
				t.Fatalf("wrong scope: since=%q full=%q", captured.Since, captured.FullReason)
			}
			found := false
			for _, file := range captured.Diff.Reviewed() {
				if file.Path == "z.go" && file.Added == 500 {
					found = true
				}
			}
			if found != tc.wantFull {
				t.Fatalf("reviewed full z.go patch=%t want %t", found, tc.wantFull)
			}
			if !tc.wantFull && (captured.Since != posted || captured.Anchor == nil) {
				t.Fatal("unchanged size exclusion forced a full review")
			}
		})
	}
}
