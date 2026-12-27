package review

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestPeerWrapUpNotifiesStragglerOnceAfterMajorityFinish(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	coord := newPeerWrapUpCoordinator(ctx, peerWrapUpConfig{
		Total:        3,
		Ratio:        2.0,
		MinElapsed:   30 * time.Millisecond,
		PollInterval: 10 * time.Millisecond,
	})
	defer coord.Close()

	coord.MarkStarted(0)
	coord.MarkStarted(1)
	coord.MarkStarted(2)

	time.Sleep(15 * time.Millisecond)
	coord.MarkFinished(0)

	// Only 1 of 3 finished (< majority of 2): straggler 2 must NOT be nudged yet.
	select {
	case msg := <-coord.Signal(2):
		t.Fatalf("unexpected early nudge before majority finished: %q", msg)
	case <-time.After(40 * time.Millisecond):
	}

	// Second sibling finishes (2 of 3 >= majority) and straggler 2 is past threshold.
	coord.MarkFinished(1)

	select {
	case msg := <-coord.Signal(2):
		if !strings.Contains(msg.Text, "Sibling reviewers") {
			t.Fatalf("unexpected wrap-up message: %q", msg)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("straggler did not receive wrap-up signal")
	}

	// Must fire at most once.
	select {
	case msg := <-coord.Signal(2):
		t.Fatalf("straggler nudged twice: %q", msg)
	case <-time.After(40 * time.Millisecond):
	}
}

func TestPeerWrapUpNilForSingleWorker(t *testing.T) {
	coord := newPeerWrapUpCoordinator(context.Background(), peerWrapUpConfig{Total: 1})
	if coord != nil {
		coord.Close()
		t.Fatal("expected nil coordinator for single worker")
	}
}

func TestPeerWrapUpRespectsMinElapsedFloor(t *testing.T) {
	coord := newPeerWrapUpCoordinator(context.Background(), peerWrapUpConfig{
		Total:        2,
		Ratio:        2.0,
		MinElapsed:   120 * time.Millisecond,
		PollInterval: 10 * time.Millisecond,
	})
	defer coord.Close()

	coord.MarkStarted(0)
	coord.MarkStarted(1)
	time.Sleep(5 * time.Millisecond)
	coord.MarkFinished(0)

	// Immediately after fast sibling finishes, worker 1 is below MinElapsed floor.
	select {
	case msg := <-coord.Signal(1):
		t.Fatalf("nudged before MinElapsed floor: %q", msg)
	case <-time.After(40 * time.Millisecond):
	}

	// Once worker 1 crosses MinElapsed, it gets nudged.
	select {
	case <-coord.Signal(1):
	case <-time.After(500 * time.Millisecond):
		t.Fatal("expected nudge after crossing MinElapsed floor")
	}
}

func TestSoftOutputBudgetWrapUpNotifiesSingleAndMultipleWorkersOnce(t *testing.T) {
	for _, total := range []int{1, 2} {
		t.Run(strings.Repeat("w", total), func(t *testing.T) {
			var tokens atomic.Int64
			coord := newPeerWrapUpCoordinator(context.Background(), peerWrapUpConfig{
				Total:                 total,
				PollInterval:          10 * time.Millisecond,
				SoftOutputTokenBudget: 1000,
				SoftOutputFraction:    0.75,
				OutputTokens:          func() int { return int(tokens.Load()) },
			})
			if coord == nil {
				t.Fatalf("expected non-nil coordinator for total=%d with soft output budget", total)
			}
			defer coord.Close()
			for i := 0; i < total; i++ {
				coord.MarkStarted(i)
			}

			// Below 75% (749 < 750): must not fire.
			tokens.Store(749)
			coord.NotifyBudget()
			for i := 0; i < total; i++ {
				select {
				case msg := <-coord.Signal(i):
					t.Fatalf("worker %d nudged early at 749/1000: %q", i, msg)
				case <-time.After(30 * time.Millisecond):
				}
			}

			// At 75% (750 >= 750): all active workers get nudged once.
			tokens.Store(750)
			coord.NotifyBudget()
			for i := 0; i < total; i++ {
				select {
				case msg := <-coord.Signal(i):
					if !strings.Contains(msg.Text, "output-token budget") {
						t.Fatalf("worker %d unexpected message: %q", i, msg)
					}
				case <-time.After(500 * time.Millisecond):
					t.Fatalf("worker %d did not receive soft output budget wrap-up", i)
				}
			}

			// Must fire at most once per worker.
			tokens.Store(950)
			coord.NotifyBudget()
			for i := 0; i < total; i++ {
				select {
				case msg := <-coord.Signal(i):
					t.Fatalf("worker %d nudged twice: %q", i, msg)
				case <-time.After(30 * time.Millisecond):
				}
			}
		})
	}
}

func TestSoftTimeBudgetWrapUpNotifiesAt75PercentElapsed(t *testing.T) {
	var remMs atomic.Int64
	remMs.Store(400) // 60% elapsed of 1000ms -> below 75% threshold
	coord := newPeerWrapUpCoordinator(context.Background(), peerWrapUpConfig{
		Total:            1,
		PollInterval:     10 * time.Millisecond,
		SoftTimeFraction: 0.75,
		RemainingTime: func() (time.Duration, time.Duration, bool) {
			return time.Duration(remMs.Load()) * time.Millisecond, time.Second, true
		},
	})
	if coord == nil {
		t.Fatal("expected non-nil coordinator with time budget")
	}
	defer coord.Close()
	coord.MarkStarted(0)

	select {
	case msg := <-coord.Signal(0):
		t.Fatalf("nudged too early at 60%% elapsed: %q", msg)
	case <-time.After(40 * time.Millisecond):
	}

	remMs.Store(200) // 80% elapsed (>= 75% threshold)
	coord.NotifyBudget()
	select {
	case msg := <-coord.Signal(0):
		if !strings.Contains(msg.Text, "time budget") {
			t.Fatalf("unexpected time wrap-up message: %q", msg)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("worker did not receive soft time wrap-up signal")
	}
}

func TestSoftTurnBudgetWrapUpFiresPerWorkerBeforeHardLimit(t *testing.T) {
	coord := newPeerWrapUpCoordinator(context.Background(), peerWrapUpConfig{
		Total:          2,
		PollInterval:   10 * time.Millisecond,
		SoftTurnBudget: 16, // 75% = 12, strictly before hard turnsLeft<=2 at turn 14
	})
	if coord == nil {
		t.Fatal("expected non-nil coordinator with soft turn budget")
	}
	defer coord.Close()
	coord.MarkStarted(0)
	coord.MarkStarted(1)

	coord.RecordTurn(0, 11)
	coord.RecordTurn(1, 5)
	select {
	case msg := <-coord.Signal(0):
		t.Fatalf("worker 0 nudged early at turn 11/16: %q", msg)
	case <-time.After(30 * time.Millisecond):
	}

	coord.RecordTurn(0, 12)
	select {
	case msg := <-coord.Signal(0):
		if !strings.Contains(msg.Text, "turn budget") {
			t.Fatalf("unexpected turn wrap-up message: %q", msg)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("worker 0 did not receive soft turn wrap-up at turn 12/16")
	}

	// Worker 1 at turn 5 must remain un-nudged.
	select {
	case msg := <-coord.Signal(1):
		t.Fatalf("worker 1 nudged at turn 5/16: %q", msg)
	case <-time.After(30 * time.Millisecond):
	}
}
