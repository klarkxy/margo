package engine

import (
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

func setAutoHold(h *harness, reason string) {
	h.watcher.mu.Lock()
	defer h.watcher.mu.Unlock()
	h.watcher.scopes["o/r"] = policy.RepoScope{Watched: true, WriteReview: true, AutoHoldReason: reason}
}

func decideAll(h *harness) {
	h.t.Helper()
	if err := h.engine.call(h.ctx, func() error {
		h.engine.reloadConfig()
		h.engine.decideAndDispatch(nil)
		return nil
	}); err != nil {
		h.t.Fatal(err)
	}
}

// deferredAttempt runs one watch review that completes while the repository is
// held, and returns the deferred attempt view.
func deferredAttempt(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t)
	h.cfg.Watch.AutoPost = true
	h.cfg.Watch.Debounce = "1ms"
	h.watcher.results = []watch.Result{pullResult("o/r", "o", "r", openPull(1, "me", "aaa111"))}
	h.start()
	t.Cleanup(h.stop)
	h.releasePoll()
	h.advance(2 * time.Millisecond)
	a := h.awaitStarted()
	setAutoHold(h, string(policy.ReasonScanUnverified))
	v := h.finishAndWait(a.ID, ExecResult{Draft: draftFor("o", "r", 1, "aaa111")})
	if v.Publish == nil || v.Publish.Status != publicationDeferred {
		t.Fatalf("publication = %+v, want deferred", v.Publish)
	}
	if len(v.Publish.Warnings) == 0 || !strings.Contains(v.Publish.Warnings[0], string(policy.ReasonScanUnverified)) {
		t.Fatalf("deferred publication lost the reason: %+v", v.Publish)
	}
	if len(h.publisher.posts) != 0 {
		t.Fatalf("auto-posted while held: %d", len(h.publisher.posts))
	}
	return h
}

func TestDeferredAutoPostPublishesOnceAfterHoldClears(t *testing.T) {
	h := deferredAttempt(t)
	attempt, _ := h.engine.Attempt(h.engine.Snapshot().PRs[0].Last.ID)

	// Still held: a decision round must not publish.
	decideAll(h)
	select {
	case id := <-h.publisher.posts:
		t.Fatalf("published while still held: %s", id)
	case <-time.After(200 * time.Millisecond):
	}

	setAutoHold(h, "")
	decideAll(h)
	select {
	case id := <-h.publisher.posts:
		if id != attempt.DraftID {
			t.Fatalf("posted draft %s, want %s", id, attempt.DraftID)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("deferred draft was never auto-posted after the hold cleared")
	}
	h.barrier()
	v := h.waitFinish(attempt.ID)
	if v.Publish == nil || v.Publish.Status != "posted" || v.Publish.ReviewID != 42 {
		t.Fatalf("publication after retry = %+v, want posted", v.Publish)
	}

	decideAll(h)
	select {
	case extra := <-h.publisher.posts:
		t.Fatalf("second auto-post of the same draft: %s", extra)
	case <-time.After(200 * time.Millisecond):
	}
}

func TestDeferredAutoPostAbandonedAfterHeadChange(t *testing.T) {
	h := deferredAttempt(t)
	key := state.NewPRKey("o", "r", 1)
	attemptID := h.engine.Snapshot().PRs[0].Last.ID
	setAutoHold(h, "")
	if err := h.injectOpenPull(key, openPull(1, "me", "bbb222")); err != nil {
		t.Fatal(err)
	}
	v, _ := h.engine.Attempt(attemptID)
	if v.Publish == nil || v.Publish.Status != publicationAbandoned {
		t.Fatalf("publication = %+v, want abandoned", v.Publish)
	}
	if len(v.Publish.Warnings) == 0 || !strings.Contains(v.Publish.Warnings[0], "head changed") {
		t.Fatalf("abandoned publication lost the reason: %+v", v.Publish)
	}
	select {
	case id := <-h.publisher.posts:
		t.Fatalf("posted a stale head: %s", id)
	case <-time.After(200 * time.Millisecond):
	}
}

func TestDeferredAutoPostAbandonedAfterManualDiscard(t *testing.T) {
	h := deferredAttempt(t)
	attemptID := h.engine.Snapshot().PRs[0].Last.ID
	draftID := h.engine.Snapshot().PRs[0].Last.DraftID
	if err := h.book.DiscardDraft(draftID); err != nil {
		t.Fatal(err)
	}
	setAutoHold(h, "")
	decideAll(h)
	v, _ := h.engine.Attempt(attemptID)
	if v.Publish == nil || v.Publish.Status != publicationAbandoned {
		t.Fatalf("publication = %+v, want abandoned", v.Publish)
	}
	if len(v.Publish.Warnings) == 0 || !strings.Contains(v.Publish.Warnings[0], store.DraftDiscarded) {
		t.Fatalf("abandoned publication lost the reason: %+v", v.Publish)
	}
	select {
	case id := <-h.publisher.posts:
		t.Fatalf("posted a discarded draft: %s", id)
	case <-time.After(200 * time.Millisecond):
	}
}

func TestDeferredAutoPostAbandonedWhenAutoPostDisabled(t *testing.T) {
	h := deferredAttempt(t)
	attemptID := h.engine.Snapshot().PRs[0].Last.ID
	h.cfg.Watch.AutoPost = false
	setAutoHold(h, "")
	decideAll(h)
	v, _ := h.engine.Attempt(attemptID)
	if v.Publish == nil || v.Publish.Status != publicationAbandoned {
		t.Fatalf("publication = %+v, want abandoned", v.Publish)
	}
	if len(v.Publish.Warnings) == 0 || !strings.Contains(v.Publish.Warnings[0], "auto-post is disabled") {
		t.Fatalf("abandoned publication lost the reason: %+v", v.Publish)
	}
	select {
	case id := <-h.publisher.posts:
		t.Fatalf("posted with auto-post disabled: %s", id)
	case <-time.After(200 * time.Millisecond):
	}
}

func TestDeferredAutoPostAbandonedWhenPullClosed(t *testing.T) {
	h := deferredAttempt(t)
	key := state.NewPRKey("o", "r", 1)
	attemptID := h.engine.Snapshot().PRs[0].Last.ID
	if err := h.engine.call(h.ctx, func() error { return h.engine.closePull(key) }); err != nil {
		t.Fatal(err)
	}
	decideAll(h)
	v, _ := h.engine.Attempt(attemptID)
	if v.Publish == nil || v.Publish.Status != publicationAbandoned {
		t.Fatalf("publication = %+v, want abandoned", v.Publish)
	}
	if len(v.Publish.Warnings) == 0 || !strings.Contains(v.Publish.Warnings[0], "closed") {
		t.Fatalf("abandoned publication lost the reason: %+v", v.Publish)
	}
	select {
	case id := <-h.publisher.posts:
		t.Fatalf("posted on a closed pull request: %s", id)
	case <-time.After(200 * time.Millisecond):
	}
}

func TestDeferredAutoPostResumesFromEventStreamAfterRestart(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.AutoPost = true
	draft := store.Draft{Owner: "o", Repo: "r", Number: 1, HeadSHA: "aaa111", Title: "review"}
	if err := h.book.SaveDraft(&draft); err != nil {
		t.Fatal(err)
	}
	id := "0000000000001dddd"
	at := h.clock.Now()
	for _, ev := range []state.AttemptEvent{
		{Ev: state.EvStarted, ID: id, At: at.Add(-2 * time.Minute), PR: "o/r#1", Head: "aaa111", Trigger: "watch"},
		{Ev: state.EvFinished, ID: id, At: at.Add(-time.Minute), Head: "aaa111", Outcome: state.OutcomeSucceeded, DraftID: draft.ID},
		{Ev: state.EvPublished, ID: id, At: at.Add(-time.Minute), DraftID: draft.ID, Publish: &state.Publication{
			Status:   publicationDeferred,
			Warnings: []string{"auto-post deferred: scan_unverified"},
		}},
	} {
		if err := h.store.AppendAttempt(ev); err != nil {
			t.Fatal(err)
		}
	}
	h.watcher.results = []watch.Result{pullResult("o/r", "o", "r", openPull(1, "me", "aaa111"))}
	h.start()
	defer h.stop()
	h.releasePoll()
	select {
	case posted := <-h.publisher.posts:
		if posted != draft.ID {
			t.Fatalf("posted draft %s, want %s", posted, draft.ID)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("deferred publication was not resumed after restart")
	}
	h.barrier()
	v := h.waitFinish(id)
	if v.Publish == nil || v.Publish.Status != "posted" {
		t.Fatalf("publication after restart = %+v, want posted", v.Publish)
	}
}
