package state

import (
	"cmp"
	"slices"

	"github.com/klarkxy/margo/internal/store"
)

// draftIndex stores history in reverse display order so new drafts usually
// append. Its rows point only to committed immutable PR document copies.
type draftIndex struct {
	order   []draftPageKey
	pending []draftPageKey
	rows    map[string]*store.Draft
}

// DraftKind returns only the discriminator for attempt history. Missing
// documents have no known kind. Avoid copying whole drafts during replay.
func (b *Book) DraftKind(id string) store.DraftKind {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if d := b.draftIndex.rows[id]; d != nil {
		return d.Kind()
	}
	return ""
}

type draftPageKey struct {
	createdAt int64
	id        string
}

func draftKeyForPage(draft *store.Draft) draftPageKey {
	return draftPageKey{createdAt: draft.CreatedAt.UnixMilli(), id: draft.ID}
}

func compareDraftPageKeys(a, b draftPageKey) int {
	if byTime := cmp.Compare(a.createdAt, b.createdAt); byTime != 0 {
		return byTime
	}
	return cmp.Compare(b.id, a.id)
}

func draftNeedsAttention(draft *store.Draft) bool {
	return store.NeedsDraftAttention(draft.Status, draft.PublishIntent != nil)
}

func (b *Book) rebuildDraftIndex() {
	index := draftIndex{
		order: make([]draftPageKey, 0, len(b.ids)),
		rows:  make(map[string]*store.Draft, len(b.ids)),
	}
	for _, doc := range b.docs {
		for i := range doc.Drafts {
			draft := &doc.Drafts[i]
			key := draftKeyForPage(draft)
			index.order = append(index.order, key)
			if draftNeedsAttention(draft) {
				index.pending = append(index.pending, key)
			}
			index.rows[draft.ID] = draft
		}
	}
	slices.SortFunc(index.order, compareDraftPageKeys)
	slices.SortFunc(index.pending, compareDraftPageKeys)
	b.draftIndex = index
}

func removeDraftPageKey(order []draftPageKey, key draftPageKey) []draftPageKey {
	if i, found := slices.BinarySearchFunc(order, key, compareDraftPageKeys); found {
		return slices.Delete(order, i, i+1)
	}
	return order
}

func insertDraftPageKey(order []draftPageKey, key draftPageKey) []draftPageKey {
	pos, _ := slices.BinarySearchFunc(order, key, compareDraftPageKeys)
	return slices.Insert(order, pos, key)
}

// replaceDocument is called only after the PR document write succeeds while
// the Book mutex is held. Status/receipt changes replace the row pointer but
// don't disturb its order unless the author actually changed CreatedAt.
func (index *draftIndex) replaceDocument(previous, next *PRDoc) {
	if previous != nil && len(previous.Drafts) == len(next.Drafts) &&
		(len(next.Drafts) == 0 || &previous.Drafts[0] == &next.Drafts[0]) {
		return
	}
	keep := make(map[string]struct{}, len(next.Drafts))
	for i := range next.Drafts {
		draft := &next.Drafts[i]
		keep[draft.ID] = struct{}{}
		key := draftKeyForPage(draft)
		pending := draftNeedsAttention(draft)
		if old := index.rows[draft.ID]; old != nil {
			oldKey := draftKeyForPage(old)
			moved := oldKey != key
			if moved {
				index.order = insertDraftPageKey(removeDraftPageKey(index.order, oldKey), key)
			}
			wasPending := draftNeedsAttention(old)
			if wasPending && (moved || !pending) {
				index.pending = removeDraftPageKey(index.pending, oldKey)
			}
			if pending && (moved || !wasPending) {
				index.pending = insertDraftPageKey(index.pending, key)
			}
		} else {
			index.order = insertDraftPageKey(index.order, key)
			if pending {
				index.pending = insertDraftPageKey(index.pending, key)
			}
		}
		index.rows[draft.ID] = draft
	}
	if previous == nil {
		return
	}
	for i := range previous.Drafts {
		oldDraft := &previous.Drafts[i]
		if _, ok := keep[oldDraft.ID]; !ok {
			key := draftKeyForPage(oldDraft)
			index.order = removeDraftPageKey(index.order, key)
			if draftNeedsAttention(oldDraft) {
				index.pending = removeDraftPageKey(index.pending, key)
			}
			delete(index.rows, oldDraft.ID)
		}
	}
}

type draftPageRow struct {
	draft   *store.Draft
	posting bool
}

// draftPage captures the page, total and claim state from the same Book version.
func (b *Book) draftPage(limit int, beforeCreatedAt int64, beforeID string, pendingOnly bool) ([]draftPageRow, int, bool) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	index := &b.draftIndex
	order := index.order
	if pendingOnly {
		order = index.pending
	}
	total := len(order)
	end := total
	if beforeCreatedAt > 0 || (pendingOnly && beforeID != "") {
		// Lower bound excludes the cursor itself and anything newer, even if
		// the cursor's draft no longer exists or its timestamp was changed.
		end, _ = slices.BinarySearchFunc(order, draftPageKey{
			createdAt: beforeCreatedAt, id: beforeID,
		}, compareDraftPageKeys)
	}
	size := end
	if limit > 0 {
		size = min(limit, end)
	}
	if size == 0 {
		return nil, total, false
	}
	nowMs := b.now().UnixMilli()
	rows := make([]draftPageRow, 0, size)
	for i := end - 1; i >= end-size; i-- {
		entry := order[i]
		rows = append(rows, draftPageRow{draft: index.rows[entry.id], posting: b.claimActive(entry.id, nowMs)})
	}
	return rows, total, size < end
}
