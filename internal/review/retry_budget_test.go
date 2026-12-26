package review

import (
	"context"
	"iter"
	"testing"
	"testing/synctest"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/llm"
)

func TestDirectionMetricsUseBilledRetryUsage(t *testing.T) {
	metrics := NewMetricsCollector(RunMetricsInit{Mode: "survey"})
	obs := metrics.AgentObserver(AgentMeta{Name: "reviewer-d1", Kind: "reviewer", DirectionID: "d:1"})
	obs.OnTurn(agent.TurnEvent{Turn: 1, Usage: llm.Usage{Output: 13}})
	metrics.RecordDirectionStats("d:1", 1, 0, llm.Usage{Output: 30})
	got := metrics.Finalize(0).Directions
	if len(got) != 1 || got[0].Usage.Output != 30 || got[0].Turns != 1 {
		t.Fatalf("direction total: %+v", got)
	}
}

func TestFailedStreamOutputIsBudgetedOnce(t *testing.T) {
	for _, tc := range []struct {
		name     string
		failures int
	}{{"recovered", 1}, {"exhausted", 4}} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tracker := newSoftBudgetTracker()
				live := NewLiveTracker()
				w := live.StartWorker("run", "o/r#1", "survey", "survey", "", "p/m")
				w.SlotAcquired("p/m", false)
				calls, completed := 0, 0
				bad := llm.Usage{UncachedInput: 2600, Output: 17}
				good := llm.Usage{CacheRead: 30, UncachedInput: 20, Output: 13}
				stream := progressStreamFunc(func(ctx context.Context, r llm.Request) iter.Seq2[llm.Event, error] {
					if got := tracker.OutputTokens(); got != calls*bad.Output {
						t.Errorf("before attempt %d: budget has %d", calls+1, got)
					}
					calls++
					return func(yield func(llm.Event, error) bool) {
						if calls <= tc.failures {
							if !yield(llm.Event{Kind: llm.EventUsage, Usage: &bad}, nil) {
								return
							}
							yield(llm.Event{}, &llm.StreamClosedError{})
							return
						}
						if !yield(llm.Event{Kind: llm.EventUsage, Usage: &good}, nil) {
							return
						}
						if !yield(llm.Event{Kind: llm.EventTextDelta, Text: "done"}, nil) {
							return
						}
						yield(llm.Event{Kind: llm.EventDone, StopReason: "stop"}, nil)
					}
				})
				onEvent := wrapLiveEventWithBudget(func(ev agent.LiveEvent) {
					if ev.Kind == agent.LiveEventTurnDone {
						completed++
						if ev.Usage == nil || *ev.Usage != good {
							t.Errorf("turn usage includes failed inputs: %+v", ev.Usage)
						}
					}
					w.OnAgentEvent(ev)
				}, tracker)
				res, err := agent.Run(t.Context(), stream, agent.RunConfig{Model: "m", MaxTurns: 2, OnLiveEvent: onEvent}, []llm.Part{{Kind: llm.PartText, Text: "go"}})
				success := tc.failures < 4
				var want llm.Usage
				for range tc.failures {
					want.Add(bad)
				}
				if success {
					want.Add(good)
				}
				if (err == nil) != success || completed != calls-tc.failures || res.Usage != want || tracker.OutputTokens() != want.Output {
					t.Errorf("success=%v completed=%d total=%+v budget=%d want=%+v err=%v", success, completed, res.Usage, tracker.OutputTokens(), want, err)
				}
				if got := live.Snapshot()[0].Usage; got == nil || *got != want {
					t.Errorf("live usage=%+v want=%+v", got, want)
				}
			})
		})
	}
}
