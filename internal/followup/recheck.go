package followup

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/state"
)

// The first reply ID identifies the request within a viewer's repository inbox.
// A trigger's text is evidence only. It never supplies review parameters.
type Recheck struct {
	ID, RootID               int64
	PR                       state.PRKey
	FindingID, DraftID, Head string
	Triggers                 []Trigger
}

type Trigger struct {
	CommentID, AuthorID int64
	UpdatedAt           time.Time
	Body, Reason        string
}

func (q Recheck) Key() state.RecheckKey {
	key := state.RecheckKey{FindingID: q.FindingID, DraftID: q.DraftID, RootID: q.RootID, Head: q.Head}
	for i, t := range q.Triggers {
		v := state.RecheckKey{CommentID: t.CommentID, UpdatedAt: t.UpdatedAt.UTC()}
		if i == 0 || v.CompareVersion(key) > 0 {
			key.CommentID, key.UpdatedAt = v.CommentID, v.UpdatedAt
		}
	}
	return key
}

func (b Inbox) Request(commentID int64) (Recheck, bool) {
	for _, q := range b.Rechecks {
		for _, t := range q.Triggers {
			if t.CommentID == commentID {
				return q, true
			}
		}
	}
	return Recheck{}, false
}

const mergeWindow = 5 * time.Minute

func (b *Inbox) enqueue(thread Thread, head string, t Trigger) {
	var group *Recheck
	for i := range b.Rechecks {
		q := &b.Rechecks[i]
		if len(q.Triggers) == 0 || q.RootID != thread.RootID || q.PR != thread.PR || q.Head != head || q.DraftID != thread.DraftID || q.FindingID != thread.Finding.ID {
			continue
		}
		if slices.ContainsFunc(q.Triggers, func(old Trigger) bool { return t.UpdatedAt.Sub(old.UpdatedAt).Abs() >= mergeWindow }) {
			continue
		}
		if group == nil || q.Key().CompareVersion(group.Key()) > 0 {
			group = q
		}
	}
	if group != nil {
		group.Triggers = append(group.Triggers, t)
		return
	}
	b.Rechecks = append(b.Rechecks, Recheck{ID: t.CommentID, RootID: thread.RootID, PR: thread.PR, FindingID: thread.Finding.ID, DraftID: thread.DraftID, Head: head, Triggers: []Trigger{t}})
}

// QueueRechecks runs on Poll's single writer, including after 304 responses.
// A crash before the atomic checkpoint leaves the candidates available for retry.
func QueueRechecks(ctx context.Context, st *state.Store, book *state.Book, c *gh.Client, login, repo string, idx Index) error {
	viewer := c.ViewerID(login)
	if viewer <= 0 {
		return context.Canceled
	}
	b, err := LoadInbox(st, c.BaseURL, viewer, repo)
	if err != nil {
		return err
	}
	pending := map[state.PRKey][]gh.ReplyComment{}
	dirty := false
	for id, versions := range b.Pending {
		if len(versions) == 0 {
			continue
		}
		r := versions[len(versions)-1]
		thread, ok := idx.Lookup(r.PullComment)
		if !ok || thread.PublisherID != viewer || thread.PR.FullName() != repo || thread.PR.Number != r.Number || r.ID != id {
			continue
		}
		_, seen := b.Request(id)
		if !seen && !strings.Contains(r.Body, recheckCommand) {
			continue
		}
		if seen {
			delete(b.Pending, id)
			dirty = true
			continue
		}
		pending[thread.PR] = append(pending[thread.PR], r)
	}
	var readErr error
	ctx = gh.WithReadClass(ctx, gh.ReadFollowup)
	for k, rows := range pending {
		if ctx.Err() != nil || c.ViewerID(login) != viewer {
			return context.Canceled
		}
		pr, err := c.GetPR(ctx, k.Owner, k.Repo, k.Number)
		if err != nil {
			readErr = errors.Join(readErr, err)
			continue
		}
		if pr.State != "open" || !pr.Matches(k.Owner, k.Repo, k.Number) || pr.HeadSHA == "" {
			continue
		}
		comments, err := c.ListPullComments(ctx, k.Owner, k.Repo, k.Number)
		if err != nil {
			readErr = errors.Join(readErr, err)
			continue
		}
		live := Build(book.PublishedPR(k), Snapshot{PR: pr, Monitored: true, ViewerID: viewer, Comments: comments})
		current := make(map[int64]gh.PullComment, len(comments))
		for _, r := range comments {
			current[r.ID] = r
		}
		slices.SortFunc(rows, func(a, b gh.ReplyComment) int {
			return (state.RecheckKey{UpdatedAt: a.UpdatedAt, CommentID: a.ID}).CompareVersion(state.RecheckKey{UpdatedAt: b.UpdatedAt, CommentID: b.ID})
		})
		// Offset pagination can skip a live row after an earlier deletion. Share
		// one probe per missing ID and retry from a fresh PR snapshot next poll.
		deleted := make(map[int64]bool)
		for _, row := range rows {
			incomplete := false
			for _, id := range []int64{row.InReplyToID, row.ID} {
				if _, present := current[id]; present {
					continue
				}
				incomplete = true
				if _, checked := deleted[id]; !checked {
					gone, err := c.PullCommentDeleted(ctx, k.FullName(), id)
					deleted[id] = gone
					if err != nil {
						readErr = errors.Join(readErr, err)
					}
				}
				if deleted[id] {
					delete(b.Pending, row.ID)
					dirty = true
					break
				}
			}
			if incomplete {
				continue
			}
			r := current[row.ID]
			thread, ok := live.Lookup(r)
			delete(b.Pending, row.ID)
			dirty = true
			if !ok || r.InReplyToID != row.InReplyToID || r.Body != row.Body || r.AuthorID != row.AuthorID || row.CreatedAt.Before(b.Enabled) {
				continue
			}
			reason, command := ParseRecheck(r.Body)
			if !command {
				continue
			}
			allowed, err := c.CanRecheck(ctx, pr, r)
			if err != nil {
				b.Pending[row.ID] = []gh.ReplyComment{row}
				readErr = errors.Join(readErr, err)
				continue
			}
			if allowed {
				b.enqueue(thread, pr.HeadSHA, Trigger{CommentID: r.ID, AuthorID: r.AuthorID, UpdatedAt: row.UpdatedAt, Body: r.Body, Reason: reason})
			}
		}
	}
	if !dirty {
		return readErr
	}
	data, err := json.Marshal(b)
	if err != nil {
		return err
	}
	if ctx.Err() != nil || c.ViewerID(login) != viewer {
		return context.Canceled
	}
	return errors.Join(readErr, st.WriteFileAtomic(inboxName(c.BaseURL, viewer, repo), data))
}
