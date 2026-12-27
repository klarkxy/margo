package engine

import (
	"errors"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/policy"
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
	// A previous deferred entry can sort after the withdrawal if the
	// wall clock moved back across a journal month before takeover.
	if err := h.store.AppendAttempt(state.AttemptEvent{
		Ev: state.EvPublished, ID: id, DraftID: draftID, At: h.clock.Now().AddDate(0, 1, 0),
		Publish: &state.Publication{Status: PublicationDeferred, Account: "me", Reason: string(policy.ReasonScanUnverified)},
	}); err != nil {
		t.Fatal(err)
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

func TestTakeoverMetadataFollowsDispatchAndClaim(t *testing.T) {
	h := deferredAttempt(t)
	id := h.engine.Snapshot().PRs[0].Last.DraftID
	eligible := func() bool { return h.engine.AttemptsByDraftIDs(h.ctx, []string{id})[id].CanTakeOver }
	if !eligible() {
		t.Fatal("deferred review unavailable")
	}
	_, token, err := h.book.ClaimDraft(id)
	if err != nil {
		t.Fatal(err)
	}
	if eligible() {
		t.Fatal("claimed draft advertised for takeover")
	}
	if err := h.book.ReleaseDraft(id, token); err != nil {
		t.Fatal(err)
	}
	if !eligible() {
		t.Fatal("released draft remains blocked")
	}
	gate := make(chan struct{})
	defer close(gate)
	h.publisher.mu.Lock()
	h.publisher.postGate = gate
	h.publisher.mu.Unlock()
	before := h.engine.DraftMetaVersion()
	setAutoHold(h, "")
	decideAll(h)
	select {
	case <-h.publisher.posts:
	case <-time.After(3 * time.Second):
		t.Fatal("auto-post did not start")
	}
	if eligible() || h.engine.DraftMetaVersion() == before {
		t.Fatal("cached eligibility survived dispatch")
	}
	if err := h.engine.TakeOverDraft(h.ctx, id, "aaa111", "me"); !errors.Is(err, runner.ErrRefused) {
		t.Fatalf("withdrew in-flight post: %v", err)
	}
}

func TestTakeoverMetadataRejectsDuplicateAndReply(t *testing.T) {
	h := deferredAttempt(t)
	id := h.engine.Snapshot().PRs[0].Last.DraftID
	attempt := lastAttemptID(h)
	if err := h.engine.call(h.ctx, func() error {
		h.engine.deferred["duplicate"] = h.engine.deferred[attempt]
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	check := func() {
		t.Helper()
		if h.engine.AttemptsByDraftIDs(h.ctx, []string{id})[id].CanTakeOver {
			t.Fatal("ineligible draft advertised")
		}
		if err := h.engine.TakeOverDraft(h.ctx, id, "aaa111", "me"); !errors.Is(err, runner.ErrRefused) {
			t.Fatalf("unexpected takeover: %v", err)
		}
	}
	check()
	if err := h.engine.call(h.ctx, func() error { delete(h.engine.deferred, "duplicate"); return nil }); err != nil {
		t.Fatal(err)
	}
	d, err := h.book.LoadDraft(id)
	if err != nil {
		t.Fatal(err)
	}
	d.Reply = &store.ReplyDraft{RootID: 42}
	if err := h.book.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	check()
}

func TestDeferredHoldAfterRecheckUpdatesOnce(t *testing.T) {
	h := deferredAttempt(t)
	id := lastAttemptID(h)
	view := h.engine.Snapshot().PRs[0].Last
	if err := h.engine.call(h.ctx, func() error {
		p := h.engine.deferred[id]
		h.engine.recordPublication(h.engine.prs[p.key], id, p.draftID, state.Publication{
			Status: PublicationDeferred, Reason: ReasonRecheckPending, Account: p.account, RetryAt: h.clock.Now().Add(-time.Second),
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	before := h.engine.DraftMetaVersion()
	if err := h.engine.SetPaused(h.ctx, true); err != nil {
		t.Fatal(err)
	}
	setAutoHold(h, "")
	decideAll(h)
	current := h.engine.AttemptsByDraftIDs(h.ctx, []string{view.DraftID})[view.DraftID]
	if current.Publish == nil || current.Publish.Reason != string(policy.ReasonPaused) || !current.Publish.RetryAt.IsZero() || !current.CanTakeOver || before == h.engine.DraftMetaVersion() {
		t.Fatalf("stale recheck hold: %+v", current.Publish)
	}
	stable := h.engine.DraftMetaVersion()
	decideAll(h)
	if stable != h.engine.DraftMetaVersion() {
		t.Fatal("duplicate hold invalidated unchanged draft list")
	}
}

func TestTakeOverPendingRecheckDoesNotPublish(t *testing.T) {
	h := deferredAttempt(t)
	id := h.engine.Snapshot().PRs[0].Last.DraftID
	d, err := h.book.LoadDraft(id)
	if err != nil {
		t.Fatal(err)
	}
	d.PendingRechecks = []string{"waiting"}
	if err := h.book.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	if err := h.engine.TakeOverDraft(h.ctx, id, d.HeadSHA, "me"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.book.ClaimDraft(id); !errors.Is(err, store.ErrRecheckPending) {
		t.Fatalf("manual takeover bypassed recheck: %v", err)
	}
	setAutoHold(h, "")
	decideAll(h)
	expectNoPost(h)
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
