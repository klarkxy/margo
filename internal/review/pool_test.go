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
		_, release, ok := pool.Admit(context.Background())
		if !ok {
			t.Fatal("expected Admit to succeed")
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
	_, releaseHeld, ok := pool.Admit(context.Background())
	if !ok {
		t.Fatal("expected Admit to succeed")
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

func waitForWaiters(t *testing.T, pool *WorkerPool, n int) {
	t.Helper()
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

func TestWorkerPoolLaneFairnessPrefersLeastBusyLane(t *testing.T) {
	pool := NewWorkerPool(2)

	// Lane A holds both slots.
	ctxA, closeA, ok := pool.Admit(context.Background())
	if !ok {
		t.Fatal("lane A admission failed")
	}
	defer closeA()
	if err := pool.Acquire(ctxA); err != nil {
		t.Fatal(err)
	}
	if err := pool.Acquire(ctxA); err != nil {
		t.Fatal(err)
	}

	// Lane A queues 10 waiters; lane B queues one waiter afterwards.
	releaseA := make(chan error, 10)
	for i := 0; i < 10; i++ {
		go func() {
			releaseA <- pool.Acquire(ctxA)
		}()
	}
	waitForWaiters(t, pool, 10)

	ctxB, closeB, ok := pool.Admit(context.Background())
	if !ok {
		t.Fatal("lane B admission failed")
	}
	defer closeB()
	acquiredB := make(chan error, 1)
	go func() {
		acquiredB <- pool.Acquire(ctxB)
	}()
	waitForWaiters(t, pool, 11)

	// The next released slot must go to lane B despite arriving last.
	pool.Release()
	select {
	case err := <-acquiredB:
		if err != nil {
			t.Fatalf("lane B acquire: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("lane B waiter did not get the next released slot")
	}

	// Drain: release everything and let lane A waiters consume the rest.
	pool.Release()
	for i := 0; i < 10; i++ {
		if err := <-releaseA; err != nil {
			t.Fatalf("lane A waiter: %v", err)
		}
		pool.Release()
	}
	pool.Release()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if pool.InUse() == 0 {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("slot leak: InUse=%d", pool.InUse())
}

func TestWorkerPoolAdmitLanesBeyondWaiters(t *testing.T) {
	pool := NewWorkerPool(2)

	// Saturate the pool and queue a waiter so plain slot admission is blocked.
	if err := pool.Acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := pool.Acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	go func() { _ = pool.Acquire(context.Background()) }()
	waitForWaiters(t, pool, 1)

	// Up to limit lanes are admitted even while waiters exist.
	var closers []func()
	for i := 0; i < 2; i++ {
		_, closer, ok := pool.Admit(context.Background())
		if !ok {
			t.Fatalf("admission %d refused while open lanes below limit", i)
		}
		closers = append(closers, closer)
	}
	// The next admission exceeds the open-lane limit and must be refused.
	if _, _, ok := pool.Admit(context.Background()); ok {
		t.Fatal("admission beyond the open-lane limit unexpectedly succeeded")
	}

	// Closing one lane reopens admission.
	closers[0]()
	_, closer, ok := pool.Admit(context.Background())
	if !ok {
		t.Fatal("admission after lane close failed")
	}
	closer()
	closers[1]()

	// Idempotent closer: double close must not corrupt counts.
	closers[0]()
	if got := pool.OpenLanes(); got != 0 {
		t.Fatalf("OpenLanes = %d, want 0", got)
	}
}

func TestWorkerPoolAdmitCloserReturnsUnconsumedReservation(t *testing.T) {
	pool := NewWorkerPool(1)
	_, closer, ok := pool.Admit(context.Background())
	if !ok {
		t.Fatal("admission failed")
	}
	if pool.InUse() != 1 {
		t.Fatalf("InUse = %d, want 1 (reservation)", pool.InUse())
	}
	closer()
	if pool.InUse() != 0 {
		t.Fatalf("InUse = %d after close, want 0", pool.InUse())
	}
	closer()
	if pool.InUse() != 0 || pool.OpenLanes() != 0 {
		t.Fatalf("double close corrupted state: InUse=%d OpenLanes=%d", pool.InUse(), pool.OpenLanes())
	}
}

func TestWorkerPoolAdmitRefusedWakeOnLaneClose(t *testing.T) {
	pool := NewWorkerPool(1)
	signal := make(chan struct{}, 4)
	pool.SetOnRelease(func() {
		select {
		case signal <- struct{}{}:
		default:
		}
	})

	// Block slots so lane A admits without a reservation.
	if err := pool.Acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	go func() { _ = pool.Acquire(context.Background()) }()
	waitForWaiters(t, pool, 1)

	_, closeA, ok := pool.Admit(context.Background())
	if !ok {
		t.Fatal("lane A admission failed")
	}
	// Second lane admission is refused at the open-lane limit.
	if _, _, ok := pool.Admit(context.Background()); ok {
		t.Fatal("second admission unexpectedly succeeded")
	}
	// Closing lane A must wake the scheduler exactly because admission was refused.
	closeA()
	select {
	case <-signal:
	case <-time.After(time.Second):
		t.Fatal("lane close after refused admission did not fire onRelease")
	}
}

func TestWorkerPoolEnsureLaneNoopWhenPresent(t *testing.T) {
	pool := NewWorkerPool(2)
	ctx, closer, ok := pool.Admit(context.Background())
	if !ok {
		t.Fatal("admission failed")
	}
	ctx2, noop := pool.EnsureLane(ctx)
	if ctx2 != ctx {
		t.Fatal("EnsureLane replaced an existing lane context")
	}
	noop()
	if pool.OpenLanes() != 1 {
		t.Fatalf("OpenLanes = %d, want 1 (noop closer)", pool.OpenLanes())
	}
	closer()
	if pool.OpenLanes() != 0 {
		t.Fatalf("OpenLanes = %d after close, want 0", pool.OpenLanes())
	}

	ctx3, close3 := pool.EnsureLane(context.Background())
	if ctx3 == context.Background() {
		t.Fatal("EnsureLane did not bind a lane")
	}
	if pool.OpenLanes() != 1 {
		t.Fatalf("OpenLanes = %d, want 1", pool.OpenLanes())
	}
	close3()
	if pool.OpenLanes() != 0 {
		t.Fatalf("OpenLanes = %d after close, want 0", pool.OpenLanes())
	}
}

func TestWorkerPoolNoSlotLeakUnderCancelWithLanes(t *testing.T) {
	pool := NewWorkerPool(1)
	for i := 0; i < 100; i++ {
		ctxA, closeA, ok := pool.Admit(context.Background())
		if !ok {
			t.Fatal("admission failed")
		}
		if err := pool.Acquire(ctxA); err != nil {
			t.Fatal(err)
		}
		ctxB, cancelB := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- pool.Acquire(ctxB) }()
		waitForWaiters(t, pool, 1)
		go cancelB()
		pool.Release()
		if err := <-done; err == nil {
			pool.Release()
		}
		closeA()
		if pool.InUse() != 0 {
			t.Fatalf("iter %d: slot leak InUse=%d", i, pool.InUse())
		}
	}
}
