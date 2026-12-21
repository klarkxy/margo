package watch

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

	"github.com/klarkxy/margo/internal/gh"
)

type checksWaiter struct {
	context.Context
	waiting chan struct{}
	once    sync.Once
}

func (c *checksWaiter) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

func TestHeadChecksSharedCancellation(t *testing.T) {
	for _, all := range []bool{false, true} {
		t.Run(fmt.Sprintf("cancelAll=%t", all), func(t *testing.T) {
			started, stopped, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var calls atomic.Int32
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 {
					close(started)
					select {
					case <-r.Context().Done():
						close(stopped)
						return
					case <-release:
					}
				}
				fmt.Fprint(w, `{"check_runs":[{"status":"completed","conclusion":"failure"}]}`)
			}))
			defer s.Close()
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			w := New(Options{GitHub: &gh.Client{BaseURL: s.URL, HTTP: s.Client()}})
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			fetch := func(ctx context.Context, sha string) error {
				state, err := w.HeadChecks(ctx, time.Minute, "o", "r", sha)
				if err == nil && state != gh.ChecksFailed {
					return fmt.Errorf("got %v", state)
				}
				return err
			}
			first, stopFirst := context.WithCancel(ctx)
			defer stopFirst()
			second, stopSecond := context.WithCancel(ctx)
			defer stopSecond()
			waiter := &checksWaiter{Context: second, waiting: make(chan struct{})}
			a, b := make(chan error, 1), make(chan error, 1)
			go func() { a <- fetch(first, "abc") }()
			select {
			case <-started:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			go func() { b <- fetch(waiter, "ABC") }()
			select {
			case <-waiter.waiting:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			stopFirst()
			if err := <-a; !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
			if all {
				stopSecond()
				if err := <-b; !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
				select {
				case <-stopped:
				case <-ctx.Done():
					t.Fatal("request still running")
				}
			} else {
				unblock()
				if err := <-b; err != nil {
					t.Fatal(err)
				}
			}
			if calls.Load() != 1 {
				t.Fatalf("shared calls=%d", calls.Load())
			}
			if err := fetch(ctx, "abc"); err != nil || (calls.Load() == 2) != all {
				t.Fatalf("retry/cache: %v calls=%d", err, calls.Load())
			}
		})
	}
}

func TestHeadChecksScheduledReads(t *testing.T) {
	var active, calls atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if active.Add(1) > 1 {
			t.Error("overlapping background reads")
		}
		defer active.Add(-1)
		if calls.Add(1) == 1 {
			close(started)
			<-release
		}
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer s.Close()
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	scheduler := gh.NewReadScheduler()
	defer scheduler.Close()
	w := New(Options{GitHub: &gh.Client{BaseURL: s.URL, HTTP: s.Client(), Scheduler: scheduler}})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := w.HeadChecks(ctx, time.Minute, "o", "r", "first")
		result <- err
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	queued, stop := context.WithTimeout(ctx, 50*time.Millisecond)
	defer stop()
	if _, err := w.HeadChecks(queued, time.Minute, "o", "r", "next"); !errors.Is(err, gh.ErrReadHeld) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("queued: %v", err)
	}
	unblock()
	err := <-result
	if f, ok := gh.ReadFailureOf(err); !ok || f.Kind != gh.ReadRateLimit || errors.Is(err, gh.ErrReadHeld) {
		t.Fatalf("wire failure: %v", err)
	}
	if _, err := w.HeadChecks(ctx, time.Minute, "o", "r", "next"); !errors.Is(err, gh.ErrReadHeld) || calls.Load() != 1 {
		t.Fatalf("cooldown: %v calls=%d", err, calls.Load())
	}
}
