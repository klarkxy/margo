package followup

import (
	"maps"
	"slices"
	"strings"

	"github.com/klarkxy/margo/internal/sink"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

// Registered groups local candidates by repository. Build still verifies
// ownership and live thread state against the current PR before acting.
func Registered(book *state.Book, viewerID int64, active func(state.PRKey) bool) map[string]Index {
	byRepo := make(map[string]Index)
	if book == nil || viewerID <= 0 || active == nil {
		return byRepo
	}
	for _, k := range book.Keys() {
		if !active(k) {
			continue
		}
		doc := book.PublishedPR(k)
		repo := k.FullName()
		idx := byRepo[repo]
		if idx.roots == nil {
			idx = Index{roots: make(map[int64]Thread), receipts: make(map[int64]int64)}
		}
		rows := make(map[string]state.FindingEntry)
		for _, row := range doc.Findings {
			if (row.Status == store.PRFindingOpen || row.Status == store.PRFindingUnclear || row.ClosedByRecheck()) && row.Number == k.Number && strings.EqualFold(row.Repo, repo) {
				rows[row.Finding.ID] = row
			}
		}
		for _, d := range doc.Drafts {
			p := d.Posted
			if d.ID == "" || state.NewPRKey(d.Owner, d.Repo, d.Number) != k {
				continue
			}
			maps.Copy(idx.receipts, p.ReplyIDs)
			if d.Reply != nil || p.ReviewID <= 0 || p.PublisherID != viewerID {
				continue
			}
			for _, f := range d.Findings {
				row := rows[f.ID]
				root := p.RootCommentIDs[f.ID]
				if f.ID == "" || row.PostedDraftID != d.ID || root <= 0 || (row.CommentID != 0 && row.CommentID != root) {
					continue
				}
				if slices.Contains(p.Dropped, f.ID) || !sink.InlineFinding(d, f) {
					continue
				}
				idx.roots[root] = Thread{PR: k, PublisherID: viewerID, ReviewID: p.ReviewID, RootID: root, DraftID: d.ID, PostedAt: p.PostedAt, Finding: f, TechnicalStatus: row.Status}
			}
		}
		if len(idx.roots) > 0 {
			byRepo[repo] = idx
		}
	}
	return byRepo
}
