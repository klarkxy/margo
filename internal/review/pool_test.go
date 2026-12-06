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

func TestWorkerPoolFIFOOrderAndMiddleCancel(t *testing.T) {
	pool := NewWorkerPool(1)
	if err := pool.Acquire(context.Background()); err != nil {
		t.Fatal(err)
	}

	order := make(chan int, 3)
	ctx2, cancel2 := context.WithCancel(context.Background())
	err2Ch := make(chan error, 1)

	waiterQueued := func(n int) {
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			pool.mu.Lock()
			got := len(pool.waiters)
			pool.mu.Unlock()
			if got == n {
				return
			}
			time.Sleep(time.Millisecond)
		}
		t.Fatalf("timed out waiting for %d queued waiters", n)
	}

	go func() {
		if err := pool.Acquire(context.Background()); err == nil {
			order <- 1
			pool.Release()
		}
	}()
	waiterQueued(1)

	go func() {
		err2Ch <- pool.Acquire(ctx2)
	}()
	waiterQueued(2)

	go func() {
		if err := pool.Acquire(context.Background()); err == nil {
			order <- 3
			pool.Release()
		}
	}()
	waiterQueued(3)

	cancel2()
	if err := <-err2Ch; err == nil {
		t.Fatal("expected middle waiter to fail with context.Canceled")
	}

	pool.Release()
	first := <-order
	second := <-order
	if first != 1 || second != 3 {
		t.Fatalf("FIFO order = [%d, %d], want [1, 3]", first, second)
	}
	if pool.InUse() != 0 || pool.Available() != 1 {
		t.Fatalf("final InUse=%d Available=%d, want 0/1", pool.InUse(), pool.Available())
	}
}

func TestWorkerPoolCanceledGrantHandoffRace(t *testing.T) {
	pool := NewWorkerPool(1)
	for i := 0; i < 200; i++ {
		if err := pool.Acquire(context.Background()); err != nil {
			t.Fatal(err)
		}
		ctxB, cancelB := context.WithCancel(context.Background())
		bDone := make(chan error, 1)
		cDone := make(chan error, 1)

		go func() { bDone <- pool.Acquire(ctxB) }()
		for {
			pool.mu.Lock()
			n := len(pool.waiters)
			pool.mu.Unlock()
			if n >= 1 {
				break
			}
			time.Sleep(time.Microsecond)
		}
		go func() { cDone <- pool.Acquire(context.Background()) }()
		for {
			pool.mu.Lock()
			n := len(pool.waiters)
			pool.mu.Unlock()
			if n >= 2 {
				break
			}
			time.Sleep(time.Microsecond)
		}

		go cancelB()
		pool.Release()

		if errB := <-bDone; errB == nil {
			pool.Release()
		}
		select {
		case errC := <-cDone:
			if errC != nil {
				t.Fatalf("iter %d: C Acquire failed: %v", i, errC)
			}
			pool.Release()
		case <-time.After(time.Second):
			t.Fatalf("iter %d: C deadlocked (InUse=%d)", i, pool.InUse())
		}
		if pool.InUse() != 0 {
			t.Fatalf("iter %d: slot leak InUse=%d", i, pool.InUse())
		}
	}
}

func TestWorkerPoolResizeClampAndOnReleaseBehavior(t *testing.T) {
	pool := NewWorkerPool(0)
	if pool.Limit() != 1 {
		t.Fatalf("NewWorkerPool(0).Limit() = %d, want 1", pool.Limit())
	}
	pool.Resize(0)
	if pool.Limit() != 1 {
		t.Fatalf("Resize(0).Limit() = %d, want 1", pool.Limit())
	}

	signalCh := make(chan struct{}, 10)
	var signalCount atomic.Int32
	pool.SetOnRelease(func() {
		signalCount.Add(1)
		select {
		case signalCh <- struct{}{}:
		default:
		}
	})

	// Extra Release at inUse == 0 must not underflow or fire onRelease.
	pool.Release()
	time.Sleep(20 * time.Millisecond)
	if pool.InUse() != 0 || signalCount.Load() != 0 {
		t.Fatalf("underflow Release: InUse=%d signals=%d", pool.InUse(), signalCount.Load())
	}

	// Grow to 2 -> fires onRelease because new idle slot opened.
	pool.Resize(2)
	select {
	case <-signalCh:
	case <-time.After(time.Second):
		t.Fatal("expected onRelease on Resize growth")
	}

	// Same-size Resize must NOT fire onRelease.
	before := signalCount.Load()
	pool.Resize(2)
	time.Sleep(20 * time.Millisecond)
	if signalCount.Load() != before {
		t.Fatalf("no-op Resize fired onRelease (%d -> %d)", before, signalCount.Load())
	}

	if err := pool.Acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := pool.Acquire(context.Background()); err != nil {
		t.Fatal(err)
	}

	// Queue 3rd waiter, grow to 4 -> wakes 3rd waiter and opens 4th idle slot.
	acquired := make(chan struct{})
	go func() {
		if err := pool.Acquire(context.Background()); err == nil {
			close(acquired)
		}
	}()
	for {
		pool.mu.Lock()
		n := len(pool.waiters)
		pool.mu.Unlock()
		if n == 1 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	pool.Resize(4)
	select {
	case <-acquired:
	case <-time.After(time.Second):
		t.Fatal("Resize(4) did not wake queued waiter")
	}
	select {
	case <-signalCh:
	case <-time.After(time.Second):
		t.Fatal("expected onRelease after Resize(4) opened idle slot")
	}

	// Shrink to 1 while 3 workers are active: no spurious onRelease.
	before = signalCount.Load()
	pool.Resize(1)
	if pool.Available() != 0 {
		t.Fatalf("Available after shrink = %d, want 0", pool.Available())
	}
	// First two releases still leave inUse >= limit (2, then 1): no onRelease.
	pool.Release()
	pool.Release()
	time.Sleep(20 * time.Millisecond)
	if signalCount.Load() != before {
		t.Fatalf("shrink/over-limit releases fired onRelease (%d -> %d)", before, signalCount.Load())
	}
	// Final release drops inUse to 0 (< limit 1): fires onRelease.
	pool.Release()
	select {
	case <-signalCh:
	case <-time.After(time.Second):
		t.Fatal("expected onRelease once inUse dropped below shrunk limit")
	}
}

func TestWorkerPoolOnReleaseReentrantNoStackOverflow(t *testing.T) {
	pool := NewWorkerPool(5)
	done := make(chan struct{})
	var calls atomic.Int32
	pool.SetOnRelease(func() {
		n := calls.Add(1)
		// Re-entrant same-size Resize and extra Release must not recurse or hang.
		pool.Resize(pool.Limit())
		pool.Release()
		if n == 1 {
			close(done)
		}
	})

	if err := pool.Acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	pool.Release()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("re-entrant onRelease did not complete")
	}
	time.Sleep(20 * time.Millisecond)
	if got := calls.Load(); got != 1 {
		t.Fatalf("expected 1 onRelease call, got %d", got)
	}
}

func TestWorkerPoolUnconsumedReservationDoesNotFireOnRelease(t *testing.T) {
	pool := NewWorkerPool(1)
	var releases atomic.Int32
	pool.SetOnRelease(func() {
		releases.Add(1)
	})

	for range 50 {
		_, release, ok := pool.TryReserve(context.Background())
		if !ok {
			t.Fatal("expected TryReserve to succeed")
		}
		if pool.InUse() != 1 {
			t.Fatalf("InUse = %d, want 1", pool.InUse())
		}
		release()
		// Double-calling release must be a safe no-op.
		release()
		if pool.InUse() != 0 {
			t.Fatalf("InUse = %d, want 0", pool.InUse())
		}
	}
	time.Sleep(25 * time.Millisecond)
	if got := releases.Load(); got != 0 {
		t.Fatalf("unconsumed reservations fired onRelease %d times, want 0", got)
	}

	// Verify FIFO waiter arriving while reservation is held still wakes when reservation is canceled.
	_, releaseHeld, ok := pool.TryReserve(context.Background())
	if !ok {
		t.Fatal("expected TryReserve to succeed")
	}
	waiterDone := make(chan error, 1)
	go func() {
		waiterDone <- pool.Acquire(context.Background())
	}()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		pool.mu.Lock()
		n := len(pool.waiters)
		pool.mu.Unlock()
		if n == 1 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	releaseHeld()
	select {
	case err := <-waiterDone:
		if err != nil {
			t.Fatalf("waiter Acquire failed: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("waiter did not wake when unconsumed reservation was returned")
	}
	if got := releases.Load(); got != 0 {
		t.Fatalf("expected 0 onRelease before real worker Release, got %d", got)
	}
	pool.Release()
	deadline = time.Now().Add(time.Second)
	for time.Now().Before(deadline) && releases.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	if got := releases.Load(); got != 1 {
		t.Fatalf("expected 1 onRelease after real worker Release, got %d", got)
	}
}
