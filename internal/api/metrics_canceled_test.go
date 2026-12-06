package api

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/store"
)

func TestBuildMetricsIncludesCanceledJobsWithUsageInRecent(t *testing.T) {
	resetJobUsageCache()
	t.Cleanup(resetJobUsageCache)

	usedDir := t.TempDir()
	rep := review.UsageReport{
		Total: llm.Usage{UncachedInput: 120, CacheRead: 480, Output: 60},
	}
	data, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(usedDir, "usage.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}

	emptyDir := t.TempDir()
	emptyData, err := json.Marshal(review.UsageReport{})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(emptyDir, "usage.json"), emptyData, 0o600); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	jobs := []store.Job{
		{ID: 1, Repo: "o/r", Number: 10, Model: "claude-sonnet-4-5", Status: store.JobStatusCanceled, LogDir: usedDir, CreatedAt: now},
		{ID: 2, Repo: "o/r", Number: 11, Model: "claude-sonnet-4-5", Status: store.JobStatusCanceled, LogDir: emptyDir, CreatedAt: now},
		{ID: 3, Repo: "o/r", Number: 12, Model: "claude-sonnet-4-5", Status: store.JobStatusDone, CreatedAt: now},
	}

	m := buildMetrics(jobs, nil, nil)
	if len(m.Recent) != 2 {
		t.Fatalf("len(Recent) = %d, want 2 (canceled with usage + done); got %+v", len(m.Recent), m.Recent)
	}
	if m.Recent[0].JobID != 1 || m.Recent[0].Status != store.JobStatusCanceled || m.Recent[0].Usage != rep.Total {
		t.Fatalf("Recent[0] = %+v, want job 1 canceled with usage %+v", m.Recent[0], rep.Total)
	}
	if m.Recent[1].JobID != 3 || m.Recent[1].Status != store.JobStatusDone {
		t.Fatalf("Recent[1] = %+v, want job 3 done", m.Recent[1])
	}
}
