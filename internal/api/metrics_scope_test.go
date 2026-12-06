package api

import (
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/store"
)

func TestBuildMetricsSuccessRateAndUsageCoverage(t *testing.T) {
	resetJobUsageCache()
	t.Cleanup(resetJobUsageCache)

	writeUsage := func(u llm.Usage) string {
		t.Helper()
		dir := t.TempDir()
		data, err := json.Marshal(review.UsageReport{Total: u})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "usage.json"), data, 0o600); err != nil {
			t.Fatal(err)
		}
		return dir
	}

	now := time.Now().UTC()
	started := now.Add(-10 * time.Second)
	finished := now

	doneWithUsage := writeUsage(llm.Usage{UncachedInput: 100, CacheRead: 300, Output: 200})
	canceledWithUsage := writeUsage(llm.Usage{UncachedInput: 50, Output: 50})
	corruptUsageDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(corruptUsageDir, "usage.json"), []byte("{not-json"), 0o600); err != nil {
		t.Fatal(err)
	}

	jobs := []store.Job{
		{ID: 1, Repo: "o/r", Number: 1, Model: "m1", Status: store.JobStatusDone, LogDir: doneWithUsage, CreatedAt: now, StartedAt: &started, FinishedAt: &finished},
		{ID: 2, Repo: "o/r", Number: 2, Model: "m1", Status: store.JobStatusDone, LogDir: t.TempDir(), CreatedAt: now, StartedAt: &started, FinishedAt: &finished},
		{ID: 3, Repo: "o/r", Number: 3, Model: "m1", Status: store.JobStatusDone, LogDir: corruptUsageDir, CreatedAt: now},
		{ID: 4, Repo: "o/r", Number: 4, Model: "m1", Status: store.JobStatusError, LogDir: "", CreatedAt: now},
		{ID: 5, Repo: "o/r", Number: 5, Model: "m1", Status: store.JobStatusQueued, CreatedAt: now},
		{ID: 6, Repo: "o/r", Number: 6, Model: "m1", Status: store.JobStatusRunning, CreatedAt: now},
		{ID: 7, Repo: "o/r", Number: 7, Model: "m1", Status: store.JobStatusCanceled, LogDir: canceledWithUsage, CreatedAt: now},
		{ID: 8, Repo: "o/r", Number: 8, Model: "m1", Status: store.JobStatusCanceled, CreatedAt: now},
		{ID: 9, Repo: "o/r", Number: 9, Model: "m1", Status: store.JobStatusDiscarded, CreatedAt: now},
	}

	m := buildMetrics(jobs, nil, nil)

	if m.TotalJobs != 9 || m.DoneJobs != 3 || m.ErrorJobs != 1 || m.QueuedJobs != 1 || m.RunningJobs != 1 || m.CanceledJobs != 2 || m.DiscardedJobs != 1 {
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
	hasUsageByID := map[int64]bool{}
	for _, r := range m.Recent {
		hasUsageByID[r.JobID] = r.HasUsage
	}
	if !hasUsageByID[1] || !hasUsageByID[7] {
		t.Fatalf("expected jobs 1 and 7 to have HasUsage=true: %+v", hasUsageByID)
	}
	if hasUsageByID[2] || hasUsageByID[3] || hasUsageByID[4] {
		t.Fatalf("expected jobs 2, 3, 4 to have HasUsage=false: %+v", hasUsageByID)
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

	m := buildMetrics(nil, doctor, errors.New("load doctor: api_key=sk-topsecret99999999"))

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
