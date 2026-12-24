package engine

import (
	"slices"

	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
)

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
	openPRs := make([]previewPR, 0, len(keys))
	for _, key := range keys {
		pr := e.prs[key]
		if pr.obs != nil && pr.obs.State == "open" {
			tracked, hasPosted, _ := e.book.Facts(pr.key)
			openPRs = append(openPRs, previewPR{
				Repo:               pr.key.FullName(),
				Author:             pr.obs.Author,
				AuthorAssociation:  pr.obs.AuthorAssociation,
				Draft:              pr.obs.Draft,
				ReviewersKnown:     pr.obs.ReviewersKnown,
				RequestedReviewers: slices.Clone(pr.obs.RequestedReviewers),
				HasPostedDraft:     tracked && hasPosted,
			})
		}
		if prev, ok := prevByKey[key]; ok && pr.view == prev && !pr.dirty && previous.Me == e.me {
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
		Watch: e.inventorySnapshot(views), config: e.cfg, openPRs: openPRs,
		Version:          prevVersion + 1,
		Readiness:        readiness,
		Paused:           e.paused,
		Me:               e.me,
		Concurrency:      concurrency,
		Running:          e.runningCount(),
		BreakerOpenUntil: e.breakerOpenUntilForSelection(e.cfg.Model, e.clock.Now()),
		PRs:              views,
	}
	e.snapshot.Store(snap)
}

func (e *Engine) buildPRView(pr *prState) *PRView {
	view := &PRView{
		VerificationPending: pr.verificationPending, VerificationReason: pr.verificationReason,
		Key:        pr.key,
		Publishing: pr.publishing,
	}
	if pr.obs != nil {
		view.State = pr.obs.State
		view.Head = pr.obs.HeadSHA
		view.Author = pr.obs.Author
		view.AuthorAssociation = pr.obs.AuthorAssociation
	}
	view.Title = pr.title
	view.HTMLURL = pr.htmlURL
	tracked, hasPosted, _ := e.book.Facts(pr.key)
	view.Tracked = tracked
	view.HasPostedDraft = &hasPosted
	view.Eligible = pr.decision.Eligible
	view.Action = pr.decision.Action
	view.Reason = pr.decision.Reason
	view.RuleReason = pr.decision.RuleReason
	if pr.decision.MatchedRuleIndex >= 0 && (pr.decision.RuleReason == policy.ReasonRuleReview || pr.decision.RuleReason == policy.ReasonRuleSkip) {
		idx := pr.decision.MatchedRuleIndex
		view.MatchedRuleIndex = &idx
		view.MatchedRuleName = pr.decision.MatchedRuleName
	}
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
	view.Current = e.currentRun(pr, view)
	view.AttemptsRevision = pr.historyRev
	return view
}

// indexStartedAttempt maintains the position of the newest occurrence so
// history cursors keep their original newest-start-first meaning.
func (e *Engine) indexStartedAttempt(view *AttemptView) {
	if e.attemptPositions == nil {
		e.attemptPositions = make(map[string]int)
	}
	e.attemptPositions[view.ID] = len(e.order)
	e.attempts[view.ID] = view
	e.order = append(e.order, view.ID)
	if key, err := state.ParsePRKey(view.PR); err == nil {
		if pr, ok := e.prs[key]; ok {
			pr.historyRev++
		}
	}
}

func (e *Engine) indexFinishedAttempt(pr *prState, view *AttemptView) {
	if view.Outcome == "" {
		return
	}
	pr.historyRev++
	position := e.attemptPositions[view.ID]
	// Completions may be replayed out of order. Original history order is by
	// started event position, not by completion timestamp.
	if pr.lastFinishedID == "" || position > e.attemptPositions[pr.lastFinishedID] {
		pr.lastFinishedID = view.ID
	}
	e.indexDraft(view)
}

func (e *Engine) indexDraft(view *AttemptView) {
	position := e.attemptPositions[view.ID]
	if view.DraftID != "" {
		if e.lastByDraft == nil {
			e.lastByDraft = make(map[string]string)
		}
		if prior := e.lastByDraft[view.DraftID]; prior == "" || position > e.attemptPositions[prior] {
			e.lastByDraft[view.DraftID] = view.ID
			e.draftMetaRev.Add(1)
		}
	}
}

func (e *Engine) lastFinished(key state.PRKey) *AttemptView {
	pr := e.prs[key]
	if pr == nil || pr.lastFinishedID == "" {
		return nil
	}
	out := *e.attempts[pr.lastFinishedID]
	return &out
}

func (e *Engine) attemptsPage(beforeID string, limit int) []AttemptView {
	end := len(e.order)
	if beforeID != "" {
		var ok bool
		if end, ok = e.attemptPositions[beforeID]; !ok {
			return []AttemptView{}
		}
	}
	size := end
	if limit > 0 {
		size = min(size, limit)
	}
	out := make([]AttemptView, 0, size)
	for i := end - 1; i >= 0 && (limit <= 0 || len(out) < limit); i-- {
		if view := e.attempts[e.order[i]]; view != nil {
			out = append(out, *view)
		}
	}
	return out
}

// prAttemptsPage lists one pull request's attempts from the complete history
// index. A detail view then finds its own records even when they fall outside
// the newest global page.
func (e *Engine) prAttemptsPage(key state.PRKey, beforeID string, limit int) []AttemptView {
	end := len(e.order)
	if beforeID != "" {
		var ok bool
		if end, ok = e.attemptPositions[beforeID]; !ok {
			return []AttemptView{}
		}
	}
	want := key.String()
	out := make([]AttemptView, 0, min(end, 32))
	for i := end - 1; i >= 0 && (limit <= 0 || len(out) < limit); i-- {
		view := e.attempts[e.order[i]]
		if view == nil || view.PR != want {
			continue
		}
		out = append(out, *view)
	}
	return out
}

func (e *Engine) attemptByID(id string) (AttemptView, bool) {
	view, ok := e.attempts[id]
	if !ok {
		return AttemptView{}, false
	}
	return *view, true
}
