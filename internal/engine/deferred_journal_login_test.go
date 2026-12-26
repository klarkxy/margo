package engine

import (
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

// A journal written before the publication named its account still records the
// login on the attempt; a restart under that login resumes the draft.
func TestDeferredAutoPostResumesUsingTheJournaledLogin(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.AutoPost = true
	draft := store.Draft{Owner: "o", Repo: "r", Number: 1, HeadSHA: "aaa111", Title: "review"}
	if err := h.book.SaveDraft(&draft); err != nil {
		t.Fatal(err)
	}
	id := "0000000000001afaf"
	at := h.clock.Now()
	for _, ev := range []state.AttemptEvent{
		{Ev: state.EvStarted, ID: id, At: at.Add(-2 * time.Minute), PR: "o/r#1", Head: "aaa111", Trigger: "watch", Login: "me"},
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
	select {
	case posted := <-h.publisher.posts:
		if posted != draft.ID {
			t.Fatalf("posted draft %s, want %s", posted, draft.ID)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("a deferred publication without an account field did not use the journaled login")
	}
	h.waitPubsIdle()
	v, _ := h.engine.Attempt(id)
	if v.Publish == nil || v.Publish.Status != "posted" {
		t.Fatalf("publication after restart = %+v, want posted", v.Publish)
	}
}
