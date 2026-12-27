package engine

import (
	"errors"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

func TestTakeOverDeferredReviewSurvivesRestart(t *testing.T) {
	h := deferredAttempt(t)
	id := lastAttemptID(h)
	draftID := h.engine.Snapshot().PRs[0].Last.DraftID
	for _, tc := range [][3]string{{draftID, "other", "me"}, {draftID, "aaa111", "other"}, {"another", "aaa111", "me"}} {
		if err := h.engine.TakeOverDraft(h.ctx, tc[0], tc[1], tc[2]); !errors.Is(err, runner.ErrRefused) {
			t.Fatalf("stale transfer %v: %v", tc, err)
		}
	}
	if err := h.engine.TakeOverDraft(h.ctx, draftID, "aaa111", "ME"); err != nil {
		t.Fatal(err)
	}
	setAutoHold(h, "")
	decideAll(h)
	assertAbandoned(t, h, id, ReasonManualTakeover)
	if d, err := h.book.LoadDraft(draftID); err != nil || d.Status != store.DraftOpen || d.Posting || d.PublishIntent != nil {
		t.Fatalf("manual draft is unavailable: %+v, %v", d, err)
	}
	h.stop()
	again := newHarness(t)
	again.engine.store = h.store
	var err error
	again.book, err = state.OpenBook(h.store, again.clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	again.engine.book = again.book
	again.cfg.Watch.AutoPost = true
	again.watcher.results = []watch.Result{pullResult("o/r", "o", "r", openPull(1, "me", "aaa111"))}
	again.start()
	defer again.stop()
	again.releasePoll()
	again.advance(time.Minute)
	assertAbandoned(t, again, id, ReasonManualTakeover)
}

func TestTakeOverLosesToClaimedDraft(t *testing.T) {
	h := deferredAttempt(t)
	draftID := h.engine.Snapshot().PRs[0].Last.DraftID
	_, token, err := h.book.ClaimDraft(draftID)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.engine.TakeOverDraft(h.ctx, draftID, "aaa111", "me"); !errors.Is(err, runner.ErrRefused) {
		t.Fatalf("transfer won after claim: %v", err)
	}
	if err := h.book.ReleaseDraft(draftID, token); err != nil {
		t.Fatal(err)
	}
	setAutoHold(h, "")
	decideAll(h)
	select {
	case got := <-h.publisher.posts:
		if got != draftID {
			t.Fatalf("wrong publication %s", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("a refused transfer lost the original scheduled post")
	}
}
