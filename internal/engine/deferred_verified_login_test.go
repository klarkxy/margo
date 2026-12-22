package engine

import (
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

// A configured account name can lag behind the token that actually runs. Before
// the first poll the engine has no verified login, so it must wait instead of
// ending a draft that the same account produced.
func TestDeferredAutoPostWaitsForTheVerifiedLoginBeforeDeciding(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.AutoPost = true
	h.cfg.GitHub.User = "stale-name"
	draft := store.Draft{Owner: "o", Repo: "r", Number: 1, HeadSHA: "aaa111", Title: "review"}
	if err := h.book.SaveDraft(&draft); err != nil {
		t.Fatal(err)
	}
	id := "0000000000001baba"
	at := h.clock.Now()
	for _, ev := range []state.AttemptEvent{
		{Ev: state.EvStarted, ID: id, At: at.Add(-2 * time.Minute), PR: "o/r#1", Head: "aaa111", Trigger: "watch", Login: "me"},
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

	// No poll has completed yet: the configured name must not decide.
	if err := h.engine.call(h.ctx, func() error {
		h.engine.decideAndDispatch(nil)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if v, _ := h.engine.Attempt(id); v.Publish == nil || v.Publish.Status != PublicationDeferred {
		t.Fatalf("publication before the first poll = %+v, want it still deferred", v.Publish)
	}

	h.releasePoll()
	select {
	case posted := <-h.publisher.posts:
		if posted != draft.ID {
			t.Fatalf("posted draft %s, want %s", posted, draft.ID)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the verified login never resumed the deferred publication")
	}
}
