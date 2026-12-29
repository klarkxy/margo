package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/klarkxy/margo/internal/followup"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/state"
)

const replyInterval = 5 * time.Minute

type reviewHeadRecord struct {
	head string
	seq  uint64
}

type replySchedule struct {
	mu            sync.Mutex
	cond          *sync.Cond
	writing       map[string]bool
	writeSeq      map[string]uint64
	writeDone     map[string]uint64
	actorBusy     map[string]int
	afterWrite    map[string][]func()
	reviewHeadSeq uint64
	reviewHeads   map[state.PRKey]reviewHeadRecord
	onPassDone    []func()
	onCommit      func(repo string) // test hook invoked inside per-repo local commit
	timer         func() bool
	cancel        context.CancelFunc
	epoch         uint64
	viewer        int64
	enabled       time.Time
}

type quarantinedLog struct {
	repo    string
	prNum   int
	failure followup.PRFailure
}

func (r *replySchedule) isWriting(repo string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.writing[repo]
}

func (r *replySchedule) hasWriters() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.writing) != 0
}

func (r *replySchedule) currentEpoch() uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.epoch
}

func (r *replySchedule) recordReviewHead(k state.PRKey, head string) {
	if head == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.reviewHeads == nil {
		r.reviewHeads = make(map[state.PRKey]reviewHeadRecord)
	}
	r.reviewHeadSeq++
	r.reviewHeads[k] = reviewHeadRecord{head: head, seq: r.reviewHeadSeq}
}

func (r *replySchedule) currentReviewHeadSeq() uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reviewHeadSeq
}

func (r *replySchedule) resolveReviewHead(k state.PRKey, fetchedHead string, beforeSeq uint64) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if rec, ok := r.reviewHeads[k]; ok && rec.seq > beforeSeq && rec.head != "" && !strings.EqualFold(rec.head, fetchedHead) {
		return rec.head
	}
	return fetchedHead
}

func (e *Engine) tryEnterActorRepo(repo string) bool {
	r := &e.replies
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.writing[repo] {
		return false
	}
	if r.actorBusy == nil {
		r.actorBusy = make(map[string]int)
	}
	r.actorBusy[repo]++
	return true
}

func (e *Engine) enterActorOrAfterWrite(repo string, fn func()) bool {
	r := &e.replies
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.writing[repo] {
		if r.afterWrite == nil {
			r.afterWrite = make(map[string][]func())
		}
		r.afterWrite[repo] = append(r.afterWrite[repo], fn)
		return false
	}
	if r.actorBusy == nil {
		r.actorBusy = make(map[string]int)
	}
	r.actorBusy[repo]++
	return true
}

func (e *Engine) enterActorOrWait(repo string) chan struct{} {
	r := &e.replies
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.writing[repo] {
		wait := make(chan struct{})
		if r.afterWrite == nil {
			r.afterWrite = make(map[string][]func())
		}
		r.afterWrite[repo] = append(r.afterWrite[repo], func() { close(wait) })
		return wait
	}
	if r.actorBusy == nil {
		r.actorBusy = make(map[string]int)
	}
	r.actorBusy[repo]++
	return nil
}

func (e *Engine) leaveActorRepo(repo string) {
	r := &e.replies
	r.mu.Lock()
	r.actorBusy[repo]--
	if r.actorBusy[repo] <= 0 {
		delete(r.actorBusy, repo)
		if r.cond != nil {
			r.cond.Broadcast()
		}
	}
	r.mu.Unlock()
}

// beginReplyWrite reserves local commit exclusivity for a single repository
// without waiting for an actor turn, so background work can drain cleanly even
// while the actor is shutting down or stopped.
func (e *Engine) beginReplyWrite(ctx context.Context, epoch uint64, repo string) (uint64, bool) {
	r := &e.replies
	r.mu.Lock()
	if ctx.Err() != nil || epoch != r.epoch {
		r.mu.Unlock()
		return 0, false
	}
	if r.writing == nil {
		r.writing = make(map[string]bool)
	}
	if r.writeSeq == nil {
		r.writeSeq = make(map[string]uint64)
	}
	if r.cond == nil {
		r.cond = sync.NewCond(&r.mu)
	}
	r.writing[repo] = true
	r.writeSeq[repo]++
	seq := r.writeSeq[repo]
	for r.actorBusy[repo] > 0 {
		r.cond.Wait()
	}
	if ctx.Err() != nil || epoch != r.epoch {
		var flush []func()
		if r.writeSeq[repo] == seq {
			delete(r.writing, repo)
			flush = r.afterWrite[repo]
			delete(r.afterWrite, repo)
		}
		r.mu.Unlock()
		if len(flush) > 0 {
			e.send(func() {
				for _, fn := range flush {
					fn()
				}
				e.dispatch(e.clock.Now())
				e.publishSnapshot("")
			})
		}
		return 0, false
	}
	r.mu.Unlock()
	return seq, true
}

func (e *Engine) clearReplyWrite(repo string, seq uint64) ([]func(), uint64) {
	r := &e.replies
	r.mu.Lock()
	defer r.mu.Unlock()
	var flush []func()
	if r.writeSeq[repo] == seq {
		delete(r.writing, repo)
		delete(r.writeDone, repo)
		flush = r.afterWrite[repo]
		delete(r.afterWrite, repo)
	}
	return flush, r.epoch
}

// clearCompletedWrites releases any already-finished local writes whose actor
// delivery was stranded when the actor loop exited.
func (r *replySchedule) clearCompletedWrites() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for repo, seq := range r.writeDone {
		if r.writeSeq[repo] == seq {
			delete(r.writing, repo)
			delete(r.afterWrite, repo)
		}
		delete(r.writeDone, repo)
	}
}

func (e *Engine) finishPollWrite(repo string, seq uint64) {
	r := &e.replies
	r.mu.Lock()
	if r.writeSeq[repo] == seq {
		if r.writeDone == nil {
			r.writeDone = make(map[string]uint64)
		}
		r.writeDone[repo] = seq
	}
	r.mu.Unlock()
	work := func() {
		flush, _ := e.clearReplyWrite(repo, seq)
		for _, finish := range flush {
			finish()
		}
		now := e.clock.Now()
		e.dispatch(now)
		e.retryDeferredPublications(now)
		e.publishSnapshot("")
	}
	select {
	case e.events <- work:
		select {
		case <-e.loopDone:
			e.clearReplyWrite(repo, seq)
		default:
		}
	case <-e.loopDone:
		e.clearReplyWrite(repo, seq)
	}
}

func (e *Engine) finishReplyWrite(repo string, seq, epoch uint64, c *gh.Client, login string, viewer int64, queued map[state.PRKey][]followup.Recheck, quarantined []quarantinedLog) {
	r := &e.replies
	r.mu.Lock()
	if r.writeSeq[repo] == seq {
		if r.writeDone == nil {
			r.writeDone = make(map[string]uint64)
		}
		r.writeDone[repo] = seq
	}
	r.mu.Unlock()
	work := func() {
		for _, q := range quarantined {
			key := fmt.Sprintf("reply-quarantine:%s#%d", q.repo, q.prNum)
			e.logOnce(key, "reply discovery %s#%d quarantined (%s, failures=%d, next_try=%s)", q.repo, q.prNum, q.failure.Code, q.failure.Count, q.failure.NextTryAt.Format(time.RFC3339))
		}
		flush, currentEpoch := e.clearReplyWrite(repo, seq)
		if epoch == currentEpoch && c.ViewerID(login) == viewer {
			for k, requests := range queued {
				if pr := e.prs[k]; pr != nil {
					pr.rechecks = requests
				}
			}
		}
		for _, finish := range flush {
			finish()
		}
		// Resume due full reviews and targeted rechecks first, including those
		// whose poll produced no commands, then retry deferred publications.
		now := e.clock.Now()
		e.dispatch(now)
		e.retryDeferredPublications(now)
		e.publishSnapshot("")
	}
	select {
	case e.events <- work:
		select {
		case <-e.loopDone:
			e.clearReplyWrite(repo, seq)
		default:
		}
	case <-e.loopDone:
		e.clearReplyWrite(repo, seq)
	}
}

func (e *Engine) deliverReplyInbox(epoch uint64, c *gh.Client, login string, viewer int64, queued map[state.PRKey][]followup.Recheck, quarantined []quarantinedLog) {
	e.send(func() {
		r := &e.replies
		for _, q := range quarantined {
			key := fmt.Sprintf("reply-quarantine:%s#%d", q.repo, q.prNum)
			e.logOnce(key, "reply discovery %s#%d quarantined (%s, failures=%d, next_try=%s)", q.repo, q.prNum, q.failure.Code, q.failure.Count, q.failure.NextTryAt.Format(time.RFC3339))
		}
		if epoch == r.currentEpoch() && c.ViewerID(login) == viewer {
			for k, requests := range queued {
				if pr := e.prs[k]; pr != nil {
					pr.rechecks = requests
				}
			}
		}
		now := e.clock.Now()
		e.dispatch(now)
		e.retryDeferredPublications(now)
		e.publishSnapshot("")
	})
}

func (e *Engine) stopReplies() {
	r := &e.replies
	r.mu.Lock()
	r.epoch++
	r.mu.Unlock()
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

func (e *Engine) followupEnabled() bool {
	return e.cfg.FollowUpEnabled()
}

// Only the actor snapshots monitoring state. One background writer owns all
// inboxes, even across pause/resume and configuration changes.
func (e *Engine) startReplies() {
	r := &e.replies
	if !e.followupEnabled() || e.shutdown || e.paused || e.recoveryFailed || r.timer != nil || r.cancel != nil {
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
	epoch := r.currentEpoch()
	onCommit := r.onCommit
	r.timer = e.clock.AfterFunc(replyInterval, func() {
		e.send(func() {
			if epoch == r.currentEpoch() {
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
		repoNames := make([]string, 0, len(repos))
		for repo := range repos {
			repoNames = append(repoNames, repo)
		}
		slices.Sort(repoNames)
		freshRepoIndex := func(target string) followup.Index {
			return followup.Registered(e.book, viewer, func(k state.PRKey) bool {
				return k.FullName() == target && monitored[target] && !closed[k]
			})[target]
		}
		failures := make(map[string]string)
		for _, repo := range repoNames {
			if ctx.Err() != nil || c.ViewerID(login) != viewer {
				break
			}
			idx := freshRepoIndex(repo)
			if !idx.HasRoots() {
				continue
			}
			var repoQueued map[state.PRKey][]followup.Recheck
			var repoQuarantined []quarantinedLog
			loadRepoInbox := func() {
				b, loadErr := followup.LoadInbox(e.store, c.BaseURL, viewer, repo)
				if loadErr != nil {
					return
				}
				for _, q := range b.Rechecks {
					if !closed[q.PR] && q.PR.FullName() == repo && len(q.Triggers) > 0 {
						if repoQueued == nil {
							repoQueued = make(map[state.PRKey][]followup.Recheck)
						}
						repoQueued[q.PR] = append(repoQueued[q.PR], q)
					}
				}
				for prNum, fail := range b.PRFailures {
					if fail.Quarantined() {
						repoQuarantined = append(repoQuarantined, quarantinedLog{repo: repo, prNum: prNum, failure: fail})
					}
				}
			}
			commitPoll := func(write func() error) error {
				seq, ok := e.beginReplyWrite(ctx, epoch, repo)
				if !ok {
					return context.Canceled
				}
				defer e.finishPollWrite(repo, seq)
				return write()
			}
			committed := false
			commitRepo := func(write func() error) error {
				seq, ok := e.beginReplyWrite(ctx, epoch, repo)
				if !ok {
					return context.Canceled
				}
				committed = true
				defer func() {
					loadRepoInbox()
					e.finishReplyWrite(repo, seq, epoch, c, login, viewer, repoQueued, repoQuarantined)
				}()
				if onCommit != nil {
					onCommit(repo)
				}
				return write()
			}
			err := followup.PollWithCommit(ctx, e.store, c, login, repo, idx, enabled, func() followup.Index { return freshRepoIndex(repo) }, commitPoll)
			if err == nil {
				idx = freshRepoIndex(repo)
				beforeSeq := e.replies.currentReviewHeadSeq()
				err = followup.QueueRechecksWithOptions(ctx, e.store, e.book, c, login, repo, idx, e.clock.Now(), followup.QueueOptions{
					Commit: commitRepo,
					ResolveHead: func(k state.PRKey, fetchedHead string) string {
						return e.replies.resolveReviewHead(k, fetchedHead, beforeSeq)
					},
				})
			}
			if !committed {
				loadRepoInbox()
				if len(repoQueued) > 0 || len(repoQuarantined) > 0 {
					e.deliverReplyInbox(epoch, c, login, viewer, repoQueued, repoQuarantined)
				}
			}
			if err != nil && ctx.Err() == nil {
				code := gh.ReadErrorCode(err)
				if errors.Is(err, followup.ErrReplyPagesChanged) {
					code = "reply_pages_changed"
				}
				failures[repo] = code
				if code == "rate_limited" || c.ReadBlockedUntil("core").After(e.clock.Now()) {
					break
				}
			}
		}
		e.send(func() {
			for repo, code := range failures {
				e.logf("reply discovery %s: %s", repo, code)
			}
			r.cancel = nil
			passDone := r.onPassDone
			r.onPassDone = nil
			for _, fn := range passDone {
				fn()
			}
			now := e.clock.Now()
			e.dispatch(now)
			e.retryDeferredPublications(now)
			e.publishSnapshot("")
			if r.timer == nil && !e.discovery.awaitingCoverage {
				e.startReplies()
			}
		})
	}()
}
