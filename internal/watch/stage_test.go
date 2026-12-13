package watch

import (
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/store"
)

func TestStageDiscoveryAbortsOwnerVisibilityAndCache(t *testing.T) {
	disk := &failingVisibility{fail: true}
	cache := NewMemoryPullsCache()
	_ = cache.SavePullsCache("o/old", "preserve")
	w := New(Options{Owners: disk, Pulls: cache})
	for _, accept := range []bool{false, true} {
		next, commit := w.StageDiscovery()
		next.repoAccess = map[string]gh.RepoAccess{"o/new": {Repo: "o/new"}}
		next.discovery.lastFullCoverage = time.Now()
		next.discovery.owners["o"] = OwnerDiscovery{Name: "o", State: "complete", Persistence: "ok"}
		next.discovery.confirmed["o/new"] = true
		if err := next.owners.SaveOwnerWatchSnapshot("o", store.OwnerWatchSnapshot{}); err != nil {
			t.Fatal(err)
		}
		next.pulls.(*stagedPulls).Prune(map[string]bool{})
		if text, _ := cache.GetPullsCache("o/old"); text != "preserve" || disk.writes != 0 || len(w.RepoAccess()) != 0 {
			t.Fatal("uncommitted write leaked")
		}
		if !accept {
			continue
		}
		outcome := &PollOutcome{}
		if !commit(outcome) {
			t.Fatal("current commit refused")
		}
		snap := w.DiscoverySnapshot()
		if disk.writes != 1 || outcome.Summary.FailedOwners != 1 || !snap.LastFullCoverageAt.IsZero() || snap.Owners["o"].Persistence != "failed" || w.AutoHoldReason("o/new") != "persistence_failed" {
			t.Fatalf("failed write not retained: %+v", snap)
		}
	}
}
