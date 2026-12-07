package store

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
)

// JobUsage is the durable per-job token usage mirror of the usage.json
// report, stored on the jobs row so metrics never read log files.
type JobUsage struct {
	UncachedInput int `json:"uncached_input"`
	CacheRead     int `json:"cache_read"`
	CacheWrite    int `json:"cache_write"`
	Output        int `json:"output"`
	Reasoning     int `json:"reasoning"`
}

func (u JobUsage) Total() int {
	return u.UncachedInput + u.CacheRead + u.CacheWrite + u.Output
}

func (u JobUsage) CacheHitRate() float64 {
	den := u.UncachedInput + u.CacheRead + u.CacheWrite
	if den == 0 {
		return 0
	}
	return float64(u.CacheRead) / float64(den)
}

type usageJSONFile struct {
	Total JobUsage `json:"total"`
}

func readUsageJSON(logDir string) (JobUsage, bool) {
	if logDir == "" {
		return JobUsage{}, false
	}
	data, err := os.ReadFile(filepath.Join(logDir, "usage.json"))
	if err != nil {
		return JobUsage{}, false
	}
	var uf usageJSONFile
	if err := json.Unmarshal(data, &uf); err != nil {
		return JobUsage{}, false
	}
	return uf.Total, true
}

// recordJobUsageTx persists the usage of a resolved job attempt.
func recordJobUsageTx(tx *sql.Tx, id int64, usage JobUsage) error {
	_, err := tx.Exec(`UPDATE jobs SET usage_uncached_input = ?, usage_cache_read = ?, usage_cache_write = ?, usage_output = ?, usage_reasoning = ?, usage_recorded = 1 WHERE id = ?`,
		usage.UncachedInput, usage.CacheRead, usage.CacheWrite, usage.Output, usage.Reasoning, id)
	return err
}

// MetricsUsageRow is one aggregated usage/usage-coverage row.
type MetricsUsageRow struct {
	Key       string
	Runs      int
	Errors    int
	UsageRuns int
	Usage     JobUsage
	DurSum    float64
	DurN      int
	TokSecSum float64
	TokSecN   int
}

const metricsAggColumns = `COUNT(*),
	COALESCE(SUM(CASE WHEN status = 'error' THEN 1 ELSE 0 END), 0),
	COALESCE(SUM(CASE WHEN usage_recorded = 1 THEN 1 ELSE 0 END), 0),
	COALESCE(SUM(usage_uncached_input), 0), COALESCE(SUM(usage_cache_read), 0), COALESCE(SUM(usage_cache_write), 0), COALESCE(SUM(usage_output), 0), COALESCE(SUM(usage_reasoning), 0),
	COALESCE(SUM(CASE WHEN started_at IS NOT NULL AND finished_at IS NOT NULL AND finished_at > started_at THEN (finished_at - started_at) / 1000.0 ELSE 0 END), 0),
	COALESCE(SUM(CASE WHEN started_at IS NOT NULL AND finished_at IS NOT NULL AND finished_at > started_at THEN 1 ELSE 0 END), 0),
	COALESCE(SUM(CASE WHEN usage_recorded = 1 AND usage_output > 0 AND started_at IS NOT NULL AND finished_at IS NOT NULL AND finished_at > started_at THEN usage_output / ((finished_at - started_at) / 1000.0) END), 0),
	COALESCE(SUM(CASE WHEN usage_recorded = 1 AND usage_output > 0 AND started_at IS NOT NULL AND finished_at IS NOT NULL AND finished_at > started_at THEN 1 ELSE 0 END), 0)`

func scanMetricsAggRow(row interface{ Scan(dest ...any) error }, key string) (MetricsUsageRow, error) {
	var r MetricsUsageRow
	r.Key = key
	err := row.Scan(&r.Runs, &r.Errors, &r.UsageRuns,
		&r.Usage.UncachedInput, &r.Usage.CacheRead, &r.Usage.CacheWrite, &r.Usage.Output, &r.Usage.Reasoning,
		&r.DurSum, &r.DurN, &r.TokSecSum, &r.TokSecN)
	return r, err
}

// MetricsStatusCounts aggregates job counts per status in SQL.
type MetricsStatusCounts struct {
	Total     int
	Done      int
	Error     int
	Running   int
	Queued    int
	Canceled  int
	Discarded int
}

func (db *DB) MetricsStatusCounts() (MetricsStatusCounts, error) {
	var c MetricsStatusCounts
	err := db.sql.QueryRow(`SELECT COUNT(*),
		COALESCE(SUM(CASE WHEN status = 'done' THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN status = 'error' THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN status = 'running' THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN status = 'queued' THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN status = 'canceled' THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN status = 'discarded' THEN 1 ELSE 0 END), 0) FROM jobs`).
		Scan(&c.Total, &c.Done, &c.Error, &c.Running, &c.Queued, &c.Canceled, &c.Discarded)
	return c, err
}

// MetricsOverall aggregates usage coverage, totals and duration across all jobs.
func (db *DB) MetricsOverall() (usageJobs, finishedUsageJobs, missingUsageJobs int, usage JobUsage, durSum float64, durN int, tokSecSum float64, tokSecN int, err error) {
	err = db.sql.QueryRow(`SELECT
		COALESCE(SUM(CASE WHEN usage_recorded = 1 THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN usage_recorded = 1 AND status IN ('done','error') THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN usage_recorded = 0 AND status IN ('done','error') THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(usage_uncached_input), 0), COALESCE(SUM(usage_cache_read), 0), COALESCE(SUM(usage_cache_write), 0), COALESCE(SUM(usage_output), 0), COALESCE(SUM(usage_reasoning), 0),
		COALESCE(SUM(CASE WHEN started_at IS NOT NULL AND finished_at IS NOT NULL AND finished_at > started_at THEN (finished_at - started_at) / 1000.0 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN started_at IS NOT NULL AND finished_at IS NOT NULL AND finished_at > started_at THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN usage_recorded = 1 AND usage_output > 0 AND started_at IS NOT NULL AND finished_at IS NOT NULL AND finished_at > started_at THEN usage_output / ((finished_at - started_at) / 1000.0) END), 0),
		COALESCE(SUM(CASE WHEN usage_recorded = 1 AND usage_output > 0 AND started_at IS NOT NULL AND finished_at IS NOT NULL AND finished_at > started_at THEN 1 ELSE 0 END), 0)
		FROM jobs`).Scan(&usageJobs, &finishedUsageJobs, &missingUsageJobs,
		&usage.UncachedInput, &usage.CacheRead, &usage.CacheWrite, &usage.Output, &usage.Reasoning,
		&durSum, &durN, &tokSecSum, &tokSecN)
	return
}

// MetricsByModel aggregates per model over jobs that ran (finished or with usage).
func (db *DB) MetricsByModel() ([]MetricsUsageRow, error) {
	rows, err := db.sql.Query(`SELECT COALESCE(NULLIF(model, ''), '(default)'), ` + metricsAggColumns + `
		FROM jobs WHERE status IN ('done','error') OR usage_recorded = 1
		GROUP BY COALESCE(NULLIF(model, ''), '(default)')`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MetricsUsageRow
	for rows.Next() {
		var key string
		var r MetricsUsageRow
		if err := rows.Scan(&key, &r.Runs, &r.Errors, &r.UsageRuns,
			&r.Usage.UncachedInput, &r.Usage.CacheRead, &r.Usage.CacheWrite, &r.Usage.Output, &r.Usage.Reasoning,
			&r.DurSum, &r.DurN, &r.TokSecSum, &r.TokSecN); err != nil {
			return nil, err
		}
		r.Key = key
		out = append(out, r)
	}
	return out, rows.Err()
}

// MetricsByRepo aggregates per repo over jobs that ran.
func (db *DB) MetricsByRepo() ([]MetricsUsageRow, error) {
	rows, err := db.sql.Query(`SELECT repo, ` + metricsAggColumns + `
		FROM jobs WHERE (status IN ('done','error') OR usage_recorded = 1) AND repo != ''
		GROUP BY repo`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MetricsUsageRow
	for rows.Next() {
		var key string
		var r MetricsUsageRow
		if err := rows.Scan(&key, &r.Runs, &r.Errors, &r.UsageRuns,
			&r.Usage.UncachedInput, &r.Usage.CacheRead, &r.Usage.CacheWrite, &r.Usage.Output, &r.Usage.Reasoning,
			&r.DurSum, &r.DurN, &r.TokSecSum, &r.TokSecN); err != nil {
			return nil, err
		}
		r.Key = key
		out = append(out, r)
	}
	return out, rows.Err()
}

// MetricsRecentJob is one row of the bounded recent-runs query.
type MetricsRecentJob struct {
	ID         int64
	Repo       string
	Number     int
	Model      string
	Status     string
	CreatedAt  int64
	StartedAt  sql.NullInt64
	FinishedAt sql.NullInt64
	Usage      JobUsage
	HasUsage   bool
	Perf       JobPerf
	HasPerf    bool
}

// MetricsRecentJobs returns at most limit jobs newest first matching the
// metrics recent-runs condition.
func (db *DB) MetricsRecentJobs(limit int) ([]MetricsRecentJob, error) {
	rows, err := db.sql.Query(`SELECT id, repo, number, COALESCE(model, ''), status, created_at, started_at, finished_at,
		usage_uncached_input, usage_cache_read, usage_cache_write, usage_output, usage_reasoning, usage_recorded, `+perfColumns+`
		FROM jobs
		WHERE status IN ('done','error')
			OR (status = 'canceled' AND usage_recorded = 1 AND (usage_uncached_input + usage_cache_read + usage_cache_write + usage_output > 0 OR usage_reasoning > 0))
		ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MetricsRecentJob
	for rows.Next() {
		var r MetricsRecentJob
		var recorded, perfRecorded int
		dest := []any{&r.ID, &r.Repo, &r.Number, &r.Model, &r.Status, &r.CreatedAt, &r.StartedAt, &r.FinishedAt,
			&r.Usage.UncachedInput, &r.Usage.CacheRead, &r.Usage.CacheWrite, &r.Usage.Output, &r.Usage.Reasoning, &recorded}
		if err := rows.Scan(scanPerf(dest, &r.Perf, &perfRecorded)...); err != nil {
			return nil, err
		}
		r.HasUsage = recorded != 0
		r.HasPerf = perfRecorded != 0
		out = append(out, r)
	}
	return out, rows.Err()
}
