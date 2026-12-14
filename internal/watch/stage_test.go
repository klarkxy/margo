package watch

import (
	"fmt"
	"maps"
	"net/http"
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

func TestStageDiscoveryFailedOwnerDoesNotAdvanceReconciliation(t *testing.T) {
	disk := &failingVisibility{fail: true}
	logs := 0
	w := New(Options{Owners: disk, Logf: func(string, ...any) { logs++ }})
	w.user = "viewer"
	before, after := time.Unix(1, 0), time.Unix(2, 0)
	w.vanishedPrivate = map[string]bool{"o/old": true}
	w.vanishedUnknown = map[string]time.Time{"o/unknown": before}
	w.pendingReconcile = map[string]bool{"o/pending": true}
	w.discovery.confirmed["o/old"] = true
	commitRound := func(user string) {
		t.Helper()
		next, commit := w.StageDiscovery()
		next.user = user
		next.vanishedPrivate = map[string]bool{"o/new": true, "other/new": true}
		next.vanishedUnknown = map[string]time.Time{"o/unknown": after, "other/unknown": after}
		next.pendingReconcile = map[string]bool{"other/pending": true}
		next.discovery.confirmed = map[string]bool{"o/new": true, "other/new": true}
		next.discoveryAuthoritative["o"] = true
		if err := next.owners.SaveOwnerWatchSnapshot("O", store.OwnerWatchSnapshot{Reviewer: user}); err != nil {
			t.Fatal(err)
		}
		if !commit(nil) {
			t.Fatal("paused commit refused")
		}
	}
	for range 2 {
		commitRound("viewer")
		want := map[string]bool{"o/old": true, "other/new": true}
		if !maps.Equal(w.vanishedPrivate, want) || !maps.Equal(w.discovery.confirmed, want) ||
			!maps.Equal(w.vanishedUnknown, map[string]time.Time{"o/unknown": before, "other/unknown": after}) ||
			!maps.Equal(w.pendingReconcile, map[string]bool{"o/pending": true, "other/pending": true}) || w.discoveryAuthoritative["o"] {
			t.Fatal("failed owner advanced reconciliation or unrelated owner was rolled back")
		}
		if logs != 1 {
			t.Fatalf("expected one logged error, got %d", logs)
		}
	}
	disk.fail = false
	commitRound("viewer")
	if w.vanishedPrivate["o/old"] || !w.vanishedPrivate["o/new"] || w.pendingReconcile["o/pending"] || !w.discoveryAuthoritative["o"] {
		t.Fatal("successful retry did not advance state")
	}
	disk.fail = true
	commitRound("replacement")
	if logs != 2 || w.vanishedPrivate["o/new"] || w.discovery.confirmed["o/new"] || !w.vanishedUnknown["o/unknown"].IsZero() {
		t.Fatal("failure after recovery not logged or old reviewer facts leaked")
	}
}

func TestStageDiscoveryKeepsOpenHoldsUntilVisibilityCommitted(t *testing.T) {
	disk := &failingVisibility{fail: true}
	w := roundWatcher(t, Options{Owners: disk}, func(rw http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(rw, `{"login":"viewer"}`)
		case "/users/a":
			fmt.Fprint(rw, `{"type":"User"}`)
		case "/user/repos":
			fmt.Fprint(rw, `[{"full_name":"a/app","private":true}]`)
		default:
			fmt.Fprint(rw, "[]")
		}
	})
	cfg := store.Config{Watch: store.WatchConfig{Owners: []string{"a"}}}
	w.user = "viewer"
	w.pendingReconcile = map[string]bool{"a/app": true, "a/missing": true, "a/closed": true}
	open := map[string]bool{"a/app": true, "a/missing": true}
	for _, fail := range []bool{true, false} {
		disk.fail = fail
		next, commit := w.StageDiscovery()
		res, err := next.Poll(t.Context(), cfg, open)
		if err != nil || !commit(res.Outcome) {
			t.Fatalf("failed staging: %v", err)
		}
		vanished := map[string]bool{}
		for _, repo := range res.Vanished {
			vanished[repo] = true
		}
		w.ReconcileDone(res.Watched, open, vanished, nil, nil)
		if w.pendingReconcile["a/app"] != fail || w.pendingReconcile["a/missing"] != fail || w.pendingReconcile["a/closed"] {
			t.Fatalf("post-commit holds after write failure=%v: %v", fail, w.pendingReconcile)
		}
	}
}
