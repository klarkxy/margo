package engine

import (
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

// A restart whose configuration and client both use a new account must not
// publish a draft the old account produced, even with auto-post on.
func TestDeferredAutoPostAbandonedAfterRestartUnderNewAccount(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.AutoPost = true
	h.cfg.GitHub.User = "newuser"
	draft := store.Draft{Owner: "o", Repo: "r", Number: 1, HeadSHA: "aaa111", Title: "review"}
	if err := h.book.SaveDraft(&draft); err != nil {
		t.Fatal(err)
	}
	id := "0000000000001aeae"
	at := h.clock.Now()
	for _, ev := range []state.AttemptEvent{
		{Ev: state.EvStarted, ID: id, At: at.Add(-2 * time.Minute), PR: "o/r#1", Head: "aaa111", Trigger: "watch"},
		{Ev: state.EvFinished, ID: id, At: at.Add(-time.Minute), Head: "aaa111", Outcome: state.OutcomeSucceeded, DraftID: draft.ID},
		{Ev: state.EvPublished, ID: id, At: at.Add(-time.Minute), DraftID: draft.ID, Publish: &state.Publication{
			Status: PublicationDeferred, Reason: "github_read_server", Account: "olduser",
		}},
	} {
		if err := h.store.AppendAttempt(ev); err != nil {
			t.Fatal(err)
		}
	}
	result := pullResult("o/r", "o", "r", openPull(1, "me", "aaa111"))
	result.Me = "newuser"
	h.watcher.results = []watch.Result{result}
	h.start()
	defer h.stop()
	h.releasePoll()
	expectNoPost(h)
	v, _ := h.engine.Attempt(id)
	if v.Publish == nil || v.Publish.Status != "skipped" || v.Publish.Reason != ReasonAccountChanged {
		t.Fatalf("publication after an account change across restart = %+v, want skipped(account_changed)", v.Publish)
	}
}
