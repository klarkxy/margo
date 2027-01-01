package engine

import (
	"reflect"

	"github.com/klarkxy/margo/internal/store"
)

func nilIfEmpty[S ~[]E, E any](s S) S {
	if len(s) == 0 {
		return nil
	}
	return s
}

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

	// Normalize omitempty collections whose empty and nil representations have
	// identical runtime semantics. Preserve Watch.Authors where empty != nil.
	cfg.GeneratedGlobs = nilIfEmpty(cfg.GeneratedGlobs)
	cfg.Providers = nilIfEmpty(cfg.Providers)
	cfg.People = nilIfEmpty(cfg.People)
	cfg.Watch.Owners = nilIfEmpty(cfg.Watch.Owners)
	cfg.GitHub.Accounts = nilIfEmpty(cfg.GitHub.Accounts)
	if len(cfg.Pools) == 0 {
		cfg.Pools = nil
	} else {
		pools := make(map[string]store.PoolConfig, len(cfg.Pools))
		for k, p := range cfg.Pools {
			p.Models = nilIfEmpty(p.Models)
			pools[k] = p
		}
		cfg.Pools = pools
	}
	if len(cfg.Routes) == 0 {
		cfg.Routes = nil
	} else {
		routes := make([]store.RouteConfig, len(cfg.Routes))
		for i, r := range cfg.Routes {
			r.Repos = nilIfEmpty(r.Repos)
			r.Authors = nilIfEmpty(r.Authors)
			r.Who = nilIfEmpty(r.Who)
			routes[i] = r
		}
		cfg.Routes = routes
	}
	if len(cfg.Repos) == 0 {
		cfg.Repos = nil
	} else {
		repos := make([]store.RepoConfig, len(cfg.Repos))
		for i, r := range cfg.Repos {
			r.GeneratedGlobs = nilIfEmpty(r.GeneratedGlobs)
			repos[i] = r
		}
		cfg.Repos = repos
	}

	models := cfg.Models
	cfg.Models = nil
	bareNonTuning := make(map[string]bool)
	for k, m := range models {
		m.Effort, m.IdleTimeout = "", ""
		m.MaxPRConcurrency, m.MaxConcurrency, m.ContextWindow, m.MaxOutput = 0, 0, 0, 0
		if m != (store.ModelSettings{}) {
			bareNonTuning[k] = true
		}
	}
	for k, m := range models {
		m.Effort, m.IdleTimeout = "", ""
		m.MaxPRConcurrency, m.MaxConcurrency, m.ContextWindow, m.MaxOutput = 0, 0, 0, 0
		shadows := false
		if m == (store.ModelSettings{}) {
			// A full selection entry in models takes precedence over a bare
			// model entry in LookupModelSettings, shadowing its protocol.
			if _, bare, err := store.ParseModelSelection(k); err == nil && bare != "" && bare != k && bareNonTuning[bare] {
				shadows = true
			}
		}
		if m != (store.ModelSettings{}) || shadows {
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
	if pr.running != ra || ra.cause != "" || ra.pendingRevoked {
		return false
	}
	if !e.monitorsReplies(pr.key.FullName()) {
		return false
	}
	if ra.version.scope == e.scopeRevision {
		return true
	}
	if ra.pendingScope != e.scopeRevision {
		return false
	}
	c := e.readClient()
	if c == nil {
		return false
	}
	host, id := c.ReadIdentity()
	return host == ra.version.host && id == ra.version.identity
}
