package tray

import (
	"context"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

const queueRemoved queueScope = "queue.removed"

type removedPR struct {
	Head             string    `json:"head,omitempty"`
	Attempt          string    `json:"attempt,omitempty"`
	Request          string    `json:"request,omitempty"`
	Draft            string    `json:"draft,omitempty"`
	Receipt          string    `json:"receipt,omitempty"`
	PublicationError bool      `json:"publication_error,omitempty"`
	At               time.Time `json:"at"`
}

func removalKey(item PRItem) removedPR {
	mark := removedPR{Head: strings.ToLower(item.View.Head)}
	if last := item.View.Last; last != nil {
		mark.Attempt = last.ID
		if mark.Head == "" {
			mark.Head = strings.ToLower(last.Head)
		}
	}
	if running := item.View.Running; running != nil {
		mark.Attempt = running.ID
	}
	if request := item.View.Request; request != nil {
		mark.Request = request.ID
	}
	if draft := item.Draft; draft != nil {
		mark.Draft = draft.ID
		mark.Receipt = draft.PublishIntentID
		if mark.Head == "" {
			mark.Head = strings.ToLower(draft.HeadSHA)
		}
	}
	mark.PublicationError = item.Attention == attnReconcile || item.Attention == attnPublishErr
	return mark
}

func (s *Snapshot) withRemoved(all map[string]map[string]removedPR) *Snapshot {
	var current map[string]removedPR
	if login := s.login(); login != "" && !s.accountPending {
		current = all[strings.ToLower(login)]
	}
	if len(current) == 0 && len(s.removed) == 0 {
		return s
	}
	copy := *s
	copy.removed = current
	return &copy
}

func (s *Snapshot) isRemoved(item PRItem) bool {
	mark, found := s.removed[item.Key]
	if !found {
		return false
	}
	key := removalKey(item)
	if key.Head != "" && mark.Head != "" && mark.Head != key.Head {
		return false
	}
	if key.Request != "" && key.Request != mark.Request {
		return false
	}
	if key.Draft != "" && key.Draft != mark.Draft {
		return false
	}
	if key.PublicationError && (!mark.PublicationError || key.Receipt != mark.Receipt) {
		return false
	}
	if key.Attempt != "" && key.Attempt != mark.Attempt {
		return key.Request != "" && key.Request == mark.Request || item.Historical && !item.Activity.After(mark.At)
	}
	return true
}

func (s *Snapshot) activeItems() []PRItem {
	if len(s.removed) == 0 {
		return s.Items
	}
	return slices.DeleteFunc(slices.Clone(s.Items), s.isRemoved)
}

func (s *Snapshot) activeDrafts() []store.DraftSummary {
	if len(s.removed) == 0 {
		return s.Drafts
	}
	return slices.DeleteFunc(slices.Clone(s.Drafts), func(draft store.DraftSummary) bool {
		mark, found := s.removed[prKey(draft.Owner+"/"+draft.Repo, draft.Number)]
		return found && mark.Draft == draft.ID
	})
}

func (a *App) removedItems() []PRItem {
	snap := a.snap
	if snap.accountPending || !snap.Online || len(snap.removed) == 0 || snap.login() == "" {
		return nil
	}
	available := make(map[string]PRItem, len(snap.removed))
	for _, item := range a.prs.history.rows {
		if _, removed := snap.removed[item.Key]; removed {
			available[item.Key] = item
		}
	}
	for _, item := range snap.Items {
		if _, removed := snap.removed[item.Key]; removed {
			available[item.Key] = item
		}
	}
	var scope reviewScope
	if len(available) < len(snap.removed) {
		scope = snap.reviewScope()
	}
	var rows []PRItem
	for id, mark := range snap.removed {
		item, ok := available[id]
		if !ok {
			key, err := state.ParsePRKey(id)
			if err != nil || !scope.includes(key.FullName(), "") {
				continue
			}
			item = PRItem{Key: id, Repo: key.FullName(), Number: key.Number, Title: id, Historical: true, Activity: mark.At, View: engine.PRView{Key: key, Head: mark.Head}}
		}
		if snap.isRemoved(item) {
			rows = append(rows, item)
		}
	}
	slices.SortFunc(rows, func(left, right PRItem) int {
		if order := snap.removed[right.Key].At.Compare(snap.removed[left.Key].At); order != 0 {
			return order
		}
		return strings.Compare(left.Key, right.Key)
	})
	return rows
}

func (a *App) clearReplacedRemovals() {
	snap := a.snap
	if len(snap.removed) == 0 || !snap.workbenchCurrent() || !a.currentAccount(snap.accountEpoch) {
		return
	}
	var replaced []PRItem
	for _, item := range snap.Items {
		if mark, exists := snap.removed[item.Key]; exists && snap.FetchedAt.After(mark.At) && !snap.isRemoved(item) {
			replaced = append(replaced, item)
		}
	}
	if len(replaced) > 0 {
		if err := a.saveRemoval(snap.login(), replaced, true); err != nil {
			a.toastErr(err)
		}
	}
}

type removalDialog struct {
	open, restore, discard, stop bool
	account, revision            string
	epoch, targetEpoch           uint64
	scope                        queueScope
	wait                         waitBucket
	rows                         []PRItem
	selected                     map[string]bool
}

func (d removalDialog) selectedCount() int {
	count := 0
	for _, item := range d.rows {
		if d.selected[item.Key] {
			count++
		}
	}
	return count
}

func (a *App) canRemove() bool {
	return a.identity() != "" && a.canAct() && !a.isBusy("pr.action") && !a.isBusy("pr.preview")
}

func (a *App) askRemoval(items []PRItem, restore bool) {
	if len(items) == 0 {
		return
	}
	dialog := removalDialog{
		open:        true,
		restore:     restore,
		account:     a.identity(),
		revision:    a.snap.Config.Revision,
		epoch:       a.snap.accountEpoch,
		targetEpoch: a.targetEpoch,
		scope:       a.prs.scope,
		wait:        a.prs.wait,
		rows:        slices.Clone(items),
		selected:    make(map[string]bool, len(items)),
	}
	for _, item := range items {
		dialog.selected[item.Key] = true
	}
	a.prs.removal = dialog
	a.bump()
}

func (a *App) removalCurrent(dialog removalDialog) ([]PRItem, bool) {
	if !a.canRemove() || a.page != string(PagePRs) || a.snap.accountEpoch != dialog.epoch || !sameLogin(dialog.account, a.identity()) ||
		dialog.targetEpoch != a.targetEpoch || dialog.revision != a.snap.Config.Revision || dialog.scope != a.prs.scope || dialog.wait != a.prs.wait {
		return nil, false
	}
	visible := a.visiblePRs()
	byKey := make(map[string]PRItem, len(visible))
	for _, item := range visible {
		byKey[item.Key] = item
	}
	var selected []PRItem
	for _, row := range dialog.rows {
		if !dialog.selected[row.Key] {
			continue
		}
		item, ok := byKey[row.Key]
		if !ok || a.snap.isRemoved(item) != dialog.restore || removalKey(item) != removalKey(row) || item.Kind != row.Kind || item.Attention != row.Attention ||
			item.Historical != row.Historical || item.View.State != row.View.State ||
			item.View.Publishing != row.View.Publishing || (item.Draft == nil) != (row.Draft == nil) ||
			item.Draft != nil && (item.Draft.Status != row.Draft.Status ||
				item.Draft.HeadSHA != row.Draft.HeadSHA || item.Draft.Posting != row.Draft.Posting ||
				item.Draft.PublishIntentID != row.Draft.PublishIntentID || item.Draft.HasPublishIntent != row.Draft.HasPublishIntent) {
			return nil, false
		}
		selected = append(selected, item)
	}
	if dialog.stop || dialog.discard {
		if dialog.restore || len(selected) != 1 || dialog.stop && dialog.discard || dialog.stop && !a.canStopOnRemoval(selected[0]) ||
			dialog.discard && !canDiscardOnRemoval(selected[0]) {
			return nil, false
		}
	}
	return selected, len(selected) > 0
}

func (a *App) saveRemoval(account string, items []PRItem, restore bool) error {
	account = strings.ToLower(account)
	a.mu.Lock()
	base := a.removed[account]
	a.mu.Unlock()
	now := time.Now().UTC()
	apply := func(existing map[string]removedPR) map[string]removedPR {
		updated := maps.Clone(existing)
		if updated == nil {
			updated = map[string]removedPR{}
		}
		for _, item := range items {
			if restore {
				if updated[item.Key] == base[item.Key] {
					delete(updated, item.Key)
				}
			} else {
				mark := removalKey(item)
				mark.At = now
				updated[item.Key] = mark
			}
		}
		return updated
	}
	updated := apply(base)
	if err := a.prefs.update(func(prefs *Prefs) {
		prefs.Removed = maps.Clone(prefs.Removed)
		if prefs.Removed == nil {
			prefs.Removed = make(map[string]map[string]removedPR)
		}
		updated = apply(prefs.Removed[account])
		if len(updated) > 0 {
			prefs.Removed[account] = updated
		} else {
			delete(prefs.Removed, account)
		}
	}); err != nil {
		return err
	}
	a.mu.Lock()
	a.removed = maps.Clone(a.removed)
	if a.removed == nil {
		a.removed = map[string]map[string]removedPR{}
	}
	if len(updated) > 0 {
		a.removed[account] = updated
	} else {
		delete(a.removed, account)
	}
	a.snap = a.snap.withRemoved(a.removed)
	if a.last != nil {
		a.last = a.last.withRemoved(a.removed)
		a.summary = summarize(a.last)
		if restore && a.last.workbenchCurrent() && sameLogin(account, a.last.login()) {
			a.notify.observe(a.last.activeItems(), a.last.activeDrafts())
		}
	}
	a.mu.Unlock()
	return nil
}

func (a *App) afterRemoval(dialog removalDialog, items []PRItem) {
	page := &a.prs
	if dialog.targetEpoch != a.targetEpoch || dialog.scope != page.scope || dialog.wait != page.wait || !dialog.selected[page.selected] {
		return
	}
	if dialog.restore && (page.scope != queueRemoved || len(a.removedItems()) == 0) {
		a.openPR(items[0].Repo, items[0].Number)
		return
	}
	page.target, page.detail = "", nil
	rows := a.visiblePRs()
	if !slices.ContainsFunc(rows, func(item PRItem) bool { return item.Key == page.selected }) {
		page.selected = ""
		if len(rows) > 0 {
			page.selected = rows[max(0, min(page.row, len(rows)-1))].Key
		}
	}
	page.scrollToSelected = true
}

func (a *App) applyRemoval(dialog removalDialog) {
	items, ok := a.removalCurrent(dialog)
	if !ok {
		a.toast(a.T("pr.changed"))
		return
	}
	save := func(err error) {
		if err != nil {
			a.targetError(err)
			return
		}
		if dialog.discard {
			delete(a.prs.exclusions, items[0].Draft.ID)
		}
		if err := a.saveRemoval(dialog.account, items, dialog.restore); err != nil {
			switch {
			case dialog.discard:
				a.toast(a.T("remove.discardedNotMoved"))
			case dialog.stop:
				a.toast(a.T("remove.stoppedNotMoved"))
			default:
				a.toastErr(err)
			}
			return
		}
		a.afterRemoval(dialog, items)
		key := "remove.moved"
		if dialog.restore {
			key = "remove.restored"
		}
		a.toast(a.Tf(key, len(items)))
		a.bump()
		a.requestRedraw()
	}
	if !dialog.restore && len(items) == 1 {
		item := items[0]
		if dialog.stop && a.canStopOnRemoval(item) {
			mark := removalKey(item)
			target := engine.ReviewTarget{Account: dialog.account, Head: item.View.Head, RequestID: mark.Request}
			if item.View.Running != nil {
				target.AttemptID = item.View.Running.ID
			}
			a.do("pr.action", func(ctx context.Context) error { return a.client.CancelReviewTarget(ctx, item.Key, target) }, save)
			return
		}
		if dialog.discard && canDiscardOnRemoval(item) {
			a.do("pr.action", func(ctx context.Context) error { return a.client.DiscardDraft(ctx, item.Draft.ID) }, save)
			return
		}
	}
	save(nil)
}

func (a *App) canStopOnRemoval(item PRItem) bool {
	return a.snap.Status.TargetedActions && !item.Historical && !item.View.Publishing &&
		(item.Draft == nil || !item.Draft.Posting && !item.Draft.HasPublishIntent) &&
		(item.View.Request != nil && item.View.Request.ID != "" || item.View.Running != nil && item.View.Running.ID != "")
}

func canDiscardOnRemoval(item PRItem) bool {
	return !item.Historical && !item.View.Publishing && item.View.Running == nil && item.View.Request == nil &&
		item.Draft != nil && item.Draft.ID != "" && item.Draft.Status == store.DraftOpen && !item.Draft.HasPublishIntent && !item.Draft.Posting
}
