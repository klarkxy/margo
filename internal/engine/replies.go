package engine

import (
	"context"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/followup"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/state"
)

const replyInterval = 5 * time.Minute

type replySchedule struct {
	writing    string
	afterWrite []func()
	timer      func() bool
	cancel     context.CancelFunc
	epoch      uint64
	viewer     int64
	enabled    time.Time
}

func (e *Engine) stopReplies() {
	r := &e.replies
	r.epoch++
	for _, pr := range e.prs {
		pr.rechecks = nil
	}
	if r.timer != nil {
		r.timer()
		r.timer = nil
	}
	if r.cancel != nil {
		r.cancel()
	}
}

// Only the actor snapshots monitoring state. One background writer owns all
// inboxes, even across pause/resume and configuration changes.
func (e *Engine) startReplies() {
	r := &e.replies
	if e.shutdown || e.paused || e.recoveryFailed || r.timer != nil || r.cancel != nil {
		return
	}
	c, login := e.readClient(), e.me
	if c == nil {
		return
	}
	viewer := c.ViewerID(login)
	if viewer <= 0 {
		return
	}
	if r.viewer != viewer {
		enabled := c.ViewerTime(login)
		if enabled.IsZero() {
			return
		}
		r.viewer, r.enabled = viewer, enabled
	}
	enabled := r.enabled
	epoch := r.epoch
	r.timer = e.clock.AfterFunc(replyInterval, func() {
		e.send(func() {
			if epoch == r.epoch {
				r.timer = nil
				e.startReplies()
			}
		})
	})
	monitored := map[string]bool{}
	for _, repo := range e.discovery.inventory.Repos {
		if repo.InScope && repo.Scan != "blocked" && repo.ReadPulls == string(gh.AccessAvailable) {
			monitored[strings.ToLower(repo.Name)] = true
		}
	}
	// A repository cursor covers every registered root, including PRs still
	// awaiting verification. Only a known closure excludes a PR from discovery.
	closed := map[state.PRKey]bool{}
	for key, pr := range e.prs {
		if pr.obs != nil && pr.obs.State == "closed" {
			closed[key] = true
		}
	}
	if len(monitored) == 0 {
		return
	}
	ctx, cancel := context.WithCancel(gh.WithReadLimits(e.readContext(e.bgCtx), 30*time.Second, e.clock.Now))
	r.cancel = cancel
	e.bgWG.Add(1)
	go func() {
		defer e.bgWG.Done()
		defer cancel()
		repos := followup.Registered(e.book, viewer, func(k state.PRKey) bool { return monitored[k.FullName()] && !closed[k] })
		for repo, idx := range repos {
			if ctx.Err() != nil || c.ViewerID(login) != viewer {
				break
			}
			err := followup.Poll(ctx, e.store, c, login, repo, idx, enabled)
			if err == nil {
				// The actor grants the single writer exclusive access before it reads
				// finding eligibility. Never hold the actor across GitHub requests.
				err = e.call(ctx, func() error { r.writing = repo; return nil })
				if err == nil {
					err = followup.QueueRechecks(ctx, e.store, e.book, c, login, repo, idx)
				}
			}
			queued := make(map[state.PRKey][]followup.Recheck)
			if b, loadErr := followup.LoadInbox(e.store, c.BaseURL, viewer, repo); loadErr == nil {
				for _, q := range b.Rechecks {
					if !closed[q.PR] && q.PR.FullName() == repo && len(q.Triggers) > 0 {
						queued[q.PR] = append(queued[q.PR], q)
					}
				}
			}
			e.send(func() {
				// Release on error and cancellation too. The next writer must wait
				// for this actor turn, including all deferred result commits.
				flush := r.afterWrite
				r.writing, r.afterWrite = "", nil
				keys := make([]state.PRKey, 0, len(queued))
				if epoch == r.epoch && c.ViewerID(login) == viewer {
					for k, requests := range queued {
						if pr := e.prs[k]; pr != nil {
							pr.rechecks = requests
							keys = append(keys, k)
						}
					}
				}
				for _, finish := range flush {
					finish()
				}
				prKeyOrder(keys)
				e.dispatchRechecks(keys, e.clock.Now())
				if len(keys) > 0 {
					e.publishSnapshot("")
				}
			})
			if err != nil && ctx.Err() == nil {
				code := gh.ReadErrorCode(err)
				e.send(func() { e.logf("reply discovery %s: %s", repo, code) })
				if code == "rate_limited" || c.ReadBlockedUntil("core").After(e.clock.Now()) {
					break
				}
			}
		}
		e.send(func() {
			r.cancel = nil
			if r.timer == nil && !e.discovery.awaitingCoverage {
				e.startReplies()
			}
		})
	}()
}
