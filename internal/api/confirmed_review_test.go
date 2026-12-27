package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/engine/enginetest"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

func TestWorkbenchConfirmedPublication(t *testing.T) {
	for _, mode := range []string{"unchanged", "legacy", "comment", "body", "different selection", "new intent", "wrong account", "wrong head"} {
		t.Run(mode, func(t *testing.T) {
			f := newAPIFixtureOpts(t, enginetest.Options{Config: func(cfg *store.Config) {
				cfg.Watch.AutoPost = false
			}}, stubRepoInfo{})
			d := store.Draft{ID: "review-one", Owner: "o", Repo: "r", Number: 7, HeadSHA: "abc123", Language: "en"}
			if mode == "comment" || mode == "different selection" {
				d.Findings = inlineSeverityDraft(d.ID, "r").Findings[:1]
			}
			book := f.harness.Book
			if err := book.SaveDraft(&d); err != nil {
				t.Fatal(err)
			}
			var writes atomic.Int32
			remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					writes.Add(1)
				}
				switch r.Method + " " + r.URL.Path {
				case "GET /user":
					fmt.Fprint(w, `{"login":"reviewer","id":123}`)
				case "GET /repos/o/r/pulls/7":
					fmt.Fprint(w, `{"number":7,"base":{"repo":{"full_name":"o/r"}},"state":"open","head":{"sha":"abc123"}}`)
				case "POST /repos/o/r/pulls/7/reviews":
					var sent struct {
						Body   string
						Commit string `json:"commit_id"`
					}
					if err := json.NewDecoder(r.Body).Decode(&sent); err != nil || sent.Commit != d.HeadSHA || !strings.Contains(sent.Body, "Review:") {
						t.Errorf("payload: %+v %v", sent, err)
					}
					fmt.Fprint(w, `{"id":41,"html_url":"https://example.test/reviews/41","submitted_at":"2026-01-03T03:04:05Z"}`)
				default:
					t.Errorf("unexpected remote operation %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer remote.Close()
			backend := f.backend
			backend.GitHub = &gh.Client{BaseURL: remote.URL, HTTP: remote.Client()}
			server := httptest.NewServer(NewServer(backend).mux)
			defer server.Close()
			client := &Client{base: server.URL, http: server.Client()}
			ctx := t.Context()
			preview, err := client.DraftReview(ctx, d.ID, []string{})
			if err != nil || preview.Digest == "" {
				t.Fatalf("missing review binding: %+v %v", preview, err)
			}
			drops := []string{}
			login, head := "reviewer", d.HeadSHA
			switch mode {
			case "comment", "body":
				if mode == "comment" {
					if len(preview.Comments) != 1 {
						t.Fatalf("expected inline comment: %+v", preview)
					}
					d.Findings[0].Scenario = "Changed inline text"
				} else {
					d.Assessment = &finding.Assessment{Summary: "A new summary."}
				}
				if err := book.SaveDraft(&d); err != nil {
					t.Fatal(err)
				}
				after, err := client.DraftReview(ctx, d.ID, drops)
				if err != nil || preview.Digest == after.Digest || (mode == "comment" && preview.Body != after.Body) {
					t.Fatalf("incorrect change detection: %+v %v", after, err)
				}
			case "different selection":
				drops = []string{"fhigh"}
			case "new intent":
				_, token, err := book.ClaimDraft(d.ID)
				if err != nil {
					t.Fatal(err)
				}
				if _, err = book.BeginPublish(d.ID, token, store.PublishIntent{}); err != nil {
					t.Fatal(err)
				}
				if err = book.ReleaseDraft(d.ID, token); err != nil {
					t.Fatal(err)
				}
			case "wrong account":
				login = "other"
			case "wrong head":
				head = "abc456"
			}
			if mode == "legacy" {
				_, err = client.PostDraftAs(ctx, d.ID, drops, login, head)
			} else {
				_, err = client.PostDraftConfirmed(ctx, d.ID, drops, login, head, preview.Digest)
			}
			saved, loadErr := book.LoadDraft(d.ID)
			if loadErr != nil || saved.Posting {
				t.Fatalf("draft not released: %+v %v", saved, loadErr)
			}
			if mode == "unchanged" || mode == "legacy" {
				if err != nil || writes.Load() != 1 || saved.Posted == nil || saved.Posted.ReviewID != 41 {
					t.Fatalf("valid publication: %v, writes=%d, posted=%+v", err, writes.Load(), saved.Posted)
				}
				return
			}
			var refusal *Error
			if !errors.As(err, &refusal) || refusal.Status != http.StatusConflict || writes.Load() != 0 || saved.Posted != nil || (saved.PublishIntent != nil) != (mode == "new intent") {
				t.Fatalf("stale publication: %v, writes=%d, draft=%+v", err, writes.Load(), saved)
			}
		})
	}
}

func TestDraftTakeoverUpdatesWarmSummaryAndClearsRetry(t *testing.T) {
	f := newAPIFixtureOpts(t, enginetest.Options{NoAutoStart: true, Config: func(cfg *store.Config) {
		cfg.Watch.AutoPost = true
		cfg.GitHub.User = "me"
	}}, stubRepoInfo{})
	h := f.harness
	d := store.Draft{Owner: "o", Repo: "r", Number: 7, HeadSHA: "abc123"}
	if err := h.Book.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	now := h.Clock.Now()
	retry := now.Add(time.Hour)
	const id = "0000000000001dddd"
	for _, ev := range []state.AttemptEvent{
		{Ev: state.EvStarted, ID: id, At: now.Add(-time.Minute), PR: "o/r#7", Head: d.HeadSHA, Trigger: "watch"},
		{Ev: state.EvFinished, ID: id, At: now, Head: d.HeadSHA, Outcome: state.OutcomeSucceeded, DraftID: d.ID},
		{Ev: state.EvPublished, ID: id, At: now, DraftID: d.ID, Publish: &state.Publication{Status: engine.PublicationDeferred, Account: "me", Reason: "github_read_rate_limit", RetryAt: retry}},
	} {
		if err := h.Store.AppendAttempt(ev); err != nil {
			t.Fatal(err)
		}
	}
	h.Watcher.Results = []watch.Result{enginetest.PullResult("o/r", "o", "r", enginetest.OpenPull(7, "me", d.HeadSHA))}
	h.Start()
	h.ReleasePoll()
	client, err := DiscoverIn(f.state)
	if err != nil {
		t.Fatal(err)
	}
	fetch := func() store.DraftSummary {
		t.Helper()
		items, err := client.DraftsForTray(t.Context())
		if err != nil || len(items) != 1 || items[0].ID != d.ID {
			t.Fatalf("tray inventory: %+v, %v", items, err)
		}
		return items[0]
	}
	before := fetch()
	if before.PublishStatus != engine.PublicationDeferred || !before.CanTakeOver || !before.PublishRetryAt.Equal(retry) {
		t.Fatalf("missing plan: %+v", before)
	}
	if err := client.TakeOverDraft(t.Context(), d.ID, d.HeadSHA, "me"); err != nil {
		t.Fatal(err)
	}
	after := fetch()
	if after.Status != store.DraftOpen || after.CanTakeOver || after.PublishStatus != "skipped" || after.PublishReason != engine.ReasonManualTakeover || !after.PublishRetryAt.IsZero() {
		t.Fatalf("stale auto-post plan: %+v", after)
	}
}

func TestDraftTakeoverRejectsMissingQueueEntry(t *testing.T) {
	f := newAPIFixture(t)
	client, err := DiscoverIn(f.state)
	if err != nil {
		t.Fatal(err)
	}
	err = client.TakeOverDraft(t.Context(), "not-deferred", "abc", "me")
	var conflict *Error
	if !errors.As(err, &conflict) || conflict.Status != http.StatusConflict {
		t.Fatalf("stale takeover: %v", err)
	}
}
