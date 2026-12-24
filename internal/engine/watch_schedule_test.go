package engine

import (
	"context"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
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

func TestWatchPreviewEffectivePolicy(t *testing.T) {
	on, off := true, false
	for _, tc := range []struct {
		name    string
		before  []store.RouteConfig
		after   []store.RouteConfig
		changes []string
		confirm bool
	}{
		{
			name:    "model only override does not expand",
			before:  []store.RouteConfig{{Name: "mine", Who: []string{store.RouteWhoMe}, Action: store.RouteActionReview}},
			after:   []store.RouteConfig{{Name: "mine", Who: []string{store.RouteWhoMe}, Action: store.RouteActionReview, Model: "fast"}},
			changes: []string{"routes"},
			confirm: false,
		},
		{
			name:    "add skip rule narrows",
			before:  []store.RouteConfig{{Name: "mine", Who: []string{store.RouteWhoMe}, Action: store.RouteActionReview}},
			after:   []store.RouteConfig{{Name: "bots", Authors: []string{"@*bot*"}, Action: store.RouteActionSkip}, {Name: "mine", Who: []string{store.RouteWhoMe}, Action: store.RouteActionReview}},
			changes: []string{"routes"},
			confirm: false,
		},
		{
			name:    "delete review rule narrows",
			before:  []store.RouteConfig{{Name: "mine", Who: []string{store.RouteWhoMe}, Action: store.RouteActionReview}},
			after:   []store.RouteConfig{},
			changes: []string{"routes"},
			confirm: false,
		},
		{
			name:    "add review rule expands",
			before:  []store.RouteConfig{{Name: "mine", Who: []string{store.RouteWhoMe}, Action: store.RouteActionReview}},
			after:   []store.RouteConfig{{Name: "mine", Who: []string{store.RouteWhoMe}, Action: store.RouteActionReview}, {Name: "req", Who: []string{store.RouteWhoRequested}, Action: store.RouteActionReview}},
			changes: []string{"routes"},
			confirm: true,
		},
		{
			name:    "remove skip rule expands",
			before:  []store.RouteConfig{{Name: "bots", Authors: []string{"@*bot*"}, Action: store.RouteActionSkip}, {Name: "mine", Who: []string{store.RouteWhoMe}, Action: store.RouteActionReview}},
			after:   []store.RouteConfig{{Name: "mine", Who: []string{store.RouteWhoMe}, Action: store.RouteActionReview}},
			changes: []string{"routes"},
			confirm: true,
		},
		{
			name:    "enable rule auto_post expands",
			before:  []store.RouteConfig{{Name: "mine", Who: []string{store.RouteWhoMe}, Action: store.RouteActionReview, AutoPost: &off}},
			after:   []store.RouteConfig{{Name: "mine", Who: []string{store.RouteWhoMe}, Action: store.RouteActionReview, AutoPost: &on}},
			changes: []string{"routes", "routes.auto_post"},
			confirm: true,
		},
		{
			name:    "disable rule auto_post narrows",
			before:  []store.RouteConfig{{Name: "mine", Who: []string{store.RouteWhoMe}, Action: store.RouteActionReview, AutoPost: &on}},
			after:   []store.RouteConfig{{Name: "mine", Who: []string{store.RouteWhoMe}, Action: store.RouteActionReview, AutoPost: &off}},
			changes: []string{"routes", "routes.auto_post"},
			confirm: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := store.DefaultConfig()
			cfg.Watch.AutoPost = true
			cfg.Routes = tc.before
			snap := Snapshot{config: cfg, Watch: WatchInventory{ConfigRevision: "v"}}
			next := cfg
			next.Routes = tc.after
			p, err := snap.PreviewWatch(next, "v")
			if err != nil || p.RequiresConfirmation != tc.confirm || !slices.Equal(p.PolicyChanges, tc.changes) {
				t.Fatalf("preview: %+v %v (want confirm=%v changes=%v)", p, err, tc.confirm, tc.changes)
			}
		})
	}
}

type recoveringWatcher struct {
	*fakeWatcher
	forced, invalidated atomic.Bool
}

func (w *recoveringWatcher) InvalidateDiscovery() { w.invalidated.Store(true) }
func (w *recoveringWatcher) PausedPoll(context.Context, store.Config) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.scopes, "o/r")
}
func (w *recoveringWatcher) PollDiscoveryOnly(ctx context.Context, cfg store.Config) error {
	w.forced.Store(true)
	w.PausedPoll(ctx, cfg)
	return nil
}

func TestPausedDiscoveryReleasesOnlyManualWork(t *testing.T) {
	for _, mode := range []string{"timer", "forced", "in-flight"} {
		t.Run(mode, func(t *testing.T) {
			h := newHarness(t)
			h.cfg.Watch.AutoPost = true
			h.cfg.Watch.Debounce = "0s"
			if mode == "forced" {
				h.cfg.Watch.WaitForChecks = nil
			}
			w := &recoveringWatcher{fakeWatcher: h.watcher}
			h.engine.watcher = w
			w.scopes["o/r"] = policy.RepoScope{Watched: true, Blocked: true}
			w.results = []watch.Result{pullResult("o/r", "o", "r", openPull(1, "me", "abc111"), openPull(2, "me", "abc222"))}
			h.start()
			defer h.stop()
			h.releasePoll()
			if mode == "in-flight" {
				h.advance(10 * time.Minute)
				h.awaitPollStarted()
			}
			if err := h.engine.SetPaused(h.ctx, true); err != nil {
				t.Fatal(err)
			}
			key := state.NewPRKey("o", "r", 1)
			if id, err := h.engine.Request(h.ctx, key, state.ReviewParams{}, "api"); err != nil || id != "" {
				t.Fatalf("blocked request: %q %v", id, err)
			}
			switch mode {
			case "forced":
				if _, err := h.engine.RefreshWatch(h.ctx); err != nil {
					t.Fatal(err)
				}
			case "in-flight":
				w.release <- struct{}{}
			default:
				h.advance(time.Minute)
			}
			a := h.awaitStarted()
			if a.Trigger != policy.TriggerManual || a.PR != key || w.forced.Load() != (mode == "forced") || w.invalidated.Load() != (mode == "forced") {
				t.Fatalf("unexpected dispatch: %+v forced=%v invalidated=%v", a, w.forced.Load(), w.invalidated.Load())
			}
			h.finishAndWait(a.ID, ExecResult{Draft: draftFor("o", "r", 1, "abc111")})
			h.expectNoStart()
			select {
			case <-w.checksStarted:
				t.Fatal("paused poll requested checks")
			case <-h.publisher.posts:
				t.Fatal("paused poll posted a review")
			default:
			}
			snap := h.engine.Snapshot()
			if !snap.Paused || len(snap.PRs) != 2 || snap.PRs[1].Reason == policy.ReasonAccessBlocked {
				t.Fatalf("stale paused decisions: %+v", snap.PRs)
			}
		})
	}
}

type inventoryWatcher struct{ *fakeWatcher }

func (*inventoryWatcher) DiscoverySnapshot() watch.DiscoverySnapshot {
	return watch.DiscoverySnapshot{LastAttemptAt: time.Unix(10, 0)}
}
func (*inventoryWatcher) DiscoveryLogin() string                    { return "me" }
func (*inventoryWatcher) RetainedFacts() map[string]watch.RepoFacts { return nil }

func TestWatchRepairUpdatesInventoryWithoutPoll(t *testing.T) {
	h := newHarness(t)
	h.engine.watcher = &inventoryWatcher{h.watcher}
	h.cfg.Watch.Authors = []string{" OWNER "}
	h.start()
	defer h.stop()
	h.releasePoll()
	before := h.engine.Snapshot().Watch
	if before.State != "partial" {
		t.Fatalf("expected partial: %+v", before)
	}
	h.cfg.Watch.Authors = []string{"OWNER"}
	h.engine.ConfigChanged()
	h.barrier()
	after := h.engine.Snapshot().Watch
	if after.State != "complete" || before.InventoryVersion == after.InventoryVersion || h.watcher.pollsCount() != 1 || !after.NextPollAt.Equal(*before.NextPollAt) {
		t.Fatalf("bad repair: %+v", after)
	}
}
