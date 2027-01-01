package gh

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// Advance only when the scheduler arms a pacing timer. Real TCP and the
// caller's deadline continue to run on wall time.
func pacedServer(t *testing.T, handle http.HandlerFunc) (*Client, *Client, func(time.Duration)) {
	t.Helper()
	server := httptest.NewServer(handle)
	t.Cleanup(server.Close)
	s := NewReadScheduler()
	t.Cleanup(s.Close)
	var elapsed atomic.Int64
	start := time.Now().Truncate(time.Second)
	advance := func(d time.Duration) { elapsed.Add(int64(d)) }
	s.now = func() time.Time { return start.Add(time.Duration(elapsed.Load())) }
	s.after = func(d time.Duration) <-chan time.Time {
		advance(d)
		ch := make(chan time.Time, 1)
		ch <- s.now()
		return ch
	}
	client := func(login string) *Client {
		return &Client{Scheduler: s, BaseURL: server.URL, User: login, HTTP: server.Client()}
	}
	return client("Bot"), client("bot"), advance
}

func TestSharedGitHubReadPacing(t *testing.T) {
	var active, peak, validations, pages atomic.Int32
	var mu sync.Mutex
	var starts []time.Duration
	var now func() time.Time
	var origin time.Time
	a, b, advance := pacedServer(t, func(w http.ResponseWriter, r *http.Request) {
		n := active.Add(1)
		defer active.Add(-1)
		if n > peak.Load() {
			peak.Store(n)
		}
		mu.Lock()
		starts = append(starts, now().Sub(origin))
		mu.Unlock()
		if r.URL.Path == "/repos/o/r/pulls" {
			if r.Header.Get("If-None-Match") != "" {
				validations.Add(1)
				w.WriteHeader(304)
				return
			}
			if r.URL.Query().Get("page") == "" {
				w.Header().Set("Link", fmt.Sprintf("<http://%s/repos/o/r/pulls?page=2>; rel=\"next\"", r.Host))
			} else {
				pages.Add(1)
			}
			w.Header().Set("ETag", "v1")
		}
		fmt.Fprint(w, "[]")
	})
	now = a.Scheduler.now
	origin = now()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			c := []*Client{a, b}[i%2]
			ctx := WithReadClass(ctx, ReadClass(i%4))
			var err error
			switch i % 5 {
			case 0:
				_, cache, e := c.ListOpenPulls(ctx, "o", "r", PullsCache{})
				err = e
				if err == nil {
					_, _, err = c.ListOpenPulls(ctx, "o", "r", cache)
				}
			case 1:
				err = c.do(ctx, "POST", "/graphql", map[string]string{"query": "query { viewer { login } }"}, nil)
			default:
				err = c.do(ctx, "GET", []string{"", "", "/repos/o/r/pulls/1", "/repos/o/r/collaborators/bot/permission", "/repos/o/r/commits/h/check-runs"}[i%5], nil, nil)
			}
			if err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	advance(time.Minute)
	for _, c := range []*Client{a, b} {
		if err := c.do(ctx, "GET", "/user", nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	t.Logf("HTTP starts=%v count=%d peak=%d page2=%d conditional=%d", starts, len(starts), peak.Load(), pages.Load(), validations.Load())
	if len(starts) != 34 || peak.Load() != 1 || pages.Load() != 4 || validations.Load() != 8 {
		t.Fatal("unexpected traffic")
	}
	for i, d := range starts[1:] {
		if d-starts[i] < time.Second {
			t.Fatal("burst", starts)
		}
	}
}

func TestSharedReadLimits(t *testing.T) {
	var calls atomic.Int32
	var now func() time.Time
	a, b, advance := pacedServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch r.URL.Path {
		case "/primary":
			w.Header().Set("X-RateLimit-Remaining", "10")
			w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(now().Unix()+20, 10))
		case "/secondary":
			w.Header().Set("X-RateLimit-Remaining", "4985")
			w.WriteHeader(403)
			fmt.Fprint(w, `{"message":"secondary rate limit"}`)
		case "/retry":
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(429)
		case "/denied":
			w.WriteHeader(403)
		case "/server":
			w.WriteHeader(503)
		}
	})
	now = a.Scheduler.now
	ctx := WithReadLimits(t.Context(), time.Second, now)
	read := func(c *Client, path string, kind ReadFailureKind, wait time.Duration) {
		t.Helper()
		var err error
		if path == "/graphql" {
			err = c.do(ctx, "POST", path, map[string]string{"query": "query {viewer { login }}"}, nil)
		} else {
			err = c.do(ctx, "GET", path, nil, nil)
		}
		f, _ := ReadFailureOf(err)
		if f.Kind != kind || (err != nil && kind == "") || wait > 0 && !f.RetryAt.Equal(now().Add(wait)) {
			t.Fatalf("%s: %+v %v want %s %v", path, f, err, kind, wait)
		}
		if wait > 0 {
			t.Logf("%s wait=%v HTTP count=%d", path, f.RetryAt.Sub(now()), calls.Load())
		}
	}
	read(a, "/primary", "", 0)
	read(b, "/user", ReadRateLimit, 20*time.Second)
	read(b, "/graphql", "", 0)
	advance(19 * time.Second)
	read(b, "/secondary", ReadRateLimit, time.Minute)
	read(a, "/graphql", ReadRateLimit, time.Minute)
	advance(time.Minute)
	read(a, "/secondary", ReadRateLimit, 2*time.Minute)
	advance(2 * time.Minute)
	read(b, "/retry", ReadRateLimit, 7*time.Second)
	advance(6 * time.Second)
	read(a, "/graphql", ReadRateLimit, time.Second)
	advance(time.Second)
	read(a, "/denied", ReadPermission, 0)
	read(b, "/server", ReadServer, 0)
	read(a, "/user", "", 0)
	if calls.Load() != 8 {
		t.Fatal(calls.Load())
	}
}

func TestSharedReadLifecycle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewReadScheduler()
		c := &Client{Scheduler: s}
		ctx := t.Context()
		take := func(ctx context.Context) (func(int, http.Header, []byte) *APIError, error) {
			return s.acquire(ctx, c.readLifetime(""), "host", "bot", "core")
		}
		release, err := take(ctx)
		if err != nil {
			t.Fatal(err)
		}
		order := make(chan ReadClass, 6)
		for _, k := range []ReadClass{ReadFollowup, ReadPoll, ReadPoll, ReadCI, ReadPrepare, ReadInteractive} {
			go func() {
				done, e := take(WithReadClass(ctx, k))
				if e != nil {
					t.Error(e)
					return
				}
				order <- k
				_ = done(200, nil, nil)
			}()
		}
		synctest.Wait()
		_ = release(200, nil, nil)
		var got []ReadClass
		for range 6 {
			got = append(got, <-order)
		}
		if !slices.Equal(got, []ReadClass{ReadInteractive, ReadPrepare, ReadCI, ReadPoll, ReadPoll, ReadFollowup}) {
			t.Fatal(got)
		}
		release, err = take(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, action := range []string{"cancel", "retire", "close"} {
			q, cancel := context.WithCancel(ctx)
			result := make(chan error, 1)
			go func() { _, e := take(q); result <- e }()
			synctest.Wait()
			switch action {
			case "cancel":
				cancel()
			case "retire":
				c.RetireReads()
			case "close":
				s.Close()
			}
			if e := <-result; !errors.Is(e, context.Canceled) {
				t.Fatal(action, e)
			}
			cancel()
			c = &Client{Scheduler: s}
		}
		_ = release(200, nil, nil)
	})
}

func TestSharedReadRelease(t *testing.T) {
	var writes atomic.Int32
	a, _, _ := pacedServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/broken":
			w.Header().Set("Content-Length", "50")
			fmt.Fprint(w, "x")
		case "/refresh":
			w.WriteHeader(401)
		case "/user":
			fmt.Fprint(w, `{"login":"bot"}`)
		case "/write":
			writes.Add(1)
			w.WriteHeader(503)
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := a.do(ctx, "GET", "/broken", nil, nil); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatal(err)
	}
	a.TokenFunc = func(ctx context.Context) (string, error) { return a.VerifyIdentity(ctx) }
	if err := a.do(ctx, "GET", "/refresh", nil, nil); err == nil || a.CurrentToken() != "bot" {
		t.Fatal(err)
	}
	if err := a.do(ctx, "POST", "/write", nil, nil); err == nil || writes.Load() != 1 {
		t.Fatal(err, writes.Load())
	}
}

func TestSharedReadPageCancellation(t *testing.T) {
	var calls atomic.Int32
	a, b, _ := pacedServer(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Link", fmt.Sprintf("<http://%s/repos/o/r/pulls?page=2>; rel=\"next\"", r.Host))
		}
		fmt.Fprint(w, "[]")
	})
	waiting := make(chan struct{})
	tick := make(chan time.Time, 1)
	a.Scheduler.after = func(time.Duration) <-chan time.Time { close(waiting); return tick }
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() { _, _, err := a.ListOpenPulls(ctx, "o", "r", PullsCache{}); result <- err }()
	select {
	case <-waiting:
	case <-time.After(3 * time.Second):
		t.Fatal("page did not queue")
	}
	cancel()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatal("canceled page reached server")
	}
	b.RetireReads()
	if err := b.do(t.Context(), "GET", "/user", nil, nil); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

type scheduledTransport func(*http.Request) (*http.Response, error)

func (f scheduledTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSharedReadHTTPBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewReadScheduler()
		defer s.Close()
		client := &Client{BaseURL: "http://localhost", Scheduler: s, HTTP: &http.Client{Transport: scheduledTransport(func(r *http.Request) (*http.Response, error) {
			deadline, ok := r.Context().Deadline()
			if !ok || time.Until(deadline) != 100*time.Millisecond {
				t.Errorf("HTTP budget %v", time.Until(deadline))
			}
			return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
		})}}
		ctx := WithReadLimits(t.Context(), 100*time.Millisecond, time.Now)
		start := time.Now()
		for range 2 {
			if err := client.do(ctx, "GET", "/user", nil, nil); err != nil {
				t.Fatal(err)
			}
		}
		if time.Since(start) != time.Second {
			t.Fatal(time.Since(start))
		}
		short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
		defer cancel()
		if err := client.do(short, "GET", "/user", nil, nil); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
	})
}

func TestSharedReadGraphQLReserve(t *testing.T) {
	var now func() time.Time
	var calls atomic.Int32
	a, b, _ := pacedServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path == "/graphql" {
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(now().Unix()+30, 10))
			fmt.Fprint(w, `{"errors":[{"type":"RATE_LIMITED"}]}`)
		}
	})
	now = a.Scheduler.now
	ctx := WithReadLimits(t.Context(), time.Second, now)
	for _, c := range []*Client{a, b} {
		err := c.do(ctx, "POST", "/graphql", map[string]string{"query": "query {viewer {login}}"}, nil)
		if f, ok := ReadFailureOf(err); !ok || f.Kind != ReadRateLimit || f.RetryAt.Sub(now()) != 30*time.Second {
			t.Fatal(err, f)
		}
	}
	if err := b.do(ctx, "GET", "/user", nil, nil); err != nil || calls.Load() != 2 {
		t.Fatal(err, calls.Load())
	}
}

func TestSharedReadLateSuccess(t *testing.T) {
	s := NewReadScheduler()
	defer s.Close()
	ctx := t.Context()
	finish, err := s.acquire(ctx, ctx, "host", "bot", "core")
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	g := s.group(readKey{"host", "bot"})
	_ = g.observe("core", 429, http.Header{"Retry-After": {"70"}}, true, s.now())
	g.notify()
	s.mu.Unlock()
	_ = finish(200, http.Header{"X-Ratelimit-Remaining": {"4985"}}, nil)
	if _, err := s.acquire(ctx, ctx, "host", "bot", "graphql"); err == nil {
		t.Fatal("stale response cleared shared cooldown")
	}
	for _, key := range []readKey{{"other", "bot"}, {"host", "other"}} {
		release, err := s.acquire(ctx, ctx, key.host, key.identity, "core")
		if err != nil {
			t.Fatal(err)
		}
		_ = release(200, nil, nil)
	}
}

func TestObserveWriteSecondaryDoesNotBlockReads(t *testing.T) {
	var nowMu sync.Mutex
	cur := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	now := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return cur
	}
	s := NewReadSchedulerWithClock(now, time.After)
	defer s.Close()
	ctx := t.Context()

	// Content-creation secondary 403/429 on writes (with plenty of primary quota)
	// must NOT freeze unrelated GET reads across core or graphql.
	h403 := http.Header{}
	h403.Set("X-RateLimit-Remaining", "4710")
	h403.Set("X-RateLimit-Reset", strconv.FormatInt(cur.Add(40*time.Minute).Unix(), 10))
	s.observeWrite("host", "bot", "core", 403, h403, []byte(`{"message":"You have exceeded a secondary rate limit"}`))
	h429 := http.Header{}
	h429.Set("Retry-After", "120")
	h429.Set("X-RateLimit-Remaining", "4709")
	s.observeWrite("host", "bot", "core", 429, h429, []byte(`{"message":"secondary rate limit"}`))

	for _, resource := range []string{"core", "graphql"} {
		release, err := s.acquire(ctx, ctx, "host", "bot", resource)
		if err != nil {
			t.Fatalf("write secondary rate limit blocked %s read: %v", resource, err)
		}
		_ = release(200, nil, nil)
		nowMu.Lock()
		cur = cur.Add(2 * time.Second)
		nowMu.Unlock()
	}
}

func TestObserveWritePrimaryExhaustionPropagatesToReserve(t *testing.T) {
	cur := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	resetAt := cur.Add(5 * time.Minute)
	s := NewReadSchedulerWithClock(func() time.Time { return cur }, time.After)
	defer s.Close()
	ctx := t.Context()

	h := http.Header{}
	h.Set("X-RateLimit-Remaining", "0")
	h.Set("X-RateLimit-Reset", strconv.FormatInt(resetAt.Unix(), 10))
	s.observeWrite("host", "bot", "core", 403, h, []byte(`{"message":"API rate limit exceeded"}`))

	_, err := s.acquire(ctx, ctx, "host", "bot", "core")
	var apiErr *APIError
	if !errors.As(err, &apiErr) || !apiErr.RateLimited || !apiErr.localReserve {
		t.Fatalf("expected primary core reserve error, got %v", err)
	}
	if !strings.Contains(apiErr.Message, "retry_at "+resetAt.UTC().Format(time.RFC3339)) || !strings.Contains(apiErr.Message, "in 5m0s") {
		t.Fatalf("readLimitError missing retry_at diagnostics: %q", apiErr.Message)
	}
	// Separate GraphQL primary bucket must stay unblocked.
	release, err := s.acquire(ctx, ctx, "host", "bot", "graphql")
	if err != nil {
		t.Fatalf("core primary reserve unexpectedly blocked graphql: %v", err)
	}
	_ = release(200, nil, nil)
}

func TestSecondaryBackoffDoesNotCompoundWithinActiveCooldown(t *testing.T) {
	cur := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	g := &readGroup{identity: "bot", changed: make(chan struct{}), reserve: make(map[string]time.Time)}
	h := http.Header{}
	h.Set("X-RateLimit-Remaining", "4500")

	// First secondary failure starts a 1m cooldown window.
	first := g.observe("core", 403, h, true, cur)
	if first == nil || g.backoff != time.Minute || !g.secondary.Equal(cur.Add(time.Minute)) {
		t.Fatalf("first secondary: backoff=%v secondary=%v err=%v", g.backoff, g.secondary, first)
	}

	// Multiple additional failures arriving inside the same active window must NOT compound.
	for i := 1; i <= 10; i++ {
		_ = g.observe("core", 403, h, true, cur.Add(time.Duration(i)*time.Second))
	}
	if g.backoff != time.Minute || !g.secondary.Equal(cur.Add(time.Minute)) {
		t.Fatalf("compounded within active window: backoff=%v secondary=%v", g.backoff, g.secondary)
	}

	// Explicit Retry-After later than current window is still honored without doubling g.backoff.
	later := cur.Add(10 * time.Second)
	hRetry := http.Header{}
	hRetry.Set("Retry-After", "180")
	hRetry.Set("X-RateLimit-Remaining", "4500")
	_ = g.observe("core", 429, hRetry, true, later)
	if g.backoff != time.Minute || !g.secondary.Equal(later.Add(3*time.Minute)) {
		t.Fatalf("explicit Retry-After: backoff=%v secondary=%v", g.backoff, g.secondary)
	}

	// Once the cooldown expires, a fresh failure without Retry-After escalates 1m -> 2m.
	afterExpiry := g.secondary.Add(time.Second)
	_ = g.observe("core", 403, h, true, afterExpiry)
	if g.backoff != 2*time.Minute || !g.secondary.Equal(afterExpiry.Add(2*time.Minute)) {
		t.Fatalf("post-expiry escalation: backoff=%v secondary=%v", g.backoff, g.secondary)
	}
}

func TestSharedReadIdentityAliases(t *testing.T) {
	for _, firstNamed := range []bool{false, true} {
		var calls atomic.Int32
		a, b, _ := pacedServer(t, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.Header().Set("Retry-After", "90")
			w.WriteHeader(429)
		})
		a.Token, b.Token = "same", "same"
		if firstNamed {
			b.User = ""
		} else {
			a.User = ""
		}
		for _, client := range []*Client{a, b, {BaseURL: a.BaseURL, HTTP: a.HTTP, User: "BOT", Token: "rotated", Scheduler: a.Scheduler}} {
			err := client.do(t.Context(), "GET", "/user", nil, nil)
			if f, ok := ReadFailureOf(err); !ok || f.Kind != ReadRateLimit {
				t.Fatal(err)
			}
		}
		if calls.Load() != 1 {
			t.Fatalf("named first=%t, HTTP calls=%d", firstNamed, calls.Load())
		}
	}
}

func TestSharedReadInteractiveStrictPriority(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewReadScheduler()
		defer s.Close()
		c := &Client{Scheduler: s}
		ctx := t.Context()
		take := func(ctx context.Context) (func(int, http.Header, []byte) *APIError, error) {
			return s.acquire(ctx, c.readLifetime(""), "host", "bot", "core")
		}
		// Advance the regular round-robin cursor to ReadCI so ReadInteractive
		// is NOT next in cyclic order; it must still jump strictly ahead.
		release, err := take(WithReadClass(ctx, ReadPrepare))
		if err != nil {
			t.Fatal(err)
		}
		order := make(chan string, 6)
		enqueue := func(label string, class ReadClass) {
			go func() {
				done, e := take(WithReadClass(ctx, class))
				if e != nil {
					t.Error(e)
					return
				}
				order <- label
				_ = done(200, nil, nil)
			}()
		}
		enqueue("followup", ReadFollowup)
		enqueue("ci", ReadCI)
		enqueue("poll", ReadPoll)
		enqueue("prepare", ReadPrepare)
		synctest.Wait()
		enqueue("interactive-1", ReadInteractive)
		synctest.Wait()
		enqueue("interactive-2", ReadInteractive)
		synctest.Wait()
		_ = release(200, nil, nil)
		var got []string
		for range 6 {
			got = append(got, <-order)
		}
		want := []string{"interactive-1", "interactive-2", "ci", "poll", "prepare", "followup"}
		if !slices.Equal(got, want) {
			t.Fatalf("order = %v, want %v", got, want)
		}
	})
}

func TestSharedReadInteractiveYieldsAfterBurst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewReadScheduler()
		defer s.Close()
		c := &Client{Scheduler: s}
		ctx := t.Context()
		take := func(ctx context.Context) (func(int, http.Header, []byte) *APIError, error) {
			return s.acquire(ctx, c.readLifetime(""), "host", "bot", "core")
		}
		release, err := take(WithReadClass(ctx, ReadPoll))
		if err != nil {
			t.Fatal(err)
		}
		order := make(chan string, 7)
		enqueue := func(label string, class ReadClass) {
			go func() {
				done, e := take(WithReadClass(ctx, class))
				if e != nil {
					t.Error(e)
					return
				}
				order <- label
				_ = done(200, nil, nil)
			}()
		}
		enqueue("prepare", ReadPrepare)
		enqueue("ci", ReadCI)
		synctest.Wait()
		for i := 1; i <= 5; i++ {
			enqueue(fmt.Sprintf("interactive-%d", i), ReadInteractive)
			synctest.Wait()
		}
		_ = release(200, nil, nil)
		var got []string
		for range 7 {
			got = append(got, <-order)
		}
		// After maxInteractiveBurst (4) consecutive interactive grants, one regular
		// queue entry runs to prevent starvation before interactive resumes.
		want := []string{"interactive-1", "interactive-2", "interactive-3", "interactive-4", "prepare", "interactive-5", "ci"}
		if !slices.Equal(got, want) {
			t.Fatalf("order = %v, want %v", got, want)
		}
	})
}
