package review

import (
	"context"
	"errors"
	"iter"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/store"
)

type customPassStreamer struct {
	fallback func(context.Context, llm.Request) ([]llm.Event, error)
	custom   func(context.Context, llm.Request, func(llm.Event, error) bool) bool
}

func funcStreamer(
	fallback func(context.Context, llm.Request) ([]llm.Event, error),
	custom func(context.Context, llm.Request, func(llm.Event, error) bool) bool,
) *customPassStreamer {
	return &customPassStreamer{fallback: fallback, custom: custom}
}

func (s *customPassStreamer) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	return func(yield func(llm.Event, error) bool) {
		if s.custom != nil && s.custom(ctx, req, yield) {
			return
		}
		events, err := s.fallback(ctx, req)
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
		{"quota_403_balance", &llm.HTTPError{StatusCode: http.StatusForbidden, Body: `{"error":{"type":"permission_error","code":"billing_error","message":"Insufficient user balance"}}`}},
		{"long_retry_after", &llm.HTTPError{StatusCode: http.StatusTooManyRequests, RetryAfter: 5 * time.Minute}},
		{"stream_not_found", &llm.StreamError{Type: "not_found_error", Summary: "model missing"}},
		{"stream_auth", &llm.StreamError{Code: "authentication_error", Summary: "invalid key"}},
		{"stream_quota", &llm.StreamError{Code: "insufficient_quota", Summary: "quota exceeded"}},
		{"stream_credits_exhausted", &llm.StreamError{Code: "credits_exhausted", Summary: "no credits"}},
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
			var streamErr *llm.StreamError
			if !errors.As(err, &httpErr) && !errors.As(err, &streamErr) {
				t.Fatalf("lost underlying provider error: %v", err)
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

func TestPassTrackerQueuedWorkerOnTrippedOverflowDoesNotBlameHome(t *testing.T) {
	restore := SetWorkerRetryDelaysForTest([]time.Duration{time.Millisecond})
	defer restore()

	// Global limit 2 with per-model limit 1 on home and 1 on overflow forces
	// d2 to spill to overflow while d1 holds home, and d3 to queue with
	// overflow eligible. When d2 gets HTTP 401 on overflow, d3 must not
	// attribute overflow's 401 to home (and recovers on home once d1 finishes).
	pool := NewWorkerPool(2)
	pool.SetPolicy(2, func(ep string) string { return ep }, func(string) int { return 1 })

	overflowFailed := make(chan struct{})
	var overflowCalls atomic.Int32

	homeClient := &streamDropRouteStreamer{handler: func(req llm.Request) ([]llm.Event, error) {
		var prompt strings.Builder
		for _, msg := range req.Messages {
			for _, p := range msg.Parts {
				prompt.WriteString(p.Text)
			}
		}
		text := prompt.String()
		switch {
		case strings.Contains(text, "plan the review"):
			return terminalEvents("", directionsJSON(3)), nil
		case strings.Contains(text, "review direction"):
			return terminalEvents("", `{"findings":[]}`), nil
		default:
			return terminalEvents("", "survey overview"), nil
		}
	}}
	// Wrap homeClient so direction 1 yields a first chunk (opening launchGate)
	// and then waits for overflow to fail before completing on home.
	homeStream := funcStreamer(func(ctx context.Context, req llm.Request) ([]llm.Event, error) {
		return homeClient.handler(req)
	}, func(ctx context.Context, req llm.Request, yield func(llm.Event, error) bool) bool {
		if !strings.Contains(lastText(req), "review direction 1") {
			return false
		}
		// Empty deltas are keepalives and cannot open the launch gate.
		if !yield(llm.Event{Kind: llm.EventTextDelta, Text: "{"}, nil) {
			return true
		}
		select {
		case <-overflowFailed:
		case <-ctx.Done():
			yield(llm.Event{}, ctx.Err())
			return true
		}
		for _, ev := range terminalEvents("", `"findings":[]}`) {
			if !yield(ev, nil) {
				return true
			}
		}
		return true
	})
	overflowClient := &scriptedStreamer{fn: func(_ context.Context, _ llm.Request) ([]llm.Event, error) {
		if overflowCalls.Add(1) == 1 {
			defer close(overflowFailed)
		}
		return nil, &llm.HTTPError{StatusCode: http.StatusUnauthorized, Body: "bad overflow key"}
	}}

	res, err := Run(t.Context(), Options{
		Input:           surveyTestInput(t),
		Client:          homeStream,
		Model:           "home-model",
		EndpointModel:   "p1/home",
		Plan:            "survey",
		Pool:            pool,
		WorkerRetries:   DefaultWorkerRetries,
		RetryIncomplete: true,
		Overflow: []Endpoint{{
			Name:   "p2/overflow",
			Client: overflowClient,
			Model:  "overflow-model",
		}},
	})
	if err == nil {
		t.Fatal("expected error due to failed overflow direction")
	}
	res.Model = "p1/home"
	limits := res.EndpointLimits()
	if limits["p1/home"] != nil {
		t.Fatalf("home endpoint wrongly blamed for overflow 401: limits=%v", limits)
	}
	if limits["p2/overflow"] == nil {
		t.Fatalf("expected p2/overflow to record 401 limit, got limits=%v", limits)
	}
	if overflowCalls.Load() != 1 {
		t.Fatalf("overflowCalls = %d, want 1", overflowCalls.Load())
	}
}

func TestPassTrackerTerminal400DoesNotSerializeSiblings(t *testing.T) {
	restore := SetWorkerRetryDelaysForTest([]time.Duration{time.Millisecond})
	defer restore()

	// When d1 fails terminally with a non-tripping HTTP 400, launchGate must
	// open so d2 and d3 run concurrently rather than one at a time.
	d2Entered := make(chan struct{})
	d3Entered := make(chan struct{})
	client := &scriptedStreamer{fn: func(ctx context.Context, req llm.Request) ([]llm.Event, error) {
		var prompt strings.Builder
		for _, msg := range req.Messages {
			for _, p := range msg.Parts {
				prompt.WriteString(p.Text)
			}
		}
		text := prompt.String()
		switch {
		case strings.Contains(text, "plan the review"):
			return terminalEvents("", directionsJSON(3)), nil
		case strings.Contains(text, "review direction 1"):
			return nil, &llm.HTTPError{StatusCode: http.StatusBadRequest, Body: "bad prompt"}
		case strings.Contains(text, "review direction 2"):
			close(d2Entered)
			select {
			case <-d3Entered:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return terminalEvents("", `{"findings":[]}`), nil
		case strings.Contains(text, "review direction 3"):
			close(d3Entered)
			select {
			case <-d2Entered:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return terminalEvents("", `{"findings":[]}`), nil
		default:
			return terminalEvents("", "survey overview"), nil
		}
	}}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err := Run(ctx, Options{
		Input:           surveyTestInput(t),
		Client:          client,
		Model:           "model",
		EndpointModel:   "gateway/model",
		Plan:            "survey",
		Pool:            NewWorkerPool(3),
		WorkerRetries:   DefaultWorkerRetries,
		RetryIncomplete: true,
	})
	if err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected clean 400 failure with concurrent d2/d3, got %v", err)
	}
}

func TestPassTrackerDoesNotTripOnNonExhaustion403(t *testing.T) {
	restore := SetWorkerRetryDelaysForTest([]time.Duration{time.Millisecond})
	defer restore()

	for _, tc := range []struct {
		name string
		err  error
	}{
		{"bare_403", &llm.HTTPError{StatusCode: http.StatusForbidden, Body: "Forbidden"}},
		{"bare_billing_error", &llm.HTTPError{StatusCode: http.StatusForbidden, Body: `{"error":{"type":"billing_error","code":"billing_error","message":"Verify payment method"}}`}},
		{"bare_permission_stream", &llm.StreamError{Type: "permission_error", Summary: "Access denied"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if isHardEndpointFailure(tc.err) {
				t.Fatalf("non-exhaustion %s must not be hard endpoint failure", tc.name)
			}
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
					return nil, tc.err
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
				t.Fatal("expected error from d1")
			}
			if d2Calls.Load() != 1 || len(res.Findings) != 1 {
				t.Fatalf("d2Calls=%d findings=%d; non-exhaustion 403 must not trip healthy sibling", d2Calls.Load(), len(res.Findings))
			}
		})
	}
}

func TestTargetOnlyRecheckUsesPassTracker(t *testing.T) {
	restore := SetWorkerRetryDelaysForTest([]time.Duration{time.Millisecond, time.Millisecond, time.Millisecond})
	defer restore()

	t.Run("hard failure and failover mode stop target-only recheck immediately", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			err      error
			failover bool
		}{
			{"hard_401", &llm.HTTPError{StatusCode: http.StatusUnauthorized, Body: "bad key"}, false},
			{"long_retry_after", &llm.HTTPError{StatusCode: http.StatusTooManyRequests, RetryAfter: 5 * time.Minute}, false},
			{"failover_turn_timeout", &llm.TurnTimeoutError{Timeout: 10 * time.Minute}, true},
			{"failover_stream_breaker", &llm.StreamBreakerError{Drops: 3, Cause: &llm.StreamClosedError{Truncated: true}}, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				input := testInput()
				input.Prior = []source.PriorFinding{{Finding: findingForTest("f1")}}
				var calls atomic.Int32
				client := &scriptedStreamer{fn: func(_ context.Context, _ llm.Request) ([]llm.Event, error) {
					calls.Add(1)
					return nil, tc.err
				}}
				_, err := Run(t.Context(), Options{
					Input:              input,
					Client:             client,
					Model:              "model",
					EndpointModel:      "gateway/model",
					TargetOnly:         true,
					WorkerRetries:      DefaultWorkerRetries,
					FailoverIncomplete: tc.failover,
					FailoverAvailable:  func() bool { return tc.failover },
				})
				if err == nil {
					t.Fatal("expected target-only recheck failure")
				}
				if got := calls.Load(); got != 1 {
					t.Fatalf("target-only recheck calls = %d, want 1", got)
				}
			})
		}
	})

	t.Run("replaying same turn without checkpoint does not reset no-progress streak", func(t *testing.T) {
		input := testInput()
		input.Prior = []source.PriorFinding{{Finding: findingForTest("f1")}}
		var turn1Calls, turn2Fails atomic.Int32
		client := &scriptedStreamer{fn: func(_ context.Context, req llm.Request) ([]llm.Event, error) {
			hasToolResult := false
			for _, msg := range req.Messages {
				for _, p := range msg.Parts {
					if p.Kind == llm.PartToolResult {
						hasToolResult = true
					}
				}
			}
			if !hasToolResult {
				turn1Calls.Add(1)
				return toolCallEvents("call-1", "list_dir", `{"path":"."}`), nil
			}
			turn2Fails.Add(1)
			return nil, &llm.StreamBreakerError{Drops: 3, Cause: &llm.StreamClosedError{Truncated: true}}
		}}
		_, err := Run(t.Context(), Options{
			Input:         input,
			Client:        client,
			Model:         "model",
			EndpointModel: "gateway/model",
			TargetOnly:    true,
			WorkerRetries: DefaultWorkerRetries,
		})
		var breaker *llm.StreamBreakerError
		if !errors.As(err, &breaker) {
			t.Fatalf("err = %v, want StreamBreakerError", err)
		}
		// Attempt 0 completes turn 1 (advanced -> streak=0), fails turn 2.
		// Attempt 1 replays turn 1 (not new progress), fails turn 2 (streak=1).
		// Attempt 2 replays turn 1 (not new progress), fails turn 2 (streak=2 -> stop).
		if turn1Calls.Load() != 3 || turn2Fails.Load() != 3 {
			t.Fatalf("turn1Calls=%d turn2Fails=%d, want 3/3 (not 4/4)", turn1Calls.Load(), turn2Fails.Load())
		}
	})
}

func TestPerWorkerNoProgressStreakIsolation(t *testing.T) {
	restore := SetWorkerRetryDelaysForTest([]time.Duration{time.Millisecond, time.Millisecond, time.Millisecond})
	defer restore()

	t.Run("two consecutive no-progress failures stop failing worker without poisoning healthy sibling", func(t *testing.T) {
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
				return terminalEvents("", `{"findings":[{"kind":"bug","severity":"error","path":"x.go","start_line":1,"end_line":1,"title":"d1 ok","scenario":"real bug","evidence":[]}]}`), nil
			case strings.Contains(text, "review direction 2"):
				d2Calls.Add(1)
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
			Pool:            NewWorkerPool(2),
			WorkerRetries:   DefaultWorkerRetries,
			RetryIncomplete: true,
		})
		var inc *IncompleteRetryableError
		if !errors.As(err, &inc) {
			t.Fatalf("err = %v, want IncompleteRetryableError", err)
		}
		if got := d2Calls.Load(); got != 2 {
			t.Fatalf("d2Calls = %d, want 2 (1 initial + 1 retry before no-progress stop)", got)
		}
		if len(res.Findings) != 1 || res.Findings[0].Title != "d1 ok" {
			t.Fatalf("healthy sibling finding lost: %+v", res.Findings)
		}
	})

	t.Run("isolated TurnTimeout stops only that worker without tripping endpoint for healthy sibling", func(t *testing.T) {
		var d1Calls, d2Calls atomic.Int32
		d2TimedOut := make(chan struct{})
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
				d1Calls.Add(1)
				return terminalEvents("", `{"findings":[{"kind":"bug","severity":"error","path":"x.go","start_line":1,"end_line":1,"title":"d1 ok","scenario":"real bug","evidence":[]}]}`), nil
			case strings.Contains(text, "review direction 2"):
				if d2Calls.Add(1) == 1 {
					close(d2TimedOut)
				}
				return nil, &llm.TurnTimeoutError{Timeout: 10 * time.Minute, Elapsed: 10 * time.Minute}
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
		var inc *IncompleteRetryableError
		var turnErr *llm.TurnTimeoutError
		if !errors.As(err, &inc) || !errors.As(err, &turnErr) {
			t.Fatalf("err = %v, want IncompleteRetryableError wrapping TurnTimeoutError", err)
		}
		if d2Calls.Load() != 1 {
			t.Fatalf("d2Calls = %d, want 1 (TurnTimeout must stop local replay immediately)", d2Calls.Load())
		}
		if d1Calls.Load() != 1 || len(res.Findings) != 1 || res.Findings[0].Title != "d1 ok" {
			t.Fatalf("healthy sibling d1 did not complete: d1Calls=%d findings=%+v", d1Calls.Load(), res.Findings)
		}
		if classifyFailure(turnErr) != store.FailureTimeout || !providerFailure(turnErr) {
			t.Fatalf("TurnTimeoutError classification mismatch: class=%q provider=%v", classifyFailure(turnErr), providerFailure(turnErr))
		}
	})

	t.Run("two distinct workers hitting TurnTimeout trips endpoint and stops remaining siblings", func(t *testing.T) {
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
				return nil, &llm.TurnTimeoutError{Timeout: 10 * time.Minute, Elapsed: 10 * time.Minute}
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
		var turnErr *llm.TurnTimeoutError
		if !errors.As(err, &turnErr) {
			t.Fatalf("err = %v, want TurnTimeoutError", err)
		}
		if got := dirCalls.Load(); got != 2 {
			t.Fatalf("dirCalls = %d, want 2 (d1+d2 trip endpoint before d3/d4 run)", got)
		}
		if len(res.IncompleteDirections) != 4 {
			t.Fatalf("incomplete directions = %v, want all 4", res.IncompleteDirections)
		}
	})

	t.Run("TurnTimeout trips immediately when failover backup is healthy", func(t *testing.T) {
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
				return nil, &llm.TurnTimeoutError{Timeout: 10 * time.Minute, Elapsed: 10 * time.Minute}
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
			t.Fatalf("dirCalls = %d, want 1 in failover mode", got)
		}
	})
}
