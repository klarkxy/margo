package engine

import (
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
	"testing"
	"time"
)

func TestCanceledHeadStillTracksClosure(t *testing.T) {
	h := newHarness(t)
	key := state.NewPRKey("o", "r", 1)
	h.verifyClosed(key)
	draft := store.Draft{Owner: "o", Repo: "r", Number: 1, HeadSHA: "old"}
	if err := h.book.SaveDraft(&draft); err != nil {
		t.Fatal(err)
	}
	h.watcher.results = []watch.Result{pullResult("o/r", "o", "r", openPull(1, "me", "old")), pullResult("o/r", "o", "r")}
	h.start()
	defer h.stop()
	h.releasePoll()
	if err := h.engine.Cancel(h.ctx, key); err != nil {
		t.Fatal(err)
	}
	h.advance(10 * time.Minute)
	h.releasePoll()
	v, ok := findPRView(h.engine.Snapshot(), key)
	if !ok || v.State != "closed" {
		t.Fatalf("canceled PR after confirmed closure: %+v", v)
	}
	saved, err := h.book.LoadDraft(draft.ID)
	if err != nil || saved.Status != store.DraftStale || h.book.HasOpenDraft(key) {
		t.Fatalf("draft=%+v err=%v", saved, err)
	}
	open, err := callActor(h.engine, h.ctx, func() (bool, error) { return h.engine.openRepos(h.clock.Now())[key.FullName()], nil })
	if err != nil || open {
		t.Fatalf("open=%v err=%v", open, err)
	}
	assertNoClaim(t, h)
}
