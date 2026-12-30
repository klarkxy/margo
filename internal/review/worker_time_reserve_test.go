package review

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/source"
)

func TestWorkerTimeSlowBreakerStopsWithoutNewTurns(t *testing.T) {
	for _, stage := range []string{"reviewer", "recheck"} {
		t.Run(stage, func(t *testing.T) {
			input, dir := testInput(), t.TempDir()
			target := stage == "recheck"
			if target {
				input.Prior = []source.PriorFinding{{Finding: findingForTest("f1")}}
			}
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				pool := NewWorkerPool(1)
				var calls, drops int
				client := &scriptedStreamer{fn: func(_ context.Context, req llm.Request) ([]llm.Event, error) {
					calls++
					if !target {
						switch calls {
						case 1:
							return terminalEvents("", "Survey facts."), nil
						case 2:
							return terminalEvents("", directionsJSON(1)), nil
						}
					}
					drops++
					time.Sleep(req.IdleTimeout)
					return nil, &llm.StreamIdleError{Idle: req.IdleTimeout}
				}}
				res, err := Run(t.Context(), Options{
					Input: input, Model: "fake", Client: client, Pool: pool, TargetOnly: target,
					Artifacts: &Artifacts{Dir: dir}, WorkerRetries: DefaultWorkerRetries,
					Timeout: 24 * time.Minute, RetryIncomplete: true,
				})
				var breaker *llm.StreamBreakerError
				if !errors.As(err, &breaker) || breaker.Drops != 2 || res.TimedOut || len(res.Failures) != 1 ||
					len(res.Rechecks) != 0 || !target && (len(res.IncompleteDirections) != 1 || res.Coverage.ReviewedDirections() != 0) {
					t.Fatalf("lost breaker or credited incomplete work: err=%v failures=%v coverage=%+v", err, res.Failures, res.Coverage)
				}
				if breaker.FailedTime != 4*time.Minute {
					t.Fatalf("failed requests took %v, want two idle windows without backoff", breaker.FailedTime)
				}
				elapsed := time.Since(start)
				t.Logf("streams=%d elapsed=%v active=%v", drops, elapsed, res.ActiveTime)
				if drops != 2 || elapsed < 4*time.Minute || elapsed >= 4*time.Minute+3*time.Second ||
					res.ActiveTime != elapsed || res.ActiveTimeRemaining != 24*time.Minute-elapsed || pool.InUse() != 0 {
					t.Fatalf("stalled worker restarted or mischarged: streams=%d elapsed=%v active=%v left=%v", drops, elapsed, res.ActiveTime, res.ActiveTimeRemaining)
				}
			})
		})
	}
}

func TestWorkerTimeFastDropsExcludeBackoff(t *testing.T) {
	for _, stage := range []string{"reviewer", "recheck"} {
		t.Run(stage, func(t *testing.T) {
			input, dir := testInput(), t.TempDir()
			target := stage == "recheck"
			answer := `{"findings":[]}`
			if target {
				input.Prior = []source.PriorFinding{{Finding: findingForTest("f1")}}
				answer = `{"rechecks":[{"id":"f1","status":"open","note":"still present"}]}`
			}
			synctest.Test(t, func(t *testing.T) {
				var calls, attempts int
				client := &scriptedStreamer{fn: func(_ context.Context, _ llm.Request) ([]llm.Event, error) {
					calls++
					if !target {
						switch calls {
						case 1:
							return terminalEvents("", "Survey facts."), nil
						case 2:
							return terminalEvents("", directionsJSON(1)), nil
						}
					}
					attempts++
					switch attempts {
					case 1:
						time.Sleep(50 * time.Second)
						return nil, &llm.HTTPError{StatusCode: 503, RetryAfter: time.Minute}
					case 2, 3, 4:
						return nil, &llm.StreamClosedError{Truncated: true}
					}
					return terminalEvents("", answer), nil
				}}
				res, err := Run(t.Context(), Options{
					Input: input, Model: "fake", Client: client, TargetOnly: target,
					Artifacts: &Artifacts{Dir: dir}, WorkerRetries: 1, RetryIncomplete: true,
					IdleTimeout: 2 * time.Minute, Timeout: 24 * time.Minute,
				})
				// Backoff counts against the budget, but only 50s went into requests.
				if err != nil || attempts != 5 || res.ActiveTime < 122*time.Second || len(res.Failures) != 0 ||
					len(res.IncompleteDirections) != 0 || !target && res.Coverage.ReviewedDirections() != 1 ||
					target && (len(res.Rechecks) != 1 || res.Rechecks[0].ExecutionFailed) {
					t.Fatalf("attempts=%d active=%v coverage=%+v rechecks=%v err=%v", attempts, res.ActiveTime, res.Coverage, res.Rechecks, err)
				}
			})
		})
	}
}

func TestWorkerTimeRetryLeavesRoomAfterBackoff(t *testing.T) {
	defer SetWorkerRetryDelaysForTest([]time.Duration{15 * time.Second})()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancelCause(t.Context())
		defer cancel(nil)
		b := newTimeBudget(ctx, 10*time.Minute, cancel)
		defer b.close()
		ctx = context.WithValue(ctx, budgetKey{}, b)
		retry := func() bool {
			_, ok := shouldRetryWorkerInPass(ctx, Options{WorkerRetries: 1}, agentSlot{}, errIncompleteRecheck, agent.Stats{}, 1)
			return ok
		}
		b.start()
		time.Sleep(460 * time.Second)
		if !retry() {
			t.Fatal("short recovery fits before reserve")
		}
		time.Sleep(5 * time.Second)
		if retry() {
			t.Error("backoff would consume the final two-minute reserve")
		}
		b.stop()
		b.reserveJobTime(func() time.Duration { return 10 * time.Second })
		if retry() {
			t.Error("service deadline expires during backoff")
		}
		if left, total, _ := b.remaining(); left != 135*time.Second || total != 10*time.Minute {
			t.Fatalf("retry admission changed accounting: left=%v total=%v", left, total)
		}
	})
}

// Each simulated tool turn takes a tenth of the total budget. At 60%,
// there is room for one last check and an answer before the hard reminder.
// A fixed 75% hint would lose to that reminder at the next tool boundary.
func TestWorkerTimeHintBeforeHardLimit(t *testing.T) {
	for _, stage := range []string{"reviewer", "recheck"} {
		t.Run(stage, func(t *testing.T) {
			input, dir := testInput(), t.TempDir()
			target := stage == "recheck"
			hint, answer := defaultSoftTimeWrapUpMessage, `{"findings":[]}`
			if target {
				input.Prior = []source.PriorFinding{{Finding: findingForTest("f1")}}
				hint, answer = recheckTimeMessage, `{"rechecks":[{"id":"f1","status":"open","note":"still present"}]}`
			}
			synctest.Test(t, func(t *testing.T) {
				var calls, turns int
				var hints []int
				client := &scriptedStreamer{fn: func(_ context.Context, req llm.Request) ([]llm.Event, error) {
					calls++
					if !target {
						switch calls {
						case 1:
							return terminalEvents("", "Survey facts."), nil
						case 2:
							return terminalEvents("", directionsJSON(1)), nil
						}
					}
					turns++
					hints = append(hints, hintCount(req, hint))
					time.Sleep(time.Minute)
					if turns < 8 {
						return wrapUpRead(fmt.Sprint(turns), llm.Usage{Output: 10}), nil
					}
					return terminalEvents("", answer), nil
				}}
				res, err := Run(t.Context(), Options{
					Input: input, Model: "fake", Client: client, TargetOnly: target,
					Artifacts: &Artifacts{Dir: dir}, Timeout: 10 * time.Minute,
				})
				if err != nil || !slices.Equal(hints, []int{0, 0, 0, 0, 0, 0, 1, 1}) || res.TimedOut || len(res.Failures) != 0 ||
					len(res.IncompleteDirections) != 0 || res.ActiveTimeRemaining != 2*time.Minute ||
					target && (len(res.Rechecks) != 1 || res.Rechecks[0].ExecutionFailed) || !target && res.Coverage.ReviewedDirections() != 1 {
					t.Fatalf("hint or completion lost: hints=%v left=%v incomplete=%v rechecks=%v err=%v", hints, res.ActiveTimeRemaining, res.IncompleteDirections, res.Rechecks, err)
				}
			})
		})
	}
}

func TestWorkerTimeResumedTurnDoesNotMaskStall(t *testing.T) {
	input, dir, checkpoints := testInput(), t.TempDir(), NewCheckpointStore(t.TempDir())
	synctest.Test(t, func(t *testing.T) {
		var calls, resumed int
		client := &scriptedStreamer{fn: func(_ context.Context, req llm.Request) ([]llm.Event, error) {
			calls++
			switch calls {
			case 1:
				return terminalEvents("", "Survey facts."), nil
			case 2:
				return terminalEvents("", directionsJSON(1)), nil
			case 3:
				return wrapUpRead("read", llm.Usage{Output: 10}), nil
			}
			for _, msg := range req.Messages {
				for _, part := range msg.Parts {
					if part.Kind == llm.PartToolResult {
						resumed++
					}
				}
			}
			time.Sleep(req.IdleTimeout)
			return nil, &llm.StreamIdleError{Idle: req.IdleTimeout}
		}}
		res, err := Run(t.Context(), Options{
			Input: input, Client: client, Model: "fake", Checkpoints: checkpoints, RetryIncomplete: true,
			Artifacts: &Artifacts{Dir: dir}, WorkerRetries: DefaultWorkerRetries, Timeout: 24 * time.Minute,
		})
		var breaker *llm.StreamBreakerError
		if !errors.As(err, &breaker) || calls != 7 || resumed != 4 || res.UsageByAgent["reviewer-d1"].Output != 10 || len(res.IncompleteDirections) != 1 {
			t.Fatalf("expected one recovery after progress, then stop: calls=%d with read=%d usage=%+v err=%v", calls, resumed, res.UsageByAgent, err)
		}
	})
}

// Let another job take the released slot during backoff. The service
// window shrinks while this review's active clock is stopped.
func TestWorkerTimeRechecksBudgetAfterQueue(t *testing.T) {
	input, dir := testInput(), t.TempDir()
	input.Prior = []source.PriorFinding{{Finding: findingForTest("f1")}}
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 750*time.Second)
		defer cancel()
		deadline, _ := ctx.Deadline()
		pool := NewWorkerPool(1)
		calls := 0
		original := &llm.StreamProtocolError{Err: errors.New("invalid frame")}
		client := &scriptedStreamer{fn: func(_ context.Context, _ llm.Request) ([]llm.Event, error) {
			calls++
			if calls > 1 {
				return terminalEvents("", `{"rechecks":[{"id":"f1","status":"open","note":"still present"}]}`), nil
			}
			time.Sleep(440 * time.Second)
			time.AfterFunc(time.Second, func() {
				release := pool.TryAcquire("other")
				if release == nil {
					t.Error("slot still busy during backoff")
					return
				}
				time.AfterFunc(179*time.Second, release)
			})
			return nil, original
		}}
		res, err := Run(ctx, Options{
			Input: input, Model: "fake", Client: client, TargetOnly: true, Pool: pool,
			Artifacts: &Artifacts{Dir: dir}, WorkerRetries: 1, IdleTimeout: 10 * time.Minute,
			Timeout: 10 * time.Minute, JobWindow: func() time.Duration { return time.Until(deadline) * 4 / 5 },
		})
		if !errors.Is(err, original) || calls != 1 || pool.InUse() != 0 || len(res.Rechecks) != 0 ||
			res.ActiveTime != 440*time.Second || res.ActiveTimeRemaining != 104*time.Second {
			t.Fatalf("queue wait changed failure or budget: calls=%d active=%v left=%v err=%v", calls, res.ActiveTime, res.ActiveTimeRemaining, err)
		}
	})
}
