package followup

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

const prQuarantineThreshold = 5

var followupNow = time.Now

func prFailureBackoff(count int) time.Duration {
	switch {
	case count <= 1:
		return 10 * time.Minute
	case count == 2:
		return 30 * time.Minute
	case count == 3:
		return 2 * time.Hour
	case count == 4:
		return 6 * time.Hour
	default:
		return 24 * time.Hour
	}
}

func isPRLocalFailure(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, gh.ErrReadHeld) {
		return false
	}
	return gh.ReadErrorCode(err) != "rate_limited"
}

// The first reply ID identifies the request within a viewer's repository inbox.
// A trigger's text is evidence only. It never supplies review parameters.
type Recheck struct {
	// Execution may use fewer comments than the durable inbox snapshot.
	inboxKey                 *state.RecheckKey
	PendingFrom              int64 `json:",omitempty"`
	ID, RootID               int64
	PR                       state.PRKey
	FindingID, DraftID, Head string
	Triggers                 []Trigger
}

type Trigger = state.RecheckTrigger

func (q Recheck) Key() state.RecheckKey {
	if q.inboxKey != nil {
		return *q.inboxKey
	}
	key := state.RecheckKey{PendingFrom: q.PendingFrom, GroupID: q.ID, FindingID: q.FindingID, DraftID: q.DraftID, RootID: q.RootID, Head: q.Head}
	return key.WithTriggers(q.Triggers)
}

func DraftRequest(d store.Draft) Recheck {
	r := d.Reply
	return Recheck{ID: r.RequestID, RootID: r.RootID, PR: state.NewPRKey(d.Owner, d.Repo, d.Number), FindingID: r.FindingID, DraftID: r.OriginID, Head: d.HeadSHA, Triggers: r.Triggers}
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

func (q Recheck) withTrigger(t Trigger) Recheck {
	q.Triggers = append(slices.Clone(q.Triggers), t)
	return q
}

const mergeWindow = state.RecheckMergeWindow

func (b *Inbox) mergeGroup(thread Thread, head string, t Trigger) *Recheck {
	var group *Recheck
	for i := range b.Rechecks {
		q := &b.Rechecks[i]
		if thread.retryOnly() && q.PendingFrom != thread.closedGroup {
			continue
		}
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
	return group
}

func (b *Inbox) enqueue(thread Thread, head string, t Trigger) {
	if group := b.mergeGroup(thread, head, t); group != nil {
		group.Triggers = append(group.Triggers, t)
		return
	}
	b.Rechecks = append(b.Rechecks, Recheck{ID: t.CommentID, RootID: thread.RootID, PR: thread.PR, FindingID: thread.Finding.ID, DraftID: thread.DraftID, Head: head, Triggers: []Trigger{t}})
}

// Quarantined reports whether this PR has reached the quarantine threshold.
func (f PRFailure) Quarantined() bool {
	return f.Count >= prQuarantineThreshold
}

// QueueRechecks runs on Poll's single writer, including after 304 responses.
// A crash before the atomic checkpoint leaves the candidates available for retry.
func QueueRechecks(ctx context.Context, st *state.Store, book *state.Book, c *gh.Client, login, repo string, idx Index) error {
	return QueueRechecksAt(ctx, st, book, c, login, repo, idx, followupNow())
}

// QueueRechecksAt runs QueueRechecks with an explicit clock timestamp.
func QueueRechecksAt(ctx context.Context, st *state.Store, book *state.Book, c *gh.Client, login, repo string, idx Index, now time.Time) error {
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
		thread, ok := idx.lookupPending(r.PullComment)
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
	now = now.UTC()
	prKeys := make([]state.PRKey, 0, len(pending))
	activePRs := make(map[int]bool, len(pending))
	for k := range pending {
		prKeys = append(prKeys, k)
		activePRs[k.Number] = true
	}
	slices.SortFunc(prKeys, func(a, b state.PRKey) int { return cmp.Compare(a.Number, b.Number) })
	for prNum := range b.PRFailures {
		if !activePRs[prNum] {
			delete(b.PRFailures, prNum)
			dirty = true
		}
	}
	for _, k := range prKeys {
		rows := pending[k]
		if ctx.Err() != nil || c.ViewerID(login) != viewer {
			return context.Canceled
		}
		if fail, ok := b.PRFailures[k.Number]; ok && now.Before(fail.NextTryAt) {
			continue
		}
		pr, err := c.GetPR(ctx, k.Owner, k.Repo, k.Number)
		if err != nil {
			readErr = errors.Join(readErr, err)
			continue
		}
		if pr.State != "open" || !pr.Matches(k.Owner, k.Repo, k.Number) || pr.HeadSHA == "" {
			if _, ok := b.PRFailures[k.Number]; ok {
				delete(b.PRFailures, k.Number)
				dirty = true
			}
			continue
		}
		comments, err := c.ListPullComments(ctx, k.Owner, k.Repo, k.Number)
		if err != nil {
			if isPRLocalFailure(err) {
				if b.PRFailures == nil {
					b.PRFailures = make(map[int]PRFailure)
				}
				fail := b.PRFailures[k.Number]
				fail.Count++
				fail.Code = gh.ReadErrorCode(err)
				fail.LastAt = now
				fail.NextTryAt = now.Add(prFailureBackoff(fail.Count))
				b.PRFailures[k.Number] = fail
				dirty = true
				if fail.Count < prQuarantineThreshold {
					readErr = errors.Join(readErr, err)
				}
			} else {
				readErr = errors.Join(readErr, err)
			}
			continue
		}
		if _, ok := b.PRFailures[k.Number]; ok {
			delete(b.PRFailures, k.Number)
			dirty = true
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
			thread, ok := live.lookupPending(r)
			delete(b.Pending, row.ID)
			dirty = true
			if !ok || r.InReplyToID != row.InReplyToID || r.Body != row.Body || r.AuthorID != row.AuthorID || row.CreatedAt.Before(b.Enabled) {
				continue
			}
			reason, command := ParseRecheck(r.Body)
			if !command {
				continue
			}
			t := Trigger{CommentID: r.ID, AuthorID: r.AuthorID, UpdatedAt: row.UpdatedAt, Body: r.Body, Reason: reason}
			var group *Recheck
			var candidate Recheck
			if thread.retryOnly() {
				// The live PR determines authorization, but the pending reply belongs
				// to the exact group that closed this thread, even after a push.
				for i := range b.Rechecks {
					q := &b.Rechecks[i]
					if q.ID == thread.closedGroup && q.Head == thread.closedHead && q.PR == k && q.RootID == thread.RootID && q.DraftID == thread.DraftID && q.FindingID == thread.Finding.ID {
						group = q
						break
					}
				}
				if group == nil {
					continue
				}
				candidate = group.withTrigger(t)
				if _, ok := book.RecheckTarget(k, candidate.Key()); !ok {
					// Outside the closing group, batch only siblings from that same closure.
					group = b.mergeGroup(thread, thread.closedHead, t)
					if group != nil {
						candidate = group.withTrigger(t)
					} else {
						candidate = Recheck{ID: t.CommentID, PendingFrom: thread.closedGroup, PR: k, RootID: thread.RootID,
							DraftID: thread.DraftID, FindingID: thread.Finding.ID, Head: thread.closedHead, Triggers: []Trigger{t}}
					}
					if _, eligible := book.RecheckTarget(k, candidate.Key()); !eligible {
						continue
					}
				}
			}
			allowed, err := c.CanRecheck(ctx, pr, r)
			if err != nil {
				b.Pending[row.ID] = []gh.ReplyComment{row}
				readErr = errors.Join(readErr, err)
				continue
			}
			if allowed {
				if thread.retryOnly() && group == nil {
					b.Rechecks = append(b.Rechecks, candidate)
				} else if group != nil {
					group.Triggers = append(group.Triggers, t)
				} else {
					b.enqueue(thread, pr.HeadSHA, t)
				}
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
