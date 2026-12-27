package state

import (
	"strings"

	"github.com/klarkxy/margo/internal/store"
)

// CanTakeOverDraft checks the ledger half of a manual takeover. A pending
// recheck blocks posting, but need not block withdrawal from the queue.
func (b *Book) CanTakeOverDraft(id string, key PRKey, head string) bool {
	b.mu.RLock()
	defer b.mu.RUnlock()
	k, doc, idx := b.findDraft(id)
	if doc == nil || k != key || b.claimActive(id, b.now().UnixMilli()) {
		return false
	}
	d := doc.Drafts[idx]
	return d.Status == store.DraftOpen && d.PublishIntent == nil && d.Posted == nil && d.Reply == nil &&
		head != "" && strings.EqualFold(d.HeadSHA, head)
}

// RecordDraftTakeover serializes the final check and durable withdrawal
// with ClaimDraft, BeginPublish and edits, without acquiring a posting lease.
func (b *Book) RecordDraftTakeover(key PRKey, head string, ev AttemptEvent) error {
	b.writeMu.Lock()
	defer b.writeMu.Unlock()
	if !b.CanTakeOverDraft(ev.DraftID, key, head) {
		return store.ErrDraftBusy
	}
	return b.store.AppendAttempt(ev)
}
