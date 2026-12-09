package engine

import (
	"context"

	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
)

type callResult[T any] struct {
	val T
	err error
}

// callActor posts fn to the actor and waits for its result without mutating
// caller-owned variables from the actor goroutine.
func callActor[T any](e *Engine, ctx context.Context, fn func() (T, error)) (T, error) {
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
		if e.shutdown {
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

// call posts fn to the actor and waits for it to run.
func (e *Engine) call(ctx context.Context, fn func() error) error {
	_, err := callActor(e, ctx, func() (struct{}, error) {
		return struct{}{}, fn()
	})
	return err
}

// Request records a manual review request for one PR. It returns the attempt
// ID when dispatch started a new manual attempt immediately, or "".
func (e *Engine) Request(ctx context.Context, k state.PRKey, p state.ReviewParams, via string) (string, error) {
	return callActor(e, ctx, func() (string, error) {
		now := e.clock.Now()
		req := state.Request{ID: newRequestID(now), Params: p, RequestedAt: now, Via: via}
		if err := e.book.SetRequest(k, req); err != nil {
			e.logf("request %s: %v", k, err)
			return "", err
		}
		pr := e.pr(k)
		pr.dirty = true
		prevRunning := pr.running
		// A manual request preempts a running attempt, like legacy CancelStop.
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

// Cancel drops the manual request of one PR and stops a running attempt.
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

// SetPaused persists and applies the paused setting.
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
		e.paused = paused
		e.decideAndDispatch(nil)
		return nil
	})
}

// ConfigChanged reloads the config, resizes the pool and re-decides all PRs.
func (e *Engine) ConfigChanged() {
	e.send(func() {
		e.reloadConfig()
		e.decideAndDispatch(nil)
	})
}

// DocChanged re-decides one PR after the API changed its document.
func (e *Engine) DocChanged(k state.PRKey) {
	e.send(func() {
		if pr, ok := e.prs[k]; ok {
			pr.dirty = true
		}
		e.decideAndDispatch([]state.PRKey{k})
	})
}

// Attempts returns attempt views newest first, paging by ID.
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

// Attempt returns one attempt view by ID.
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
