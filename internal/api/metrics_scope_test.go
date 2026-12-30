package api

import (
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func metricAttempt(id, outcome, model string, started, finished time.Time, usage *state.Usage) engine.AttemptView {
	return engine.AttemptView{
		ID: id, PR: "acme/app#1", Head: "h", Trigger: "watch", Model: model,
		StartedAt: started, FinishedAt: finished, Outcome: outcome, Usage: usage,
	}
}

func TestAttemptViewCanceled(t *testing.T) {
	var nilAttempt *engine.AttemptView
	if nilAttempt.Canceled() {
		t.Fatal("nil AttemptView should not be canceled")
	}
	cases := []struct {
		name    string
		attempt engine.AttemptView
		want    bool
	}{
		{"stopped", engine.AttemptView{Outcome: state.OutcomeStopped}, true},
		{"failed canceled class", engine.AttemptView{Outcome: state.OutcomeFailed, ErrorClass: policy.ErrClassCanceled}, true},
		{"failed transient class", engine.AttemptView{Outcome: state.OutcomeFailed, ErrorClass: policy.ErrClassProviderTransient}, false},
		{"failed empty class", engine.AttemptView{Outcome: state.OutcomeFailed}, false},
		{"timed out canceled class", engine.AttemptView{Outcome: state.OutcomeTimedOut, ErrorClass: policy.ErrClassCanceled}, false},
		{"interrupted", engine.AttemptView{Outcome: state.OutcomeInterrupted}, false},
		{"superseded", engine.AttemptView{Outcome: state.OutcomeSuperseded}, false},
		{"succeeded", engine.AttemptView{Outcome: state.OutcomeSucceeded}, false},
		{"running", engine.AttemptView{}, false},
	}
	for _, tc := range cases {
		if got := tc.attempt.Canceled(); got != tc.want {
			t.Errorf("%s: Canceled() = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestRetryMetricsDistinguishRecoveryFromCancellation(t *testing.T) {
	now := time.Date(2026, 12, 24, 13, 0, 0, 0, time.UTC)
	failure := metricAttempt("failed", state.OutcomeFailed, "gateway/model", now, now, nil)
	failure.ErrorClass = policy.ErrClassProviderTransient
	retry := metricAttempt("second", state.OutcomeFailed, "gateway/model", now, now, nil)
	retry.Retry = 1
	success := metricAttempt("recovered", state.OutcomeSucceeded, "gateway/model", now, now, nil)
	success.Retry = 2
	canceled := metricAttempt("legacy", state.OutcomeFailed, "gateway/model", now, now, &state.Usage{Output: 27})
	canceled.ErrorClass, canceled.Retry = policy.ErrClassCanceled, 1
	canceledNoUsage := metricAttempt("legacy-empty", state.OutcomeFailed, "gateway/model", now, now, nil)
	canceledNoUsage.ErrorClass, canceledNoUsage.Retry = policy.ErrClassCanceled, 1
	waiting := metricAttempt("running", "", "gateway/model", now, time.Time{}, nil)
	waiting.Retry = 1

	metrics := buildMetricsForWindow(
		[]engine.AttemptView{failure, retry, success, canceled, canceledNoUsage, waiting},
		nil, nil, nil, MetricsRangeToday, now.Add(-time.Minute), now,
	)
	if metrics.RetryJobs != 2 || metrics.RetrySucceeded != 1 || metrics.DoneJobs != 1 || metrics.ErrorJobs != 2 ||
		metrics.CanceledJobs != 2 || metrics.RunningJobs != 1 || math.Abs(metrics.SuccessRate-1.0/3.0) > 1e-9 ||
		metrics.Usage.Output != 27 || len(metrics.ByModel) != 1 || metrics.ByModel[0].Errors != 2 || metrics.ByModel[0].Runs != 4 ||
		len(metrics.ByRepo) != 1 || metrics.ByRepo[0].Errors != 2 || metrics.ByRepo[0].Runs != 4 {
		t.Fatalf("wrong retry attribution: %+v", metrics)
	}
	if len(metrics.Recent) != 4 || metrics.Recent[3].AttemptID != "legacy" || metrics.Recent[3].Status != "canceled" {
		t.Fatalf("unexpected recent metrics: %+v", metrics.Recent)
	}

	raw, err := json.Marshal(metrics)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"retry_jobs":2`) || !strings.Contains(string(raw), `"retry_succeeded":1`) {
		t.Fatalf("missing retry fields in JSON: %s", raw)
	}
	zeroRaw, err := json.Marshal(buildMetrics(nil, nil, nil, nil))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(zeroRaw), `"retry_jobs"`) || strings.Contains(string(zeroRaw), `"retry_succeeded"`) {
		t.Fatalf("expected zero retry fields to omit in JSON: %s", zeroRaw)
	}

	var reviews int
	var tokens int64
	for _, bucket := range metrics.Trend {
		reviews += bucket.Reviews
		tokens += bucket.Tokens
	}
	if reviews != 3 || tokens != 27 {
		t.Fatalf("unexpected trend buckets (reviews=%d, tokens=%d): %v", reviews, tokens, metrics.Trend)
	}

	view := engine.PRView{Current: &engine.RunStatus{State: "failed", Reason: string(policy.ReasonFailed), LastFailure: &canceled}}
	if status := DescribePull(view, nil); status.State != "skipped" || status.Reason != string(policy.ReasonCanceled) || status.Attention != "" {
		t.Fatalf("canceled without draft: %+v", status)
	}
	if status := DescribePull(view, &store.DraftSummary{ID: "unpublished", Status: store.DraftOpen}); status.State != "draft" || status.Attention != "draft" || status.Reason != string(policy.ReasonCanceled) {
		t.Fatalf("canceled with open draft: %+v", status)
	}
	if status := DescribePull(view, &store.DraftSummary{ID: "posted", Status: store.DraftPosted}); status.State != "skipped" || status.Attention != "" || status.Reason != string(policy.ReasonCanceled) {
		t.Fatalf("canceled with posted draft: %+v", status)
	}

	interrupted := metricAttempt("budget", state.OutcomeInterrupted, "gateway/model", now, now, nil)
	exhaustedView := engine.PRView{Current: &engine.RunStatus{
		State:       "failed",
		Reason:      "retry_time_exhausted",
		LastFailure: &canceled,
		Latest:      &interrupted,
	}}
	if status := DescribePull(exhaustedView, nil); status.State != "failed" || status.Attention != "failed" || status.Reason != "retry_time_exhausted" {
		t.Fatalf("interrupted budget exhaustion masked by older canceled attempt: %+v", status)
	}
}

func TestBuildMetricsSuccessRateAndUsageCoverage(t *testing.T) {
	now := time.Now().UTC()
	started := now.Add(-10 * time.Second)
	finished := now
	attempts := []engine.AttemptView{
		metricAttempt("0000000000009aaa", state.OutcomeSucceeded, "m1", started, finished, &state.Usage{UncachedInput: 100, CacheRead: 300, Output: 200}),
		metricAttempt("0000000000008aaa", state.OutcomeSucceeded, "m1", started, finished, nil),
		metricAttempt("0000000000007aaa", state.OutcomeSucceeded, "m1", now, now, nil),
		metricAttempt("0000000000006aaa", state.OutcomeFailed, "m1", now, now, nil),
		metricAttempt("0000000000005aaa", "", "m1", now, time.Time{}, nil),
		metricAttempt("0000000000004aaa", state.OutcomeStopped, "m1", now, now, &state.Usage{UncachedInput: 50, Output: 50}),
		metricAttempt("0000000000003aaa", state.OutcomeSuperseded, "m1", now, now, nil),
	}

	m := buildMetrics(attempts, nil, nil, nil)

	if m.TotalJobs != 7 || m.DoneJobs != 3 || m.ErrorJobs != 1 || m.RunningJobs != 1 || m.CanceledJobs != 2 || m.DiscardedJobs != 0 {
		t.Fatalf("unexpected job counts: %+v", m)
	}
	wantRate := 3.0 / 4.0
	if math.Abs(m.SuccessRate-wantRate) > 1e-9 {
		t.Fatalf("SuccessRate = %v, want %v (done/(done+error))", m.SuccessRate, wantRate)
	}
	if m.UsageJobs != 2 || m.FinishedUsageJobs != 1 || m.MissingUsageJobs != 3 {
		t.Fatalf("usage coverage = %d total / %d finished / %d missing, want 2 / 1 / 3", m.UsageJobs, m.FinishedUsageJobs, m.MissingUsageJobs)
	}
	if len(m.ByModel) != 1 || m.ByModel[0].UsageRuns != 2 {
		t.Fatalf("ByModel usage runs = %+v, want UsageRuns=2", m.ByModel)
	}
	if len(m.ByRepo) != 1 || m.ByRepo[0].UsageRuns != 2 {
		t.Fatalf("ByRepo usage runs = %+v, want UsageRuns=2", m.ByRepo)
	}
	if len(m.Recent) != 5 {
		t.Fatalf("len(Recent) = %d, want 5", len(m.Recent))
	}
	hasUsageByID := map[string]bool{}
	for _, r := range m.Recent {
		hasUsageByID[r.AttemptID] = r.HasUsage
	}
	if !hasUsageByID["0000000000009aaa"] || !hasUsageByID["0000000000004aaa"] {
		t.Fatalf("expected first and stopped attempt to have HasUsage=true: %+v", hasUsageByID)
	}
	if hasUsageByID["0000000000008aaa"] || hasUsageByID["0000000000006aaa"] {
		t.Fatalf("expected usage-less attempts to have HasUsage=false: %+v", hasUsageByID)
	}
}

func TestBuildMetricsSanitizesDoctorErrorsAndPreservesMetadata(t *testing.T) {
	checked := time.Date(2026, 12, 6, 10, 30, 0, 0, time.UTC)
	doctor := []store.DoctorResult{
		{
			Provider:  "openai",
			Model:     "gpt-5",
			Protocol:  llm.ProtocolOpenAIResponses,
			SystemOK:  true,
			ToolsOK:   false,
			CacheOK:   false,
			Error:     "tool check: HTTP 401 Authorization: Bearer sk-secret1234567890abcdef\nsecond line",
			CheckedAt: checked,
		},
	}

	m := buildMetrics(nil, nil, doctor, errors.New("load doctor: api_key=sk-topsecret99999999"))

	if len(m.Doctor) != 1 {
		t.Fatalf("len(Doctor) = %d, want 1", len(m.Doctor))
	}
	dr := m.Doctor[0]
	if dr.Protocol != llm.ProtocolOpenAIResponses || !dr.CheckedAt.Equal(checked) {
		t.Fatalf("doctor metadata not preserved: %+v", dr)
	}
	if strings.Contains(dr.Error, "sk-secret1234567890abcdef") || !strings.Contains(dr.Error, "[REDACTED]") {
		t.Fatalf("doctor error not sanitized: %q", dr.Error)
	}
	if strings.Contains(m.DoctorError, "sk-topsecret99999999") || !strings.Contains(m.DoctorError, "[REDACTED]") {
		t.Fatalf("doctor load error not sanitized: %q", m.DoctorError)
	}
}

func TestBuildMetricsDoesNotDoubleCountReasoningInModelSort(t *testing.T) {
	now := time.Now().UTC()
	started := now.Add(-10 * time.Second)
	attempts := []engine.AttemptView{
		metricAttempt("0000000000001aaa", state.OutcomeSucceeded, "model-a", started, now, &state.Usage{UncachedInput: 100, Output: 500, Reasoning: 400}),
		metricAttempt("0000000000002aaa", state.OutcomeSucceeded, "model-b", started, now, &state.Usage{UncachedInput: 100, Output: 700, Reasoning: 0}),
	}
	m := buildMetrics(attempts, nil, nil, nil)
	if len(m.ByModel) != 2 || m.ByModel[0].Model != "model-b" {
		t.Fatalf("ByModel order = %+v, want model-b first (Total=800 > 600)", m.ByModel)
	}
}

func TestResolveMetricsWindow(t *testing.T) {
	loc := time.FixedZone("UTC+8", 8*3600)
	// Thursday, 2026-12-24 13:09:00+08:00
	thu := time.Date(2026, 12, 24, 13, 9, 0, 0, loc)

	name, since, until, ok := resolveMetricsWindow("", thu)
	if !ok || name != MetricsRangeAll || !since.IsZero() || !until.IsZero() {
		t.Fatalf("empty range = (%q, %v, %v, %v)", name, since, until, ok)
	}

	name, since, until, ok = resolveMetricsWindow("TODAY", thu)
	wantToday := time.Date(2026, 12, 24, 0, 0, 0, 0, loc)
	if !ok || name != MetricsRangeToday || !since.Equal(wantToday) || !until.Equal(thu) {
		t.Fatalf("today = (%q, %v, %v, %v), want %v", name, since, until, ok, wantToday)
	}

	name, since, until, ok = resolveMetricsWindow(MetricsRange24h, thu)
	if !ok || name != MetricsRange24h || !since.Equal(thu.Add(-24*time.Hour)) || !until.Equal(thu) {
		t.Fatalf("24h = (%q, %v, %v, %v)", name, since, until, ok)
	}

	name, since, until, ok = resolveMetricsWindow(MetricsRangeWeek, thu)
	wantMon := time.Date(2026, 12, 21, 0, 0, 0, 0, loc)
	if !ok || name != MetricsRangeWeek || !since.Equal(wantMon) || !until.Equal(thu) {
		t.Fatalf("week(thu) = (%q, %v, %v, %v), want %v", name, since, until, ok, wantMon)
	}

	// Sunday belongs to the week starting the prior Monday.
	sun := time.Date(2026, 12, 27, 10, 0, 0, 0, loc)
	_, sinceSun, _, ok := resolveMetricsWindow(MetricsRangeWeek, sun)
	if !ok || !sinceSun.Equal(wantMon) {
		t.Fatalf("week(sun) since = %v, want %v", sinceSun, wantMon)
	}

	// Wednesday Jan 1 crosses back into prior year's Monday Dec 30.
	newYear := time.Date(2025, 1, 1, 9, 0, 0, 0, loc)
	wantNewYearMon := time.Date(2024, 12, 30, 0, 0, 0, 0, loc)
	_, sinceNY, _, ok := resolveMetricsWindow(MetricsRangeWeek, newYear)
	if !ok || !sinceNY.Equal(wantNewYearMon) {
		t.Fatalf("week(jan1) since = %v, want %v", sinceNY, wantNewYearMon)
	}

	name, since, until, ok = resolveMetricsWindow(MetricsRange7d, thu)
	if !ok || name != MetricsRange7d || !since.Equal(thu.Add(-7*24*time.Hour)) || !until.Equal(thu) {
		t.Fatalf("7d = (%q, %v, %v, %v)", name, since, until, ok)
	}

	name, since, until, ok = resolveMetricsWindow(MetricsRangeMonth, thu)
	wantMonth := time.Date(2026, 12, 1, 0, 0, 0, 0, loc)
	if !ok || name != MetricsRangeMonth || !since.Equal(wantMonth) || !until.Equal(thu) {
		t.Fatalf("month = (%q, %v, %v, %v), want %v", name, since, until, ok, wantMonth)
	}

	name, since, until, ok = resolveMetricsWindow(MetricsRange30d, thu)
	if !ok || name != MetricsRange30d || !since.Equal(thu.Add(-30*24*time.Hour)) || !until.Equal(thu) {
		t.Fatalf("30d = (%q, %v, %v, %v)", name, since, until, ok)
	}

	if _, _, _, ok := resolveMetricsWindow("invalid", thu); ok {
		t.Fatal("expected invalid range to fail")
	}
}

func TestBuildMetricsForWindowSlicing(t *testing.T) {
	loc := time.FixedZone("UTC+8", 8*3600)
	// Thursday 2026-12-24 13:00+08:00
	now := time.Date(2026, 12, 24, 13, 0, 0, 0, loc)
	mk := func(id, repo, model, outcome string, started, finished time.Time, tokens int) engine.AttemptView {
		return engine.AttemptView{
			ID:         id,
			PR:         repo + "#1",
			Head:       "h",
			Trigger:    "watch",
			Model:      model,
			StartedAt:  started,
			FinishedAt: finished,
			Outcome:    outcome,
			Usage:      &state.Usage{UncachedInput: tokens},
		}
	}

	attempts := []engine.AttemptView{
		// Running right now (today)
		mk("a-running", "o/today", "m-today", "", now.Add(-5*time.Minute), time.Time{}, 10),
		// Finished today 2h ago (today)
		mk("a-today", "o/today", "m-today", state.OutcomeSucceeded, now.Add(-2*time.Hour-time.Minute), now.Add(-2*time.Hour), 100),
		// Started yesterday 23:55, finished today 00:05 (counts in today via FinishedAt)
		mk("a-midnight", "o/today", "m-today", state.OutcomeSucceeded, time.Date(2026, 12, 23, 23, 55, 0, 0, loc), time.Date(2026, 12, 24, 0, 5, 0, 0, loc), 50),
		// Yesterday evening 18h ago (in 24h, week, 7d, month, 30d; NOT today)
		mk("a-24h", "o/day", "m-day", state.OutcomeFailed, now.Add(-18*time.Hour-time.Minute), now.Add(-18*time.Hour), 200),
		// Monday Dec 21 10:00 (in week, 7d, month, 30d; NOT 24h)
		mk("a-week", "o/week", "m-week", state.OutcomeSucceeded, time.Date(2026, 12, 21, 9, 59, 0, 0, loc), time.Date(2026, 12, 21, 10, 0, 0, 0, loc), 400),
		// 5 days ago Dec 19 (in 7d, month, 30d; NOT week)
		mk("a-7d", "o/7d", "m-7d", state.OutcomeSucceeded, now.Add(-5*24*time.Hour-time.Minute), now.Add(-5*24*time.Hour), 800),
		// Dec 5 (in month, 30d; NOT 7d)
		mk("a-month", "o/month", "m-month", state.OutcomeSucceeded, time.Date(2026, 12, 5, 10, 0, 0, 0, loc), time.Date(2026, 12, 5, 10, 1, 0, 0, loc), 1600),
		// Nov 28 (26 days ago: in 30d; NOT month)
		mk("a-30d", "o/30d", "m-30d", state.OutcomeSucceeded, time.Date(2026, 11, 28, 10, 0, 0, 0, loc), time.Date(2026, 11, 28, 10, 1, 0, 0, loc), 3200),
		// Nov 1 (53 days ago: only in all)
		mk("a-old", "o/old", "m-old", state.OutcomeSucceeded, time.Date(2026, 11, 1, 10, 0, 0, 0, loc), time.Date(2026, 11, 1, 10, 1, 0, 0, loc), 6400),
		// Finished after until (excluded from bounded ranges, included in all)
		mk("a-future", "o/future", "m-future", state.OutcomeSucceeded, now.Add(time.Second), now.Add(2*time.Second), 12800),
	}
	doctor := []store.DoctorResult{{Provider: "p", Model: "m", SystemOK: true, ToolsOK: true, CacheOK: true}}

	cases := []struct {
		rng       string
		wantJobs  int
		wantTok   int
		wantSince bool
	}{
		{MetricsRangeToday, 3, 160, true},
		{MetricsRange24h, 4, 360, true},
		{MetricsRangeWeek, 5, 760, true},
		{MetricsRange7d, 6, 1560, true},
		{MetricsRangeMonth, 7, 3160, true},
		{MetricsRange30d, 8, 6360, true},
		{MetricsRangeAll, 10, 25560, false},
	}

	for _, tc := range cases {
		t.Run(tc.rng, func(t *testing.T) {
			name, since, until, ok := resolveMetricsWindow(tc.rng, now)
			if !ok {
				t.Fatalf("resolveMetricsWindow(%q) failed", tc.rng)
			}
			got := buildMetricsForWindow(attempts, nil, doctor, nil, name, since, until)
			if got.Range != tc.rng {
				t.Fatalf("Range = %q, want %q", got.Range, tc.rng)
			}
			if (got.RangeSince != nil) != tc.wantSince || (got.RangeUntil != nil) != tc.wantSince {
				t.Fatalf("bounds presence = (%v, %v), want %v", got.RangeSince != nil, got.RangeUntil != nil, tc.wantSince)
			}
			if got.TotalJobs != tc.wantJobs {
				t.Fatalf("TotalJobs = %d, want %d", got.TotalJobs, tc.wantJobs)
			}
			if got.Usage.Total() != tc.wantTok {
				t.Fatalf("Usage.Total() = %d, want %d", got.Usage.Total(), tc.wantTok)
			}
			if len(got.Doctor) != 1 {
				t.Fatalf("Doctor results dropped for range %q: %+v", tc.rng, got.Doctor)
			}
		})
	}
}
