package store

import (
	"database/sql"
)

// JobPerf is the durable per-job local-resource footprint mirror, stored on
// the jobs row so metrics and the CLI never read log files. Counts and sums
// accumulate across attempts; peaks keep the maximum.
type JobPerf struct {
	Subprocs     int64   `json:"subprocs"`
	SubprocCPUMs int64   `json:"subproc_cpu_ms"`
	PeakSubprocs int64   `json:"peak_subprocs"`
	ToolCalls    int64   `json:"tool_calls"`
	ToolMs       int64   `json:"tool_ms"`
	Samples      int     `json:"samples"`
	SysCPUSum    float64 `json:"sys_cpu_sum"`
	SysCPUPeak   float64 `json:"sys_cpu_peak"`
	MargoCPUPeak float64 `json:"margo_cpu_peak"`
}

// SysCPUAvg returns the mean sampled system CPU percent during the job.
func (p JobPerf) SysCPUAvg() float64 {
	if p.Samples == 0 {
		return 0
	}
	return p.SysCPUSum / float64(p.Samples)
}

// SubprocCPUSec returns the subprocess CPU time in seconds.
func (p JobPerf) SubprocCPUSec() float64 {
	return float64(p.SubprocCPUMs) / 1000
}

// ToolSec returns the agent tool wall time in seconds.
func (p JobPerf) ToolSec() float64 {
	return float64(p.ToolMs) / 1000
}

// recordJobPerfTx persists the footprint of a resolved job attempt. Counts
// and sums are additive across attempts; peaks keep the maximum.
func recordJobPerfTx(tx *sql.Tx, id int64, perf JobPerf) error {
	_, err := tx.Exec(`UPDATE jobs SET
		perf_subprocs = perf_subprocs + ?,
		perf_subproc_cpu_ms = perf_subproc_cpu_ms + ?,
		perf_peak_subprocs = MAX(perf_peak_subprocs, ?),
		perf_tool_calls = perf_tool_calls + ?,
		perf_tool_ms = perf_tool_ms + ?,
		perf_samples = perf_samples + ?,
		perf_sys_cpu_sum = perf_sys_cpu_sum + ?,
		perf_sys_cpu_peak = MAX(perf_sys_cpu_peak, ?),
		perf_margo_cpu_peak = MAX(perf_margo_cpu_peak, ?),
		perf_recorded = 1
		WHERE id = ?`,
		perf.Subprocs, perf.SubprocCPUMs, perf.PeakSubprocs,
		perf.ToolCalls, perf.ToolMs, perf.Samples,
		perf.SysCPUSum, perf.SysCPUPeak, perf.MargoCPUPeak, id)
	return err
}

// JobPerf returns the accumulated footprint of one job and whether any
// attempt recorded it.
func (db *DB) JobPerf(id int64) (JobPerf, bool, error) {
	var p JobPerf
	var recorded int
	err := db.sql.QueryRow(`SELECT perf_subprocs, perf_subproc_cpu_ms, perf_peak_subprocs,
		perf_tool_calls, perf_tool_ms, perf_samples, perf_sys_cpu_sum, perf_sys_cpu_peak, perf_margo_cpu_peak, perf_recorded
		FROM jobs WHERE id = ?`, id).Scan(
		&p.Subprocs, &p.SubprocCPUMs, &p.PeakSubprocs,
		&p.ToolCalls, &p.ToolMs, &p.Samples, &p.SysCPUSum, &p.SysCPUPeak, &p.MargoCPUPeak, &recorded)
	return p, recorded != 0, err
}

func scanPerf(dest []any, p *JobPerf, recorded *int) []any {
	return append(dest, &p.Subprocs, &p.SubprocCPUMs, &p.PeakSubprocs,
		&p.ToolCalls, &p.ToolMs, &p.Samples, &p.SysCPUSum, &p.SysCPUPeak, &p.MargoCPUPeak, recorded)
}

const perfColumns = `perf_subprocs, perf_subproc_cpu_ms, perf_peak_subprocs, perf_tool_calls, perf_tool_ms, perf_samples, perf_sys_cpu_sum, perf_sys_cpu_peak, perf_margo_cpu_peak, perf_recorded`

// MetricsPerfTotals is the footprint aggregate across all jobs.
type MetricsPerfTotals struct {
	Jobs          int     `json:"jobs"`
	Subprocs      int64   `json:"subprocs"`
	SubprocCPUSec float64 `json:"subproc_cpu_sec"`
	ToolSec       float64 `json:"tool_sec"`
	SysCPUPeak    float64 `json:"sys_cpu_peak"`
}

// MetricsPerfOverall aggregates the footprint columns across jobs.
func (db *DB) MetricsPerfOverall() (MetricsPerfTotals, error) {
	var t MetricsPerfTotals
	var cpuMs, toolMs int64
	err := db.sql.QueryRow(`SELECT
		COALESCE(SUM(CASE WHEN perf_recorded = 1 THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(perf_subprocs), 0),
		COALESCE(SUM(perf_subproc_cpu_ms), 0),
		COALESCE(SUM(perf_tool_ms), 0),
		COALESCE(MAX(perf_sys_cpu_peak), 0)
		FROM jobs`).Scan(&t.Jobs, &t.Subprocs, &cpuMs, &toolMs, &t.SysCPUPeak)
	t.SubprocCPUSec = float64(cpuMs) / 1000
	t.ToolSec = float64(toolMs) / 1000
	return t, err
}
