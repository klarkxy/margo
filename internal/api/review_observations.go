package api

import (
	"cmp"
	"slices"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
)

// ReviewObservations describes finished reviews in exactly the metrics
// window. Counts represent observations, not attributed causes or savings.
type ReviewObservations struct {
	FailedTokens     int64            `json:"failed_tokens,omitempty"`
	ReportedFailures int              `json:"reported_failures,omitempty"`
	Timeouts         int              `json:"timeouts,omitempty"`
	Repeated         []RepeatedReview `json:"repeated,omitempty"`
	ModelFailures    []ModelFailures  `json:"model_failures,omitempty"`
	Comparison       *DailyComparison `json:"comparison,omitempty"`
}

type RepeatedReview struct {
	PR       string `json:"pr"`
	Head     string `json:"head"`
	Reviews  int    `json:"reviews"`
	Failed   int    `json:"failed"`
	Reported int    `json:"reported"`
	Tokens   int64  `json:"tokens"`
}

type ModelFailures struct {
	Model string `json:"model"`
	Count int    `json:"count"`
}

type DailyComparison struct {
	Day            time.Time `json:"day"`
	Tokens         int64     `json:"tokens"`
	PreviousDays   int       `json:"previous_days"`
	PreviousTokens int64     `json:"previous_tokens"`
}

func reviewObservations(attempts []engine.AttemptView) ReviewObservations {
	var out ReviewObservations
	// Completion order can differ from journal order. A later success
	// always ends a failure streak, including one within a model pool.
	success := make(map[string]time.Time)
	failed := make(map[string]int)
	for i := range attempts {
		at := &attempts[i]
		if at.Outcome == state.OutcomeSucceeded && at.FinishedAt.After(success[at.Model]) {
			success[at.Model] = at.FinishedAt
		}
	}
	type revision struct{ pr, head, login string }
	byHead := make(map[revision]RepeatedReview)
	for i := range attempts {
		at := &attempts[i]
		class := outcomeClass(at.Outcome)
		if class != "error" && class != "done" {
			continue
		}
		if class == "error" {
			if at.Model != "" && at.FinishedAt.After(success[at.Model]) {
				failed[at.Model]++
			}
			if at.Outcome == state.OutcomeTimedOut || at.ErrorClass == policy.ErrClassTimeout {
				out.Timeouts++
			}
			if at.Usage != nil {
				out.ReportedFailures++
				out.FailedTokens += at.Usage.Total()
			}
		}
		if at.PR == "" || at.Head == "" {
			continue
		}
		k := revision{strings.ToLower(at.PR), strings.ToLower(at.Head), strings.ToLower(at.ReviewLogin)}
		r := byHead[k]
		r.PR, r.Head = k.pr, k.head
		r.Reviews++
		if class == "error" {
			r.Failed++
		}
		if at.Usage != nil {
			r.Reported++
			r.Tokens += at.Usage.Total()
		}
		byHead[k] = r
	}
	// Retain a bounded, stable shortlist even for multi-year histories.
	for _, r := range byHead {
		if r.Reviews < 2 {
			continue
		}
		if _, err := state.ParsePRKey(r.PR); err != nil {
			continue
		}
		index, _ := slices.BinarySearchFunc(out.Repeated, r, func(a, b RepeatedReview) int {
			return cmp.Or(cmp.Compare(b.Tokens, a.Tokens), cmp.Compare(b.Reviews, a.Reviews), cmp.Compare(a.PR, b.PR), cmp.Compare(a.Head, b.Head), cmp.Compare(b.Failed, a.Failed), cmp.Compare(b.Reported, a.Reported))
		})
		if index < 5 {
			out.Repeated = slices.Insert(out.Repeated, index, r)
			out.Repeated = out.Repeated[:min(5, len(out.Repeated))]
		}
	}
	for model, n := range failed {
		if n >= 3 {
			out.ModelFailures = append(out.ModelFailures, ModelFailures{Model: model, Count: n})
		}
	}
	slices.SortFunc(out.ModelFailures, func(a, b ModelFailures) int {
		return cmp.Or(cmp.Compare(b.Count, a.Count), cmp.Compare(a.Model, b.Model))
	})
	if len(out.ModelFailures) > 5 {
		out.ModelFailures = out.ModelFailures[:5]
	}
	return out
}

// Compare complete local days only. Ignore partial edge buckets, clock
// changes and gaps in usage reporting rather than imputing zero activity.
func dailyComparison(m Metrics) *DailyComparison {
	if m.Range != MetricsRange7d && m.Range != MetricsRange30d || m.RangeSince == nil || m.RangeUntil == nil || m.MissingUsageJobs != 0 {
		return nil
	}
	var days []MetricBucket
	for _, b := range m.Trend {
		if b.Start.Before(*m.RangeSince) || b.Start.AddDate(0, 0, 1).After(*m.RangeUntil) {
			continue
		}
		if b.Tokens <= 0 || b.Reviews == 0 {
			days = nil
			continue
		}
		days = append(days, b)
	}
	if len(days) < 4 {
		return nil
	}
	current := days[len(days)-1]
	days = days[max(0, len(days)-8) : len(days)-1]
	var sum int64
	for _, b := range days {
		sum += b.Tokens
	}
	return &DailyComparison{Day: current.Start, Tokens: current.Tokens, PreviousDays: len(days), PreviousTokens: sum}
}
