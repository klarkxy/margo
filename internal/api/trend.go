package api

import (
	"time"

	"github.com/klarkxy/margo/internal/engine"
)

type MetricBucket struct {
	Start   time.Time `json:"start"`
	Tokens  int64     `json:"tokens"`
	Reviews int       `json:"reviews"`
}

// metricTrend uses the same timestamps and outcome classes as the summary.
// Keep the all-time response bounded even for multi-year journals. Daily
// buckets use calendar dates, so a clock change does not shift midnight.
func metricTrend(attempts []engine.AttemptView, since, until time.Time) []MetricBucket {
	if len(attempts) == 0 {
		return nil
	}
	if since.IsZero() || until.IsZero() {
		for i := range attempts {
			t := attemptMetricTime(attempts[i])
			if t.IsZero() {
				continue
			}
			if since.IsZero() || t.Before(since) {
				since = t.Local()
			}
			if until.IsZero() || t.After(until) {
				until = t.Local()
			}
		}
	}
	if since.IsZero() || until.Before(since) {
		return nil
	}
	loc := since.Location()
	day := func(t time.Time) int64 {
		y, m, d := t.In(loc).Date()
		return time.Date(y, m, d, 0, 0, 0, 0, time.UTC).Unix() / 86400
	}
	start := since.Add(-time.Duration(since.Minute())*time.Minute - time.Duration(since.Second())*time.Second - time.Duration(since.Nanosecond()))
	hourly := until.Sub(since) <= 25*time.Hour
	step := 1
	if !hourly {
		start = time.Date(since.Year(), since.Month(), since.Day(), 0, 0, 0, 0, loc)
		step = 1 + int(day(until)-day(since))/48
	}
	index := func(t time.Time) int {
		if hourly {
			return int(t.Sub(start) / time.Hour)
		}
		return int(day(t)-day(start)) / step
	}
	out := make([]MetricBucket, index(until)+1)
	for i := range out {
		if hourly {
			out[i].Start = start.Add(time.Duration(i) * time.Hour)
		} else {
			out[i].Start = start.AddDate(0, 0, step*i)
		}
	}
	for i := range attempts {
		a := &attempts[i]
		ts := attemptMetricTime(*a)
		if ts.IsZero() || ts.Before(since) || ts.After(until) {
			continue
		}
		b := &out[index(ts)]
		if class := outcomeClass(a.Outcome); class == "done" || class == "error" {
			b.Reviews++
		}
		if a.Usage != nil {
			b.Tokens += a.Usage.Total()
		}
	}
	return out
}
