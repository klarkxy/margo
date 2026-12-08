package engine

import (
	"context"
	"time"

	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

// Run performs startup recovery and then runs the actor loop until ctx is
// canceled, draining running attempts before returning.
func (e *Engine) Run(ctx context.Context) error {
	readiness := e.recoverStartup(ctx)
	e.publishSnapshot(readiness)
	e.kickPoll(ctx)
	e.loop(ctx)
	return nil
}

// recoverStartup loads the attempt log, appends interrupted for unfinished
// attempts, builds PR entries and starts pending publish reconciliations. It
// runs before the actor loop, so it may touch actor state directly.
func (e *Engine) recoverStartup(ctx context.Context) string {
	readiness := "ready"
	now := e.clock.Now()
	started := map[string]*AttemptView{}
	finished := map[string]bool{}
	recoverFailed := false
	_, scanErr := e.store.ScanAttempts(func(ev state.AttemptEvent) error {
		switch ev.Ev {
		case state.EvStarted:
			key, err := state.ParsePRKey(ev.PR)
			if err != nil {
				return nil
			}
			trigger := policy.Trigger(ev.Trigger)
			if trigger != policy.TriggerManual {
				trigger = policy.TriggerWatch
			}
			view := &AttemptView{
				ID:        ev.ID,
				PR:        ev.PR,
				Head:      ev.Head,
				Trigger:   trigger,
				Retry:     ev.Retry,
				StartedAt: ev.At,
			}
			started[ev.ID] = view
			e.attempts[ev.ID] = view
			e.order = append(e.order, ev.ID)
			pr := e.pr(key)
			pr.gen = 0
			if trigger == policy.TriggerWatch && now.Sub(ev.At) < 24*time.Hour {
				e.watchStarts = append(e.watchStarts, ev.At)
			}
		case state.EvFinished:
			finished[ev.ID] = true
			view, ok := e.attempts[ev.ID]
			if !ok {
				return nil
			}
			view.Outcome = ev.Outcome
			view.ErrorClass = policy.ErrorClass(ev.ErrorClass)
			view.Error = ev.Error
			view.Stage = ev.Stage
			view.FinishedAt = ev.At
			view.Model = ev.Model
			view.ModelSource = ev.ModelSource
			view.DraftID = ev.DraftID
			view.LogDir = ev.LogDir
			view.Usage = ev.Usage
			view.Perf = ev.Perf
			delete(started, ev.ID)
			key, err := state.ParsePRKey(view.PR)
			if err != nil {
				return nil
			}
			pr := e.pr(key)
			pr.summaries = append(pr.summaries, policy.AttemptSummary{
				ID: view.ID, Head: view.Head, Trigger: view.Trigger, Retry: view.Retry,
				Outcome: view.Outcome, ErrorClass: view.ErrorClass,
				StartedAt: view.StartedAt, FinishedAt: view.FinishedAt,
			})
		case state.EvPublished:
			if view, ok := e.attempts[ev.ID]; ok {
				view.Publish = ev.Publish
			}
		}
		return nil
	})
	if scanErr != nil {
		e.logf("scan attempt log: %v", scanErr)
		readiness = "recovery_failed"
	}
	for _, view := range started {
		ev := state.AttemptEvent{
			Ev: state.EvFinished, ID: view.ID, At: now,
			Outcome: state.OutcomeInterrupted,
		}
		if err := e.store.AppendAttempt(ev); err != nil {
			e.logf("recover attempt %s: %v", view.ID, err)
			recoverFailed = true
			continue
		}
		view.Outcome = state.OutcomeInterrupted
		view.FinishedAt = now
		key, err := state.ParsePRKey(view.PR)
		if err == nil {
			pr := e.pr(key)
			pr.summaries = append(pr.summaries, policy.AttemptSummary{
				ID: view.ID, Head: view.Head, Trigger: view.Trigger, Retry: view.Retry,
				Outcome:   state.OutcomeInterrupted,
				StartedAt: view.StartedAt, FinishedAt: now,
			})
		}
	}
	if recoverFailed {
		readiness = "recovery_failed"
	}

	settings, err := e.store.LoadSettings()
	if err != nil {
		e.logf("load settings: %v", err)
	}
	e.paused = settings.Paused

	for _, key := range e.book.Keys() {
		e.pr(key)
	}

	// Reload config and size the worker pool.
	e.reloadConfig()

	// Reconcile interrupted publishes.
	for _, draftID := range e.book.PendingIntents() {
		draft, err := e.book.LoadDraft(draftID)
		if err != nil || draft.PublishIntent == nil {
			continue
		}
		intentID := draft.PublishIntent.ID
		go func(draftID, intentID string) {
			if err := e.publisher.Reconcile(ctx, draftID, intentID); err != nil {
				e.send(func() { e.logf("reconcile publish %s: %v", draftID, err) })
			}
			k, kerr := e.draftKey(draftID)
			e.send(func() {
				if kerr == nil {
					e.decideAndDispatch([]state.PRKey{k})
				} else {
					e.decideAndDispatch(nil)
				}
			})
		}(draftID, intentID)
	}

	if e.haveConfig {
		for _, repo := range e.cfg.Repos {
			if repo.Path != "" {
				source.PruneWorktrees(ctx, repo.Path)
			}
		}
	}
	store.CleanupLogs(now, e.settings.Logs)
	return readiness
}

// pr returns the actor state of one PR, creating it when missing.
func (e *Engine) pr(key state.PRKey) *prState {
	pr, ok := e.prs[key]
	if !ok {
		pr = &prState{key: key}
		e.prs[key] = pr
	}
	return pr
}

// draftKey resolves a draft ID to its PR key via the book.
func (e *Engine) draftKey(id string) (state.PRKey, error) {
	draft, err := e.book.LoadDraft(id)
	if err != nil {
		return state.PRKey{}, err
	}
	return state.NewPRKey(draft.Owner, draft.Repo, draft.Number), nil
}

// send posts an event into the actor loop. Once the loop has exited the
// event is dropped instead of blocking the caller forever.
func (e *Engine) send(fn func()) {
	select {
	case e.events <- fn:
	case <-e.loopDone:
	}
}

// loop is the actor. Handlers re-decide and dispatch through
// decideAndDispatch.
func (e *Engine) loop(ctx context.Context) {
	defer close(e.loopDone)
	done := ctx.Done()
	for {
		if e.shutdown && len(e.runningAttempts()) == 0 {
			return
		}
		select {
		case fn := <-e.events:
			fn()
		case <-done:
			e.beginShutdown()
			done = nil
		}
	}
}

func (e *Engine) runningAttempts() []*runningAttempt {
	var out []*runningAttempt
	for _, pr := range e.prs {
		if pr.running != nil {
			out = append(out, pr.running)
		}
	}
	return out
}

func (e *Engine) beginShutdown() {
	e.shutdown = true
	if e.pollTimer != nil {
		e.pollTimer()
	}
	for _, pr := range e.prs {
		if pr.timerStop != nil {
			pr.timerStop()
		}
		if pr.running != nil && pr.running.cause == "" {
			pr.running.cause = causeShutdown
			pr.running.cancel()
		}
	}
}
