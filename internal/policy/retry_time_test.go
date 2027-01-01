package policy

import (
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/state"
)

func TestScopedRetryCombinesHistoryAndCostFloor(t *testing.T) {
	for _, trigger := range []Trigger{TriggerWatch, TriggerManual, TriggerBatchRetry} {
		t.Run(string(trigger), func(t *testing.T) {
			in := baseInput()
			in.Settings.JobTimeout = time.Hour
			in.Settings.MaxRetries, in.Settings.MaxRetriesSet = 3, true
			if trigger != TriggerWatch {
				in.Request = &state.Request{ID: "req", Via: string(trigger), Head: in.Pull.HeadSHA, BatchAccount: in.Me, BatchAttemptID: "old"}
			}
			fail := func(model string, retry int, until time.Time) AttemptSummary {
				return AttemptSummary{
					ID: model, Head: in.Pull.HeadSHA, RequestID: "req", Trigger: trigger, Retry: retry,
					Model: model, Outcome: state.OutcomeFailed, ErrorClass: ErrClassProviderTransient,
					FinishedAt: in.Now, RetryNotBefore: until,
					RetryScope: &state.RetryScope{Kind: "endpoint", Endpoints: []state.EndpointRetryDeadline{{Model: model, NotBefore: until}}},
				}
			}
			a := fail("p/a", 0, in.Now.Add(12*time.Minute))
			b := fail("p/b", 1, in.Now.Add(8*time.Minute))
			in.Attempts, in.LastFinishedID = []AttemptSummary{a, b}, b.ID
			in.TargetCandidates = []string{a.Model, b.Model}
			if d := Decide(in); d.Reason != ReasonRetryBackoff || !d.At.Equal(b.RetryNotBefore) || d.Retry != 2 {
				t.Errorf("split deadlines = %+v, want B after 8m", d)
			}
			in.TargetCandidates = []string{"p/c"}
			if d := Decide(in); d.Action != ActionRun || d.Retry != 2 {
				t.Errorf("healthy C = %+v, want immediate retry 2", d)
			}
			in.Attempts[1].StartedAt = in.Now.Add(-36 * time.Minute)
			if d := Decide(in); d.Reason != ReasonRetryBackoff || !d.At.Equal(in.Now.Add(6*time.Minute)) || d.RetryTimeLimit != 54*time.Minute {
				t.Errorf("costly failure on B = %+v, want PR delay 6m and remaining 54m", d)
			}
			in.Attempts[1].RetryScope = &state.RetryScope{Kind: "shared", PRNotBefore: in.Now.Add(15 * time.Minute)}
			if d := Decide(in); d.Reason != ReasonRetryBackoff || !d.At.Equal(in.Now.Add(15*time.Minute)) {
				t.Errorf("shared floor = %+v, want 15m", d)
			}
		})
	}
}

func TestReviewRetriesSpendOneHeadBudget(t *testing.T) {
	in := baseInput()
	in.Settings.JobTimeout = 90 * time.Minute
	add := func(id, head string, elapsed time.Duration, retry int) {
		in.Attempts = append(in.Attempts, AttemptSummary{
			ID: id, Trigger: TriggerWatch, Head: head, Retry: retry,
			StartedAt: in.Now.Add(-elapsed), FinishedAt: in.Now,
			ErrorClass: ErrClassIncompleteRetry, Outcome: state.OutcomeFailed,
		})
	}
	add("older", "previous", 90*time.Minute, 0)
	add("one", "ABC123", 78*time.Minute, 0)
	if d := Decide(in); d.Reason != ReasonRetryBackoff || !d.At.Equal(in.Now.Add(13*time.Minute)) {
		t.Fatalf("slow failure backoff: %+v", d)
	}
	in.Now = in.Now.Add(14 * time.Minute)
	if d := Decide(in); d.Action != ActionRun || d.Retry != 1 || d.RetryTimeLimit != 57*time.Minute {
		t.Fatalf("retry remaining: %+v", d)
	}
	in.Now = in.Now.Add(57 * time.Minute)
	add("two", "abc123", 57*time.Minute, 1)
	if d := Decide(in); d.Action != ActionIdle || d.Reason != ReasonFailed || d.FailedAttemptID != "two" {
		t.Fatalf("elapsed budget: %+v", d)
	}
	in.Request = &state.Request{ID: "fresh", RequestedAt: in.Now}
	if d := Decide(in); d.Action != ActionRun || d.Trigger != TriggerManual || d.RetryTimeLimit != 0 {
		t.Fatalf("fresh manual request blocked: %+v", d)
	}
	in.Request = nil
	in.Pull.HeadSHA = "new"
	if d := Decide(in); d.Action != ActionRun || d.Retry != 0 || d.RetryTimeLimit != 0 {
		t.Fatalf("new head inherits budget: %+v", d)
	}
}

func TestManualRetryDoesNotResetAllowanceOrChargeHolds(t *testing.T) {
	in := baseInput()
	in.Settings.JobTimeout = time.Hour
	in.Request = &state.Request{ID: "request", RequestedAt: testNow.Add(-6 * time.Hour)}
	in.Attempts = []AttemptSummary{
		{ID: "unknown", RequestID: "request", Trigger: TriggerManual, Head: "abc123", Outcome: state.OutcomeFailed, FinishedAt: testNow},
		{ID: "a", RequestID: "request", Trigger: TriggerManual, Head: "abc123", Outcome: state.OutcomeInterrupted, StartedAt: testNow.Add(-4 * time.Hour), FinishedAt: testNow.Add(-3 * time.Hour)},
		{ID: "b", RequestID: "request", Trigger: TriggerManual, Head: "abc123", Outcome: state.OutcomeFailed, ErrorClass: ErrClassProviderTransient, StartedAt: testNow.Add(-40 * time.Minute), FinishedAt: testNow.Add(-20 * time.Minute)},
	}
	if d := Decide(in); d.Action != ActionRun || d.RetryTimeLimit != 10*time.Minute || d.Trigger != TriggerManual {
		t.Fatalf("manual remaining: %+v", d)
	}
	in.Attempts[2].StartedAt = testNow.Add(-50 * time.Minute)
	if d := Decide(in); !d.ClearRequest || d.Action != ActionIdle || d.Reason != ReasonFailed {
		t.Fatalf("exhausted manual retry: %+v", d)
	}
	in.Request = nil
	if d := Decide(in); d.Action != ActionIdle || d.Reason != ReasonFailed {
		t.Fatalf("watch restarted exhausted manual request: %+v", d)
	}
	in.Request = &state.Request{ID: "request", RequestedAt: testNow.Add(-6 * time.Hour)}
	in.Attempts[2].Outcome = state.OutcomeInterrupted
	if d := Decide(in); !d.ClearRequest || d.Action != ActionIdle || d.Reason != ReasonFailed {
		t.Fatalf("restart reset exhausted manual request: %+v", d)
	}
}

func TestInterruptedBudgetEvidenceAndHistoricalLimits(t *testing.T) {
	for _, trigger := range []Trigger{TriggerWatch, TriggerManual} {
		in := baseInput()
		in.Settings.JobTimeout = 8 * time.Minute
		if trigger == TriggerManual {
			in.Request = &state.Request{ID: "request", RequestedAt: testNow.Add(-3 * time.Hour)}
		}
		in.Attempts = []AttemptSummary{
			{ID: "failure", Head: "abc123", Trigger: trigger, RequestID: "request", Outcome: state.OutcomeFailed, ErrorClass: ErrClassProviderTransient, StartedAt: testNow.Add(-2 * time.Hour), FinishedAt: testNow.Add(-114 * time.Minute)},
			{ID: "interrupted", Head: "abc123", Trigger: trigger, RequestID: "request", Outcome: state.OutcomeInterrupted, StartedAt: testNow.Add(-time.Hour), FinishedAt: testNow, JobTimeout: 6 * time.Minute},
		}
		if d := Decide(in); d.Reason != ReasonFailed || d.FailedAttemptID != "failure" || d.ClearRequest != (trigger == TriggerManual) {
			t.Fatalf("wrong failure for %s: %+v", trigger, d)
		}
		in.Settings.JobTimeout = 10 * time.Minute
		if d := Decide(in); d.RetryTimeLimit != 3*time.Minute {
			t.Fatalf("downtime charged for %s: %+v", trigger, d)
		}
		in.Attempts[1].JobTimeout = 0
		if d := Decide(in); d.Reason != ReasonFailed {
			t.Fatalf("legacy fallback missing: %+v", d)
		}
		in.Attempts[0].Outcome = state.OutcomeInterrupted
		if d := Decide(in); d.Reason != ReasonFailed || d.FailedAttemptID != "" || d.InterruptedBudgetID != "interrupted" {
			t.Fatalf("interruptions misreported: %+v", d)
		}
	}
}

func TestLongBatchFailureDelaysPendingWatchRetry(t *testing.T) {
	in := baseInput()
	in.Settings.JobTimeout = 90 * time.Minute
	in.Attempts = []AttemptSummary{
		{ID: "watch", Trigger: TriggerWatch, Head: "abc123", Outcome: state.OutcomeFailed, ErrorClass: ErrClassProviderTransient, StartedAt: testNow.Add(-2 * time.Hour), FinishedAt: testNow.Add(-110 * time.Minute)},
		{ID: "batch", Trigger: TriggerBatchRetry, Head: "ABC123", Outcome: state.OutcomeFailed, ErrorClass: ErrClassProviderTransient, StartedAt: testNow.Add(-time.Hour), FinishedAt: testNow},
	}
	due := testNow.Add(10 * time.Minute)
	if d := Decide(in); d.Action != ActionWait || d.Reason != ReasonRetryBackoff || d.Retry != 1 || !d.At.Equal(due) || d.RetryTimeLimit != 65*time.Minute {
		t.Fatalf("long batch: %+v", d)
	}
	in.Request = &state.Request{ID: "fresh", Head: "abc123", RequestedAt: testNow}
	if d := Decide(in); d.Action != ActionRun || d.Trigger != TriggerManual || d.RetryTimeLimit != 0 {
		t.Fatalf("new manual request delayed: %+v", d)
	}
	in.Request = nil
	in.Now = due
	if d := Decide(in); d.Action != ActionRun || d.Trigger != TriggerWatch || d.Retry != 1 || d.RetryTimeLimit != 65*time.Minute {
		t.Fatalf("watch did not resume: %+v", d)
	}
	in.Now = testNow
	in.Attempts[1].StartedAt = testNow.Add(-29 * time.Minute)
	if d := Decide(in); d.Action != ActionRun || d.Retry != 1 {
		t.Fatalf("short batch changed original deadline: %+v", d)
	}
	in.Attempts[1].Outcome = state.OutcomeInterrupted
	in.Attempts[1].StartedAt = testNow.Add(-time.Hour)
	if d := Decide(in); d.Action != ActionRun || d.Retry != 1 {
		t.Fatalf("charged downtime as backoff: %+v", d)
	}
}

func TestExplicitReviewsDoNotRefillWatchTime(t *testing.T) {
	for _, trigger := range []Trigger{TriggerManual, TriggerBatchRetry} {
		t.Run(string(trigger), func(t *testing.T) {
			in := baseInput()
			in.Settings.JobTimeout = 90 * time.Minute
			in.LastFinishedID = "explicit"
			in.Attempts = []AttemptSummary{
				{ID: "watch", Head: "abc123", Trigger: TriggerWatch, Outcome: state.OutcomeFailed, ErrorClass: ErrClassProviderTransient, StartedAt: testNow.Add(-4 * time.Hour), FinishedAt: testNow.Add(-4*time.Hour + 10*time.Minute)},
				{ID: "explicit", Head: "ABC123", Trigger: trigger, RequestID: "prior", Outcome: state.OutcomeFailed, ErrorClass: ErrClassProviderTransient, StartedAt: testNow.Add(-3 * time.Hour), FinishedAt: testNow.Add(-100 * time.Minute)},
			}
			// 10m watch + 80m explicitly requested work. Only the failed
			// watch attempt advances the automatic retry ordinal.
			if d := Decide(in); d.Action != ActionRun || d.Trigger != TriggerWatch || d.Retry != 1 || d.RetryTimeLimit != 45*time.Minute {
				t.Fatalf("watch should receive only the head remainder: %+v", d)
			}
			latest := AttemptSummary{
				ID: "latest", Head: "abc123", Trigger: trigger, RequestID: "next",
				Outcome: state.OutcomeFailed, ErrorClass: ErrClassProviderTransient,
				StartedAt: testNow.Add(-80 * time.Minute), FinishedAt: testNow.Add(-25 * time.Minute),
			}
			if trigger == TriggerManual {
				latest.RequestID, latest.Retry = "prior", 1
			}
			in.Attempts = append(in.Attempts, latest)
			in.LastFinishedID = latest.ID
			if trigger == TriggerManual {
				in.Request = &state.Request{ID: latest.RequestID, Head: in.Pull.HeadSHA}
				if d := Decide(in); !d.ClearRequest || d.Reason != ReasonFailed {
					t.Fatalf("manual allowance not exhausted: %+v", d)
				}
				in.Request = nil
			}
			if d := Decide(in); d.Action != ActionIdle || d.Reason != ReasonFailed || d.FailedAttemptID != "latest" {
				t.Fatalf("exhausted head restarted automatically: %+v", d)
			}
			in.Request = &state.Request{ID: "fresh", Head: in.Pull.HeadSHA, RequestedAt: testNow}
			if trigger == TriggerBatchRetry {
				in.Request.Via = string(trigger)
				in.Request.BatchAccount = in.Me
				in.Request.BatchAttemptID = in.LastFinishedID
			}
			if d := Decide(in); d.Action != ActionRun || d.Trigger != trigger || d.RetryTimeLimit != 0 || d.Retry != 0 {
				t.Fatalf("explicit retry blocked by watch budget: %+v", d)
			}
		})
	}
}

func TestInterruptedRetriesChargeAtMostTheirActualDeadlines(t *testing.T) {
	in := baseInput()
	in.Settings.JobTimeout = 45 * time.Minute
	in.Attempts = []AttemptSummary{
		{ID: "first", Trigger: TriggerWatch, Head: in.Pull.HeadSHA, Outcome: state.OutcomeInterrupted, JobTimeout: 45 * time.Minute, StartedAt: testNow.Add(-4 * 24 * time.Hour), FinishedAt: testNow.Add(-2 * 24 * time.Hour)},
	}
	const remaining = 22*time.Minute + 30*time.Second
	if d := Decide(in); d.Action != ActionRun || d.RetryTimeLimit != remaining {
		t.Fatalf("first restart: %+v", d)
	}
	in.Attempts = append(in.Attempts, AttemptSummary{ID: "second", Trigger: TriggerWatch, Head: in.Pull.HeadSHA, Outcome: state.OutcomeInterrupted, JobTimeout: remaining, StartedAt: testNow.Add(-2 * 24 * time.Hour), FinishedAt: testNow})
	if d := Decide(in); d.Action != ActionIdle || d.Reason != ReasonFailed || d.InterruptedBudgetID != "second" {
		t.Fatalf("repeated crash reset the allowance: %+v", d)
	}
	// When a shutdown was journaled before downtime, only execution counts.
	in.Attempts[1].FinishedAt = in.Attempts[1].StartedAt.Add(time.Minute)
	if d := Decide(in); d.Action != ActionRun || d.RetryTimeLimit != remaining-time.Minute {
		t.Fatalf("charged a known idle interval: %+v", d)
	}
}

func TestRepeatedAuthenticationFailuresBackOffPerEndpoint(t *testing.T) {
	b := NewBreakerSet()
	auth := &llm.HTTPError{StatusCode: 401}
	at := testNow
	for _, m := range []int{2, 4, 8, 16, 16} {
		b.RecordError("model", auth, ErrClassProviderRejected, at)
		b.RecordError("model", auth, ErrClassProviderRejected, at.Add(time.Second))
		until := at.Add(time.Duration(m) * time.Minute)
		if got := b.OpenUntil("model", at); !got.Equal(until) || !b.IsHealthy("other", at) {
			t.Fatalf("open until %v want %v", got, until)
		}
		at = until
	}
	at = at.Add(time.Hour)
	b.RecordError("model", auth, ErrClassProviderRejected, at)
	if !b.OpenUntil("model", at).Equal(at.Add(DefaultAuthCooldown)) {
		t.Fatal("stale auth streak")
	}
	b.Record("model", "", at)
	b.RecordError("model", auth, ErrClassProviderRejected, at)
	if !b.OpenUntil("model", at).Equal(at.Add(DefaultAuthCooldown)) {
		t.Fatal("success did not reset auth streak")
	}
}
