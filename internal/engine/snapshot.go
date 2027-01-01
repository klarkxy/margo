package engine

import (
	"cmp"
	"maps"
	"slices"
	"sort"
	"time"

	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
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

	now := e.clock.Now()
	dispatchCache := e.newDispatchSnapshotCache(now)
	keys := make([]state.PRKey, 0, len(e.prs))
	for k := range e.prs {
		keys = append(keys, k)
	}
	prKeyOrder(keys)
	views := make([]*PRView, 0, len(keys))
	openPRs := make([]previewPR, 0, len(keys))
	var dispatchEvents map[state.PRKey][]DispatchEvent
	for _, key := range keys {
		pr := e.prs[key]
		if pr.obs != nil && pr.obs.State == "open" {
			tracked, hasPosted, _ := e.book.Facts(pr.key)
			openPRs = append(openPRs, previewPR{
				Number:             pr.key.Number,
				Repo:               pr.key.FullName(),
				Author:             pr.obs.Author,
				AuthorAssociation:  pr.obs.AuthorAssociation,
				Draft:              pr.obs.Draft,
				ReviewersKnown:     pr.obs.ReviewersKnown,
				RequestedReviewers: slices.Clone(pr.obs.RequestedReviewers),
				HasPostedDraft:     tracked && hasPosted,
			})
		}
		prev, hasPrev := prevByKey[key]
		dv := e.evaluateDispatch(pr, now, dispatchCache)
		if hasPrev && pr.view == prev && !pr.dirty && previous.Me == e.me && pr.dispatchScopeRev == e.scopeRevision && dv.Equal(prev.Dispatch) {
			views = append(views, prev)
		} else {
			view := e.buildPRViewWithDispatch(pr, dv)
			pr.view = view
			pr.dirty = false
			pr.dispatchScopeRev = e.scopeRevision
			views = append(views, view)
		}
		if len(pr.dispatchEvents) > 0 {
			if pr.dispatchEventsSnap == nil {
				copied := make([]DispatchEvent, len(pr.dispatchEvents))
				for i, s := range pr.dispatchEvents {
					copied[i] = s.ev.clone()
				}
				pr.dispatchEventsSnap = copied
			}
			if dispatchEvents == nil {
				dispatchEvents = make(map[state.PRKey][]DispatchEvent)
			}
			dispatchEvents[key] = pr.dispatchEventsSnap
		}
	}
	concurrency := e.concurrency()
	snap := &Snapshot{
		Watch: e.inventorySnapshot(views), config: e.cfg, openPRs: openPRs,
		dispatchEvents: dispatchEvents,
		Version:        prevVersion + 1,
		Readiness:      readiness,
		Paused:         e.paused,
		Me:             e.me,
		Concurrency:    concurrency,
		Running:        e.runningCount(),
		PRs:            views,
	}
	models, _, _, err := store.ExpandModelCandidates(e.cfg, e.cfg.Model)
	if err != nil || len(models) == 0 {
		models = []string{e.cfg.Model}
	}
	keysForModel := make([]string, len(models))
	for i, model := range models {
		keysForModel[i] = breakerKeyFor(e.cfg, model)
	}
	snap.BreakerDetails = e.breakers.CandidateDetails(keysForModel, e.clock.Now())
	for i, d := range snap.BreakerDetails {
		snap.BreakerDetails[i].Model = models[i]
		if snap.BreakerOpenUntil.IsZero() || d.Until.Before(snap.BreakerOpenUntil) {
			snap.BreakerOpenUntil = d.Until
		}
	}
	if len(e.deferred) > 0 && (previous == nil || previous.Me != snap.Me || prevReadiness != readiness) {
		e.draftMetaRev.Add(1)
	}
	if previous != nil {
		snap.metrics = previous.metrics
	}
	// API reporting uses wall time independently of the scheduler clock.
	snap.PublishedAt = time.Now()
	at := snap.PublishedAt
	if m := snap.metrics; m == nil || e.metricsDirty || at.Before(m.at) || !at.Before(m.nextDay) {
		_, nextDay := policy.DayWindow(at)
		m := &statusMetrics{at: at, nextDay: nextDay}
		m.summary = e.collectStatusSummary(at, &m.watchStarts)
		snap.metrics = m
		e.metricsDirty = false
	}
	e.snapshot.Store(snap)
}

func (v *AttemptView) reviewLogin() string {
	login := cmp.Or(v.login, v.boundLogin)
	if login == "" && v.Publish != nil {
		return v.Publish.Account
	}
	return login
}

// displayAttempt projects the original owner, never the login currently
// viewing the journal. Preserve private ownership fields for engine policy.
func (v AttemptView) displayAttempt() AttemptView {
	v.ReviewLogin = v.reviewLogin()
	return v
}

func (e *Engine) buildPRView(pr *prState) *PRView {
	return e.buildPRViewWithDispatch(pr, nil)
}

func (e *Engine) buildPRViewWithDispatch(pr *prState, dv *DispatchView) *PRView {
	view := &PRView{
		VerificationPending: pr.verificationPending, VerificationReason: pr.verificationReason,
		Key:        pr.key,
		Publishing: pr.publishing,
		Dispatch:   dv.Clone(),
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
			running := v.displayAttempt()
			running.Stage = pr.running.stage
			running.StageAt = pr.running.stageAt
			view.Running = &running
		}
	}
	view.Last = e.lastFinished(pr.key)
	view.Current = e.currentRun(pr, view)
	if view.Current.State == "failed" {
		eligible := e.retryEligible(pr, view)
		view.Current.RetryEligible = &eligible
	}
	view.AttemptsRevision = pr.historyRev
	return view
}

func unixDay(t time.Time) int64 {
	const secondsPerDay = 86400
	sec := t.Unix()
	d := sec / secondsPerDay
	if sec < 0 && sec%secondsPerDay != 0 {
		d--
	}
	return d
}

func attemptMetricTime(view *AttemptView) time.Time {
	if !view.FinishedAt.IsZero() {
		return view.FinishedAt
	}
	return view.StartedAt
}

func outcomeCountKey(outcome string) string {
	if outcome == "" {
		return "running"
	}
	return outcome
}

func adjustCount(counts map[string]int, key string, delta int) {
	next := counts[key] + delta
	if next <= 0 {
		delete(counts, key)
		return
	}
	counts[key] = next
}

func (e *Engine) addToMetricDay(pos int, day int64) int {
	if e.metricByDay == nil {
		e.metricByDay = make(map[int64][]int)
	}
	bucket := e.metricByDay[day]
	slot := len(bucket)
	e.metricByDay[day] = append(bucket, pos)
	return slot
}

func (e *Engine) removeFromMetricDay(day int64, slot int) {
	bucket := e.metricByDay[day]
	lastIdx := len(bucket) - 1
	if slot < 0 || slot > lastIdx {
		return
	}
	if slot != lastIdx {
		movedPos := bucket[lastIdx]
		bucket[slot] = movedPos
		if movedPos >= 0 && movedPos < len(e.attemptMeta) {
			e.attemptMeta[movedPos].metricSlot = slot
		}
	}
	bucket = bucket[:lastIdx]
	if len(bucket) == 0 {
		delete(e.metricByDay, day)
	} else {
		e.metricByDay[day] = bucket
	}
}

func (e *Engine) addToWatchDay(pos int, day int64) int {
	if e.watchStartByDay == nil {
		e.watchStartByDay = make(map[int64][]int)
	}
	bucket := e.watchStartByDay[day]
	slot := len(bucket)
	e.watchStartByDay[day] = append(bucket, pos)
	if !e.hasWatchDay || day > e.maxWatchDay {
		e.hasWatchDay = true
		e.maxWatchDay = day
	}
	return slot
}

func (e *Engine) removeFromWatchDay(day int64, slot int) {
	bucket := e.watchStartByDay[day]
	lastIdx := len(bucket) - 1
	if slot < 0 || slot > lastIdx {
		return
	}
	if slot != lastIdx {
		movedPos := bucket[lastIdx]
		bucket[slot] = movedPos
		if movedPos >= 0 && movedPos < len(e.attemptMeta) {
			e.attemptMeta[movedPos].watchSlot = slot
		}
	}
	bucket = bucket[:lastIdx]
	if len(bucket) == 0 {
		delete(e.watchStartByDay, day)
		if len(e.watchStartByDay) == 0 {
			e.hasWatchDay = false
			e.maxWatchDay = 0
		}
	} else {
		e.watchStartByDay[day] = bucket
	}
}

func normalizedPRIndexKey(pr string) string {
	if k, err := state.ParsePRKey(pr); err == nil {
		return k.String()
	}
	return pr
}

func (e *Engine) removeFromPR(pr string, pos int) {
	pr = normalizedPRIndexKey(pr)
	positions := e.attemptsByPR[pr]
	idx := sort.SearchInts(positions, pos)
	if idx >= len(positions) || positions[idx] != pos {
		return
	}
	positions = slices.Delete(positions, idx, idx+1)
	if len(positions) == 0 {
		delete(e.attemptsByPR, pr)
	} else {
		e.attemptsByPR[pr] = positions
	}
}

func (e *Engine) evictAttemptAt(pos int) {
	if pos < 0 || pos >= len(e.attemptMeta) {
		return
	}
	meta := &e.attemptMeta[pos]
	adjustCount(e.outcomeCounts, outcomeCountKey(meta.outcome), -1)
	if meta.hasPublish {
		adjustCount(e.publishCounts, meta.publishStatus, -1)
	}
	if meta.hasMetricDay {
		e.removeFromMetricDay(meta.metricDay, meta.metricSlot)
	}
	if meta.hasWatchDay {
		e.removeFromWatchDay(meta.watchDay, meta.watchSlot)
	}
	if meta.pr != "" {
		e.removeFromPR(meta.pr, pos)
	}
	*meta = attemptIndexMeta{}
	if pos < len(e.order) {
		e.order[pos] = ""
	}
}

// indexStartedAttempt maintains the position of the newest occurrence so
// history cursors keep their original newest-start-first meaning.
func (e *Engine) indexStartedAttempt(view *AttemptView) {
	e.metricsDirty = true
	if e.attemptPositions == nil {
		e.attemptPositions = make(map[string]int)
	}
	if e.attemptsByPR == nil {
		e.attemptsByPR = make(map[string][]int)
	}
	if e.outcomeCounts == nil {
		e.outcomeCounts = make(map[string]int)
	}
	if oldPos, exists := e.attemptPositions[view.ID]; exists {
		e.evictAttemptAt(oldPos)
	}
	pos := len(e.order)
	e.attemptPositions[view.ID] = pos
	e.attempts[view.ID] = view
	if view.Trigger == policy.TriggerManual && view.RequestID != "" {
		if e.lastByRequest == nil {
			e.lastByRequest = make(map[string]string)
		}
		e.lastByRequest[view.RequestID] = view.ID
	}
	e.order = append(e.order, view.ID)
	prKey := normalizedPRIndexKey(view.PR)
	if prKey != "" {
		e.attemptsByPR[prKey] = append(e.attemptsByPR[prKey], pos)
	}

	meta := attemptIndexMeta{
		pr:      prKey,
		outcome: view.Outcome,
	}
	adjustCount(e.outcomeCounts, outcomeCountKey(view.Outcome), 1)
	if view.Publish != nil {
		if e.publishCounts == nil {
			e.publishCounts = make(map[string]int)
		}
		meta.hasPublish = true
		meta.publishStatus = view.Publish.Status
		adjustCount(e.publishCounts, view.Publish.Status, 1)
	}
	if ts := attemptMetricTime(view); !ts.IsZero() {
		day := unixDay(ts)
		meta.hasMetricDay = true
		meta.metricDay = day
		meta.metricSlot = e.addToMetricDay(pos, day)
	}
	if view.Trigger == policy.TriggerWatch && !view.StartedAt.IsZero() {
		day := unixDay(view.StartedAt)
		meta.hasWatchDay = true
		meta.watchDay = day
		meta.watchSlot = e.addToWatchDay(pos, day)
	}
	e.attemptMeta = append(e.attemptMeta, meta)

	if key, err := state.ParsePRKey(view.PR); err == nil {
		if pr, ok := e.prs[key]; ok {
			pr.historyRev++
		}
	}
}

// syncAttemptIndex updates incremental outcome counts, publication counts, and
// metric-time day buckets after any mutation to view.Outcome, view.FinishedAt,
// or view.Publish. It is idempotent because it diffs against e.attemptMeta.
func (e *Engine) syncAttemptIndex(view *AttemptView) {
	e.metricsDirty = true
	if view == nil {
		return
	}
	pos, ok := e.attemptPositions[view.ID]
	if !ok || pos < 0 || pos >= len(e.attemptMeta) {
		return
	}
	meta := &e.attemptMeta[pos]
	if view.Outcome != meta.outcome {
		if e.outcomeCounts == nil {
			e.outcomeCounts = make(map[string]int)
		}
		adjustCount(e.outcomeCounts, outcomeCountKey(meta.outcome), -1)
		adjustCount(e.outcomeCounts, outcomeCountKey(view.Outcome), 1)
		meta.outcome = view.Outcome
	}
	newHasPub := view.Publish != nil
	var newPubStatus string
	if newHasPub {
		newPubStatus = view.Publish.Status
	}
	if newHasPub != meta.hasPublish || (newHasPub && newPubStatus != meta.publishStatus) {
		if e.publishCounts == nil {
			e.publishCounts = make(map[string]int)
		}
		if meta.hasPublish {
			adjustCount(e.publishCounts, meta.publishStatus, -1)
		}
		if newHasPub {
			adjustCount(e.publishCounts, newPubStatus, 1)
		}
		meta.hasPublish = newHasPub
		meta.publishStatus = newPubStatus
	}
	ts := attemptMetricTime(view)
	newHasMetricDay := !ts.IsZero()
	var newMetricDay int64
	if newHasMetricDay {
		newMetricDay = unixDay(ts)
	}
	if newHasMetricDay != meta.hasMetricDay || (newHasMetricDay && newMetricDay != meta.metricDay) {
		if meta.hasMetricDay {
			e.removeFromMetricDay(meta.metricDay, meta.metricSlot)
			meta.hasMetricDay = false
			meta.metricSlot = 0
		}
		if newHasMetricDay {
			meta.hasMetricDay = true
			meta.metricDay = newMetricDay
			meta.metricSlot = e.addToMetricDay(pos, newMetricDay)
		}
	}
}

func (e *Engine) indexFinishedAttempt(pr *prState, view *AttemptView) {
	e.syncAttemptIndex(view)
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
		if e.book != nil {
			view.DraftKind = e.book.DraftKind(view.DraftID)
		}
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
	out := e.attempts[pr.lastFinishedID].displayAttempt()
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
			out = append(out, view.displayAttempt())
		}
	}
	return out
}

// prAttemptsPage lists one pull request's attempts from the complete history
// index. A detail view then finds its own records even when they fall outside
// the newest global page.
func (e *Engine) prAttemptsPage(key state.PRKey, beforeID string, limit int) []AttemptView {
	positions := e.attemptsByPR[key.String()]
	end := len(positions)
	if beforeID != "" {
		beforePos, ok := e.attemptPositions[beforeID]
		if !ok {
			return []AttemptView{}
		}
		end = sort.SearchInts(positions, beforePos)
	}
	if end == 0 {
		return []AttemptView{}
	}
	size := end
	if limit > 0 {
		size = min(size, limit)
	}
	out := make([]AttemptView, 0, size)
	for i := end - 1; i >= 0 && (limit <= 0 || len(out) < limit); i-- {
		pos := positions[i]
		if pos < 0 || pos >= len(e.order) {
			continue
		}
		if view := e.attempts[e.order[pos]]; view != nil {
			out = append(out, view.displayAttempt())
		}
	}
	return out
}

func (e *Engine) attemptByID(id string) (AttemptView, bool) {
	view, ok := e.attempts[id]
	if !ok {
		return AttemptView{}, false
	}
	return view.displayAttempt(), true
}

// statusMetrics is immutable after publication. Only journal changes and day
// boundaries require rebuilding the aggregates, not each progress update.
type statusMetrics struct {
	at, nextDay time.Time
	summary     StatusSummary
	watchStarts []time.Time
}

// StatusSummary returns read-only counters without entering the actor queue.
// Rolling quotas must age even while the actor has stopped publishing.
func (s *Snapshot) StatusSummary(now time.Time) StatusSummary {
	m := s.metrics
	if m == nil {
		return StatusSummary{}
	}
	out := m.summary
	out.OwnerDayTokenLimits = ownerLimits(s.config)
	out.WatchHour, out.WatchDay = 0, 0
	for _, start := range m.watchStarts {
		age := now.Sub(start)
		if age < time.Hour {
			out.WatchHour++
		}
		if age < 24*time.Hour {
			out.WatchDay++
		}
	}
	if !now.Before(m.nextDay) {
		out.DayTokens, out.RepoDayTokens, out.OwnerDayTokens = 0, nil, nil
	}
	return out
}

func ownerLimits(cfg store.Config) map[string]int64 {
	var limits map[string]int64
	for _, owner := range cfg.Owners {
		if owner.TokensPerDay > 0 {
			if limits == nil {
				limits = make(map[string]int64)
			}
			limits[store.RepoKey(owner.Name)] = owner.TokensPerDay
		}
	}
	return limits
}

func (e *Engine) EventBacklog() int { return len(e.events) }

func (e *Engine) statusSummary(now time.Time) StatusSummary {
	return e.collectStatusSummary(now, nil)
}

func (e *Engine) collectStatusSummary(now time.Time, starts *[]time.Time) StatusSummary {
	counts := make(map[string]int, len(e.outcomeCounts))
	maps.Copy(counts, e.outcomeCounts)
	publish := make(map[string]int, len(e.publishCounts))
	maps.Copy(publish, e.publishCounts)

	var watchHour, watchDay int
	if e.hasWatchDay && len(e.watchStartByDay) > 0 {
		startDay := unixDay(now.Add(-24 * time.Hour))
		visitWatchDay := func(day int64) {
			for _, pos := range e.watchStartByDay[day] {
				view := e.attempts[e.order[pos]]
				if view == nil || view.Trigger != policy.TriggerWatch {
					continue
				}
				age := now.Sub(view.StartedAt)
				if age < time.Hour {
					watchHour++
				}
				if age < 24*time.Hour {
					watchDay++
					if starts != nil {
						*starts = append(*starts, view.StartedAt)
					}
				}
			}
		}
		if startDay <= e.maxWatchDay {
			if e.maxWatchDay-startDay+1 <= int64(len(e.watchStartByDay)) {
				for d := startDay; d <= e.maxWatchDay; d++ {
					visitWatchDay(d)
				}
			} else {
				for d := range e.watchStartByDay {
					if d >= startDay {
						visitWatchDay(d)
					}
				}
			}
		}
	}

	dayStart, nextDay := policy.DayWindow(now)
	var dayTokens int64
	var repoDayTokens map[string]int64
	var ownerDayTokens map[string]int64
	ownerDayTokenLimits := ownerLimits(e.cfg)
	if len(e.metricByDay) > 0 {
		tokenStartDay := unixDay(dayStart)
		tokenEndDay := unixDay(nextDay)
		visitTokenDay := func(day int64) {
			for _, pos := range e.metricByDay[day] {
				view := e.attempts[e.order[pos]]
				if view == nil || view.Usage == nil {
					continue
				}
				ts := attemptMetricTime(view)
				if ts.Before(dayStart) || !ts.Before(nextDay) {
					continue
				}
				if tok := view.Usage.Total(); tok > 0 {
					dayTokens += tok
					if k, err := state.ParsePRKey(view.PR); err == nil {
						if repoDayTokens == nil {
							repoDayTokens = make(map[string]int64)
							ownerDayTokens = make(map[string]int64)
						}
						repoDayTokens[k.FullName()] += tok
						ownerDayTokens[k.Owner] += tok
					}
				}
			}
		}
		if tokenEndDay-tokenStartDay+1 <= int64(len(e.metricByDay)) {
			for d := tokenStartDay; d <= tokenEndDay; d++ {
				visitTokenDay(d)
			}
		} else {
			for d := range e.metricByDay {
				if d >= tokenStartDay && d <= tokenEndDay {
					visitTokenDay(d)
				}
			}
		}
	}

	return StatusSummary{
		Attempts:            counts,
		Publish:             publish,
		WatchHour:           watchHour,
		WatchDay:            watchDay,
		DayTokens:           dayTokens,
		RepoDayTokens:       repoDayTokens,
		OwnerDayTokens:      ownerDayTokens,
		OwnerDayTokenLimits: ownerDayTokenLimits,
	}
}

func (e *Engine) attemptsInWindow(since, until time.Time) []AttemptView {
	if since.IsZero() && until.IsZero() {
		return e.attemptsPage("", 0)
	}
	if !since.IsZero() && !until.IsZero() && until.Before(since) {
		return []AttemptView{}
	}
	if len(e.metricByDay) == 0 {
		return []AttemptView{}
	}
	var matches []int
	visitDay := func(day int64) {
		for _, pos := range e.metricByDay[day] {
			view := e.attempts[e.order[pos]]
			if view == nil {
				continue
			}
			ts := attemptMetricTime(view)
			if ts.IsZero() {
				continue
			}
			if !since.IsZero() && ts.Before(since) {
				continue
			}
			if !until.IsZero() && ts.After(until) {
				continue
			}
			matches = append(matches, pos)
		}
	}
	switch {
	case !since.IsZero() && !until.IsZero():
		startDay := unixDay(since)
		endDay := unixDay(until)
		if endDay-startDay+1 <= int64(len(e.metricByDay)) {
			for d := startDay; d <= endDay; d++ {
				visitDay(d)
			}
		} else {
			for d := range e.metricByDay {
				if d >= startDay && d <= endDay {
					visitDay(d)
				}
			}
		}
	case !since.IsZero():
		startDay := unixDay(since)
		for d := range e.metricByDay {
			if d >= startDay {
				visitDay(d)
			}
		}
	default:
		endDay := unixDay(until)
		for d := range e.metricByDay {
			if d <= endDay {
				visitDay(d)
			}
		}
	}
	if len(matches) == 0 {
		return []AttemptView{}
	}
	slices.SortFunc(matches, func(a, b int) int {
		return cmp.Compare(b, a)
	})
	out := make([]AttemptView, len(matches))
	for i, pos := range matches {
		out[i] = e.attempts[e.order[pos]].displayAttempt()
	}
	return out
}
