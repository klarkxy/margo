package layerfs

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func init() {
	if len(os.Args) < 3 || os.Args[1] != "margo-resilience-stub" {
		return
	}
	switch os.Args[2] {
	case "hang":
		time.Sleep(30 * time.Second)
	default:
		os.Exit(2)
	}
	os.Exit(0)
}

func resetProbeCacheForTest(t *testing.T) {
	t.Helper()
	probes.Lock()
	saved := probes.entries
	probes.entries = make(map[probeKey]*probeResult)
	probes.Unlock()
	origNow := probeNow
	origCheck := probeCheck
	t.Cleanup(func() {
		probes.Lock()
		probes.entries = saved
		probes.Unlock()
		probeNow = origNow
		probeCheck = origCheck
	})
}

func stubResilienceExec(t *testing.T, modeFn func(call int32) string) *atomic.Int32 {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	orig := execCommandContext
	execCommandContext = func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
		n := calls.Add(1)
		mode := modeFn(n)
		return orig(ctx, exe, "margo-resilience-stub", mode)
	}
	t.Cleanup(func() { execCommandContext = orig })
	return &calls
}

func TestClientOpAndTimeoutAttribution(t *testing.T) {
	resetProbeCacheForTest(t)
	stubResilienceExec(t, func(int32) string { return "hang" })

	c, err := New(Config{Command: "fake-layerfs", CallTimeout: "60ms"}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name         string
		run          func(context.Context) error
		wantOp       string
		forbidSubstr string
	}{
		{
			name:   "probe call_timeout",
			run:    func(ctx context.Context) error { return c.ProbeStrict(ctx) },
			wantOp: "probe",
		},
		{
			name: "tool_read call_timeout omits path",
			run: func(ctx context.Context) error {
				return c.Call(ctx, nil, nil, "file", "read", "margo/secret_proj", "c_1", "/secret/private-file.txt")
			},
			wantOp:       "tool_read",
			forbidSubstr: "private-file.txt",
		},
		{
			name: "tool_search call_timeout omits pattern",
			run: func(ctx context.Context) error {
				return c.Call(ctx, nil, nil, "file", "grep", "margo/secret_proj", "c_1", "topsecret-regex")
			},
			wantOp:       "tool_search",
			forbidSubstr: "topsecret-regex",
		},
		{
			name: "git_import call_timeout",
			run: func(ctx context.Context) error {
				return c.Call(ctx, []byte("[]"), nil, "file", "apply", "margo/secret_proj", "tmp_1")
			},
			wantOp:       "git_import",
			forbidSubstr: "secret_proj",
		},
		{
			name: "compact call_timeout",
			run: func(ctx context.Context) error {
				return c.Call(ctx, nil, nil, "store", "compact", "margo")
			},
			wantOp: "compact",
		},
		{
			name: "project_init call_timeout",
			run: func(ctx context.Context) error {
				return c.InitProject(ctx, "margo/secret_proj")
			},
			wantOp:       "project_init",
			forbidSubstr: "secret_proj",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.run(t.Context())
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("expected DeadlineExceeded, got %v", err)
			}
			if !IsCallTimeout(err) {
				t.Fatalf("expected IsCallTimeout=true, got %v", err)
			}
			var opErr *OpError
			if !errors.As(err, &opErr) {
				t.Fatalf("expected *OpError, got %T (%v)", err, err)
			}
			if opErr.Op != tc.wantOp || opErr.Source != TimeoutCall || opErr.Limit != 60*time.Millisecond || opErr.Elapsed <= 0 {
				t.Fatalf("unexpected OpError: %+v", opErr)
			}
			msg := err.Error()
			if !strings.Contains(msg, "layerfs "+tc.wantOp) || !strings.Contains(msg, "call_timeout") {
				t.Fatalf("error message missing attribution: %q", msg)
			}
			if tc.forbidSubstr != "" && strings.Contains(msg, tc.forbidSubstr) {
				t.Fatalf("error message leaked sensitive argument %q: %q", tc.forbidSubstr, msg)
			}
		})
	}

	t.Run("parent deadline is attributed to caller_deadline not call_timeout", func(t *testing.T) {
		longClient, err := New(Config{Command: "fake-layerfs", CallTimeout: "5s"}, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		parentCtx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		err = longClient.Call(parentCtx, nil, nil, "file", "read", "margo/p", "c_1", "/a.go")
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected DeadlineExceeded, got %v", err)
		}
		if IsCallTimeout(err) {
			t.Fatalf("parent deadline must not be classified as call_timeout: %v", err)
		}
		var opErr *OpError
		if !errors.As(err, &opErr) || opErr.Op != "tool_read" || opErr.Source != TimeoutCaller {
			t.Fatalf("unexpected OpError for caller deadline: %+v", opErr)
		}
	})

	t.Run("caller cancellation preserves Canceled without call_timeout", func(t *testing.T) {
		longClient, err := New(Config{Command: "fake-layerfs", CallTimeout: "5s"}, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		parentCtx, cancel := context.WithCancel(t.Context())
		go func() {
			time.Sleep(40 * time.Millisecond)
			cancel()
		}()
		err = longClient.Call(parentCtx, nil, nil, "file", "read", "margo/p", "c_1", "/a.go")
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected Canceled, got %v", err)
		}
		if IsCallTimeout(err) {
			t.Fatalf("caller cancel must not be classified as call_timeout: %v", err)
		}
	})
}

func TestProbeNegativeTimeoutCacheNoSpinAndStrictIsolation(t *testing.T) {
	resetProbeCacheForTest(t)

	var clockMu sync.Mutex
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	probeNow = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	var calls atomic.Int32
	var shouldFail atomic.Bool
	shouldFail.Store(true)
	leaderStarted := make(chan struct{})
	releaseLeader := make(chan struct{})

	probeCheck = func(c *Client, ctx context.Context) error {
		n := calls.Add(1)
		if n == 1 {
			close(leaderStarted)
			<-releaseLeader
		}
		if shouldFail.Load() {
			return &OpError{
				Op:      "probe",
				Source:  TimeoutCall,
				Limit:   c.timeout,
				Elapsed: c.timeout,
				Err:     context.DeadlineExceeded,
			}
		}
		return nil
	}

	c, err := OpenExisting(Config{Command: "fake-layerfs", CallTimeout: "15s"}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	// Launch leader + 6 concurrent non-strict waiters. All must coalesce onto 1 check
	// and return promptly without spinning once the leader hits call_timeout.
	const workers = 7
	errs := make([]error, workers)
	var wg sync.WaitGroup
	wg.Add(workers)
	doneCh := make(chan struct{})

	// Start leader first so all waiters reliably join the in-flight probe.
	go func() {
		defer wg.Done()
		errs[0] = c.Probe(t.Context())
	}()
	<-leaderStarted
	for i := 1; i < workers; i++ {
		go func(idx int) {
			defer wg.Done()
			errs[idx] = c.Probe(t.Context())
		}(i)
	}
	// Let waiters park on <-p.done before releasing the leader.
	time.Sleep(20 * time.Millisecond)
	close(releaseLeader)

	go func() {
		wg.Wait()
		close(doneCh)
	}()

	select {
	case <-doneCh:
	case <-time.After(3 * time.Second):
		t.Fatal("concurrent non-strict Probe waiters spun or hung on cached DeadlineExceeded")
	}

	if got := calls.Load(); got != 1 {
		t.Fatalf("expected 1 coalesced probe check, got %d", got)
	}
	for i, perr := range errs {
		if !errors.Is(perr, context.DeadlineExceeded) || !IsCallTimeout(perr) {
			t.Fatalf("worker %d: expected cached call_timeout, got %v", i, perr)
		}
	}

	// Within 60s TTL, another non-strict Probe hits the negative cache with 0 new checks.
	advance(30 * time.Second)
	shouldFail.Store(false)
	if err := c.Probe(t.Context()); !IsCallTimeout(err) {
		t.Fatalf("expected cached call_timeout at +30s, got %v", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("cached non-strict Probe unexpectedly invoked check (calls=%d)", got)
	}

	// Strict mode on the exact same client must NOT skip probing due to the non-strict cache.
	if err := c.ProbeStrict(t.Context()); err != nil {
		t.Fatalf("ProbeStrict should bypass non-strict negative timeout cache and succeed, got %v", err)
	}
	callsAfterStrict := calls.Load()
	if callsAfterStrict != 2 {
		t.Fatalf("expected ProbeStrict to run 1 live check, got total calls=%d", callsAfterStrict)
	}

	// Non-strict cache remains intact until 60s TTL elapses.
	if err := c.Probe(t.Context()); !IsCallTimeout(err) {
		t.Fatalf("expected non-strict Probe still cached at +30s, got %v", err)
	}
	if calls.Load() != callsAfterStrict {
		t.Fatalf("non-strict Probe at +30s unexpectedly invoked check")
	}

	// After 60s TTL expires, non-strict Probe re-probes and succeeds.
	advance(31 * time.Second)
	if err := c.Probe(t.Context()); err != nil {
		t.Fatalf("expected non-strict Probe to recover after 60s TTL, got %v", err)
	}
	if calls.Load() != 3 {
		t.Fatalf("expected fresh check after negative cache expiry, got calls=%d", calls.Load())
	}
}

func TestProbeStrictTimeoutNotCachedAndWaiterRecovers(t *testing.T) {
	resetProbeCacheForTest(t)

	var calls atomic.Int32
	leaderStarted := make(chan struct{})
	releaseLeader := make(chan struct{})

	probeCheck = func(c *Client, _ context.Context) error {
		n := calls.Add(1)
		if n == 1 {
			close(leaderStarted)
			<-releaseLeader
			return &OpError{
				Op:      "probe",
				Source:  TimeoutCall,
				Limit:   c.timeout,
				Elapsed: c.timeout,
				Err:     context.DeadlineExceeded,
			}
		}
		return nil
	}

	c, err := OpenExisting(Config{Command: "fake-layerfs", CallTimeout: "15s"}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	// Start leader and a concurrent strict waiter. Leader fails call #1 with call_timeout,
	// deletes the uncached entry before closing p.done, and waiter retries cleanly on call #2.
	leaderErrCh := make(chan error, 1)
	waiterErrCh := make(chan error, 1)

	go func() {
		leaderErrCh <- c.ProbeStrict(t.Context())
	}()
	<-leaderStarted
	go func() {
		waiterErrCh <- c.ProbeStrict(t.Context())
	}()
	time.Sleep(20 * time.Millisecond)
	close(releaseLeader)

	select {
	case err := <-leaderErrCh:
		if !IsCallTimeout(err) {
			t.Fatalf("expected leader call_timeout, got %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("strict leader timed out")
	}

	select {
	case err := <-waiterErrCh:
		if err != nil {
			t.Fatalf("expected strict waiter to retry and succeed without spinning, got %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("strict waiter hung or spun")
	}

	if got := calls.Load(); got != 2 {
		t.Fatalf("expected 2 strict probe checks (leader timeout + waiter retry), got %d", got)
	}
}

func TestProbeCallerDeadlineAndCancelDoNotPoisonCache(t *testing.T) {
	t.Run("leader caller deadline does not poison non-strict cache", func(t *testing.T) {
		resetProbeCacheForTest(t)

		var calls atomic.Int32
		leaderStarted := make(chan struct{})
		probeCheck = func(_ *Client, ctx context.Context) error {
			n := calls.Add(1)
			if n == 1 {
				close(leaderStarted)
				<-ctx.Done()
				return wrapCallerContextErr("probe", 40*time.Millisecond, ctx.Err())
			}
			return nil
		}

		c, err := OpenExisting(Config{Command: "fake-layerfs", CallTimeout: "15s"}, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}

		shortCtx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()

		leaderErrCh := make(chan error, 1)
		waiterErrCh := make(chan error, 1)
		go func() {
			leaderErrCh <- c.Probe(shortCtx)
		}()
		<-leaderStarted
		go func() {
			waiterErrCh <- c.Probe(t.Context())
		}()

		select {
		case leaderErr := <-leaderErrCh:
			if !errors.Is(leaderErr, context.DeadlineExceeded) || IsCallTimeout(leaderErr) {
				t.Fatalf("expected leader caller_deadline (not call_timeout), got %v", leaderErr)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("leader caller_deadline probe hung")
		}
		select {
		case waiterErr := <-waiterErrCh:
			if waiterErr != nil {
				t.Fatalf("waiter should recover after leader caller deadline, got %v", waiterErr)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("waiter hung or spun after leader caller deadline")
		}
	})

	t.Run("leader cancellation does not poison non-strict cache", func(t *testing.T) {
		resetProbeCacheForTest(t)

		var calls atomic.Int32
		leaderStarted := make(chan struct{})
		probeCheck = func(_ *Client, ctx context.Context) error {
			n := calls.Add(1)
			if n == 1 {
				close(leaderStarted)
				<-ctx.Done()
				return wrapCallerContextErr("probe", 20*time.Millisecond, ctx.Err())
			}
			return nil
		}

		c, err := OpenExisting(Config{Command: "fake-layerfs", CallTimeout: "15s"}, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}

		cancelCtx, cancel := context.WithCancel(t.Context())
		leaderErrCh := make(chan error, 1)
		waiterErrCh := make(chan error, 1)
		go func() {
			leaderErrCh <- c.Probe(cancelCtx)
		}()
		<-leaderStarted
		go func() {
			waiterErrCh <- c.Probe(t.Context())
		}()
		time.Sleep(20 * time.Millisecond)
		cancel()

		select {
		case leaderErr := <-leaderErrCh:
			if !errors.Is(leaderErr, context.Canceled) {
				t.Fatalf("expected leader context.Canceled, got %v", leaderErr)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("leader canceled probe hung")
		}
		select {
		case waiterErr := <-waiterErrCh:
			if waiterErr != nil {
				t.Fatalf("waiter should recover after leader cancellation, got %v", waiterErr)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("waiter hung or spun after leader cancellation")
		}
	})
}
