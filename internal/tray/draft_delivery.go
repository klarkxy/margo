package tray

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/finding"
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
}

func (a *App) findingChoice(c *ui.Context, it PRItem, d *prDetails, f finding.Finding) {
	if !postableFinding(f) {
		chip(c, a.T("delivery.local"), toneNeutral).AlignSelf(ui.Start)
		return
	}
	if d == nil || f.ID == "" {
		return
	}
	if slices.Contains(d.draft.PreviouslyPosted, f.ID) && d.draft.Status == store.DraftOpen && d.draft.PublishIntent == nil {
		chip(c, a.T("delivery.previous"), toneNeutral).AlignSelf(ui.Start)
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
			chip(c, a.T("delivery.excluded"), toneNeutral).AlignSelf(ui.Start)
		}
		return
	}
	s := it.Draft
	if s == nil || s.ID != d.draft.ID || s.Status != store.DraftOpen || s.HasPublishIntent {
		return
	}
	include := !d.dropped[f.ID]
	deferred := draftPublication(it, d).Status == engine.PublicationDeferred
	locked := !a.canAct() || s.Posting || d.draft.Posting || it.View.Publishing || a.isBusy("pr.action") || a.isBusy("pr.preview") ||
		deferred && s.TakeoverSupported && !s.CanTakeOver
	if ui.Checkbox(c, &include, a.T("pr.include")).Disabled(locked).Changed() {
		// The first edit is applied only after the actor has withdrawn the
		// scheduled post. Canceling or losing the race leaves the choice intact.
		if s.CanTakeOver && deferred {
			a.askReview(it, "takeover")
			q := &a.prs.dialog
			q.detail, q.findingID, q.exclude = d, f.ID, !include
			return
		}
		a.excludeFinding(d, f.ID, !include)
	}
}

// Summary fields take priority. Older servers expose the retry time only on
// the attempt. Never use a different draft's latest publication for this row.
func draftPublication(it PRItem, d *prDetails) state.Publication {
	s := it.Draft
	if s == nil {
		return state.Publication{}
	}
	pub := state.Publication{Status: s.PublishStatus, Reason: s.PublishReason, RetryAt: s.PublishRetryAt}
	match := func(at *engine.AttemptView) bool {
		if at == nil || at.DraftID != s.ID || at.Publish == nil || at.Head != "" && s.HeadSHA != "" && !strings.EqualFold(at.Head, s.HeadSHA) {
			return false
		}
		if pub.Status == "" {
			pub = *at.Publish
		} else if pub.Status == at.Publish.Status && pub.Reason == at.Publish.Reason && pub.RetryAt.IsZero() && !s.TakeoverSupported && !s.CanTakeOver {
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

func (a *App) publicationStatus(c *ui.Context, it PRItem, d *prDetails) {
	s := it.Draft
	if s == nil {
		return
	}
	pub := draftPublication(it, d)
	switch {
	case s.Posting || it.View.Publishing && it.View.Last != nil && it.View.Last.DraftID == s.ID:
		return // The action row shows publication in progress.
	case s.HasPublishIntent:
		if s.HeadSHA != "" && !strings.EqualFold(s.HeadSHA, it.View.Head) {
			ui.Text(c, a.Tf("delivery.reconcileHead", shortHead(s.HeadSHA))).FillWidth().TextColor(pal(c).Warning)
		}
		return
	case s.Status != store.DraftOpen:
		return
	case pub.Status == engine.PublicationDeferred:
		rechecksDone := s.PendingRecheckCount == 0 && d != nil && d.draft.ID == s.ID && len(d.draft.PendingRechecks) == 0
		if pub.Reason == engine.ReasonRecheckPending && rechecksDone {
			pub.Reason = ""
		}
		card(c).Children(func() {
			ui.Text(c, a.T("delivery.deferred")).FontWeight(600).TextColor(pal(c).Warning).FillWidth()
			ui.Text(c, a.publicationPlan(pub)).FillWidth().Selectable()
			if s.CanTakeOver {
				if rechecksDone {
					muted(c, a.T("delivery.edit")).FillWidth()
				}
				if ui.Button(c, a.T("pr.takeover")).Disabled(!a.canAct() || a.isBusy("pr.action") || a.isBusy("pr.preview")).Clicked() {
					a.askReview(it, "takeover")
				}
			} else if s.TakeoverSupported {
				muted(c, a.T("delivery.unavailable")).FillWidth()
			} else {
				ui.Text(c, a.T("delivery.legacy")).FillWidth().TextColor(pal(c).Warning)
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
		muted(c, line).Selectable().FillWidth()
	}
}

func coverageIncomplete(d store.Draft) bool {
	// Waiting for a new recheck is a separate state from failed work.
	return d.IsIncomplete() || d.Coverage.IsIncomplete() ||
		slices.ContainsFunc(d.Rechecks, func(r finding.Recheck) bool { return r.ExecutionFailed && !slices.Contains(d.PendingRechecks, r.ID) })
}

func (a *App) coverageDetails(c *ui.Context, d store.Draft) {
	if len(d.PendingRechecks) > 0 {
		ui.Text(c, a.Tf("delivery.pending", len(d.PendingRechecks))).FillWidth().TextColor(pal(c).Warning)
	}
	if !coverageIncomplete(d) {
		return
	}
	chip(c, a.T("pr.partial"), toneWarning).AlignSelf(ui.Start)
	paths := d.FailedPaths()
	var timedOut []string
	directions := slices.Clone(d.IncompleteDirections)
	if cov := d.Coverage.Sanitized(); cov != nil {
		if cov.SelectedFiles > 0 || cov.SelectedDirections > 0 {
			muted(c, a.Tf("delivery.coverage", cov.ReviewedFiles(), cov.SelectedFiles, cov.ReviewedDirections(), cov.SelectedDirections)).FillWidth()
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
				muted(c, a.Tf("delivery.unreviewed", strings.Join(other, ", "))).FillWidth().Selectable()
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
		muted(c, a.Tf(k, strings.Join(slices.Compact(items), ", "))).FillWidth().Selectable()
	}
	show("delivery.directions", directions)
	show("delivery.failedFiles", paths)
	show("delivery.timeoutFiles", timedOut)
}

func (a *App) partialPublication(c *ui.Context, verdict string) {
	ui.Text(c, a.T("delivery.partial")).TextColor(pal(c).Warning).FillWidth()
	if verdict != "" {
		ui.Text(c, a.Tf("delivery.originalVerdict", a.stage(verdict))).FontWeight(600).FillWidth()
	}
}

func (a *App) recheckDetails(c *ui.Context, rows []finding.Recheck, pending []string, local bool) {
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
	sectionTitle(c, a.Tf(title, len(rows)), nil)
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
		ui.Column(c.Key(fmt.Sprintf("recheck-%d", i))).FillWidth().Gap(sp1).Children(func() {
			ui.Row(c).FillWidth().Gap(sp2).AlignItems(ui.Center).Children(func() {
				chip(c, a.T(key), t)
				ui.Text(c, fallback(r.Title, r.ID)).Grow(1).Selectable()
			})
			if r.Path != "" && !repopath.Denied(r.Path) {
				ref := r.Path
				if r.StartLine > 0 {
					ref += fmt.Sprintf(":%d", r.StartLine)
				}
				muted(c, ref).FillWidth().Selectable()
			}
			if r.Note != "" {
				ui.Text(c, r.Note).FillWidth().Selectable()
			}
		})
	}
}
