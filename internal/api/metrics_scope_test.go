package api

import (
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func metricAttempt(id, outcome, model string, started, finished time.Time, usage *state.Usage) engine.AttemptView {
	return engine.AttemptView{
		ID: id, PR: "o/r#1", Head: "h", Trigger: "watch", Model: model,
		StartedAt: started, FinishedAt: finished, Outcome: outcome, Usage: usage,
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
	// Recent: finished attempts plus canceled ones with usage content.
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
	// model-a has 500 output (including 400 reasoning): Total() = 600.
	// model-b has 700 output (0 reasoning): Total() = 800.
	// Double-counting Reasoning would wrongly rank model-a (1000) ahead of model-b (800).
	attempts := []engine.AttemptView{
		metricAttempt("0000000000001aaa", state.OutcomeSucceeded, "model-a", started, now, &state.Usage{UncachedInput: 100, Output: 500, Reasoning: 400}),
		metricAttempt("0000000000002aaa", state.OutcomeSucceeded, "model-b", started, now, &state.Usage{UncachedInput: 100, Output: 700, Reasoning: 0}),
	}
	m := buildMetrics(attempts, nil, nil, nil)
	if len(m.ByModel) != 2 || m.ByModel[0].Model != "model-b" {
		t.Fatalf("ByModel order = %+v, want model-b first (Total=800 > 600)", m.ByModel)
	}
}
