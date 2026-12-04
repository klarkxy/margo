package review

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestWorkerPoolSharedMultiJobA2B3Cap5(t *testing.T) {
	pool := NewWorkerPool(5)

	var active atomic.Int32
	var peak atomic.Int32
	var aRunning atomic.Int32
	var bRunning atomic.Int32
	fiveReached := make(chan struct{})
	var fiveOnce sync.Once
	release := make(chan struct{})

	runWorker := func(counter *atomic.Int32, wg *sync.WaitGroup) {
		defer wg.Done()
		if err := pool.Acquire(context.Background()); err != nil {
			t.Errorf("Acquire failed: %v", err)
			return
		}
		defer pool.Release()

		cur := active.Add(1)
		counter.Add(1)
		for {
			prev := peak.Load()
			if cur <= prev || peak.CompareAndSwap(prev, cur) {
				break
			}
		}
		if cur == 5 {
			fiveOnce.Do(func() { close(fiveReached) })
		}
		<-release
		counter.Add(-1)
		active.Add(-1)
	}

	var wg sync.WaitGroup
	// Job A spawns 2 workers; Job B spawns 5 workers; global limit is 5.
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go runWorker(&aRunning, &wg)
	}
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go runWorker(&bRunning, &wg)
	}

	select {
	case <-fiveReached:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for 5 concurrent workers (active=%d)", active.Load())
	}
	// Give any excess goroutines a moment to prove they stay blocked at 5.
	time.Sleep(30 * time.Millisecond)
	if got := peak.Load(); got != 5 {
		t.Fatalf("peak concurrency = %d, want 5", got)
	}
	if aRunning.Load()+bRunning.Load() != 5 {
		t.Fatalf("expected A+B active = 5, got A=%d B=%d", aRunning.Load(), bRunning.Load())
	}

	close(release)
	wg.Wait()

	if pool.InUse() != 0 || pool.Available() != 5 {
		t.Fatalf("after completion InUse=%d Available=%d, want 0/5", pool.InUse(), pool.Available())
	}
}

func TestWorkerPoolCancelWaiterNoLeak(t *testing.T) {
	pool := NewWorkerPool(1)
	if err := pool.Acquire(context.Background()); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- pool.Acquire(ctx)
	}()
	time.Sleep(20 * time.Millisecond)
	cancel()

	if err := <-errCh; err == nil {
		t.Fatal("expected canceled Acquire to return error")
	}
	pool.Release()
	if pool.InUse() != 0 || pool.Available() != 1 {
		t.Fatalf("slot leaked after cancel: InUse=%d Available=%d", pool.InUse(), pool.Available())
	}
}

func TestWorkerPoolResizeAndOnRelease(t *testing.T) {
	pool := NewWorkerPool(2)
	var idleSignals atomic.Int32
	pool.SetOnRelease(func() { idleSignals.Add(1) })

	if err := pool.Acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := pool.Acquire(context.Background()); err != nil {
		t.Fatal(err)
	}

	// Queue a 3rd waiter, then grow limit to 4 -> wakes waiter + signals idle for 4th slot.
	acquired := make(chan struct{})
	go func() {
		if err := pool.Acquire(context.Background()); err == nil {
			close(acquired)
		}
	}()
	time.Sleep(20 * time.Millisecond)
	pool.Resize(4)

	select {
	case <-acquired:
	case <-time.After(time.Second):
		t.Fatal("Resize(4) did not wake queued waiter")
	}
	if pool.InUse() != 3 || pool.Available() != 1 {
		t.Fatalf("after Resize(4): InUse=%d Available=%d, want 3/1", pool.InUse(), pool.Available())
	}
	if idleSignals.Load() == 0 {
		t.Fatal("expected OnRelease to fire when free slot opened after Resize")
	}

	// Shrink limit to 1 while 3 workers are active: Available must be 0.
	pool.Resize(1)
	if pool.Available() != 0 {
		t.Fatalf("Available after Resize(1) with 3 inUse = %d, want 0", pool.Available())
	}
	pool.Release()
	pool.Release()
	pool.Release()
	if pool.InUse() != 0 || pool.Available() != 1 {
		t.Fatalf("final InUse=%d Available=%d, want 0/1", pool.InUse(), pool.Available())
	}
}
