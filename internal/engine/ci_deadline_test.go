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

func TestPendingDeadlineOutlivesCheckReadNeed(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.WaitForChecks = new(true)
	h.cfg.Watch.Debounce = "1ms"
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Retry-After", "3600")
		http.Error(w, "unavailable", 503)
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
