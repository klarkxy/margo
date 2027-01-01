package engine

import (
	"context"
	"time"

	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
)

const maxRefCleanups = 2

// Actor-owned. A busy repo keeps its running item at the front until Git
// returns, even if a reopen cancels it. Rotate repos after each attempt.
type pullRefCleanup struct {
	queues  map[string][]*closeCleanup
	ready   []string
	running int
	remove  func(context.Context, state.PRKey) error
}

func (e *Engine) queuePullRef(c *closeCleanup) {
	if e.shutdown || e.bgCtx.Err() != nil {
		return
	}
	gc := &e.refGC
	repo := c.key.FullName()
	if len(gc.queues[repo]) == 0 {
		gc.ready = append(gc.ready, repo)
	}
	c.queued = true
	gc.queues[repo] = append(gc.queues[repo], c)
	e.dispatchPullRefs()
}

func (gc *pullRefCleanup) pop(repo string) {
	q := gc.queues[repo]
	q[0] = nil
	if len(q) == 1 {
		delete(gc.queues, repo)
	} else {
		gc.queues[repo] = q[1:]
		gc.ready = append(gc.ready, repo)
	}
}

func (e *Engine) dispatchPullRefs() {
	gc := &e.refGC
	for gc.running < maxRefCleanups && len(gc.ready) > 0 && !e.shutdown && e.bgCtx.Err() == nil {
		repo := gc.ready[0]
		gc.ready = gc.ready[1:]
		c := gc.queues[repo][0]
		pr := e.prs[c.key]
		if pr.cleanup != c {
			gc.pop(repo)
			continue
		}
		gc.running++
		ctx, cancel := context.WithTimeout(e.bgCtx, 5*time.Second)
		c.cancelRef = cancel
		e.bgWG.Add(1)
		go func() {
			defer e.bgWG.Done()
			defer cancel()
			err := gc.remove(ctx, c.key)
			e.send(func() { e.finishPullRef(c, err) })
		}()
	}
}

func (e *Engine) finishPullRef(c *closeCleanup, err error) {
	e.refGC.running--
	e.refGC.pop(c.key.FullName())
	defer e.dispatchPullRefs()
	pr := e.prs[c.key]
	if pr.cleanup != c || e.shutdown || e.bgCtx.Err() != nil {
		return
	}
	c.cancelRef = nil
	c.queued = false
	c.ref = err != nil
	if err != nil {
		c.refFailures++
		c.refRetryAt = e.clock.Now().Add(policy.Backoff(c.refFailures))
		e.logf("remove pull ref %s: %v", c.key, err)
	} else if !c.drafts && !c.request {
		pr.cleanup = nil
	}
}
