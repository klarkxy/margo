package policy

import (
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/state"
)

func TestBatchRetryLimits(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	in := Input{Now: now, Me: "me", LastFinishedID: "failed", AutoPost: true, Request: &state.Request{ID: "request", Via: "batch_retry", Head: "abc", BatchAttemptID: "failed", BatchAccount: "Me", Params: state.ReviewParams{Fresh: true}}}
	d := Decide(in)
	if d.Action != ActionRun || d.Head != "abc" || d.Params.Fresh || d.Trigger != TriggerBatchRetry {
		t.Fatal(d)
	}
	if ok, _ := ShouldAutoPost(in, d.Trigger); ok {
		t.Fatal("batch retry may publish")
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
