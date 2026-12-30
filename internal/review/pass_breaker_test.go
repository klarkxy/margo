package review

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/llm"
)

func TestPassTrackerStopsSiblingsOnHardEndpointFailure(t *testing.T) {
	restore := SetWorkerRetryDelaysForTest([]time.Duration{time.Millisecond, time.Millisecond, time.Millisecond})
	defer restore()

	for _, tc := range []struct {
		name string
		err  error
	}{
		{"unauthorized", &llm.HTTPError{StatusCode: http.StatusUnauthorized, Body: "invalid key"}},
		{"not_found", &llm.HTTPError{StatusCode: http.StatusNotFound, Body: "model not found"}},
		{"quota", &llm.HTTPError{StatusCode: http.StatusTooManyRequests, Body: "usage_limit_reached"}},
		{"long_retry_after", &llm.HTTPError{StatusCode: http.StatusTooManyRequests, RetryAfter: 5 * time.Minute}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var dirCalls atomic.Int32
			client := &scriptedStreamer{fn: func(_ context.Context, req llm.Request) ([]llm.Event, error) {
				var prompt strings.Builder
				for _, msg := range req.Messages {
					for _, p := range msg.Parts {
						prompt.WriteString(p.Text)
					}
				}
				switch {
				case strings.Contains(prompt.String(), "plan the review"):
					return terminalEvents("", directionsJSON(4)), nil
				case strings.Contains(prompt.String(), "review direction"):
					dirCalls.Add(1)
					return nil, tc.err
				default:
					return terminalEvents("", "survey overview"), nil
				}
			}}

			res, err := Run(t.Context(), Options{
				Input:           surveyTestInput(t),
				Client:          client,
				Model:           "model",
				EndpointModel:   "gateway/model",
				Plan:            "survey",
				Pool:            NewWorkerPool(4),
				WorkerRetries:   DefaultWorkerRetries,
				RetryIncomplete: true,
			})
			if err == nil {
				t.Fatal("expected error when hard endpoint failure tripped pass")
			}
			var httpErr *llm.HTTPError
			if !errors.As(err, &httpErr) {
				t.Fatalf("lost underlying HTTPError: %v", err)
			}
			if got := dirCalls.Load(); got != 1 {
				t.Fatalf("direction LLM calls = %d, want 1 (siblings must short-circuit)", got)
			}
			if len(res.IncompleteDirections) != 4 {
				t.Fatalf("incomplete directions = %v, want all 4", res.IncompleteDirections)
			}
		})
	}
}

func TestPassTrackerHandoffAndTripsAfterTwoDistinctTransientFailures(t *testing.T) {
	// Use a long retry delay so the test also proves d1 aborts its retry sleep
	// immediately when d2 trips the pass endpoint tracker.
	restore := SetWorkerRetryDelaysForTest([]time.Duration{10 * time.Second, 10 * time.Second, 10 * time.Second})
	defer restore()

	var dirCalls atomic.Int32
	client := &scriptedStreamer{fn: func(_ context.Context, req llm.Request) ([]llm.Event, error) {
		var prompt strings.Builder
		for _, msg := range req.Messages {
			for _, p := range msg.Parts {
				prompt.WriteString(p.Text)
			}
		}
		switch {
		case strings.Contains(prompt.String(), "plan the review"):
			return terminalEvents("", directionsJSON(4)), nil
		case strings.Contains(prompt.String(), "review direction"):
			dirCalls.Add(1)
			return nil, &llm.StreamBreakerError{Drops: 3, Cause: &llm.StreamClosedError{Truncated: true}}
		default:
			return terminalEvents("", "survey overview"), nil
		}
	}}

	start := time.Now()
	res, err := Run(t.Context(), Options{
		Input:           surveyTestInput(t),
		Client:          client,
		Model:           "model",
		EndpointModel:   "gateway/model",
		Plan:            "survey",
		Pool:            NewWorkerPool(4),
		WorkerRetries:   DefaultWorkerRetries,
		RetryIncomplete: true,
	})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected error after consecutive endpoint failures")
	}
	var breaker *llm.StreamBreakerError
	if !errors.As(err, &breaker) {
		t.Fatalf("lost StreamBreakerError: %v", err)
	}
	if got := dirCalls.Load(); got != 2 {
		t.Fatalf("direction LLM calls = %d, want 2 (d1 fails -> hands off to d2 -> trips before d3/d4 or retries)", got)
	}
	if elapsed >= 5*time.Second {
		t.Fatalf("Run waited %v; expected d1 retry sleep to abort immediately on trip", elapsed)
	}
	if len(res.IncompleteDirections) != 4 {
		t.Fatalf("incomplete directions = %v, want all 4", res.IncompleteDirections)
	}
}

func TestPassTrackerStopsSiblingsImmediatelyInPoolFailoverMode(t *testing.T) {
	restore := SetWorkerRetryDelaysForTest([]time.Duration{time.Millisecond})
	defer restore()

	var dirCalls atomic.Int32
	client := &scriptedStreamer{fn: func(_ context.Context, req llm.Request) ([]llm.Event, error) {
		var prompt strings.Builder
		for _, msg := range req.Messages {
			for _, p := range msg.Parts {
				prompt.WriteString(p.Text)
			}
		}
		switch {
		case strings.Contains(prompt.String(), "plan the review"):
			return terminalEvents("", directionsJSON(4)), nil
		case strings.Contains(prompt.String(), "review direction"):
			dirCalls.Add(1)
			return nil, &llm.StreamBreakerError{Drops: 3, Cause: &llm.StreamClosedError{Truncated: true}}
		default:
			return terminalEvents("", "survey overview"), nil
		}
	}}

	_, err := Run(t.Context(), Options{
		Input:              surveyTestInput(t),
		Client:             client,
		Model:              "model",
		EndpointModel:      "gateway/model",
		Plan:               "survey",
		Pool:               NewWorkerPool(4),
		FailoverIncomplete: true,
		FailoverAvailable:  func() bool { return true },
		WorkerRetries:      DefaultWorkerRetries,
	})
	if err == nil || !llm.IsFailoverEligibleError(err) {
		t.Fatalf("expected failover-eligible error, got %v", err)
	}
	if got := dirCalls.Load(); got != 1 {
		t.Fatalf("direction LLM calls = %d, want 1 in failover mode", got)
	}
}

func TestPassTrackerPreservesCompletedFindingsWhenOutageStartsMidReview(t *testing.T) {
	restore := SetWorkerRetryDelaysForTest([]time.Duration{time.Millisecond, time.Millisecond, time.Millisecond})
	defer restore()

	var d2Calls, d3Calls, d4Calls atomic.Int32
	client := &scriptedStreamer{fn: func(_ context.Context, req llm.Request) ([]llm.Event, error) {
		var prompt strings.Builder
		for _, msg := range req.Messages {
			for _, p := range msg.Parts {
				prompt.WriteString(p.Text)
			}
		}
		text := prompt.String()
		switch {
		case strings.Contains(text, "plan the review"):
			return terminalEvents("", directionsJSON(4)), nil
		case strings.Contains(text, "review direction 1"):
			return terminalEvents("", `{"findings":[{"kind":"bug","severity":"error","path":"x.go","start_line":1,"end_line":1,"title":"d1 finding","scenario":"real bug","evidence":[]}]}`), nil
		case strings.Contains(text, "review direction 2"):
			d2Calls.Add(1)
			return nil, &llm.StreamBreakerError{Drops: 3, Cause: &llm.StreamClosedError{Truncated: true}}
		case strings.Contains(text, "review direction 3"):
			d3Calls.Add(1)
			return nil, &llm.StreamBreakerError{Drops: 3, Cause: &llm.StreamClosedError{Truncated: true}}
		case strings.Contains(text, "review direction 4"):
			d4Calls.Add(1)
			return nil, &llm.StreamBreakerError{Drops: 3, Cause: &llm.StreamClosedError{Truncated: true}}
		default:
			return terminalEvents("", "survey overview"), nil
		}
	}}

	res, err := Run(t.Context(), Options{
		Input:           surveyTestInput(t),
		Client:          client,
		Model:           "model",
		EndpointModel:   "gateway/model",
		Plan:            "survey",
		Pool:            NewWorkerPool(1),
		WorkerRetries:   DefaultWorkerRetries,
		RetryIncomplete: true,
	})
	if err == nil {
		t.Fatal("expected incomplete error")
	}
	if len(res.Findings) != 1 || res.Findings[0].Title != "d1 finding" {
		t.Fatalf("expected completed d1 finding preserved, got %+v", res.Findings)
	}
	if d2Calls.Load()+d3Calls.Load()+d4Calls.Load() != 2 {
		t.Fatalf("failing direction calls = (%d,%d,%d), want total 2 before pass trips", d2Calls.Load(), d3Calls.Load(), d4Calls.Load())
	}
	if len(res.IncompleteDirections) != 3 {
		t.Fatalf("incomplete directions = %v, want 3", res.IncompleteDirections)
	}
}

func TestPassTrackerDoesNotTripOnRequestSpecific400(t *testing.T) {
	restore := SetWorkerRetryDelaysForTest([]time.Duration{time.Millisecond})
	defer restore()

	var d2Calls atomic.Int32
	client := &scriptedStreamer{fn: func(_ context.Context, req llm.Request) ([]llm.Event, error) {
		var prompt strings.Builder
		for _, msg := range req.Messages {
			for _, p := range msg.Parts {
				prompt.WriteString(p.Text)
			}
		}
		text := prompt.String()
		switch {
		case strings.Contains(text, "plan the review"):
			return terminalEvents("", directionsJSON(2)), nil
		case strings.Contains(text, "review direction 1"):
			return nil, &llm.HTTPError{StatusCode: http.StatusBadRequest, Body: "prompt rejected"}
		case strings.Contains(text, "review direction 2"):
			d2Calls.Add(1)
			return terminalEvents("", `{"findings":[{"kind":"bug","severity":"warning","path":"x.go","start_line":1,"end_line":1,"title":"d2 ok","scenario":"real bug","evidence":[]}]}`), nil
		default:
			return terminalEvents("", "survey overview"), nil
		}
	}}

	res, err := Run(t.Context(), Options{
		Input:           surveyTestInput(t),
		Client:          client,
		Model:           "model",
		EndpointModel:   "gateway/model",
		Plan:            "survey",
		Pool:            NewWorkerPool(2),
		WorkerRetries:   DefaultWorkerRetries,
		RetryIncomplete: true,
	})
	if err == nil {
		t.Fatal("expected error due to d1 400 rejection")
	}
	if d2Calls.Load() != 1 {
		t.Fatalf("d2Calls = %d, want 1 (400 on d1 must not trip endpoint for d2)", d2Calls.Load())
	}
	if len(res.Findings) != 1 || res.Findings[0].Title != "d2 ok" {
		t.Fatalf("expected d2 finding preserved, got %+v", res.Findings)
	}
}

func TestPassTrackerTrippedOverflowLeavesHomeHealthy(t *testing.T) {
	tracker := newPassEndpointTracker("p1/home", func() bool { return false })
	err503 := &llm.HTTPError{StatusCode: http.StatusServiceUnavailable, Body: "overloaded"}
	if !tracker.recordFailure("p2/overflow", "reviewer-d2", err503) {
		t.Fatal("spilled overflow transient failure should trip overflow endpoint immediately")
	}
	if !tracker.isTripped("p2/overflow") {
		t.Fatal("p2/overflow should be tripped")
	}
	if tracker.isTripped("p1/home") {
		t.Fatal("home endpoint must remain unaffected by overflow trip")
	}
}
