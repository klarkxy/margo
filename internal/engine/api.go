package engine

import (
	"context"

	"github.com/klarkxy/margo/internal/state"
)

// call posts fn to the actor and waits for it to run.
func (e *Engine) call(ctx context.Context, fn func()) error {
	done := make(chan struct{})
	e.events <- func() {
		defer close(done)
		fn()
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Request records a manual review request for one PR. It returns the attempt
// ID when dispatch started the attempt immediately, or "".
func (e *Engine) Request(ctx context.Context, k state.PRKey, p state.ReviewParams, via string) (string, error) {
	var attemptID string
	err := e.call(ctx, func() {
		req := state.Request{Params: p, RequestedAt: e.clock.Now(), Via: via}
		if err := e.book.SetRequest(k, req); err != nil {
			e.logf("request %s: %v", k, err)
			return
		}
		pr := e.pr(k)
		// A manual request preempts a running attempt, like legacy CancelStop.
		if pr.running != nil && pr.running.cause == "" {
			pr.running.cause = causeSuperseded
			pr.running.cancel()
		}
		e.decideAndDispatch([]state.PRKey{k})
		if pr.running != nil && pr.running.attempt.Trigger == "manual" {
			attemptID = pr.running.attempt.ID
		}
	})
	return attemptID, err
}

// Cancel drops the manual request of one PR and stops a running attempt.
func (e *Engine) Cancel(ctx context.Context, k state.PRKey) error {
	return e.call(ctx, func() {
		if err := e.book.ClearRequest(k); err != nil {
			e.logf("cancel %s: %v", k, err)
		}
		pr := e.pr(k)
		if pr.running != nil && pr.running.cause == "" {
			pr.running.cause = causeStopped
			pr.running.cancel()
		}
		e.decideAndDispatch([]state.PRKey{k})
	})
}

// SetPaused persists and applies the paused setting.
func (e *Engine) SetPaused(ctx context.Context, paused bool) error {
	return e.call(ctx, func() {
		settings, err := e.store.LoadSettings()
		if err != nil {
			e.logf("load settings: %v", err)
		}
		settings.Paused = paused
		if err := e.store.SaveSettings(settings); err != nil {
			e.logf("save settings: %v", err)
			return
		}
		e.paused = paused
		e.decideAndDispatch(nil)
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
	e.send(func() { e.decideAndDispatch([]state.PRKey{k}) })
}

// Attempts returns attempt views newest first, paging by ID.
func (e *Engine) Attempts(beforeID string, limit int) []AttemptView {
	done := make(chan struct{})
	var out []AttemptView
	e.events <- func() {
		defer close(done)
		out = e.attemptsPage(beforeID, limit)
	}
	select {
	case <-done:
	case <-e.loopDone:
		// The actor exited; its state is immutable now.
		out = e.attemptsPage(beforeID, limit)
	}
	return out
}

// Attempt returns one attempt view by ID.
func (e *Engine) Attempt(id string) (AttemptView, bool) {
	done := make(chan struct{})
	var view AttemptView
	var ok bool
	e.events <- func() {
		defer close(done)
		view, ok = e.attemptByID(id)
	}
	select {
	case <-done:
	case <-e.loopDone:
		view, ok = e.attemptByID(id)
	}
	return view, ok
}
