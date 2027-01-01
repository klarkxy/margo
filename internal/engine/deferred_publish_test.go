package engine

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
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

func TestQueuedCLIAutoPostFollowsWatchRules(t *testing.T) {
	for _, mode := range []string{"enabled", "disabled", "local", "unwatched", "hold", "incomplete", "other-account"} {
		t.Run(mode, func(t *testing.T) {
			h := newHarness(t)
			h.cfg.Watch.AutoPost = mode != "disabled"
			h.cfg.Watch.Debounce = "1h"
			h.watcher.results = []watch.Result{pullResult("o/r", "o", "r", openPull(1, "me", "aaa111"))}
			h.start()
			defer h.stop()
			h.releasePoll()
			h.barrier()
			key := state.NewPRKey("o", "r", 1)
			req, err := h.engine.RequestReceipt(h.ctx, key, state.ReviewParams{FollowAutoPost: mode != "local"}, "cli", nil)
			if err != nil {
				t.Fatal(err)
			}
			a := h.awaitStarted()
			if a.Trigger != policy.TriggerManual || a.RequestID != req.RequestID || a.Params.FollowAutoPost != (mode != "local") {
				t.Fatalf("request mismatch: %+v", a)
			}
			draft := draftFor("o", "r", 1, "aaa111")
			switch mode {
			case "hold":
				setAutoHold(h, string(policy.ReasonScanUnverified))
			case "unwatched":
				h.watcher.mu.Lock()
				h.watcher.scopes["o/r"] = policy.RepoScope{Watched: false}
				h.watcher.mu.Unlock()
			case "incomplete":
				draft.IncompleteDirections = []string{"not completed"}
			case "other-account":
				if err := h.engine.call(h.ctx, func() error { h.engine.me = "someone-else"; return nil }); err != nil {
					t.Fatal(err)
				}
			}
			v := h.finishAndWait(a.ID, ExecResult{Draft: draft})
			if mode == "hold" {
				if v.Publish == nil || v.Publish.Status != PublicationDeferred {
					t.Fatalf("hold: %+v", v.Publish)
				}
				expectNoPost(h)
				if err := h.engine.call(h.ctx, func() error {
					h.engine.deferred = nil
					h.engine.restoreDeferredPublications()
					if d, ok := h.engine.deferred[a.ID]; !ok || d.trigger != policy.TriggerWatch {
						return fmt.Errorf("delivery eligibility lost after replay")
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				setAutoHold(h, "")
				decideAll(h)
			}
			if mode != "enabled" && mode != "hold" {
				expectNoPost(h)
				return
			}
			select {
			case id := <-h.publisher.posts:
				if id != v.DraftID {
					t.Fatalf("posted %s, expected %s", id, v.DraftID)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("no delivery: %+v", v.Publish)
			}
			h.waitPubsIdle()
			decideAll(h)
			expectNoPost(h)
		})
	}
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
	h.waitPubsIdle()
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
	draftID := h.engine.Snapshot().PRs[0].Last.DraftID
	setAutoHold(h, "")
	if err := h.injectOpenPull(key, openPull(1, "me", "bbb222")); err != nil {
		t.Fatal(err)
	}
	assertAbandoned(t, h, id, ReasonHeadChanged)
	saved, err := h.book.LoadDraft(draftID)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Status != store.DraftStale {
		t.Fatalf("head-changed abandoned draft status = %q, want %q", saved.Status, store.DraftStale)
	}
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
			Status: PublicationDeferred, Reason: string(policy.ReasonScanUnverified), Account: "me",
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

// A deferred draft must be abandoned on local facts alone, before any remote
// observation exists. Otherwise a draft handled or disabled while paused or
// before the first poll could still be published later.
func TestDeferredAutoPostAbandonedWithoutObservation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(h *harness, draftID string)
		reason string
	}{
		{
			name:   "manual discard",
			reason: ReasonDraftHandled,
			mutate: func(h *harness, draftID string) {
				if err := h.book.DiscardDraft(draftID); err != nil {
					h.t.Fatal(err)
				}
			},
		},
		{
			name:   "auto-post disabled",
			reason: ReasonAutoPostDisabled,
			mutate: func(h *harness, draftID string) {
				h.cfg.Watch.AutoPost = false
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.cfg.Watch.AutoPost = true
			draft := store.Draft{Owner: "o", Repo: "r", Number: 1, HeadSHA: "aaa111", Title: "review"}
			if err := h.book.SaveDraft(&draft); err != nil {
				t.Fatal(err)
			}
			id := "0000000000001eeee"
			at := h.clock.Now()
			for _, ev := range []state.AttemptEvent{
				{Ev: state.EvStarted, ID: id, At: at.Add(-2 * time.Minute), PR: "o/r#1", Head: "aaa111", Trigger: "watch"},
				{Ev: state.EvFinished, ID: id, At: at.Add(-time.Minute), Head: "aaa111", Outcome: state.OutcomeSucceeded, DraftID: draft.ID},
				{Ev: state.EvPublished, ID: id, At: at.Add(-time.Minute), DraftID: draft.ID, Publish: &state.Publication{
					Status: PublicationDeferred, Reason: ReasonShutdown, Account: "me",
				}},
			} {
				if err := h.store.AppendAttempt(ev); err != nil {
					t.Fatal(err)
				}
			}
			h.watcher.results = []watch.Result{pullResult("o/r", "o", "r", openPull(1, "me", "aaa111"))}
			h.start()
			defer h.stop()
			// Finish startup config reads but keep the first observation blocked.
			h.awaitPollStarted()
			h.barrier()
			tc.mutate(h, draft.ID)
			decideAll(h)
			assertAbandoned(t, h, id, tc.reason)
		})
	}
}

// A draft that already carries a posted receipt must keep it. A later retry
// must not read the non-open draft as manually handled.
func TestDeferredAutoPostKeepsReconciledPostedReceipt(t *testing.T) {
	h := deferredAttempt(t)
	id := lastAttemptID(h)
	draftID := h.engine.Snapshot().PRs[0].Last.DraftID
	setAutoHold(h, "")
	if err := h.engine.call(h.ctx, func() error {
		h.engine.recordReconciledPublish(draftID, store.PostRecord{ReviewID: 77, HTMLURL: "https://x/77"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	decideAll(h)
	v, _ := h.engine.Attempt(id)
	if v.Publish == nil || v.Publish.Status != "posted" || v.Publish.ReviewID != 77 {
		t.Fatalf("publication = %+v, want posted receipt 77", v.Publish)
	}
	expectNoPost(h)
}

// A draft that still carries an unconfirmed publish intent belongs to
// reconciliation. The deferral must wait instead of abandoning it.
func TestDeferredAutoPostWaitsForPendingIntent(t *testing.T) {
	h := deferredAttempt(t)
	id := lastAttemptID(h)
	draftID := h.engine.Snapshot().PRs[0].Last.DraftID
	setAutoHold(h, "")
	claimed, token, err := h.book.ClaimDraft(draftID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.book.BeginPublish(claimed.ID, token, store.PublishIntent{}); err != nil {
		t.Fatal(err)
	}
	_ = h.book.ReleaseDraft(claimed.ID, token)
	decideAll(h)
	v, _ := h.engine.Attempt(id)
	if v.Publish == nil || v.Publish.Status != PublicationDeferred {
		t.Fatalf("publication = %+v, want still deferred", v.Publish)
	}
	expectNoPost(h)
}

// The production publisher reads the live pull before it calls the gate, so
// its remote refusals must carry the same reasons the gate reports.
func TestRunnerPublisherMapsRemoteRefusalsToGateReasons(t *testing.T) {
	for _, tc := range []struct {
		name       string
		state      string
		head       string
		draft      bool
		wantReason string
	}{
		{name: "closed", state: "closed", head: "aaa111", wantReason: string(policy.ReasonClosed)},
		{name: "head moved", state: "open", head: "bbb222", wantReason: ReasonHeadChanged},
		{name: "draft pull", state: "open", head: "aaa111", draft: true, wantReason: string(policy.ReasonDraftPR)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/repos/o/r/pulls/1" {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
					return
				}
				fmt.Fprintf(w, `{"number":1,"state":%q,"draft":%t,"base":{"repo":{"full_name":"o/r"}},"head":{"sha":%q},"user":{"login":"author"},"author_association":"MEMBER","requested_reviewers":[]}`,
					tc.state, tc.draft, tc.head)
			}))
			defer server.Close()
			h := newHarness(t)
			draft := draftFor("o", "r", 1, "aaa111")
			if err := h.book.SaveDraft(draft); err != nil {
				t.Fatal(err)
			}
			cfg := store.DefaultConfig()
			cfg.GitHub.User = "me"
			cfg.Watch.AutoPost = true
			pub := RunnerPublisher{
				GitHub:      &gh.Client{User: "me", BaseURL: server.URL, HTTP: server.Client()},
				Book:        h.book,
				LoadForPost: func() (store.Config, error) { return cfg, nil },
			}
			res := pub.AutoPost(context.Background(), draft.ID, func(gh.PR, store.Config) bool { return true })
			if res.Status != "skipped" || res.Reason != tc.wantReason {
				t.Fatalf("AutoPost = %+v, want skipped with reason %q", res, tc.wantReason)
			}
		})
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
		if g := h.engine.autoPostGate(pr, key, version, policy.TriggerWatch, "aaa111", &moved, h.cfg); g.ok || g.reason != policy.Reason(ReasonHeadChanged) {
			t.Errorf("gate on a moved head = %+v, want head_changed refusal", g)
		}
		if g := h.engine.autoPostGate(pr, key, version, policy.TriggerWatch, "aaa111", &draft, h.cfg); g.ok || g.reason != policy.ReasonDraftPR {
			t.Errorf("gate on a draft pull = %+v, want draft_pr refusal", g)
		}
		closed := gh.PR{Number: 1, State: "closed", BaseRepo: "o/r", HeadSHA: "aaa111"}
		if g := h.engine.autoPostGate(pr, key, version, policy.TriggerWatch, "aaa111", &closed, h.cfg); g.ok || g.reason != policy.ReasonClosed {
			t.Errorf("gate on a closed pull = %+v, want closed refusal", g)
		}
		if g := h.engine.autoPostGate(pr, key, version, policy.TriggerWatch, "aaa111", nil, h.cfg); !g.ok {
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
