package engine

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
)

func TestUnknownChecksRetryDuringDetailCooldown(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.WaitForChecks = new(true)
	h.cfg.Watch.Debounce = "1ms"
	var details atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		details.Add(1)
		w.Header().Set("Retry-After", "3600")
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	c := &gh.Client{BaseURL: srv.URL, HTTP: srv.Client()}
	e := h.engine
	e.watcher = localReads{h.watcher, c}
	h.watcher.checksErr = &gh.APIError{Status: 503}
	h.watcher.checksState = gh.ChecksNone
	h.start()
	defer h.stop()
	h.awaitPollStarted()
	if err := h.injectOpenPull(state.NewPRKey("o", "r", 1), openPull(1, "me", "abc")); err != nil {
		t.Fatal(err)
	}
	h.advance(time.Millisecond)
	due := h.clock.Now().Add(10 * time.Minute)
	wait := func(reason policy.Reason, at time.Time) {
		t.Helper()
		for end := time.Now().Add(3 * time.Second); time.Now().Before(end); {
			v := e.Snapshot().PRs[0]
			if v.Reason == reason && v.At.Equal(at) {
				return
			}
			time.Sleep(time.Millisecond)
		}
		t.Fatalf("got %+v, want %s at %v", e.Snapshot().PRs[0], reason, at)
	}
	wait(policy.ReasonChecksUnknown, due)
	ctx := gh.WithReadLimits(e.readContext(h.ctx), time.Minute, h.clock.Now)
	if _, err := c.GetPR(ctx, "o", "r", 2); err == nil {
		t.Fatal("expected 503")
	}
	h.barrier()
	wait(policy.ReasonChecksUnknown, due)
	h.watcher.mu.Lock()
	h.watcher.checksErr = nil
	h.watcher.checksState = gh.ChecksPassed
	h.watcher.mu.Unlock()
	h.advance(10*time.Minute - time.Nanosecond)
	if h.watcher.checksCallCount() != 1 {
		t.Fatal("early CI retry")
	}
	h.advance(time.Nanosecond)
	wait("github_read_server", due.Add(50*time.Minute))
	assertNoClaim(t, h)
	if h.watcher.checksCallCount() != 2 || details.Load() != 1 {
		t.Fatalf("checks=%d details=%d", h.watcher.checksCallCount(), details.Load())
	}
}

func TestPendingDeadlineOutlivesCheckReadNeed(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.WaitForChecks = new(true)
	h.cfg.Watch.Debounce = "1ms"
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Retry-After", "3600")
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	c := &gh.Client{BaseURL: srv.URL, HTTP: srv.Client()}
	e := h.engine
	e.watcher = localReads{h.watcher, c}
	h.start()
	defer h.stop()
	h.awaitPollStarted()
	ctx := gh.WithReadLimits(e.readContext(h.ctx), time.Minute, h.clock.Now)
	if _, err := c.HeadChecks(ctx, "o", "r", "other"); err == nil {
		t.Fatal("expected 503")
	}
	now := h.clock.Now()
	key := state.NewPRKey("o", "r", 1)
	if err := e.call(h.ctx, func() error {
		e.observeOpenPull(key, openPull(1, "me", "abc"), now)
		pr := e.prs[key]
		pr.checksSha = "abc"
		pr.checks = policy.RecordChecks(nil, gh.ChecksPending, nil, now)
		e.decideAndDispatch(nil)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	deadline := now.Add(policy.ChecksPendingLimit)
	if v := e.Snapshot().PRs[0]; v.Action != policy.ActionWait || !v.At.Equal(deadline) {
		t.Fatalf("next action %+v, want %v", v, deadline)
	}
	h.advance(policy.ChecksPendingLimit - time.Nanosecond)
	assertNoClaim(t, h)
	h.advance(time.Nanosecond)
	a := h.awaitStarted()
	h.barrier()
	if a.Head != "abc" || len(e.Attempts("", 10)) != 1 || requests.Load() != 1 || h.watcher.checksCallCount() != 0 {
		t.Fatalf("attempt=%+v HTTP=%d checks=%d", a, requests.Load(), h.watcher.checksCallCount())
	}
	h.finishAndWait(a.ID, ExecResult{Draft: draftFor("o", "r", 1, a.Head)})
}
