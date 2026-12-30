package tray

import (
	"fmt"
	"slices"
	"strings"
	"time"

	cuiChoice "github.com/ELY-Open-Source/CrychicUI/choice"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/repopath"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func (d *prDetails) readyToPost(it PRItem) bool {
	s := it.Draft
	return d != nil && s != nil && s.Status == store.DraftOpen && s.PendingRecheckCount == 0 &&
		!s.Posting && !s.HasPublishIntent && !it.View.Publishing && it.View.Head != "" &&
		!d.fetching && d.draftErr == nil && d.draft.ID == s.ID && d.draft.Status == store.DraftOpen &&
		!d.draft.Posting && d.draft.PublishIntent == nil && d.draft.Posted == nil && len(d.draft.PendingRechecks) == 0 &&
		strings.EqualFold(d.draft.HeadSHA, s.HeadSHA) && strings.EqualFold(s.HeadSHA, it.View.Head)
}

func postableFinding(f finding.Finding) bool {
	return f.Kind == finding.KindBug || f.Kind == finding.KindSecurity
}

func (a *App) excludeFinding(d *prDetails, id string, exclude bool) {
	if d == nil || d != a.prs.detail || d.draftID == "" || id == "" {
		return
	}
	if d.dropped != nil && !d.selectableFinding(id) {
		return
	}
	if a.prs.exclusions == nil {
		a.prs.exclusions = map[string]map[string]bool{}
	}
	// Persist only explicit choices. A refreshed draft supplies its own retry
	// defaults, even when the takeover returns before the draft has loaded.
	edits := a.prs.exclusions[d.draftID]
	if edits == nil {
		edits = map[string]bool{}
		a.prs.exclusions[d.draftID] = edits
	}
	edits[id] = exclude
	if d.dropped != nil {
		d.dropped[id] = exclude
	}
	a.bump()
}

func (a *App) findingChoice(it PRItem, d *prDetails, f finding.Finding) {
	if !postableFinding(f) {
		chip(a.T("delivery.local"), toneNeutral).Style(s.AlignSelf(s.Start))
		return
	}
	if d == nil || f.ID == "" {
		return
	}
	if slices.Contains(d.draft.PreviouslyPosted, f.ID) && d.draft.Status == store.DraftOpen && d.draft.PublishIntent == nil {
		chip(a.T("delivery.previous"), toneNeutral).Style(s.AlignSelf(s.Start))
		return
	}
	if d.draft.Posted != nil || d.draft.PublishIntent != nil || d.draft.Status != store.DraftOpen {
		var dropped []string
		if r := d.draft.Posted; r != nil {
			dropped = r.Dropped
		} else if intent := d.draft.PublishIntent; intent != nil {
			dropped = intent.Dropped
		}
		if slices.Contains(dropped, f.ID) {
			chip(a.T("delivery.excluded"), toneNeutral).Style(s.AlignSelf(s.Start))
		}
		return
	}
	st := it.Draft
	if st == nil || st.ID != d.draft.ID || st.Status != store.DraftOpen || st.HasPublishIntent {
		return
	}
	findingID := f.ID
	deferred := draftPublication(it, d).Status == engine.PublicationDeferred
	includeSig := bindValue(a, func() bool { return !d.dropped[findingID] })
	cuiChoice.Check(a.T("pr.include"), includeSig).Disabled(func() bool {
		a.watch()
		return !a.canAct() || st.Posting || d.draft.Posting || it.View.Publishing ||
			a.isBusy("pr.action") || a.isBusy("pr.preview") ||
			deferred && st.TakeoverSupported && !st.CanTakeOver
	}).OnChange(func() {
		include := includeSig.Peek()
		// The first edit is applied only after the actor has withdrawn the
		// scheduled post. Canceling or losing the race leaves the choice intact.
		if st.CanTakeOver && deferred {
			includeSig.Set(!d.dropped[findingID])
			a.askReview(it, "takeover")
			q := &a.prs.dialog
			q.detail, q.findingID, q.exclude = d, findingID, !include
			a.bump()
			return
		}
		a.excludeFinding(d, findingID, !include)
	})
}

func matchesDraftAttempt(st *store.DraftSummary, at *engine.AttemptView) bool {
	return at != nil && at.DraftID == st.ID &&
		(at.Head == "" || st.HeadSHA == "" || strings.EqualFold(at.Head, st.HeadSHA))
}

// Summary fields take priority. Older servers expose the retry time only on
// the attempt. Never use a different draft's latest publication for this row.
func draftPublication(it PRItem, d *prDetails) state.Publication {
	st := it.Draft
	if st == nil {
		return state.Publication{}
	}
	pub := state.Publication{Status: st.PublishStatus, Reason: st.PublishReason, RetryAt: st.PublishRetryAt}
	match := func(at *engine.AttemptView) bool {
		if !matchesDraftAttempt(st, at) || at.Publish == nil {
			return false
		}
		if pub.Status == "" {
			pub = *at.Publish
		} else if pub.Status == at.Publish.Status && pub.Reason == at.Publish.Reason && pub.RetryAt.IsZero() && !st.TakeoverSupported && !st.CanTakeOver {
			pub.RetryAt = at.Publish.RetryAt
		}
		return true
	}
	if match(it.View.Last) || it.View.Current != nil && match(it.View.Current.Latest) {
		return pub
	}
	if d != nil {
		for _, e := range d.timeline.Events {
			if match(e.Attempt) {
				break
			}
		}
	}
	return pub
}

// A manual trigger on the summary alone does not rule out CLI opt-in.
// The attempt omits all-default params, but always preserves FollowAutoPost.
func manualDraftOnly(it PRItem, d *prDetails) bool {
	st := it.Draft
	if it.Kind != kindDraft || it.Historical || st == nil || st.ID == "" ||
		st.Trigger != "" && st.Trigger != string(policy.TriggerManual) {
		return false
	}
	var manual, optedIn bool
	check := func(at *engine.AttemptView) {
		if matchesDraftAttempt(st, at) {
			manual = manual || at.Trigger == policy.TriggerManual
			optedIn = optedIn || at.Params != nil && at.Params.FollowAutoPost
		}
	}
	check(it.View.Last)
	if cur := it.View.Current; cur != nil {
		check(cur.Latest)
	}
	if d != nil {
		for _, e := range d.timeline.Events {
			check(e.Attempt)
		}
	}
	return manual && !optedIn
}

func (a *App) draftStatusChip(it PRItem) (string, tone) {
	st := it.Draft
	if st == nil {
		return a.T("delivery.draft"), toneAccent
	}
	pub := draftPublication(it, nil)
	switch {
	case st.HasPublishIntent || pub.Reconcile:
		return a.T("queue.unconfirmed"), toneAccent
	case pub.Status == "failed":
		return a.T("delivery.postFailed"), toneDanger
	case pub.Status == engine.PublicationDeferred:
		return a.T("delivery.postDeferred"), toneInfo
	case pub.Status == "skipped" && pub.Reason == engine.ReasonDraftIncomplete:
		return a.T("delivery.incompleteHold"), toneWarning
	case pub.Status == "skipped":
		return a.T("delivery.postSkipped"), toneNeutral
	case st.PendingRecheckCount > 0:
		return a.T("delivery.recheck.pending"), toneWarning
	case st.Incomplete || st.Coverage.IsIncomplete() ||
		st.CoverageStatus == store.CoveragePartial || st.CoverageStatus == store.CoverageFailed:
		return a.T("delivery.incomplete"), toneWarning
	case pub.Status == "" && manualDraftOnly(it, nil):
		return a.T("delivery.draftOnly"), toneAccent
	default:
		return a.T("delivery.draft"), toneAccent
	}
}

func (a *App) publishReason(code string) string {
	if code == "" {
		return ""
	}
	for _, key := range []string{"delivery.reason." + code, "why." + code} {
		if _, ok := catalog[key]; ok {
			return a.T(key)
		}
	}
	return strings.ReplaceAll(code, "_", " ")
}

func (a *App) publicationPlan(p state.Publication) string {
	var parts []string
	if cause := a.publishReason(p.Reason); cause != "" {
		parts = append(parts, cause)
	}
	switch p.Status {
	case engine.PublicationDeferred:
		if p.RetryAt.IsZero() {
			parts = append(parts, a.T("delivery.resume"))
		} else {
			parts = append(parts, a.Tf("delivery.retryAt", p.RetryAt.Local().Format(time.DateTime)))
		}
	case "failed":
		if p.Reconcile {
			parts = append(parts, a.T("attn.reconcile"))
		} else {
			parts = append(parts, a.T("delivery.noRetry"))
		}
	}
	return strings.Join(parts, "\n")
}

func (a *App) publicationStatus(it PRItem, d *prDetails) {
	st := it.Draft
	if st == nil {
		return
	}
	pub := draftPublication(it, d)
	switch {
	case st.Posting || it.View.Publishing && it.View.Last != nil && it.View.Last.DraftID == st.ID:
		return // The action row shows publication in progress.
	case st.HasPublishIntent:
		if st.HeadSHA != "" && !strings.EqualFold(st.HeadSHA, it.View.Head) {
			ui.Text(a.Tf("delivery.reconcileHead", shortHead(st.HeadSHA))).Style(fillW, s.TextColor(s.Palette.Warning))
		}
		return
	case st.Status != store.DraftOpen:
		return
	case pub.Status == engine.PublicationDeferred:
		rechecksDone := st.PendingRecheckCount == 0 && d != nil && d.draft.ID == st.ID && len(d.draft.PendingRechecks) == 0
		if pub.Reason == engine.ReasonRecheckPending && rechecksDone {
			pub.Reason = ""
		}
		detailGroup(func() {
			ui.Text(a.T("delivery.deferred")).Style(fillW, s.FontWeight(s.Semibold), s.TextColor(s.Palette.Warning))
			ui.Text(a.publicationPlan(pub)).Style(fillW).Selectable()
			if st.CanTakeOver {
				if rechecksDone {
					muted(a.T("delivery.edit")).Style(fillW)
				}
				actionButton(a.T("pr.takeover"), func() {
					a.askReview(it, "takeover")
				}).Disabled(func() bool {
					a.watch()
					return !a.canAct() || a.isBusy("pr.action") || a.isBusy("pr.preview")
				})
			} else if st.TakeoverSupported {
				muted(a.T("delivery.unavailable")).Style(fillW)
			} else {
				ui.Text(a.T("delivery.legacy")).Style(fillW, s.TextColor(s.Palette.Warning))
			}
		})
	case pub.Status == "skipped" || pub.Status == "failed":
		line := a.T("delivery.skipped")
		if pub.Status == "failed" {
			line = a.T("attn.publishErr")
		}
		if plan := a.publicationPlan(pub); plan != "" {
			line += " · " + plan
		}
		muted(line).Style(fillW).Selectable()
	case pub.Status == "" && manualDraftOnly(it, d):
		muted(a.T("delivery.manualReason")).Style(fillW).Selectable()
	}
}

func coverageIncomplete(d store.Draft) bool {
	// Waiting for a new recheck is a separate state from failed work.
	return d.IsIncomplete() || d.Coverage.IsIncomplete() ||
		slices.ContainsFunc(d.Rechecks, func(r finding.Recheck) bool { return r.ExecutionFailed && !slices.Contains(d.PendingRechecks, r.ID) })
}

func (a *App) coverageDetails(d store.Draft) {
	if len(d.PendingRechecks) > 0 {
		ui.Text(a.Tf("delivery.pending", len(d.PendingRechecks))).Style(fillW, s.TextColor(s.Palette.Warning))
	}
	if !coverageIncomplete(d) {
		return
	}
	chip(a.T("pr.partial"), toneWarning).Style(s.AlignSelf(s.Start))
	paths := d.FailedPaths()
	var timedOut []string
	directions := slices.Clone(d.IncompleteDirections)
	if cov := d.Coverage.Sanitized(); cov != nil {
		if cov.SelectedFiles > 0 || cov.SelectedDirections > 0 {
			muted(a.Tf("delivery.coverage", cov.ReviewedFiles(), cov.SelectedFiles, cov.ReviewedDirections(), cov.SelectedDirections)).Style(fillW)
		}
		directions = append(directions, cov.IncompleteDirections...)
		for _, f := range cov.Failures {
			if f.Classification == store.FailureTimeout && f.Path != "" {
				timedOut = append(timedOut, f.Path)
			}
			if f.Direction != "" {
				directions = append(directions, f.Direction)
			}
		}
		if len(cov.UnreviewedFiles) > 0 {
			other := slices.DeleteFunc(cov.UnreviewedFiles, func(v string) bool { return slices.Contains(paths, v) })
			if len(other) > 0 {
				muted(a.Tf("delivery.unreviewed", strings.Join(other, ", "))).Style(fillW).Selectable()
			}
		}
	}
	for _, item := range d.Excluded {
		if item.Reason == diff.ExclusionTimedOut && item.Path != "" && !repopath.Denied(item.Path) {
			timedOut = append(timedOut, item.Path)
		}
	}
	paths = slices.DeleteFunc(paths, func(v string) bool { return slices.Contains(timedOut, v) })
	show := func(k string, items []string) {
		if len(items) == 0 {
			return
		}
		slices.Sort(items)
		muted(a.Tf(k, strings.Join(slices.Compact(items), ", "))).Style(fillW).Selectable()
	}
	show("delivery.directions", directions)
	show("delivery.failedFiles", paths)
	show("delivery.timeoutFiles", timedOut)
}

func (a *App) partialPublication(verdict string) {
	ui.Text(a.T("delivery.partial")).Style(fillW, s.TextColor(s.Palette.Warning))
	if verdict != "" {
		ui.Text(a.Tf("delivery.originalVerdict", a.stage(verdict))).Style(fillW, s.FontWeight(s.Semibold))
	}
}

func (a *App) recheckDetails(rows []finding.Recheck, pending []string, local bool) {
	if len(pending) > 0 {
		rows = slices.Clone(rows)
		for _, id := range pending {
			if !slices.ContainsFunc(rows, func(r finding.Recheck) bool { return r.ID == id }) {
				rows = append(rows, finding.Recheck{ID: id})
			}
		}
	}
	if len(rows) == 0 {
		return
	}
	title := "delivery.rechecks"
	if local {
		title = "delivery.localRechecks"
	}
	sectionTitle(a.Tf(title, len(rows)), nil)
	for i, r := range rows {
		key := "delivery.recheck." + r.Status
		t := toneWarning
		if slices.Contains(pending, r.ID) {
			key = "delivery.recheck.pending"
		} else if r.ExecutionFailed {
			key = "delivery.recheck.failed"
		} else if r.Status == finding.RecheckResolved || r.Status == finding.RecheckRebutted {
			t = toneSuccess
		}
		if _, ok := catalog[key]; !ok {
			key = "delivery.recheck.unclear"
		}
		row := r
		rowKey := key
		rowTone := t
		ui.Column().Key(fmt.Sprintf("recheck-%d", i)).Style(fillW, s.Gap(sp1)).Children(func() {
			ui.Row().Style(fillW, s.Gap(sp2), s.Align(s.Center)).Children(func() {
				chip(a.T(rowKey), rowTone)
				ui.Text(fallback(row.Title, row.ID)).Style(grow1).Selectable()
			})
			if row.Path != "" && !repopath.Denied(row.Path) {
				ref := row.Path
				if row.StartLine > 0 {
					ref += fmt.Sprintf(":%d", row.StartLine)
				}
				muted(ref).Style(fillW).Selectable()
			}
			if row.Note != "" {
				ui.Text(row.Note).Style(fillW).Selectable()
			}
		})
	}
}
