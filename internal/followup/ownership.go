// Package followup identifies replies to locally published inline findings.
package followup

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/sink"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

// Snapshot is scoped to one PR. Rebuild it on account, monitoring or PR changes.
// Comments must be the complete current PR list, including roots.
type Snapshot struct {
	PR            gh.PR
	Monitored     bool
	ViewerID      int64
	Comments      []gh.PullComment
	ClosedThreads map[int64]bool
	Ignored       map[string]bool
}

type Thread struct {
	closedGroup                   int64
	closedHead                    string
	PR                            state.PRKey
	PublisherID, ReviewID, RootID int64
	DraftID                       string
	PostedAt                      time.Time
	Finding                       finding.Finding
	TechnicalStatus               string
	DiscussionClosed              bool
}

type Index struct {
	roots    map[int64]Thread
	receipts map[int64]int64
	Skipped  map[string]string // finding ID or reply:<ID> to diagnostic
}

func (t Thread) retryOnly() bool {
	return t.TechnicalStatus == store.PRFindingResolved || t.TechnicalStatus == store.PRFindingRebutted
}

func (i Index) HasRoots() bool {
	return len(i.roots) > 0
}

func (i Index) Lookup(reply gh.PullComment) (Thread, bool) {
	t, ok := i.lookupPending(reply)
	if t.retryOnly() {
		return Thread{}, false
	}
	return t, ok
}

func (i Index) lookupPending(reply gh.PullComment) (Thread, bool) {
	t, ok := i.roots[reply.InReplyToID]
	if !ok || reply.ID <= 0 || reply.ID == t.RootID || i.receipts[reply.ID] == t.RootID || sink.IsResolvedReply(reply.Body) {
		return Thread{}, false
	}
	return t, true
}

type origin struct {
	review  int64
	finding string
}

// Build joins one local PR document with an already fetched snapshot. Legacy
// evidence is reconstructed in memory so a deletion cannot outlive the snapshot.
func Build(doc state.PRDoc, s Snapshot) Index {
	idx := Index{roots: map[int64]Thread{}, receipts: map[int64]int64{}, Skipped: map[string]string{}}
	k := doc.Key
	if !s.Monitored || s.PR.State != "open" || !s.PR.Matches(k.Owner, k.Repo, k.Number) || s.ViewerID <= 0 {
		for _, row := range doc.Findings {
			idx.Skipped[row.Finding.ID] = "inactive PR or unknown viewer"
		}
		return idx
	}
	byRoot := map[int64][]gh.PullComment{}
	roots := map[int64]gh.PullComment{}
	candidates := map[origin]int64{}
	for _, c := range s.Comments {
		if c.InReplyToID > 0 && sink.IsResolvedReply(c.Body) {
			byRoot[c.InReplyToID] = append(byRoot[c.InReplyToID], c)
		}
		if c.InReplyToID != 0 || c.ID <= 0 || c.ReviewID <= 0 {
			continue
		}
		roots[c.ID] = c
		if id, ok := sink.ParseFindingMetadata(c.Body); ok {
			key := origin{c.ReviewID, id}
			if prev := candidates[key]; prev != 0 && prev != c.ID {
				candidates[key] = -1
			} else {
				candidates[key] = c.ID
			}
		}
	}
	drafts := map[string]store.Draft{}
	originals := map[origin]finding.Finding{}
	for _, d := range doc.Drafts {
		p := d.Posted
		if d.ID == "" || d.Status != store.DraftPosted || p == nil || state.NewPRKey(d.Owner, d.Repo, d.Number) != k {
			continue
		}
		for id, root := range p.ReplyIDs {
			idx.receipts[id] = root
		}
		if len(p.ReplyIDs) == 0 && (p.PublisherID == 0 || p.PublisherID == s.ViewerID) {
			for _, r := range p.Rechecks {
				root := p.RecheckCommentIDs[r.ID]
				if root <= 0 || r.Status != finding.RecheckResolved {
					continue
				}
				body := sink.ResolvedReply(d.Language, r.ID, d.HeadSHA, r.Note)
				if id, _ := sink.MatchResolution(byRoot[root], root, s.ViewerID, body, p.PublishID); id > 0 {
					idx.receipts[id] = root
				}
			}
		}
		if d.Reply != nil || p.ReviewID <= 0 {
			continue
		}
		drafts[d.ID] = d
		reviewIDs := postedReviewIDs(p)
		for _, f := range d.Findings {
			if !slices.Contains(p.Dropped, f.ID) && sink.InlineFinding(d, f) {
				for _, rid := range reviewIDs {
					originals[origin{rid, f.ID}] = f
				}
			}
		}
	}
	for root, comments := range byRoot {
		for _, c := range comments {
			if c.ID <= 0 || idx.receipts[c.ID] != root {
				idx.Skipped[fmt.Sprintf("reply:%d", c.ID)] = "unverified or ambiguous resolution reply"
			}
		}
	}
	for _, row := range doc.Findings {
		id := row.Finding.ID
		d, ok := drafts[row.PostedDraftID]
		switch {
		case s.Ignored[id] || row.Status == store.PRFindingDismissed:
			idx.Skipped[id] = "locally ignored"
		case row.Status != store.PRFindingOpen && row.Status != store.PRFindingUnclear && !row.ClosedByRecheck():
			idx.Skipped[id] = "technical status ineligible"
		case !ok || id == "" || !strings.EqualFold(row.Repo, k.FullName()) || row.Number != k.Number:
			idx.Skipped[id] = "missing local publication"
		default:
			p := d.Posted
			reviewIDs := postedReviewIDs(p)
			f, inline := originals[origin{p.ReviewID, id}]
			root := row.CommentID
			saved := p.RootCommentIDs[id]
			if root == 0 {
				root = saved
			}
			if root == 0 {
				root = uniqueCandidateRoot(candidates, reviewIDs, id)
			}
			c := roots[root]
			switch {
			case !inline:
				idx.Skipped[id] = "no published inline finding"
			case root <= 0 || c.ID <= 0:
				idx.Skipped[id] = "missing or ambiguous root"
			case !slices.Contains(reviewIDs, c.ReviewID) || (saved != 0 && saved != root) || (saved == 0 && candidates[origin{c.ReviewID, id}] != root):
				idx.Skipped[id] = "publication mismatch"
			case c.AuthorID != s.ViewerID || (p.PublisherID != 0 && p.PublisherID != c.AuthorID):
				idx.Skipped[id] = "publisher mismatch"
			default:
				thread := Thread{PR: k, PublisherID: c.AuthorID, ReviewID: c.ReviewID, RootID: root, DraftID: d.ID, Finding: f, TechnicalStatus: row.Status, DiscussionClosed: s.ClosedThreads[root]}
				if row.ClosedByRecheck() {
					thread.closedGroup = row.Recheck.Applied.GroupID
					thread.closedHead = row.Recheck.Applied.Head
				}
				idx.roots[root] = thread
			}
		}
	}
	return idx
}

func postedReviewIDs(p *store.PostRecord) []int64 {
	if p == nil {
		return nil
	}
	var ids []int64
	for _, rid := range p.ReviewIDs {
		if rid > 0 && !slices.Contains(ids, rid) {
			ids = append(ids, rid)
		}
	}
	if p.ReviewID > 0 && !slices.Contains(ids, p.ReviewID) {
		ids = append(ids, p.ReviewID)
	}
	return ids
}

func uniqueCandidateRoot(candidates map[origin]int64, reviewIDs []int64, findingID string) int64 {
	var found int64
	for _, rid := range reviewIDs {
		cid := candidates[origin{rid, findingID}]
		if cid == 0 {
			continue
		}
		if cid < 0 || (found != 0 && found != cid) {
			return -1
		}
		found = cid
	}
	return found
}
