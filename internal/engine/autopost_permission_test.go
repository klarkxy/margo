package engine

import (
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

// A permission hold cannot clear by waiting, so a finished draft ends the
// publication with the reason instead of being queued for a retry.
func TestAutoPostReadRefusalEndsAPermissionHold(t *testing.T) {
	for _, tc := range []struct {
		reason  string
		handled bool
	}{
		{string(gh.ReadPermission), true},
		{string(gh.ReadServer), false},
		{string(gh.ReadRateLimit), false},
		{string(gh.ReadTimeout), false},
		{string(gh.ReadTransport), false},
		{"permit", false},
		{"", false},
	} {
		pub, handled := autoPostReadRefusal(policy.GitHubReadStatus{Allowed: false, Reason: tc.reason})
		if handled != tc.handled {
			t.Fatalf("%q handled = %v, want %v", tc.reason, handled, tc.handled)
		}
		if handled && (pub.Status != "skipped" || pub.Reason != "github_read_"+tc.reason) {
			t.Fatalf("%q publication = %+v", tc.reason, pub)
		}
	}
	if !terminalReadHold(string(gh.ReadPermission)) || terminalReadHold(string(gh.ReadServer)) {
		t.Fatal("terminalReadHold misclassifies a hold")
	}
}

// An older journal may still carry a deferred permission hold; the next round
// must end it without publishing.
func TestDeferredAutoPostAbandonedAfterPermissionHold(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.AutoPost = true
	draft := store.Draft{Owner: "o", Repo: "r", Number: 1, HeadSHA: "aaa111", Title: "review"}
	if err := h.book.SaveDraft(&draft); err != nil {
		t.Fatal(err)
	}
	id := "0000000000001bcbc"
	at := h.clock.Now()
	for _, ev := range []state.AttemptEvent{
		{Ev: state.EvStarted, ID: id, At: at.Add(-2 * time.Minute), PR: "o/r#1", Head: "aaa111", Trigger: "watch", Login: "me"},
		{Ev: state.EvFinished, ID: id, At: at.Add(-time.Minute), Head: "aaa111", Outcome: state.OutcomeSucceeded, DraftID: draft.ID},
		{Ev: state.EvPublished, ID: id, At: at.Add(-time.Minute), DraftID: draft.ID, Publish: &state.Publication{
			Status: PublicationDeferred, Reason: "github_read_permission", Account: "me",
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
	v, _ := h.engine.Attempt(id)
	if v.Publish == nil || v.Publish.Status != "skipped" || v.Publish.Reason != "github_read_permission" {
		t.Fatalf("publication after a permission hold = %+v, want skipped(github_read_permission)", v.Publish)
	}
}
