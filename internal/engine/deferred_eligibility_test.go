package engine

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

// A cancel recorded while the publication waits is final for the draft's
// head. Clearing the hold afterwards must not revive it.
func TestDeferredAutoPostAbandonedAfterCancel(t *testing.T) {
	h := deferredAttempt(t)
	key := state.NewPRKey("o", "r", 1)
	id := lastAttemptID(h)
	if err := h.engine.Cancel(h.ctx, key); err != nil {
		t.Fatal(err)
	}
	// Clearing the hold must not turn the canceled draft into a review.
	setAutoHold(h, "")
	decideAll(h)
	expectNoPost(h)
	assertAbandoned(t, h, id, ReasonCanceledHead)

	// A later round must not publish it either.
	decideAll(h)
	assertAbandoned(t, h, id, ReasonCanceledHead)
}

// A draft produced by one account may not be published by another after the
// hold clears.
func TestDeferredAutoPostAbandonedAfterAccountSwitch(t *testing.T) {
	h := deferredAttempt(t)
	id := lastAttemptID(h)
	if err := h.engine.call(h.ctx, func() error {
		h.engine.me = "someone-else"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// The old draft must not go out under the new account.
	setAutoHold(h, "")
	decideAll(h)
	expectNoPost(h)
	assertAbandoned(t, h, id, ReasonAccountChanged)
}

// A journal written without a publishing account cannot prove which account
// produced the draft, so a restart must not auto-post it.
func TestDeferredAutoPostAbandonedWhenAccountUnverifiedOnRestart(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.AutoPost = true
	draft := store.Draft{Owner: "o", Repo: "r", Number: 1, HeadSHA: "aaa111", Title: "review"}
	if err := h.book.SaveDraft(&draft); err != nil {
		t.Fatal(err)
	}
	id := "0000000000001abab"
	at := h.clock.Now()
	for _, ev := range []state.AttemptEvent{
		{Ev: state.EvStarted, ID: id, At: at.Add(-2 * time.Minute), PR: "o/r#1", Head: "aaa111", Trigger: "watch"},
		{Ev: state.EvFinished, ID: id, At: at.Add(-time.Minute), Head: "aaa111", Outcome: state.OutcomeSucceeded, DraftID: draft.ID},
		{Ev: state.EvPublished, ID: id, At: at.Add(-time.Minute), DraftID: draft.ID, Publish: &state.Publication{
			Status: PublicationDeferred, Reason: "github_read_server",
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
	assertAbandoned(t, h, id, ReasonAccountUnverified)
}

// When a dedicated GitHub user is configured, restoring a legacy/untagged
// deferred publication after restart uses the configured account rather than
// abandoning it before config is loaded.
func TestDeferredAutoPostRestoresConfiguredAccountAcrossRestart(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.AutoPost = true
	h.cfg.GitHub.User = "me"
	draft := store.Draft{Owner: "o", Repo: "r", Number: 1, HeadSHA: "aaa111", Title: "review"}
	if err := h.book.SaveDraft(&draft); err != nil {
		t.Fatal(err)
	}
	id := "0000000000001abac"
	at := h.clock.Now()
	for _, ev := range []state.AttemptEvent{
		{Ev: state.EvStarted, ID: id, At: at.Add(-2 * time.Minute), PR: "o/r#1", Head: "aaa111", Trigger: "watch"},
		{Ev: state.EvFinished, ID: id, At: at.Add(-time.Minute), Head: "aaa111", Outcome: state.OutcomeSucceeded, DraftID: draft.ID},
		{Ev: state.EvPublished, ID: id, At: at.Add(-time.Minute), DraftID: draft.ID, Publish: &state.Publication{
			Status: PublicationDeferred, Reason: "scan_unverified",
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
		t.Fatal("deferred publication with configured account was not resumed after restart")
	}
	h.waitPubsIdle()
	v, _ := h.engine.Attempt(id)
	if v.Publish == nil || v.Publish.Status != "posted" {
		t.Fatalf("publication after restart = %+v, want posted", v.Publish)
	}
}

// A deferred publication recorded by the current code names its account, so a
// restart under the same account still publishes it once.
func TestDeferredAutoPostKeepsAccountAcrossRestart(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.AutoPost = true
	draft := store.Draft{Owner: "o", Repo: "r", Number: 1, HeadSHA: "aaa111", Title: "review"}
	if err := h.book.SaveDraft(&draft); err != nil {
		t.Fatal(err)
	}
	id := "0000000000001acac"
	at := h.clock.Now()
	for _, ev := range []state.AttemptEvent{
		{Ev: state.EvStarted, ID: id, At: at.Add(-2 * time.Minute), PR: "o/r#1", Head: "aaa111", Trigger: "watch"},
		{Ev: state.EvFinished, ID: id, At: at.Add(-time.Minute), Head: "aaa111", Outcome: state.OutcomeSucceeded, DraftID: draft.ID},
		{Ev: state.EvPublished, ID: id, At: at.Add(-time.Minute), DraftID: draft.ID, Publish: &state.Publication{
			Status: PublicationDeferred, Reason: "github_read_server", Account: "me",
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
		t.Fatal("a deferred publication with a matching account was not resumed")
	}
	h.waitPubsIdle()
	v, _ := h.engine.Attempt(id)
	if v.Publish == nil || v.Publish.Status != "posted" {
		t.Fatalf("publication after restart = %+v, want posted", v.Publish)
	}
}

// A publication that failed before this fix keeps its failure. Nothing may
// turn an old failed record into a deferred republish.
func TestOldFailedPublicationIsNotRepublished(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.AutoPost = true
	draft := store.Draft{Owner: "o", Repo: "r", Number: 1, HeadSHA: "aaa111", Title: "review"}
	if err := h.book.SaveDraft(&draft); err != nil {
		t.Fatal(err)
	}
	id := "0000000000001adad"
	at := h.clock.Now()
	for _, ev := range []state.AttemptEvent{
		{Ev: state.EvStarted, ID: id, At: at.Add(-2 * time.Minute), PR: "o/r#1", Head: "aaa111", Trigger: "watch"},
		{Ev: state.EvFinished, ID: id, At: at.Add(-time.Minute), Head: "aaa111", Outcome: state.OutcomeSucceeded, DraftID: draft.ID},
		{Ev: state.EvPublished, ID: id, At: at.Add(-time.Minute), DraftID: draft.ID, Publish: &state.Publication{
			Status: "failed", Error: "cannot verify PR o/r#1: HTTP 503",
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
	expectNoPost(h)
	v, ok := h.engine.Attempt(id)
	if !ok || v.Publish == nil || v.Publish.Status != "failed" {
		t.Fatalf("old failed publication = %+v, want failed", v.Publish)
	}
}

// A retry reuses the stored draft: no review runs again and exactly one
// publication is written.
func TestDeferredAutoPostRetryDoesNotRunTheModelAgain(t *testing.T) {
	h := deferredAttempt(t)
	draftID := h.engine.Snapshot().PRs[0].Last.DraftID
	setAutoHold(h, "")
	decideAll(h)
	select {
	case posted := <-h.publisher.posts:
		if posted != draftID {
			t.Fatalf("posted draft %s, want %s", posted, draftID)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("deferred draft was never posted")
	}
	select {
	case a := <-h.exec.started:
		t.Fatalf("the retry started another review: %+v", a)
	case <-time.After(300 * time.Millisecond):
	}
	decideAll(h)
	expectNoPost(h)
}

// A manual publish that finishes while the deferral waits keeps its receipt.
// The engine records it and never posts the draft a second time.
func TestDeferredAutoPostRecordsManualReceiptWithoutRepublishing(t *testing.T) {
	h := deferredAttempt(t)
	id := lastAttemptID(h)
	draftID := h.engine.Snapshot().PRs[0].Last.DraftID
	setAutoHold(h, "")
	claimed, token, err := h.book.ClaimDraft(draftID)
	if err != nil {
		t.Fatal(err)
	}
	intent, err := h.book.BeginPublish(claimed.ID, token, store.PublishIntent{})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.book.FinishPublish(claimed.ID, token, store.PostRecord{ReviewID: 91, HTMLURL: "https://x/91", PublishID: intent.ID}, nil, false); err != nil {
		t.Fatal(err)
	}
	decideAll(h)
	v, _ := h.engine.Attempt(id)
	if v.Publish == nil || v.Publish.Status != "posted" || v.Publish.ReviewID != 91 {
		t.Fatalf("publication after a manual publish = %+v, want the manual receipt", v.Publish)
	}
	expectNoPost(h)
}

// The publisher reports a deferred publication for a 503 before any write, and
// publishes exactly once after the read recovers. Nothing reaches GitHub while
// the read fails.
func TestRunnerPublisherDefersReadFailureThenPublishesOnce(t *testing.T) {
	var gets, reviews atomic.Int32
	var broken atomic.Bool
	broken.Store(true)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/1":
			gets.Add(1)
			if broken.Load() {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return
			}
			fmt.Fprint(w, `{"number":1,"state":"open","base":{"repo":{"full_name":"o/r"}},"head":{"sha":"aaa111"},"user":{"login":"author"},"author_association":"MEMBER","requested_reviewers":[]}`)
		case r.Method == http.MethodPost && r.URL.Path == "/repos/o/r/pulls/1/reviews":
			reviews.Add(1)
			fmt.Fprint(w, `{"id":4242,"html_url":"https://x/4242","submitted_at":"2026-01-02T03:04:05Z"}`)
		case r.Method == http.MethodGet && r.URL.Path == "/user":
			fmt.Fprint(w, `{"login":"me","id":7}`)
		default:
			http.NotFound(w, r)
		}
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

	// The read fails before the write phase: keep the draft and record why.
	res := pub.AutoPost(context.Background(), draft.ID, func(gh.PR, store.Config) bool { return true })
	if res.Status != PublicationDeferred || res.Reason != "github_read_server" {
		t.Fatalf("publication while the read fails = %+v, want deferred(github_read_server)", res)
	}
	if res.Account != "me" {
		t.Fatalf("deferred publication lost its account: %+v", res)
	}
	if got := reviews.Load(); got != 0 {
		t.Fatalf("the failing read wrote %d reviews", got)
	}
	if got := gets.Load(); got != 1 {
		t.Fatalf("the failing read used %d GETs, want 1", got)
	}

	// The read recovers: exactly one review, no second model run.
	broken.Store(false)
	res = pub.AutoPost(context.Background(), draft.ID, func(gh.PR, store.Config) bool { return true })
	if res.Status != "posted" || res.ReviewID != 4242 {
		t.Fatalf("publication after recovery = %+v, want posted(4242)", res)
	}
	if got := reviews.Load(); got != 1 {
		t.Fatalf("recovery wrote %d reviews, want 1", got)
	}

	// The receipt is final: a third call finds the draft posted.
	res = pub.AutoPost(context.Background(), draft.ID, func(gh.PR, store.Config) bool { return true })
	if got := reviews.Load(); got != 1 {
		t.Fatalf("a posted draft was published again: %d reviews", got)
	}
	if res.Status == "posted" {
		t.Fatalf("a posted draft reported a fresh publication: %+v", res)
	}
}

// A manual publish holding the draft makes the automatic one wait, not fail.
func TestRunnerPublisherDefersWhileManualPublishHoldsDraft(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.NotFound(w, r)
	}))
	defer server.Close()

	h := newHarness(t)
	draft := draftFor("o", "r", 1, "aaa111")
	if err := h.book.SaveDraft(draft); err != nil {
		t.Fatal(err)
	}
	claimed, token, err := h.book.ClaimDraft(draft.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = h.book.ReleaseDraft(claimed.ID, token) }()

	cfg := store.DefaultConfig()
	cfg.GitHub.User = "me"
	cfg.Watch.AutoPost = true
	pub := RunnerPublisher{
		GitHub:      &gh.Client{User: "me", BaseURL: server.URL, HTTP: server.Client()},
		Book:        h.book,
		LoadForPost: func() (store.Config, error) { return cfg, nil },
	}
	res := pub.AutoPost(context.Background(), draft.ID, func(gh.PR, store.Config) bool { return true })
	if res.Status != PublicationDeferred || res.Reason != ReasonDraftBusy {
		t.Fatalf("publication while a manual publish holds the draft = %+v, want deferred(draft_busy)", res)
	}
	if res.Account != "me" {
		t.Fatalf("draft-busy deferral lost its account: %+v", res)
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("the automatic publish called GitHub %d times while the draft was busy", got)
	}
}

// The record has to carry the account; a policy hold alone does not name it.
func TestDeferredPublicationRecordsThePublishingAccount(t *testing.T) {
	h := deferredAttempt(t)
	id := lastAttemptID(h)
	v, _ := h.engine.Attempt(id)
	if v.Publish == nil || v.Publish.Account != "me" {
		t.Fatalf("deferred publication account = %+v, want the current login", v.Publish)
	}
}

// The complete history is reachable per pull request even when the record is
// older than the newest global page.
func TestPRAttemptsFindsRecordBeyondTheNewestPage(t *testing.T) {
	h := newHarness(t)
	h.start()
	defer h.stop()
	key := state.NewPRKey("o", "r", 1)
	if err := h.engine.call(h.ctx, func() error {
		h.engine.indexStartedAttempt(&AttemptView{ID: "old-one", PR: key.String()})
		for i := range 200 {
			h.engine.indexStartedAttempt(&AttemptView{ID: fmt.Sprintf("new-%03d", i), PR: "o/r#2"})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	page := h.engine.Attempts("", 200)
	if len(page) != 200 {
		t.Fatalf("newest page holds %d attempts, want 200", len(page))
	}
	for _, a := range page {
		if a.ID == "old-one" {
			t.Fatal("the newest page unexpectedly holds the older record")
		}
	}
	got := h.engine.PRAttempts(key, "", 50)
	if len(got) != 1 || got[0].ID != "old-one" {
		t.Fatalf("per-PR history = %+v, want the older record", got)
	}
	if other := h.engine.PRAttempts(state.NewPRKey("o", "r", 2), "", 500); len(other) != 200 {
		t.Fatalf("per-PR history for the busy pull = %d, want 200", len(other))
	}
}
