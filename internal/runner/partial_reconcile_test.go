package runner

import (
	"errors"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/store"
)

func TestStartupReconcilesExistingManualIntentForPartialDraft(t *testing.T) {
	for _, lf := range ledgerFactories {
		t.Run(lf.name, func(t *testing.T) {
			head := strings.Repeat("a", 40)
			ts := newPostTestServer(t, head, "open")
			ts.loseReviewResponse = true
			ts.hideSubmittedReview = true
			db := lf.open(t)
			d := store.Draft{
				Owner: "o", Repo: "r", Number: 7, HeadSHA: head, Model: "model", Language: "en",
				Coverage: &store.CoverageSummary{Status: store.CoveragePartial, FailedDirections: 1},
			}
			if err := db.SaveDraft(&d); err != nil {
				t.Fatal(err)
			}
			deps := postDeps(db, ts)
			if _, err := Post(t.Context(), deps, d.ID, nil, confirmYes); !errors.Is(err, store.ErrPublishPending) {
				t.Fatalf("lost response: %v", err)
			}
			pending, err := db.LoadDraft(d.ID)
			if err != nil || pending.PublishIntent == nil {
				t.Fatalf("missing manual intent: %v", err)
			}
			deps.SkipDraft = true
			deps.AllowAutoPost = func(gh.PR) bool { return true }
			ts.mu.Lock()
			ts.hideSubmittedReview = false
			ts.mu.Unlock()
			if _, err := Post(t.Context(), deps, d.ID, nil, confirmYes); !errors.Is(err, ErrAutoPostSkipped) {
				t.Fatalf("unexpected new auto-post: %v", err)
			}
			result, err := Reconcile(t.Context(), deps, d.ID, pending.PublishIntent.ID)
			if err != nil || !result.Reconciled || result.ReviewID != 123 {
				t.Fatalf("reconciliation: %+v, %v", result, err)
			}
			saved, err := db.LoadDraft(d.ID)
			if err != nil || saved.Posted == nil || saved.PublishIntent != nil || saved.Posted.Verdict != "needs-decision" {
				t.Fatalf("missing or invalid receipt: %+v, %v", saved.Posted, err)
			}
			if _, posts := ts.counts(); posts != 1 {
				t.Fatalf("got %d submissions, want one", posts)
			}
		})
	}
}
