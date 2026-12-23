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
	queueFilterActive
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
	case queueFilterActive:
		switch state {
		case "candidate", "ci", "verify", "github", "retry", "running":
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
	case queueFilterActive:
		switch state {
		case "running":
			return 0
		case "retry", "github":
			return 1
		case "ci", "verify", "candidate":
			return 2
		default:
			return 3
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

func indexDraftSummaries(drafts []store.DraftSummary) (byID, byPR map[string]store.DraftSummary) {
	if len(drafts) == 0 {
		return nil, nil
	}
	byID = make(map[string]store.DraftSummary, len(drafts))
	byPR = make(map[string]store.DraftSummary, len(drafts))
	for _, d := range drafts {
		if d.ID != "" {
			byID[d.ID] = d
		}
		if d.Owner != "" && d.Repo != "" && d.Number > 0 {
			key := prKeyForParts(d.Owner+"/"+d.Repo, d.Number)
			if prev, ok := byPR[key]; !ok || d.CreatedAt.After(prev.CreatedAt) {
				byPR[key] = d
			}
		}
	}
	return byID, byPR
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

func queueActivityTime(pr engine.PRView, draftByID, draftByPR map[string]store.DraftSummary) time.Time {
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
	considerDraft := func(id string) {
		if id == "" || len(draftByID) == 0 {
			return
		}
		if d, ok := draftByID[id]; ok {
			consider(d.CreatedAt)
		}
	}
	if pr.Current != nil && pr.Current.Latest != nil {
		considerDraft(pr.Current.Latest.DraftID)
	}
	if pr.Last != nil {
		considerDraft(pr.Last.DraftID)
	}
	if len(draftByPR) > 0 {
		if d, ok := draftByPR[prKeyForParts(pr.Key.FullName(), pr.Key.Number)]; ok {
			consider(d.CreatedAt)
		}
	}
	return best
}

func sortQueuePRs(prs []engine.PRView, filter int, draftByID, draftByPR map[string]store.DraftSummary) {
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

func localDayStart(t time.Time) time.Time {
	l := t.Local()
	return time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, l.Location())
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
	dayDiff := int(localDayStart(now).Sub(localDayStart(ts)) / (24 * time.Hour))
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

func (m *Model) queuePRDoneMeta(pr engine.PRView, draftByID, draftByPR map[string]store.DraftSummary, now time.Time) string {
	latest := queueDoneAttempt(pr)
	var draft store.DraftSummary
	hasDraft := false
	if latest != nil && latest.DraftID != "" && len(draftByID) > 0 {
		draft, hasDraft = draftByID[latest.DraftID]
	}
	if !hasDraft && len(draftByPR) > 0 {
		if candidate, ok := draftByPR[prKeyForParts(pr.Key.FullName(), pr.Key.Number)]; ok &&
			(pr.Head == "" || candidate.HeadSHA == "" || strings.EqualFold(candidate.HeadSHA, pr.Head)) {
			draft, hasDraft = candidate, true
		}
	}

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
	if latest != nil {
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
