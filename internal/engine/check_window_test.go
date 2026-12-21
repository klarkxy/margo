package engine

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/watch"
)

func startChecksWindow(h *harness, result watch.Result) {
	h.t.Helper()
	h.cfg.Concurrency = 3
	h.cfg.Watch.WaitForChecks = new(true)
	h.cfg.Watch.Debounce = "1ms"
	h.watcher.results = []watch.Result{result}
	h.start()
	h.t.Cleanup(h.stop)
	h.releasePoll()
	h.advance(2 * time.Millisecond)
}

func TestChecksWindowFollowsReviewCapacity(t *testing.T) {
	h := newHarness(t)
	pulls := make([]gh.Pull, 248)
	for i := range pulls {
		pulls[i] = openPull(i+1, "me", fmt.Sprintf("%040x", i+1))
	}
	gate := make(chan struct{})
	h.watcher.checksGate = gate
	startChecksWindow(h, pullResult("o/r", "o", "r", pulls...))
	if n := len(h.engine.Snapshot().PRs); n != len(pulls) {
		t.Fatalf("observed %d PRs, want %d", n, len(pulls))
	}
	for range 4 {
		select {
		case <-h.watcher.checksStarted:
		case <-time.After(5 * time.Second):
			t.Fatal("initial window did not fill")
		}
	}
	h.barrier()
	first := h.watcher.checksCallCount()
	t.Logf("PRs=%d slots=%d first checks=%d", len(pulls), h.engine.Snapshot().Concurrency, first)
	if first > 4 {
		t.Fatalf("first batch exceeded four checks: %d", first)
	}
	close(gate)
	waitForReserve := func(want int) string {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); ; {
			s := h.engine.Snapshot()
			var ready []string
			for _, pr := range s.PRs {
				if pr.Running == nil && pr.Action == policy.ActionRun {
					ready = append(ready, pr.Head)
				}
			}
			calls := h.watcher.checksCallCount()
			if calls > want || time.Now().After(deadline) {
				t.Fatalf("checks=%d running=%d reserve=%d, want %d/3/1", calls, s.Running, len(ready), want)
			}
			if calls == want && s.Running == 3 && len(ready) == 1 {
				t.Logf("at %v checks=%d running=%d reserve=%d", h.clock.Now(), calls, s.Running, len(ready))
				return ready[0]
			}
			time.Sleep(time.Millisecond)
		}
	}
	a := h.awaitStarted()
	h.awaitStarted()
	h.awaitStarted()
	reserve := waitForReserve(4)
	h.advance(10 * time.Minute)
	if calls := h.watcher.checksCallCount(); calls != 4 {
		t.Fatalf("checks before slot release=%d, want 4", calls)
	}
	h.finishAndWait(a.ID, ExecResult{Draft: draftFor("o", "r", a.PR.Number, a.Head)})
	if next := h.awaitStarted(); next.Head != reserve {
		t.Fatalf("started %s, want reserve %s", next.Head, reserve)
	}
	if next := waitForReserve(5); next == reserve || next == a.Head {
		t.Fatalf("reused head %s as reserve", next)
	}
}

type pendingRepoWatcher struct{ *fakeWatcher }

func (w pendingRepoWatcher) HeadChecks(ctx context.Context, interval time.Duration, owner, repo, sha string) (gh.ChecksState, error) {
	result, err := w.fakeWatcher.HeadChecks(ctx, interval, owner, repo, sha)
	if repo == "big" {
		return gh.ChecksPending, nil
	}
	return result, err
}

func TestChecksWindowPendingRepoAllowsSmallRepo(t *testing.T) {
	h := newHarness(t)
	h.engine.watcher = pendingRepoWatcher{h.watcher}
	gate := make(chan struct{})
	h.watcher.checksGate = gate
	var pulls []gh.Pull
	for n := 1; n <= 20; n++ {
		pulls = append(pulls, openPull(n, "me", fmt.Sprintf("big%d", n)))
	}
	result := pullResult("o/big", "o", "big", pulls...)
	result.Repos = append(result.Repos, watch.RepoPulls{Repo: "o/small", Owner: "o", RepoName: "small", Pulls: []gh.Pull{openPull(1, "me", "small")}})
	startChecksWindow(h, result)
	for range 4 {
		select {
		case <-h.watcher.checksStarted:
		case <-time.After(3 * time.Second):
			t.Fatal("window did not fill")
		}
	}
	h.watcher.mu.Lock()
	batch := append([]string(nil), h.watcher.checksKeys...)
	h.watcher.mu.Unlock()
	close(gate)
	if !slices.Contains(batch, "o/small@small") {
		t.Fatalf("small repository missed first window: %v", batch)
	}
	if a := h.awaitStarted(); a.PR != state.NewPRKey("o", "small", 1) {
		t.Fatalf("started %v while big repo checks pending", a.PR)
	}
}

func TestChecksWindowSharesRepoHead(t *testing.T) {
	h := newHarness(t)
	startChecksWindow(h, pullResult("o/r", "o", "r", openPull(1, "me", "abc"), openPull(2, "me", "abc")))
	a, b := h.awaitStarted(), h.awaitStarted()
	if calls := h.watcher.checksCallCount(); calls != 1 || a.PR == b.PR || a.Head != "abc" || b.Head != "abc" {
		t.Fatalf("checks=%d attempts=%+v %+v", calls, a, b)
	}
}

func TestChecksWindowIgnoresOldHeadSuccess(t *testing.T) {
	h := newHarness(t)
	gate := make(chan struct{})
	h.watcher.checksGate, h.watcher.checksGateSHA = gate, "old"
	startChecksWindow(h, pullResult("o/r", "o", "r", openPull(1, "me", "old")))
	select {
	case <-h.watcher.checksStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("old head checks never started")
	}
	h.watcher.mu.Lock()
	h.watcher.checksState = gh.ChecksPending
	h.watcher.mu.Unlock()
	if err := h.injectOpenPull(state.NewPRKey("o", "r", 1), openPull(1, "me", "new")); err != nil {
		t.Fatal(err)
	}
	close(gate)
	h.advance(2 * time.Millisecond)
	h.expectNoStart()
	if v := h.engine.Snapshot().PRs[0]; v.Head != "new" || v.Reason != policy.ReasonChecksPending || h.watcher.checksCallCount() != 2 {
		t.Fatalf("checks=%d new head=%+v", h.watcher.checksCallCount(), v)
	}
}

func TestChecksWindowHeldWithoutGate(t *testing.T) {
	h := newHarness(t)
	h.watcher.checksErr = gh.ErrReadHeld
	startChecksWindow(h, pullResult("o/r", "o", "r", openPull(1, "me", "abc")))
	for end := time.Now().Add(3 * time.Second); ; {
		v := h.engine.Snapshot().PRs[0]
		if v.Reason == policy.ReasonChecksUnknown && v.At.After(h.clock.Now()) {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("missing permission wake: %+v", v)
		}
		time.Sleep(time.Millisecond)
	}
	h.watcher.mu.Lock()
	h.watcher.checksErr = nil
	h.watcher.checksState = gh.ChecksNone
	h.watcher.mu.Unlock()
	h.advance(10*time.Minute - time.Nanosecond)
	if h.watcher.checksCallCount() != 1 {
		t.Fatal("immediate retry after denied read")
	}
	assertNoClaim(t, h)
	h.advance(time.Nanosecond)
	if a := h.awaitStarted(); a.Head != "abc" || h.watcher.checksCallCount() != 2 {
		t.Fatalf("retry: %+v", a)
	}
}

func TestChecksWindowLateRetryCannotReopenFailure(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.WaitForChecks = new(true)
	h.cfg.Watch.Debounce = "1ms"
	gate := make(chan struct{})
	h.watcher.checksGate = gate
	h.watcher.checksState = gh.ChecksPassed
	h.start()
	defer h.stop()
	h.awaitPollStarted()
	e, now := h.engine, h.clock.Now()
	key := state.NewPRKey("o", "r", 1)
	if err := e.call(h.ctx, func() error {
		e.observeOpenPull(key, openPull(1, "me", "abc"), now.Add(-24*time.Hour))
		p := e.prs[key]
		p.checksSha = "abc"
		p.checks = policy.RecordChecks(nil, gh.ChecksFailed, nil, now.Add(-10*time.Minute))
		p.checks.FirstFailure = now.Add(-24*time.Hour + time.Second)
		e.decideAndDispatch(nil)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-h.watcher.checksStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("retry did not start")
	}
	h.advance(time.Second)
	close(gate)
	for end := time.Now().Add(3 * time.Second); ; {
		v := e.Snapshot().PRs[0]
		if v.Reason == policy.ReasonChecksFailed && v.Action == policy.ActionIdle {
			break
		}
		if time.Now().After(end) || v.Running != nil {
			t.Fatalf("late retry: %+v", v)
		}
		time.Sleep(time.Millisecond)
	}
	assertNoClaim(t, h)
}

func TestChecksWindowLocalGates(t *testing.T) {
	for _, wait := range []bool{false, true} {
		t.Run(fmt.Sprintf("wait=%t", wait), func(t *testing.T) {
			h := newHarness(t)
			h.cfg.Watch.WaitForChecks = &wait
			h.cfg.Watch.Limits.PerHour = 1
			h.watcher.results = []watch.Result{pullResult("o/r", "o", "r", openPull(1, "me", "abc"))}
			h.start()
			defer h.stop()
			h.releasePoll()
			if err := h.engine.call(h.ctx, func() error {
				h.engine.watchStarts = []time.Time{h.clock.Now()}
				h.engine.decideAndDispatch(nil)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			h.advance(5 * time.Minute)
			if v := h.engine.Snapshot().PRs[0]; v.Reason != policy.ReasonQuotaHour || h.watcher.checksCallCount() != 0 {
				t.Fatalf("quota: %+v calls=%d", v, h.watcher.checksCallCount())
			}
			h.advance(55 * time.Minute)
			h.awaitStarted()
			n := h.watcher.checksCallCount()
			if wait && n != 1 || !wait && n != 0 {
				t.Fatalf("wait=%t checks=%d", wait, n)
			}
		})
	}
}

func TestChecksWindowMixedMembers(t *testing.T) {
	for _, retryFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("retryFirst=%t", retryFirst), func(t *testing.T) {
			h := newHarness(t)
			h.cfg.Concurrency = 1
			h.cfg.Watch.WaitForChecks = new(true)
			h.watcher.checksGate = make(chan struct{})
			h.watcher.checksState = gh.ChecksPending
			h.start()
			defer h.stop()
			defer close(h.watcher.checksGate)
			h.awaitPollStarted()
			e, now := h.engine, h.clock.Now()
			if err := e.call(h.ctx, func() error {
				add := func(n int, sha string, retry bool) *prState {
					key := state.NewPRKey("o", "r", n)
					at := now.Add(-10 * time.Minute)
					e.observeOpenPull(key, openPull(n, "me", sha), at)
					p := e.prs[key]
					if retry {
						p.checksSha = sha
						p.checks = policy.RecordChecks(nil, gh.ChecksPending, nil, at)
					}
					e.decideAndDispatch(nil)
					return p
				}
				first := add(1, "shared", retryFirst)
				second := add(2, "shared", !retryFirst)
				spare := add(3, "spare", false)
				fresh := add(4, "fresh", false)
				retry := add(5, "retry", true)
				if first.checksCancel == nil || second.checksCancel == nil || spare.checksCancel == nil || fresh.checksCancel != nil || retry.checksCancel != nil {
					return fmt.Errorf("admitted shared=%t/%t spare=%t extra fresh=%t extra retry=%t", first.checksCancel != nil, second.checksCancel != nil, spare.checksCancel != nil, fresh.checksCancel != nil, retry.checksCancel != nil)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				select {
				case <-h.watcher.checksStarted:
				case <-time.After(3 * time.Second):
					t.Fatal("missing shared or spare read")
				}
			}
			h.watcher.mu.Lock()
			calls := slices.Clone(h.watcher.checksKeys)
			h.watcher.mu.Unlock()
			slices.Sort(calls)
			if !slices.Equal(calls, []string{"o/r@shared", "o/r@spare"}) {
				t.Fatalf("reads=%v", calls)
			}
		})
	}
}

func TestChecksWindowCanceledProbeWakesEarlierWaiter(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.WaitForChecks = new(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) }))
	defer srv.Close()
	c := &gh.Client{BaseURL: srv.URL, HTTP: srv.Client()}
	e := h.engine
	e.watcher = localReads{h.watcher, c}
	host, id := c.ReadIdentity()
	k := policy.GitHubReadKey{Host: host, Identity: id, Repo: "o/r", Operation: "get"}
	permit, _ := e.reads.Acquire(h.ctx, k)
	_, err := c.HeadChecks(gh.WithReadLimits(h.ctx, time.Minute, h.clock.Now), "o", "r", "seed")
	if err == nil {
		t.Fatal("expected server failure")
	}
	permit.Record(err)
	h.clock.Advance(e.reads.Check(k).Until.Sub(h.clock.Now()))
	if !e.reads.Check(k).Probe {
		t.Fatal("expected probe after cooldown")
	}
	h.watcher.checksGate = make(chan struct{})
	h.watcher.checksState = gh.ChecksPassed
	h.start()
	defer h.stop()
	defer close(h.watcher.checksGate)
	h.awaitPollStarted()
	waiter, owner := state.NewPRKey("o", "r", 1), state.NewPRKey("o", "r", 2)
	at := h.clock.Now().Add(-10 * time.Minute)
	if err := e.call(h.ctx, func() error {
		e.observeOpenPull(owner, openPull(2, "me", "old"), at)
		e.decideAndDispatch(nil)
		e.observeOpenPull(waiter, openPull(1, "me", "next"), at)
		e.decideAndDispatch(nil)
		if e.readProbe != e.prs[owner] || e.prs[waiter].decision.Reason != "github_read_permit" {
			return fmt.Errorf("expected earlier waiter: %+v", e.prs[waiter].decision)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	awaitRead := func() {
		t.Helper()
		select {
		case <-h.watcher.checksStarted:
		case <-time.After(2 * time.Second):
			t.Fatalf("no read, waiter=%+v", e.Snapshot().PRs[0])
		}
	}
	awaitRead()
	if err := e.call(h.ctx, func() error {
		pull := openPull(2, "me", "old")
		pull.Draft = true
		e.observeOpenPull(owner, pull, at)
		e.decideAndDispatch(nil)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	awaitRead()
	h.barrier()
	assertNoClaim(t, h)
	if err := e.call(h.ctx, func() error {
		if e.readProbe != e.prs[waiter] || len(e.checkWindow.active) != 1 || e.prs[owner].checks != nil || e.prs[waiter].checksCancel == nil {
			return fmt.Errorf("unexpected probe handoff, active=%d", len(e.checkWindow.active))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	h.watcher.mu.Lock()
	defer h.watcher.mu.Unlock()
	if !slices.Equal(h.watcher.checksKeys, []string{"o/r@old", "o/r@next"}) {
		t.Fatalf("reads=%v", h.watcher.checksKeys)
	}
}

func TestChecksWindowDispatchesExpiredPending(t *testing.T) {
	h := newHarness(t)
	h.cfg.Concurrency = 2
	h.cfg.Watch.WaitForChecks = new(true)
	h.cfg.Watch.Limits.PerHour = 1
	h.watcher.checksState = gh.ChecksFailed
	h.watcher.checksGate = make(chan struct{})
	h.start()
	defer h.stop()
	h.awaitPollStarted()
	e, now := h.engine, h.clock.Now()
	if err := e.call(h.ctx, func() error {
		for n, sha := range []string{"retry", "due", "later"} {
			key := state.NewPRKey("o", "r", n+1)
			e.observeOpenPull(key, openPull(n+1, "me", sha), now.Add(-policy.ChecksPendingLimit+time.Second))
			p := e.prs[key]
			p.checksSha = sha
			p.checks = policy.RecordChecks(nil, gh.ChecksPending, nil, now.Add(-10*time.Minute))
			if n == 0 {
				p.checks = policy.RecordChecks(nil, gh.ChecksFailed, nil, now.Add(-11*time.Minute))
			}
		}
		e.decideAndDispatch(nil)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-h.watcher.checksStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("missing active retry")
	}
	// The clock reaches the pending deadline while its timer callback is still queued.
	h.clock.mu.Lock()
	h.clock.now = now.Add(time.Second)
	h.clock.mu.Unlock()
	close(h.watcher.checksGate)
	select {
	case a := <-h.exec.started:
		if a.Head != "due" {
			t.Fatalf("started %s first", a.Head)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("no dispatch before timer callback: %+v", e.Snapshot().PRs[1])
	}
	h.advance(0)
	h.barrier()
	if s := e.Snapshot(); s.Running != 1 || len(e.Attempts("", 10)) != 1 || s.PRs[2].Reason != policy.ReasonQuotaHour || h.watcher.checksCallCount() != 1 {
		t.Fatalf("running=%d later=%+v reads=%d", s.Running, s.PRs[2], h.watcher.checksCallCount())
	}
}
