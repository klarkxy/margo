package api

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/store"
)

type metricsJobSeed struct {
	ID         int64
	Repo       string
	Number     int
	Model      string
	Status     string
	LogDir     string
	CreatedAt  time.Time
	StartedAt  *time.Time
	FinishedAt *time.Time
	Usage      store.JobUsage
	Recorded   bool
}

// seedMetricsDB opens a store database in a temp state dir and returns a
// seeder inserting jobs rows directly, so metrics tests control status,
// timestamps and the durable usage columns precisely.
func seedMetricsDB(t *testing.T) (*store.DB, func(metricsJobSeed)) {
	t.Helper()
	state := t.TempDir()
	undoState := store.SetStateDirForTest(state)
	t.Cleanup(undoState)
	undoCache := store.SetCacheDirForTest(t.TempDir())
	t.Cleanup(undoCache)
	db, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	raw, err := sql.Open("sqlite", "file:"+filepath.ToSlash(filepath.Join(state, "margo.db")))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { raw.Close() })
	return db, func(j metricsJobSeed) {
		t.Helper()
		var started, finished any
		if j.StartedAt != nil {
			started = j.StartedAt.UnixMilli()
		}
		if j.FinishedAt != nil {
			finished = j.FinishedAt.UnixMilli()
		}
		created := j.CreatedAt.UnixMilli()
		if created == 0 {
			created = time.Now().UnixMilli()
		}
		recorded := 0
		if j.Recorded {
			recorded = 1
		}
		_, err := raw.Exec(`INSERT INTO jobs(id, kind, repo, number, status, model, log_dir, created_at, started_at, finished_at,
			usage_uncached_input, usage_cache_read, usage_cache_write, usage_output, usage_reasoning, usage_recorded, publish_warnings)
			VALUES (?, 'direct', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '[]')`,
			j.ID, j.Repo, j.Number, j.Status, j.Model, j.LogDir, created, started, finished,
			j.Usage.UncachedInput, j.Usage.CacheRead, j.Usage.CacheWrite, j.Usage.Output, j.Usage.Reasoning, recorded)
		if err != nil {
			t.Fatal(err)
		}
	}
}

// writeJobUsageColumns writes the durable usage columns on a jobs row of the
// database in the currently overridden state dir.
func writeJobUsageColumns(t *testing.T, jobID int64, usage store.JobUsage) {
	t.Helper()
	dir, err := store.StateDir()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", "file:"+filepath.ToSlash(filepath.Join(dir, "margo.db")))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`UPDATE jobs SET usage_uncached_input = ?, usage_cache_read = ?, usage_cache_write = ?, usage_output = ?, usage_reasoning = ?, usage_recorded = 1 WHERE id = ?`,
		usage.UncachedInput, usage.CacheRead, usage.CacheWrite, usage.Output, usage.Reasoning, jobID); err != nil {
		t.Fatal(err)
	}
}
