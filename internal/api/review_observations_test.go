package api

import (
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/state"
)

func TestReviewObservationsByRevisionAndWindow(t *testing.T) {
	start := time.Date(2025, 1, 1, 8, 0, 0, 0, time.UTC)
	row := func(id, status string, n int, usage *state.Usage) engine.AttemptView {
		at := start.Add(time.Duration(n) * time.Minute)
		return metricAttempt(id, status, "gateway/model", at, at.Add(time.Second), usage)
	}
	u := &state.Usage{UncachedInput: 10, Output: 4, Reasoning: 2}
	attempts := []engine.AttemptView{row("a", state.OutcomeFailed, 2, u), row("b", state.OutcomeSucceeded, 1, u),
		row("c", state.OutcomeTimedOut, 3, nil), row("d", state.OutcomeFailed, 4, u),
		row("e", state.OutcomeStopped, 5, u), row("f", state.OutcomeSucceeded, -2, u)}
	attempts[3].Head = "another"
	m := buildMetricsForWindow(attempts, nil, nil, nil, MetricsRangeToday, start, start.Add(time.Hour))
	got := m.Observations
	if got.FailedTokens != 28 || got.ReportedFailures != 2 || got.Timeouts != 1 || len(got.ModelFailures) != 1 || got.ModelFailures[0].Count != 3 || len(got.Repeated) != 1 {
		t.Fatalf("observations %+v", got)
	}
	r := got.Repeated[0]
	if r.PR != "acme/app#1" || r.Tokens != 28 || r.Reviews != 3 || r.Failed != 2 || r.Reported != 2 {
		t.Fatalf("repeats %+v", r)
	}
	later := row("g", state.OutcomeSucceeded, 6, u)
	later.ReviewLogin = "someone"
	attempts = append(attempts, later)
	got = reviewObservations(attempts)
	if len(got.ModelFailures) != 0 || len(got.Repeated) != 1 || got.Repeated[0].Reviews != 4 {
		t.Fatalf("ownership or streak %+v", got)
	}
}

func TestComparisonSkipsPartialDaysAndUnreportedUsage(t *testing.T) {
	from := time.Date(2025, 1, 1, 10, 0, 0, 0, time.UTC)
	until := from.AddDate(0, 0, 7)
	var attempts []engine.AttemptView
	for i := 0; i <= 7; i++ {
		ts := from.AddDate(0, 0, i)
		u := &state.Usage{UncachedInput: 100}
		if i == 0 || i == 7 {
			u.UncachedInput = 50000
		}
		if i == 6 {
			u.UncachedInput = 200
		}
		attempts = append(attempts, metricAttempt("id", state.OutcomeSucceeded, "m", ts.Add(-time.Second), ts, u))
	}
	m := buildMetricsForWindow(attempts, nil, nil, nil, MetricsRange7d, from, until)
	c := m.Observations.Comparison
	if c == nil || c.PreviousDays != 5 || c.PreviousTokens != 500 || c.Tokens != 200 || c.Day.Day() != 7 {
		t.Fatalf("comparison %+v", c)
	}
	m.MissingUsageJobs = 1
	if dailyComparison(m) != nil {
		t.Fatal("imputed missing usage")
	}
}
