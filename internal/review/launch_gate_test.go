package review

import (
	"context"
	"sync"
	"testing"
	"time"
)

func TestLaunchGateSerializesUntilReleaseAndIsIdempotent(t *testing.T) {
	gate := newLaunchGate()
	rel1, err := gate.Acquire(context.Background())
	if err != nil {
		t.Fatalf("first Acquire failed: %v", err)
	}

	acquired2 := make(chan func(), 1)
	go func() {
		rel, err := gate.Acquire(context.Background())
		if err == nil {
			acquired2 <- rel
		}
	}()

	select {
	case <-acquired2:
		t.Fatal("second worker acquired launchGate before first released")
	case <-time.After(30 * time.Millisecond):
	}

	// Double release must be safe (sync.Once) and wake the second waiter once.
	rel1()
	rel1()

	select {
	case rel2 := <-acquired2:
		rel2()
		rel2()
	case <-time.After(time.Second):
		t.Fatal("second worker did not wake after first released")
	}
}

func TestLaunchGateRespectsContextCancellation(t *testing.T) {
	gate := newLaunchGate()
	rel, err := gate.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer rel()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if _, err := gate.Acquire(ctx); err == nil {
		t.Fatal("expected canceled Acquire to fail")
	}
}

func TestLaunchGateReleasesOnPanicViaDefer(t *testing.T) {
	gate := newLaunchGate()
	func() {
		defer func() { _ = recover() }()
		rel, err := gate.Acquire(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer rel()
		panic("simulated worker panic")
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	rel, err := gate.Acquire(ctx)
	if err != nil {
		t.Fatalf("gate stayed stuck after panic: %v", err)
	}
	rel()
}

func TestLaunchGateAcquiredBeforePoolSlotDoesNotHogPool(t *testing.T) {
	gate := newLaunchGate()
	pool := NewWorkerPool(1)

	// Worker 1 holds the gate (e.g. warming home endpoint) and a pool slot.
	relGate1, err := gate.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	_, relPool1, err := acquireWorkerSlot(context.Background(), pool, slotRequest{home: "home"})
	if err != nil {
		t.Fatal(err)
	}

	// Worker 2 waits on gate BEFORE acquiring a pool slot.
	worker2Done := make(chan struct{})
	go func() {
		defer close(worker2Done)
		relGate2, err := gate.Acquire(context.Background())
		if err != nil {
			return
		}
		defer relGate2()
		_, relPool2, err := acquireWorkerSlot(context.Background(), pool, slotRequest{home: "home"})
		if err != nil {
			return
		}
		defer relPool2()
	}()

	time.Sleep(25 * time.Millisecond)
	// Worker 1 releases pool slot while still holding gate: pool must be free (0 in use).
	relPool1()
	if got := pool.InUse(); got != 0 {
		t.Fatalf("pool.InUse() = %d while worker 2 waits on launchGate, want 0", got)
	}

	// Independent non-gated caller can acquire the free pool slot immediately.
	_, relIndependent, err := acquireWorkerSlot(context.Background(), pool, slotRequest{home: "other"})
	if err != nil {
		t.Fatalf("independent worker blocked by gated waiter: %v", err)
	}
	relIndependent()

	// Release gate so worker 2 completes cleanly.
	relGate1()
	select {
	case <-worker2Done:
	case <-time.After(time.Second):
		t.Fatal("worker 2 did not finish")
	}
}

func TestLaunchGateConcurrentContention(t *testing.T) {
	gate := newLaunchGate()
	var wg sync.WaitGroup
	var mu sync.Mutex
	inGate := 0
	maxInGate := 0
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rel, err := gate.Acquire(context.Background())
			if err != nil {
				t.Errorf("Acquire: %v", err)
				return
			}
			defer rel()
			mu.Lock()
			inGate++
			if inGate > maxInGate {
				maxInGate = inGate
			}
			mu.Unlock()
			time.Sleep(time.Millisecond)
			mu.Lock()
			inGate--
			mu.Unlock()
		}()
	}
	wg.Wait()
	if maxInGate != 1 {
		t.Fatalf("max concurrent holders inside launchGate = %d, want 1", maxInGate)
	}
}
