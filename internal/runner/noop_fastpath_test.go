package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/sink"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/store"
)

func testSHA(ch byte) string {
	return strings.Repeat(string(ch), 40)
}

func boolPtr(v bool) *bool { return &v }

type fakeCompareResponse struct {
	Status       string `json:"status"`
	AheadBy      int    `json:"ahead_by"`
	BehindBy     int    `json:"behind_by"`
	TotalCommits int    `json:"total_commits"`
	BaseCommit   struct {
		SHA string `json:"sha"`
	} `json:"base_commit"`
	MergeBaseCommit struct {
		SHA string `json:"sha"`
	} `json:"merge_base_commit"`
	Files []gh.CompareFile `json:"files"`
}

func makeCompareResponse(status, baseSHA, mergeBaseSHA string, aheadBy, behindBy int, files []gh.CompareFile) fakeCompareResponse {
	if files == nil {
		files = []gh.CompareFile{}
	}
	r := fakeCompareResponse{
		Status:       status,
		AheadBy:      aheadBy,
		BehindBy:     behindBy,
		TotalCommits: aheadBy,
		Files:        files,
	}
	r.BaseCommit.SHA = baseSHA
	r.MergeBaseCommit.SHA = mergeBaseSHA
	return r
}

func TestIsFastNoOpSyncCases(t *testing.T) {
	b0 := testSHA('1')
	b1 := testSHA('2')
	b2 := testSHA('3')
	h1 := testSHA('a')
	h2 := testSHA('b')
	blob1 := testSHA('c')
	blob2 := testSHA('d')
	patch1 := "@@ -1,3 +1,4 @@\n package app\n+// feature\n func Run() {}"
	patchShifted := "@@ -10,3 +10,4 @@\n package app\n+// feature\n func Run() {}"
	prFile := gh.CompareFile{
		SHA:       blob1,
		Filename:  "app.go",
		Status:    "modified",
		Additions: 1,
		Deletions: 0,
		Changes:   1,
		Patch:     patch1,
	}
	unrelatedFile := gh.CompareFile{
		SHA:       blob2,
		Filename:  "docs/readme.md",
		Status:    "modified",
		Additions: 2,
		Deletions: 0,
		Changes:   2,
		Patch:     "@@ -1 +1,3 @@\n # doc\n+a\n+b",
	}

	newClient := func(t *testing.T, routes map[string]fakeCompareResponse, failPath string) *gh.Client {
		t.Helper()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if failPath != "" && r.URL.Path == failPath {
				http.Error(w, "boom", http.StatusInternalServerError)
				return
			}
			resp, ok := routes[r.URL.Path]
			if !ok {
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(resp)
		}))
		t.Cleanup(srv.Close)
		return &gh.Client{BaseURL: srv.URL, HTTP: srv.Client()}
	}

	comparePath := func(base, head string) string {
		return "/repos/acme/app/compare/" + base + "..." + head
	}

	basePR := gh.PR{
		BaseRepo:       "acme/app",
		Number:         12,
		State:          "open",
		BaseSHA:        b1,
		HeadSHA:        h2,
		Mergeable:      boolPtr(true),
		MergeableState: "clean",
	}
	baseDraft := store.Draft{
		Owner:   "acme",
		Repo:    "app",
		Number:  12,
		BaseSHA: b0,
		HeadSHA: h1,
	}

	t.Run("pure merge sync succeeds", func(t *testing.T) {
		client := newClient(t, map[string]fakeCompareResponse{
			comparePath(b1, h2): makeCompareResponse("ahead", b1, b1, 2, 0, []gh.CompareFile{prFile}),
			comparePath(b0, h1): makeCompareResponse("ahead", b0, b0, 1, 0, []gh.CompareFile{prFile}),
			comparePath(h1, h2): makeCompareResponse("ahead", h1, h1, 1, 0, []gh.CompareFile{unrelatedFile}),
			comparePath(b0, b1): makeCompareResponse("ahead", b0, b0, 1, 0, []gh.CompareFile{unrelatedFile}),
		}, "")
		if !IsFastNoOpSync(t.Context(), client, "acme", "app", basePR, baseDraft) {
			t.Fatal("expected pure merge sync to fast-skip")
		}
	})

	t.Run("empty commit on same base succeeds without base delta call", func(t *testing.T) {
		sameBasePR := basePR
		sameBasePR.BaseSHA = b0
		client := newClient(t, map[string]fakeCompareResponse{
			comparePath(b0, h2): makeCompareResponse("ahead", b0, b0, 2, 0, []gh.CompareFile{prFile}),
			comparePath(b0, h1): makeCompareResponse("ahead", b0, b0, 1, 0, []gh.CompareFile{prFile}),
			comparePath(h1, h2): makeCompareResponse("ahead", h1, h1, 1, 0, []gh.CompareFile{}),
		}, "")
		if !IsFastNoOpSync(t.Context(), client, "acme", "app", sameBasePR, baseDraft) {
			t.Fatal("expected empty commit on same base to fast-skip")
		}
	})

	t.Run("merge sync after incremental baseline with clean delta succeeds", func(t *testing.T) {
		incDraft := baseDraft
		incDraft.Since = testSHA('9')
		incDraft.AnchorSizeExcluded = []string{}
		client := newClient(t, map[string]fakeCompareResponse{
			comparePath(b1, h2): makeCompareResponse("ahead", b1, b1, 2, 0, []gh.CompareFile{prFile}),
			comparePath(b0, h1): makeCompareResponse("ahead", b0, b0, 1, 0, []gh.CompareFile{prFile}),
			comparePath(h1, h2): makeCompareResponse("ahead", h1, h1, 1, 0, []gh.CompareFile{unrelatedFile}),
			comparePath(b0, b1): makeCompareResponse("ahead", b0, b0, 1, 0, []gh.CompareFile{unrelatedFile}),
		}, "")
		if !IsFastNoOpSync(t.Context(), client, "acme", "app", basePR, incDraft) {
			t.Fatal("expected incremental baseline with clean merge delta to fast-skip")
		}
	})

	t.Run("diverged rebase falls back so Git verifies file modes", func(t *testing.T) {
		client := newClient(t, map[string]fakeCompareResponse{
			comparePath(b1, h2): makeCompareResponse("ahead", b1, b1, 1, 0, []gh.CompareFile{prFile}),
			comparePath(b0, h1): makeCompareResponse("ahead", b0, b0, 1, 0, []gh.CompareFile{prFile}),
			comparePath(h1, h2): makeCompareResponse("diverged", h1, b0, 2, 1, []gh.CompareFile{prFile, unrelatedFile}),
			comparePath(b0, b1): makeCompareResponse("ahead", b0, b0, 1, 0, []gh.CompareFile{unrelatedFile}),
		}, "")
		if IsFastNoOpSync(t.Context(), client, "acme", "app", basePR, baseDraft) {
			t.Fatal("diverged rebase must fall back to git for mode verification")
		}
	})

	t.Run("base branch mode change on PR file falls back", func(t *testing.T) {
		baseModeChange := gh.CompareFile{
			SHA:      blob1,
			Filename: "app.go",
			Status:   "modified",
		}
		client := newClient(t, map[string]fakeCompareResponse{
			comparePath(b1, h2): makeCompareResponse("ahead", b1, b1, 2, 0, []gh.CompareFile{prFile}),
			comparePath(b0, h1): makeCompareResponse("ahead", b0, b0, 1, 0, []gh.CompareFile{prFile}),
			comparePath(h1, h2): makeCompareResponse("ahead", h1, h1, 1, 0, []gh.CompareFile{unrelatedFile}),
			comparePath(b0, b1): makeCompareResponse("ahead", b0, b0, 1, 0, []gh.CompareFile{baseModeChange}),
		}, "")
		if IsFastNoOpSync(t.Context(), client, "acme", "app", basePR, baseDraft) {
			t.Fatal("base-branch touch on PR file (e.g. mode change) must fall back")
		}
	})

	t.Run("behind base falls back so Git merge-tree verifies criss-cross and zero-net-diff", func(t *testing.T) {
		behindPR := basePR
		behindPR.BaseSHA = b2
		client := newClient(t, map[string]fakeCompareResponse{
			comparePath(b2, h2): makeCompareResponse("diverged", b2, b1, 2, 1, []gh.CompareFile{prFile}),
			comparePath(b0, h1): makeCompareResponse("ahead", b0, b0, 1, 0, []gh.CompareFile{prFile}),
			comparePath(h1, h2): makeCompareResponse("ahead", h1, h1, 1, 0, []gh.CompareFile{unrelatedFile}),
			comparePath(b0, b2): makeCompareResponse("ahead", b0, b0, 2, 0, []gh.CompareFile{unrelatedFile}),
		}, "")
		if IsFastNoOpSync(t.Context(), client, "acme", "app", behindPR, baseDraft) {
			t.Fatal("behind-base PR must fall back to git merge-tree")
		}
	})

	t.Run("zero net diff must never fast-skip", func(t *testing.T) {
		client := newClient(t, map[string]fakeCompareResponse{
			comparePath(b1, h2): makeCompareResponse("identical", b1, b1, 0, 0, []gh.CompareFile{}),
			comparePath(b0, h1): makeCompareResponse("ahead", b0, b0, 1, 0, []gh.CompareFile{prFile}),
		}, "")
		if IsFastNoOpSync(t.Context(), client, "acme", "app", basePR, baseDraft) {
			t.Fatal("zero net diff must fall back to zeroNetDiffReviewResult")
		}
	})

	t.Run("merge conflict must never fast-skip", func(t *testing.T) {
		dirtyPR := basePR
		dirtyPR.Mergeable = boolPtr(false)
		dirtyPR.MergeableState = "dirty"
		client := newClient(t, map[string]fakeCompareResponse{
			comparePath(b1, h2): makeCompareResponse("ahead", b1, b1, 2, 0, []gh.CompareFile{prFile}),
			comparePath(b0, h1): makeCompareResponse("ahead", b0, b0, 1, 0, []gh.CompareFile{prFile}),
			comparePath(h1, h2): makeCompareResponse("ahead", h1, h1, 1, 0, []gh.CompareFile{unrelatedFile}),
			comparePath(b0, b1): makeCompareResponse("ahead", b0, b0, 1, 0, []gh.CompareFile{unrelatedFile}),
		}, "")
		if IsFastNoOpSync(t.Context(), client, "acme", "app", dirtyPR, baseDraft) {
			t.Fatal("conflicting PR must not fast-skip")
		}
	})

	t.Run("changed patch or shifted hunk falls back", func(t *testing.T) {
		shifted := prFile
		shifted.Patch = patchShifted
		client := newClient(t, map[string]fakeCompareResponse{
			comparePath(b1, h2): makeCompareResponse("ahead", b1, b1, 2, 0, []gh.CompareFile{shifted}),
			comparePath(b0, h1): makeCompareResponse("ahead", b0, b0, 1, 0, []gh.CompareFile{prFile}),
			comparePath(h1, h2): makeCompareResponse("ahead", h1, h1, 1, 0, []gh.CompareFile{unrelatedFile}),
			comparePath(b0, b1): makeCompareResponse("ahead", b0, b0, 1, 0, []gh.CompareFile{unrelatedFile}),
		}, "")
		if IsFastNoOpSync(t.Context(), client, "acme", "app", basePR, baseDraft) {
			t.Fatal("shifted hunk must fall back to git interdiff")
		}
	})

	t.Run("missing patch (binary or oversized) falls back", func(t *testing.T) {
		binary := prFile
		binary.Patch = ""
		client := newClient(t, map[string]fakeCompareResponse{
			comparePath(b1, h2): makeCompareResponse("ahead", b1, b1, 2, 0, []gh.CompareFile{binary}),
			comparePath(b0, h1): makeCompareResponse("ahead", b0, b0, 1, 0, []gh.CompareFile{binary}),
			comparePath(h1, h2): makeCompareResponse("ahead", h1, h1, 1, 0, []gh.CompareFile{unrelatedFile}),
			comparePath(b0, b1): makeCompareResponse("ahead", b0, b0, 1, 0, []gh.CompareFile{unrelatedFile}),
		}, "")
		if IsFastNoOpSync(t.Context(), client, "acme", "app", basePR, baseDraft) {
			t.Fatal("file lacking patch must fall back")
		}
	})

	t.Run("truncated compare at 300 files falls back", func(t *testing.T) {
		files := make([]gh.CompareFile, fastNoOpMaxCompareFiles)
		for i := range files {
			files[i] = gh.CompareFile{
				SHA:       blob1,
				Filename:  fmt.Sprintf("f%03d.go", i),
				Status:    "modified",
				Additions: 1,
				Deletions: 0,
				Changes:   1,
				Patch:     patch1,
			}
		}
		client := newClient(t, map[string]fakeCompareResponse{
			comparePath(b1, h2): makeCompareResponse("ahead", b1, b1, 2, 0, files),
			comparePath(b0, h1): makeCompareResponse("ahead", b0, b0, 1, 0, files),
			comparePath(h1, h2): makeCompareResponse("ahead", h1, h1, 1, 0, []gh.CompareFile{unrelatedFile}),
			comparePath(b0, b1): makeCompareResponse("ahead", b0, b0, 1, 0, []gh.CompareFile{unrelatedFile}),
		}, "")
		if IsFastNoOpSync(t.Context(), client, "acme", "app", basePR, baseDraft) {
			t.Fatal("300-file truncated compare must fall back")
		}
	})

	t.Run("truncated head delta at 300 files falls back", func(t *testing.T) {
		deltaFiles := make([]gh.CompareFile, fastNoOpMaxCompareFiles)
		for i := range deltaFiles {
			deltaFiles[i] = gh.CompareFile{
				SHA:       blob2,
				Filename:  fmt.Sprintf("other/f%03d.go", i),
				Status:    "modified",
				Additions: 1,
				Changes:   1,
				Patch:     patch1,
			}
		}
		client := newClient(t, map[string]fakeCompareResponse{
			comparePath(b1, h2): makeCompareResponse("ahead", b1, b1, 2, 0, []gh.CompareFile{prFile}),
			comparePath(b0, h1): makeCompareResponse("ahead", b0, b0, 1, 0, []gh.CompareFile{prFile}),
			comparePath(h1, h2): makeCompareResponse("ahead", h1, h1, 1, 0, deltaFiles),
			comparePath(b0, b1): makeCompareResponse("ahead", b0, b0, 1, 0, []gh.CompareFile{unrelatedFile}),
		}, "")
		if IsFastNoOpSync(t.Context(), client, "acme", "app", basePR, baseDraft) {
			t.Fatal("truncated head delta must fall back")
		}
	})

	t.Run("mode change on PR file during merge sync falls back", func(t *testing.T) {
		modeOnly := gh.CompareFile{
			SHA:      blob1,
			Filename: "app.go",
			Status:   "modified",
		}
		client := newClient(t, map[string]fakeCompareResponse{
			comparePath(b1, h2): makeCompareResponse("ahead", b1, b1, 2, 0, []gh.CompareFile{prFile}),
			comparePath(b0, h1): makeCompareResponse("ahead", b0, b0, 1, 0, []gh.CompareFile{prFile}),
			comparePath(h1, h2): makeCompareResponse("ahead", h1, h1, 1, 0, []gh.CompareFile{modeOnly}),
			comparePath(b0, b1): makeCompareResponse("ahead", b0, b0, 1, 0, []gh.CompareFile{unrelatedFile}),
		}, "")
		if IsFastNoOpSync(t.Context(), client, "acme", "app", basePR, baseDraft) {
			t.Fatal("PR file appearing in head delta (e.g. mode change) must fall back")
		}
	})

	t.Run("gitattributes changed during merge sync falls back", func(t *testing.T) {
		attrFile := gh.CompareFile{
			SHA:       blob2,
			Filename:  "sub/.gitattributes",
			Status:    "modified",
			Additions: 1,
			Changes:   1,
			Patch:     "@@ -0,0 +1 @@\n+*.gen.go linguist-generated=false",
		}
		client := newClient(t, map[string]fakeCompareResponse{
			comparePath(b1, h2): makeCompareResponse("ahead", b1, b1, 2, 0, []gh.CompareFile{prFile}),
			comparePath(b0, h1): makeCompareResponse("ahead", b0, b0, 1, 0, []gh.CompareFile{prFile}),
			comparePath(h1, h2): makeCompareResponse("ahead", h1, h1, 1, 0, []gh.CompareFile{attrFile}),
			comparePath(b0, b1): makeCompareResponse("ahead", b0, b0, 1, 0, []gh.CompareFile{unrelatedFile}),
		}, "")
		if IsFastNoOpSync(t.Context(), client, "acme", "app", basePR, baseDraft) {
			t.Fatal("gitattributes change in merge delta must fall back")
		}
	})

	t.Run("compare API error falls back", func(t *testing.T) {
		client := newClient(t, map[string]fakeCompareResponse{}, comparePath(b1, h2))
		if IsFastNoOpSync(t.Context(), client, "acme", "app", basePR, baseDraft) {
			t.Fatal("API error must fall back")
		}
	})
}

func TestCanTryFastNoOpSyncGuards(t *testing.T) {
	b0, h1 := testSHA('1'), testSHA('a')
	good := store.Draft{Owner: "acme", Repo: "app", Number: 1, BaseSHA: b0, HeadSHA: h1}
	if !CanTryFastNoOpSync(good, true, nil) {
		t.Fatal("valid full draft with no findings should be eligible")
	}
	if CanTryFastNoOpSync(good, false, nil) {
		t.Fatal("missing baseline must not be eligible")
	}
	// Resolved or dismissed findings do not block fast path; open or unclear do.
	if !CanTryFastNoOpSync(good, true, []store.PRFinding{{Status: store.PRFindingResolved}}) {
		t.Fatal("resolved findings should not block fast path")
	}
	if CanTryFastNoOpSync(good, true, []store.PRFinding{{Status: store.PRFindingOpen}}) {
		t.Fatal("open finding must block fast path")
	}
	if CanTryFastNoOpSync(good, true, []store.PRFinding{{Status: store.PRFindingUnclear}}) {
		t.Fatal("unclear finding must block fast path")
	}
	withSize := good
	withSize.Excluded = []store.DraftExcluded{{Path: "big.go", Reason: diff.ExclusionSizeLimit}}
	if CanTryFastNoOpSync(withSize, true, nil) {
		t.Fatal("pending size exclusion must block fast path")
	}
	legacyInc := good
	legacyInc.Since = testSHA('9')
	legacyInc.AnchorSizeExcluded = nil
	if CanTryFastNoOpSync(legacyInc, true, nil) {
		t.Fatal("legacy incremental draft without anchor size exclusions must block fast path")
	}
	incomplete := good
	incomplete.IncompleteDirections = []string{"security"}
	if CanTryFastNoOpSync(incomplete, true, nil) {
		t.Fatal("incomplete baseline must block fast path")
	}
}

func TestPreparePRReviewFastNoOpSkipsBeforeCloneFetchAndLinkedIssues(t *testing.T) {
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	store.IsolateUserDirsForTest(t)

	b0 := testSHA('1')
	b1 := testSHA('2')
	h1 := testSHA('a')
	h2 := testSHA('b')
	prFile := gh.CompareFile{
		SHA:       testSHA('c'),
		Filename:  "x.go",
		Status:    "modified",
		Additions: 1,
		Deletions: 0,
		Changes:   1,
		Patch:     "@@ -1,2 +1,3 @@\n package x\n+// ok\n func F() {}",
	}
	unrelated := gh.CompareFile{
		SHA:       testSHA('d'),
		Filename:  "unrelated.txt",
		Status:    "added",
		Additions: 1,
		Deletions: 0,
		Changes:   1,
		Patch:     "@@ -0,0 +1 @@\n+upstream",
	}

	var cloneCalls, issueCalls, commentCalls, execCalls, compareCalls atomic.Int32
	oldCloneURL := repoCloneURL
	repoCloneURL = func(owner, repo string) string {
		cloneCalls.Add(1)
		return "file:///nonexistent/must-not-clone"
	}
	t.Cleanup(func() { repoCloneURL = oldCloneURL })

	oldExec := executeReview
	executeReview = func(context.Context, store.Config, ReviewOptions, *source.ReviewInput) (review.Result, error) {
		execCalls.Add(1)
		return review.Result{}, nil
	}
	t.Cleanup(func() { executeReview = oldExec })

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/acme/app/pulls/7":
			fmt.Fprintf(w, `{"number":7,"state":"open","title":"Feature","body":"Fixes #99","html_url":"https://github.com/acme/app/pull/7","user":{"login":"alice"},"mergeable":true,"mergeable_state":"clean","head":{"sha":%q},"base":{"repo":{"full_name":"acme/app"},"sha":%q,"ref":"dev"}}`, h2, b1)
		case "/repos/acme/app/compare/" + b1 + "..." + h2:
			compareCalls.Add(1)
			_ = json.NewEncoder(w).Encode(makeCompareResponse("ahead", b1, b1, 2, 0, []gh.CompareFile{prFile}))
		case "/repos/acme/app/compare/" + b0 + "..." + h1:
			compareCalls.Add(1)
			_ = json.NewEncoder(w).Encode(makeCompareResponse("ahead", b0, b0, 1, 0, []gh.CompareFile{prFile}))
		case "/repos/acme/app/compare/" + h1 + "..." + h2:
			compareCalls.Add(1)
			_ = json.NewEncoder(w).Encode(makeCompareResponse("ahead", h1, h1, 1, 0, []gh.CompareFile{unrelated}))
		case "/repos/acme/app/compare/" + b0 + "..." + b1:
			compareCalls.Add(1)
			_ = json.NewEncoder(w).Encode(makeCompareResponse("ahead", b0, b0, 1, 0, []gh.CompareFile{unrelated}))
		case "/graphql", "/repos/acme/app/issues/99":
			issueCalls.Add(1)
			http.NotFound(w, r)
		case "/repos/acme/app/pulls/7/comments":
			commentCalls.Add(1)
			_, _ = w.Write([]byte(`[]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	book := openBookLedger(t)
	baseline := store.Draft{Owner: "acme", Repo: "app", Number: 7, BaseSHA: b0, HeadSHA: h1, Model: "fake"}
	if err := book.SaveDraft(&baseline); err != nil {
		t.Fatal(err)
	}
	if err := book.MarkDraftPosted(baseline.ID, store.PostRecord{ReviewID: 1, PostedAt: time.Now(), Verdict: sink.VerdictApproved}); err != nil {
		t.Fatal(err)
	}

	client := &gh.Client{BaseURL: server.URL, HTTP: server.Client()}
	deps := Deps{
		Config: store.Config{Model: "fake", Language: "en", Repos: []store.RepoConfig{{Name: "acme/app"}}},
		Ledger: book,
		GitHub: client,
	}
	res, err := PreparePRReview(t.Context(), deps, PRRequest{Owner: "acme", Repo: "app", Number: 7, SkipNoOp: true})
	if err != nil {
		t.Fatalf("PreparePRReview: %v", err)
	}
	if !res.SkippedNoOp || res.Draft.HeadSHA != "" {
		t.Fatalf("res = (skipped=%v draftHead=%q), want (true, empty)", res.SkippedNoOp, res.Draft.HeadSHA)
	}
	if cloneCalls.Load() != 0 {
		t.Fatalf("repoCloneURL called %d times, want 0 (zero-fetch fast path)", cloneCalls.Load())
	}
	if issueCalls.Load() != 0 {
		t.Fatalf("linked issues called %d times, want 0", issueCalls.Load())
	}
	if commentCalls.Load() != 0 {
		t.Fatalf("pull comments called %d times, want 0", commentCalls.Load())
	}
	if execCalls.Load() != 0 {
		t.Fatalf("executeReview called %d times, want 0", execCalls.Load())
	}

	// Verify WithFastNoOpChecked prevents duplicate compare calls when preflight
	// already checked this exact revision and baseline.
	compareCalls.Store(0)
	host, id := client.ReadIdentity()
	checkedCtx := WithFastNoOpChecked(t.Context(), host, id, "acme", "app", 7, h2, baseline.ID)
	_, err = PreparePRReview(checkedCtx, deps, PRRequest{Owner: "acme", Repo: "app", Number: 7, SkipNoOp: true})
	if err == nil {
		t.Fatal("expected clone error on nonexistent repo when fast path is skipped")
	}
	if got := compareCalls.Load(); got != 0 {
		t.Fatalf("CompareCommits called %d times despite WithFastNoOpChecked, want 0", got)
	}
	if cloneCalls.Load() == 0 {
		t.Fatal("expected fallback to repo clone when fast path already checked")
	}
}
