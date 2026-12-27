package engine

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func TestDeferredReceiptWithPendingEffectsIsNotSuccess(t *testing.T) {
	h := deferredAttempt(t)
	at := h.engine.Snapshot().PRs[0].Last
	_, token, err := h.book.ClaimDraft(at.DraftID)
	if err != nil {
		t.Fatal(err)
	}
	intent, err := h.book.BeginPublish(at.DraftID, token, store.PublishIntent{})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.book.FinishPublish(at.DraftID, token, store.PostRecord{ReviewID: 123, PublishID: intent.ID}, nil, true); err != nil {
		t.Fatal(err)
	}
	if err := h.book.ReleaseDraft(at.DraftID, token); err != nil {
		t.Fatal(err)
	}
	setAutoHold(h, "")
	decideAll(h)
	got, _ := h.engine.Attempt(at.ID)
	if got.Publish == nil || got.Publish.Status != PublicationDeferred {
		t.Fatalf("settled pending receipt: %+v", got.Publish)
	}
	expectNoPost(h)
}

// Exercise startup recovery with a real journal, book and RunnerPublisher.
// The first process committed the review but not the label or reply.
func TestRestartReconcilesOnlyAsOriginalPublisher(t *testing.T) {
	for _, tc := range []struct {
		name   string
		viewer int64
		want   int32
	}{{"switched", 22, 0}, {"original", 11, 1}} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			d := store.Draft{Owner: "o", Repo: "r", Number: 7, HeadSHA: "abc", Language: "en",
				Rechecks: []finding.Recheck{{ID: "old", Status: finding.RecheckResolved, Note: "fixed"}}}
			if err := h.book.SaveDraft(&d); err != nil {
				t.Fatal(err)
			}
			_, token, err := h.book.ClaimDraft(d.ID)
			if err != nil {
				t.Fatal(err)
			}
			intent, err := h.book.BeginPublish(d.ID, token, store.PublishIntent{
				Verdict: "approved", Rechecks: d.Rechecks, ResolutionCommentIDs: map[string]int64{"old": 42},
			})
			if err != nil {
				t.Fatal(err)
			}
			rec := store.PostRecord{ReviewID: 123, PublisherID: 11, PostedAt: h.clock.Now(), PublishID: intent.ID,
				Verdict: intent.Verdict, Rechecks: d.Rechecks, HTMLURL: "https://example.test/review/123"}
			if err := h.book.FinishPublish(d.ID, token, rec, nil, true); err != nil {
				t.Fatal(err)
			}
			if err := h.book.ReleaseDraft(d.ID, token); err != nil {
				t.Fatal(err)
			}
			h.book, err = state.OpenBook(h.store, h.clock.Now)
			if err != nil {
				t.Fatal(err)
			}
			h.engine.book = h.book
			var labels, replies atomic.Int32
			remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET /user":
					fmt.Fprintf(w, `{"id":%d,"login":"viewer%d"}`, tc.viewer, tc.viewer)
				case "GET /repos/o/r/labels":
					fmt.Fprint(w, `[{"name":"reviewed"}]`)
				case "GET /repos/o/r/issues/7/labels", "GET /repos/o/r/pulls/7/comments":
					fmt.Fprint(w, "[]")
				case "POST /repos/o/r/issues/7/labels":
					labels.Add(1)
					fmt.Fprint(w, "[]")
				case "POST /graphql":
					fmt.Fprint(w, `{"data":{"repository":{"pullRequest":{"reviewThreads":{"pageInfo":{"hasNextPage":false},"nodes":[]}}}}}`)
				case "POST /repos/o/r/pulls/7/comments/42/replies":
					replies.Add(1)
					fmt.Fprint(w, `{"id":77}`)
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer remote.Close()
			h.cfg.Labels.Approved = "reviewed"
			h.engine.publisher = RunnerPublisher{Book: h.book, GitHub: &gh.Client{BaseURL: remote.URL, HTTP: remote.Client()},
				LoadForPost: func() (store.Config, error) { return h.cfg, nil }}
			h.start()
			defer h.stop()
			h.waitPubsIdle()
			saved, err := h.book.LoadDraft(d.ID)
			if err != nil || saved.Posted == nil || saved.Posted.ReviewID != rec.ReviewID || saved.Posting {
				t.Fatalf("lost receipt or leaked claim: %+v %v", saved, err)
			}
			if labels.Load() != tc.want || replies.Load() != tc.want || (saved.PublishIntent != nil) != (tc.want == 0) {
				t.Fatalf("viewer=%d publisher=%d label writes=%d reply writes=%d pending=%t", tc.viewer, rec.PublisherID, labels.Load(), replies.Load(), saved.PublishIntent != nil)
			}
			if tc.want == 0 && (saved.PublishIntent.ID != intent.ID || saved.PublishIntent.LabelsSynced || saved.PublishIntent.ResolutionCommentIDs["old"] != 42) {
				t.Fatal("unverified recovery mutated pending work")
			}
		})
	}
}
