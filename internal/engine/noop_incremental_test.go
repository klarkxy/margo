package engine

import (
	"context"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/watch"
)

func TestEngineSkipsNoOpIncrementalAndRecordsCoveredHead(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.AutoPost = true
	h.cfg.Watch.Interval = "1m"
	h.cfg.Watch.Debounce = "1ms"
	noChecks := false
	h.cfg.Watch.WaitForChecks = &noChecks
	h.watcher.results = []watch.Result{
		{
			Me:      "me",
			Outcome: &watch.PollOutcome{},
			Repos: []watch.RepoPulls{{
				Repo: "o/r", Owner: "o", RepoName: "r",
				Pulls: []gh.Pull{openPull(1, "me", "h2")},
			}},
		},
		{
			Me:      "me",
			Outcome: &watch.PollOutcome{},
			Repos: []watch.RepoPulls{{
				Repo: "o/r", Owner: "o", RepoName: "r",
				Pulls: []gh.Pull{openPull(1, "me", "h2")},
			}},
		},
	}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)

	a := h.awaitStarted()
	if a.Trigger != policy.TriggerWatch || a.Head != "h2" {
		t.Fatalf("attempt = %+v, want watch on h2", a)
	}
	pull := openPull(1, "me", "h2")
	v := h.finishAndWait(a.ID, ExecResult{SkippedNoOp: true, Pull: &pull})
	if v.Outcome != state.OutcomeSucceeded {
		t.Fatalf("outcome = %q, want %q", v.Outcome, state.OutcomeSucceeded)
	}
	if v.DraftID != "" {
		t.Fatalf("DraftID = %q, want empty for no-op skip", v.DraftID)
	}
	if v.Publish == nil || v.Publish.Status != "skipped" {
		t.Fatalf("Publish = %+v, want skipped", v.Publish)
	}

	k := state.NewPRKey("o", "r", 1)
	tracked, _, reviewedHeads := h.book.Facts(k)
	coveredHeads := h.book.CoveredHeads(k)
	if !tracked || !coveredHeads["h2"] || reviewedHeads["h2"] {
		t.Fatalf("Facts/CoveredHeads = (tracked=%v reviewed=%v covered=%v), want h2 in coveredHeads only", tracked, reviewedHeads, coveredHeads)
	}

	// Verify persistence across reopening Book from disk.
	reopened, err := state.OpenBook(h.store, nil)
	if err != nil {
		t.Fatal(err)
	}
	tracked2, _, reviewedHeads2 := reopened.Facts(k)
	coveredHeads2 := reopened.CoveredHeads(k)
	if !tracked2 || !coveredHeads2["h2"] || reviewedHeads2["h2"] {
		t.Fatalf("reopened Facts/CoveredHeads = (tracked=%v reviewed=%v covered=%v), want h2 persisted in coveredHeads only", tracked2, reviewedHeads2, coveredHeads2)
	}

	// Subsequent poll on the same head must NOT start another watch review.
	h.advance(2 * time.Minute)
	h.releasePoll()
	h.advance(5 * time.Millisecond)
	h.expectNoStart()
	snap := h.engine.Snapshot()
	var found *PRView
	for i := range snap.PRs {
		if snap.PRs[i].Key == k {
			found = snap.PRs[i]
			break
		}
	}
	if found == nil || found.Running != nil {
		t.Fatalf("PR view = %+v, want idle", found)
	}
	if found.Reason != policy.ReasonAlreadyReviewed {
		t.Fatalf("Reason = %q, want ReasonAlreadyReviewed", found.Reason)
	}

	// Explicit manual request on the covered head MUST still run and produce a draft.
	if _, err := h.engine.Request(context.Background(), k, state.ReviewParams{}, "cli"); err != nil {
		t.Fatal(err)
	}
	manual := h.awaitStarted()
	if manual.Trigger != policy.TriggerManual {
		t.Fatalf("manual trigger = %q, want manual", manual.Trigger)
	}
	mv := h.finishAndWait(manual.ID, ExecResult{Draft: draftFor("o", "r", 1, "h2")})
	if mv.Outcome != state.OutcomeSucceeded || mv.DraftID == "" {
		t.Fatalf("manual finish = %+v, want succeeded with draft", mv)
	}
}
