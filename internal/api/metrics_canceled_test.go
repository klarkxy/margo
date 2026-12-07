package api

import (
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/store"
)

func TestBuildMetricsIncludesCanceledJobsWithUsageInRecent(t *testing.T) {
	db, seed := seedMetricsDB(t)
	now := time.Now().UTC()
	usage := store.JobUsage{UncachedInput: 120, CacheRead: 480, Output: 60}
	seed(metricsJobSeed{ID: 1, Repo: "o/r", Number: 10, Model: "claude-sonnet-4-5", Status: store.JobStatusCanceled, CreatedAt: now, Usage: usage, Recorded: true})
	seed(metricsJobSeed{ID: 2, Repo: "o/r", Number: 11, Model: "claude-sonnet-4-5", Status: store.JobStatusCanceled, CreatedAt: now, Recorded: true})
	seed(metricsJobSeed{ID: 3, Repo: "o/r", Number: 12, Model: "claude-sonnet-4-5", Status: store.JobStatusDone, CreatedAt: now})

	m, err := buildMetrics(db, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Recent) != 2 {
		t.Fatalf("len(Recent) = %d, want 2 (canceled with usage + done); got %+v", len(m.Recent), m.Recent)
	}
	if m.Recent[0].JobID != 3 || m.Recent[0].Status != store.JobStatusDone {
		t.Fatalf("Recent[0] = %+v, want job 3 done (newest first)", m.Recent[0])
	}
	if m.Recent[1].JobID != 1 || m.Recent[1].Status != store.JobStatusCanceled || m.Recent[1].Usage != (llm.Usage{UncachedInput: 120, CacheRead: 480, Output: 60}) {
		t.Fatalf("Recent[1] = %+v, want job 1 canceled with usage %+v", m.Recent[1], usage)
	}
}
