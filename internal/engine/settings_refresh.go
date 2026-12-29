package engine

import (
	"reflect"

	"github.com/klarkxy/margo/internal/store"
)

// A running review uses the model and budget captured at dispatch. Changing
// those numbers for future work does not change which replies it can read.
// Ignore only tuning fields. New fields, destinations, authorization, review
// scope and publication policy all invalidate the pending-evidence read.
func pendingReviewPolicy(cfg store.Config) store.Config {
	cfg.Concurrency, cfg.WorkerConcurrency = 0, 0
	cfg.Effort, cfg.Intensity, cfg.IdleTimeout, cfg.Timeout, cfg.ProcessPriority = "", "", "", "", ""
	cfg.SurveyTurns, cfg.ReviewerTurns = store.TurnLimits{}, store.ReviewerTurns{}
	cfg.Watch.Interval, cfg.Watch.Debounce, cfg.Watch.JobTimeout = "", "", ""
	cfg.Watch.MaxRetries, cfg.Watch.Limits = nil, store.WatchLimitsConfig{}
	models := cfg.Models
	cfg.Models = nil
	for k, m := range models {
		m.Effort, m.IdleTimeout = "", ""
		m.MaxConcurrency, m.ContextWindow, m.MaxOutput = 0, 0, 0
		if m != (store.ModelSettings{}) {
			if cfg.Models == nil {
				cfg.Models = make(map[string]store.ModelSettings)
			}
			cfg.Models[k] = m
		}
	}
	return cfg
}

func samePendingReviewPolicy(before, after store.Config) bool {
	return reflect.DeepEqual(pendingReviewPolicy(before), pendingReviewPolicy(after))
}

// Keep the PR observation version and all publication fences unchanged.
// Each intervening configuration transition must have been tuning-only.
// A prior scope or account change cannot be undone by a later edit.
func (e *Engine) pendingRefreshCurrent(pr *prState, ra *runningAttempt) bool {
	if pr.running != ra || ra.cause != "" {
		return false
	}
	if ra.version.scope == e.scopeRevision {
		return true
	}
	if ra.pendingScope != e.scopeRevision || !e.monitorsReplies(pr.key.FullName()) {
		return false
	}
	c := e.readClient()
	if c == nil {
		return false
	}
	host, id := c.ReadIdentity()
	return host == ra.version.host && id == ra.version.identity
}
