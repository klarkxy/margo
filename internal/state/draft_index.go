package state

import (
	"cmp"
	"slices"

	"github.com/klarkxy/margo/internal/store"
)

// draftIndex stores history in reverse display order so new drafts usually
// append. Its rows point only to committed immutable PR document copies.
type draftIndex struct {
	order []draftPageKey
	rows  map[string]*store.Draft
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

func (b *Book) rebuildDraftIndex() {
	index := draftIndex{
		order: make([]draftPageKey, 0, len(b.ids)),
		rows:  make(map[string]*store.Draft, len(b.ids)),
	}
	for _, doc := range b.docs {
		for i := range doc.Drafts {
			draft := &doc.Drafts[i]
			index.order = append(index.order, draftKeyForPage(draft))
			index.rows[draft.ID] = draft
		}
	}
	slices.SortFunc(index.order, compareDraftPageKeys)
	b.draftIndex = index
}

func (index *draftIndex) remove(key draftPageKey) {
	if i, found := slices.BinarySearchFunc(index.order, key, compareDraftPageKeys); found {
		index.order = slices.Delete(index.order, i, i+1)
	}
}

// replaceDocument is called only after the PR document write succeeds while
// the Book mutex is held. Status/receipt changes replace the row pointer but
// don't disturb its order unless the author actually changed CreatedAt.
func (index *draftIndex) replaceDocument(previous, next *PRDoc) {
	keep := make(map[string]struct{}, len(next.Drafts))
	for i := range next.Drafts {
		draft := &next.Drafts[i]
		keep[draft.ID] = struct{}{}
		key := draftKeyForPage(draft)
		if old := index.rows[draft.ID]; old != nil {
			if oldKey := draftKeyForPage(old); oldKey != key {
				index.remove(oldKey)
			} else {
				index.rows[draft.ID] = draft
				continue
			}
		}
		pos, _ := slices.BinarySearchFunc(index.order, key, compareDraftPageKeys)
		index.order = slices.Insert(index.order, pos, key)
		index.rows[draft.ID] = draft
	}
	if previous == nil {
		return
	}
	for i := range previous.Drafts {
		oldDraft := &previous.Drafts[i]
		if _, ok := keep[oldDraft.ID]; !ok {
			index.remove(draftKeyForPage(oldDraft))
			delete(index.rows, oldDraft.ID)
		}
	}
}

type draftPageRow struct {
	draft   *store.Draft
	posting bool
}

func (b *Book) draftHistoryPage(limit int, beforeCreatedAt int64, beforeID string) []draftPageRow {
	b.mu.Lock()
	defer b.mu.Unlock()
	index := &b.draftIndex
	end := len(index.order)
	if beforeCreatedAt > 0 {
		// Lower bound excludes the cursor itself and anything newer, even if
		// the cursor's draft no longer exists or its timestamp was changed.
		end, _ = slices.BinarySearchFunc(index.order, draftPageKey{
			createdAt: beforeCreatedAt, id: beforeID,
		}, compareDraftPageKeys)
	}
	size := end
	if limit > 0 {
		size = min(limit, end)
	}
	if size == 0 {
		return nil
	}
	nowMs := b.now().UnixMilli()
	rows := make([]draftPageRow, 0, size)
	for i := end - 1; i >= end-size; i-- {
		entry := index.order[i]
		rows = append(rows, draftPageRow{draft: index.rows[entry.id], posting: b.claimActive(entry.id, nowMs)})
	}
	return rows
}
