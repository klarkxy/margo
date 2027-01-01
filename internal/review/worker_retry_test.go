package review

import (
	"context"
	"errors"
	"iter"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/store"
)

type softFailureStream struct{ calls int }

func (s *softFailureStream) Stream(context.Context, llm.Request) iter.Seq2[llm.Event, error] {
	return func(yield func(llm.Event, error) bool) {
		s.calls++
		// An elapsed server deadline makes the first replay immediate.
		err := &llm.HTTPError{StatusCode: http.StatusServiceUnavailable, RetryAfterAt: time.Now().Add(-time.Second)}
		if s.calls > 1 {
			err.RetryAfterAt = time.Time{}
			err.RetryAfter = 31 * time.Second
		}
		if yield(llm.Event{Kind: llm.EventUsage, Usage: &llm.Usage{Output: 7}}, nil) {
			yield(llm.Event{}, err)
		}
	}
}

func TestManagedWorkerSoftSignalIdentityAndUsage(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var roles, events []string
	ctx = WithEndpointSoftSignal(ctx, func(endpoint, role, event string, err error) {
		roles = append(roles, role)
		events = append(events, event)
	})
	stream := &softFailureStream{}
	res, err := runAgent(ctx, stream, agent.RunConfig{Model: "p/model"}, []llm.Part{{Kind: llm.PartText, Text: "test"}})
	var httpErr *llm.HTTPError
	if !errors.As(err, &httpErr) || httpErr.RetryAfter != 31*time.Second || stream.calls != 2 || res.Usage.Output != 14 {
		t.Fatalf("calls=%d usage=%+v err=%v", stream.calls, res.Usage, err)
	}
	if len(roles) != 2 || roles[0] == "" || roles[0] != roles[1] || events[0] == events[1] {
		t.Fatalf("expected two unique failures from one role, got roles=%v events=%v", roles, events)
	}
}

func TestManagedWorkerSoftSignalDistinctRolesInOneSession(t *testing.T) {
	var roles []string
	ctx := WithEndpointSoftSignal(t.Context(), func(_, role, _ string, _ error) {
		roles = append(roles, role)
	})
	cfg := agent.RunConfig{Model: "p/model", SessionID: "shared-review"}
	var cp *checkpointCoordinator
	for _, name := range []string{"reviewer-d1", "reviewer-d1", "reviewer-d2"} {
		// Each invocation ends immediately with a long Retry-After.
		_, err := cp.runAgent(ctx, name, &softFailureStream{calls: 1}, cfg, []llm.Part{{Kind: llm.PartText, Text: "test"}}, nil)
		if !errors.As(err, new(*llm.HTTPError)) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if len(roles) != 3 || roles[0] == "" || roles[0] != roles[1] || roles[1] == roles[2] {
		t.Fatalf("same-role retries must share a source, distinct reviewers must differ: %v", roles)
	}
}

func TestManagedWorkerYieldsLongRetryAfter(t *testing.T) {
	defer SetWorkerRetryDelaysForTest([]time.Duration{5 * time.Second})()
	managed := WithEndpointSoftSignal(t.Context(), func(string, string, string, error) {})
	for _, tc := range []struct {
		ctx   context.Context
		delay time.Duration
		retry bool
	}{
		{managed, 30 * time.Second, true},
		{managed, 31 * time.Second, false},
		{t.Context(), 31 * time.Second, true},
	} {
		err := &llm.HTTPError{StatusCode: http.StatusServiceUnavailable, RetryAfter: tc.delay}
		delay, retry := shouldRetryWorkerInPass(tc.ctx, Options{WorkerRetries: 1}, agentSlot{}, err, agent.Stats{}, 1)
		if retry != tc.retry || retry && delay != tc.delay {
			t.Errorf("Retry-After %v = %v, %v, want retry %v", tc.delay, delay, retry, tc.retry)
		}
	}
}

func TestWorkerRetryPolicyExclusionsAndBackoff(t *testing.T) {
	restore := SetWorkerRetryDelaysForTest([]time.Duration{5 * time.Second, 15 * time.Second, 30 * time.Second})
	defer restore()

	baseOpts := Options{WorkerRetries: DefaultWorkerRetries}
	homeSlot := agentSlot{Endpoint: Endpoint{Name: "p/home"}, spilled: false}
	spilledSlot := agentSlot{Endpoint: Endpoint{Name: "p/overflow"}, spilled: true}

	// Retryable errors follow 5s -> 15s -> 30s and stop after DefaultWorkerRetries.
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"stream_breaker", &llm.StreamBreakerError{Drops: 3, Cause: &llm.StreamClosedError{Truncated: true}}},
		{"stream_breaker_non_retryable_cause", &llm.StreamBreakerError{Drops: 2, Cause: &llm.StreamError{Code: "length", Summary: "truncated"}}},
		{"stream_closed", &llm.StreamClosedError{Truncated: true}},
		{"stream_idle", &llm.StreamIdleError{Idle: 2 * time.Minute}},
		{"stream_protocol", &llm.StreamProtocolError{Err: errors.New("bad frame")}},
		{"transport", &llm.TransportError{Err: errors.New("connection reset")}},
		{"http_503", &llm.HTTPError{StatusCode: http.StatusServiceUnavailable}},
		{"http_429_short_retry_after", &llm.HTTPError{StatusCode: http.StatusTooManyRequests, RetryAfter: 20 * time.Second}},
		{"disabled_tools", &agent.DisabledToolsError{}},
		{"invalid_json", errors.New("returned invalid findings JSON: unexpected EOF")},
		{"incomplete_recheck", errIncompleteRecheck},
	} {
		t.Run("retryable/"+tc.name, func(t *testing.T) {
			d1, ok1 := shouldRetryWorkerInPass(t.Context(), baseOpts, homeSlot, tc.err, agent.Stats{}, 1)
			d2, ok2 := shouldRetryWorkerInPass(t.Context(), baseOpts, homeSlot, tc.err, agent.Stats{}, 2)
			d3, ok3 := shouldRetryWorkerInPass(t.Context(), baseOpts, homeSlot, tc.err, agent.Stats{}, 3)
			_, ok4 := shouldRetryWorkerInPass(t.Context(), baseOpts, homeSlot, tc.err, agent.Stats{}, 4)
			if !ok1 || !ok2 || !ok3 || ok4 {
				t.Fatalf("retry decisions = (%v,%v,%v,%v), want (true,true,true,false)", ok1, ok2, ok3, ok4)
			}
			if tc.name == "http_429_short_retry_after" {
				if d1 != 20*time.Second || d2 != 20*time.Second || d3 != 30*time.Second {
					t.Fatalf("429 delays = (%v,%v,%v), want (20s,20s,30s)", d1, d2, d3)
				}
			} else if d1 != 5*time.Second || d2 != 15*time.Second || d3 != 30*time.Second {
				t.Fatalf("delays = (%v,%v,%v), want (5s,15s,30s)", d1, d2, d3)
			}
		})
	}

	// Fail-fast exclusions: cancellation/timeout, deterministic hard rejections, budget limits.
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, ok := shouldRetryWorkerInPass(canceledCtx, baseOpts, homeSlot, errors.New("boom"), agent.Stats{}, 1); ok {
		t.Fatal("canceled context must not retry")
	}

	lowBudgetCtx, cancelBudget := context.WithCancelCause(t.Context())
	defer cancelBudget(nil)
	budget := newTimeBudget(lowBudgetCtx, 10*time.Minute, cancelBudget)
	defer budget.close()
	budget.mu.Lock()
	budget.elapsed = 8*time.Minute + 30*time.Second // 1m30s left < 2m floor
	budget.mu.Unlock()
	lowCtx := context.WithValue(lowBudgetCtx, budgetKey{}, budget)
	if _, ok := shouldRetryWorkerInPass(lowCtx, baseOpts, homeSlot, &llm.StreamClosedError{Truncated: true}, agent.Stats{}, 1); ok {
		t.Fatal("low remaining budget must not retry")
	}

	for _, tc := range []struct {
		name  string
		err   error
		stats agent.Stats
	}{
		{"ctx_canceled", context.Canceled, agent.Stats{}},
		{"ctx_deadline", context.DeadlineExceeded, agent.Stats{}},
		{"review_timeout", ErrReviewTimeout, agent.Stats{}},
		{"turn_timeout", &llm.TurnTimeoutError{Timeout: 10 * time.Minute}, agent.Stats{}},
		{"missing_key", llm.ErrMissingAPIKey, agent.Stats{}},
		{"worker_window", errWorkerWindow, agent.Stats{}},
		{"request_error", &llm.RequestError{Err: errors.New("bad req")}, agent.Stats{}},
		{"reported_auth", &ReportedAuthError{&llm.HTTPError{StatusCode: http.StatusUnauthorized}}, agent.Stats{}},
		{"http_401", &llm.HTTPError{StatusCode: http.StatusUnauthorized}, agent.Stats{}},
		{"http_402", &llm.HTTPError{StatusCode: http.StatusPaymentRequired}, agent.Stats{}},
		{"http_404", &llm.HTTPError{StatusCode: http.StatusNotFound}, agent.Stats{}},
		{"http_400", &llm.HTTPError{StatusCode: http.StatusBadRequest, Body: "blocked"}, agent.Stats{}},
		{"quota_exhausted", &llm.HTTPError{StatusCode: http.StatusTooManyRequests, Body: "usage_limit_reached"}, agent.Stats{}},
		{"long_retry_after", &llm.HTTPError{StatusCode: http.StatusTooManyRequests, RetryAfter: 2 * time.Minute}, agent.Stats{}},
		{"non_retryable_stream_err", &llm.StreamError{Code: "invalid_request_error", Summary: "invalid"}, agent.Stats{}},
		{"turn_limit_err", agent.ErrTurnLimit, agent.Stats{}},
		{"stop_context_window", errors.New("ctx full"), agent.Stats{StopReason: agent.StopReasonContextWindow}},
		{"stop_tokens", errors.New("tokens full"), agent.Stats{StopReason: agent.StopReasonTokens}},
		{"stop_turns", errors.New("turns full"), agent.Stats{StopReason: agent.StopReasonTurns}},
		{"truncated_stop", errors.New("wrapped up"), agent.Stats{LimitReminderFired: true}},
		{"truncated_recheck", errTruncatedRecheck, agent.Stats{}},
	} {
		t.Run("excluded/"+tc.name, func(t *testing.T) {
			if _, ok := shouldRetryWorkerInPass(t.Context(), baseOpts, homeSlot, tc.err, tc.stats, 1); ok {
				t.Fatalf("error %s must not retry in-pass", tc.name)
			}
		})
	}

	// Pool deferral: failover-eligible provider errors on spilled overflow or
	// with healthy failover backup defer to runner, while non-failover errors still retry.
	poolOpts := Options{WorkerRetries: DefaultWorkerRetries, FailoverIncomplete: true, FailoverAvailable: func() bool { return true }}
	providerErr := &llm.HTTPError{StatusCode: http.StatusServiceUnavailable}
	if _, ok := shouldRetryWorkerInPass(t.Context(), poolOpts, homeSlot, providerErr, agent.Stats{}, 1); ok {
		t.Fatal("failover-eligible provider error with healthy backup should defer to failover")
	}
	if _, ok := shouldRetryWorkerInPass(t.Context(), baseOpts, spilledSlot, providerErr, agent.Stats{}, 1); ok {
		t.Fatal("failover-eligible provider error on spilled overflow should defer to overflow recovery")
	}
	if _, ok := shouldRetryWorkerInPass(t.Context(), poolOpts, homeSlot, errors.New("returned invalid findings JSON"), agent.Stats{}, 1); !ok {
		t.Fatal("non-failover format error should still retry in-pass in pool mode")
	}
}

func TestDirectionWorkerRetriesUpToThreeTimesResumesCheckpointAndSucceeds(t *testing.T) {
	restore := SetWorkerRetryDelaysForTest([]time.Duration{time.Millisecond, time.Millisecond, time.Millisecond})
	defer restore()

	cpStore := NewCheckpointStore(t.TempDir())
	live := NewLiveTracker()
	input := surveyTestInput(t)

	var mu sync.Mutex
	var d2Calls int
	var d2ToolReads int
	var d2Efforts []string
	client := &scriptedStreamer{fn: func(_ context.Context, req llm.Request) ([]llm.Event, error) {
		var prompt strings.Builder
		for _, msg := range req.Messages {
			for _, p := range msg.Parts {
				prompt.WriteString(p.Text)
			}
		}
		switch {
		case strings.Contains(prompt.String(), "plan the review"):
			return terminalEvents("", `{"directions":[{"name":"data flow","focus":"check x","questions":["q1?"]},{"name":"concurrency","focus":"check y","questions":["q2?"]}]}`), nil
		case strings.Contains(prompt.String(), "review direction 1"):
			return terminalEvents("", `{"findings":[{"kind":"bug","severity":"error","path":"x.go","start_line":1,"end_line":1,"title":"d1 bug","scenario":"broken x","evidence":[]}]}`), nil
		case strings.Contains(prompt.String(), "review direction 2"):
			toolResults := 0
			for _, msg := range req.Messages {
				for _, p := range msg.Parts {
					if p.Kind == llm.PartToolResult {
						toolResults++
					}
				}
			}
			mu.Lock()
			d2Calls++
			call := d2Calls
			d2Efforts = append(d2Efforts, req.Effort)
			if call == 1 || call == 3 {
				d2ToolReads++
			}
			mu.Unlock()
			// Turn 1 completes tool call 1, then turn 2 fails (retry 1; advanced);
			// retry 1 resumes turn 1, completes tool call 2, then turn 3 fails
			// (retry 2; advanced); retry 2 resumes turn 2 and fails turn 3 once
			// (retry 3; streak=1 < 2); retry 3 succeeds.
			switch call {
			case 1:
				return toolCallEvents("call-1", "list_dir", `{"path":"."}`), nil
			case 2:
				return nil, &llm.StreamBreakerError{Drops: 3, Cause: &llm.StreamClosedError{Truncated: true}}
			case 3:
				if toolResults != 1 {
					return nil, errors.New("expected 1 resumed tool result")
				}
				return toolCallEvents("call-2", "read_file", `{"path":"x.go"}`), nil
			case 4, 5:
				return nil, &llm.StreamBreakerError{Drops: 3, Cause: &llm.StreamClosedError{Truncated: true}}
			default:
				if toolResults != 2 {
					return nil, errors.New("expected 2 resumed tool results")
				}
				return terminalEvents("", `{"findings":[{"kind":"security","severity":"warning","path":"y.go","start_line":1,"end_line":1,"title":"d2 recovered","scenario":"recovered on retry 3","evidence":[]}]}`), nil
			}
		default:
			return terminalEvents("", "survey overview"), nil
		}
	}}

	res, err := Run(t.Context(), Options{
		Input:         input,
		Client:        client,
		Model:         "deepseek-v4.1-flash",
		EndpointModel: "gateway/deepseek-v4.1-flash",
		Effort:        "high",
		Plan:          "survey",
		Checkpoints:   cpStore,
		Live:          live,
		AttemptID:     "att-retry",
		PR:            "o/r#1",
		WorkerRetries: DefaultWorkerRetries,
	})
	if err != nil {
		t.Fatalf("Run failed despite recovery on retry 3: %v", err)
	}
	if len(res.Failures) != 0 || len(res.IncompleteDirections) != 0 {
		t.Fatalf("failures=%+v incomplete=%v, want empty", res.Failures, res.IncompleteDirections)
	}
	if len(res.Findings) != 2 {
		t.Fatalf("findings=%+v, want 2", res.Findings)
	}
	mu.Lock()
	defer mu.Unlock()
	if d2ToolReads != 2 {
		t.Fatalf("d2ToolReads = %d, want 2 (resumed from TurnCheckpoint on retries)", d2ToolReads)
	}
	if d2Calls != 6 {
		t.Fatalf("d2Calls = %d, want 6 (2 tool turns + 3 failed retries + 1 success)", d2Calls)
	}
	// After the first StreamBreakerError, effort must step down from "high" to "low".
	if len(d2Efforts) < 6 || d2Efforts[0] != "high" || d2Efforts[2] != "low" || d2Efforts[5] != "low" {
		t.Fatalf("d2Efforts = %v, want high -> low after StreamBreakerError", d2Efforts)
	}
	// LiveTracker must keep one worker record alive across retries and record retry statuses.
	worker, replay, _, unsub, ok := live.Subscribe("att-retry:reviewer-d2")
	if !ok {
		t.Fatal("expected single live worker record att-retry:reviewer-d2")
	}
	defer unsub()
	if worker.State != WorkerDone || worker.Retry != 3 || worker.MaxRetries != 3 {
		t.Fatalf("live worker = %+v, want done with retry 3/3", worker)
	}
	retryEntries := 0
	for _, e := range replay {
		if e.Kind == "status" && strings.HasPrefix(e.Text, "retry ") {
			retryEntries++
		}
	}
	if retryEntries != 3 {
		t.Fatalf("retry status entries = %d, want 3; replay=%+v", retryEntries, replay)
	}
}

func TestDirectionWorkerExhaustsThreeRetriesAndReleasesSlot(t *testing.T) {
	restore := SetWorkerRetryDelaysForTest([]time.Duration{time.Millisecond, time.Millisecond, time.Millisecond})
	defer restore()

	pool := NewWorkerPool(2)
	live := NewLiveTracker()
	cpStore := NewCheckpointStore(t.TempDir())
	var d2Attempts atomic.Int32
	client := &scriptedStreamer{fn: func(_ context.Context, req llm.Request) ([]llm.Event, error) {
		var prompt strings.Builder
		toolResults := 0
		for _, msg := range req.Messages {
			for _, p := range msg.Parts {
				prompt.WriteString(p.Text)
				if p.Kind == llm.PartToolResult {
					toolResults++
				}
			}
		}
		switch {
		case strings.Contains(prompt.String(), "plan the review"):
			return terminalEvents("", `{"directions":[{"name":"d1","focus":"x","questions":["q1?"]},{"name":"d2","focus":"y","questions":["q2?"]}]}`), nil
		case strings.Contains(prompt.String(), "review direction 1"):
			return terminalEvents("", `{"findings":[{"kind":"bug","severity":"error","path":"x.go","start_line":1,"end_line":1,"title":"d1 ok","scenario":"ok","evidence":[]}]}`), nil
		case strings.Contains(prompt.String(), "review direction 2"):
			// Advance one tool turn on attempts 0..2 so the per-worker
			// no-progress streak resets and all 3 DefaultWorkerRetries run.
			if toolResults == int(d2Attempts.Load()) && toolResults < 3 {
				return toolCallEvents("call-"+string(rune('1'+toolResults)), "list_dir", `{"path":"."}`), nil
			}
			d2Attempts.Add(1)
			return nil, &llm.StreamBreakerError{Drops: 3, Cause: &llm.StreamClosedError{Truncated: true}}
		default:
			return terminalEvents("", "survey overview"), nil
		}
	}}

	res, err := Run(t.Context(), Options{
		Input:           surveyTestInput(t),
		Client:          client,
		Model:           "gateway-model",
		EndpointModel:   "gateway/model",
		Plan:            "survey",
		Pool:            pool,
		Live:            live,
		Checkpoints:     cpStore,
		AttemptID:       "att-exhaust",
		PR:              "o/r#2",
		RetryIncomplete: true,
		WorkerRetries:   DefaultWorkerRetries,
	})
	var inc *IncompleteRetryableError
	var breaker *llm.StreamBreakerError
	if !errors.As(err, &inc) || !errors.As(err, &breaker) {
		t.Fatalf("err = %v, want IncompleteRetryableError wrapping StreamBreakerError", err)
	}
	if got := d2Attempts.Load(); got != 4 {
		t.Fatalf("d2Attempts = %d, want 4 (1 initial + 3 retries)", got)
	}
	if snap := pool.Snapshot(); snap.Active != 0 || snap.Waiting != 0 {
		t.Fatalf("pool not released after exhausted retries: %+v", snap)
	}
	if len(res.Findings) != 1 || res.Findings[0].Title != "d1 ok" || len(res.IncompleteDirections) != 1 {
		t.Fatalf("findings=%+v incomplete=%v", res.Findings, res.IncompleteDirections)
	}
	worker, _, _, unsub, ok := live.Subscribe("att-exhaust:reviewer-d2")
	if !ok {
		t.Fatal("missing failed worker in LiveTracker")
	}
	defer unsub()
	if worker.State != WorkerFailed || worker.Retry != 3 || worker.MaxRetries != 3 {
		t.Fatalf("failed worker = %+v, want failed after retry 3/3", worker)
	}
}

func TestDirectionWorkerReleasesPoolSlotDuringRetryBackoff(t *testing.T) {
	restore := SetWorkerRetryDelaysForTest([]time.Duration{120 * time.Millisecond})
	defer restore()

	pool := NewWorkerPool(1) // Strictly 1 slot total.
	d2CompletedDuringBackoff := make(chan struct{})
	d1Failed := make(chan struct{})
	var d1Calls atomic.Int32
	var d2Done atomic.Bool
	var d1SawD2DoneOnRetry atomic.Bool

	client := &scriptedStreamer{fn: func(_ context.Context, req llm.Request) ([]llm.Event, error) {
		var prompt strings.Builder
		for _, msg := range req.Messages {
			for _, p := range msg.Parts {
				prompt.WriteString(p.Text)
			}
		}
		switch {
		case strings.Contains(prompt.String(), "plan the review"):
			return terminalEvents("", `{"directions":[{"name":"d1","focus":"x","questions":["q1?"]},{"name":"d2","focus":"y","questions":["q2?"]}]}`), nil
		case strings.Contains(prompt.String(), "review direction 1"):
			if d1Calls.Add(1) == 1 {
				close(d1Failed)
				return nil, &llm.StreamBreakerError{Drops: 3, Cause: &llm.StreamClosedError{Truncated: true}}
			}
			d1SawD2DoneOnRetry.Store(d2Done.Load())
			return terminalEvents("", `{"findings":[]}`), nil
		case strings.Contains(prompt.String(), "review direction 2"):
			<-d1Failed
			d2Done.Store(true)
			close(d2CompletedDuringBackoff)
			return terminalEvents("", `{"findings":[]}`), nil
		default:
			return terminalEvents("", "survey overview"), nil
		}
	}}

	res, err := Run(t.Context(), Options{
		Input:         surveyTestInput(t),
		Client:        client,
		Model:         "m",
		EndpointModel: "p/m",
		Plan:          "survey",
		Pool:          pool,
		WorkerRetries: 1,
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if len(res.IncompleteDirections) != 0 {
		t.Fatalf("incomplete directions = %v, want empty", res.IncompleteDirections)
	}
	select {
	case <-d2CompletedDuringBackoff:
	default:
		t.Fatal("d2 never completed")
	}
	if !d1SawD2DoneOnRetry.Load() {
		t.Fatal("d2 did not acquire the freed single slot while d1 was in retry backoff")
	}
}

func TestReviewerReminderSurvivesInPassRetry(t *testing.T) {
	restore := SetWorkerRetryDelaysForTest([]time.Duration{time.Millisecond})
	defer restore()
	var reminders []int
	client := &scriptedStreamer{fn: func(_ context.Context, req llm.Request) ([]llm.Event, error) {
		// Survey and planner finish on their first requests.
		switch len(reminders) {
		case 0:
			reminders = append(reminders, 0)
			return terminalEvents("", "Survey facts."), nil
		case 1:
			reminders = append(reminders, 0)
			return terminalEvents("", directionsJSON(1)), nil
		}
		reminders = append(reminders, hintCount(req, reviewerTurnMessage))
		switch len(reminders) {
		case 3:
			return wrapUpRead("a", llm.Usage{}), nil
		case 4:
			return nil, &llm.StreamBreakerError{Drops: 3, Cause: &llm.StreamClosedError{Truncated: true}}
		case 5:
			return wrapUpRead("b", llm.Usage{}), nil
		default:
			return terminalEvents("", `{"findings":[]}`), nil
		}
	}}
	res, err := Run(t.Context(), Options{Input: surveyTestInput(t), Model: "home", Client: client, Plan: "survey", Checkpoints: NewCheckpointStore(t.TempDir()), WorkerRetries: 1, ReviewerTurns: store.ReviewerTurns{FirstReminder: 2, Interval: 3}})
	if err != nil || len(reminders) != 6 || reminders[3] != 0 || reminders[4] != 0 || reminders[5] != 1 || agentReportByName(t, res, "reviewer-d1").Stats.Turns != 3 {
		t.Fatalf("expected turn 2 reminder after in-pass retry, got %v, err=%v", reminders, err)
	}
}

func TestPeerWrapUpCoordinatorPauseAndResetOnRetry(t *testing.T) {
	c := newPeerWrapUpCoordinator(t.Context(), peerWrapUpConfig{
		Total:                 2,
		DirectionOutputBudget: 400,
		PollInterval:          time.Hour,
	})
	defer c.Close()

	c.start(0, nil)
	c.recordProgress(0, 2, 300) // Triggers soft_output hint into buffered ch.
	c.pauseForRetry(0)

	// Unread hint was drained and worker is paused (no hint queued).
	select {
	case h := <-c.Signal(0):
		t.Fatalf("unexpected stale hint after pauseForRetry: %+v", h)
	default:
	}

	// Fresh restart (resume == nil) resets turns/sent so soft_output can fire again later.
	c.start(0, nil)
	c.RecordTurn(0, 1)
	select {
	case h := <-c.Signal(0):
		t.Fatalf("unexpected hint at turn 1 after fresh reset: %+v", h)
	default:
	}
	c.recordProgress(0, 2, 300)
	select {
	case h := <-c.Signal(0):
		if h.Cause != "soft_output" {
			t.Fatalf("hint cause = %q, want soft_output", h.Cause)
		}
	default:
		t.Fatal("expected soft_output hint after reaching threshold on fresh restart")
	}

	// Resumed restart restores WrapUpCauses from checkpoint so already-sent cause does not repeat.
	c.pauseForRetry(0)
	c.start(0, &agent.TurnCheckpoint{CompletedTurns: 2, BudgetOutputTokens: 300, WrapUpCauses: []string{"soft_output"}})
	select {
	case h := <-c.Signal(0):
		t.Fatalf("already-sent WrapUpCause re-fired on checkpoint resume: %+v", h)
	default:
	}
}

func TestRecheckWorkerRetriesInPassAndSucceeds(t *testing.T) {
	restore := SetWorkerRetryDelaysForTest([]time.Duration{time.Millisecond, time.Millisecond, time.Millisecond})
	defer restore()

	in := surveyTestInput(t)
	in.Prior = []source.PriorFinding{{
		Finding: finding.Finding{ID: "f1", Kind: "bug", Severity: "error", Path: "x.go", StartLine: 1, EndLine: 1, Title: "prior bug"},
	}}
	var recheckCalls atomic.Int32
	client := &scriptedStreamer{fn: func(_ context.Context, req llm.Request) ([]llm.Event, error) {
		var prompt strings.Builder
		for _, msg := range req.Messages {
			for _, p := range msg.Parts {
				prompt.WriteString(p.Text)
			}
		}
		switch {
		case strings.Contains(prompt.String(), "plan the review"):
			return terminalEvents("", `{"directions":[{"name":"d1","focus":"x","questions":["q1?"]}]}`), nil
		case strings.Contains(prompt.String(), "review direction 1"):
			return terminalEvents("", `{"findings":[]}`), nil
		case strings.Contains(prompt.String(), "rechecker"):
			switch recheckCalls.Add(1) {
			case 1:
				return terminalEvents("", `{"rechecks":[]}`), nil // errIncompleteRecheck
			case 2:
				return nil, &llm.StreamBreakerError{Drops: 3, Cause: &llm.StreamClosedError{Truncated: true}}
			default:
				return terminalEvents("", `{"rechecks":[{"id":"f1","status":"open","note":"still present"}]}`), nil
			}
		default:
			return terminalEvents("", "survey overview"), nil
		}
	}}

	res, err := Run(t.Context(), Options{
		Input:         in,
		Client:        client,
		Model:         "m",
		EndpointModel: "p/m",
		Plan:          "survey",
		Checkpoints:   NewCheckpointStore(t.TempDir()),
		WorkerRetries: DefaultWorkerRetries,
	})
	if err != nil {
		t.Fatalf("Run failed despite recheck recovery: %v", err)
	}
	if got := recheckCalls.Load(); got != 3 {
		t.Fatalf("recheckCalls = %d, want 3", got)
	}
	if len(res.Rechecks) != 1 || res.Rechecks[0].ExecutionFailed || res.Rechecks[0].Status != finding.RecheckOpen {
		t.Fatalf("rechecks = %+v", res.Rechecks)
	}
}

type effortScopedWorkerStreamer struct {
	*scriptedStreamer
}

func (effortScopedWorkerStreamer) EffortScopedCache(string) bool { return true }

func TestEffortScopedWorkerRetryPreservesEffortAfterStreamBreaker(t *testing.T) {
	restore := SetWorkerRetryDelaysForTest([]time.Duration{time.Millisecond})
	defer restore()

	breaker := &llm.StreamBreakerError{Drops: 3, Cause: &llm.StreamClosedError{Truncated: true}}
	if shouldStepDownWorkerRetryEffort(&llm.Client{Provider: llm.Provider{Protocol: llm.ProtocolOpenAIResponses}}, "gpt-5", breaker) {
		t.Fatal("Responses client must not step down effort on StreamBreakerError")
	}
	if shouldStepDownWorkerRetryEffort(&llm.Client{Provider: llm.Provider{Protocol: llm.ProtocolAnthropic}}, "claude-sonnet-4-5", breaker) {
		t.Fatal("Anthropic client must not step down effort on StreamBreakerError")
	}
	if !shouldStepDownWorkerRetryEffort(&llm.Client{Provider: llm.Provider{Protocol: llm.ProtocolOpenAIChat}}, "gateway/model", breaker) {
		t.Fatal("OpenAI Chat client should still step down effort on StreamBreakerError")
	}

	var mu sync.Mutex
	var dirEfforts []string
	var dirCalls int
	client := effortScopedWorkerStreamer{&scriptedStreamer{fn: func(_ context.Context, req llm.Request) ([]llm.Event, error) {
		var prompt strings.Builder
		for _, msg := range req.Messages {
			for _, p := range msg.Parts {
				prompt.WriteString(p.Text)
			}
		}
		switch {
		case strings.Contains(prompt.String(), "plan the review"):
			return terminalEvents("", `{"directions":[{"name":"d1","focus":"check x","questions":["q1?"]}]}`), nil
		case strings.Contains(prompt.String(), "review direction 1"):
			mu.Lock()
			dirCalls++
			call := dirCalls
			dirEfforts = append(dirEfforts, req.Effort)
			mu.Unlock()
			if call == 1 {
				return nil, breaker
			}
			return terminalEvents("", `{"findings":[]}`), nil
		default:
			return terminalEvents("", "1. Purpose\nCheck x.\n2. Facts\nx.go:1.\n3. Open questions\nNone."), nil
		}
	}}}

	res, err := Run(t.Context(), Options{
		Input:         surveyTestInput(t),
		Client:        client,
		Model:         "gpt-5",
		EndpointModel: "openai/gpt-5",
		Effort:        "high",
		Plan:          "survey",
		Checkpoints:   NewCheckpointStore(t.TempDir()),
		WorkerRetries: 1,
	})
	if err != nil || len(res.IncompleteDirections) != 0 {
		t.Fatalf("Run failed: err=%v incomplete=%v", err, res.IncompleteDirections)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(dirEfforts) != 2 || dirEfforts[0] != "high" || dirEfforts[1] != "high" {
		t.Fatalf("dirEfforts = %v, want [high high]", dirEfforts)
	}
}
