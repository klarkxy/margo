package engine

import (
	"github.com/klarkxy/margo/internal/state"
)

// publishSnapshot rebuilds the immutable snapshot copy-on-write: PRs whose
// inputs did not change keep their previous *PRView pointer. readiness is
// only set during startup; later calls pass "".
func (e *Engine) publishSnapshot(readiness string) {
	previous := e.snapshot.Load()
	prevByKey := map[state.PRKey]*PRView{}
	var prevVersion uint64
	prevReadiness := "starting"
	if previous != nil {
		prevVersion = previous.Version
		prevReadiness = previous.Readiness
		for _, pv := range previous.PRs {
			prevByKey[pv.Key] = pv
		}
	}
	if readiness == "" {
		readiness = prevReadiness
	}

	keys := make([]state.PRKey, 0, len(e.prs))
	for k := range e.prs {
		keys = append(keys, k)
	}
	prKeyOrder(keys)
	views := make([]*PRView, 0, len(keys))
	for _, key := range keys {
		pr := e.prs[key]
		if prev, ok := prevByKey[key]; ok && pr.view == prev && !pr.dirty {
			views = append(views, prev)
			continue
		}
		view := e.buildPRView(pr)
		pr.view = view
		pr.dirty = false
		views = append(views, view)
	}
	concurrency := e.concurrency()
	snap := &Snapshot{
		Version:          prevVersion + 1,
		Readiness:        readiness,
		Paused:           e.paused,
		Me:               e.me,
		Concurrency:      concurrency,
		Running:          e.runningCount(),
		BreakerOpenUntil: e.breaker.OpenUntil(e.clock.Now()),
		PRs:              views,
	}
	e.snapshot.Store(snap)
}

// buildPRView assembles the immutable view of one PR.
func (e *Engine) buildPRView(pr *prState) *PRView {
	view := &PRView{
		Key:        pr.key,
		Publishing: pr.publishing,
	}
	if pr.obs != nil {
		view.State = pr.obs.State
		view.Head = pr.obs.HeadSHA
		view.Author = pr.obs.Author
	}
	view.Title = pr.title
	view.HTMLURL = pr.htmlURL
	tracked, _, _ := e.book.Facts(pr.key)
	view.Tracked = tracked
	view.Eligible = pr.decision.Eligible
	view.Action = pr.decision.Action
	view.Reason = pr.decision.Reason
	view.At = pr.decision.At
	view.Request = e.book.Request(pr.key)
	if pr.running != nil {
		if v, ok := e.attempts[pr.running.attempt.ID]; ok {
			running := *v
			running.Stage = pr.running.stage
			running.StageAt = pr.running.stageAt
			view.Running = &running
		}
	}
	view.Last = e.lastFinished(pr.key)
	return view
}

// lastFinished returns the newest finished attempt view of one PR.
func (e *Engine) lastFinished(key state.PRKey) *AttemptView {
	keyText := key.String()
	for i := len(e.order) - 1; i >= 0; i-- {
		view := e.attempts[e.order[i]]
		if view == nil || view.PR != keyText || view.Outcome == "" {
			continue
		}
		out := *view
		return &out
	}
	return nil
}

// attemptsPage pages attempt views newest first (actor only).
func (e *Engine) attemptsPage(beforeID string, limit int) []AttemptView {
	out := []AttemptView{}
	started := beforeID == ""
	for i := len(e.order) - 1; i >= 0 && (limit <= 0 || len(out) < limit); i-- {
		id := e.order[i]
		if !started {
			if id == beforeID {
				started = true
			}
			continue
		}
		if view := e.attempts[id]; view != nil {
			out = append(out, *view)
		}
	}
	return out
}

// attemptByID returns one attempt view (actor only).
func (e *Engine) attemptByID(id string) (AttemptView, bool) {
	view, ok := e.attempts[id]
	if !ok {
		return AttemptView{}, false
	}
	return *view, true
}
