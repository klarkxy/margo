package policy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/gitx"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

var testNow = time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

func baseInput() Input {
	return Input{
		Now: testNow,
		Settings: store.WatchSettings{
			Interval: 5 * time.Minute, Who: "all", Authors: []string{"OWNER", "MEMBER"},
			Debounce: 5 * time.Minute, WaitForChecks: false, PerHour: 3, PerDay: 20,
		},
		AutoPost: true,
		Me:       "bot",
		Repo:     RepoScope{Watched: true},
		Pull: &Observation{
			State: "open", Author: "alice", AuthorAssociation: "OWNER",
			HeadSHA: "abc123", HeadSeenAt: testNow.Add(-time.Hour),
		},
	}
}

func TestDecideBaseReady(t *testing.T) {
	d := Decide(baseInput())
	if d.Action != ActionRun || d.Reason != ReasonReady || d.Trigger != TriggerWatch || d.Head != "abc123" || d.Retry != 0 {
		t.Fatalf("decision %#v", d)
	}
	if !d.Tracked || !d.Eligible {
		t.Fatalf("tracked/eligible %v %v", d.Tracked, d.Eligible)
	}
}

func decideCase(t *testing.T, mutate func(*Input)) Decision {
	t.Helper()
	in := baseInput()
	mutate(&in)
	return Decide(in)
}

func TestDecideClosedBeatsEverything(t *testing.T) {
	d := decideCase(t, func(in *Input) {
		in.Pull.State = "closed"
		in.Repo.Blocked = true
		in.Request = &state.Request{RequestedAt: testNow.Add(-time.Minute)}
	})
	if d.Action != ActionIdle || d.Reason != ReasonClosed || d.Stop != StopAll {
		t.Fatalf("decision %#v", d)
	}
	if !d.ClearRequest {
		t.Fatal("ClearRequest missing")
	}
}

func TestDecideBlockedBeatsManual(t *testing.T) {
	d := decideCase(t, func(in *Input) {
		in.Repo.Blocked = true
		in.Request = &state.Request{RequestedAt: testNow.Add(-time.Minute)}
	})
	if d.Action != ActionWait || d.Reason != ReasonAccessBlocked {
		t.Fatalf("decision %#v", d)
	}
}

func TestDecideHeld(t *testing.T) {
	d := decideCase(t, func(in *Input) { in.Repo.Hold = true })
	if d.Action != ActionWait || d.Reason != ReasonHeld {
		t.Fatalf("decision %#v", d)
	}
}

func TestDecideManualFirstRun(t *testing.T) {
	d := decideCase(t, func(in *Input) {
		in.Request = &state.Request{RequestedAt: testNow.Add(-time.Minute), Params: state.ReviewParams{Model: "m"}}
		in.Repo.Watched = false
		in.Paused = true
		in.BreakerOpenUntil = testNow.Add(time.Hour)
		in.WatchStarts = []time.Time{testNow.Add(-time.Minute), testNow.Add(-2 * time.Minute), testNow.Add(-3 * time.Minute)}
	})
	if d.Action != ActionRun || d.Reason != ReasonManualRequest || d.Trigger != TriggerManual {
		t.Fatalf("manual must bypass watched/paused/breaker/quota: %#v", d)
	}
	if d.Retry != 0 || d.Head != "abc123" || d.Params.Model != "m" {
		t.Fatalf("decision %#v", d)
	}
}

func TestDecideManualWithoutObservation(t *testing.T) {
	d := decideCase(t, func(in *Input) {
		in.Pull = nil
		in.Request = &state.Request{RequestedAt: testNow.Add(-time.Minute)}
	})
	if d.Action != ActionRun || d.Reason != ReasonManualRequest || d.Head != "" {
		t.Fatalf("decision %#v", d)
	}
	if d.Tracked || d.Eligible {
		t.Fatal("tracked/eligible set without observation")
	}
}

func TestDecideManualTerminalFallsThroughToWatch(t *testing.T) {
	d := decideCase(t, func(in *Input) {
		in.Request = &state.Request{RequestedAt: testNow.Add(-time.Hour)}
		in.Attempts = []AttemptSummary{
			{Trigger: TriggerManual, Head: "abc123", Outcome: state.OutcomeSucceeded, StartedAt: testNow.Add(-30 * time.Minute), FinishedAt: testNow.Add(-29 * time.Minute)},
		}
	})
	if !d.ClearRequest {
		t.Fatal("ClearRequest missing")
	}
	if d.Action != ActionIdle || d.Reason != ReasonAlreadyReviewed {
		t.Fatalf("decision %#v", d)
	}
}

func TestDecideManualTerminalWithoutObservation(t *testing.T) {
	d := decideCase(t, func(in *Input) {
		in.Pull = nil
		in.Request = &state.Request{RequestedAt: testNow.Add(-time.Hour)}
		in.Attempts = []AttemptSummary{
			{Trigger: TriggerManual, Outcome: state.OutcomeFailed, ErrorClass: ErrClassInternal, StartedAt: testNow.Add(-30 * time.Minute), FinishedAt: testNow.Add(-29 * time.Minute)},
		}
	})
	if !d.ClearRequest || d.Action != ActionIdle || d.Reason != ReasonNotWatched {
		t.Fatalf("decision %#v", d)
	}
}

func TestDecideManualAttemptsBeforeRequestIgnored(t *testing.T) {
	d := decideCase(t, func(in *Input) {
		in.Request = &state.Request{RequestedAt: testNow.Add(-time.Minute)}
		in.Attempts = []AttemptSummary{
			{Trigger: TriggerManual, Outcome: state.OutcomeSucceeded, StartedAt: testNow.Add(-30 * time.Minute), FinishedAt: testNow.Add(-29 * time.Minute)},
		}
	})
	if d.Action != ActionRun || d.Reason != ReasonManualRequest || d.ClearRequest {
		t.Fatalf("decision %#v", d)
	}
}

func TestDecideManualRetryBackoffAndDue(t *testing.T) {
	finished := testNow.Add(-30 * time.Second)
	setup := func(in *Input) {
		in.Request = &state.Request{RequestedAt: testNow.Add(-time.Hour)}
		in.Attempts = []AttemptSummary{
			{Trigger: TriggerManual, Head: "abc123", Outcome: state.OutcomeFailed, ErrorClass: ErrClassProviderTransient, Retry: 0, StartedAt: testNow.Add(-time.Minute), FinishedAt: finished},
		}
	}
	d := decideCase(t, setup)
	if d.Action != ActionWait || d.Reason != ReasonRetryBackoff || d.Trigger != TriggerManual {
		t.Fatalf("decision %#v", d)
	}
	if !d.At.Equal(finished.Add(Backoff(1))) {
		t.Fatalf("at %v want %v", d.At, finished.Add(Backoff(1)))
	}
	d = decideCase(t, func(in *Input) {
		setup(in)
		in.Attempts[0].FinishedAt = testNow.Add(-2 * time.Minute)
	})
	if d.Action != ActionRun || d.Reason != ReasonManualRequest || d.Retry != 1 || d.Trigger != TriggerManual {
		t.Fatalf("due retry: %#v", d)
	}
}

func TestDecideManualRetryExhaustedIsTerminal(t *testing.T) {
	d := decideCase(t, func(in *Input) {
		in.Request = &state.Request{RequestedAt: testNow.Add(-time.Hour)}
		in.Attempts = []AttemptSummary{
			{Trigger: TriggerManual, Head: "zzz", Outcome: state.OutcomeFailed, ErrorClass: ErrClassProviderTransient, Retry: MaxRetries, StartedAt: testNow.Add(-30 * time.Minute), FinishedAt: testNow.Add(-29 * time.Minute)},
		}
	})
	if !d.ClearRequest {
		t.Fatal("exhausted retry must be terminal")
	}
}

func TestDecideNotWatched(t *testing.T) {
	d := decideCase(t, func(in *Input) { in.Repo.Watched = false })
	if d.Action != ActionIdle || d.Reason != ReasonNotWatched || d.Stop != StopWatch {
		t.Fatalf("decision %#v", d)
	}
}

func TestDecideIdentityUnknown(t *testing.T) {
	d := decideCase(t, func(in *Input) {
		in.Settings.Who = "mine"
		in.Me = ""
	})
	if d.Action != ActionWait || d.Reason != ReasonIdentityUnknown {
		t.Fatalf("decision %#v", d)
	}
}

func TestDecideWhoRules(t *testing.T) {
	d := decideCase(t, func(in *Input) { in.Settings.Who = "mine" })
	if d.Reason != ReasonNoRuleMatched || d.Stop != StopWatch {
		t.Fatalf("mine mismatch %#v", d)
	}
	d = decideCase(t, func(in *Input) {
		in.Settings.Who = "mine"
		in.Pull.Author = "BOT"
	})
	if d.Action != ActionRun {
		t.Fatalf("mine match %#v", d)
	}
	d = decideCase(t, func(in *Input) {
		in.Settings.Who = "requested"
		in.Pull.ReviewersKnown = true
		in.Pull.RequestedReviewers = []string{"someone", "Bot"}
	})
	if d.Action != ActionRun {
		t.Fatalf("requested match %#v", d)
	}
	d = decideCase(t, func(in *Input) {
		in.Settings.Who = "requested"
		in.Pull.ReviewersKnown = true
	})
	if d.Reason != ReasonNoRuleMatched {
		t.Fatalf("requested mismatch %#v", d)
	}
	d = decideCase(t, func(in *Input) {
		in.Settings.Who = "requested"
		in.Pull.ReviewersKnown = true
		in.Doc.Tracked = true
		in.Doc.HasPostedDraft = true
	})
	if d.Action != ActionRun {
		t.Fatalf("requested exception %#v", d)
	}
	d = decideCase(t, func(in *Input) {
		in.Settings.Who = "requested"
		in.Pull.ReviewersKnown = true
		in.Doc.Tracked = true
	})
	if d.Reason != ReasonNoRuleMatched {
		t.Fatalf("exception without posted draft %#v", d)
	}
}

func TestDecideTrackedField(t *testing.T) {
	d := decideCase(t, func(in *Input) {
		in.Settings.Who = "requested"
		in.Pull.ReviewersKnown = true
		in.Doc.Tracked = true
	})
	if !d.Tracked {
		t.Fatal("tracked lost")
	}
	if d.Eligible {
		t.Fatal("eligible without who match")
	}
}

func TestDecideEligibilityOrder(t *testing.T) {
	d := decideCase(t, func(in *Input) {
		in.Pull.Draft = true
	})
	if d.Reason != ReasonDraftPR {
		t.Fatalf("order draft %#v", d)
	}
	d = decideCase(t, func(in *Input) {
		in.Pull.Draft = true
		in.Pull.AuthorAssociation = "NONE"
	})
	if d.Reason != ReasonNoRuleMatched {
		t.Fatalf("unmatched rule beats draft %#v", d)
	}
	d = decideCase(t, func(in *Input) {
		in.Pull.AuthorAssociation = "NONE"
		in.Pull.Locked = true
	})
	if d.Reason != ReasonNoRuleMatched {
		t.Fatalf("order author %#v", d)
	}
	d = decideCase(t, func(in *Input) {
		in.Pull.Locked = true
	})
	if d.Reason != ReasonLockedNoAccess {
		t.Fatalf("locked %#v", d)
	}
	d = decideCase(t, func(in *Input) {
		in.Pull.Locked = true
		in.Repo.WriteReview = true
	})
	if d.Action != ActionRun {
		t.Fatalf("locked with access %#v", d)
	}
	d = decideCase(t, func(in *Input) {
		in.Pull.AuthorAssociation = "owner"
	})
	if d.Action != ActionRun {
		t.Fatalf("author case %#v", d)
	}
}

func TestDecideAlreadyReviewed(t *testing.T) {
	d := decideCase(t, func(in *Input) {
		in.Doc.ReviewedHeads = map[string]bool{"abc123": true}
		in.Pull.HeadSHA = "ABC123"
	})
	if d.Reason != ReasonAlreadyReviewed {
		t.Fatalf("doc head %#v", d)
	}
	d = decideCase(t, func(in *Input) {
		in.Attempts = []AttemptSummary{
			{Trigger: TriggerManual, Head: "ABC123", Outcome: state.OutcomeSucceeded, StartedAt: testNow.Add(-time.Minute), FinishedAt: testNow.Add(-time.Minute)},
		}
	})
	if d.Reason != ReasonAlreadyReviewed {
		t.Fatalf("succeeded head %#v", d)
	}
	d = decideCase(t, func(in *Input) {
		in.Attempts = []AttemptSummary{
			{Trigger: TriggerWatch, Head: "other", Outcome: state.OutcomeSucceeded, StartedAt: testNow.Add(-time.Minute), FinishedAt: testNow.Add(-time.Minute)},
		}
	})
	if d.Action != ActionRun {
		t.Fatalf("other head %#v", d)
	}
}

func TestDecideFailedTerminal(t *testing.T) {
	for name, outcome := range map[string]struct {
		outcome string
		class   ErrorClass
		retry   int
	}{
		"non-transient": {state.OutcomeFailed, ErrClassInternal, 0},
		"timed out":     {state.OutcomeTimedOut, ErrClassTimeout, 0},
		"exhausted":     {state.OutcomeFailed, ErrClassProviderTransient, MaxRetries},
	} {
		d := decideCase(t, func(in *Input) {
			in.Attempts = []AttemptSummary{
				{Trigger: TriggerWatch, Head: "abc123", Outcome: outcome.outcome, ErrorClass: outcome.class, Retry: outcome.retry, StartedAt: testNow.Add(-time.Minute), FinishedAt: testNow.Add(-time.Minute)},
			}
		})
		if d.Action != ActionIdle || d.Reason != ReasonFailed {
			t.Fatalf("%s: %#v", name, d)
		}
	}
}

func TestDecideStoppedSupersededInterruptedRunAgain(t *testing.T) {
	for _, outcome := range []string{state.OutcomeStopped, state.OutcomeSuperseded, state.OutcomeInterrupted} {
		d := decideCase(t, func(in *Input) {
			in.Attempts = []AttemptSummary{
				{Trigger: TriggerWatch, Head: "abc123", Outcome: outcome, StartedAt: testNow.Add(-time.Minute), FinishedAt: testNow.Add(-time.Minute)},
			}
		})
		if d.Action != ActionRun || d.Retry != 0 {
			t.Fatalf("%s: %#v", outcome, d)
		}
	}
}

func TestDecideWatchRetry(t *testing.T) {
	finished := testNow.Add(-90 * time.Second)
	setup := func(in *Input) {
		in.Attempts = []AttemptSummary{
			{Trigger: TriggerWatch, Head: "abc123", Outcome: state.OutcomeFailed, ErrorClass: ErrClassGitHubTransient, Retry: 1, StartedAt: finished.Add(-time.Minute), FinishedAt: finished},
		}
	}
	d := decideCase(t, setup)
	if d.Action != ActionWait || d.Reason != ReasonRetryBackoff || !d.At.Equal(finished.Add(2*time.Minute)) {
		t.Fatalf("backoff %#v at %v", d, d.At)
	}
	d = decideCase(t, func(in *Input) {
		setup(in)
		in.Attempts[0].FinishedAt = testNow.Add(-3 * time.Minute)
		in.Pull.HeadSeenAt = testNow
		in.Settings.WaitForChecks = true
		in.Checks = &Checks{State: gh.ChecksPending}
	})
	if d.Action != ActionRun || d.Retry != 2 || d.Reason != ReasonReady {
		t.Fatalf("due retry %#v", d)
	}
}

func TestDecideDebounce(t *testing.T) {
	seen := testNow.Add(-time.Minute)
	d := decideCase(t, func(in *Input) { in.Pull.HeadSeenAt = seen })
	if d.Action != ActionWait || d.Reason != ReasonDebounce || !d.At.Equal(seen.Add(5*time.Minute)) {
		t.Fatalf("debounce %#v", d)
	}
}

func TestDecideChecksGating(t *testing.T) {
	waitChecks := func(in *Input) { in.Settings.WaitForChecks = true }
	d := decideCase(t, func(in *Input) { waitChecks(in) })
	if d.Action != ActionWait || d.Reason != ReasonChecksUnknown || !d.NeedChecks {
		t.Fatalf("unknown %#v", d)
	}
	d = decideCase(t, func(in *Input) {
		waitChecks(in)
		in.Checks = &Checks{Failed: true, State: gh.ChecksPending}
	})
	if d.Action != ActionWait || d.Reason != ReasonChecksUnknown {
		t.Fatalf("api failure %#v", d)
	}
	d = decideCase(t, func(in *Input) {
		waitChecks(in)
		in.Checks = &Checks{State: gh.ChecksFailed}
	})
	if d.Action != ActionWait || d.Reason != ReasonChecksFailed || !d.NeedChecks {
		t.Fatalf("failed %#v", d)
	}
	d = decideCase(t, func(in *Input) {
		waitChecks(in)
		in.Checks = &Checks{State: gh.ChecksPending}
		in.Pull.HeadSeenAt = testNow.Add(-10 * time.Minute)
	})
	if d.Action != ActionWait || d.Reason != ReasonChecksPending || !d.NeedChecks {
		t.Fatalf("pending %#v", d)
	}
	want := testNow.Add(5 * time.Minute)
	if !d.At.Equal(want) {
		t.Fatalf("at %v want %v", d.At, want)
	}
	d = decideCase(t, func(in *Input) {
		waitChecks(in)
		in.Checks = &Checks{State: gh.ChecksPending}
		in.Pull.HeadSeenAt = testNow.Add(-29 * time.Minute)
	})
	if !d.At.Equal(testNow.Add(time.Minute)) {
		t.Fatalf("at %v want seen+30m", d.At)
	}
	d = decideCase(t, func(in *Input) {
		waitChecks(in)
		in.Checks = &Checks{State: gh.ChecksPending}
		in.Pull.HeadSeenAt = testNow.Add(-31 * time.Minute)
	})
	if d.Action != ActionRun {
		t.Fatalf("expired pending %#v", d)
	}
	for _, st := range []gh.ChecksState{gh.ChecksPassed, gh.ChecksNone} {
		d = decideCase(t, func(in *Input) {
			waitChecks(in)
			in.Checks = &Checks{State: st}
		})
		if d.Action != ActionRun {
			t.Fatalf("%v: %#v", st, d)
		}
	}
}

func TestDecidePaused(t *testing.T) {
	d := decideCase(t, func(in *Input) { in.Paused = true })
	if d.Action != ActionWait || d.Reason != ReasonPaused {
		t.Fatalf("paused %#v", d)
	}
}

func TestDecideBreaker(t *testing.T) {
	until := testNow.Add(time.Minute)
	d := decideCase(t, func(in *Input) { in.BreakerOpenUntil = until })
	if d.Action != ActionWait || d.Reason != ReasonBreakerOpen || !d.At.Equal(until) {
		t.Fatalf("breaker %#v", d)
	}
	d = decideCase(t, func(in *Input) { in.BreakerOpenUntil = testNow.Add(-time.Second) })
	if d.Action != ActionRun {
		t.Fatalf("closed breaker %#v", d)
	}
}

func TestDecideQuota(t *testing.T) {
	hour1 := testNow.Add(-30 * time.Minute)
	d := decideCase(t, func(in *Input) {
		in.WatchStarts = []time.Time{hour1, testNow.Add(-20 * time.Minute), testNow.Add(-10 * time.Minute)}
	})
	if d.Action != ActionWait || d.Reason != ReasonQuotaHour || !d.At.Equal(hour1.Add(time.Hour)) {
		t.Fatalf("hour quota %#v at %v", d, d.At)
	}
	d = decideCase(t, func(in *Input) {
		var starts []time.Time
		for i := 0; i < 20; i++ {
			starts = append(starts, testNow.Add(-time.Duration(i+1)*time.Hour))
		}
		in.WatchStarts = starts
	})
	if d.Action != ActionWait || d.Reason != ReasonQuotaDay {
		t.Fatalf("day quota %#v", d)
	}
	if !d.At.Equal(testNow.Add(-20 * time.Hour).Add(24 * time.Hour)) {
		t.Fatalf("day at %v", d.At)
	}
	d = decideCase(t, func(in *Input) {
		in.WatchStarts = []time.Time{testNow.Add(-61 * time.Minute), testNow.Add(-62 * time.Minute), testNow.Add(-63 * time.Minute)}
	})
	if d.Action != ActionRun {
		t.Fatalf("expired starts %#v", d)
	}
	d = decideCase(t, func(in *Input) {
		in.Attempts = []AttemptSummary{
			{Trigger: TriggerWatch, Head: "abc123", Outcome: state.OutcomeFailed, ErrorClass: ErrClassProviderTransient, Retry: 0, StartedAt: testNow.Add(-3 * time.Minute), FinishedAt: testNow.Add(-2 * time.Minute)},
		}
		in.WatchStarts = []time.Time{hour1, testNow.Add(-20 * time.Minute), testNow.Add(-10 * time.Minute)}
	})
	if d.Reason != ReasonQuotaHour {
		t.Fatalf("retry quota %#v", d)
	}
}

func TestUnifiedPullNextAction(t *testing.T) {
	in := baseInput()
	in.Pull.HeadSeenAt = testNow
	in.Settings.WaitForChecks = true
	in.BreakerOpenUntil = testNow.Add(8 * time.Minute)
	in.Settings.PerHour, in.Settings.PerDay = 1, 3
	in.WatchStarts = []time.Time{testNow.Add(-10 * time.Minute), testNow.Add(-22 * time.Hour), testNow.Add(-30 * time.Minute)}
	in.TokenBudget.RepoLimit, in.TokenBudget.RepoUsed = 1, 1
	wantWait := func(reason Reason, at time.Time) {
		t.Helper()
		if d := Decide(in); d.Action != ActionWait || d.Reason != reason || !d.At.Equal(at) || d.NeedChecks {
			t.Fatalf("want %s until %v, got %+v", reason, at, d)
		}
	}
	in.Paused = true
	wantWait(ReasonPaused, time.Time{})
	in.Paused = false
	wantWait(ReasonTokenBudgetRepo, testNow.Add(12*time.Hour))
	in.TokenBudget.RepoUsed = 0
	wantWait(ReasonQuotaDay, testNow.Add(2*time.Hour))
	in.Settings.PerDay = 0
	wantWait(ReasonQuotaHour, testNow.Add(50*time.Minute))
	in.WatchStarts = nil
	wantWait(ReasonBreakerOpen, in.BreakerOpenUntil)
	in.Checks = &Checks{Failed: true, At: testNow, RetryNotBefore: testNow.Add(10 * time.Minute)}
	wantWait(ReasonChecksUnknown, in.Checks.RetryNotBefore)
	in.Attempts = []AttemptSummary{{Trigger: TriggerWatch, Head: in.Pull.HeadSHA, Outcome: state.OutcomeFailed, ErrorClass: ErrClassGitHubTransient, FinishedAt: testNow}}
	wantWait(ReasonBreakerOpen, in.BreakerOpenUntil)
	in.Now = in.BreakerOpenUntil
	if d := Decide(in); d.Action != ActionRun || d.Retry != 1 || d.Trigger != TriggerWatch {
		t.Fatalf("due retry %+v", d)
	}
}

func TestPendingChecksKeepObservationDeadline(t *testing.T) {
	in := baseInput()
	in.Settings.WaitForChecks = true
	in.Pull.HeadSeenAt = testNow.Add(-10 * time.Minute)
	in.Checks = &Checks{State: gh.ChecksPending, At: testNow}
	in.Now = testNow.Add(2 * time.Minute)
	if d := Decide(in); d.NeedChecks || !d.At.Equal(testNow.Add(5*time.Minute)) {
		t.Fatalf("repeated observation moved next poll %+v", d)
	}
	in.Now = testNow.Add(5 * time.Minute)
	if d := Decide(in); !d.NeedChecks || d.Reason != ReasonChecksPending {
		t.Fatalf("due poll %+v", d)
	}
}

func TestDayWindow(t *testing.T) {
	loc := time.FixedZone("UTC+8", 8*3600)
	now := time.Date(2025, 6, 15, 14, 30, 45, 123, loc)
	start, next := DayWindow(now)
	wantStart := time.Date(2025, 6, 15, 0, 0, 0, 0, loc)
	wantNext := time.Date(2025, 6, 16, 0, 0, 0, 0, loc)
	if !start.Equal(wantStart) || start.Location() != loc {
		t.Fatalf("start = %v, want %v", start, wantStart)
	}
	if !next.Equal(wantNext) || next.Location() != loc {
		t.Fatalf("next = %v, want %v", next, wantNext)
	}
}

func TestDecideTokenBudget(t *testing.T) {
	_, nextDay := DayWindow(testNow)

	d := decideCase(t, func(in *Input) {
		in.Settings.TokensPerDay = 0
		in.TokenBudget = TokenBudget{GlobalUsed: 9_999_999, RepoUsed: 9_999_999, RepoLimit: 0}
	})
	if d.Action != ActionRun || d.Reason != ReasonReady {
		t.Fatalf("zero limits should be unlimited: %#v", d)
	}

	d = decideCase(t, func(in *Input) {
		in.Settings.TokensPerDay = 1000
		in.TokenBudget = TokenBudget{GlobalUsed: 999, RepoUsed: 499, RepoLimit: 500}
	})
	if d.Action != ActionRun || d.Reason != ReasonReady {
		t.Fatalf("below both limits should run: %#v", d)
	}

	d = decideCase(t, func(in *Input) {
		in.Settings.TokensPerDay = 1000
		in.TokenBudget = TokenBudget{GlobalUsed: 1000, RepoUsed: 500, RepoLimit: 500}
	})
	if d.Action != ActionWait || d.Reason != ReasonTokenBudgetGlobal || !d.At.Equal(nextDay) {
		t.Fatalf("global budget should precede repo budget: %#v want at %v", d, nextDay)
	}

	d = decideCase(t, func(in *Input) {
		in.Settings.TokensPerDay = 2000
		in.TokenBudget = TokenBudget{GlobalUsed: 500, RepoUsed: 500, RepoLimit: 500}
	})
	if d.Action != ActionWait || d.Reason != ReasonTokenBudgetRepo || !d.At.Equal(nextDay) {
		t.Fatalf("repo budget wait = %#v want at %v", d, nextDay)
	}

	d = decideCase(t, func(in *Input) {
		in.Settings.TokensPerDay = 1000
		in.TokenBudget = TokenBudget{GlobalUsed: 5000, RepoUsed: 5000, RepoLimit: 500}
		in.Request = &state.Request{ID: "req-1", RequestedAt: testNow}
	})
	if d.Action != ActionRun || d.Reason != ReasonManualRequest || d.Trigger != TriggerManual {
		t.Fatalf("manual request must bypass token budgets: %#v", d)
	}
}

func TestShouldAutoPost(t *testing.T) {
	ok, reason := ShouldAutoPost(baseInput(), TriggerWatch)
	if !ok || reason != ReasonReady {
		t.Fatalf("base %v %v", ok, reason)
	}
	if ok, reason := ShouldAutoPost(baseInput(), TriggerManual); ok || reason != ReasonManualRequest {
		t.Fatalf("manual %v %v", ok, reason)
	}
	in := baseInput()
	in.AutoPost = false
	if ok, _ := ShouldAutoPost(in, TriggerWatch); ok {
		t.Fatal("autopost off")
	}
	in = baseInput()
	in.Pull = nil
	if ok, reason := ShouldAutoPost(in, TriggerWatch); ok || reason != ReasonNotWatched {
		t.Fatalf("nil pull %v %v", ok, reason)
	}
	in = baseInput()
	in.Pull.State = "closed"
	if ok, reason := ShouldAutoPost(in, TriggerWatch); ok || reason != ReasonClosed {
		t.Fatalf("closed %v %v", ok, reason)
	}
	in = baseInput()
	in.Repo.Watched = false
	if ok, _ := ShouldAutoPost(in, TriggerWatch); ok {
		t.Fatal("unwatched")
	}
	in = baseInput()
	in.Settings.Who = "mine"
	in.Me = ""
	if ok, reason := ShouldAutoPost(in, TriggerWatch); ok || reason != ReasonIdentityUnknown {
		t.Fatalf("identity %v %v", ok, reason)
	}
	in = baseInput()
	in.Pull.Draft = true
	if ok, reason := ShouldAutoPost(in, TriggerWatch); ok || reason != ReasonDraftPR {
		t.Fatalf("draft %v %v", ok, reason)
	}
}

func TestClassifyGitHubReadTimeout(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer server.Close()
	client := &gh.Client{BaseURL: server.URL, HTTP: server.Client()}
	ctx := gh.WithReadLimits(t.Context(), 100*time.Millisecond, time.Now)
	_, err := client.GetPR(ctx, "o", "r", 1)
	if !errors.Is(err, context.DeadlineExceeded) || ClassifyError(fmt.Errorf("prepare: %w", err)) != ErrClassGitHubTransient {
		t.Fatalf("child read: %v", err)
	}
	for _, other := range []error{&gitx.TransientError{Err: io.ErrUnexpectedEOF}, &llm.TransportError{Err: context.DeadlineExceeded}, review.ErrReviewTimeout} {
		if _, ok := gh.ReadFailureOf(other); ok {
			t.Fatalf("misclassified %T as a GitHub read", other)
		}
	}
}

func TestClassifyError(t *testing.T) {
	cases := []struct {
		err  error
		want ErrorClass
	}{
		{context.Canceled, ErrClassCanceled},
		{fmt.Errorf("wrap: %w", context.Canceled), ErrClassCanceled},
		{context.DeadlineExceeded, ErrClassTimeout},
		{review.ErrReviewTimeout, ErrClassTimeout},
		{fmt.Errorf("x: %w", review.ErrReviewTimeout), ErrClassTimeout},
		{fmt.Errorf("x: %w", runner.ErrRefused), ErrClassRefused},
		{fmt.Errorf("x: %w", runner.ErrUsage), ErrClassRefused},
		{&llm.HTTPError{StatusCode: 429}, ErrClassProviderTransient},
		{&llm.HTTPError{StatusCode: 500}, ErrClassProviderTransient},
		{&llm.HTTPError{StatusCode: 400}, ErrClassProviderRejected},
		{&llm.StreamClosedError{}, ErrClassProviderTransient},
		{&llm.StreamIdleError{Idle: time.Minute}, ErrClassProviderTransient},
		{&llm.StreamError{Prefix: "openai responses stream error", Type: "server_error", Summary: "upstream server error"}, ErrClassProviderTransient},
		{&llm.StreamError{Prefix: "openai responses stream error", Type: "invalid_request_error", Code: "context_length_exceeded", Summary: "too long"}, ErrClassProviderRejected},
		{&llm.TransportError{Err: errors.New("dial tcp: connection refused")}, ErrClassProviderTransient},
		{&gitx.TransientError{Err: errors.New("git fetch: RPC failed")}, ErrClassGitHubTransient},
		{io.ErrUnexpectedEOF, ErrClassGitHubTransient},
		{&gh.APIError{Status: 502}, ErrClassGitHubTransient},
		{&gh.APIError{Status: 422}, ErrClassInternal},
		{errors.New("boom"), ErrClassInternal},
	}
	for i, tc := range cases {
		if got := ClassifyError(tc.err); got != tc.want {
			t.Errorf("case %d: %v -> %s want %s", i, tc.err, got, tc.want)
		}
	}
	wrapped := fmt.Errorf("x: %w", io.ErrUnexpectedEOF)
	if got := ClassifyError(wrapped); got != ErrClassGitHubTransient {
		t.Errorf("unexpectedEOF: %s", got)
	}
}

func TestBackoff(t *testing.T) {
	if Backoff(1) != time.Minute || Backoff(2) != 2*time.Minute || Backoff(3) != 4*time.Minute || Backoff(4) != 4*time.Minute {
		t.Fatal("backoff table")
	}
}

func TestBreaker(t *testing.T) {
	b := NewBreaker()
	at := testNow
	if !b.OpenUntil(at).IsZero() {
		t.Fatal("open initially")
	}
	b.Record(ErrClassProviderTransient, at)
	b.Record(ErrClassGitHubTransient, at.Add(time.Minute))
	b.Record(ErrClassProviderTransient, at.Add(2*time.Minute))
	if !b.OpenUntil(at.Add(2 * time.Minute)).IsZero() {
		t.Fatal("open before threshold")
	}
	b.Record(ErrClassProviderTransient, at.Add(3*time.Minute))
	until := b.OpenUntil(at.Add(3 * time.Minute))
	if !until.Equal(at.Add(3 * time.Minute).Add(5 * time.Minute)) {
		t.Fatalf("until %v", until)
	}
	b.Record(ErrClassProviderTransient, at.Add(4*time.Minute))
	if !b.OpenUntil(at.Add(4 * time.Minute)).Equal(at.Add(4 * time.Minute).Add(5 * time.Minute)) {
		t.Fatal("cooldown not extended")
	}
	if !b.OpenUntil(at.Add(10 * time.Minute)).IsZero() {
		t.Fatal("still open after cooldown")
	}
	b2 := NewBreaker()
	b2.Record(ErrClassProviderTransient, at)
	b2.Record(ErrClassProviderTransient, at.Add(time.Minute))
	b2.Record(ErrClassProviderTransient, at.Add(2*time.Minute))
	if b2.OpenUntil(at.Add(2 * time.Minute)).IsZero() {
		t.Fatal("not open at threshold")
	}
	b2.Record("", at.Add(3*time.Minute))
	if !b2.OpenUntil(at.Add(3 * time.Minute)).IsZero() {
		t.Fatal("success did not reset")
	}
	b3 := NewBreaker()
	b3.Record(ErrClassProviderTransient, at)
	b3.Record(ErrClassProviderTransient, at.Add(11*time.Minute))
	b3.Record(ErrClassProviderTransient, at.Add(12*time.Minute))
	if !b3.OpenUntil(at.Add(12 * time.Minute)).IsZero() {
		t.Fatal("window not applied")
	}
	b4 := NewBreaker()
	b4.Record(ErrClassProviderTransient, at)
	b4.Record(ErrClassProviderTransient, at.Add(time.Minute))
	b4.Record(ErrClassProviderTransient, at.Add(2*time.Minute))
	if b4.OpenUntil(at.Add(2 * time.Minute)).IsZero() {
		t.Fatal("breaker did not open at threshold")
	}
	later := at.Add(2 * time.Hour)
	b4.Record(ErrClassProviderTransient, later)
	if !b4.OpenUntil(later).IsZero() {
		t.Fatalf("single failure hours after window expiry reopened breaker until %v", b4.OpenUntil(later))
	}
}

func TestDecideZeroLimitsAndZeroIntervalNoSpin(t *testing.T) {
	d := decideCase(t, func(in *Input) {
		in.Settings.PerHour = 0
		in.Settings.PerDay = 0
		in.WatchStarts = []time.Time{testNow.Add(-time.Minute)}
	})
	if d.Action != ActionRun || d.Reason != ReasonReady {
		t.Fatalf("zero limits blocked: %#v", d)
	}
	d = decideCase(t, func(in *Input) {
		in.Settings.WaitForChecks = true
		in.Settings.Interval = 0
		in.Checks = &Checks{State: gh.ChecksPending}
		in.Pull.HeadSeenAt = testNow.Add(-10 * time.Minute)
	})
	if d.Action != ActionWait || d.Reason != ReasonChecksPending || !d.At.After(testNow) {
		t.Fatalf("zero interval checks pending: %#v", d)
	}
}

func TestDecideUserCanceledWatchTerminalUntilNewHeadOrManual(t *testing.T) {
	d := decideCase(t, func(in *Input) {
		in.Attempts = []AttemptSummary{
			{Trigger: TriggerWatch, Head: "abc123", Outcome: state.OutcomeStopped, UserCanceled: true, StartedAt: testNow.Add(-2 * time.Minute), FinishedAt: testNow.Add(-time.Minute)},
		}
	})
	if d.Action != ActionIdle || d.Reason != ReasonCanceled {
		t.Fatalf("user-canceled watch respawned: %#v", d)
	}
	d = decideCase(t, func(in *Input) {
		in.Pull.HeadSHA = "def456"
		in.Attempts = []AttemptSummary{
			{Trigger: TriggerWatch, Head: "abc123", Outcome: state.OutcomeStopped, UserCanceled: true, StartedAt: testNow.Add(-2 * time.Minute), FinishedAt: testNow.Add(-time.Minute)},
		}
	})
	if d.Action != ActionRun || d.Trigger != TriggerWatch {
		t.Fatalf("new head after user cancel: %#v", d)
	}
	d = decideCase(t, func(in *Input) {
		in.Request = &state.Request{ID: "req-1", RequestedAt: testNow}
		in.Attempts = []AttemptSummary{
			{Trigger: TriggerWatch, Head: "abc123", Outcome: state.OutcomeStopped, UserCanceled: true, StartedAt: testNow.Add(-2 * time.Minute), FinishedAt: testNow.Add(-time.Minute)},
		}
	})
	if d.Action != ActionRun || d.Trigger != TriggerManual {
		t.Fatalf("manual request after user cancel: %#v", d)
	}
}

func TestDecideSameTickManualRequestID(t *testing.T) {
	d := decideCase(t, func(in *Input) {
		in.Request = &state.Request{ID: "req-2", RequestedAt: testNow}
		in.Attempts = []AttemptSummary{
			{Trigger: TriggerManual, RequestID: "req-1", Head: "abc123", Outcome: state.OutcomeSucceeded, StartedAt: testNow, FinishedAt: testNow},
		}
	})
	if d.Action != ActionRun || d.Trigger != TriggerManual || d.RequestID != "req-2" || d.ClearRequest {
		t.Fatalf("same-tick distinct request dropped: %#v", d)
	}
	d = decideCase(t, func(in *Input) {
		in.Request = &state.Request{RequestedAt: testNow}
		in.Attempts = []AttemptSummary{
			{Trigger: TriggerManual, Head: "abc123", Outcome: state.OutcomeSucceeded, StartedAt: testNow, FinishedAt: testNow},
		}
	})
	if !d.ClearRequest {
		t.Fatalf("legacy timestamp request not matched: %#v", d)
	}
}

func TestDecideNeutralManualDoesNotResetPermanentWatchFailure(t *testing.T) {
	d := decideCase(t, func(in *Input) {
		in.Attempts = []AttemptSummary{
			{Trigger: TriggerWatch, Head: "abc123", Outcome: state.OutcomeFailed, ErrorClass: ErrClassInternal, StartedAt: testNow.Add(-10 * time.Minute), FinishedAt: testNow.Add(-9 * time.Minute)},
			{Trigger: TriggerManual, Head: "abc123", Outcome: state.OutcomeInterrupted, StartedAt: testNow.Add(-2 * time.Minute), FinishedAt: testNow.Add(-time.Minute)},
		}
	})
	if d.Action != ActionIdle || d.Reason != ReasonFailed {
		t.Fatalf("neutral manual reset permanent watch failure: %#v", d)
	}
	d = decideCase(t, func(in *Input) {
		in.Attempts = []AttemptSummary{
			{Trigger: TriggerWatch, Head: "abc123", Outcome: state.OutcomeSucceeded, StartedAt: testNow.Add(-10 * time.Minute), FinishedAt: testNow.Add(-9 * time.Minute)},
			{Trigger: TriggerManual, Head: "abc123", Outcome: state.OutcomeStopped, StartedAt: testNow.Add(-2 * time.Minute), FinishedAt: testNow.Add(-time.Minute)},
		}
	})
	if d.Action != ActionIdle || d.Reason != ReasonAlreadyReviewed {
		t.Fatalf("neutral manual reset watch success: %#v", d)
	}
}

func TestShouldAutoPostRespectsPausedBlockedAndHold(t *testing.T) {
	in := baseInput()
	in.Paused = true
	if ok, reason := ShouldAutoPost(in, TriggerWatch); ok || reason != ReasonPaused {
		t.Fatalf("paused autopost = %v %v", ok, reason)
	}
	in = baseInput()
	in.Repo.Blocked = true
	if ok, reason := ShouldAutoPost(in, TriggerWatch); ok || reason != ReasonAccessBlocked {
		t.Fatalf("blocked autopost = %v %v", ok, reason)
	}
	in = baseInput()
	in.Repo.Hold = true
	if ok, reason := ShouldAutoPost(in, TriggerWatch); ok || reason != ReasonHeld {
		t.Fatalf("held autopost = %v %v", ok, reason)
	}
}

func TestBreakerSetPerEndpointIsolationAndPoolAvailability(t *testing.T) {
	set := NewBreakerSet()
	at := testNow
	for i := range 3 {
		set.Record("p1/flaky", ErrClassProviderTransient, at.Add(time.Duration(i)*time.Minute))
	}
	checkAt := at.Add(2 * time.Minute)
	if set.IsHealthy("p1/flaky", checkAt) {
		t.Fatal("p1/flaky should be open after 3 transient failures")
	}
	if !set.IsHealthy("p2/healthy", checkAt) {
		t.Fatal("p2/healthy must remain unaffected by p1/flaky")
	}
	// A pool containing both p1/flaky and p2/healthy stays dispatchable (zero OpenUntil)
	if until := set.OpenUntilForCandidates([]string{"p1/flaky", "p2/healthy"}, checkAt); !until.IsZero() {
		t.Fatalf("pool with healthy backup blocked until %v", until)
	}
	// If p2/healthy also trips 1 minute later, pool waits until the EARLIEST recovery (p1/flaky)
	for i := range 3 {
		set.Record("p2/healthy", ErrClassProviderTransient, at.Add(time.Duration(i+1)*time.Minute))
	}
	bothAt := at.Add(3 * time.Minute)
	wantEarliest := at.Add(2 * time.Minute).Add(5 * time.Minute)
	if until := set.OpenUntilForCandidates([]string{"p1/flaky", "p2/healthy"}, bothAt); !until.Equal(wantEarliest) {
		t.Fatalf("all-open pool OpenUntil = %v, want earliest %v", until, wantEarliest)
	}
}

func TestQuotaErrorClassificationAndLongBreakerCooldown(t *testing.T) {
	quotaErr := &llm.HTTPError{
		StatusCode: 429,
		Body:       `{"error":{"type":"insufficient_quota","code":"insufficient_quota","message":"You exceeded your current quota"}}`,
	}
	rateErr := &llm.HTTPError{
		StatusCode: 429,
		Body:       `{"error":{"type":"rate_limit_error","code":"rate_limit_exceeded","message":"Too many requests"}}`,
	}
	if got := ClassifyError(quotaErr); got != ErrClassProviderQuota {
		t.Fatalf("ClassifyError(quota) = %q, want %q", got, ErrClassProviderQuota)
	}
	if got := ClassifyError(rateErr); got != ErrClassProviderTransient {
		t.Fatalf("ClassifyError(rate limit) = %q, want %q", got, ErrClassProviderTransient)
	}
	if Transient(ErrClassProviderQuota) {
		t.Fatal("provider_quota should not be classified as transient auto-retry")
	}
	if !TripsBreaker(ErrClassProviderQuota) || !TripsBreaker(ErrClassProviderTransient) {
		t.Fatal("both provider_quota and provider_transient must trip breaker")
	}
	if TripsBreaker(ErrClassProviderRejected) || TripsBreaker(ErrClassGitHubTransient) {
		t.Fatal("non-provider-outage classes must not trip breaker")
	}

	at := testNow
	set := NewBreakerSet()
	// Single quota exhaustion opens breaker immediately for DefaultQuotaCooldown (20m).
	set.Record("p1/quota", ErrClassProviderQuota, at)
	wantUntil := at.Add(DefaultQuotaCooldown)
	if got := set.OpenUntil("p1/quota", at); !got.Equal(wantUntil) {
		t.Fatalf("quota OpenUntil = %v, want %v", got, wantUntil)
	}
	if set.IsHealthy("p1/quota", at.Add(19*time.Minute)) {
		t.Fatal("p1/quota should still be open after 19m")
	}
	// A subsequent transient error must not clear or shorten the 20m quota cooldown.
	set.Record("p1/quota", ErrClassProviderTransient, at.Add(time.Minute))
	if got := set.OpenUntil("p1/quota", at.Add(2*time.Minute)); !got.Equal(wantUntil) {
		t.Fatalf("transient error altered quota cooldown: got %v, want %v", got, wantUntil)
	}
	// Pool with healthy backup remains immediately dispatchable.
	if until := set.OpenUntilForCandidates([]string{"p1/quota", "p2/backup"}, at.Add(2*time.Minute)); !until.IsZero() {
		t.Fatalf("pool with healthy backup blocked until %v", until)
	}
	// Recovers after full 20m cooldown.
	if !set.IsHealthy("p1/quota", wantUntil) {
		t.Fatal("p1/quota should recover at cooldown expiry")
	}
	// Success resets active quota cooldown immediately.
	set.Record("p1/quota", ErrClassProviderQuota, at.Add(30*time.Minute))
	if set.IsHealthy("p1/quota", at.Add(31*time.Minute)) {
		t.Fatal("p1/quota should be open after second quota error")
	}
	set.Record("p1/quota", "", at.Add(32*time.Minute))
	if !set.IsHealthy("p1/quota", at.Add(32*time.Minute)) {
		t.Fatal("success did not reset quota breaker")
	}
}

func TestDecideClearsFreshAfterFirstAttemptAndClassifiesIncompleteError(t *testing.T) {
	incErr := &review.IncompleteRetryableError{
		FailedAgents: []string{"reviewer-d2"},
		Cause:        &llm.HTTPError{StatusCode: 503, Body: "overloaded"},
	}
	if got := ClassifyError(incErr); got != ErrClassProviderTransient {
		t.Fatalf("ClassifyError(IncompleteRetryableError) = %q, want %q", got, ErrClassProviderTransient)
	}

	// First attempt on manual request preserves Fresh: true.
	d0 := decideCase(t, func(in *Input) {
		in.Request = &state.Request{ID: "req-fresh", RequestedAt: testNow, Params: state.ReviewParams{Fresh: true}}
	})
	if d0.Action != ActionRun || !d0.Params.Fresh {
		t.Fatalf("initial manual decision = %+v, want ActionRun with Fresh=true", d0)
	}

	// A plain interruption without a pending marker must preserve progress.
	dInterrupted := decideCase(t, func(in *Input) {
		in.Request = &state.Request{ID: "req-fresh", RequestedAt: testNow.Add(-time.Minute), Params: state.ReviewParams{Fresh: true}}
		in.Attempts = []AttemptSummary{
			{Trigger: TriggerManual, RequestID: "req-fresh", Head: "abc123", Outcome: state.OutcomeInterrupted, StartedAt: testNow.Add(-time.Minute), FinishedAt: testNow},
		}
	})
	if dInterrupted.Action != ActionRun || dInterrupted.Params.Fresh {
		t.Fatalf("post-interrupt decision = %+v, want ActionRun with Fresh=false", dInterrupted)
	}

	// Transient failure retry (Retry=1) must also drop Fresh to false.
	dRetry := decideCase(t, func(in *Input) {
		in.Request = &state.Request{ID: "req-fresh", RequestedAt: testNow.Add(-5 * time.Minute), Params: state.ReviewParams{Fresh: true}}
		in.Attempts = []AttemptSummary{
			{Trigger: TriggerManual, RequestID: "req-fresh", Head: "abc123", Outcome: state.OutcomeFailed, ErrorClass: ErrClassProviderTransient, StartedAt: testNow.Add(-5 * time.Minute), FinishedAt: testNow.Add(-2 * time.Minute)},
		}
	})
	if dRetry.Action != ActionRun || dRetry.Retry != 1 || dRetry.Params.Fresh {
		t.Fatalf("retry decision = %+v, want ActionRun Retry=1 Fresh=false", dRetry)
	}
}

func TestFreshSurvivesOnlyPreflightFailures(t *testing.T) {
	in := baseInput()
	in.Request = &state.Request{ID: "fresh", Params: state.ReviewParams{Fresh: true}}
	for i := range 2 {
		in.Attempts = append(in.Attempts, AttemptSummary{
			Trigger: TriggerManual, RequestID: in.Request.ID, Head: in.Pull.HeadSHA, Retry: i,
			Outcome: state.OutcomeFailed, ErrorClass: ErrClassGitHubTransient, FinishedAt: in.Now,
			PreflightOnly: true,
		})
		in.Now = in.Now.Add(Backoff(i + 1))
	}
	if d := Decide(in); d.Action != ActionRun || d.Retry != 2 || !d.Params.Fresh {
		t.Fatalf("preflight consumed fresh request: %+v", d)
	}
	// A handoff after two failed preflights still precedes the first save.
	handoff := AttemptSummary{Trigger: TriggerManual, RequestID: in.Request.ID, Retry: 2,
		Outcome: state.OutcomeInterrupted, ErrorClass: ErrClassHandoff, FreshPending: true}
	in.Attempts = append(in.Attempts, handoff)
	if d := Decide(in); d.Action != ActionRun || !d.Params.Fresh {
		t.Fatalf("handoff lost pending fresh request: %+v", d)
	}
	in.Attempts[2].FreshPending = false
	if d := Decide(in); d.Action != ActionRun || d.Params.Fresh {
		t.Fatalf("handoff discarded saved progress: %+v", d)
	}
	in.Attempts = in.Attempts[:2]
	// A later preflight failure must not discard an earlier review's checkpoint.
	in.Attempts[0].PreflightOnly = false
	if d := Decide(in); d.Action != ActionRun || d.Retry != 2 || d.Params.Fresh {
		t.Fatalf("preflight reset review progress: %+v", d)
	}
}

func TestFreshHandoffRequiresMatchingUnusedRequest(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*state.Request, *AttemptSummary)
	}{
		{"old journal", func(_ *state.Request, a *AttemptSummary) { a.FreshPending = false }},
		{"ordinary interruption", func(_ *state.Request, a *AttemptSummary) { a.ErrorClass = "" }},
		{"already retrying", func(_ *state.Request, a *AttemptSummary) { a.Retry = 1 }},
		{"legacy request without ID", func(r *state.Request, _ *AttemptSummary) { r.ID = "" }},
		{"resume requested", func(r *state.Request, _ *AttemptSummary) { r.Params.Fresh = false }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := baseInput()
			in.Request = &state.Request{ID: "req", RequestedAt: testNow, Params: state.ReviewParams{Fresh: true}}
			a := AttemptSummary{Trigger: TriggerManual, RequestID: "req", StartedAt: testNow,
				Outcome: state.OutcomeInterrupted, ErrorClass: ErrClassHandoff, FreshPending: true}
			in.Attempts = []AttemptSummary{a, a}
			tc.change(in.Request, &in.Attempts[1])
			if d := Decide(in); d.Action != ActionRun || d.Trigger != TriggerManual || d.Params.Fresh {
				t.Fatalf("unexpected fresh replay: %+v", d)
			}
		})
	}
}

func TestVerificationRetryBudget(t *testing.T) {
	for _, trigger := range []Trigger{TriggerWatch, TriggerManual} {
		in := baseInput()
		if trigger == TriggerManual {
			in.Request = &state.Request{ID: "manual", RequestedAt: testNow}
		}
		for i := 0; i <= MaxRetries; i++ {
			in.Attempts = append(in.Attempts, AttemptSummary{Trigger: trigger, RequestID: "manual", Head: in.Pull.HeadSHA, Retry: i, Outcome: state.OutcomeFailed, ErrorClass: ErrClassUnverified, FinishedAt: in.Now})
			in.VerificationPending = true
			if d := Decide(in); d.Reason != ReasonVerificationPending || d.ClearRequest {
				t.Fatalf("pending %s %d: %+v", trigger, i, d)
			}
			in.Repo.Blocked = true
			if d := Decide(in); d.Reason != ReasonAccessBlocked || d.ClearRequest {
				t.Fatalf("blocked %s: %+v", trigger, d)
			}
			in.Repo.Blocked = false
			in.VerificationPending = false
			if i == MaxRetries {
				if d := Decide(in); d.Reason != ReasonFailed || d.Action != ActionIdle {
					t.Fatalf("exhausted %s: %+v", trigger, d)
				}
				break
			}
			if d := Decide(in); d.Reason != ReasonRetryBackoff || d.Retry != i+1 || !d.At.Equal(in.Now.Add(Backoff(i+1))) {
				t.Fatalf("retry %s: %+v", trigger, d)
			}
			in.Now = in.Now.Add(Backoff(i + 1))
			if d := Decide(in); d.Action != ActionRun || d.Trigger != trigger || d.Retry != i+1 {
				t.Fatalf("due %s: %+v", trigger, d)
			}
		}
	}
}

func TestDiscoveryHoldPreservesEligibilityAndCompletedDecisions(t *testing.T) {
	for _, hold := range []Reason{ReasonPartialDiscovery, ReasonPersistenceFailed, ReasonScanUnverified} {
		in := baseInput()
		in.Repo.AutoHoldReason = string(hold)
		if d := Decide(in); d.Action != ActionWait || d.Reason != hold {
			t.Fatalf("missing %s hold: %+v", hold, d)
		}
		if ok, reason := ShouldAutoPost(in, TriggerWatch); ok || reason != hold {
			t.Fatalf("auto-post %s = %t, %s", hold, ok, reason)
		}
		in.Request = &state.Request{RequestedAt: testNow}
		if d := Decide(in); d.Action != ActionRun || d.Trigger != TriggerManual {
			t.Fatalf("manual request blocked: %+v", d)
		}
	}
	for _, tc := range []struct {
		reason Reason
		setup  func(*Input)
	}{
		{ReasonDraftPR, func(in *Input) { in.Pull.Draft = true }},
		{ReasonNoRuleMatched, func(in *Input) { in.Pull.AuthorAssociation = "CONTRIBUTOR" }},
		{ReasonNoRuleMatched, func(in *Input) { in.Settings.Who = "mine" }},
		{ReasonAlreadyReviewed, func(in *Input) { in.Doc.ReviewedHeads = map[string]bool{in.Pull.HeadSHA: true} }},
	} {
		in := baseInput()
		tc.setup(&in)
		in.Repo.AutoHoldReason = string(ReasonScanUnverified)
		if d := Decide(in); d.Action != ActionIdle || d.Reason != tc.reason {
			t.Fatalf("hold obscured %s: %+v", tc.reason, d)
		}
	}
}

func TestChecksBoundedRetriesAndPause(t *testing.T) {
	now := testNow
	var previous *Checks
	for i, want := range []time.Duration{5, 10, 20, 40, 60, 60} {
		c := RecordChecks(previous, gh.ChecksFailed, nil, now)
		d := decideCase(t, func(in *Input) { in.Settings.WaitForChecks = true; in.Now = now; in.Checks = c })
		if !d.At.Equal(now.Add(want*time.Minute)) || d.NeedChecks || !d.Eligible {
			t.Fatalf("failed retry %d: %+v", i, d)
		}
		now, previous = d.At, c
	}
	for _, c := range []*Checks{nil, previous, {State: gh.ChecksPending}, {Failed: true}} {
		d := decideCase(t, func(in *Input) { in.Settings.WaitForChecks = true; in.Paused = true; in.Checks = c })
		if d.Reason != ReasonPaused || !d.At.IsZero() || d.NeedChecks {
			t.Fatalf("paused: %+v", d)
		}
	}
	d := decideCase(t, func(in *Input) {
		in.Settings.WaitForChecks = true
		in.Now = testNow.Add(24 * time.Hour)
		in.Checks = previous
	})
	if d.Action != ActionIdle || d.Reason != ReasonChecksFailed || d.NeedChecks || !d.At.IsZero() {
		t.Fatalf("expired: %+v", d)
	}
	for _, st := range []gh.ChecksState{gh.ChecksNone, gh.ChecksPassed} {
		if c := RecordChecks(previous, st, nil, now); c.Failures != 0 || !c.FirstFailure.IsZero() {
			t.Fatalf("retained retry after %v", st)
		}
	}
}

func TestChecksUnavailableIsNotAPass(t *testing.T) {
	for _, tc := range []struct {
		api   *gh.APIError
		delay time.Duration
	}{
		{&gh.APIError{Status: 403}, time.Minute},
		{&gh.APIError{Status: 404}, time.Minute},
		{&gh.APIError{Status: 502}, time.Minute},
		{&gh.APIError{Status: 429, RateLimited: true, RetryAfter: time.Hour, ResetAt: testNow.Add(2 * time.Hour)}, 2 * time.Hour},
		{&gh.APIError{Status: 429, RateLimited: true, RetryAfter: time.Hour, ResetAt: testNow.Add(5 * time.Minute)}, time.Hour},
	} {
		c := RecordChecks(nil, gh.ChecksNone, tc.api, testNow)
		d := decideCase(t, func(in *Input) { in.Settings.WaitForChecks = true; in.Settings.Interval = 0; in.Checks = c })
		if d.Action != ActionWait || d.Reason != ReasonChecksUnknown || d.NeedChecks || !d.At.Equal(testNow.Add(tc.delay)) {
			t.Fatalf("API %d: %+v", tc.api.Status, d)
		}
	}
}

func TestBreakerImmediateRateLimitCooldown(t *testing.T) {
	set := NewBreakerSet()
	at := testNow

	// A single HTTP 429 immediately puts the endpoint into short cooldown (no 3-failure wait).
	err429 := &llm.HTTPError{StatusCode: 429, Body: "rate limit"}
	set.RecordError("p1/kimi", err429, ErrClassProviderTransient, at)
	if set.IsHealthy("p1/kimi", at) {
		t.Fatal("p1/kimi should be immediately unhealthy after a single HTTP 429")
	}
	wantUntil := at.Add(DefaultRateLimitCooldown)
	if got := set.OpenUntil("p1/kimi", at); !got.Equal(wantUntil) {
		t.Fatalf("OpenUntil = %v, want %v", got, wantUntil)
	}
	// Recovers once the short cooldown expires.
	if !set.IsHealthy("p1/kimi", wantUntil) {
		t.Fatal("p1/kimi should recover after short 429 cooldown")
	}

	// Retry-After header is honored and clamped to [MinRateLimitCooldown, MaxRateLimitCooldown].
	set.RecordError("p1/retry-short", &llm.HTTPError{StatusCode: 429, RetryAfter: 5 * time.Second}, ErrClassProviderTransient, at)
	if got := set.OpenUntil("p1/retry-short", at); !got.Equal(at.Add(MinRateLimitCooldown)) {
		t.Fatalf("short Retry-After OpenUntil = %v, want %v", got, at.Add(MinRateLimitCooldown))
	}
	set.RecordError("p1/retry-mid", &llm.HTTPError{StatusCode: 429, RetryAfter: 4 * time.Minute}, ErrClassProviderTransient, at)
	if got := set.OpenUntil("p1/retry-mid", at); !got.Equal(at.Add(4 * time.Minute)) {
		t.Fatalf("mid Retry-After OpenUntil = %v, want %v", got, at.Add(4*time.Minute))
	}
	set.RecordError("p1/retry-huge", &llm.HTTPError{StatusCode: 429, RetryAfter: 24 * time.Hour}, ErrClassProviderTransient, at)
	if got := set.OpenUntil("p1/retry-huge", at); !got.Equal(at.Add(MaxRateLimitCooldown)) {
		t.Fatalf("huge Retry-After OpenUntil = %v, want %v", got, at.Add(MaxRateLimitCooldown))
	}

	// Wrapped 429 inside IncompleteRetryableError also triggers immediate cooldown.
	wrapped := &review.IncompleteRetryableError{FailedAgents: []string{"reviewer-d1"}, Cause: err429}
	set.RecordError("p1/wrapped", wrapped, ErrClassProviderTransient, at)
	if set.IsHealthy("p1/wrapped", at) {
		t.Fatal("wrapped 429 should trigger immediate cooldown")
	}

	// Success clears 429 cooldown immediately.
	set.Record("p1/wrapped", "", at.Add(10*time.Second))
	if !set.IsHealthy("p1/wrapped", at.Add(10*time.Second)) {
		t.Fatal("success should clear 429 cooldown")
	}

	// Non-429 HTTP 503 still requires 3 consecutive failures.
	set.RecordError("p1/503", &llm.HTTPError{StatusCode: 503}, ErrClassProviderTransient, at)
	if !set.IsHealthy("p1/503", at) {
		t.Fatal("single 503 should not open breaker immediately")
	}

	// Joined multi-error with 503 before 429 still detects 429 and takes the longest Retry-After.
	joined := errors.Join(
		&llm.HTTPError{StatusCode: 503, Body: "overloaded"},
		&llm.HTTPError{StatusCode: 429, RetryAfter: 90 * time.Second},
		&llm.HTTPError{StatusCode: 429, RetryAfter: 3 * time.Minute},
	)
	set.RecordError("p1/joined", joined, ErrClassProviderTransient, at)
	if got := set.OpenUntil("p1/joined", at); !got.Equal(at.Add(3 * time.Minute)) {
		t.Fatalf("joined 503+429 OpenUntil = %v, want %v", got, at.Add(3*time.Minute))
	}

	// RetryAfterAt anchors cooldown to HTTP response time rather than recording time.
	respAt := at
	recordAt := at.Add(2 * time.Minute)
	set.RecordError("p1/anchored", &llm.HTTPError{
		StatusCode:   429,
		RetryAfter:   3 * time.Minute,
		RetryAfterAt: respAt.Add(3 * time.Minute),
	}, ErrClassProviderTransient, recordAt)
	if got := set.OpenUntil("p1/anchored", recordAt); !got.Equal(respAt.Add(3 * time.Minute)) {
		t.Fatalf("anchored RetryAfterAt OpenUntil = %v, want %v (only 1m remaining)", got, respAt.Add(3*time.Minute))
	}
	// Already-expired RetryAfterAt does not re-cool the endpoint.
	lateAt := at.Add(5 * time.Minute)
	set.RecordError("p1/expired", &llm.HTTPError{
		StatusCode:   429,
		RetryAfter:   2 * time.Minute,
		RetryAfterAt: respAt.Add(2 * time.Minute),
	}, ErrClassProviderTransient, lateAt)
	if !set.IsHealthy("p1/expired", lateAt) {
		t.Fatalf("expired RetryAfterAt should not cool endpoint, OpenUntil=%v", set.OpenUntil("p1/expired", lateAt))
	}

	// Quota exhaustion 429 via RecordError must apply DefaultQuotaCooldown (20m),
	// not the shorter 2m RateLimitCooldown.
	quotaErr := &llm.HTTPError{
		StatusCode: 429,
		Body:       `{"error":{"type":"insufficient_quota","code":"insufficient_quota","message":"You exceeded your current quota"}}`,
	}
	set.RecordError("p1/quota", quotaErr, ClassifyError(quotaErr), at)
	if got := set.OpenUntil("p1/quota", at); !got.Equal(at.Add(DefaultQuotaCooldown)) {
		t.Fatalf("quota 429 RecordError OpenUntil = %v, want %v", got, at.Add(DefaultQuotaCooldown))
	}
}

func TestStreamBreakerErrorClassificationNoAutoRetryAndTripsBreaker(t *testing.T) {
	closedBreaker := &llm.StreamBreakerError{Drops: 3, Cause: &llm.StreamClosedError{Truncated: true}}
	if got := ClassifyError(closedBreaker); got != ErrClassProviderStreamBreaker {
		t.Fatalf("ClassifyError(closed StreamBreakerError) = %q, want %q", got, ErrClassProviderStreamBreaker)
	}
	idleBreaker := &llm.StreamBreakerError{Drops: 3, Cause: &llm.StreamIdleError{Idle: time.Minute}}
	if got := ClassifyError(idleBreaker); got != ErrClassProviderStreamBreaker {
		t.Fatalf("ClassifyError(idle StreamBreakerError) = %q, want %q", got, ErrClassProviderStreamBreaker)
	}
	incBreaker := &review.IncompleteRetryableError{
		FailedAgents: []string{"reviewer-d1"},
		Cause:        closedBreaker,
	}
	if got := ClassifyError(incBreaker); got != ErrClassProviderStreamBreaker {
		t.Fatalf("ClassifyError(IncompleteRetryableError wrapping StreamBreakerError) = %q, want %q", got, ErrClassProviderStreamBreaker)
	}
	if Transient(ErrClassProviderStreamBreaker) {
		t.Fatal("ErrClassProviderStreamBreaker must not be transient (must not trigger automatic single-endpoint job retries)")
	}
	if !TripsBreaker(ErrClassProviderStreamBreaker) {
		t.Fatal("ErrClassProviderStreamBreaker must trip endpoint breaker")
	}

	// Single-endpoint analyzeSequence must terminate without scheduling 1m/2m/4m retries.
	seq := analyzeSequence([]AttemptSummary{{
		Trigger:    TriggerManual,
		Head:       "abc123",
		Outcome:    state.OutcomeFailed,
		ErrorClass: ErrClassProviderStreamBreaker,
		Retry:      0,
		StartedAt:  testNow.Add(-time.Minute),
		FinishedAt: testNow,
	}}, MaxRetries, nil)
	if !seq.terminal || seq.retryPending {
		t.Fatalf("analyzeSequence(ErrClassProviderStreamBreaker) = %+v, want terminal without retry", seq)
	}

	// Endpoint breaker must record StreamBreakerError failures and open at threshold.
	set := NewBreakerSet()
	at := testNow
	for i := range 3 {
		set.RecordError("p1/flaky", closedBreaker, ClassifyError(closedBreaker), at.Add(time.Duration(i)*time.Minute))
	}
	if set.IsHealthy("p1/flaky", at.Add(3*time.Minute)) {
		t.Fatal("expected endpoint breaker to open after threshold StreamBreakerError failures")
	}
}

func TestTurnTimeoutErrorClassification(t *testing.T) {
	turnErr := &llm.TurnTimeoutError{Timeout: 10 * time.Minute, Elapsed: 10 * time.Minute, Retries: 1}
	if errors.Is(turnErr, context.DeadlineExceeded) || errors.Is(turnErr, context.Canceled) {
		t.Fatalf("TurnTimeoutError must not unwrap to context deadline/cancel: %v", turnErr)
	}
	if got := ClassifyError(turnErr); got != ErrClassProviderTransient {
		t.Fatalf("ClassifyError(TurnTimeoutError) = %q, want %q", got, ErrClassProviderTransient)
	}
	incTurn := &review.IncompleteRetryableError{
		FailedAgents: []string{"reviewer-d1"},
		Cause:        turnErr,
	}
	if got := ClassifyError(incTurn); got != ErrClassProviderTransient {
		t.Fatalf("ClassifyError(IncompleteRetryableError wrapping TurnTimeoutError) = %q, want %q", got, ErrClassProviderTransient)
	}
	if !Transient(ErrClassProviderTransient) || !TripsBreaker(ErrClassProviderTransient) {
		t.Fatal("ErrClassProviderTransient must be transient and trip breaker")
	}
}

func TestBreakerExponentialEscalationAndReset(t *testing.T) {
	b := NewBreaker()
	at := testNow

	// 1st trip after 3 transient failures: 5m cooldown.
	b.Record(ErrClassProviderTransient, at)
	b.Record(ErrClassProviderTransient, at.Add(time.Minute))
	b.Record(ErrClassProviderTransient, at.Add(2*time.Minute))
	until1 := at.Add(2*time.Minute + 5*time.Minute)
	if got := b.OpenUntil(at.Add(2 * time.Minute)); !got.Equal(until1) {
		t.Fatalf("1st trip OpenUntil = %v, want %v", got, until1)
	}

	// Concurrent failure while already open extends by 5m without doubling.
	b.Record(ErrClassProviderTransient, at.Add(3*time.Minute))
	until1Ext := at.Add(3*time.Minute + 5*time.Minute)
	if got := b.OpenUntil(at.Add(3 * time.Minute)); !got.Equal(until1Ext) {
		t.Fatalf("concurrent open failure OpenUntil = %v, want %v", got, until1Ext)
	}

	// Probe failure right after cooldown expires doubles cooldown to 10m.
	probe1 := until1Ext.Add(time.Second)
	b.Record(ErrClassProviderTransient, probe1)
	until2 := probe1.Add(10 * time.Minute)
	if got := b.OpenUntil(probe1); !got.Equal(until2) {
		t.Fatalf("2nd consecutive trip OpenUntil = %v, want %v (10m)", got, until2)
	}

	// Probe failure after 10m expires (even though older failures fell outside
	// the 10m sliding window) immediately re-opens and doubles to 20m.
	probe2 := until2.Add(time.Minute)
	b.Record(ErrClassProviderStreamBreaker, probe2)
	until3 := probe2.Add(20 * time.Minute)
	if got := b.OpenUntil(probe2); !got.Equal(until3) {
		t.Fatalf("3rd consecutive trip OpenUntil = %v, want %v (20m)", got, until3)
	}

	// Next probe failure caps at MaxBreakerCooldown (30m) and stays capped.
	probe3 := until3.Add(time.Minute)
	b.Record(ErrClassProviderTransient, probe3)
	until4 := probe3.Add(MaxBreakerCooldown)
	if got := b.OpenUntil(probe3); !got.Equal(until4) {
		t.Fatalf("4th consecutive trip OpenUntil = %v, want %v (%v)", got, until4, MaxBreakerCooldown)
	}
	probe4 := until4.Add(time.Minute)
	b.Record(ErrClassProviderTransient, probe4)
	if got := b.OpenUntil(probe4); !got.Equal(probe4.Add(MaxBreakerCooldown)) {
		t.Fatalf("5th consecutive trip OpenUntil = %v, want cap %v", got, probe4.Add(MaxBreakerCooldown))
	}

	// Recovery resets the escalation streak so the next outage starts at Threshold=3 / 5m.
	recoverAt := probe4.Add(MaxBreakerCooldown)
	b.Record("", recoverAt)
	if !b.OpenUntil(recoverAt).IsZero() {
		t.Fatal("success did not clear escalated breaker")
	}
	b.Record(ErrClassProviderTransient, recoverAt.Add(time.Minute))
	b.Record(ErrClassProviderTransient, recoverAt.Add(2*time.Minute))
	if !b.OpenUntil(recoverAt.Add(2 * time.Minute)).IsZero() {
		t.Fatal("breaker reopened before threshold after recovery")
	}
	b.Record(ErrClassProviderTransient, recoverAt.Add(3*time.Minute))
	if got := b.OpenUntil(recoverAt.Add(3 * time.Minute)); !got.Equal(recoverAt.Add(3*time.Minute + 5*time.Minute)) {
		t.Fatalf("post-recovery trip OpenUntil = %v, want 5m", got)
	}
}

func TestBreakerSetHalfOpenProbeGate(t *testing.T) {
	set := NewBreakerSet()
	at := testNow
	const ep = "p1/flaky"
	const backup = "p2/good"

	for i := range 3 {
		set.Record(ep, ErrClassProviderTransient, at.Add(time.Duration(i)*time.Minute))
	}
	openAt := at.Add(2 * time.Minute)
	if set.IsAvailableFor(ep, "", openAt) {
		t.Fatal("open endpoint must not be available")
	}
	if set.ProbeBlockedForCandidates([]string{ep}, openAt) {
		t.Fatal("open endpoint is in cooldown, not probe-blocked")
	}
	if adm := set.AdmitEndpoint(ep, "att-1", openAt); adm.Allowed || adm.Lease.Valid() {
		t.Fatal("cannot claim probe while cooldown is still active")
	}

	// Once cooldown expires, endpoint enters half-open and allows a single probe.
	readyAt := openAt.Add(5 * time.Minute)
	if !set.IsAvailableFor(ep, "", readyAt) || set.ProbeBlockedForCandidates([]string{ep}, readyAt) {
		t.Fatal("expired breaker should allow initial probe")
	}
	adm1 := set.AdmitFirstCandidate([]string{ep, backup}, "att-1", readyAt)
	if !adm1.Allowed || !adm1.Lease.Valid() || adm1.Lease.Endpoint != ep {
		t.Fatalf("expected AdmitFirstCandidate to reserve half-open endpoint, got %+v", adm1)
	}
	if !set.IsAvailableFor(ep, "att-1", readyAt) {
		t.Fatal("probe owner must still see endpoint as available")
	}
	if set.IsAvailableFor(ep, "att-2", readyAt) || set.IsAvailableFor(ep, "", readyAt) {
		t.Fatal("other attempts must not use endpoint while half-open probe is in flight")
	}
	if !set.ProbeBlockedForCandidates([]string{ep}, readyAt) {
		t.Fatal("single-endpoint selection should be probe-blocked while probe is in flight")
	}
	if set.ProbeBlockedForCandidates([]string{ep, backup}, readyAt) {
		t.Fatal("pool with healthy backup must not be probe-blocked")
	}
	if adm2 := set.AdmitEndpoint(ep, "att-2", readyAt); adm2.Allowed || adm2.Lease.Valid() {
		t.Fatalf("second attempt must not steal active probe slot: %+v", adm2)
	}

	// Releasing without success keeps half-open active so the next attempt can probe.
	if !set.ReleaseProbeLease(adm1.Lease) {
		t.Fatal("expected ReleaseProbeLease to report released reservation")
	}
	if set.ReleaseProbeLease(adm1.Lease) {
		t.Fatal("second ReleaseProbeLease must be a no-op")
	}
	if set.ProbeBlockedForCandidates([]string{ep}, readyAt) || !set.IsAvailableFor(ep, "att-2", readyAt) {
		t.Fatal("endpoint should accept next probe after release")
	}
	if adm2 := set.AdmitEndpoint(ep, "att-2", readyAt); !adm2.Allowed || !adm2.Lease.Valid() {
		t.Fatalf("expected second attempt to claim probe after release, got %+v", adm2)
	}

	// Recovery clears half-open so concurrent work is no longer gated.
	set.RecordReviewSuccess(ep)
	if set.ProbeBlockedForCandidates([]string{ep}, readyAt) {
		t.Fatal("recovered endpoint must not stay half-open")
	}
	if adm3 := set.AdmitEndpoint(ep, "att-3", readyAt); !adm3.Allowed || adm3.Lease.Valid() {
		t.Fatalf("recovered endpoint should admit without probe lease, got %+v", adm3)
	}

	// Auth cooldown also uses half-open probing and clears on auth success.
	authAt := readyAt.Add(time.Minute)
	set.RecordAuth(ep, false, authAt)
	afterAuth := authAt.Add(DefaultAuthCooldown)
	if admAuth := set.AdmitEndpoint(ep, "att-auth", afterAuth); !admAuth.Allowed || !admAuth.Lease.Valid() {
		t.Fatalf("expected auth cooldown expiry to require half-open probe, got %+v", admAuth)
	}
	if !set.ProbeBlockedForCandidates([]string{ep}, afterAuth) {
		t.Fatal("expected auth probe to block concurrent waiters")
	}
	if !set.RecordAuth(ep, true, afterAuth.Add(time.Second)) {
		t.Fatal("auth recovery clearing active probe must notify scheduler")
	}
	if set.ProbeBlockedForCandidates([]string{ep}, afterAuth.Add(time.Second)) {
		t.Fatal("auth recovery must clear probe gate")
	}
}

func TestBreakerRateLimitAfterPriorTripHonorsRetryAfterAndEscalatesAtThreshold(t *testing.T) {
	set := NewBreakerSet()
	at := testNow
	const ep = "p1/flaky"

	// Trip breaker once (5m cooldown).
	for i := range 3 {
		set.Record(ep, ErrClassProviderTransient, at.Add(time.Duration(i)*time.Minute))
	}
	expired := at.Add(2*time.Minute + 5*time.Minute + time.Second)

	// An already-expired RetryAfterAt must not re-cool or escalate the endpoint.
	stale429 := &llm.HTTPError{
		StatusCode:   429,
		RetryAfter:   30 * time.Second,
		RetryAfterAt: expired.Add(-time.Minute),
	}
	set.RecordError(ep, stale429, ClassifyError(stale429), expired)
	if !set.IsHealthy(ep, expired) {
		t.Fatalf("expired RetryAfterAt reopened breaker until %v", set.OpenUntil(ep, expired))
	}

	// A single live 429 after cooldown honors its 30s Retry-After instead of
	// jumping straight to an escalated 10m cooldown.
	rl := &llm.HTTPError{StatusCode: 429, RetryAfter: 30 * time.Second}
	set.RecordError(ep, rl, ClassifyError(rl), expired)
	if got := set.OpenUntil(ep, expired); !got.Equal(expired.Add(30 * time.Second)) {
		t.Fatalf("single post-trip 429 OpenUntil = %v, want %v (30s Retry-After)", got, expired.Add(30*time.Second))
	}

	// If rate limits persist across 3 failures in the sliding window, the
	// breaker escalates to 10m (2x prior 5m cooldown).
	t2 := expired.Add(time.Minute)
	set.RecordError(ep, rl, ClassifyError(rl), t2)
	if got := set.OpenUntil(ep, t2); !got.Equal(t2.Add(30 * time.Second)) {
		t.Fatalf("2nd post-trip 429 OpenUntil = %v, want %v", got, t2.Add(30*time.Second))
	}
	t3 := expired.Add(2 * time.Minute)
	set.RecordError(ep, rl, ClassifyError(rl), t3)
	if got := set.OpenUntil(ep, t3); !got.Equal(t3.Add(10 * time.Minute)) {
		t.Fatalf("3rd persistent 429 OpenUntil = %v, want escalated 10m (%v)", got, t3.Add(10*time.Minute))
	}
}
