package service

import (
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/store"
)

const (
	checksPendingJSON = `{"total_count":1,"check_runs":[{"status":"in_progress","conclusion":null}]}`
	checksFailedJSON  = `{"total_count":1,"check_runs":[{"status":"completed","conclusion":"failure"}]}`
	checksPassedJSON  = `{"total_count":1,"check_runs":[{"status":"completed","conclusion":"success"}]}`
)

func enqueueAfterDebounce(f *fixture, t *testing.T) int {
	t.Helper()
	f.poll(t)
	f.advance(4 * time.Minute)
	f.poll(t)
	jobs, _ := f.db.ListJobs(0)
	return len(jobs)
}

func TestWatchWaitsForPendingChecks(t *testing.T) {
	f := newFixture(t, "mine")
	f.pulls.Store("[" + prJSON(1, "me", "OWNER", "aaa", false) + "]")
	f.checks.Store(checksPendingJSON)
	if n := enqueueAfterDebounce(f, t); n != 0 {
		t.Fatalf("pending checks head must not enqueue, jobs=%d", n)
	}
	// Checks pass later: after the cache interval the head is enqueued even
	// though the pulls list is unchanged (304 re-evaluation).
	f.checks.Store(checksPassedJSON)
	f.advance(3 * time.Minute)
	f.poll(t)
	jobs, _ := f.db.ListJobs(0)
	if len(jobs) != 1 {
		t.Fatalf("passed checks head must enqueue, jobs=%#v", jobs)
	}
}

func TestWatchSkipsFailedChecks(t *testing.T) {
	f := newFixture(t, "mine")
	f.pulls.Store("[" + prJSON(1, "me", "OWNER", "aaa", false) + "]")
	f.checks.Store(checksFailedJSON)
	if n := enqueueAfterDebounce(f, t); n != 0 {
		t.Fatalf("failed checks head must not enqueue, jobs=%d", n)
	}
	f.advance(3 * time.Minute)
	f.poll(t)
	jobs, _ := f.db.ListJobs(0)
	if len(jobs) != 0 {
		t.Fatalf("failed checks head must stay unqueued, jobs=%#v", jobs)
	}
	// Re-run passes: the head becomes reviewable.
	f.checks.Store(checksPassedJSON)
	f.advance(3 * time.Minute)
	f.poll(t)
	jobs, _ = f.db.ListJobs(0)
	if len(jobs) != 1 {
		t.Fatalf("re-run passed head must enqueue, jobs=%#v", jobs)
	}
}

func TestWatchPendingChecksThirtyMinuteCap(t *testing.T) {
	f := newFixture(t, "mine")
	f.pulls.Store("[" + prJSON(1, "me", "OWNER", "aaa", false) + "]")
	f.checks.Store(checksPendingJSON)
	if n := enqueueAfterDebounce(f, t); n != 0 {
		t.Fatalf("pending checks head must not enqueue, jobs=%d", n)
	}
	f.advance(31 * time.Minute)
	f.poll(t)
	jobs, _ := f.db.ListJobs(0)
	if len(jobs) != 1 {
		t.Fatalf("head pending for 30m must enqueue anyway, jobs=%#v", jobs)
	}
}

func TestWatchNoChecksEnqueues(t *testing.T) {
	f := newFixture(t, "mine")
	f.pulls.Store("[" + prJSON(1, "me", "OWNER", "aaa", false) + "]")
	if n := enqueueAfterDebounce(f, t); n != 1 {
		t.Fatalf("head without checks must enqueue, jobs=%d", n)
	}
}

func TestWatchWaitForChecksDisabled(t *testing.T) {
	f := newFixture(t, "mine")
	disabled := false
	f.svc.loadConfig = func() (store.Config, error) {
		cfg := store.Config{Model: "m", Repos: []store.RepoConfig{{Name: "o/r", Watch: true}}}
		cfg.Watch.Who = "mine"
		cfg.Watch.WaitForChecks = &disabled
		return cfg, nil
	}
	f.pulls.Store("[" + prJSON(1, "me", "OWNER", "aaa", false) + "]")
	f.checks.Store(checksPendingJSON)
	if n := enqueueAfterDebounce(f, t); n != 1 {
		t.Fatalf("wait_for_checks=false must keep old behaviour, jobs=%d", n)
	}
}
