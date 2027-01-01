package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/engine/enginetest"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

func TestPullsExcludesClosedAndSupersededFailedPRsAndReviewsChecksReopen(t *testing.T) {
	f := newAPIFixtureOpts(t, enginetest.Options{NoAutoStart: true}, stubRepoInfo{})
	var reopen, missing atomic.Bool
	prServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/o/r/pulls/221" {
			if missing.Load() {
				http.NotFound(w, r)
				return
			}
			prState := "closed"
			if reopen.Load() {
				prState = "open"
			}
			fmt.Fprintf(w, `{"number":221,"title":"pr 221","state":%q,"html_url":"https://github.com/o/r/pull/221","user":{"login":"me"},"author_association":"OWNER","head":{"sha":"head221"},"base":{"sha":"000000","ref":"master"}}`, prState)
			return
		}
		http.NotFound(w, r)
	}))
	defer prServer.Close()
	f.ghClient.BaseURL = prServer.URL
	f.ghClient.HTTP = prServer.Client()

	recent := time.Now().Add(-15 * time.Minute)
	for _, seed := range []struct {
		id, pr, head, class, errText string
	}{
		{"0000000000003221", "o/r#221", "head221", string(policy.ErrClassRefused), "refused: PR o/r#221 is closed; only open PRs can be reviewed"},
		{"0000000000003104", "o/r#104", "oldhead", string(policy.ErrClassProviderRejected), "HTTP 401"},
	} {
		if err := f.harness.Store.AppendAttempt(state.AttemptEvent{
			Ev: state.EvStarted, ID: seed.id, At: recent.Add(-time.Minute), PR: seed.pr, Head: seed.head, Trigger: "manual",
		}); err != nil {
			t.Fatal(err)
		}
		if err := f.harness.Store.AppendAttempt(state.AttemptEvent{
			Ev: state.EvFinished, ID: seed.id, At: recent, Head: seed.head,
			Outcome: state.OutcomeFailed, ErrorClass: seed.class, Error: seed.errText,
		}); err != nil {
			t.Fatal(err)
		}
	}

	d101 := store.Draft{Owner: "o", Repo: "r", Number: 101, HeadSHA: "head101", Title: "reconcile me"}
	if err := f.harness.Book.SaveDraft(&d101); err != nil {
		t.Fatal(err)
	}
	_, tok, err := f.harness.Book.ClaimDraft(d101.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.harness.Book.BeginPublish(d101.ID, tok, store.PublishIntent{}); err != nil {
		t.Fatal(err)
	}
	if err := f.harness.Book.ReleaseDraft(d101.ID, tok); err != nil {
		t.Fatal(err)
	}

	f.harness.Watcher.Results = append(f.harness.Watcher.Results, watch.Result{
		Me:      "me",
		Watched: map[string]bool{"o/r": true},
		Repos: []watch.RepoPulls{{
			Repo: "o/r", Owner: "o", RepoName: "r",
			Pulls: []gh.Pull{
				{Number: 104, Title: "superseded", Author: "me", AuthorAssociation: "OWNER", State: "open", HeadSHA: "newhead"},
			},
		}},
	})
	f.harness.Watcher.Probes = map[state.PRKey]watch.ProbedPR{}
	for _, n := range []int{101, 221} {
		k := state.NewPRKey("o", "r", n)
		f.harness.Watcher.Probes[k] = watch.ClassifyPR(k, gh.PR{Number: n, State: "closed", BaseRepo: "o/r"}, nil)
	}
	f.harness.Start()
	f.harness.ReleasePoll()
	f.harness.Barrier()

	client, err := DiscoverIn(f.state)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	prs, err := client.PRs(ctx)
	if err != nil {
		t.Fatal(err)
	}

	byNum := map[int]string{}
	for _, pv := range prs {
		byNum[pv.Key.Number] = pv.State
	}
	if _, exists := byNum[221]; exists {
		t.Fatalf("closed failed PR #221 should be omitted from /api/pulls: %+v", prs)
	}
	if state101, ok := byNum[101]; !ok || state101 != "closed" {
		t.Fatalf("closed PR #101 with pending PublishIntent should remain in /api/pulls with state=closed, got %+v", prs)
	}
	t.Run("posted receipt stays visible until reconciliation", func(t *testing.T) {
		book := f.harness.Book
		draft, token, err := book.ClaimDraft(d101.ID)
		if err != nil {
			t.Fatal(err)
		}
		receipt := store.PostRecord{PublishID: draft.PublishIntent.ID, ReviewID: 10101, PostedAt: time.Now().UTC()}
		if err := book.FinishPublish(d101.ID, token, receipt, nil, true); err != nil {
			t.Fatal(err)
		}
		if err := book.ReleaseDraft(d101.ID, token); err != nil {
			t.Fatal(err)
		}
		key := state.NewPRKey("o", "r", 101)
		if book.HasOpenDraft(key) || !book.HasPendingDraft(key) {
			t.Fatal("a partial receipt needs reconciliation, not an open draft")
		}
		page, err := client.PendingDraftsPaged(ctx, 10, "")
		if err != nil || len(page.Drafts) != 1 || page.Drafts[0].Status != store.DraftPosted ||
			page.Drafts[0].ID != d101.ID || page.Drafts[0].PublishIntentID != receipt.PublishID {
			t.Fatalf("partial receipt missing from pending drafts: %+v, %v", page, err)
		}
		visible := func() bool {
			t.Helper()
			pulls, err := client.PRs(ctx)
			if err != nil {
				t.Fatal(err)
			}
			for _, pull := range pulls {
				if pull.Key == key {
					if pull.State != "closed" || pull.Reason != policy.ReasonClosed {
						t.Fatalf("lost close evidence: %+v", pull)
					}
					return true
				}
			}
			return false
		}
		if !visible() {
			t.Fatal("closed PR with posted receipt missing from /api/pulls")
		}
		partial, token, err := book.ClaimDraft(d101.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = book.ReleaseDraft(d101.ID, token) }()
		if partial.Posted == nil || partial.Posted.ReviewID != receipt.ReviewID || partial.PublishIntent == nil || partial.PublishIntent.ID != receipt.PublishID {
			t.Fatal("lost the original receipt")
		}
		if err := book.FinishPublish(d101.ID, token, receipt, nil, false); err != nil {
			t.Fatal(err)
		}
		if visible() {
			t.Fatal("fully reconciled closed PR remained in /api/pulls")
		}
	})
	if state104, ok := byNum[104]; !ok || state104 != "open" {
		t.Fatalf("open PR #104 should remain open at new head, got %+v", prs)
	}

	_, _, err = client.RequestReview(ctx, "o/r#221", state.ReviewParams{}, "tray")
	var apiErr *Error
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusConflict {
		t.Fatalf("RequestReview on still-closed PR #221 = %v, want HTTP 409 Conflict", err)
	}

	missing.Store(true)
	if _, _, err = client.RequestReview(ctx, "o/r#221", state.ReviewParams{}, "tray"); !errors.As(err, &apiErr) || apiErr.Status != http.StatusConflict {
		t.Fatalf("retry after 404 should preserve verified closed state; got %v", err)
	}
	missing.Store(false)
	reopen.Store(true)
	_, id, err := client.RequestReview(ctx, "o/r#221", state.ReviewParams{}, "tray")
	if err != nil || id == "" {
		t.Fatalf("RequestReview after PR #221 reopened = (%q, %v), want started attempt", id, err)
	}
	started := f.harness.AwaitStarted()
	f.harness.FinishAndWait(started.ID, engine.ExecResult{})
}
