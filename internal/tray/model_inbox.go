package tray

import (
	"sort"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func resolvedDrafts(drafts []store.DraftSummary) map[string]bool {
	resolved := map[string]bool{}
	for _, draft := range drafts {
		if (draft.Status == store.DraftPosted && !draft.HasPublishIntent) || draft.Status == store.DraftDiscarded {
			resolved[draft.ID] = true
		}
	}
	return resolved
}

func attemptRunning(a engine.AttemptView) bool {
	return a.Outcome == ""
}

func attemptDone(a engine.AttemptView) bool {
	return a.Outcome == state.OutcomeSucceeded
}

func attemptError(a engine.AttemptView) bool {
	return a.Outcome == state.OutcomeFailed || a.Outcome == state.OutcomeTimedOut
}

func attemptCanceled(a engine.AttemptView) bool {
	return a.Outcome == state.OutcomeSuperseded || a.Outcome == state.OutcomeStopped || a.Outcome == state.OutcomeInterrupted
}

func attemptHistory(a engine.AttemptView) bool {
	return attemptDone(a) || attemptCanceled(a)
}

func publishFailed(a engine.AttemptView) bool {
	return a.Publish != nil && a.Publish.Status == "failed"
}

func publishPosted(a engine.AttemptView) bool {
	return a.Publish != nil && a.Publish.Status == "posted"
}

func publishDeferred(a engine.AttemptView) bool {
	return a.Publish != nil && a.Publish.Status == engine.PublicationDeferred
}

func draftOriginFor(attempt engine.AttemptView, summary store.DraftSummary) draftOrigin {
	if publishPosted(attempt) {
		return draftOriginUnknown
	}
	if attempt.Trigger != policy.TriggerWatch {
		return draftOriginManual
	}
	if publishFailed(attempt) {
		return draftOriginAutoFailed
	}
	if publishDeferred(attempt) {
		return draftOriginDeferred
	}
	if summary.Incomplete {
		return draftOriginIncomplete
	}
	return draftOriginNotPosted
}

func draftOriginForSummary(summary store.DraftSummary) draftOrigin {
	if summary.Trigger == "" {
		if summary.Incomplete {
			return draftOriginIncomplete
		}
		return draftOriginUnknown
	}
	attempt := engine.AttemptView{Trigger: policy.Trigger(summary.Trigger)}
	if summary.PublishStatus != "" || summary.PublishReason != "" || summary.PublishError != "" || len(summary.PublishWarnings) > 0 {
		attempt.Publish = &state.Publication{
			Status:   summary.PublishStatus,
			Reason:   summary.PublishReason,
			Error:    summary.PublishError,
			Warnings: summary.PublishWarnings,
		}
	}
	return draftOriginFor(attempt, summary)
}

func (m *Model) draftOriginLabel(origin draftOrigin) string {
	switch origin {
	case draftOriginManual:
		return m.Text("draftOriginManual")
	case draftOriginAutoFailed:
		return m.Text("draftOriginAutoFailed")
	case draftOriginIncomplete:
		return m.Text("draftOriginIncomplete")
	case draftOriginNotPosted:
		return m.Text("draftOriginNotPosted")
	case draftOriginDeferred:
		return m.Text("draftOriginDeferred")
	}
	return ""
}

func draftOriginTone(origin draftOrigin) tone {
	switch origin {
	case draftOriginAutoFailed:
		return toneDanger
	case draftOriginIncomplete:
		return toneWarning
	case draftOriginDeferred:
		return toneWarning
	}
	return toneNeutral
}

func prQueued(view engine.PRView) bool {
	return view.Running == nil && (view.Action == policy.ActionRun || (view.Request != nil && view.Reason != policy.ReasonRetryBackoff))
}

func prRetrying(view engine.PRView) bool {
	return view.Running == nil && view.Reason == policy.ReasonRetryBackoff
}

func prCanCancel(view engine.PRView) bool {
	return view.Running != nil || view.Request != nil
}

func prQueuedOrRetrying(view engine.PRView) bool {
	return prQueued(view) || prRetrying(view)
}

func attemptPRParts(a engine.AttemptView) (string, int) {
	key, err := state.ParsePRKey(a.PR)
	if err != nil {
		return "", 0
	}
	return key.FullName(), key.Number
}

func prIsClosed(view engine.PRView) bool {
	return view.State == "closed" || view.Reason == policy.ReasonClosed
}

func verifyingPR(view engine.PRView) bool {
	return view.VerificationPending || view.Reason == policy.ReasonVerificationPending
}

// A closed PR can still carry an uncertain publish receipt. Keep it in All PRs
// for reconciliation, but not in the inbox. Require both lifecycle signals:
// a missing observation, an old error or a stale decision alone is not closure.
func closedForInbox(view engine.PRView) bool {
	return view.State == "closed" && view.Reason == policy.ReasonClosed &&
		!prCanCancel(view) && !prQueuedOrRetrying(view) && !view.Publishing
}

func relevantError(view engine.PRView, resolved map[string]bool) bool {
	if prIsClosed(view) || verifyingPR(view) || view.Last == nil || view.Last.ErrorClass == policy.ErrClassUnverified ||
		view.Last.ErrorClass == policy.ErrClassTooLarge ||
		view.Running != nil || view.Action == policy.ActionRun || view.Reason == policy.ReasonRetryBackoff {
		return false
	}
	last := view.Last
	if view.Head != "" && !strings.EqualFold(last.Head, view.Head) {
		return false
	}
	if last.FinishedAt.IsZero() || time.Since(last.FinishedAt) >= 7*24*time.Hour {
		return false
	}
	return attemptError(*last) || (publishFailed(*last) && !resolved[last.DraftID])
}

// A failure can need attention without another model run being appropriate.
// Publishing recovery works on the existing draft; a refusal needs its cause fixed;
// a too_large skip is a policy decision, and a manual retry must not undo it.
func canRetryPR(view engine.PRView) bool {
	if view.Action == policy.ActionWait || view.Current != nil && view.Current.State != "failed" {
		return false
	}
	last := view.Last
	return last != nil && attemptError(*last) && !publishFailed(*last) &&
		last.ErrorClass != policy.ErrClassRefused && last.ErrorClass != policy.ErrClassTooLarge &&
		!prQueuedOrRetrying(view) && relevantError(view, nil)
}

func canRetryAttempt(attempt engine.AttemptView, view engine.PRView) bool {
	return canRetryPR(view) && view.Last.ID == attempt.ID
}

func reviewedCurrentHead(view engine.PRView) bool {
	return view.Last != nil && view.Head != "" && attemptDone(*view.Last) && strings.EqualFold(view.Last.Head, view.Head)
}

type State int

const (
	StateOffline State = iota
	StateIdle
	StateBusy
	StatePending
	StateError
)

type Badge string

const (
	BadgeNone    Badge = ""
	BadgeRunning Badge = "running"
	BadgeQueued  Badge = "queued"
	BadgePending Badge = "pending"
	BadgeError   Badge = "error"
	BadgeManual  Badge = "manual"
)

type draftOrigin int

const (
	draftOriginUnknown    draftOrigin = iota
	draftOriginManual                 // producing attempt Trigger != policy.TriggerWatch
	draftOriginAutoFailed             // watch, Publish != nil && Status == "failed"
	draftOriginIncomplete             // watch, not failed, summary.Incomplete
	draftOriginNotPosted              // watch, anything else (Publish nil or "skipped" for other reasons)
	draftOriginDeferred               // watch, Publish != nil && Status == "deferred"
)

type PRItem struct {
	Repo                string
	Number              int
	Title               string
	Author              string
	HTMLURL             string
	HeadSHA             string
	Eligible            bool
	Tracked             bool
	ReviewedCurrentHead bool
	Badge               Badge
	Attempts            []engine.AttemptView
	View                engine.PRView
	Summary             store.DraftSummary
	Draft               store.Draft
	HasDraft            bool
	DraftOrigin         draftOrigin
	HasFullDraft        bool
	PendingDrafts       []store.DraftSummary
	publishingDrafts    []store.DraftSummary
}

func (item PRItem) hasDraftWork() bool {
	return item.HasDraft || len(item.PendingDrafts) != 0
}

func (item PRItem) hasCurrentHeadDraftWork() bool {
	if item.HeadSHA == "" {
		return item.hasDraftWork() || len(item.publishingDrafts) != 0
	}
	if item.HasDraft && strings.EqualFold(item.Summary.HeadSHA, item.HeadSHA) {
		return true
	}
	return item.hasPublishWorkAt(item.HeadSHA)
}

func (item PRItem) hasPublishWorkAt(head string) bool {
	for _, drafts := range [][]store.DraftSummary{item.PendingDrafts, item.publishingDrafts} {
		for _, draft := range drafts {
			if strings.EqualFold(draft.HeadSHA, head) {
				return true
			}
		}
	}
	return false
}

func (item PRItem) canRerunDraft() bool {
	if prIsClosed(item.View) || verifyingPR(item.View) {
		return false
	}
	if item.HeadSHA == "" {
		return len(item.PendingDrafts) == 0 && len(item.publishingDrafts) == 0
	}
	return !item.hasPublishWorkAt(item.HeadSHA)
}

type RepoGroup struct {
	Repo  string
	Items []PRItem
}

func (m *Model) Groups() []RepoGroup {
	_, attempts, prs, drafts, _, _ := m.Snapshot()
	return m.groupsFor(attempts, prs, drafts)
}

func (m *Model) groupsFor(attempts []engine.AttemptView, prs []engine.PRView, drafts []store.DraftSummary) []RepoGroup {
	resolved := resolvedDrafts(drafts)
	items := map[string]*PRItem{}
	ensure := func(repo string, number int) *PRItem {
		k := prKeyForParts(repo, number)
		if items[k] == nil {
			items[k] = &PRItem{Repo: strings.ToLower(repo), Number: number, Eligible: true}
		}
		return items[k]
	}
	for _, view := range prs {
		item := ensure(view.Key.FullName(), view.Key.Number)
		item.Title = view.Title
		item.Author = view.Author
		item.HTMLURL = view.HTMLURL
		item.HeadSHA = view.Head
		item.Eligible = view.Eligible
		item.Tracked = view.Tracked
		item.View = view
		item.ReviewedCurrentHead = reviewedCurrentHead(view)
	}
	publishing := m.publishingDraftIDs(prs, drafts)
	for _, draft := range drafts {
		if publishing[draft.ID] {
			item := ensure(draft.Owner+"/"+draft.Repo, draft.Number)
			item.publishingDrafts = append(item.publishingDrafts, draft)
			continue
		}
		if draft.Status == store.DraftPosted && !draft.HasPublishIntent {
			if item := items[prKeyForParts(draft.Owner+"/"+draft.Repo, draft.Number)]; item != nil && item.HeadSHA != "" && strings.EqualFold(draft.HeadSHA, item.HeadSHA) {
				item.ReviewedCurrentHead = true
			}
			continue
		}
		if !actionableDraft(draft, publishing) {
			continue
		}
		item := ensure(draft.Owner+"/"+draft.Repo, draft.Number)
		if draft.HasPublishIntent {
			item.PendingDrafts = append(item.PendingDrafts, draft)
		} else if !item.HasDraft || draft.CreatedAt.After(item.Summary.CreatedAt) {
			item.Summary = draft
			item.HasDraft = true
		}
		if item.Title == "" {
			item.Title = draft.Title
		}
		if item.HTMLURL == "" {
			item.HTMLURL = draft.HTMLURL
		}
	}
	for _, attempt := range attempts {
		repo, number := attemptPRParts(attempt)
		if repo == "" {
			continue
		}
		if item := items[prKeyForParts(repo, number)]; item != nil {
			item.Attempts = append(item.Attempts, attempt)
		}
	}
	groups := map[string][]PRItem{}
	const maxTrackedHistoryAttempts = 3
	for key, item := range items {
		// Visibility must not promote an observation into tracked work.
		include := item.View.State == "open" || verifyingPR(item.View) || item.View.Running != nil || prQueuedOrRetrying(item.View) || relevantError(item.View, resolved) ||
			item.hasDraftWork() || len(item.publishingDrafts) != 0
		if !include {
			delete(items, key)
			continue
		}
		if item.HasDraft && item.hasPublishWorkAt(item.Summary.HeadSHA) {
			item.Summary = store.DraftSummary{}
			item.HasDraft = false
		}
		if item.HasDraft {
			for _, attempt := range item.Attempts {
				if attempt.DraftID == item.Summary.ID {
					item.DraftOrigin = draftOriginFor(attempt, item.Summary)
					break
				}
			}
			if item.DraftOrigin == draftOriginUnknown {
				item.DraftOrigin = draftOriginForSummary(item.Summary)
			}
		}
		if len(item.Attempts) > maxTrackedHistoryAttempts {
			filtered := item.Attempts[:0]
			historyCount := 0
			for _, attempt := range item.Attempts {
				if attemptHistory(attempt) && !(publishFailed(attempt) && !resolved[attempt.DraftID]) {
					if historyCount >= maxTrackedHistoryAttempts {
						continue
					}
					historyCount++
				}
				filtered = append(filtered, attempt)
			}
			item.Attempts = filtered
		}
		item.Badge = badgeFor(*item, resolved)
		groups[item.Repo] = append(groups[item.Repo], *item)
	}
	out := make([]RepoGroup, 0, len(groups))
	for repo, list := range groups {
		sort.Slice(list, func(i, j int) bool {
			ri, rj := badgeRank(list[i].Badge), badgeRank(list[j].Badge)
			if ri != rj {
				return ri < rj
			}
			return list[i].Number > list[j].Number
		})
		out = append(out, RepoGroup{Repo: repo, Items: list})
	}
	sort.Slice(out, func(i, j int) bool {
		ri, rj := groupRank(out[i]), groupRank(out[j])
		if ri != rj {
			return ri < rj
		}
		return out[i].Repo < out[j].Repo
	})
	return out
}

func badgeRank(b Badge) int {
	switch b {
	case BadgeError:
		return 0
	case BadgePending:
		return 1
	case BadgeRunning:
		return 2
	case BadgeQueued:
		return 3
	case BadgeManual:
		return 4
	}
	return 5
}

func groupRank(g RepoGroup) int {
	best := 99
	for _, item := range g.Items {
		if r := badgeRank(item.Badge); r < best {
			best = r
		}
	}
	return best
}

func badgeFor(item PRItem, resolved map[string]bool) Badge {
	if relevantError(item.View, resolved) {
		return BadgeError
	}
	if item.hasDraftWork() {
		return BadgePending
	}
	if len(item.publishingDrafts) != 0 || item.View.Running != nil {
		return BadgeRunning
	}
	if prQueuedOrRetrying(item.View) {
		return BadgeQueued
	}
	if !item.Eligible && !prIsClosed(item.View) && !verifyingPR(item.View) {
		return BadgeManual
	}
	return BadgeNone
}
