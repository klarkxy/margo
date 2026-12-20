package engine

import (
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/watch"
)

func TestDiscoveryFiltersSupersededProbeBeforeRead(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.Debounce = "24h"
	key := state.NewPRKey("o", "r", 1)
	other := state.NewPRKey("o", "r", 2)
	pw := h.verifyClosed(key)
	h.watcher.results = []watch.Result{
		pullResult("o/r", "o", "r", openPull(1, "me", "old"), openPull(2, "me", "other")),
		pullResult("o/r", "o", "r"),
	}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(10 * time.Minute)
	h.awaitPollStarted()
	if err := h.injectOpenPull(key, openPull(1, "me", "new")); err != nil {
		t.Fatal(err)
	}
	h.watcher.release <- struct{}{}
	select {
	case <-h.watcher.recorded:
	case <-time.After(5 * time.Second):
		t.Fatal("poll not applied")
	}
	h.barrier()
	pv, ok := findPRView(h.engine.Snapshot(), key)
	if !ok || pv.Head != "new" || pv.VerificationPending {
		t.Fatalf("stale probe replaced current observation: %+v", pv)
	}
	h.expectNoStart()
	pw.probeMu.Lock()
	defer pw.probeMu.Unlock()
	if len(pw.probeCalls) != 1 || len(pw.probeCalls[0]) != 1 || pw.probeCalls[0][0] != other {
		t.Fatalf("expected only PR 2 to need a read, got %v", pw.probeCalls)
	}
}

func TestDiscoveryCoalescesWakesDuringPoll(t *testing.T) {
	h := newHarness(t)
	h.start()
	defer h.stop()
	h.awaitPollStarted()
	if err := h.engine.call(h.ctx, func() error {
		for range 100 {
			h.engine.kickPoll(h.engine.bgCtx)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	h.barrier()
	if got := h.watcher.pollsCount(); got != 1 {
		t.Fatalf("overlapping polls: %d", got)
	}
	h.watcher.release <- struct{}{}
	select {
	case <-h.watcher.recorded:
	case <-time.After(5 * time.Second):
		t.Fatal("initial poll not applied")
	}
	h.releasePoll()
	h.advance(time.Minute)
	if got := h.watcher.pollsCount(); got != 2 {
		t.Fatalf("expected a single follow-up poll, got %d total polls", got)
	}
	h.expectNoStart()
}
