package engine

import (
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

func requireIncompleteSkip(t *testing.T, p *state.Publication) {
	t.Helper()
	if p == nil || p.Status != "skipped" || p.Reason != ReasonDraftIncomplete || len(p.Warnings) == 0 || p.Warnings[0] == "" {
		t.Fatalf("incomplete publication lacks reason or warning: %+v", p)
	}
}

func TestFailedRecheckSkipsAutomaticPublication(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.AutoPost = true
	h.cfg.Watch.Debounce = "1ms"
	h.watcher.results = []watch.Result{pullResult("o/r", "o", "r", openPull(1, "me", "aaa111"))}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)
	a := h.awaitStarted()
	d := draftFor("o", "r", 1, "aaa111")
	d.Rechecks = []finding.Recheck{{ID: "f1", Status: finding.RecheckUnclear, Kind: finding.KindInvestigate, Severity: finding.SeverityInfo, ExecutionFailed: true}}
	view := h.finishAndWait(a.ID, ExecResult{Draft: d})
	requireIncompleteSkip(t, view.Publish)
	expectNoPost(h)
	saved, err := h.book.LoadDraft(view.DraftID)
	if err != nil || saved.Status != store.DraftOpen || !store.SummarizeDraft(saved, false).Incomplete {
		t.Fatalf("draft did not remain local and incomplete: %+v err=%v", saved, err)
	}
}

func TestDeferredPublicationRechecksSavedDraft(t *testing.T) {
	h := deferredAttempt(t)
	id := lastAttemptID(h)
	view, _ := h.engine.Attempt(id)
	draft, err := h.book.LoadDraft(view.DraftID)
	if err != nil {
		t.Fatal(err)
	}
	draft.Rechecks = []finding.Recheck{{ID: "f1", Status: finding.RecheckUnclear, ExecutionFailed: true}}
	if err := h.book.SaveDraft(&draft); err != nil {
		t.Fatal(err)
	}
	setAutoHold(h, "")
	decideAll(h)
	h.barrier()
	view, _ = h.engine.Attempt(id)
	requireIncompleteSkip(t, view.Publish)
	expectNoPost(h)
}

func TestPublisherReportsIncompleteDraftAtPreflightAndClaim(t *testing.T) {
	for _, atClaim := range []bool{false, true} {
		h := newHarness(t)
		h.cfg.Watch.AutoPost = true
		draft := draftFor("o", "r", 1, "aaa111")
		failed := []finding.Recheck{{ID: "f1", Status: finding.RecheckUnclear, ExecutionFailed: true}}
		if !atClaim {
			draft.Rechecks = failed
		}
		if err := h.book.SaveDraft(draft); err != nil {
			t.Fatal(err)
		}
		checked := false
		publisher := RunnerPublisher{Book: h.book, LoadForPost: func() (store.Config, error) { return h.cfg, nil }, GitHubFunc: func() *gh.Client {
			checked = true
			// Change the draft between the optimistic read and the claim.
			draft.Rechecks = failed
			if err := h.book.SaveDraft(draft); err != nil {
				t.Fatal(err)
			}
			return nil
		}}
		result := publisher.AutoPost(t.Context(), draft.ID, nil)
		requireIncompleteSkip(t, &result)
		if checked != atClaim {
			t.Fatalf("atClaim=%v, reached claim=%v", atClaim, checked)
		}
		saved, err := h.book.LoadDraft(draft.ID)
		if err != nil || saved.Posting || saved.PublishIntent != nil || saved.Posted != nil {
			t.Fatalf("blocked post changed publication state: draft=%+v err=%v", saved, err)
		}
	}
}
