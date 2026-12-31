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
	LastAttempt      string    `json:"last_attempt,omitempty"`
	Request          string    `json:"request,omitempty"`
	Draft            string    `json:"draft,omitempty"`
	Receipt          string    `json:"receipt,omitempty"`
	PublicationError bool      `json:"publication_error,omitempty"`
	Owned            bool      `json:"owned,omitempty"`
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
		if mark.Attempt != "" && mark.Attempt != running.ID {
			mark.LastAttempt = mark.Attempt
		}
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

func itemLogin(item PRItem) string {
	if login := attemptLogin(item.View.Running); login != "" {
		return login
	}
	if login := attemptLogin(item.View.Last); login != "" {
		return login
	}
	if item.Draft != nil && item.Draft.ReviewLogin != "" {
		return item.Draft.ReviewLogin
	}
	if item.View.Request != nil && item.View.Request.BatchAccount != "" {
		return item.View.Request.BatchAccount
	}
	return ""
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

func (mark removedPR) matchesAttempt(id string) bool {
	return id != "" && (id == mark.Attempt || id == mark.LastAttempt)
}

func (s *Snapshot) isRemoved(item PRItem) bool {
	mark, found := s.removed[item.Key]
	if !found {
		return false
	}
	key := removalKey(item)
	observedHead := strings.ToLower(item.View.Head)
	if observedHead == "" && item.Draft != nil {
		observedHead = strings.ToLower(item.Draft.HeadSHA)
	}
	// If the service restarted before re-observing the PR, View.Head can be
	// empty while Last still points to the already-recorded older attempt.
	// Do not treat that fallback attempt head as a newly observed commit.
	fallbackSameAttempt := observedHead == "" && item.View.Last != nil && mark.matchesAttempt(item.View.Last.ID)
	if !fallbackSameAttempt && key.Head != "" && mark.Head != "" && mark.Head != key.Head {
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
	if key.Attempt != "" && !mark.matchesAttempt(key.Attempt) {
		attemptReq := ""
		if item.View.Running != nil {
			attemptReq = item.View.Running.RequestID
		} else if item.View.Last != nil {
			attemptReq = item.View.Last.RequestID
		}
		return key.Request != "" && key.Request == mark.Request ||
			mark.Request != "" && attemptReq == mark.Request ||
			item.Historical && !item.Activity.After(mark.At)
	}
	return true
}

func (s *Snapshot) isRemovedAttempt(key state.PRKey, attemptID, head string) bool {
	if len(s.removed) == 0 {
		return false
	}
	id := strings.ToLower(key.String())
	for _, item := range s.Items {
		if item.Key == id {
			return s.isRemoved(item)
		}
	}
	mark, found := s.removed[id]
	if !found {
		return false
	}
	if head != "" && mark.Head != "" && !strings.EqualFold(mark.Head, head) {
		return false
	}
	return attemptID == "" || mark.matchesAttempt(attemptID)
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
	byKey := make(map[string]PRItem, len(s.Items))
	for _, item := range s.Items {
		byKey[item.Key] = item
	}
	return slices.DeleteFunc(slices.Clone(s.Drafts), func(draft store.DraftSummary) bool {
		key := prKey(draft.Owner+"/"+draft.Repo, draft.Number)
		if item, ok := byKey[key]; ok {
			return s.isRemoved(item)
		}
		mark, found := s.removed[key]
		return found && mark.Draft == draft.ID
	})
}

func (a *App) removedItems() []PRItem {
	snap := a.snap
	if snap.accountPending || !snap.Online || len(snap.removed) == 0 || snap.login() == "" {
		return nil
	}
	scope := snap.reviewScope()
	available := make(map[string]PRItem, len(snap.removed))
	for _, item := range a.prs.history.rows {
		if _, removed := snap.removed[item.Key]; removed && scope.includes(item.Repo, attemptLogin(item.View.Last)) {
			available[item.Key] = item
		}
	}
	for _, item := range snap.Items {
		if _, removed := snap.removed[item.Key]; removed {
			available[item.Key] = item
		}
	}
	var rows []PRItem
	for id, mark := range snap.removed {
		item, ok := available[id]
		if !ok {
			key, err := state.ParsePRKey(id)
			owner := ""
			if mark.Owned {
				owner = snap.login()
			}
			if err != nil || !scope.includes(key.FullName(), owner) {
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
	// A refresh begun before the removal cannot supersede it, even when
	// the Windows clock returns the same timestamp for both operations.
	a.mu.Lock()
	seq := a.removalSeq
	a.mu.Unlock()
	if snap.removalSeq != seq {
		return
	}
	var replaced []PRItem
	for _, item := range snap.Items {
		if mark, exists := snap.removed[item.Key]; exists && !snap.FetchedAt.Before(mark.At) && !snap.isRemoved(item) {
			replaced = append(replaced, item)
		}
	}
	if len(replaced) > 0 {
		if _, _, err := a.saveRemovalState(snap.login(), replaced, true, false); err != nil {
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
	_, _, err := a.saveRemovalState(account, items, restore, restore)
	return err
}

func (a *App) saveRemovalState(account string, items []PRItem, restore, seedNotify bool) ([]PRItem, bool, error) {
	account = strings.ToLower(account)
	a.mu.Lock()
	base := maps.Clone(a.removed[account])
	a.mu.Unlock()
	now := time.Now().UTC()
	apply := func(existing map[string]removedPR) (map[string]removedPR, []PRItem, bool) {
		updated := maps.Clone(existing)
		if updated == nil {
			updated = map[string]removedPR{}
		}
		var changed []PRItem
		conflict := false
		for _, item := range items {
			if restore {
				cur, exists := updated[item.Key]
				if !exists {
					continue
				}
				if cur == base[item.Key] {
					delete(updated, item.Key)
					changed = append(changed, item)
				} else {
					conflict = true
				}
			} else {
				mark := removalKey(item)
				mark.Owned = sameLogin(itemLogin(item), account)
				mark.At = now
				updated[item.Key] = mark
				changed = append(changed, item)
			}
		}
		return updated, changed, conflict
	}
	updated, applied, conflict := apply(base)
	if err := a.prefs.update(func(prefs *Prefs) {
		prefs.Removed = maps.Clone(prefs.Removed)
		if prefs.Removed == nil {
			prefs.Removed = make(map[string]map[string]removedPR)
		}
		updated, applied, conflict = apply(prefs.Removed[account])
		if len(updated) > 0 {
			prefs.Removed[account] = updated
		} else {
			delete(prefs.Removed, account)
		}
	}); err != nil {
		return nil, false, err
	}
	a.mu.Lock()
	a.removalSeq++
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
	}
	if restore && seedNotify && len(applied) > 0 && a.notify.seeded && (a.last == nil || sameLogin(account, a.last.login())) {
		var restoredDrafts []store.DraftSummary
		for _, item := range applied {
			if item.Draft != nil {
				restoredDrafts = append(restoredDrafts, *item.Draft)
			}
		}
		a.notify.observe(applied, restoredDrafts)
	}
	a.mu.Unlock()
	return applied, conflict, nil
}

func (a *App) afterRemoval(dialog removalDialog, items []PRItem) {
	page := &a.prs
	if len(items) == 0 || dialog.targetEpoch != a.targetEpoch || dialog.scope != page.scope || dialog.wait != page.wait {
		return
	}
	affectsSelected := slices.ContainsFunc(items, func(item PRItem) bool { return item.Key == page.selected })
	if !affectsSelected {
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
		sameEpoch := dialog.epoch == a.snap.accountEpoch && a.currentAccount(dialog.epoch)
		if err != nil {
			if sameEpoch {
				a.targetError(err)
			}
			return
		}
		if dialog.discard && sameEpoch {
			delete(a.prs.exclusions, items[0].Draft.ID)
		}
		applied, conflict, saveErr := a.saveRemovalState(dialog.account, items, dialog.restore, dialog.restore)
		if saveErr != nil {
			if sameEpoch || sameLogin(dialog.account, a.identity()) || a.snap.accountPending {
				switch {
				case dialog.discard:
					a.toast(a.T("remove.discardedNotMoved"))
				case dialog.stop:
					a.toast(a.T("remove.stoppedNotMoved"))
				default:
					a.toastErr(saveErr)
				}
			}
			return
		}
		if sameEpoch {
			if dialog.restore && len(applied) == 0 && conflict {
				a.toast(a.T("pr.changed"))
			} else {
				a.afterRemoval(dialog, applied)
				if len(applied) > 0 {
					key := "remove.moved"
					if dialog.restore {
						key = "remove.restored"
					}
					a.toast(a.Tf(key, len(applied)))
				}
				if conflict {
					a.toast(a.T("pr.changed"))
				}
			}
		}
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
			// Run without accountCallback so a completed cancel still persists
			// the Trash marker even if accountEpoch bumps transiently.
			a.runAction("pr.action", func(ctx context.Context) error { return a.client.CancelReviewTarget(ctx, item.Key, target) }, save, true)
			return
		}
		if dialog.discard && canDiscardOnRemoval(item) {
			a.runAction("pr.action", func(ctx context.Context) error { return a.client.DiscardDraft(ctx, item.Draft.ID) }, save, true)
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
