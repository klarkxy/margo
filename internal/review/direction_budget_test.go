package review

import (
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/llm"
)

func TestDirectionBudgetIsIsolatedAndLaterHintsAreDelivered(t *testing.T) {
	c := newPeerWrapUpCoordinator(t.Context(), peerWrapUpConfig{
		Total: 3, DirectionOutputBudget: 64_000, SoftTurnBudget: 40, PollInterval: time.Hour,
	})
	defer c.Close()
	for i := range 3 {
		c.MarkStarted(i)
	}
	// Reasoning can be a subset of output or reported on its own.
	c.recordProgress(0, 5, usageOutputTokens(llm.Usage{Output: 30_000, Reasoning: 25_000}))
	c.recordProgress(0, 0, usageOutputTokens(llm.Usage{Reasoning: 17_999}))
	c.recordProgress(1, 2, 31_000)
	c.recordProgress(2, 3, 41_000)
	for i := range 3 {
		if len(c.Signal(i)) != 0 {
			t.Fatalf("direction %d received an early hint", i)
		}
	}
	c.recordProgress(0, 6, 1)
	if len(c.Signal(0)) != 1 || len(c.Signal(1))+len(c.Signal(2)) != 0 {
		t.Fatal("charged the wrong worker")
	}
	// A full channel cannot consume the next threshold. The next evaluation
	// must retry delivery once the agent has processed its first hint.
	c.RecordTurn(0, 30)
	if got := <-c.Signal(0); got.Cause != "soft_output" {
		t.Fatal(got)
	}
	c.RecordTurn(0, 31)
	select {
	case got := <-c.Signal(0):
		if got.Cause != "soft_turn" {
			t.Fatal(got)
		}
	default:
		t.Fatal("turn reminder lost")
	}
	c.RecordTurn(0, 32)
	if len(c.Signal(0)) != 0 {
		t.Fatal("duplicate turn hint")
	}
	c.MarkFinished(1)
	c.MarkFinished(2)
	c.mu.Lock()
	c.evaluateLocked(time.Now().Add(5 * time.Minute))
	c.mu.Unlock()
	select {
	case got := <-c.Signal(0):
		if got.Cause != "peer_sibling" {
			t.Fatal(got)
		}
	default:
		t.Fatal("peer hint lost after soft budgets")
	}
}

func TestExplicitReviewBudgetDoesNotSuppressTimeAndTurnHints(t *testing.T) {
	output := 1000
	remaining := time.Hour
	c := newPeerWrapUpCoordinator(t.Context(), peerWrapUpConfig{
		Total: 1, SoftOutputTokenBudget: 1000, OutputTokens: func() int { return output }, SoftTurnBudget: 20,
		RemainingTime: func() (time.Duration, time.Duration, bool) { return remaining, time.Hour, true }, PollInterval: time.Hour,
	})
	defer c.Close()
	c.MarkStarted(0)
	want := func(cause string) {
		t.Helper()
		select {
		case got := <-c.Signal(0):
			if got.Cause != cause {
				t.Fatalf("want %s, got %+v", cause, got)
			}
		default:
			t.Fatalf("missing %s", cause)
		}
	}
	want("soft_output")
	remaining = 10 * time.Minute
	c.NotifyBudget()
	want("soft_time")
	c.RecordTurn(0, 15)
	want("soft_turn")
	c.NotifyBudget()
	if len(c.Signal(0)) != 0 {
		t.Fatal("repeated budget warning")
	}
}
