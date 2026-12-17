package engine

import (
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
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

func expectNoPost(h *harness) {
	h.t.Helper()
	select {
	case id := <-h.publisher.posts:
		h.t.Fatalf("unexpected auto-post: %s", id)
	case <-time.After(200 * time.Millisecond):
	}
}

// deferredAttempt runs one watch review that completes while the repository is
// held, and returns the harness with the deferred attempt view.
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
	if v.Publish == nil || v.Publish.Status != PublicationDeferred {
		t.Fatalf("publication = %+v, want deferred", v.Publish)
	}
	if v.Publish.Reason != string(policy.ReasonScanUnverified) {
		t.Fatalf("deferred publication lost the structured reason: %+v", v.Publish)
	}
	if len(v.Publish.Warnings) != 0 {
		t.Fatalf("deferred publication kept prose warnings: %+v", v.Publish)
	}
	expectNoPost(h)
	return h
}

func lastAttemptID(h *harness) string {
	h.t.Helper()
	last := h.engine.Snapshot().PRs[0].Last
	if last == nil {
		h.t.Fatal("no finished attempt")
	}
	return last.ID
}

func assertAbandoned(t *testing.T, h *harness, id, reason string) {
	t.Helper()
	v, _ := h.engine.Attempt(id)
	if v.Publish == nil || v.Publish.Status != "skipped" || v.Publish.Reason != reason {
		t.Fatalf("publication = %+v, want skipped with reason %q", v.Publish, reason)
	}
	expectNoPost(h)
}

func TestDeferredAutoPostPublishesOnceAfterHoldClears(t *testing.T) {
	h := deferredAttempt(t)
	id := lastAttemptID(h)
	draftID := h.engine.Snapshot().PRs[0].Last.DraftID

	// Still held: a decision round must not publish.
	decideAll(h)
	expectNoPost(h)

	setAutoHold(h, "")
	decideAll(h)
	select {
	case posted := <-h.publisher.posts:
		if posted != draftID {
			t.Fatalf("posted draft %s, want %s", posted, draftID)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("deferred draft was never auto-posted after the hold cleared")
	}
	h.barrier()
	v := h.waitFinish(id)
	if v.Publish == nil || v.Publish.Status != "posted" || v.Publish.ReviewID != 42 {
		t.Fatalf("publication after retry = %+v, want posted", v.Publish)
	}

	decideAll(h)
	expectNoPost(h)
}

func TestDeferredAutoPostAbandonedAfterHeadChange(t *testing.T) {
	h := deferredAttempt(t)
	key := state.NewPRKey("o", "r", 1)
	id := lastAttemptID(h)
	setAutoHold(h, "")
	if err := h.injectOpenPull(key, openPull(1, "me", "bbb222")); err != nil {
		t.Fatal(err)
	}
	assertAbandoned(t, h, id, ReasonHeadChanged)
}

func TestDeferredAutoPostAbandonedAfterManualDiscard(t *testing.T) {
	h := deferredAttempt(t)
	id := lastAttemptID(h)
	draftID := h.engine.Snapshot().PRs[0].Last.DraftID
	if err := h.book.DiscardDraft(draftID); err != nil {
		t.Fatal(err)
	}
	setAutoHold(h, "")
	decideAll(h)
	assertAbandoned(t, h, id, ReasonDraftHandled)
}

func TestDeferredAutoPostAbandonedWhenAutoPostDisabled(t *testing.T) {
	h := deferredAttempt(t)
	id := lastAttemptID(h)
	h.cfg.Watch.AutoPost = false
	setAutoHold(h, "")
	decideAll(h)
	assertAbandoned(t, h, id, ReasonAutoPostDisabled)

	// Re-enabling auto-post must not revive the abandoned draft.
	h.cfg.Watch.AutoPost = true
	decideAll(h)
	expectNoPost(h)
}

func TestDeferredAutoPostAbandonedWhenPullClosed(t *testing.T) {
	h := deferredAttempt(t)
	key := state.NewPRKey("o", "r", 1)
	id := lastAttemptID(h)
	if err := h.engine.call(h.ctx, func() error { return h.engine.closePull(key) }); err != nil {
		t.Fatal(err)
	}
	decideAll(h)
	assertAbandoned(t, h, id, string(policy.ReasonClosed))
}

func TestDeferredAutoPostAbandonedWhenPullTurnsDraft(t *testing.T) {
	h := deferredAttempt(t)
	key := state.NewPRKey("o", "r", 1)
	id := lastAttemptID(h)
	setAutoHold(h, "")
	draft := openPull(1, "me", "aaa111")
	draft.Draft = true
	if err := h.injectOpenPull(key, draft); err != nil {
		t.Fatal(err)
	}
	assertAbandoned(t, h, id, string(policy.ReasonDraftPR))
}

func TestDeferredAutoPostWaitsForFirstObservationAfterRestart(t *testing.T) {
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
			Status: PublicationDeferred, Reason: string(policy.ReasonScanUnverified),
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

func TestTerminalAutoPostReasonsNeverDefer(t *testing.T) {
	for _, reason := range []policy.Reason{
		policy.ReasonAccessBlocked,
		policy.ReasonHeld,
		policy.ReasonClosed,
		policy.ReasonNotWatched,
		policy.ReasonWhoMismatch,
		policy.ReasonAuthorNotAllowed,
		policy.ReasonLockedNoAccess,
		policy.ReasonDraftPR,
		policy.ReasonManualRequest,
		"",
	} {
		if deferrableAutoPostReason(reason) {
			t.Fatalf("%q must not enter deferred", reason)
		}
	}
	for _, reason := range []policy.Reason{
		policy.ReasonPaused,
		policy.ReasonScanUnverified,
		policy.ReasonPartialDiscovery,
		policy.ReasonPersistenceFailed,
		policy.ReasonVerificationPending,
		policy.ReasonIdentityUnknown,
		policy.ReasonReviewersUnknown,
	} {
		if !deferrableAutoPostReason(reason) {
			t.Fatalf("%q must be deferrable", reason)
		}
	}
}

func TestAutoPostGateRefusesMovedHeadAndDraftPull(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.AutoPost = true
	h.watcher.results = []watch.Result{pullResult("o/r", "o", "r", openPull(1, "me", "aaa111"))}
	h.start()
	defer h.stop()
	h.releasePoll()
	key := state.NewPRKey("o", "r", 1)
	moved := gh.PR{Number: 1, State: "open", BaseRepo: "o/r", HeadSHA: "bbb222"}
	draft := gh.PR{Number: 1, State: "open", BaseRepo: "o/r", HeadSHA: "aaa111", Draft: true}
	if err := h.engine.call(h.ctx, func() error {
		pr := h.engine.pr(key)
		version := h.engine.pullVersion(key)
		if g := h.engine.autoPostGate(pr, key, version, policy.TriggerWatch, "aaa111", &moved); g.ok || g.reason != policy.Reason(ReasonHeadChanged) {
			t.Errorf("gate on a moved head = %+v, want head_changed refusal", g)
		}
		if g := h.engine.autoPostGate(pr, key, version, policy.TriggerWatch, "aaa111", &draft); g.ok || g.reason != policy.ReasonDraftPR {
			t.Errorf("gate on a draft pull = %+v, want draft_pr refusal", g)
		}
		closed := gh.PR{Number: 1, State: "closed", BaseRepo: "o/r", HeadSHA: "aaa111"}
		if g := h.engine.autoPostGate(pr, key, version, policy.TriggerWatch, "aaa111", &closed); g.ok || g.reason != policy.ReasonClosed {
			t.Errorf("gate on a closed pull = %+v, want closed refusal", g)
		}
		if g := h.engine.autoPostGate(pr, key, version, policy.TriggerWatch, "aaa111", nil); !g.ok {
			t.Errorf("gate on the current scope = %+v, want admitted", g)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestShutdownFinishingReviewDefersForNextStart(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.AutoPost = true
	h.cfg.Watch.Debounce = "1ms"
	h.watcher.results = []watch.Result{pullResult("o/r", "o", "r", openPull(1, "me", "aaa111"))}
	h.start()
	h.releasePoll()
	h.advance(2 * time.Millisecond)
	a := h.awaitStarted()
	if err := h.engine.call(h.ctx, func() error {
		h.engine.shutdown = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	v := h.finishAndWait(a.ID, ExecResult{Draft: draftFor("o", "r", 1, "aaa111")})
	if v.Publish == nil || v.Publish.Status != PublicationDeferred || v.Publish.Reason != ReasonShutdown {
		t.Fatalf("publication = %+v, want deferred(shutdown)", v.Publish)
	}
	if len(h.publisher.posts) != 0 {
		t.Fatalf("auto-posted during shutdown: %d", len(h.publisher.posts))
	}
	h.stopped = true
	h.cancel()
	select {
	case <-h.done:
	case <-time.After(5 * time.Second):
		t.Fatal("engine did not stop")
	}
	if !strings.Contains(v.Publish.Reason, ReasonShutdown) {
		t.Fatalf("reason = %q", v.Publish.Reason)
	}
}
