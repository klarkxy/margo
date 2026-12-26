package engine

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

// Owned by the event loop. A single force bit represents all work not yet
// covered by the active poll, including edits made while it is running.
type discoveryCoordinator struct {
	instance, revision string
	sequence, timer    uint64
	next, lastFinished time.Time
	inventory          WatchInventory
	refresh            WatchRefresh
	force              bool
	wakePending        bool
	probing            []state.PRKey
	pausedGeneration   uint64
	awaitingCoverage   bool
}

func (e *Engine) setPollTimer(ctx context.Context, delay time.Duration) {
	if e.shutdown || e.recoveryFailed {
		return
	}
	if e.pollTimer != nil {
		e.pollTimer()
	}
	d := &e.discovery
	d.timer++
	generation := d.timer
	d.next = e.clock.Now().Add(max(0, delay))
	e.pollTimer = e.clock.AfterFunc(max(0, delay), func() {
		e.send(func() {
			if e.shutdown || generation != e.discovery.timer {
				return
			}
			e.pollTimer = nil
			e.discovery.next = time.Time{}
			e.startPoll(ctx)
		})
	})
}

func (e *Engine) kickPoll(ctx context.Context) {
	if e.polling {
		e.discovery.wakePending = true
		return
	}
	e.setPollTimer(ctx, 0)
}

func (e *Engine) probeActive(key state.PRKey) bool {
	return slices.Contains(e.discovery.probing, key)
}

func (e *Engine) pollInterval() time.Duration {
	interval := e.settings.Interval
	if interval <= 0 {
		interval = 2 * time.Minute
	}
	if e.paused && interval > e.watcher.BlockedInterval() {
		interval = e.watcher.BlockedInterval()
	}
	return interval
}

func (e *Engine) schedulePoll(ctx context.Context) {
	d := &e.discovery
	d.lastFinished = e.clock.Now()
	if d.force || d.wakePending {
		e.kickPoll(ctx)
	} else {
		e.setPollTimer(ctx, e.pollInterval())
	}
}

func (e *Engine) queueDiscovery() {
	d := &e.discovery
	d.force = true
	if d.refresh.State == "running" || d.refresh.State == "queued" {
		d.refresh.State = "queued"
		d.refresh.Mode = e.refreshMode()
	}
	if !e.polling {
		e.kickPoll(e.bgCtx)
	}
}

func (e *Engine) refreshMode() string {
	if e.paused {
		return "discovery_only"
	}
	return "full"
}

// ForceRefreshWatch always guarantees a fresh discovery and access check runs
// after the call, even when a poll is already in flight.
func (e *Engine) ForceRefreshWatch(ctx context.Context) (WatchRefresh, error) {
	if e.Snapshot().Readiness != "ready" {
		return WatchRefresh{}, ErrStopped
	}
	return callActor(e, ctx, func() (WatchRefresh, error) {
		if e.recoveryFailed {
			return WatchRefresh{}, ErrStopped
		}
		d := &e.discovery
		if d.refresh.State == "queued" && d.refresh.RefreshID != "" {
			d.force = true
			d.refresh.Mode = e.refreshMode()
			out := d.refresh
			out.Coalesced = true
			if !e.polling {
				e.kickPoll(e.bgCtx)
			}
			return out, nil
		}
		d.refresh = WatchRefresh{RefreshID: newRequestID(e.clock.Now()), Mode: e.refreshMode(), State: "queued"}
		e.queueDiscovery()
		e.publishSnapshot("")
		return d.refresh, nil
	})
}

func (e *Engine) RefreshWatch(ctx context.Context) (WatchRefresh, error) {
	if e.Snapshot().Readiness != "ready" {
		return WatchRefresh{}, ErrStopped
	}
	return callActor(e, ctx, func() (WatchRefresh, error) {
		if e.recoveryFailed {
			return WatchRefresh{}, ErrStopped
		}
		d := &e.discovery
		if d.refresh.State == "queued" || d.refresh.State == "running" {
			out := d.refresh
			out.Coalesced = true
			return out, nil
		}
		d.refresh = WatchRefresh{RefreshID: newRequestID(e.clock.Now()), Mode: e.refreshMode(), State: "queued"}
		e.queueDiscovery()
		e.publishSnapshot("")
		return d.refresh, nil
	})
}

// Called after reload, on the same turn as the policy update. A changed
// author policy does not invalidate owner enumeration or restart the timer.
func (e *Engine) reconfigureWatch(previous store.Config, hadConfig bool) {
	d := &e.discovery
	if !hadConfig {
		e.rebuildInventory(false, false)
		return
	}
	if watchScopeChanged(previous, e.cfg) {
		e.rebuildInventory(true, false)
		d.awaitingCoverage = true
		d.force = true
		if d.refresh.State == "running" {
			d.refresh.State = "queued"
		}
		return
	}
	// A repaired legacy issue or spelling change affects the inventory
	// even when no new enumeration is needed.
	if len(store.ConfigIssues(previous)) != len(store.ConfigIssues(e.cfg)) ||
		previous.Watch.IncludeForks != e.cfg.Watch.IncludeForks ||
		!slices.Equal(previous.Watch.Owners, e.cfg.Watch.Owners) ||
		!slices.EqualFunc(previous.Repos, e.cfg.Repos, func(a, b store.RepoConfig) bool { return a.Name == b.Name }) {
		e.rebuildInventory(d.awaitingCoverage || e.paused, d.inventory.State == "failed" || d.inventory.State == "stale")
	}
}

func (e *Engine) configSchedule() {
	d := &e.discovery
	if d.force {
		e.queueDiscovery()
		return
	}
	if e.polling || d.lastFinished.IsZero() {
		return
	}
	next := d.lastFinished.Add(e.pollInterval())
	if next.Before(d.next) {
		e.setPollTimer(e.bgCtx, next.Sub(e.clock.Now()))
	}
}

func (e *Engine) startPoll(ctx context.Context) {
	if e.shutdown || e.recoveryFailed || e.polling {
		return
	}
	e.reloadConfig()
	d := &e.discovery
	force := d.force
	d.force = false
	d.wakePending = false
	if d.refresh.State == "queued" {
		d.refresh.State = "running"
		d.refresh.Mode = e.refreshMode()
	}
	poller := e.watcher
	var commit func(*watch.PollOutcome) bool
	if w, ok := poller.(*watch.Watcher); ok {
		poller, commit = w.StageDiscovery()
	}
	if force {
		if w, ok := poller.(interface{ InvalidateDiscovery() }); ok {
			w.InvalidateDiscovery()
		}
	}
	cfg, paused, revision := e.cfg, e.paused, e.scopeRevision
	pauseGeneration := d.pausedGeneration
	pollCtx, commitAffiliated := gh.StageAffiliatedRepos(watch.WithScanGate(policy.WithDiscoveryReads(e.readContext(e.bgCtx)), e.reads))
	e.polling = true
	e.publishSnapshot("")
	// Accept only a result for the config and pause generation that requested
	// it. The callback is never run from the network goroutine.
	accept := func(outcome *watch.PollOutcome, err error, login string) bool {
		e.polling = false
		d.probing = nil
		if e.shutdown || pollCtx.Err() != nil {
			return false
		}
		if e.loadActive != nil {
			e.reloadConfig()
		}
		if w, ok := poller.(*watch.Watcher); ok && login == "" {
			login = w.DiscoveryLogin()
		}
		if w, ok := e.watcher.(*watch.Watcher); ok && (w.DiscoveryIdentityExpired() || (login != "" && e.me != "" && !strings.EqualFold(login, e.me))) {
			e.stopReplies()
			w.ForgetDiscoveryIdentity()
			e.clearReviewerFacts()
			e.me = ""
			e.scopeRevision++
			d.awaitingCoverage = true
			e.rebuildInventory(true, false)
			e.publishSnapshot("")
			d.force = true
		}
		if revision != e.scopeRevision || pauseGeneration != d.pausedGeneration {
			if force {
				d.force = true
			}
			if d.refresh.State == "running" {
				d.refresh.State = "queued"
			}
			e.kickPoll(ctx)
			return false
		}
		if commit != nil && err == nil && !commit(outcome) {
			// Do not spin indefinitely when an identity cannot be established.
			d.awaitingCoverage = true
			e.rebuildInventory(true, true)
			if d.refresh.State == "running" {
				d.refresh.State = "failed"
			}
			e.schedulePoll(ctx)
			e.publishSnapshot("")
			return false
		}
		if err == nil {
			commitAffiliated()
			if paused && login != "" {
				e.me = login
			}
		}
		if !paused {
			d.awaitingCoverage = err != nil
		}
		e.rebuildInventory(paused || err != nil, err != nil)
		if d.refresh.State == "running" {
			d.refresh.State = "complete"
			if err != nil {
				d.refresh.State = "failed"
			} else if paused {
				for _, o := range d.inventory.Owners {
					if o.State != "complete" || o.Persistence == "failed" {
						d.refresh.State = "partial"
					}
				}
			} else if d.inventory.State == "partial" {
				d.refresh.State = "partial"
			}
		}
		return true
	}
	if paused {
		e.bgWG.Add(1)
		go func() {
			defer e.bgWG.Done()
			var err error
			if w, ok := poller.(interface {
				PollDiscoveryOnly(context.Context, store.Config) error
			}); ok && force {
				err = w.PollDiscoveryOnly(pollCtx, cfg)
			} else {
				poller.PausedPoll(pollCtx, cfg)
			}
			e.send(func() {
				if !accept(nil, err, "") {
					return
				}
				e.schedulePoll(ctx)
				// Recovered access can release a queued manual request. Policy
				// still forbids watch attempts and auto-posting while paused.
				e.decideAndDispatch(nil)
			})
		}()
		return
	}
	now := e.clock.Now()
	openRepos := e.openRepos(now)
	candidates, versions := e.probeSnapshot(now)
	e.bgWG.Add(1)
	go func() {
		defer e.bgWG.Done()
		result, err := poller.Poll(pollCtx, cfg, openRepos)
		var probed map[state.PRKey]watch.ProbedPR
		if err == nil {
			missing := missingPulls(result, candidates)
			if len(missing) > 0 {
				approved, callErr := callActor(e, pollCtx, func() ([]state.PRKey, error) {
					if e.paused || pauseGeneration != d.pausedGeneration || revision != e.scopeRevision ||
						(result.Me != "" && e.me != "" && !strings.EqualFold(result.Me, e.me)) {
						return nil, nil
					}
					return e.planProbes(missing, versions, result), nil
				})
				if prober, ok := poller.(PRProber); ok && callErr == nil && len(approved) != 0 {
					probed = prober.ProbePRs(pollCtx, approved)
				}
			}
		}
		e.send(func() {
			if !accept(result.Outcome, err, result.Me) {
				// Rotate actual probe attempts even when their data was discarded.
				for key := range probed {
					if pr := e.prs[key]; pr != nil {
						pr.lastProbe = e.clock.Now()
					}
				}
				return
			}
			e.handlePollResult(ctx, result, probed, err, revision, versions)
			if err != nil {
				e.publishSnapshot("")
			}
		})
	}()
}
