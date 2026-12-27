package runner

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/followup"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/sink"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

type targetLedger interface {
	RecheckTarget(state.PRKey, state.RecheckKey) (state.FindingEntry, bool)
}

func recheckTarget(ledger Ledger, rows []store.PRFinding, req PRRequest) (store.PRFinding, string, error) {
	q := req.Target
	key := state.NewPRKey(req.Owner, req.Repo, req.Number)
	if q.PR != key || q.RootID <= 0 || q.DraftID == "" || q.FindingID == "" || len(q.Triggers) == 0 {
		return store.PRFinding{}, "", refusedErrorf("invalid recheck target")
	}
	d, err := ledger.LoadDraft(q.DraftID)
	if err != nil {
		return store.PRFinding{}, "", err
	}
	if d.Status != store.DraftPosted || d.Posted == nil || d.HeadSHA == "" || state.NewPRKey(d.Owner, d.Repo, d.Number) != key {
		return store.PRFinding{}, "", refusedErrorf("missing published recheck origin")
	}
	root := d.Posted.RootCommentIDs[q.FindingID]
	for _, row := range rows {
		if row.Finding.ID != q.FindingID || row.PostedDraftID != q.DraftID {
			continue
		}
		if row.Status != store.PRFindingOpen && row.Status != store.PRFindingUnclear {
			book, ok := ledger.(targetLedger)
			if !ok {
				continue
			}
			if _, eligible := book.RecheckTarget(key, q.Key()); !eligible {
				continue
			}
		}
		if (root != 0 && root != q.RootID) || (row.CommentID != 0 && row.CommentID != q.RootID) {
			break
		}
		for _, f := range d.Findings {
			if f.ID == q.FindingID {
				row.Finding, row.CommentID = f, q.RootID
				return row, d.HeadSHA, nil
			}
		}
	}
	return store.PRFinding{}, "", refusedErrorf("recheck target is no longer eligible")
}

func commentLink(req PRRequest, url string, id int64) string {
	if url == "" {
		url = fmt.Sprintf("https://github.com/%s/%s/pull/%d", req.Owner, req.Repo, req.Number)
	}
	return fmt.Sprintf("%s#discussion_r%d", url, id)
}

func threadPrior(req PRRequest, url string, row store.PRFinding, comments []gh.PullComment) (source.PriorFinding, bool) {
	prior := source.PriorFinding{Finding: row.Finding}
	triggers := make(map[int64]bool)
	for _, q := range req.Pending {
		if q.PR != state.NewPRKey(req.Owner, req.Repo, req.Number) || q.FindingID != row.Finding.ID || q.DraftID != row.PostedDraftID || (row.CommentID != 0 && q.RootID != row.CommentID) {
			continue
		}
		row.CommentID = q.RootID
		for _, trigger := range q.Triggers {
			if triggers[trigger.CommentID] {
				continue
			}
			triggers[trigger.CommentID] = true
			prior.Replies = append(prior.Replies, source.ThreadReply{
				Author: fmt.Sprintf("Recheck request by user %d", trigger.AuthorID),
				Body:   fmt.Sprintf("%s\nReason: %s\n%s", commentLink(req, url, trigger.CommentID), trigger.Reason, trigger.Body),
			})
		}
	}
	if row.CommentID == 0 {
		return prior, false
	}
	var replies []gh.PullComment
	for _, c := range comments {
		if c.InReplyToID == row.CommentID && !req.ExcludedReplies[c.ID] && !triggers[c.ID] && !sink.IsResolvedReply(c.Body) {
			replies = append(replies, c)
		}
	}
	slices.SortStableFunc(replies, func(a, b gh.PullComment) int { return a.CreatedAt.Compare(b.CreatedAt) })
	if req.Target == nil && len(replies) > 5 {
		replies = replies[len(replies)-5:]
	}
	for _, c := range replies {
		var legacy string
		if req.Target == nil {
			// v7 clipped the original body. The model now receives an LF
			// excerpt with a stable rune budget across GitHub editors.
			legacy = replyExcerpt(c.Body)
			c.Body = replyExcerpt(gh.NormalizeText(c.Body))
			if c.Body == legacy {
				legacy = ""
			}
		}
		if c.ID > 0 {
			c.Author += " " + commentLink(req, url, c.ID)
		}
		prior.Replies = append(prior.Replies, source.ThreadReply{Author: c.Author, Body: c.Body, LegacyBody: legacy})
	}
	return prior, len(triggers) > 0
}

func replyExcerpt(body string) string {
	if runes := []rune(body); len(runes) > 2000 {
		return string(runes[:2000]) + "\n\n[reply truncated]"
	}
	return body
}

func linkResolvedHistory(found []finding.Finding, rows []store.PRFinding, req PRRequest, url string) {
	for i, f := range found {
		for _, row := range rows {
			if row.Status == store.PRFindingResolved && row.CommentID > 0 && finding.BaseID(f.ID) == finding.BaseID(row.Finding.ID) {
				link := commentLink(req, url, row.CommentID)
				if !strings.Contains(f.Scenario, link) {
					found[i].Scenario += "\n\n" + link
				}
				break
			}
		}
	}
}

// A closed finding can join a push only through a ledger-approved extension.
// Keep the accepted requests alongside their originals so rejected evidence
// cannot leak into another request for the same finding.
func pushRecheckRows(ledger Ledger, rows, regular []store.PRFinding, req PRRequest) ([]store.PRFinding, []followup.Recheck, error) {
	if len(req.Pending) == 0 {
		return regular, nil, nil
	}
	byID := make(map[string]store.PRFinding, len(rows))
	for _, row := range rows {
		byID[row.Finding.ID] = row
	}
	selected := slices.Clone(regular)
	added := make(map[string]bool)
	var accepted []followup.Recheck
	for _, q := range req.Pending {
		row, ok := byID[q.FindingID]
		if !ok || row.PostedDraftID != q.DraftID {
			continue
		}
		switch row.Status {
		case store.PRFindingOpen, store.PRFindingUnclear:
			accepted = append(accepted, q)
		case store.PRFindingResolved, store.PRFindingRebutted:
			target := req
			target.Target = &q
			original, _, err := recheckTarget(ledger, []store.PRFinding{row}, target)
			if errors.Is(err, ErrRefused) {
				continue
			}
			if err != nil {
				return nil, nil, err
			}
			if !added[q.FindingID] {
				selected = append(selected, original)
				added[q.FindingID] = true
			}
			accepted = append(accepted, q)
		}
	}
	return selected, accepted, nil
}
