package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/store"
)

func TestIdleServiceDoesNotBusySpinOnEmptyOrBlockedQueue(t *testing.T) {
	restoreCache := store.SetCacheDirForTest(t.TempDir())
	t.Cleanup(restoreCache)
	db, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/user" {
			fmt.Fprint(w, `{"login":"me"}`)
			return
		}
		fmt.Fprint(w, `[]`)
	}))
	t.Cleanup(srv.Close)

	var cfgLoads atomic.Int64
	now := time.Date(2026, 12, 5, 14, 0, 0, 0, time.UTC)
	blockJob1 := make(chan struct{})
	job1Started := make(chan struct{})

	svc := New(Options{
		DB:     db,
		GitHub: &gh.Client{BaseURL: srv.URL, Token: "t", HTTP: srv.Client()},
		Now:    func() time.Time { return now },
		LoadConfig: func() (store.Config, error) {
			cfgLoads.Add(1)
			return store.Config{
				Model:       "m",
				Concurrency: 3,
				Watch:       store.WatchConfig{Interval: "1h", Debounce: "5m", MaxJobs: 3},
			}, nil
		},
		Review: func(_ context.Context, _ runner.Deps, req runner.PRRequest) (runner.PRResult, error) {
			if req.Number == 1 {
				select {
				case <-job1Started:
				default:
					close(job1Started)
				}
				<-blockJob1
			}
			return runner.PRResult{}, nil
		},
		WorkerTick: time.Hour,
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- svc.Run(ctx) }()

	// Case 1: completely empty queue over 250ms with 1h ticker.
	time.Sleep(250 * time.Millisecond)
	if got := cfgLoads.Load(); got > 2 {
		close(blockJob1)
		cancel()
		<-done
		t.Fatalf("empty queue busy-looped: LoadConfig called %d times in 250ms, want <= 2", got)
	}

	// Case 2: non-claimable debounced watch job in queue must sleep after 1 wake.
	future := now.Add(5 * time.Minute)
	if _, _, err := db.EnqueueRestartJob(store.JobKindWatch, "o/r", 99, "sha99", "", &future); err != nil {
		close(blockJob1)
		cancel()
		<-done
		t.Fatal(err)
	}
	beforeWake := cfgLoads.Load()
	svc.Wake()
	time.Sleep(150 * time.Millisecond)
	if delta := cfgLoads.Load() - beforeWake; delta > 2 {
		close(blockJob1)
		cancel()
		<-done
		t.Fatalf("debounced queue busy-looped after Wake: LoadConfig delta=%d in 150ms, want <= 2", delta)
	}

	// Case 3: PR #1 is running AND another queued job for PR #1 exists (ClaimNextJob
	// enters transaction, sees running != 0, returns !ok, and WorkOnce calls releaseSlot).
	if _, err := db.EnqueueJob(store.JobKindQueued, "o/r", 1, "sha1a", ""); err != nil {
		close(blockJob1)
		cancel()
		<-done
		t.Fatal(err)
	}
	svc.Wake()
	select {
	case <-job1Started:
	case <-time.After(time.Second):
		close(blockJob1)
		cancel()
		<-done
		t.Fatal("timed out waiting for job #1 to start")
	}
	if _, err := db.EnqueueJob(store.JobKindQueued, "o/r", 1, "sha1b", ""); err != nil {
		close(blockJob1)
		cancel()
		<-done
		t.Fatal(err)
	}
	beforeBlockedWake := cfgLoads.Load()
	svc.Wake()
	time.Sleep(150 * time.Millisecond)
	blockedDelta := cfgLoads.Load() - beforeBlockedWake

	close(blockJob1)
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if blockedDelta > 2 {
		t.Fatalf("same-PR blocked queue busy-looped after Wake: LoadConfig delta=%d in 150ms, want <= 2", blockedDelta)
	}
}

func TestPreAcquireFailureStillWakesNextQueuedJob(t *testing.T) {
	restoreCache := store.SetCacheDirForTest(t.TempDir())
	t.Cleanup(restoreCache)
	db, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"login":"me"}`)
	}))
	t.Cleanup(srv.Close)

	if _, err := db.EnqueueJob(store.JobKindQueued, "o/r", 1, "sha1", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := db.EnqueueJob(store.JobKindQueued, "o/r", 2, "sha2", ""); err != nil {
		t.Fatal(err)
	}

	job2Done := make(chan struct{})
	svc := New(Options{
		DB:     db,
		GitHub: &gh.Client{BaseURL: srv.URL, Token: "t", HTTP: srv.Client()},
		LoadConfig: func() (store.Config, error) {
			return store.Config{Model: "m", Concurrency: 1, Watch: store.WatchConfig{Interval: "1h", MaxJobs: 1}}, nil
		},
		Review: func(_ context.Context, _ runner.Deps, req runner.PRRequest) (runner.PRResult, error) {
			if req.Number == 1 {
				// Fail before calling Pool.Acquire so the reservation is returned unconsumed.
				return runner.PRResult{}, errors.New("early prepare error")
			}
			close(job2Done)
			return runner.PRResult{}, nil
		},
		WorkerTick: time.Hour,
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- svc.Run(ctx) }()
	select {
	case <-job2Done:
	case <-time.After(2 * time.Second):
		cancel()
		<-done
		t.Fatal("timed out waiting for job #2 after job #1 failed pre-Acquire")
	}
	cancel()
	<-done
}
