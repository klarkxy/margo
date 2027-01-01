package llm

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestProviderListSharesSuccessfulCatalogWithContextLookups(t *testing.T) {
	ResetRemoteModelsCacheForTest()
	t.Cleanup(ResetRemoteModelsCacheForTest)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		n := calls.Add(1)
		_, _ = fmt.Fprintf(w, `{"data":[{"id":"m","tool_call":true,"context_length":%d}]}`, n*1000)
	}))
	defer server.Close()
	p := Provider{Name: "gateway", BaseURL: server.URL, APIKey: "first"}
	ctx := t.Context()
	if w := LookupRemoteContextWindow(ctx, p, "m"); w != 1000 {
		t.Fatalf("lookup: %d", w)
	}
	check := func(refresh bool, want int) {
		t.Helper()
		m, err := ListProviderModels(ctx, p, refresh)
		if err != nil || len(m) != 1 || m[0].ID != "m" || m[0].ToolCall == nil || !*m[0].ToolCall || m[0].ContextWindow != want {
			t.Fatalf("models=%v, err=%v, want window %d (requests=%d)", m, err, want, calls.Load())
		}
		// Consumers must not own the cached slice or nested tool flag.
		m[0].ID = "edited"
		*m[0].ToolCall = false
		if w := LookupRemoteContextWindow(ctx, p, "m"); w != want {
			t.Fatalf("cached window: %d, want %d", w, want)
		}
	}
	check(false, 1000)
	check(false, 1000)
	check(true, 2000)
	check(false, 2000)
	p.APIKey = "rotated"
	check(false, 3000)
	p.Protocol = ProtocolAnthropic
	check(false, 4000)
	key := remoteModelsCacheKey(p)
	remoteModelsCacheMu.Lock()
	entry := remoteModelsCache[key]
	entry.fetchedAt = time.Now().Add(-2 * remoteModelsCacheTTL)
	remoteModelsCache[key] = entry
	remoteModelsCacheMu.Unlock()
	check(false, 5000)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := ListProviderModels(cancelled, p, false); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled hit: %v", err)
	}
	if calls.Load() != 5 {
		t.Fatalf("unexpected fetch: %d", calls.Load())
	}
}

func TestProviderCatalogCoalescesOnlySuccessfulLists(t *testing.T) {
	ResetRemoteModelsCacheForTest()
	t.Cleanup(ResetRemoteModelsCacheForTest)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if n := calls.Add(1); n <= 2 {
			http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"m","context_length":64000}]}`))
	}))
	defer server.Close()
	p := Provider{Name: "gateway", BaseURL: server.URL}
	for range 2 {
		if w := LookupRemoteContextWindow(t.Context(), p, "m"); w != 0 {
			t.Fatalf("negative cache: %d", w)
		}
	}
	if _, err := ListProviderModels(t.Context(), p, false); err == nil {
		t.Fatal("a failed context lookup must not suppress or satisfy a catalog request")
	}
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			m, err := ListProviderModels(t.Context(), p, false)
			if err != nil || len(m) != 1 || m[0].ContextWindow != 64000 {
				t.Errorf("concurrent listing: %v, %v", m, err)
			}
		})
	}
	wg.Wait()
	if n := calls.Load(); n != 3 {
		t.Fatalf("expected two failures and one successful fetch, got %d", n)
	}
}

func TestProviderCatalogCancelIsolationAndRefreshOrder(t *testing.T) {
	ResetRemoteModelsCacheForTest()
	t.Cleanup(ResetRemoteModelsCacheForTest)
	var calls atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if n == 1 {
			close(started)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		_, _ = fmt.Fprintf(w, `{"data":[{"id":"m","context_length":%d}]}`, 1000*n)
	}))
	defer server.Close()
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	p := Provider{Name: "gateway", BaseURL: server.URL}
	key := remoteModelsCacheKey(p)
	first, cancel := context.WithCancel(t.Context())
	defer cancel()
	one := make(chan error, 1)
	go func() { _, err := ListProviderModels(first, p, false); one <- err }()
	<-started
	two := make(chan []ProviderModel, 1)
	go func() { models, _ := ListProviderModels(t.Context(), p, false); two <- models }()
	deadline := time.Now().Add(3 * time.Second)
	for {
		remoteModelsCacheMu.Lock()
		call := remoteModelsFly[key]
		joined := call != nil && call.waiters == 2
		remoteModelsCacheMu.Unlock()
		if joined {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("second caller did not join")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	if err := <-one; !errors.Is(err, context.Canceled) {
		t.Fatalf("first caller: %v", err)
	}
	fresh, err := ListProviderModels(t.Context(), p, true)
	if err != nil || len(fresh) != 1 || fresh[0].ContextWindow != 2000 {
		t.Fatalf("refresh: %v %v", fresh, err)
	}
	unblock()
	if got := <-two; len(got) != 1 || got[0].ContextWindow != 1000 {
		t.Fatalf("other caller lost its result: %v", got)
	}
	if cached := LookupRemoteContextWindow(t.Context(), p, "m"); cached != 2000 || calls.Load() != 2 {
		t.Fatalf("stale writeback %d, calls=%d", cached, calls.Load())
	}
}

func TestContextLookupTimeoutDoesNotBlockCatalogOrRepeat(t *testing.T) {
	ResetRemoteModelsCacheForTest()
	t.Cleanup(ResetRemoteModelsCacheForTest)
	previous := remoteContextWindowLookupTimeout
	remoteContextWindowLookupTimeout = 200 * time.Millisecond
	t.Cleanup(func() { remoteContextWindowLookupTimeout = previous })
	var calls atomic.Int32
	started := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			close(started)
			<-r.Context().Done()
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"m","context_length":4096}]}`))
	}))
	defer server.Close()
	p := Provider{Name: "gateway", BaseURL: server.URL}
	key := remoteModelsCacheKey(p)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan int, 1)
	go func() { result <- LookupRemoteContextWindow(ctx, p, "m") }()
	<-started
	remoteModelsCacheMu.Lock()
	call := remoteModelsFly[key]
	remoteModelsCacheMu.Unlock()
	if call == nil {
		t.Fatal("missing active lookup")
	}
	cancel()
	if got := <-result; got != 0 {
		t.Fatalf("cancelled lookup: %d", got)
	}
	<-call.done
	if got := LookupRemoteContextWindow(t.Context(), p, "m"); got != 0 || calls.Load() != 1 {
		t.Fatalf("repeated failed fetch: %d with %d calls", got, calls.Load())
	}
	if got, err := ListProviderModels(t.Context(), p, false); err != nil || len(got) != 1 || got[0].ContextWindow != 4096 {
		t.Fatalf("catalog after timeout: %v, %v", got, err)
	}
}
