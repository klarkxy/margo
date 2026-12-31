package policy

import (
	"errors"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/state"
)

func TestBatchRetryLimits(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	in := Input{Now: now, Me: "me", LastFinishedID: "failed", AutoPost: true, Request: &state.Request{ID: "request", Via: "batch_retry", Head: "abc", BatchAttemptID: "failed", BatchAccount: "Me", Params: state.ReviewParams{Fresh: true}}}
	d := Decide(in)
	if d.Action != ActionRun || d.Head != "abc" || d.Params.Fresh || d.Trigger != TriggerBatchRetry {
		t.Fatal(d)
	}
	watchIn := baseInput()
	watchIn.AutoPost = true
	if ok, reason := ShouldAutoPost(watchIn, d.Trigger); !ok {
		t.Fatalf("batch retry should honor auto-post when eligible, got ok=%v reason=%q", ok, reason)
	}
	for _, tc := range []struct {
		reason Reason
		change func(*Input)
	}{
		{ReasonPaused, func(i *Input) { i.Paused = true }},
		{ReasonIdentityUnknown, func(i *Input) { i.Me = "" }},
		{ReasonAccessBlocked, func(i *Input) { i.Repo.Blocked = true }},
		{ReasonHeld, func(i *Input) { i.Repo.Hold = true }},
		{ReasonQuotaHour, func(i *Input) { i.Settings.PerHour = 1; i.WatchStarts = []time.Time{now} }},
		{ReasonQuotaDay, func(i *Input) { i.Settings.PerDay = 1; i.WatchStarts = []time.Time{now} }},
		{ReasonTokenBudgetGlobal, func(i *Input) { i.Settings.TokensPerDay = 1; i.TokenBudget.GlobalUsed = 1 }},
		{ReasonTokenBudgetOwner, func(i *Input) { i.TokenBudget = TokenBudget{OwnerLimit: 1, OwnerUsed: 1} }},
		{ReasonTokenBudgetRepo, func(i *Input) { i.TokenBudget = TokenBudget{RepoLimit: 1, RepoUsed: 1} }},
		{ReasonBreakerOpen, func(i *Input) { i.BreakerOpenUntil = now.Add(time.Minute) }},
	} {
		i := in
		tc.change(&i)
		if d := Decide(i); d.Action != ActionWait || d.Reason != tc.reason || d.ClearRequest {
			t.Errorf("want %s, got %+v", tc.reason, d)
		}
	}
	for _, change := range []func(*Input){func(i *Input) { i.Me = "other" }, func(i *Input) { i.LastFinishedID = "new" }, func(i *Input) { i.Pull = &Observation{HeadSHA: "changed", State: "open"} }, func(i *Input) { i.Pull = &Observation{State: "closed"} }} {
		i := in
		change(&i)
		if d := Decide(i); d.Action == ActionRun || !d.ClearRequest {
			t.Errorf("stale retry: %+v", d)
		}
	}
}

func TestBatchRetryTerminal(t *testing.T) {
	for _, class := range []ErrorClass{ErrClassGitHubTransient, ErrClassProviderRejected, ErrClassProviderQuota, ErrClassUnverified, ErrClassCanceled} {
		in := baseInput()
		in.Attempts = []AttemptSummary{{ID: "watch", Head: "abc123", Trigger: TriggerWatch, Retry: MaxRetries, Outcome: state.OutcomeFailed, ErrorClass: ErrClassGitHubTransient}, {ID: "batch", Head: "ABC123", Trigger: TriggerBatchRetry, RequestID: "req", Outcome: state.OutcomeFailed, ErrorClass: class}}
		in.LastFinishedID = "batch"
		in.Request = &state.Request{ID: "req", Via: string(TriggerBatchRetry), Head: "abc123", BatchAccount: in.Me, BatchAttemptID: "watch"}
		for _, clear := range []bool{true, false} {
			d := Decide(in)
			if d.ClearRequest != clear || d.Action != ActionIdle || d.Reason != ReasonFailed {
				t.Errorf("%s clear=%v: %+v", class, clear, d)
			}
			in.Request = nil
		}
		in.Attempts[1].Outcome = state.OutcomeSucceeded
		if d := Decide(in); d.Action != ActionIdle || d.Reason != ReasonAlreadyReviewed {
			t.Fatal(d)
		}
		in.Pull.HeadSHA = "new"
		if d := Decide(in); d.Trigger != TriggerWatch || d.Action != ActionRun || d.Retry != 0 {
			t.Fatal(d)
		}
	}
}

func TestBatchRetryTransientModelFailure(t *testing.T) {
	in := baseInput()
	in.Settings.JobTimeout = 10 * time.Minute
	in.LastFinishedID = "retry"
	in.Request = &state.Request{ID: "req", Via: string(TriggerBatchRetry), Head: "abc123", BatchAccount: in.Me, BatchAttemptID: "old", Params: state.ReviewParams{Model: "pool", Fresh: true}}
	in.Attempts = []AttemptSummary{
		{ID: "old", Trigger: TriggerWatch, Head: "abc123", Outcome: state.OutcomeFailed, ErrorClass: ErrClassProviderTransient, Retry: MaxRetries, StartedAt: in.Now.Add(-time.Hour), FinishedAt: in.Now.Add(-15 * time.Minute)},
		{ID: "retry", Trigger: TriggerBatchRetry, Head: "abc123", RequestID: "req", Outcome: state.OutcomeFailed, ErrorClass: ErrClassProviderTransient, StartedAt: in.Now.Add(-7 * time.Minute), FinishedAt: in.Now},
	}
	for _, cause := range []ErrorClass{ErrClassProviderTransient, ErrClassIncompleteRetry} {
		in.Attempts[1].ErrorClass = cause
		wait := Decide(in)
		if wait.Action != ActionWait || wait.ClearRequest || wait.Reason != ReasonRetryBackoff || wait.Retry != 1 ||
			!wait.At.Equal(in.Now.Add(Backoff(1))) || wait.RetryTimeLimit != 8*time.Minute || wait.Params.Fresh || wait.Params.Model != "pool" {
			t.Fatal(wait)
		}
		ready := in
		ready.Now = wait.At
		if start := Decide(ready); start.Action != ActionRun || start.Trigger != TriggerBatchRetry || start.RequestID != "req" || start.Head != "abc123" || start.Retry != 1 {
			t.Fatal(start)
		}
	}
	for _, tc := range []struct {
		name   string
		change func(*Input)
	}{
		{"disabled", func(other *Input) { other.Settings.MaxRetriesSet = true; other.Settings.MaxRetries = 0 }},
		{"exhausted", func(other *Input) { other.Attempts[1].Retry = MaxRetries }},
		{"expired", func(other *Input) { other.Attempts[1].StartedAt = in.Now.Add(-16 * time.Minute) }},
		{"changed owner", func(other *Input) { other.Me = "another" }},
		{"changed request", func(other *Input) { other.Attempts[1].RequestID = "different" }},
		{"changed head", func(other *Input) { other.Pull.HeadSHA = "different" }},
		{"canceled", func(other *Input) { other.Attempts[1].UserCanceled = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			other := in
			other.Attempts = append([]AttemptSummary(nil), in.Attempts...)
			pull := *in.Pull
			other.Pull = &pull
			tc.change(&other)
			if decision := Decide(other); !decision.ClearRequest || decision.Trigger == TriggerBatchRetry && decision.Action == ActionRun {
				t.Fatal(decision)
			}
		})
	}
	in.BreakerOpenUntil = in.Now.Add(5 * time.Minute)
	if hold := Decide(in); hold.Reason != ReasonBreakerOpen || !hold.At.Equal(in.BreakerOpenUntil) {
		t.Fatal(hold)
	}
	in.Paused = true
	if hold := Decide(in); hold.Reason != ReasonPaused || hold.ClearRequest {
		t.Fatal(hold)
	}
}

func TestBatchContinuationOutOfOrderReplayAndHandoffAfterRetry(t *testing.T) {
	in := baseInput()
	in.Request = &state.Request{ID: "req", Via: string(TriggerBatchRetry), Head: "abc123", BatchAccount: in.Me, BatchAttemptID: "watch"}
	// Out-of-order replay: B finished before A, while LastFinishedID (start order) is B.
	in.LastFinishedID = "b"
	in.Attempts = []AttemptSummary{
		{ID: "b", Trigger: TriggerBatchRetry, Head: "abc123", RequestID: "req", Retry: 1, Outcome: state.OutcomeFailed, ErrorClass: ErrClassProviderTransient, StartedAt: in.Now.Add(-2 * time.Minute), FinishedAt: in.Now},
		{ID: "a", Trigger: TriggerBatchRetry, Head: "abc123", RequestID: "req", Retry: 0, Outcome: state.OutcomeFailed, ErrorClass: ErrClassProviderTransient, StartedAt: in.Now.Add(-5 * time.Minute), FinishedAt: in.Now.Add(-3 * time.Minute)},
	}
	wait := Decide(in)
	if wait.Action != ActionWait || wait.ClearRequest || wait.Reason != ReasonRetryBackoff || wait.Retry != 2 || wait.FailedAttemptID != "b" {
		t.Fatalf("out-of-order replay lost batch continuation: %+v", wait)
	}

	// Handoff during retry 2 after out-of-order replay [b(retry=1), a(retry=0), c(retry=2)]
	// preserves the driving failure b (retry=1) rather than replay-tail a.
	in.Settings.PerHour = 3
	in.WatchStarts = []time.Time{in.Now.Add(-15 * time.Minute), in.Now.Add(-10 * time.Minute), in.Now.Add(-5 * time.Minute)}
	in.LastFinishedID = "c"
	in.Attempts = []AttemptSummary{
		{ID: "b", Trigger: TriggerBatchRetry, Head: "abc123", RequestID: "req", Retry: 1, Outcome: state.OutcomeFailed, ErrorClass: ErrClassProviderTransient, StartedAt: in.Now.Add(-8 * time.Minute), FinishedAt: in.Now.Add(-7 * time.Minute)},
		{ID: "a", Trigger: TriggerBatchRetry, Head: "abc123", RequestID: "req", Retry: 0, Outcome: state.OutcomeFailed, ErrorClass: ErrClassProviderTransient, StartedAt: in.Now.Add(-12 * time.Minute), FinishedAt: in.Now.Add(-11 * time.Minute)},
		{ID: "c", Trigger: TriggerBatchRetry, Head: "abc123", RequestID: "req", Retry: 2, Outcome: state.OutcomeInterrupted, ErrorClass: ErrClassHandoff, StartedAt: in.Now.Add(-5 * time.Minute), FinishedAt: in.Now.Add(-time.Minute)},
	}
	quota := Decide(in)
	if quota.Action != ActionWait || quota.ClearRequest || quota.Reason != ReasonQuotaHour || quota.Retry != 2 || quota.FailedAttemptID != "b" {
		t.Fatalf("handoff after out-of-order retries lost driving FailedAttemptID: %+v", quota)
	}
}

func TestHandoffBatchKeepsIdentityAheadOfDueWatch(t *testing.T) {
	in := baseInput()
	req := state.Request{ID: "batch-request", Via: string(TriggerBatchRetry), Head: in.Pull.HeadSHA, BatchAccount: in.Me,
		BatchAttemptID: "failed", Params: state.ReviewParams{Fresh: true, Model: "test", Full: true}}
	in.Request = &req
	in.LastFinishedID = "handoff"
	in.Attempts = []AttemptSummary{
		{ID: "failed", Head: req.Head, Trigger: TriggerWatch, Outcome: state.OutcomeFailed, ErrorClass: ErrClassProviderTransient, FinishedAt: in.Now.Add(-time.Hour)},
		{ID: "handoff", Head: req.Head, RequestID: req.ID, Trigger: TriggerBatchRetry, Outcome: state.OutcomeInterrupted, ErrorClass: ErrClassHandoff},
	}
	// Fresh belongs to the original attempt, even for old persisted batch
	// requests that still carry it. A retry cannot wipe an existing checkpoint.
	want := req.Params
	want.Fresh = false
	if d := Decide(in); d.Trigger != TriggerBatchRetry || d.RequestID != req.ID || d.Head != req.Head || d.Params != want || d.Action != ActionRun || d.ClearRequest || !req.Params.Fresh {
		t.Fatalf("handoff replaced by watch or lost request: %+v", d)
	}
	in.Paused = true
	if d := Decide(in); d.Trigger != TriggerBatchRetry || d.Action != ActionWait || d.ClearRequest || d.Reason != ReasonPaused {
		t.Fatalf("paused batch discarded: %+v", d)
	}
	in.Paused = false
	for _, tc := range []struct {
		name   string
		change func(*Input)
	}{
		{"another request", func(i *Input) { i.Attempts[1].RequestID = "old" }},
		{"another head", func(i *Input) { i.Attempts[1].Head = "old" }},
		{"another trigger", func(i *Input) { i.Attempts[1].Trigger = TriggerManual }},
		{"later finish", func(i *Input) { i.LastFinishedID = "later" }},
		{"ordinary interruption", func(i *Input) { i.Attempts[1].ErrorClass = "" }},
		{"completed", func(i *Input) { i.Attempts[1].Outcome = state.OutcomeSucceeded }},
		{"different account", func(i *Input) { i.Me = "another" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			other := in
			other.Attempts = append([]AttemptSummary(nil), in.Attempts...)
			tc.change(&other)
			if d := Decide(other); !d.ClearRequest || d.Trigger == TriggerBatchRetry && d.Action == ActionRun {
				t.Fatalf("resumed unrelated batch: %+v", d)
			}
		})
	}
}

func TestBatchFailurePreservesWatchBudget(t *testing.T) {
	for retry := -1; retry <= MaxRetries; retry++ {
		in := baseInput()
		prior := AttemptSummary{ID: "prior", Head: "abc123", Trigger: TriggerWatch, Retry: retry, Outcome: state.OutcomeFailed, ErrorClass: ErrClassGitHubTransient, FinishedAt: in.Now.Add(-20 * time.Second)}
		if retry < 0 {
			prior.Trigger = TriggerManual
			prior.Retry = 0
		}
		in.Attempts = []AttemptSummary{prior, {ID: "batch", RequestID: "req", Head: "ABC123", Trigger: TriggerBatchRetry, Outcome: state.OutcomeFailed, ErrorClass: ErrClassGitHubTransient, FinishedAt: in.Now}}
		in.LastFinishedID = "batch"
		in.Request = &state.Request{ID: "req", Via: string(TriggerBatchRetry), BatchAttemptID: prior.ID, BatchAccount: in.Me, Head: prior.Head}
		for _, clear := range []bool{true, false} {
			d := Decide(in)
			if d.ClearRequest != clear {
				t.Fatal(d)
			}
			if retry < 0 || retry == MaxRetries {
				if d.Action != ActionIdle || d.Reason != ReasonFailed {
					t.Fatalf("retry=%d: %+v", retry, d)
				}
			} else {
				due := prior.FinishedAt.Add(Backoff(retry + 1))
				if d.Action != ActionWait || d.Reason != ReasonRetryBackoff || d.Retry != retry+1 || !d.At.Equal(due) {
					t.Fatalf("retry=%d want due %v: %+v", retry, due, d)
				}
				ready := in
				ready.Now = due
				if d := Decide(ready); d.Action != ActionRun || d.Trigger != TriggerWatch || d.Retry != retry+1 || d.RequestID != "" {
					t.Fatalf("retry=%d: %+v", retry, d)
				}
			}
			in.Request = nil
		}
	}
}

func TestBatchTerminalEvidence(t *testing.T) {
	for _, tc := range []struct {
		trigger       Trigger
		outcome, want string
	}{{TriggerWatch, state.OutcomeInterrupted, "prior"}, {TriggerWatch, state.OutcomeFailed, "prior"}, {TriggerManual, state.OutcomeInterrupted, "prior"}, {TriggerManual, state.OutcomeFailed, "batch"}} {
		in := baseInput()
		in.Attempts = []AttemptSummary{{ID: "prior", Head: in.Pull.HeadSHA, Trigger: tc.trigger, Retry: MaxRetries, Outcome: state.OutcomeFailed, ErrorClass: ErrClassGitHubTransient}, {ID: "batch", Head: in.Pull.HeadSHA, Trigger: TriggerBatchRetry, Outcome: tc.outcome, ErrorClass: ErrClassGitHubTransient}}
		if d := Decide(in); d.Reason != ReasonFailed || d.FailedAttemptID != tc.want {
			t.Fatalf("%+v: %+v", tc, d)
		}
	}
}

func TestIncompleteRetryableErrorClassificationAndBreakerIsolation(t *testing.T) {
	truncErr := &review.IncompleteRetryableError{
		FailedAgents: []string{"reviewer-d2"},
		Cause:        errors.New("reviewer reached turn limit"),
	}
	if got := ClassifyError(truncErr); got != ErrClassIncompleteRetry {
		t.Fatalf("ClassifyError(turn limit) = %q, want %q", got, ErrClassIncompleteRetry)
	}
	if !Transient(ErrClassIncompleteRetry) {
		t.Fatal("ErrClassIncompleteRetry must be transient so analyzeSequence retries it")
	}
	if TripsBreaker(ErrClassIncompleteRetry) {
		t.Fatal("ErrClassIncompleteRetry must not trip the shared endpoint breaker")
	}
	b := NewBreaker()
	now := time.Now()
	for range 5 {
		b.Record(ErrClassIncompleteRetry, now)
	}
	if b.open {
		t.Fatal("task-level incomplete retries must not open the endpoint circuit breaker")
	}

	rejectedErr := &review.IncompleteRetryableError{
		FailedAgents: []string{"reviewer-d1"},
		Cause:        &llm.HTTPError{StatusCode: 400},
	}
	if got := ClassifyError(rejectedErr); got != ErrClassProviderRejected {
		t.Fatalf("ClassifyError(HTTP 400 incomplete) = %q, want %q", got, ErrClassProviderRejected)
	}
}
