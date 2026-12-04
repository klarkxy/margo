package api

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/klarkxy/margo/internal/store"
)

func TestBuildMetricsCachesTerminalJobUsage(t *testing.T) {
	resetJobUsageCache()
	t.Cleanup(resetJobUsageCache)

	dir := t.TempDir()
	usagePath := filepath.Join(dir, "usage.json")
	if err := os.WriteFile(usagePath, []byte(`{"total":{"uncached_input":100,"cache_read":400,"output":50}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	jobs := []store.Job{{
		ID:     1,
		Repo:   "klarkxy/margo",
		Model:  "auto/grok-4.7",
		Status: store.JobStatusDone,
		LogDir: dir,
	}}

	m1 := buildMetrics(jobs, nil, nil)
	if m1.Usage.Output != 50 || m1.Usage.CacheRead != 400 {
		t.Fatalf("unexpected first metrics: %+v", m1.Usage)
	}
	// Remove usage.json from disk; terminal job must serve from memory cache without re-reading disk.
	if err := os.Remove(usagePath); err != nil {
		t.Fatal(err)
	}
	m2 := buildMetrics(jobs, nil, nil)
	if m2.Usage.Output != 50 || m2.Usage.CacheRead != 400 {
		t.Fatalf("expected cached usage after file removal, got %+v", m2.Usage)
	}
}
