package review

import (
	"context"
	"errors"
	"iter"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/store"
)

type streamDropRouteStreamer struct {
	handler func(req llm.Request) ([]llm.Event, error)
}

func (s *streamDropRouteStreamer) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	events, err := s.handler(req)
	return func(yield func(llm.Event, error) bool) {
		for _, ev := range events {
			if !yield(ev, nil) {
				return
			}
		}
		if err != nil {
			yield(llm.Event{}, err)
		}
	}
}

func TestReviewPreservesCompletedFindingsWhenDirectionTripsStreamBreaker(t *testing.T) {
	input := testInput()
	input.RepoDir = t.TempDir()
	input.MainDir = input.RepoDir
	if err := os.WriteFile(filepath.Join(input.RepoDir, "x.go"), []byte("fmt.Println(1)\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	plannerJSON := `{
		"assessment": {"verdict": "changes-requested", "summary": "issues", "direction": ""},
		"directions": [
			{"name": "healthy-dir", "focus": "check x.go", "questions": ["any bug?"]},
			{"name": "flaky-dir", "focus": "deep check x.go", "questions": ["deep bug?"]}
		]
	}`
	healthyFindings := `{
		"findings": [
			{"kind": "bug", "severity": "warning", "path": "x.go", "start_line": 1, "end_line": 1, "title": "Real bug in healthy direction", "scenario": "verified defect", "evidence": [{"path": "x.go", "start_line": 1, "end_line": 1, "note": "line 1"}]}
		]
	}`

	var flakyCalls atomic.Int32
	stream := &streamDropRouteStreamer{handler: func(req llm.Request) ([]llm.Event, error) {
		last := req.Messages[len(req.Messages)-1]
		task := last.Parts[len(last.Parts)-1].Text
		switch {
		case strings.Contains(task, "# Your task: survey the change"):
			return terminalEvents("", "1. Purpose\nPrint.\n2. Facts\nx.go prints 1.\n3. Open questions\nNone."), nil
		case strings.Contains(task, "# Next task: plan the review"):
			return terminalEvents("", plannerJSON), nil
		case strings.Contains(task, "direction 2 of 2"):
			flakyCalls.Add(1)
			return []llm.Event{{Kind: llm.EventReasoningDelta, Text: "truncated", Reasoning: &llm.ReasoningBlock{Protocol: llm.ProtocolOpenAIChat, TextDelta: "truncated"}}},
				&llm.StreamClosedError{Truncated: true, Reason: "stream ended mid-reasoning without finish_reason or usage"}
		case strings.Contains(task, "direction 1 of 2"):
			return terminalEvents("", healthyFindings), nil
		default:
			return terminalEvents("", `{"findings":[]}`), nil
		}
	}}

	t.Run("single endpoint with RetryIncomplete preserves completed direction findings without retrying broken stream", func(t *testing.T) {
		flakyCalls.Store(0)
		res, err := Run(t.Context(), Options{
			Input:           input,
			Plan:            "survey",
			Client:          stream,
			Model:           "fake",
			RetryIncomplete: true,
		})
		var inc *IncompleteRetryableError
		var breaker *llm.StreamBreakerError
		if !errors.As(err, &inc) || !errors.As(err, &breaker) {
			t.Fatalf("single endpoint must report its stream breaker alongside completed findings, got err=%v", err)
		}
		if flakyCalls.Load() != 3 {
			t.Fatalf("expected broken direction to trip breaker after exactly 3 drops, got %d calls", flakyCalls.Load())
		}
		if len(res.Findings) != 1 || res.Findings[0].Title != "Real bug in healthy direction" {
			t.Fatalf("expected healthy direction finding preserved, got %+v", res.Findings)
		}
		if len(res.IncompleteDirections) != 1 || !strings.Contains(res.IncompleteDirections[0], "flaky-dir") {
			t.Fatalf("expected flaky-dir in IncompleteDirections, got %+v", res.IncompleteDirections)
		}
		var sawWarning bool
		for _, w := range res.Warnings {
			if strings.Contains(w, "empty/truncated model stream drops") && strings.Contains(w, "preserved findings from 1 completed direction") {
				sawWarning = true
			}
		}
		if !sawWarning {
			t.Fatalf("expected partial-preservation stream-drop warning, got %+v", res.Warnings)
		}
	})

	t.Run("pool mode with FailoverIncomplete returns IncompleteRetryableError wrapping StreamBreakerError", func(t *testing.T) {
		flakyCalls.Store(0)
		res, err := Run(t.Context(), Options{
			Input:              input,
			Plan:               "survey",
			Client:             stream,
			Model:              "fake",
			FailoverIncomplete: true,
		})
		var incErr *IncompleteRetryableError
		if !errors.As(err, &incErr) {
			t.Fatalf("err = %v, want *IncompleteRetryableError for pool failover", err)
		}
		var breakerErr *llm.StreamBreakerError
		if !errors.As(err, &breakerErr) {
			t.Fatalf("err = %v, want wrapped *llm.StreamBreakerError", err)
		}
		if !llm.IsFailoverEligibleError(err) {
			t.Fatalf("expected IncompleteRetryableError wrapping StreamBreakerError to be failover-eligible")
		}
		if len(res.Findings) != 1 {
			t.Fatalf("expected partial findings preserved alongside failover error, got %d", len(res.Findings))
		}
	})
}

func TestClassifyFailureStreamBreakerIsProviderNotTimeout(t *testing.T) {
	idleBreaker := &llm.StreamBreakerError{Drops: 3, Cause: &llm.StreamIdleError{Idle: 2 * time.Minute}}
	if got := classifyFailure(idleBreaker); got != store.FailureProvider {
		t.Fatalf("classifyFailure(idle-caused StreamBreakerError) = %q, want %q", got, store.FailureProvider)
	}
	closedBreaker := &llm.StreamBreakerError{Drops: 3, Cause: &llm.StreamClosedError{Truncated: true}}
	if got := classifyFailure(closedBreaker); got != store.FailureProvider {
		t.Fatalf("classifyFailure(closed-caused StreamBreakerError) = %q, want %q", got, store.FailureProvider)
	}
	canceledBreaker := &llm.StreamBreakerError{Drops: 3, Cause: context.Canceled}
	if got := classifyFailure(canceledBreaker); got != store.FailureCancelled {
		t.Fatalf("classifyFailure(canceled) = %q, want %q", got, store.FailureCancelled)
	}
	deadlineBreaker := &llm.StreamBreakerError{Drops: 3, Cause: context.DeadlineExceeded}
	if got := classifyFailure(deadlineBreaker); got != store.FailureTimeout {
		t.Fatalf("classifyFailure(deadline) = %q, want %q", got, store.FailureTimeout)
	}
}
