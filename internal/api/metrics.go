package api

import (
	"sort"
	"time"

	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

type RunMetric struct {
	AttemptID    string         `json:"attempt_id"`
	Repo         string         `json:"repo"`
	Number       int            `json:"number"`
	Model        string         `json:"model,omitempty"`
	Status       string         `json:"status"`
	DurationSec  float64        `json:"duration_sec"`
	Usage        llm.Usage      `json:"usage"`
	HasUsage     bool           `json:"has_usage"`
	CacheHitRate float64        `json:"cache_hit_rate"`
	OutputTokSec float64        `json:"output_tok_sec"`
	CreatedAt    time.Time      `json:"created_at"`
	Perf         *store.JobPerf `json:"perf,omitempty"`
}

type ModelMetrics struct {
	Model        string    `json:"model"`
	Runs         int       `json:"runs"`
	Errors       int       `json:"errors"`
	UsageRuns    int       `json:"usage_runs"`
	Usage        llm.Usage `json:"usage"`
	CacheHitRate float64   `json:"cache_hit_rate"`
	AvgDuration  float64   `json:"avg_duration_sec"`
	AvgTokSec    float64   `json:"avg_tok_sec"`
}

type RepoMetrics struct {
	Repo        string    `json:"repo"`
	Runs        int       `json:"runs"`
	Errors      int       `json:"errors"`
	UsageRuns   int       `json:"usage_runs"`
	Usage       llm.Usage `json:"usage"`
	AvgDuration float64   `json:"avg_duration_sec"`
}

type Metrics struct {
	TotalJobs         int                  `json:"total_jobs"`
	DoneJobs          int                  `json:"done_jobs"`
	ErrorJobs         int                  `json:"error_jobs"`
	RunningJobs       int                  `json:"running_jobs"`
	QueuedJobs        int                  `json:"queued_jobs"`
	CanceledJobs      int                  `json:"canceled_jobs"`
	DiscardedJobs     int                  `json:"discarded_jobs"`
	SuccessRate       float64              `json:"success_rate"`
	UsageJobs         int                  `json:"usage_jobs"`
	FinishedUsageJobs int                  `json:"finished_usage_jobs"`
	MissingUsageJobs  int                  `json:"missing_usage_jobs"`
	Usage             llm.Usage            `json:"usage"`
	CacheHitRate      float64              `json:"cache_hit_rate"`
	AvgDurationSec    float64              `json:"avg_duration_sec"`
	AvgTokSec         float64              `json:"avg_tok_sec"`
	ByModel           []ModelMetrics       `json:"by_model"`
	ByRepo            []RepoMetrics        `json:"by_repo"`
	Recent            []RunMetric          `json:"recent"`
	Doctor            []store.DoctorResult `json:"doctor"`
	DoctorError       string               `json:"doctor_error,omitempty"`
	Perf              PerfTotals           `json:"perf"`
}

// PerfTotals aggregates the local-resource footprint across all attempts.
type PerfTotals = store.MetricsPerfTotals

// outcomeClass maps an attempt outcome onto the legacy job-status classes.
func outcomeClass(outcome string) string {
	switch outcome {
	case state.OutcomeSucceeded:
		return "done"
	case state.OutcomeFailed, state.OutcomeTimedOut:
		return "error"
	case state.OutcomeStopped, state.OutcomeSuperseded, state.OutcomeInterrupted:
		return "canceled"
	default:
		return "running"
	}
}

func usageOf(u *state.Usage) llm.Usage {
	if u == nil {
		return llm.Usage{}
	}
	return llm.Usage{
		UncachedInput: u.UncachedInput,
		CacheRead:     u.CacheRead,
		CacheWrite:    u.CacheWrite,
		Output:        u.Output,
		Reasoning:     u.Reasoning,
	}
}

func attemptDuration(a engine.AttemptView) float64 {
	if a.FinishedAt.After(a.StartedAt) {
		return a.FinishedAt.Sub(a.StartedAt).Seconds()
	}
	return 0
}

func hasUsageContent(u llm.Usage) bool {
	return u.UncachedInput+u.CacheRead+u.CacheWrite+u.Output > 0 || u.Reasoning > 0
}

func usageTotal(u llm.Usage) int {
	return u.UncachedInput + u.CacheRead + u.CacheWrite + u.Output + u.Reasoning
}

// usageAgg mirrors the per-group SQL aggregation (metricsAggColumns).
type usageAgg struct {
	runs, errors, usageRuns int
	usage                   llm.Usage
	durSum                  float64
	durN                    int
	tokSecSum               float64
	tokSecN                 int
}

func (g *usageAgg) add(a engine.AttemptView, class string) {
	g.runs++
	if class == "error" {
		g.errors++
	}
	if a.Usage != nil {
		g.usageRuns++
		u := usageOf(a.Usage)
		g.usage.UncachedInput += u.UncachedInput
		g.usage.CacheRead += u.CacheRead
		g.usage.CacheWrite += u.CacheWrite
		g.usage.Output += u.Output
		g.usage.Reasoning += u.Reasoning
	}
	dur := attemptDuration(a)
	if dur > 0 {
		g.durSum += dur
		g.durN++
		if a.Usage != nil && a.Usage.Output > 0 {
			g.tokSecSum += float64(a.Usage.Output) / dur
			g.tokSecN++
		}
	}
}

// buildMetrics computes the metrics payload in memory from all engine
// attempts, replicating the legacy SQL aggregations.
func buildMetrics(attempts []engine.AttemptView, snap *engine.Snapshot, doctor []store.DoctorResult, docErr error) Metrics {
	m := Metrics{
		Doctor: make([]store.DoctorResult, len(doctor)),
	}
	for i, dr := range doctor {
		if dr.Error != "" {
			dr.Error = llm.SanitizeErrorText(dr.Error)
		}
		m.Doctor[i] = dr
	}
	if docErr != nil {
		m.DoctorError = llm.SanitizeErrorText(docErr.Error())
	}

	ready := 0
	if snap != nil {
		for _, pv := range snap.PRs {
			if pv.Action == policy.ActionRun {
				ready++
			}
		}
	}

	var durSum, tokSecSum float64
	var durN, tokSecN int
	models := map[string]*usageAgg{}
	repos := map[string]*usageAgg{}
	var recent []RunMetric

	for _, a := range attempts {
		class := outcomeClass(a.Outcome)
		m.TotalJobs++
		switch class {
		case "done":
			m.DoneJobs++
		case "error":
			m.ErrorJobs++
		case "canceled":
			m.CanceledJobs++
		case "running":
			m.RunningJobs++
		}
		finished := class == "done" || class == "error"
		if a.Usage != nil {
			m.UsageJobs++
			if finished {
				m.FinishedUsageJobs++
			}
			u := usageOf(a.Usage)
			m.Usage.UncachedInput += u.UncachedInput
			m.Usage.CacheRead += u.CacheRead
			m.Usage.CacheWrite += u.CacheWrite
			m.Usage.Output += u.Output
			m.Usage.Reasoning += u.Reasoning
		} else if finished {
			m.MissingUsageJobs++
		}
		dur := attemptDuration(a)
		if dur > 0 {
			durSum += dur
			durN++
			if a.Usage != nil && a.Usage.Output > 0 {
				tokSecSum += float64(a.Usage.Output) / dur
				tokSecN++
			}
		}

		if finished || a.Usage != nil {
			key := a.Model
			if key == "" {
				key = "(default)"
			}
			agg, ok := models[key]
			if !ok {
				agg = &usageAgg{}
				models[key] = agg
			}
			agg.add(a, class)
			key2, err := state.ParsePRKey(a.PR)
			if err == nil && key2.FullName() != "" {
				ragg, ok := repos[key2.FullName()]
				if !ok {
					ragg = &usageAgg{}
					repos[key2.FullName()] = ragg
				}
				ragg.add(a, class)
			}
		}

		if len(recent) < 20 {
			u := usageOf(a.Usage)
			include := finished || (class == "canceled" && a.Usage != nil && hasUsageContent(u))
			if include {
				var tokSec float64
				if a.Usage != nil && dur > 0 && u.Output > 0 {
					tokSec = float64(u.Output) / dur
				}
				rm := RunMetric{
					AttemptID:    a.ID,
					Model:        a.Model,
					Status:       class,
					DurationSec:  dur,
					Usage:        u,
					HasUsage:     a.Usage != nil,
					CacheHitRate: u.CacheHitRate(),
					OutputTokSec: tokSec,
					CreatedAt:    a.StartedAt,
				}
				if key, err := state.ParsePRKey(a.PR); err == nil {
					rm.Repo = key.FullName()
					rm.Number = key.Number
				}
				if a.Perf != nil {
					rm.Perf = &store.JobPerf{
						Subprocs:     a.Perf.Subprocs,
						SubprocCPUMs: a.Perf.SubprocCPUMs,
						PeakSubprocs: a.Perf.PeakSubprocs,
						ToolCalls:    a.Perf.ToolCalls,
						ToolMs:       a.Perf.ToolMs,
						Samples:      a.Perf.Samples,
						SysCPUSum:    a.Perf.SysCPUSum,
						SysCPUPeak:   a.Perf.SysCPUPeak,
						MargoCPUPeak: a.Perf.MargoCPUPeak,
					}
				}
				recent = append(recent, rm)
			}
		}

		if a.Perf != nil {
			m.Perf.Jobs++
			m.Perf.Subprocs += a.Perf.Subprocs
			m.Perf.SubprocCPUSec += float64(a.Perf.SubprocCPUMs) / 1000
			m.Perf.ToolSec += float64(a.Perf.ToolMs) / 1000
			if a.Perf.SysCPUPeak > m.Perf.SysCPUPeak {
				m.Perf.SysCPUPeak = a.Perf.SysCPUPeak
			}
		}
	}

	m.QueuedJobs = ready
	if finished := m.DoneJobs + m.ErrorJobs; finished > 0 {
		m.SuccessRate = float64(m.DoneJobs) / float64(finished)
	}
	m.CacheHitRate = m.Usage.CacheHitRate()
	if durN > 0 {
		m.AvgDurationSec = durSum / float64(durN)
	}
	if tokSecN > 0 {
		m.AvgTokSec = tokSecSum / float64(tokSecN)
	}

	for key, agg := range models {
		mm := ModelMetrics{
			Model:        key,
			Runs:         agg.runs,
			Errors:       agg.errors,
			UsageRuns:    agg.usageRuns,
			Usage:        agg.usage,
			CacheHitRate: agg.usage.CacheHitRate(),
		}
		if agg.durN > 0 {
			mm.AvgDuration = agg.durSum / float64(agg.durN)
		}
		if agg.tokSecN > 0 {
			mm.AvgTokSec = agg.tokSecSum / float64(agg.tokSecN)
		}
		m.ByModel = append(m.ByModel, mm)
	}
	sort.Slice(m.ByModel, func(i, j int) bool {
		ti, tj := usageTotal(m.ByModel[i].Usage), usageTotal(m.ByModel[j].Usage)
		if ti != tj {
			return ti > tj
		}
		if m.ByModel[i].Runs != m.ByModel[j].Runs {
			return m.ByModel[i].Runs > m.ByModel[j].Runs
		}
		return m.ByModel[i].Model < m.ByModel[j].Model
	})

	for key, agg := range repos {
		rm := RepoMetrics{
			Repo:      key,
			Runs:      agg.runs,
			Errors:    agg.errors,
			UsageRuns: agg.usageRuns,
			Usage:     agg.usage,
		}
		if agg.durN > 0 {
			rm.AvgDuration = agg.durSum / float64(agg.durN)
		}
		m.ByRepo = append(m.ByRepo, rm)
	}
	sort.Slice(m.ByRepo, func(i, j int) bool {
		ti, tj := usageTotal(m.ByRepo[i].Usage), usageTotal(m.ByRepo[j].Usage)
		if ti != tj {
			return ti > tj
		}
		if m.ByRepo[i].Runs != m.ByRepo[j].Runs {
			return m.ByRepo[i].Runs > m.ByRepo[j].Runs
		}
		return m.ByRepo[i].Repo < m.ByRepo[j].Repo
	})

	if m.ByModel == nil {
		m.ByModel = []ModelMetrics{}
	}
	if m.ByRepo == nil {
		m.ByRepo = []RepoMetrics{}
	}
	m.Recent = recent
	if m.Recent == nil {
		m.Recent = []RunMetric{}
	}
	return m
}
