package engine

import (
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

func TestWatchRefreshCoalescesAgainstLatestScope(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.Owners = []string{"old"}
	h.watcher.results = []watch.Result{
		pullResult("old/repo", "old", "repo", openPull(1, "me", "obsolete")),
		pullResult("latest/repo", "latest", "repo"),
	}
	h.start()
	defer h.stop()
	h.awaitPollStarted()
	var id string
	for i := range 10 {
		r, err := h.engine.RefreshWatch(h.ctx)
		if err != nil || r.RefreshID == "" || r.State != "queued" || r.Coalesced != (i > 0) {
			t.Fatalf("click %d: %+v %v", i, r, err)
		}
		if i > 0 && r.RefreshID != id {
			t.Fatal("duplicate refresh generation")
		}
		id = r.RefreshID
	}
	for _, owner := range []string{"middle", "latest"} {
		h.cfg.Watch.Owners = []string{owner}
		h.engine.ConfigChanged()
		h.barrier()
		if got := h.engine.Snapshot().Watch.Owners; len(got) != 1 || got[0].Name != owner {
			t.Fatalf("scope not updated immediately: %v", got)
		}
	}
	if got := h.watcher.pollsCount(); got != 1 {
		t.Fatalf("parallel polls: %d", got)
	}
	h.watcher.release <- struct{}{}
	h.releasePoll()
	snap := h.engine.Snapshot()
	if snap.Watch.Refresh.RefreshID != id || snap.Watch.Refresh.State != "complete" || snap.Watch.Owners[0].Name != "latest" || len(snap.PRs) != 0 {
		t.Fatalf("mixed generations: %+v", snap)
	}
	h.watcher.mu.Lock()
	count, saved := h.watcher.polls, h.watcher.savedCaches
	h.watcher.mu.Unlock()
	if count != 2 || saved != 1 {
		t.Fatalf("polls %d, cache writes %d", count, saved)
	}
	select {
	case <-h.publisher.posts:
		t.Fatal("obsolete poll auto-posted")
	default:
	}
	h.expectNoStart()
}

func TestWatchShorterIntervalAndShutdown(t *testing.T) {
	h := newHarness(t)
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(3 * time.Minute)
	h.cfg.Watch.Who = "mine"
	h.engine.ConfigChanged()
	h.barrier()
	if h.watcher.pollsCount() != 1 {
		t.Fatal("policy-only edit started a poll")
	}
	h.cfg.Watch.Interval = "2m"
	h.engine.ConfigChanged()
	h.releasePoll()
	h.cfg.Watch.Owners = []string{"added"}
	h.engine.ConfigChanged()
	h.releasePoll()
	if h.watcher.pollsCount() != 3 {
		t.Fatal("owner edit waited for old timer")
	}
	_, err := h.engine.RefreshWatch(h.ctx)
	if err != nil {
		t.Fatal(err)
	}
	h.awaitPollStarted()
	h.stop()
	h.clock.Advance(time.Hour)
	if got := h.watcher.pollsCount(); got != 4 {
		t.Fatalf("%d polls after stop", got)
	}
	if h.engine.pollTimer != nil {
		t.Fatal("leftover timer")
	}
}

func TestWatchPreviewUnknownExpansion(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Watch.AutoPost = true
	cfg.Watch.Owners = []string{"example"}
	cfg.Repos = []store.RepoConfig{{Name: "example/omitted", WatchMode: "exclude"}}
	snap := Snapshot{config: cfg, Watch: WatchInventory{ConfigRevision: "v", InventoryVersion: "boot.1"}}
	for _, change := range []func(*store.Config){
		func(c *store.Config) { c.Repos = nil },
		func(c *store.Config) { c.Watch.Who = "all" },
		func(c *store.Config) { c.Watch.Owners = []string{"example", "another"} },
		func(c *store.Config) { c.Watch.Authors = []string{"OWNER", "MEMBER", "COLLABORATOR", "CONTRIBUTOR"} },
	} {
		next := cfg
		change(&next)
		preview, err := snap.PreviewWatch(next, "v")
		if err != nil || !preview.RequiresConfirmation || len(preview.UnknownOwners) == 0 {
			t.Fatalf("unexpected preview: %+v %v", preview, err)
		}
	}
}
