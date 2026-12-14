package engine

import (
	"context"
	"fmt"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/state"
)

type callResult[T any] struct {
	val T
	err error
}

func callActor[T any](e *Engine, ctx context.Context, fn func() (T, error)) (T, error) {
	return callActorDuringDrain(e, ctx, false, fn)
}

// Only the live revalidation of an already admitted publication may run
// during graceful shutdown. All new requests continue to fail with ErrStopped.
func callActorDuringDrain[T any](e *Engine, ctx context.Context, admitted bool, fn func() (T, error)) (T, error) {
	var zero T
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	reply := make(chan callResult[T], 1)
	work := func() {
		if err := ctx.Err(); err != nil {
			reply <- callResult[T]{err: err}
			return
		}
		if e.shutdown && (!admitted || e.shutdownGraceExpired) {
			reply <- callResult[T]{err: ErrStopped}
			return
		}
		val, err := fn()
		reply <- callResult[T]{val: val, err: err}
	}
	select {
	case e.events <- work:
	case <-e.loopDone:
		return zero, ErrStopped
	case <-ctx.Done():
		return zero, ctx.Err()
	}
	select {
	case res := <-reply:
		return res.val, res.err
	case <-e.loopDone:
		select {
		case res := <-reply:
			return res.val, res.err
		default:
			return zero, ErrStopped
		}
	case <-ctx.Done():
		return zero, ctx.Err()
	}
}

func (e *Engine) call(ctx context.Context, fn func() error) error {
	_, err := callActor(e, ctx, func() (struct{}, error) {
		return struct{}{}, fn()
	})
	return err
}

// RecheckClosed issues a live read outside the actor; an old open response
// must not reopen a subsequently closed PR or supersede a new request.
func (e *Engine) RecheckClosed(ctx context.Context, k state.PRKey, client *gh.Client) error {
	version, err := callActor(e, ctx, func() (pullVersion, error) { return e.pullVersion(k), nil })
	if err != nil {
		return err
	}
	live, err := client.GetPR(ctx, k.Owner, k.Repo, k.Number)
	if err != nil || !live.Matches(k.Owner, k.Repo, k.Number) || live.State != "open" || live.HeadSHA == "" {
		return fmt.Errorf("%w: cannot verify that PR %s is open", runner.ErrRefused, k)
	}
	return e.call(ctx, func() error {
		pr := e.prs[k]
		if pr == nil || pr.obs == nil || pr.obs.State != "closed" || e.pullVersion(k) != version {
			return fmt.Errorf("%w: PR %s changed while checking it; retry", runner.ErrRefused, k)
		}
		e.observeOpenPull(k, live.Pull(), e.clock.Now())
		e.publishSnapshot("")
		return nil
	})
}

func (e *Engine) Request(ctx context.Context, k state.PRKey, p state.ReviewParams, via string) (string, error) {
	return callActor(e, ctx, func() (string, error) {
		if existing, ok := e.prs[k]; ok && existing.obs != nil && existing.obs.State == "closed" {
			return "", fmt.Errorf("%w: PR %s is closed; only open PRs can be reviewed", runner.ErrRefused, k)
		}
		now := e.clock.Now()
		req := state.Request{ID: newRequestID(now), Params: p, RequestedAt: now, Via: via}
		if err := e.book.SetRequest(k, req); err != nil {
			e.logf("request %s: %v", k, err)
			return "", err
		}
		pr := e.pr(k)
		pr.dirty = true
		prevRunning := pr.running
		if pr.running != nil && pr.running.cause == "" {
			pr.running.cause = causeSuperseded
			pr.running.cancel()
		}
		e.decideAndDispatch([]state.PRKey{k})
		if pr.running != nil && pr.running != prevRunning && pr.running.attempt.Trigger == policy.TriggerManual {
			return pr.running.attempt.ID, nil
		}
		return "", nil
	})
}

func (e *Engine) Cancel(ctx context.Context, k state.PRKey) error {
	return e.call(ctx, func() error {
		if err := e.book.ClearRequest(k); err != nil {
			e.logf("cancel %s: %v", k, err)
			return err
		}
		if pr, ok := e.prs[k]; ok {
			pr.dirty = true
			if pr.running != nil && pr.running.cause != causeShutdown {
				pr.running.cause = causeUserCanceled
				pr.running.cancel()
			}
		}
		e.decideAndDispatch([]state.PRKey{k})
		return nil
	})
}

func (e *Engine) SetPaused(ctx context.Context, paused bool) error {
	return e.call(ctx, func() error {
		settings, err := e.store.LoadSettings()
		if err != nil {
			e.logf("load settings: %v", err)
			return err
		}
		settings.Paused = paused
		if err := e.store.SaveSettings(settings); err != nil {
			e.logf("save settings: %v", err)
			return err
		}
		if e.paused != paused {
			e.paused = paused
			e.discovery.pausedGeneration++
			if !paused {
				e.discovery.awaitingCoverage = true
				e.queueDiscovery()
			} else {
				for _, pr := range e.prs {
					pr.cancelChecks()
				}
				e.rebuildInventory(true, false)
				// An in-flight generation already schedules its replacement.
				// Pausing alone must not invalidate discovery caches.
				if !e.polling {
					e.configSchedule()
				}
			}
		}
		e.decideAndDispatch(nil)
		return nil
	})
}

func (e *Engine) ConfigChanged() {
	e.send(func() {
		e.reloadConfig()
		e.configSchedule()
		e.decideAndDispatch(nil)
	})
}

func (e *Engine) DocChanged(k state.PRKey) {
	e.send(func() {
		if pr, ok := e.prs[k]; ok {
			pr.dirty = true
		}
		e.decideAndDispatch([]state.PRKey{k})
	})
}

func (e *Engine) Attempts(beforeID string, limit int) []AttemptView {
	reply := make(chan []AttemptView, 1)
	select {
	case e.events <- func() {
		reply <- e.attemptsPage(beforeID, limit)
	}:
	case <-e.loopDone:
		return e.attemptsPage(beforeID, limit)
	}
	select {
	case out := <-reply:
		return out
	case <-e.loopDone:
		select {
		case out := <-reply:
			return out
		default:
			return e.attemptsPage(beforeID, limit)
		}
	}
}

type attemptLookup struct {
	view AttemptView
	ok   bool
}

func (e *Engine) Attempt(id string) (AttemptView, bool) {
	reply := make(chan attemptLookup, 1)
	select {
	case e.events <- func() {
		view, ok := e.attemptByID(id)
		reply <- attemptLookup{view: view, ok: ok}
	}:
	case <-e.loopDone:
		return e.attemptByID(id)
	}
	select {
	case res := <-reply:
		return res.view, res.ok
	case <-e.loopDone:
		select {
		case res := <-reply:
			return res.view, res.ok
		default:
			return e.attemptByID(id)
		}
	}
}
