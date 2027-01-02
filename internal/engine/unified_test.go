package engine

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/watch"
)

type localReads struct {
	*fakeWatcher
	client *gh.Client
}

func (w localReads) GitHub() *gh.Client { return w.client }

func TestUnifiedPullNextAction(t *testing.T) {
	t.Run("coalesced checks", func(t *testing.T) {
		h := newHarness(t)
		h.cfg.Watch.WaitForChecks = new(true)
		h.cfg.Watch.Debounce = "1ms"
		key := state.NewPRKey("o", "r", 1)
		p := openPull(1, "me", "abc")
		h.watcher.results = []watch.Result{pullResult("o/r", "o", "r", p)}
		gate := make(chan struct{})
		h.watcher.checksGate = gate
		h.start()
		defer h.stop()
		h.releasePoll()
		h.advance(time.Millisecond)
		select {
		case <-h.watcher.checksStarted:
		case <-time.After(5 * time.Second):
			t.Fatal("no CI read")
		}
		for range 20 {
			if err := h.injectOpenPull(key, p); err != nil {
				t.Fatal(err)
			}
			if _, err := h.engine.RefreshWatch(h.ctx); err != nil {
				t.Fatal(err)
			}
			h.engine.DocChanged(key)
		}
		h.barrier()
		if n := h.watcher.checksCallCount(); n != 1 {
			t.Fatalf("CI reads %d", n)
		}
		assertNoClaim(t, h)
		if err := h.engine.Cancel(h.ctx, key); err != nil {
			t.Fatal(err)
		}
		close(gate)
		h.advance(time.Minute)
		if v := h.engine.Snapshot().PRs[0]; v.Reason != policy.ReasonCanceled || !v.At.IsZero() {
			t.Fatalf("cancel %+v", v)
		}
		assertNoClaim(t, h)
		reopened, err := state.OpenBook(h.store, h.clock.Now)
		if err != nil || reopened.CanceledHead(key) != p.HeadSHA {
			t.Fatalf("cancellation not durable: %v", err)
		}
		t.Logf("CI reads=%d, canceled, starts=0", h.watcher.checksCallCount())
	})
	t.Run("identity releases one manual read", func(t *testing.T) {
		h := newHarness(t)
		h.engine.watcher = localReads{h.watcher, nil}
		var count atomic.Int32
		started := make(chan struct{}, 8)
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			count.Add(1)
			started <- struct{}{}
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			fmt.Fprint(w, `{"number":1,"state":"open","head":{"sha":"abc"},"base":{"repo":{"full_name":"o/r"}}}`)
		}))
		defer srv.Close()
		h.start()
		defer h.stop()
		h.releasePoll()
		key := state.NewPRKey("o", "r", 1)
		request := func() {
			t.Helper()
			if _, err := h.engine.Request(h.ctx, key, state.ReviewParams{}, "tray"); err != nil {
				t.Fatal(err)
			}
		}
		request()
		v := h.engine.Snapshot().PRs[0]
		if v.Reason != policy.ReasonIdentityUnknown || !v.At.IsZero() {
			t.Fatalf("identity wait: %+v", v)
		}
		assertNoClaim(t, h)
		if err := h.engine.call(h.ctx, func() error {
			h.engine.watcher = localReads{h.watcher, &gh.Client{BaseURL: srv.URL, HTTP: srv.Client()}}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		h.engine.ConfigChanged()
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("no verification after sign-in")
		}
		for range 20 {
			request()
		}
		assertNoClaim(t, h)
		close(release)
		a := h.awaitStarted()
		if count.Load() != 1 || a.Head != "abc" || a.RequestID != v.Request.ID {
			t.Fatalf("calls=%d attempt=%+v", count.Load(), a)
		}
		h.finishAndWait(a.ID, ExecResult{Draft: draftFor("o", "r", 1, a.Head)})
		t.Logf("manual verification HTTP=%d, starts after identity and verification=1", count.Load())
	})
	t.Run("shared cooldown", func(t *testing.T) {
		h := newHarness(t)
		var requests atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			w.Header().Set("Retry-After", "180")
			http.Error(w, "rate limited", 429)
		}))
		defer srv.Close()
		c := &gh.Client{BaseURL: srv.URL, HTTP: srv.Client(), Scheduler: gh.NewReadSchedulerWithClock(h.clock.Now, time.After)}
		defer c.Scheduler.Close()
		h.engine.watcher = localReads{h.watcher, c}
		h.engine.reads = policy.NewGitHubReadGate(h.clock.Now, func(time.Duration) time.Duration { return 0 })
		h.start()
		defer h.stop()
		h.releasePoll()
		ctx := gh.WithReadLimits(h.engine.readContext(h.ctx), time.Minute, h.clock.Now)
		if _, err := c.GetPR(ctx, "o", "r", 1); err == nil {
			t.Fatal("missing 429")
		}
		h.barrier()
		for i := 1; i <= 248; i++ {
			key := state.NewPRKey("o", "r", i)
			if _, err := h.engine.Request(h.ctx, key, state.ReviewParams{}, "tray"); err != nil {
				t.Fatal(err)
			}
		}
		due := h.clock.Now().Add(3 * time.Minute)
		for _, v := range h.engine.Snapshot().PRs {
			if v.Action != policy.ActionWait || !v.At.Equal(due) {
				t.Fatalf("wait %+v, want %v", v, due)
			}
		}
		h.advance(3*time.Minute - time.Nanosecond)
		assertNoClaim(t, h)
		if requests.Load() != 1 {
			t.Fatal("early probe")
		}
		h.advance(time.Nanosecond)
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) && !h.engine.Snapshot().PRs[0].At.After(due) {
			time.Sleep(time.Millisecond)
		}
		v := h.engine.Snapshot().PRs[0]
		if requests.Load() != 2 || !v.At.Equal(due.Add(3*time.Minute)) {
			t.Fatalf("calls=%d, decision=%+v", requests.Load(), v)
		}
		assertNoClaim(t, h)
		t.Logf("248 waiting, HTTP=%d including initial 429, reason=%s next=%s", requests.Load(), v.Reason, v.At)
	})
	t.Run("retry selection", func(t *testing.T) {
		q := newPrepareQueue(t, map[string]int{"r": 1}, false)
		q.online.Store(true)
		first := q.awaitStarted()
		// Exercise batch retry selection and deduplication. Size refusals are tested separately.
		q.finishAndWait(first.ID, ExecResult{Err: fmt.Errorf("review failed")})
		preview, err := q.engine.PreviewBatchRetry(q.ctx, BatchFilter{AttemptIDs: []string{first.ID, first.ID}})
		if err != nil || preview.Retryable != 1 {
			t.Fatalf("preview=%+v err=%v", preview, err)
		}
		if _, err := q.engine.CommitBatchRetry(q.ctx, BatchCommit{PreviewID: preview.ID, Account: preview.Account, BatchID: "batch-unified", All: true}); err != nil {
			t.Fatalf("commit: %v", err)
		}
		a := q.awaitStarted()
		q.finishAndWait(a.ID, ExecResult{Draft: draftFor("o", "r", 1, a.Head)})
		stale, err := q.engine.PreviewBatchRetry(q.ctx, BatchFilter{AttemptIDs: []string{first.ID}})
		if err != nil || stale.Retryable != 0 {
			t.Fatalf("stale selection=%+v err=%v", stale, err)
		}
		if err := q.injectOpenPull(first.PR, openPull(1, "me", "abc")); err != nil {
			t.Fatal(err)
		}
		q.expectNoStart()
	})
	t.Run("old head", TestDiscovery_T26StaleCheckIgnored)
	t.Run("pause", TestDiscovery_T26PauseCancelsInflightAndRefreshesOnResume)
	t.Run("identity", TestDiscovery_T27PausedAccountSwitchDropsReviewerFacts)
	t.Run("restart", TestRestartPreservesRetryDeadline)
	t.Run("stagger", TestRestartStaggersInterruptedRetries)
}

func TestDetailAdmissionAndCancellation(t *testing.T) {
	h := newHarness(t)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "3600")
			http.Error(w, "slow down", 429)
			return
		}
		fmt.Fprint(w, `{"number":1,"state":"open","head":{"sha":"abc"},"base":{"repo":{"full_name":"o/r"}}}`)
	}))
	defer server.Close()
	c := &gh.Client{BaseURL: server.URL, HTTP: server.Client()}
	seed := &gh.Client{BaseURL: server.URL, HTTP: server.Client()}
	h.engine.watcher = localReads{h.watcher, c}
	h.start()
	defer h.stop()
	h.awaitPollStarted()
	e := h.engine
	key := state.NewPRKey("o", "r", 1)
	if _, err := seed.GetPR(gh.WithReadLimits(e.readContext(h.ctx), time.Minute, h.clock.Now), "o", "r", 2); err == nil {
		t.Fatal("expected 429")
	}
	read, err := callActor(e, h.ctx, func() (*detailRead, error) {
		pr := e.pr(key)
		pr.awaitVerification("missing")
		return e.startDetail(pr, c, false), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-read.done:
	case <-time.After(5 * time.Second):
		t.Fatal("held read stuck")
	}
	v := e.Snapshot().PRs[0]
	if calls.Load() != 1 || v.VerificationReason != "missing" || v.Reason != "github_read_rate_limit" || !v.At.Equal(h.clock.Now().Add(time.Hour)) {
		t.Fatalf("held: calls=%d view=%+v", calls.Load(), v)
	}
	host, id := c.ReadIdentity()
	next, err := callActor(e, h.ctx, func() (*detailRead, error) {
		pr := e.prs[key]
		if !pr.lastProbe.IsZero() {
			return nil, fmt.Errorf("denial counted as probe")
		}
		old := e.startDetail(pr, c, false)
		pr.cancelDetail()
		pr.obs = &policy.Observation{State: "closed"}
		e.reads.Reset(host, id)
		fresh := e.startDetail(pr, c, true)
		if fresh == old {
			return nil, fmt.Errorf("reused canceled read")
		}
		return fresh, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-next.done:
	case <-time.After(5 * time.Second):
		t.Fatal("recheck stuck")
	}
	if next.err != nil || e.Snapshot().PRs[0].Head != "abc" {
		t.Fatalf("reopen: %v", next.err)
	}
}

func assertNoClaim(t *testing.T, h *harness) {
	t.Helper()
	if err := h.engine.call(h.ctx, func() error {
		e := h.engine
		if e.runningCount() != 0 || len(e.watchStarts) != 0 || len(e.attempts) != 0 {
			return fmt.Errorf("running=%d quota=%d attempts=%d", e.runningCount(), len(e.watchStarts), len(e.attempts))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
