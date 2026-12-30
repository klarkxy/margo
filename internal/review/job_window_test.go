package review

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/llm"
)

func TestServiceReviewWindowWithBusyPool(t *testing.T) {
	for _, tc := range []struct {
		name                                  string
		releaseAfter, wantElapsed, wantActive time.Duration
	}{
		{"slot becomes free", 50 * time.Second, 90 * time.Second, 40 * time.Second},
		{"no worker available", 0, 80 * time.Second, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				job, cancel := context.WithTimeout(t.Context(), 100*time.Second)
				defer cancel()
				deadline, _ := job.Deadline()
				pool := NewWorkerPool(1)
				release := pool.TryAcquire("other")
				defer release()
				if tc.releaseAfter > 0 {
					time.AfterFunc(tc.releaseAfter, release)
				}
				res, err := Run(job, Options{
					Input: testInput(), Model: "fake", Client: &blockDirectionStreamer{}, Pool: pool,
					Artifacts: &Artifacts{Dir: dir}, Timeout: 80 * time.Second,
					JobWindow: func() time.Duration { return time.Until(deadline) * 4 / 5 },
				})
				if got := time.Since(start); got != tc.wantElapsed || res.ActiveTime != tc.wantActive || job.Err() != nil {
					t.Fatalf("elapsed=%v active=%v job=%v err=%v", got, res.ActiveTime, job.Err(), err)
				}
				if tc.releaseAfter == 0 {
					if !errors.Is(err, ErrReviewTimeout) || errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "before a worker became available") {
						t.Fatalf("slot wait error: %v", err)
					}
					return
				}
				if err != nil || !res.TimedOut || len(res.IncompleteDirections) != 1 {
					t.Fatalf("completed work lost after queueing: timeout=%v incomplete=%v err=%v", res.TimedOut, res.IncompleteDirections, err)
				}
				assertTimeoutFailure(t, "blocked reviewer", failureByAgent(t, res, "reviewer-d2").Error, tc.wantActive)
			})
		})
	}
}

func TestServicePreparesOnlyLocalIncompleteDirections(t *testing.T) {
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		job, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		opts := Options{AttemptID: "service", Input: testInput(), Model: "m", Client: &blockDirectionStreamer{}, RetryIncomplete: true, Timeout: 8 * time.Second, Artifacts: &Artifacts{Dir: dir}}
		res, err := Run(job, opts)
		if err != nil || !res.TimedOut || res.EvidenceCheck == nil || res.Coverage.ReviewedDirections() != 1 || len(res.IncompleteDirections) != 1 || res.RetryIfTime == nil || !errors.Is(res.RetryIfTime, ErrReviewTimeout) {
			t.Fatalf("fallback not ready: timeout=%v incomplete=%v retry=%v err=%v", res.TimedOut, res.IncompleteDirections, res.RetryIfTime, err)
		}
	})
	for _, err := range []error{&llm.HTTPError{StatusCode: 401}, &llm.StreamIdleError{Idle: time.Minute}, &llm.StreamBreakerError{}, context.Canceled} {
		if canKeepCompletedDirections([]reviewerOutcome{{}, {err: err}, {err: ErrReviewTimeout}}) {
			t.Errorf("nonlocal error became a draft: %T", err)
		}
	}
	if canKeepCompletedDirections([]reviewerOutcome{{err: ErrReviewTimeout}}) {
		t.Fatal("allowed an empty draft")
	}
}

func TestServiceWindowReturnsReducedRemainderOnFailure(t *testing.T) {
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		job, cancel := context.WithTimeout(t.Context(), 100*time.Second)
		defer cancel()
		deadline, _ := job.Deadline()
		pool := NewWorkerPool(1)
		release := pool.TryAcquire("other")
		defer release()
		time.AfterFunc(50*time.Second, release)
		failure := errors.New("model failed")
		res, err := Run(job, Options{
			Input: testInput(), Model: "fake", Client: &staticErrStreamer{err: failure}, Pool: pool,
			Artifacts: &Artifacts{Dir: dir}, Timeout: 80 * time.Second,
			JobWindow: func() time.Duration { return time.Until(deadline) * 4 / 5 },
		})
		if !errors.Is(err, failure) || res.ActiveTime != 0 || res.ActiveTimeRemaining != 40*time.Second {
			t.Fatalf("wrong remainder after queue wait: used=%v left=%v err=%v", res.ActiveTime, res.ActiveTimeRemaining, err)
		}
	})
}

func TestServiceWindowCannotRearmAfterDeadline(t *testing.T) {
	for _, phase := range []string{"waiting", "active"} {
		t.Run(phase, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancelCause(t.Context())
				defer cancel(nil)
				b := newTimeBudget(t.Context(), 80*time.Second, cancel)
				defer b.close()
				b.reserveJobTime(func() time.Duration { return 80 * time.Second })
				if phase == "active" {
					b.start()
				}
				// Simulate a due callback that has not yet acquired the budget lock.
				b.timer.Stop()
				time.Sleep(80 * time.Second)
				if phase == "waiting" {
					pool := NewWorkerPool(1)
					wait := context.WithValue(ctx, budgetKey{}, b)
					_, release, err := acquireWorkerSlot(wait, pool, slotRequest{home: "model"})
					if !errors.Is(err, ErrReviewTimeout) || release != nil || pool.InUse() != 0 {
						t.Fatalf("expired grant retained a slot: busy=%d err=%v", pool.InUse(), err)
					}
				} else {
					b.stop()
				}
				if !b.fired() || !errors.Is(context.Cause(ctx), ErrReviewTimeout) {
					t.Fatal("expired timer replaced at slot boundary")
				}
				left, total, _ := b.remaining()
				if left != 0 || (phase == "waiting" && total != 0) || (phase == "active" && total != 80*time.Second) {
					t.Fatalf("incorrect active time: left=%v total=%v", left, total)
				}
			})
		})
	}
}

func TestServiceWindowDoesNotRestoreActiveTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		job, cancelJob := context.WithTimeout(t.Context(), 100*time.Second)
		defer cancelJob()
		deadline, _ := job.Deadline()
		ctx, cancel := context.WithCancelCause(job)
		defer cancel(nil)
		// A prior pass left only 30 seconds of active time.
		b := newTimeBudget(job, 30*time.Second, cancel)
		defer b.close()
		b.reserveJobTime(func() time.Duration { return time.Until(deadline) * 4 / 5 })
		b.start()
		time.Sleep(5 * time.Second)
		b.start()
		time.Sleep(5 * time.Second)
		b.stop()
		b.stop()
		time.Sleep(10 * time.Second)
		b.start()
		if left, total, ok := b.remaining(); !ok || left != 20*time.Second || total != 30*time.Second {
			t.Fatalf("prior pass or overlapping workers miscounted: left=%v total=%v", left, total)
		}
		time.Sleep(20 * time.Second)
		synctest.Wait()
		if !errors.Is(context.Cause(ctx), ErrReviewTimeout) || job.Err() != nil {
			t.Fatalf("cause=%v job=%v", context.Cause(ctx), job.Err())
		}
		b.stop()
	})
}

func TestActiveBudgetExhaustedMapsToReviewTimeout(t *testing.T) {
	parent, cancelParent := context.WithCancel(t.Context())
	defer cancelParent()
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	b := newTimeBudget(parent, 30*time.Second, cancel)
	defer b.close()
	budgetCtx := context.WithValue(ctx, budgetKey{}, b)

	// Even before the budget timer's cancellation callback runs, an active
	// budget exhaustion from silent retry backoff must map to ErrReviewTimeout
	// so completed directions can be kept as a fallback draft.
	mapped := timeoutError(budgetCtx, agent.ErrActiveBudgetExhausted, 30*time.Second)
	if !errors.Is(mapped, ErrReviewTimeout) || errors.Is(mapped, context.DeadlineExceeded) {
		t.Fatalf("mapped = %v, want ErrReviewTimeout", mapped)
	}
	if !canKeepCompletedDirections([]reviewerOutcome{{}, {err: mapped}}) {
		t.Fatalf("expected mapped error %v to allow keeping completed directions", mapped)
	}

	// If the caller's parent context was canceled, preserve the original error.
	cancelParent()
	preserved := timeoutError(budgetCtx, agent.ErrActiveBudgetExhausted, 30*time.Second)
	if !errors.Is(preserved, agent.ErrActiveBudgetExhausted) || errors.Is(preserved, ErrReviewTimeout) {
		t.Fatalf("preserved = %v, want original ErrActiveBudgetExhausted", preserved)
	}
}
