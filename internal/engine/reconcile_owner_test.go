package engine

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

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
	if err := h.engine.call(h.ctx, func() error {
		h.engine.pr(state.NewPRKey("o", "r", 1)).obs.HeadSHA = "new-head"
		h.engine.decideAndDispatch(nil)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got, _ := h.engine.Attempt(at.ID); got.Publish == nil || got.Publish.Status != PublicationDeferred {
		t.Fatalf("new head hid a pending receipt: %+v", got.Publish)
	}
}

func TestLateReconciliationCannotSettleReplacementReceipt(t *testing.T) {
	h := deferredAttempt(t)
	at := h.engine.Snapshot().PRs[0].Last
	_, token, err := h.book.ClaimDraft(at.DraftID)
	if err != nil {
		t.Fatal(err)
	}
	old, err := h.book.BeginPublish(at.DraftID, token, store.PublishIntent{})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.book.ReleaseDraft(at.DraftID, token); err != nil {
		t.Fatal(err)
	}
	// A client switch cannot start recovery of an ambiguous submission.
	h.engine.GitHubChanged()
	h.waitPubsIdle()
	if len(h.publisher.reconciles) != 0 {
		t.Fatal("account switch retried an unconfirmed review")
	}
	h.publisher.reconcileFn = func(_ context.Context, id, intent string) error {
		_, claim, err := h.book.ClaimDraft(id)
		if err != nil {
			return err
		}
		defer func() { _ = h.book.ReleaseDraft(id, claim) }()
		if err := h.book.CancelPublish(id, claim, intent); err != nil {
			return err
		}
		// The next publication already has its own receipt and outstanding
		// effects by the time the old success reaches the actor.
		next, err := h.book.BeginPublish(id, claim, store.PublishIntent{})
		if err != nil {
			return err
		}
		return h.book.FinishPublish(id, claim, store.PostRecord{PublishID: next.ID, ReviewID: 234, PublisherID: 11}, nil, true)
	}
	if err := h.engine.call(h.ctx, func() error {
		h.engine.queuePendingReconciles(false)
		h.engine.resumeReconciles()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	h.waitPubsIdle()
	d, err := h.book.LoadDraft(at.DraftID)
	got, _ := h.engine.Attempt(at.ID)
	if err != nil || d.PublishIntent == nil || d.PublishIntent.ID == old.ID || d.Posted == nil || d.Posted.PublishID != d.PublishIntent.ID ||
		got.Publish == nil || got.Publish.Status != PublicationDeferred || len(h.publisher.reconciles) != 1 {
		t.Fatalf("stale confirmation affected the new publication: %+v %+v %v", got.Publish, d.Posted, err)
	}
}

// Exercise startup recovery with a real journal, book and RunnerPublisher.
// The first process committed the review but not the label or reply.
func TestRestartReconcilesOnlyAsOriginalPublisher(t *testing.T) {
	original := reconcileBackoffs
	reconcileBackoffs = []time.Duration{time.Millisecond, time.Millisecond}
	t.Cleanup(func() { reconcileBackoffs = original })
	for _, tc := range []struct {
		name   string
		viewer int64
		want   int32
	}{
		{"switched", 22, 0}, {"original", 11, 1}, {"switch-in-flight", 22, 1},
		{"rotated", 11, 1}, {"rotated-foreign", 11, 0}, {"continuous-rotation", 11, 0},
	} {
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
			var client *gh.Client
			var labels, replies, checks, rotations atomic.Int32
			var refreshing atomic.Bool
			var viewer atomic.Int64
			viewer.Store(tc.viewer)
			remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET /user":
					if refreshing.Swap(false) {
						http.Error(w, "rotate", http.StatusUnauthorized)
						return
					}
					checks.Add(1)
					id := viewer.Load()
					if tc.name == "switch-in-flight" && id == 22 {
						viewer.Store(11)
						h.engine.GitHubChanged()
						h.engine.GitHubChanged()
					}
					fmt.Fprintf(w, `{"id":%d,"login":"viewer%d"}`, id, id)
				case "GET /repos/o/r/labels":
					fmt.Fprint(w, `[{"name":"reviewed"}]`)
				case "GET /repos/o/r/issues/7/labels":
					// Another request refreshes the shared client between the
					// author check and the first label write.
					if tc.name == "continuous-rotation" || (tc.name == "rotated" || tc.name == "rotated-foreign") && rotations.Load() == 0 {
						refreshing.Store(true)
						if _, err := client.CurrentUser(t.Context()); err == nil {
							t.Error("expected simulated 401")
						}
						if tc.name == "rotated-foreign" {
							viewer.Store(22)
						}
					}
					fmt.Fprint(w, "[]")
				case "GET /repos/o/r/pulls/7/comments":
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
			client = &gh.Client{BaseURL: remote.URL, HTTP: remote.Client(), Token: "initial", TokenFunc: func(context.Context) (string, error) {
				return fmt.Sprintf("test-%d", rotations.Add(1)), nil
			}}
			h.engine.publisher = RunnerPublisher{Book: h.book, GitHub: client,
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
			switch tc.name {
			case "switched":
				decideAll(h)
				h.waitPubsIdle()
				if checks.Load() != 1 {
					t.Fatal("ordinary scheduling retried a foreign receipt")
				}
				viewer.Store(11)
				if err := h.engine.call(h.ctx, func() error {
					h.cfg.GitHub.User = "viewer11"
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				h.engine.ConfigChanged()
				h.waitPubsIdle()
				saved, err = h.book.LoadDraft(d.ID)
				if err != nil || saved.Posting || saved.PublishIntent != nil || saved.Posted == nil || saved.Posted.ReviewID != rec.ReviewID ||
					labels.Load() != 1 || replies.Load() != 1 || checks.Load() != 2 {
					t.Fatalf("account restoration: labels=%d replies=%d checks=%d err=%v", labels.Load(), replies.Load(), checks.Load(), err)
				}
			case "switch-in-flight":
				if checks.Load() != 2 {
					t.Fatalf("switches did not coalesce: checks=%d", checks.Load())
				}
			case "rotated", "rotated-foreign":
				if checks.Load() != 2 || rotations.Load() != 1 {
					t.Fatalf("expected one fresh revalidation: checks=%d rotations=%d", checks.Load(), rotations.Load())
				}
			case "continuous-rotation":
				decideAll(h)
				h.waitPubsIdle()
				if got := int(rotations.Load()); got != len(reconcileBackoffs)+1 {
					t.Fatalf("expected bounded rotation recovery, attempts=%d", got)
				}
			}
		})
	}
}
