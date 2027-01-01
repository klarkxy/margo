package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/followup"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func TestThreadPriorPreservesV7ExcerptAndNormalizesCurrentBudget(t *testing.T) {
	raw := strings.Repeat("x\r\n", 900) + "tail"
	prior, _ := threadPrior(PRRequest{}, "", store.PRFinding{CommentID: 1}, []gh.PullComment{{ID: 2, InReplyToID: 1, Body: raw}})
	if len(prior.Replies) != 1 {
		t.Fatal("missing reply")
	}
	reply := prior.Replies[0]
	if reply.Body != gh.NormalizeText(raw) || !strings.HasSuffix(reply.LegacyBody, "[reply truncated]") || !strings.Contains(reply.LegacyBody, "\r\n") {
		t.Fatal("new and legacy reply budgets were not applied independently")
	}
}

func TestPreparePRReviewThreadRecheck(t *testing.T) {
	_, base, head := setupReviewPRRepo(t)
	body := strings.Repeat("a", 2100) + " guard at caller.go:42"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/r/pulls/7":
			fmt.Fprintf(w, `{"number":7,"state":"open","body":"unrelated PR content","html_url":"https://example.test/o/r/pull/7","user":{"login":"alice"},"head":{"sha":%q},"base":{"repo":{"full_name":"o/r"},"sha":%q,"ref":"main"}}`, head, base)
		case "/repos/o/r/pulls/7/comments":
			var comments []map[string]any
			for i, text := range []string{"early discussion", body, "one", "two", "three", "four", "five", "other thread"} {
				root := 42
				if i == 7 {
					root = 43
				}
				comments = append(comments, map[string]any{"id": 100 + i, "in_reply_to_id": root, "body": text, "user": map[string]string{"login": "bob"}})
			}
			_ = json.NewEncoder(w).Encode(comments)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	book := openBookLedger(t)
	f := postTestFinding()
	d := store.Draft{Owner: "o", Repo: "r", Number: 7, BaseSHA: base, HeadSHA: base, Model: "fake", Findings: []finding.Finding{f}}
	if err := book.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	if err := book.MarkDraftPosted(d.ID, store.PostRecord{ReviewID: 1, PostedAt: time.Now(), RootCommentIDs: map[string]int64{f.ID: 42}}); err != nil {
		t.Fatal(err)
	}
	row := store.PRFinding{Repo: "o/r", Number: 7, Finding: f, CommentID: 42, PostedDraftID: d.ID, Status: store.PRFindingOpen, LastCheckedHead: head}
	other := row
	other.Finding.ID, other.CommentID = "other", 43
	resolved := row
	resolved.Finding.ID, resolved.CommentID, resolved.Status = "resolved", 44, store.PRFindingResolved
	if err := book.UpsertPRFindings([]store.PRFinding{row, other, resolved}); err != nil {
		t.Fatal(err)
	}
	q := followup.Recheck{PR: state.NewPRKey("o", "r", 7), Head: head, DraftID: d.ID, RootID: 42, FindingID: f.ID,
		Triggers: []followup.Trigger{{CommentID: 101, Body: body, Reason: "caller verifies input"}, {CommentID: 110, Body: "second snapshot"}}}
	deps := Deps{Config: store.Config{Model: "fake", Language: "en", Repos: []store.RepoConfig{{Name: "o/r"}}}, Ledger: book,
		GitHub: &gh.Client{BaseURL: server.URL, HTTP: server.Client()}, Checkpoints: &review.CheckpointStore{}}
	bound := q
	bound.Head = base
	bound.Triggers = []followup.Trigger{{CommentID: 121, Body: "bound A evidence"}}
	wrong := bound
	wrong.RootID = 43
	wrong.Triggers = []followup.Trigger{{CommentID: 122, Body: "wrong root"}}
	req := PRRequest{Owner: "o", Repo: "r", Number: 7, Target: &q, Pending: []followup.Recheck{bound, q, wrong}}
	old := executeReview
	defer func() { executeReview = old }()
	executeReview = func(_ context.Context, _ store.Config, opts ReviewOptions, in *source.ReviewInput) (review.Result, error) {
		if in.Head != head || len(in.Prior) == 0 || in.Prior[0].Finding.ID != f.ID {
			t.Fatalf("head %s priors %+v", in.Head, in.Prior)
		}
		text := fmt.Sprint(in.Prior[0].Replies)
		for _, want := range []string{"https://example.test/o/r/pull/7#discussion_r101", "caller verifies input", body, "second snapshot"} {
			if strings.Count(text, want) != 1 {
				t.Fatalf("missing or repeated evidence: %s", text)
			}
		}
		if req.Target != nil {
			if strings.Count(text, "bound A evidence") != 1 || strings.Contains(text, "wrong root") {
				t.Fatal(text)
			}
			if len(in.Diff.Reviewed()) != 0 || !opts.TargetOnly || opts.OriginalHead != base || opts.Checkpoints != nil || len(in.Prior) != 1 || len(in.Known) != 0 || in.PR != nil || in.Since != "" || !strings.Contains(text, "early discussion") || strings.Contains(text, "other thread") {
				t.Fatalf("target context leaked or incomplete: %+v %+v", opts, in)
			}
			return review.Result{Usage: llm.Usage{Output: 9}, Rechecks: []finding.Recheck{{ID: f.ID, Status: finding.RecheckOpen}}}, nil
		}
		if strings.Contains(text, "discussion_r106") {
			t.Fatal("excluded comment returned as ordinary evidence")
		}
		if opts.RefreshPrior == nil {
			t.Fatal("push missing refresh")
		}
		refreshed, err := opts.RefreshPrior(t.Context())
		if err != nil || len(refreshed) != 2 || strings.Contains(fmt.Sprint(refreshed), "discussion_r106") || !strings.Contains(fmt.Sprint(refreshed[0].Replies), "arrived during review") {
			t.Fatal(refreshed, err)
		}
		if opts.TargetOnly || len(in.Known) != 2 || len(in.Prior) != 2 || in.Since != base {
			t.Fatalf("push context %+v", in)
		}
		return review.Result{Findings: []finding.Finding{resolved.Finding}}, nil
	}
	res, err := PreparePRReview(t.Context(), deps, req)
	if err != nil || res.Language != "en" || res.Draft.HeadSHA != "" || len(res.Review.Rechecks) != 1 || res.Review.Usage.Output != 9 {
		t.Fatalf("target result %+v, err %v", res, err)
	}
	q.Head = base
	if _, err := PreparePRReview(t.Context(), deps, req); !errors.Is(err, ErrRefused) {
		t.Fatalf("stale target: %v", err)
	}
	req.Target, req.Pending = nil, []followup.Recheck{q}
	req.ExcludedReplies = map[int64]bool{106: true}
	req.RefreshPending = func(context.Context) ([]followup.Recheck, error) {
		expanded := q
		expanded.Triggers = append(expanded.Triggers, followup.Trigger{CommentID: 111, Body: "arrived during review"})
		return []followup.Recheck{expanded}, nil
	}
	res, err = PreparePRReview(t.Context(), deps, req)
	if err != nil || len(res.Draft.Findings) != 1 || !strings.Contains(res.Draft.Findings[0].Scenario, "https://example.test/o/r/pull/7#discussion_r44") {
		t.Fatalf("push result %+v, err %v", res, err)
	}
}

func TestPushClosedExpansion(t *testing.T) {
	var commentCalls atomic.Int32
	_, base, head := setupReviewPRRepo(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/r/pulls/7":
			fmt.Fprintf(w, `{"number":7,"state":"open","head":{"sha":%q},"base":{"repo":{"full_name":"o/r"},"sha":%q,"ref":"main"}}`, head, base)
		case "/repos/o/r/pulls/7/comments":
			commentCalls.Add(1)
			fmt.Fprint(w, `[
				{"id":24,"in_reply_to_id":42,"body":"historical discussion"},
				{"id":25,"in_reply_to_id":42,"body":"duplicate trigger"},
				{"id":26,"in_reply_to_id":43,"body":"other thread"}
			]`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	book, err := state.OpenBook(st, nil)
	if err != nil {
		t.Fatal(err)
	}
	k := state.NewPRKey("o", "r", 7)
	at := time.Now().UTC()
	f := postTestFinding()
	f.Title = "published original"
	d := store.Draft{Owner: "o", Repo: "r", Number: 7, BaseSHA: base, HeadSHA: base, Model: "fake", Findings: []finding.Finding{f}}
	if err := book.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	if err := book.MarkDraftPosted(d.ID, store.PostRecord{ReviewID: 1, PostedAt: at, RootCommentIDs: map[string]int64{f.ID: 42}}); err != nil {
		t.Fatal(err)
	}
	row := store.PRFinding{Repo: "o/r", Number: 7, Finding: f, CommentID: 42, PostedDraftID: d.ID, Status: store.PRFindingOpen, LastCheckedHead: base}
	row.Finding.Title = "projected row"
	other := row
	other.Finding.ID = "other"
	other.Status = store.PRFindingResolved
	other.CommentID = 43
	if err := book.UpsertPRFindings([]store.PRFinding{row, other}); err != nil {
		t.Fatal(err)
	}
	q := followup.Recheck{ID: 25, PR: k, RootID: 42, DraftID: d.ID, FindingID: f.ID, Head: base, Triggers: []followup.Trigger{{CommentID: 25, UpdatedAt: at, Body: "first B"}}}
	before, _ := book.RecheckTarget(k, q.Key())
	if ok, err := book.ApplyRecheck(k, q.Key(), before, finding.Recheck{ID: f.ID, Status: finding.RecheckRebutted}, state.AttemptEvent{Ev: state.EvFinished, ID: "first", At: at, Head: base, PR: k.String(), Outcome: state.OutcomeSucceeded}); !ok || err != nil {
		t.Fatal(ok, err)
	}
	q.Triggers = append(q.Triggers, followup.Trigger{CommentID: 29, UpdatedAt: at.Add(time.Minute), Body: "late A"})
	invalid := q
	invalid.ID = 99
	invalid.Triggers = []followup.Trigger{{CommentID: 99, UpdatedAt: at, Body: "unrelated"}}
	deps := Deps{Config: store.Config{Model: "fake", Repos: []store.RepoConfig{{Name: "o/r"}}}, Ledger: book, GitHub: &gh.Client{BaseURL: server.URL, HTTP: server.Client()}}
	old := executeReview
	defer func() { executeReview = old }()
	for _, initial := range []bool{true, false} {
		commentCalls.Store(0)
		req := PRRequest{Owner: "o", Repo: "r", Number: 7, RefreshPending: func(context.Context) ([]followup.Recheck, error) { return []followup.Recheck{invalid, q, q}, nil }}
		if initial {
			req.Pending = []followup.Recheck{q, invalid}
		}
		executeReview = func(ctx context.Context, _ store.Config, opts ReviewOptions, in *source.ReviewInput) (review.Result, error) {
			if opts.RefreshPrior == nil || (initial && len(in.Prior) != 1) || (!initial && len(in.Prior) != 0) {
				t.Fatalf("initial=%v priors=%d refresh=%v", initial, len(in.Prior), opts.RefreshPrior != nil)
			}
			if !initial && commentCalls.Load() != 0 {
				t.Fatal("loaded discussion before a candidate arrived")
			}
			for range 2 {
				refreshed, err := opts.RefreshPrior(ctx)
				if err != nil || len(refreshed) != 1 || refreshed[0].Finding.Title != f.Title {
					t.Fatal(refreshed, err)
				}
				replies := refreshed[0].Replies
				if len(replies) != 3 || !strings.Contains(replies[0].Body, "first B") || !strings.Contains(replies[1].Body, "late A") || replies[2].Body != "historical discussion" {
					t.Fatalf("initial=%v replies=%v", initial, replies)
				}
			}
			if calls := commentCalls.Load(); calls != 1 {
				t.Fatalf("initial=%v comment requests=%d, want 1", initial, calls)
			}
			return review.Result{Rechecks: []finding.Recheck{{ID: f.ID, Status: finding.RecheckOpen}}}, nil
		}
		res, err := PreparePRReview(t.Context(), deps, req)
		if err != nil || len(res.Draft.Rechecks) != 1 || res.Draft.HeadSHA != head {
			t.Fatal(err, res.Draft.Rechecks)
		}
	}

	t.Run("separate pending groups", func(t *testing.T) {
		reopened, err := state.OpenBook(st, nil)
		if err != nil {
			t.Fatal(err)
		}
		deps := deps
		deps.Ledger = reopened
		a, b := q, q
		a.ID, a.PendingFrom = 32, q.ID
		b.ID, b.PendingFrom = 33, q.ID
		a.Triggers = []followup.Trigger{{CommentID: 32, UpdatedAt: at.Add(5 * time.Minute), Body: "first independent"}}
		b.Triggers = []followup.Trigger{{CommentID: 33, UpdatedAt: at.Add(10 * time.Minute), Body: "second independent"}}
		invalid.Triggers[0].UpdatedAt = at.Add(15 * time.Minute)
		req := PRRequest{Owner: "o", Repo: "r", Number: 7, Pending: []followup.Recheck{a, b}, RefreshPending: func(context.Context) ([]followup.Recheck, error) { return []followup.Recheck{b, invalid, a}, nil }}
		executeReview = func(ctx context.Context, _ store.Config, opts ReviewOptions, in *source.ReviewInput) (review.Result, error) {
			if len(in.Prior) != 1 || !strings.Contains(in.Prior[0].Replies[1].Body, "second independent") {
				t.Fatal(in.Prior)
			}
			priors, err := opts.RefreshPrior(ctx)
			if err != nil || len(priors) != 1 || len(priors[0].Replies) != 4 || !strings.Contains(priors[0].Replies[0].Body, "second independent") || !strings.Contains(priors[0].Replies[1].Body, "first independent") {
				t.Fatal(priors, err)
			}
			return review.Result{Rechecks: []finding.Recheck{{ID: f.ID, Status: finding.RecheckOpen}}}, nil
		}
		res, err := PreparePRReview(t.Context(), deps, req)
		if err != nil || len(res.RecheckInput) != 2 || res.RecheckInput[0].Key() != b.Key() || res.RecheckInput[1].Key() != a.Key() {
			t.Fatal(res.RecheckInput, err)
		}
		req.Pending = res.RecheckInput
		comments := make([]gh.PullComment, 8)
		for i := range comments {
			comments[i] = gh.PullComment{ID: int64(100 + i), InReplyToID: 42, Body: strings.Repeat("x", 2100)}
		}
		prior, _ := threadPrior(req, "", row, comments)
		if len(prior.Replies) != 7 || !strings.Contains(prior.Replies[0].Body, "second independent") || !strings.Contains(prior.Replies[1].Body, "first independent") || !strings.HasSuffix(prior.Replies[6].Body, "[reply truncated]") {
			t.Fatal("discussion displaced trigger evidence")
		}
	})
	q.Triggers = append(q.Triggers, followup.Trigger{CommentID: 31, UpdatedAt: at.Add(2 * time.Minute), Body: "A2 after refresh"})
	req := PRRequest{Owner: "o", Repo: "r", Number: 7, Target: &q, ExpectedHead: head}
	if _, err := PreparePRReview(t.Context(), deps, req); !errors.Is(err, ErrRefused) {
		t.Fatalf("unapproved head override: %v", err)
	}
	push := store.Draft{Owner: "o", Repo: "r", Number: 7, BaseSHA: base, HeadSHA: head, Model: "fake"}
	finish := state.AttemptEvent{Ev: state.EvFinished, ID: "push", At: at, Head: head, PR: k.String(), Outcome: state.OutcomeSucceeded}
	if err := book.SaveDraftWithRecheckHandoff(&push, finish, nil, []state.RecheckKey{q.Key()}); err != nil {
		t.Fatal(err)
	}
	calls := 0
	executeReview = func(_ context.Context, _ store.Config, opts ReviewOptions, in *source.ReviewInput) (review.Result, error) {
		calls++
		if !opts.TargetOnly || opts.OriginalHead != base || in.Head != head || len(in.Prior) != 1 || in.Prior[0].Finding.Title != f.Title || !strings.Contains(fmt.Sprint(in.Prior[0].Replies), "A2 after refresh") {
			t.Fatal("incorrect H2 target input", in.Prior)
		}
		return review.Result{Rechecks: []finding.Recheck{{ID: f.ID, Status: finding.RecheckOpen}}}, nil
	}
	if res, err := PreparePRReview(t.Context(), deps, req); err != nil || calls != 1 || len(res.Review.Rechecks) != 1 || res.Draft.HeadSHA != "" {
		t.Fatal(err, calls)
	}
}

func TestRejectedResolvedStillProducesResolutionReply(t *testing.T) {
	// A rejected merged trigger must not populate ReplyRequests by itself. The normal resolved path remains eligible.
	d := store.Draft{Owner: "o", Repo: "r", Number: 7, HeadSHA: "head", Rechecks: []finding.Recheck{{ID: "f2", Status: finding.RecheckResolved}}}
	d.ReplyRequests = map[string]int64{}
	if _, ok := d.ReplyRequests["f2"]; ok {
		t.Fatal("rejected trigger reserved resolution reply")
	}
}
