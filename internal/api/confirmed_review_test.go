package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/engine/enginetest"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/sink"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

func TestWorkbenchConfirmedPublication(t *testing.T) {
	for _, mode := range []string{"unchanged", "legacy", "comment", "body", "different selection", "new intent", "wrong account", "rotated during confirmation", "wrong head", "thread changed", "truncated", "tail changed"} {
		t.Run(mode, func(t *testing.T) {
			f := newAPIFixtureOpts(t, enginetest.Options{Config: func(cfg *store.Config) {
				cfg.Watch.AutoPost = false
			}}, stubRepoInfo{})
			d := store.Draft{ID: "review-one", Owner: "o", Repo: "r", Number: 7, HeadSHA: "abc123", Language: "en"}
			if mode == "comment" || mode == "different selection" {
				d.Findings = inlineSeverityDraft(d.ID, "r").Findings[:1]
			}
			book := f.harness.Book
			entry := store.PRFinding{Repo: "o/r", Number: 7, Finding: inlineSeverityDraft(d.ID, "r").Findings[0], Status: store.PRFindingOpen, CommentID: 42}
			switch mode {
			case "thread changed":
				d.Rechecks = []finding.Recheck{{ID: entry.Finding.ID, Status: finding.RecheckResolved}}
				if err := book.UpsertPRFindings([]store.PRFinding{entry}); err != nil {
					t.Fatal(err)
				}
			case "truncated", "tail changed":
				d.Findings = []finding.Finding{entry.Finding}
				d.Findings[0].Inline = false
				d.Findings[0].Scenario = strings.Repeat("界", 70000) + "omitted-end"
			}
			if err := book.SaveDraft(&d); err != nil {
				t.Fatal(err)
			}
			var writes, users atomic.Int32
			var sentBody atomic.Value
			var remoteClient *gh.Client
			remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					writes.Add(1)
				}
				switch r.Method + " " + r.URL.Path {
				case "GET /user":
					if mode == "rotated during confirmation" {
						if users.Add(1) > 1 {
							http.Error(w, "refresh", http.StatusUnauthorized)
							return
						}
						// The initial check succeeds with the old credential,
						// while a second request rotates the shared client.
						if _, err := remoteClient.CurrentUser(t.Context()); err == nil {
							t.Error("expected a simulated 401")
						}
					}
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
					sentBody.Store(sent.Body)
					fmt.Fprint(w, `{"id":41,"html_url":"https://example.test/reviews/41","submitted_at":"2026-01-03T03:04:05Z"}`)
				default:
					t.Errorf("unexpected remote operation %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer remote.Close()
			backend := f.backend
			remoteClient = &gh.Client{BaseURL: remote.URL, HTTP: remote.Client()}
			if mode == "rotated during confirmation" {
				remoteClient.Token = "mock-old"
				remoteClient.TokenFunc = func(context.Context) (string, error) { return "mock-new", nil }
			}
			backend.GitHub = remoteClient
			server := httptest.NewServer(NewServer(backend).mux)
			defer server.Close()
			client := &Client{base: server.URL, http: server.Client()}
			ctx := t.Context()
			preview, err := client.DraftReview(ctx, d.ID, []string{})
			if err != nil || preview.Digest == "" {
				t.Fatalf("missing review binding: %+v %v", preview, err)
			}
			drops := []string{}
			var newerID string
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
			case "tail changed":
				d.Findings[0].Scenario += " changed"
				if err := book.SaveDraft(&d); err != nil {
					t.Fatal(err)
				}
				after, err := client.DraftReview(ctx, d.ID, drops)
				if err != nil || !preview.BodyTruncated || after.Body != preview.Body || after.Digest == preview.Digest {
					t.Fatalf("edits beyond the body limit must invalidate confirmation: %v", err)
				}
			case "thread changed":
				entry.CommentID = 99
				entry.LastCheckedHead = "abc456"
				if err := book.UpsertPRFindings([]store.PRFinding{entry}); err != nil {
					t.Fatal(err)
				}
				after, err := client.DraftReview(ctx, d.ID, drops)
				if err != nil || preview.ResolutionReplies != 1 || after.Body != preview.Body || after.Digest == preview.Digest {
					t.Fatalf("reply retargeting not bound independently of body: %v", err)
				}
			case "different selection":
				drops = []string{"fhigh"}
			case "new intent":
				_, token, err := book.ClaimDraft(d.ID)
				if err != nil {
					t.Fatal(err)
				}
				newer, err := book.BeginPublish(d.ID, token, store.PublishIntent{})
				if err != nil {
					t.Fatal(err)
				}
				newerID = newer.ID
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
			if mode == "truncated" {
				body, _ := sentBody.Load().(string)
				if err != nil || !preview.BodyTruncated || strings.Contains(preview.Body, "omitted-end") ||
					!strings.HasPrefix(body, preview.Body+"\n\n<!-- margo-publish:") || utf8.RuneCountInString(body) > 65535 || writes.Load() != 1 {
					t.Fatalf("preview and final review differ: %v, preview=%d sent=%d", err, utf8.RuneCountInString(preview.Body), utf8.RuneCountInString(body))
				}
				return
			}
			if mode == "unchanged" || mode == "legacy" {
				if err != nil || writes.Load() != 1 || saved.Posted == nil || saved.Posted.ReviewID != 41 {
					t.Fatalf("valid publication: %v, writes=%d, posted=%+v", err, writes.Load(), saved.Posted)
				}
				return
			}
			var refusal *Error
			if !errors.As(err, &refusal) || refusal.Status != http.StatusConflict || writes.Load() != 0 || saved.Posted != nil || (saved.PublishIntent != nil) != (mode == "new intent") ||
				saved.PublishIntent != nil && saved.PublishIntent.ID != newerID {
				t.Fatalf("stale publication: %v, writes=%d, draft=%+v", err, writes.Load(), saved)
			}
		})
	}
}

func TestConfirmedReconciliationRechecksIdentityWithSavedReceipt(t *testing.T) {
	f := newAPIFixture(t)
	book := f.harness.Book
	d := store.Draft{Owner: "o", Repo: "r", Number: 7, HeadSHA: "h"}
	if err := book.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	_, token, err := book.ClaimDraft(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	intent, err := book.BeginPublish(d.ID, token, store.PublishIntent{})
	if err != nil {
		t.Fatal(err)
	}
	rec := store.PostRecord{PublishID: intent.ID, ReviewID: 123, PostedAt: time.Now()}
	if err := book.FinishPublish(d.ID, token, rec, nil, true); err != nil {
		t.Fatal(err)
	}
	if err := book.ReleaseDraft(d.ID, token); err != nil {
		t.Fatal(err)
	}
	var checks, lists atomic.Int32
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" && r.URL.Path == "/repos/o/r/pulls/7/reviews" {
			lists.Add(1)
			// A legacy receipt has no publisher ID. The exact submitted
			// review must also belong to the confirmed account.
			fmt.Fprintf(w, `[{"id":123,"user":{"id":123,"login":"bob"},"state":"COMMENTED","commit_id":"h","submitted_at":"2026-01-03T03:04:05Z","body":%q}]`, sink.PublishMarker(intent.ID))
			return
		}
		if r.Method == "GET" && r.URL.Path == "/user" {
			checks.Add(1)
			fmt.Fprint(w, `{"login":"bob","id":123}`)
			return
		}
		t.Errorf("unexpected remote operation %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	}))
	defer remote.Close()
	backend := f.backend
	backend.GitHub = &gh.Client{BaseURL: remote.URL, HTTP: remote.Client()}
	server := httptest.NewServer(NewServer(backend).mux)
	defer server.Close()
	client := &Client{base: server.URL, http: server.Client()}
	_, err = client.ReconcileDraftAs(t.Context(), d.ID, intent.ID, "alice")
	var conflict *Error
	got, readErr := book.LoadDraft(d.ID)
	if !errors.As(err, &conflict) || conflict.Status != http.StatusConflict || checks.Load() != 1 || lists.Load() != 0 ||
		readErr != nil || got.Posting || got.PublishIntent == nil || got.PublishIntent.ID != intent.ID {
		t.Fatalf("wrong account could repair saved review: %v %v", err, readErr)
	}
	result, err := client.ReconcileDraftAs(t.Context(), d.ID, intent.ID, "BOB")
	if err != nil || !result.Reconciled || result.ReviewID != 123 || checks.Load() != 3 || lists.Load() != 1 {
		t.Fatalf("correctly confirmed repair: %+v %v", result, err)
	}
}

func TestDraftPreviewPreviouslyPostedAndHistoricalMetadata(t *testing.T) {
	f := newAPIFixtureOpts(t, enginetest.Options{Config: func(c *store.Config) { c.InlineMinSeverity = store.InlineMinSeverityWarning }}, stubRepoInfo{})
	d := inlineSeverityDraft("preview-metadata", "r")
	d.PendingRechecks = []string{"waiting", "absent"}
	d.Rechecks = []finding.Recheck{{ID: "waiting", ExecutionFailed: true}}
	book := f.harness.Book
	if err := book.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	for i, finding := range d.Findings {
		entry := store.PRFinding{Repo: "o/r", Number: 7, Finding: finding, Status: store.PRFindingOpen, CommentID: int64(i + 42)}
		if err := book.UpsertPRFindings([]store.PRFinding{entry}); err != nil {
			t.Fatal(err)
		}
	}
	c, err := DiscoverIn(f.state)
	if err != nil {
		t.Fatal(err)
	}
	got, _, err := c.DraftPreview(t.Context(), d.ID, nil)
	if err != nil || !slices.Equal(got.PreviouslyPosted, []string{"finfo"}) {
		t.Fatalf("folded existing comments = %v, %v", got.PreviouslyPosted, err)
	}
	p, err := c.DraftReview(t.Context(), d.ID, nil)
	if err != nil || p.PendingRechecks != 2 || !slices.Equal(p.PendingRecheckIDs, d.PendingRechecks) || len(p.Comments) != 2 {
		t.Fatalf("historical metadata: %+v, %v", p, err)
	}
	d.PendingRechecks = nil
	if err := book.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	if err := book.MarkDraftPosted(d.ID, store.PostRecord{ReviewID: 123, Partial: true, Verdict: "changes_requested"}); err != nil {
		t.Fatal(err)
	}
	p, err = c.DraftReview(t.Context(), d.ID, nil)
	if err != nil || !p.Partial || p.PlannedVerdict != "changes_requested" || p.PendingRecheckIDs == nil || p.PendingRechecks != 0 {
		t.Fatalf("partial receipt metadata: %+v, %v", p, err)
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
	if before.ReviewLogin != "me" || before.PublishStatus != engine.PublicationDeferred || !before.TakeoverSupported || !before.CanTakeOver || !before.PublishRetryAt.Equal(retry) {
		t.Fatalf("missing plan: %+v", before)
	}
	if err := client.TakeOverDraft(t.Context(), d.ID, d.HeadSHA, "me"); err != nil {
		t.Fatal(err)
	}
	after := fetch()
	if after.ReviewLogin != "me" || after.Status != store.DraftOpen || after.CanTakeOver || after.PublishStatus != "skipped" || after.PublishReason != engine.ReasonManualTakeover || !after.PublishRetryAt.IsZero() {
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
