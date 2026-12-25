package state

import "github.com/klarkxy/margo/internal/store"

// PublishedPR returns findings and posted drafts together, including reviews
// that only contributed reply receipts to an earlier thread.
func (b *Book) PublishedPR(k PRKey) PRDoc {
	b.mu.RLock()
	defer b.mu.RUnlock()
	doc := b.docs[k]
	if doc == nil || len(doc.Findings) == 0 {
		return PRDoc{Key: k}
	}
	out := PRDoc{
		Key:      k,
		Repo:     doc.Repo,
		Number:   doc.Number,
		Findings: cloneFindingEntries(doc.Findings),
	}
	for _, d := range doc.Drafts {
		if d.Status == store.DraftPosted && d.Posted != nil {
			out.Drafts = append(out.Drafts, cloneDraft(d))
		}
	}
	return out
}
