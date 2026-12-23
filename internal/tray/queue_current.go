package tray

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/store"
)

const (
	queueFilterAll = iota
	queueFilterRunning
	queueFilterWaiting
	queueFilterFailed
	queueFilterDone
	queueFilterHistory
)

func queueState(pr engine.PRView) string {
	if pr.Current == nil || pr.Current.State == "" {
		return "unknown"
	}
	return pr.Current.State
}

func queueLatest(pr engine.PRView) *engine.AttemptView {
	if pr.Current == nil {
		return nil
	}
	a := pr.Current.Latest
	if a == nil || a.ID == "" || !strings.EqualFold(a.PR, pr.Key.String()) || pr.Head != "" && !strings.EqualFold(a.Head, pr.Head) {
		return nil
	}
	return a
}

func matchesQueueFilter(pr engine.PRView, filter int) bool {
	if prIsClosed(pr) {
		return false
	}
	state := queueState(pr)
	switch filter {
	case queueFilterRunning:
		return state == "running"
	case queueFilterWaiting:
		switch state {
		case "candidate", "ci", "verify", "github", "retry":
			return true
		}
	case queueFilterFailed:
		return state == "failed"
	case queueFilterDone:
		return state == "done"
	case queueFilterAll:
		return true
	}
	return false
}

func queueTone(state string) tone {
	switch state {
	case "running":
		return toneInfo
	case "failed", "publish":
		return toneDanger
	case "done":
		return toneSuccess
	case "retry", "github":
		return toneWarning
	default:
		return toneNeutral
	}
}

func queuePriorityBucket(pr engine.PRView, filter int) int {
	state := queueState(pr)
	switch filter {
	case queueFilterRunning:
		return 0
	case queueFilterWaiting:
		switch state {
		case "retry", "github":
			return 0
		case "ci", "verify", "candidate":
			return 1
		default:
			return 2
		}
	case queueFilterFailed, queueFilterDone:
		return 0
	default:
		switch state {
		case "running":
			return 0
		case "failed", "publish":
			return 1
		case "retry", "github":
			return 2
		case "ci", "verify", "candidate":
			return 3
		case "done":
			return 4
		default:
			return 5
		}
	}
}

func isReplyDraftID(id string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(id)), "reply-")
}

func isActiveReviewDraft(d store.DraftSummary) bool {
	return !isReplyDraftID(d.ID) && d.Status != store.DraftDiscarded && d.Status != store.DraftStale
}

func indexDraftSummaries(drafts []store.DraftSummary) (byID map[string]store.DraftSummary, byPR map[string][]store.DraftSummary) {
	if len(drafts) == 0 {
		return nil, nil
	}
	byID = make(map[string]store.DraftSummary, len(drafts))
	byPR = make(map[string][]store.DraftSummary)
	for _, d := range drafts {
		if d.ID != "" {
			byID[d.ID] = d
		}
		if d.Owner != "" && d.Repo != "" && d.Number > 0 && isActiveReviewDraft(d) {
			key := prKeyForParts(d.Owner+"/"+d.Repo, d.Number)
			byPR[key] = append(byPR[key], d)
		}
	}
	return byID, byPR
}

func matchingCurrentDraft(pr engine.PRView, draftByID map[string]store.DraftSummary, draftByPR map[string][]store.DraftSummary, allowDiscardedByID bool) (store.DraftSummary, bool) {
	headMatches := func(d store.DraftSummary) bool {
		return pr.Head == "" || d.HeadSHA == "" || strings.EqualFold(d.HeadSHA, pr.Head)
	}
	tryID := func(id string) (store.DraftSummary, bool) {
		if id == "" || isReplyDraftID(id) || len(draftByID) == 0 {
			return store.DraftSummary{}, false
		}
		d, ok := draftByID[id]
		if !ok || !headMatches(d) {
			return store.DraftSummary{}, false
		}
		if !allowDiscardedByID && !isActiveReviewDraft(d) {
			return store.DraftSummary{}, false
		}
		return d, true
	}
	if latest := queueLatest(pr); latest != nil {
		if d, ok := tryID(latest.DraftID); ok {
			return d, true
		}
	}
	if pr.Last != nil && (pr.Head == "" || strings.EqualFold(pr.Last.Head, pr.Head)) {
		if d, ok := tryID(pr.Last.DraftID); ok {
			return d, true
		}
	}
	if len(draftByPR) == 0 {
		return store.DraftSummary{}, false
	}
	var best store.DraftSummary
	found := false
	for _, candidate := range draftByPR[prKeyForParts(pr.Key.FullName(), pr.Key.Number)] {
		if !isActiveReviewDraft(candidate) || !headMatches(candidate) {
			continue
		}
		if !found || candidate.CreatedAt.After(best.CreatedAt) {
			best = candidate
			found = true
		}
	}
	return best, found
}

func latestAttemptTime(a *engine.AttemptView) time.Time {
	if a == nil {
		return time.Time{}
	}
	if !a.FinishedAt.IsZero() {
		return a.FinishedAt
	}
	if a.StageAt.After(a.StartedAt) {
		return a.StageAt
	}
	return a.StartedAt
}

func queueActivityTime(pr engine.PRView, draftByID map[string]store.DraftSummary, draftByPR map[string][]store.DraftSummary) time.Time {
	var best time.Time
	consider := func(t time.Time) {
		if t.After(best) {
			best = t
		}
	}
	consider(latestAttemptTime(pr.Running))
	consider(latestAttemptTime(pr.Last))
	if pr.Current != nil {
		consider(latestAttemptTime(pr.Current.Latest))
		consider(latestAttemptTime(pr.Current.LastFailure))
	}
	if pr.Request != nil {
		consider(pr.Request.RequestedAt)
	}
	if d, ok := matchingCurrentDraft(pr, draftByID, draftByPR, false); ok {
		if !d.PostedAt.IsZero() {
			consider(d.PostedAt)
		}
		if best.IsZero() {
			consider(d.CreatedAt)
		}
	}
	return best
}

func sortQueuePRs(prs []engine.PRView, filter int, draftByID map[string]store.DraftSummary, draftByPR map[string][]store.DraftSummary) {
	if len(prs) < 2 {
		return
	}
	type entry struct {
		bucket int
		at     time.Time
		repo   string
	}
	meta := make(map[string]entry, len(prs))
	for _, pr := range prs {
		key := prKeyForParts(pr.Key.FullName(), pr.Key.Number)
		meta[key] = entry{
			bucket: queuePriorityBucket(pr, filter),
			at:     queueActivityTime(pr, draftByID, draftByPR),
			repo:   strings.ToLower(pr.Key.FullName()),
		}
	}
	sort.SliceStable(prs, func(i, j int) bool {
		a, b := prs[i], prs[j]
		ma := meta[prKeyForParts(a.Key.FullName(), a.Key.Number)]
		mb := meta[prKeyForParts(b.Key.FullName(), b.Key.Number)]
		if ma.bucket != mb.bucket {
			return ma.bucket < mb.bucket
		}
		if !ma.at.Equal(mb.at) {
			return ma.at.After(mb.at)
		}
		if a.Key.Number != b.Key.Number {
			return a.Key.Number > b.Key.Number
		}
		return ma.repo < mb.repo
	})
}

func queueDoneAttempt(pr engine.PRView) *engine.AttemptView {
	if latest := queueLatest(pr); latest != nil {
		return latest
	}
	if pr.Last != nil && attemptDone(*pr.Last) && (pr.Head == "" || strings.EqualFold(pr.Last.Head, pr.Head)) {
		return pr.Last
	}
	return nil
}

func draftTotalFindings(d store.DraftSummary) int {
	total := 0
	for _, count := range d.FindingCounts {
		total += count
	}
	if total == 0 {
		total = d.PostableCount
	}
	return total
}

func (m *Model) findingsCountText(n int) string {
	if n == 1 {
		return fmt.Sprintf(m.Text("runDoneFindingOne"), n)
	}
	return fmt.Sprintf(m.Text("runDoneFindings"), n)
}

func calendarDayDiff(ts, now time.Time) int {
	ly, lm, ld := ts.Date()
	ny, nm, nd := now.Date()
	tsUTC := time.Date(ly, lm, ld, 0, 0, 0, 0, time.UTC)
	nowUTC := time.Date(ny, nm, nd, 0, 0, 0, 0, time.UTC)
	return int(nowUTC.Sub(tsUTC) / (24 * time.Hour))
}

func (m *Model) relativeTimeText(ts, now time.Time) string {
	if ts.IsZero() {
		return ""
	}
	d := now.Sub(ts)
	if d < 0 {
		d = 0
	}
	if d < time.Minute {
		return m.Text("relJustNow")
	}
	if d < time.Hour {
		return fmt.Sprintf(m.Text("relMinutesAgo"), int(d/time.Minute))
	}
	dayDiff := calendarDayDiff(ts.Local(), now.Local())
	if dayDiff <= 0 {
		hours := int(d / time.Hour)
		if hours < 1 {
			hours = 1
		}
		return fmt.Sprintf(m.Text("relHoursAgo"), hours)
	}
	if dayDiff == 1 {
		return m.Text("relYesterday")
	}
	if dayDiff < 7 {
		return fmt.Sprintf(m.Text("relDaysAgo"), dayDiff)
	}
	l := ts.Local()
	if l.Year() == now.Local().Year() {
		return l.Format("01-02")
	}
	return l.Format("2006-01-02")
}

func (m *Model) queuePRDoneMeta(pr engine.PRView, draftByID map[string]store.DraftSummary, draftByPR map[string][]store.DraftSummary, now time.Time) string {
	latest := queueDoneAttempt(pr)
	draft, hasDraft := matchingCurrentDraft(pr, draftByID, draftByPR, true)

	var parts []string
	posted := (latest != nil && publishPosted(*latest)) || (hasDraft && draft.Status == store.DraftPosted)
	switch {
	case posted:
		parts = append(parts, m.Text("runDonePosted"))
		if hasDraft {
			if n := draftTotalFindings(draft); n > 0 {
				parts = append(parts, m.findingsCountText(n))
			}
		}
	case hasDraft && draft.Status == store.DraftDiscarded:
		parts = append(parts, m.Text("runDoneDiscarded"))
	case hasDraft && draft.Incomplete:
		parts = append(parts, m.Text("runDoneIncomplete"))
		if n := draftTotalFindings(draft); n > 0 {
			parts = append(parts, m.findingsCountText(n))
		}
	case hasDraft:
		if n := draftTotalFindings(draft); n > 0 {
			parts = append(parts, m.findingsCountText(n))
		} else {
			parts = append(parts, m.Text("runDonePassed"))
		}
	case latest != nil && latest.DraftID == "":
		parts = append(parts, m.Text("runDonePassed"))
	case latest != nil:
		parts = append(parts, m.Text("runDoneReviewed"))
	}

	var ts time.Time
	if posted && hasDraft && !draft.PostedAt.IsZero() {
		ts = draft.PostedAt
	}
	if ts.IsZero() && latest != nil {
		switch {
		case !latest.FinishedAt.IsZero():
			ts = latest.FinishedAt
		case !latest.StartedAt.IsZero():
			ts = latest.StartedAt
		}
	}
	if ts.IsZero() && hasDraft {
		ts = draft.CreatedAt
	}
	if rel := m.relativeTimeText(ts, now); rel != "" {
		parts = append(parts, rel)
	}
	return strings.Join(parts, " · ")
}
