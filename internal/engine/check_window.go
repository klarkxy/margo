package engine

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/watch"
)

// Only the actor changes membership. A PR can leave a shared read without
// canceling it for another PR at the same commit.
type checkKey struct {
	client          *gh.Client
	user, repo, sha string
}

type checkMember struct {
	pullVersion
	retry bool
}

type checkFlight struct {
	fresh   bool
	cancel  context.CancelFunc
	members map[*prState]checkMember
}

type checkWindow struct {
	active               map[checkKey]*checkFlight
	lastFresh, lastRetry string
}

// Keys are sorted by repository then PR. Rotate past the last repository
// across refills, choosing the oldest due check within a retry repository.
func nextCheck(queue []*prState, last string) int {
	best := 0
	for i, p := range queue {
		b := queue[best]
		repo, prev := p.key.FullName(), b.key.FullName()
		if repo > last && prev <= last || repo == prev && p.checks != nil && p.checks.At.Before(b.checks.At) {
			best = i
		}
	}
	return best
}

// A newly ready PR needs dispatch or counts against the reserve on the next pass.
func (e *Engine) planChecks(keys []state.PRKey, now time.Time) bool {
	if e.paused || !e.settings.WaitForChecks {
		return false
	}
	w := &e.checkWindow
	slots := max(0, e.concurrency()-e.runningCount()) + 1
	retrySlots := 1
	var fresh, retries []*prState
	for _, k := range keys {
		p := e.prs[k]
		if p.running != nil || p.publishing {
			continue
		}
		if p.ready {
			slots--
			continue
		}
		if !p.decision.NeedChecks || p.obs == nil || p.checksCancel != nil {
			continue
		}
		if p.checks == nil {
			fresh = append(fresh, p)
		} else {
			retries = append(retries, p)
		}
	}
	for _, f := range w.active {
		// Members share the read but each occupies its own admission lane.
		for _, member := range f.members {
			if member.retry {
				retrySlots--
			} else {
				slots--
			}
		}
	}
	// Due rechecks have their own single lane. Pending heads don't reserve
	// review capacity while asleep, even when every review slot is busy.
	return e.fillChecks(retries, retrySlots, &w.lastRetry, now) ||
		e.fillChecks(fresh, slots, &w.lastFresh, now)
}

func (e *Engine) fillChecks(queue []*prState, slots int, last *string, now time.Time) bool {
	for slots > 0 && len(queue) > 0 {
		i := nextCheck(queue, *last)
		p := queue[i]
		queue = append(queue[:i], queue[i+1:]...)
		// A partial decision pass can leave other demands queued across a
		// quota change, cooldown or the end of their retry lifetime.
		d := policy.Decide(e.input(p, now))
		e.applyDecision(p, d, now)
		if p.ready {
			return true
		}
		if !p.decision.NeedChecks {
			continue
		}
		repo := p.key.FullName()
		status := e.readStatus(repo, "get")
		if !status.Allowed {
			e.watchRead(status)
			continue
		}
		if status.Probe {
			if e.readProbe != nil {
				return false
			}
			e.readProbe = p
		}
		*last = repo
		e.joinCheck(p)
		slots--
	}
	return false
}

func (e *Engine) joinCheck(p *prState) {
	w := &e.checkWindow
	key := checkKey{e.readClient(), strings.ToLower(e.me), p.key.FullName(), strings.ToLower(p.obs.HeadSHA)}
	f := w.active[key]
	if f == nil {
		if w.active == nil {
			w.active = make(map[checkKey]*checkFlight)
		}
		ctx, cancel := context.WithCancel(e.readContext(e.bgCtx))
		if p.refreshChecks {
			ctx = watch.WithFreshHeadChecks(ctx)
		}
		f = &checkFlight{fresh: p.refreshChecks, cancel: cancel, members: make(map[*prState]checkMember)}
		w.active[key] = f
		interval, pr, sha := policy.CheckInterval(e.settings.Interval), p.key, p.obs.HeadSHA
		e.bgWG.Add(1)
		go func() {
			defer e.bgWG.Done()
			defer cancel()
			result, err := e.watcher.HeadChecks(ctx, interval, pr.Owner, pr.Repo, sha)
			e.send(func() { e.finishChecks(key, f, result, err) })
		}()
	}
	f.members[p] = checkMember{pullVersion: e.pullVersion(p.key), retry: p.checks != nil}
	p.checksCancel = func() {
		delete(f.members, p)
		if len(f.members) == 0 {
			delete(w.active, key)
			f.cancel()
		}
	}
}

func (e *Engine) finishChecks(key checkKey, f *checkFlight, result gh.ChecksState, err error) {
	if e.shutdown || e.checkWindow.active[key] != f {
		return
	}
	delete(e.checkWindow.active, key)
	now := e.clock.Now()
	keys := make([]state.PRKey, 0, len(f.members))
	probe := false
	for p, v := range f.members {
		p.checksCancel = nil
		if e.readProbe == p {
			e.readProbe = nil
			probe = true
		}
		keys = append(keys, p.key)
		current := e.pullVersion(p.key)
		if e.prs[p.key] != p || e.readClient() != key.client || !strings.EqualFold(e.me, key.user) || current.scope != v.scope || current.requestID != v.requestID || !strings.EqualFold(current.head, key.sha) {
			continue
		}
		// Re-evaluate a queued retry against the original pending/failure
		// horizon before a late response can replace the prior observation.
		if p.checks != nil && !policy.Decide(e.input(p, now)).NeedChecks {
			continue
		}
		if errors.Is(err, errReadHeld) || errors.Is(err, context.Canceled) {
			// A local queue timeout may have no gate change to wake us.
			if e.readStatus(key.repo, "get").Allowed {
				p.checksHeldUntil = now.Add(policy.CheckInterval(e.settings.Interval))
			}
			continue
		}
		logKey := "checks:" + p.key.String()
		state := result
		if err != nil {
			e.logOnce(logKey, "head checks %s: %v", p.key, err)
			if p.checks != nil && p.checks.State == gh.ChecksFailed {
				state = gh.ChecksFailed
			}
		} else {
			delete(e.loggedOnce, logKey)
		}
		if f.fresh {
			p.refreshChecks = false
		}
		p.checks = policy.RecordChecks(p.checks, state, err, now)
		p.checksSha = current.head
	}
	if probe {
		e.wakeReads()
	} else {
		e.decideAndDispatch(keys)
	}
}
