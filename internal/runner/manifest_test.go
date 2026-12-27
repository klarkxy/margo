package runner

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/secret"
	"github.com/klarkxy/margo/internal/sink"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/store"
)

func TestExecuteReviewFailoverConvergesReusedAndCompletedCoverage(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	t.Cleanup(store.SetConfigDirForTest(t.TempDir()))
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	secret.UseMemoryForTest(t)
	llm.ResetPoolCursorsForTest()

	cpStore := review.NewCheckpointStore(t.TempDir())
	var mu sync.Mutex
	d2FailedOnce := false

	classify := func(body string) string {
		switch {
		case strings.Contains(body, "plan the review"):
			return "planner"
		case strings.Contains(body, "review direction 1"):
			return "d1"
		case strings.Contains(body, "review direction 2"):
			return "d2"
		default:
			return "survey"
		}
	}

	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		switch classify(string(raw)) {
		case "survey":
			writeAnthropicTextSSE(w, "", "", "survey summary", 50, 10)
		case "planner":
			writeAnthropicTextSSE(w, "", "", `{"directions":[{"name":"data flow","focus":"check flow","questions":["q1?"]},{"name":"bounds","focus":"check bounds","questions":["q2?"]}]}`, 40, 15)
		case "d1":
			writeAnthropicTextSSE(w, "", "", `{"findings":[]}`, 40, 10)
		case "d2":
			mu.Lock()
			d2FailedOnce = true
			mu.Unlock()
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"error":{"type":"overloaded_error","message":"overloaded"}}`)
		}
	}))
	defer primary.Close()

	backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeOpenAIChatTextSSE(w, `{"findings":[]}`, 40, 10)
	}))
	defer backup.Close()

	if err := secret.Set("p1", "sk-p1"); err != nil {
		t.Fatal(err)
	}
	if err := secret.Set("p2", "sk-p2"); err != nil {
		t.Fatal(err)
	}
	cfg := store.DefaultConfig()
	cfg.Concurrency = 1
	cfg.Providers = []store.ProviderConfig{
		{Name: "p1", Protocol: store.ProtocolAnthropic, BaseURL: primary.URL + "/v1"},
		{Name: "p2", Protocol: store.ProtocolOpenAIChat, BaseURL: backup.URL + "/v1"},
	}
	cfg.Pools = map[string]store.PoolConfig{
		"main": {
			Strategy: store.PoolStrategyFailover,
			Models:   []string{"p1/m1", "p2/m2"},
		},
	}

	var stderr bytes.Buffer
	res, err := ExecuteReview(context.Background(), cfg, ReviewOptions{
		Model:       "@main",
		Plan:        "survey",
		Language:    "en",
		Checkpoints: cpStore,
		Stderr:      &stderr,
	}, multiFileSurveyInput(t))
	if err != nil {
		t.Fatalf("ExecuteReview: %v", err)
	}
	mu.Lock()
	failedOnce := d2FailedOnce
	mu.Unlock()
	if !failedOnce {
		t.Fatal("expected primary d2 to fail and trigger failover")
	}
	if res.Coverage == nil {
		t.Fatal("expected non-nil Coverage on failover result")
	}
	if res.Coverage.Status != store.CoverageComplete {
		t.Fatalf("status = %q, want complete", res.Coverage.Status)
	}
	if res.Coverage.SelectedDirections != 2 || res.Coverage.ReusedDirections != 1 || res.Coverage.CompletedDirections != 1 || res.Coverage.FailedDirections != 0 {
		t.Fatalf("direction coverage = %+v, want selected=2 reused=1 completed=1 failed=0", res.Coverage)
	}
	if res.Coverage.SelectedFiles != 5 || res.Coverage.CompletedFiles != 5 || res.Coverage.FailedFiles != 0 {
		t.Fatalf("file coverage = %+v, want 5/5 completed", res.Coverage)
	}
}

func TestPreparePRReviewPersistsDraftCoverageWithoutSensitivePaths(t *testing.T) {
	for _, lf := range ledgerFactories {
		t.Run(lf.name, func(t *testing.T) {
			_, baseSHA, headSHA := setupReviewPRRepo(t)
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7":
					fmt.Fprintf(w, `{"number":7,"title":"title","body":"body","state":"open","draft":false,"html_url":"https://example.test/o/r/pull/7","user":{"login":"alice"},"head":{"sha":%q},"base":{"repo":{"full_name":"o/r"},"sha":%q,"ref":"main"}}`, headSHA, baseSHA)
				case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7/comments":
					_, _ = w.Write([]byte(`[]`))
				default:
					http.NotFound(w, r)
				}
			}))
			defer ts.Close()

			db := lf.open(t)
			oldExecuteReview := executeReview
			executeReview = func(ctx context.Context, cfg store.Config, opts ReviewOptions, input *source.ReviewInput) (review.Result, error) {
				return review.Result{
					Model:      "fake",
					Assessment: &finding.Assessment{Verdict: finding.AssessmentApproved, Summary: "Planner summary."},
					Coverage: &store.CoverageSummary{
						Status:          store.CoveragePartial,
						Mode:            "groups",
						SelectedFiles:   2,
						CompletedFiles:  1,
						FailedFiles:     1,
						UnreviewedFiles: []string{"a.go", ".env"},
						Failures: []store.CoverageFailure{
							{Path: "a.go", Classification: store.FailureTimeout, Reason: "timed out"},
							{Path: ".env", Classification: store.FailureTimeout, Reason: "secret"},
						},
					},
				}, nil
			}
			defer func() { executeReview = oldExecuteReview }()

			cfg := store.Config{Model: "fake", Repos: []store.RepoConfig{{Name: "o/r"}}}
			prRes, err := reviewPRForTest(context.Background(), Deps{
				Config: cfg,
				Ledger: db,
				GitHub: &gh.Client{BaseURL: ts.URL, HTTP: ts.Client()},
			}, PRRequest{Owner: "o", Repo: "r", Number: 7})
			if err != nil {
				t.Fatalf("PreparePRReview: %v", err)
			}
			if prRes.Draft.Coverage == nil || prRes.Draft.Coverage.Status != store.CoveragePartial {
				t.Fatalf("draft coverage = %+v, want partial", prRes.Draft.Coverage)
			}
			if !prRes.Draft.IsIncomplete() {
				t.Fatal("expected partial draft to be marked incomplete")
			}
			if err := db.SaveDraft(&prRes.Draft); err != nil {
				t.Fatalf("SaveDraft: %v", err)
			}
			loaded, err := db.LoadDraft(prRes.Draft.ID)
			if err != nil {
				t.Fatalf("LoadDraft: %v", err)
			}
			for _, a := range []*finding.Assessment{prRes.Review.Assessment, prRes.Draft.Assessment, loaded.Assessment} {
				if a == nil || a.Verdict != finding.AssessmentNeedsDecision || a.Summary != "Planner summary." {
					t.Fatalf("approval escaped into PR result or persisted draft: %+v", a)
				}
			}
			if loaded.Coverage == nil || loaded.Coverage.Status != store.CoveragePartial || len(loaded.Coverage.UnreviewedFiles) != 1 || loaded.Coverage.UnreviewedFiles[0] != "a.go" {
				t.Fatalf("loaded draft coverage = %+v", loaded.Coverage)
			}
			_ = diff.ExclusionTimedOut
		})
	}
}

func TestLegacyIncompleteDirectionsBaselineForcesFullReview(t *testing.T) {
	for _, lf := range ledgerFactories {
		t.Run(lf.name, func(t *testing.T) {
			_, baseSHA, headSHA := setupReviewPRRepo(t)
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7":
					fmt.Fprintf(w, `{"number":7,"title":"title","body":"body","state":"open","draft":false,"html_url":"https://example.test/o/r/pull/7","user":{"login":"alice"},"head":{"sha":%q},"base":{"repo":{"full_name":"o/r"},"sha":%q,"ref":"main"}}`, headSHA, baseSHA)
				case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7/comments":
					_, _ = w.Write([]byte(`[]`))
				default:
					http.NotFound(w, r)
				}
			}))
			defer ts.Close()

			db := lf.open(t)
			legacyBaseline := store.Draft{
				Owner:                "o",
				Repo:                 "r",
				Number:               7,
				HeadSHA:              baseSHA,
				BaseSHA:              baseSHA,
				Model:                "fake",
				Language:             "en",
				Findings:             []finding.Finding{},
				IncompleteDirections: []string{"2. concurrency"},
				// Legacy draft: Coverage == nil, Excluded empty.
			}
			if err := db.SaveDraft(&legacyBaseline); err != nil {
				t.Fatal(err)
			}
			if err := db.MarkDraftPosted(legacyBaseline.ID, store.PostRecord{ReviewID: 1, PostedAt: time.Now()}); err != nil {
				t.Fatal(err)
			}

			oldExecuteReview := executeReview
			var gotInput source.ReviewInput
			streamer := &runnerRouteStreamer{handler: func(llm.Request) []llm.Event { return runnerTerminalEvents(`{"findings":[]}`) }}
			executeReview = func(ctx context.Context, cfg store.Config, opts ReviewOptions, input *source.ReviewInput) (review.Result, error) {
				gotInput = *input
				return review.Run(ctx, review.Options{Input: input, Client: streamer, Model: "fake", Plan: "groups", Language: cfg.Language})
			}
			defer func() { executeReview = oldExecuteReview }()

			cfg := store.Config{Model: "fake", Repos: []store.RepoConfig{{Name: "o/r"}}}
			prRes, err := reviewPRForTest(context.Background(), Deps{
				Config: cfg,
				Ledger: db,
				GitHub: &gh.Client{BaseURL: ts.URL, HTTP: ts.Client()},
			}, PRRequest{Owner: "o", Repo: "r", Number: 7})
			if err != nil {
				t.Fatalf("PreparePRReview: %v", err)
			}
			if gotInput.Since != "" || !strings.Contains(gotInput.FullReason, "incomplete directions") {
				t.Fatalf("expected full review for legacy incomplete directions baseline: since=%q fullReason=%q", gotInput.Since, gotInput.FullReason)
			}
			if prRes.Draft.FullReason != gotInput.FullReason {
				t.Fatalf("draft FullReason = %q, want %q", prRes.Draft.FullReason, gotInput.FullReason)
			}
		})
	}
}

func TestPreparePRReviewPreservesRecheckApproval(t *testing.T) {
	_, base, head := setupReviewPRRepo(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/r/pulls/7":
			fmt.Fprintf(w, `{"number":7,"state":"open","user":{"login":"alice"},"head":{"sha":%q},"base":{"repo":{"full_name":"o/r"},"sha":%q,"ref":"main"}}`, head, base)
		case "/repos/o/r/pulls/7/comments":
			fmt.Fprint(w, "[]")
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	original := executeReview
	defer func() { executeReview = original }()
	for _, verdict := range []string{finding.AssessmentApproved, finding.AssessmentNeedsDecision, finding.AssessmentChangesRequested} {
		t.Run(verdict, func(t *testing.T) {
			executeReview = func(context.Context, store.Config, ReviewOptions, *source.ReviewInput) (review.Result, error) {
				res := review.Result{
					Assessment: &finding.Assessment{Verdict: verdict, Summary: "plan"},
					Rechecks:   []finding.Recheck{{ID: "f1", ExecutionFailed: true, Status: finding.RecheckUnclear}},
					Coverage: &store.CoverageSummary{Status: store.CoverageFailed, SelectedFiles: 1, CompletedFiles: 1,
						RunFailure: &store.RunFailure{RecheckOnly: true, Classification: store.FailureFormat}},
				}
				res.ApplyCoverageAssessment()
				return res, nil
			}
			db := openBookLedger(t)
			res, err := reviewPRForTest(t.Context(), Deps{
				Ledger: db, Config: store.Config{Model: "fake", Repos: []store.RepoConfig{{Name: "o/r"}}},
				GitHub: &gh.Client{BaseURL: server.URL, HTTP: server.Client()},
			}, PRRequest{Owner: "o", Repo: "r", Number: 7})
			if err != nil {
				t.Fatal(err)
			}
			draft, err := db.LoadDraft(res.Draft.ID)
			if err != nil || draft.Assessment == nil || draft.Assessment.Verdict == finding.AssessmentApproved ||
				draft.RecheckApprovalWithheld != (verdict == finding.AssessmentApproved) {
				t.Fatalf("bad draft: %+v err=%v", draft, err)
			}
			draft.Rechecks = []finding.Recheck{{ID: "f1", Status: finding.RecheckResolved}}
			draft.ClearRecheckFailure()
			if draft.Assessment.Verdict != verdict || draft.Assessment.Summary != "plan" || sink.Verdict(draft, nil) != verdict || draft.RecheckApprovalWithheld {
				t.Fatalf("repaired assessment=%+v verdict=%s", draft.Assessment, sink.Verdict(draft, nil))
			}
			draft.Rechecks = []finding.Recheck{{ID: "f1", Kind: finding.KindBug, Status: finding.RecheckOpen, Severity: finding.SeverityError}}
			if sink.Verdict(draft, nil) != sink.VerdictChangesRequested {
				t.Fatal("independent blocker lost after repair")
			}
		})
	}
}
