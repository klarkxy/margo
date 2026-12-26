package review

import (
	"context"
	"iter"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/source"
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

func TestLaunchGateBroadcastsAllWaitersOnRelease(t *testing.T) {
	gate := newLaunchGateWithTimeout(time.Minute)
	leaderRel, err := gate.Acquire(context.Background())
	if err != nil {
		t.Fatalf("leader Acquire failed: %v", err)
	}

	const siblings = 8
	var started sync.WaitGroup
	var inParallel atomic.Int32
	allInside := make(chan struct{})
	proceed := make(chan struct{})
	var wg sync.WaitGroup
	started.Add(siblings)
	for i := 0; i < siblings; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			started.Done()
			rel, err := gate.Acquire(context.Background())
			if err != nil {
				t.Errorf("sibling Acquire: %v", err)
				return
			}
			defer rel()
			if inParallel.Add(1) == siblings {
				close(allInside)
			}
			// Hold before calling rel() so a serial 1-slot semaphore would deadlock here.
			<-proceed
		}()
	}
	started.Wait()
	time.Sleep(20 * time.Millisecond)
	if got := inParallel.Load(); got != 0 {
		t.Fatalf("%d siblings woke before leader released barrier", got)
	}

	leaderRel()
	select {
	case <-allInside:
	case <-time.After(time.Second):
		close(proceed)
		t.Fatalf("only %d/%d siblings entered concurrently after leader release", inParallel.Load(), siblings)
	}
	close(proceed)
	wg.Wait()
}

func TestLaunchGateHoldTimeoutAutoOpensStalledLeader(t *testing.T) {
	gate := newLaunchGateWithTimeout(25 * time.Millisecond)
	leaderRel, err := gate.Acquire(context.Background())
	if err != nil {
		t.Fatalf("leader Acquire failed: %v", err)
	}
	defer leaderRel()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	rel, err := gate.Acquire(ctx)
	if err != nil {
		t.Fatalf("sibling stayed blocked past holdTimeout: %v", err)
	}
	rel()
}

type plannerNoEarlyRecheckStreamer struct {
	plannerDone  atomic.Bool
	recheckEarly atomic.Bool
	recheckRan   atomic.Bool
}

func (s *plannerNoEarlyRecheckStreamer) Stream(_ context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	last := req.Messages[len(req.Messages)-1]
	text := ""
	for _, p := range last.Parts {
		text += p.Text
	}
	return func(yield func(llm.Event, error) bool) {
		switch {
		case strings.Contains(text, "plan the review"):
			// Emit first event, then sleep briefly before finishing planner.
			// Recheck must NOT start while planner is still streaming.
			if !yield(llm.Event{Kind: llm.EventTextDelta, Text: `{"directions":[`}, nil) {
				return
			}
			time.Sleep(40 * time.Millisecond)
			s.plannerDone.Store(true)
			if !yield(llm.Event{Kind: llm.EventTextDelta, Text: `{"name":"d1","focus":"f","questions":["q"]}]}`}, nil) {
				return
			}
			yield(llm.Event{Kind: llm.EventDone, StopReason: "stop"}, nil)
		case strings.Contains(text, "rechecker"):
			s.recheckRan.Store(true)
			if !s.plannerDone.Load() {
				s.recheckEarly.Store(true)
			}
			for _, ev := range terminalEvents("", `{"rechecks":[{"id":"f1","status":"resolved","note":"fixed"}]}`) {
				if !yield(ev, nil) {
					return
				}
			}
		case strings.Contains(text, "review direction"):
			for _, ev := range terminalEvents("", `{"findings":[]}`) {
				if !yield(ev, nil) {
					return
				}
			}
		default:
			for _, ev := range terminalEvents("", "survey summary") {
				if !yield(ev, nil) {
					return
				}
			}
		}
	}
}

func TestRecheckDoesNotStartDuringPlannerFirstResponse(t *testing.T) {
	input := surveyTestInput(t)
	input.Prior = []source.PriorFinding{{Finding: findingForTest("f1")}}
	st := &plannerNoEarlyRecheckStreamer{}
	res, err := Run(context.Background(), Options{Input: input, Client: st, Model: "fake", Plan: "survey", Concurrency: 4})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if !st.recheckRan.Load() {
		t.Fatal("expected recheck to run")
	}
	if st.recheckEarly.Load() {
		t.Fatal("recheck started before planner completed")
	}
	if len(res.Rechecks) != 1 || res.Rechecks[0].Status != "resolved" {
		t.Fatalf("unexpected rechecks: %+v", res.Rechecks)
	}
}

type warmPlannerStreamer struct {
	started chan struct{}
	release chan struct{}
}

func (s *warmPlannerStreamer) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	return func(yield func(llm.Event, error) bool) {
		task := req.Messages[len(req.Messages)-1].Parts
		text := task[len(task)-1].Text
		answer := "survey summary"
		switch {
		case strings.Contains(text, "plan the review"):
			answer = `{"directions":[{"name":"a","focus":"a","questions":["a?"]},{"name":"b","focus":"b","questions":["b?"]}]}`
		case strings.Contains(text, "review direction"):
			s.started <- struct{}{}
			select {
			case <-s.release:
			case <-ctx.Done():
				yield(llm.Event{}, ctx.Err())
				return
			}
			answer = `{"findings":[]}`
		}
		events := terminalEvents("", answer)
		events[1].Usage.CacheRead = 1000
		for _, ev := range events {
			if !yield(ev, nil) {
				return
			}
		}
	}
}

func TestWarmPlannerDoesNotSerializeVerbatimReviewers(t *testing.T) {
	st := &warmPlannerStreamer{started: make(chan struct{}, 2), release: make(chan struct{})}
	input := surveyTestInput(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := Run(ctx, Options{Input: input, Client: st, Model: "fake", Plan: "survey", Concurrency: 2})
		done <- err
	}()
	for range 2 {
		select {
		case <-st.started:
		case err := <-done:
			t.Fatalf("review finished before both workers started: %v", err)
		case <-ctx.Done():
			close(st.release)
			<-done
			t.Fatal("reviewers waited for a redundant warmup")
		}
	}
	close(st.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
