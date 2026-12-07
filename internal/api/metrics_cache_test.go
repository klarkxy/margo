package api

import (
	"testing"

	"github.com/klarkxy/margo/internal/store"
)

func TestBuildMetricsServesTerminalJobUsageWithoutLogFiles(t *testing.T) {
	db, seed := seedMetricsDB(t)
	seed(metricsJobSeed{
		ID:       1,
		Repo:     "klarkxy/margo",
		Model:    "auto/grok-4.7",
		Status:   store.JobStatusDone,
		Usage:    store.JobUsage{UncachedInput: 100, CacheRead: 400, Output: 50},
		Recorded: true,
	})

	m, err := buildMetrics(db, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if m.Usage.Output != 50 || m.Usage.CacheRead != 400 {
		t.Fatalf("unexpected metrics: %+v", m.Usage)
	}
	// The durable columns carry usage even though no usage.json exists.
	m2, err := buildMetrics(db, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if m2.Usage.Output != 50 || m2.Usage.CacheRead != 400 {
		t.Fatalf("expected durable usage without log files, got %+v", m2.Usage)
	}
}
