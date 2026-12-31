package followup

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

const (
	prQuarantineThreshold       = 5
	defaultRecheckPRConcurrency = 4
)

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
	return QueueRechecksAtWithCommit(ctx, st, book, c, login, repo, idx, now, nil)
}

func cloneRechecksForPR(src []Recheck, k state.PRKey) []Recheck {
	var out []Recheck
	for _, q := range src {
		if q.PR != k {
			continue
		}
		q.Triggers = slices.Clone(q.Triggers)
		out = append(out, q)
	}
	return out
}

func findRetryTarget(b *Inbox, book *state.Book, k state.PRKey, thread Thread, t Trigger) (*Recheck, Recheck, bool) {
	var group *Recheck
	for i := range b.Rechecks {
		q := &b.Rechecks[i]
		if q.ID == thread.closedGroup && q.Head == thread.closedHead && q.PR == k && q.RootID == thread.RootID && q.DraftID == thread.DraftID && q.FindingID == thread.Finding.ID {
			group = q
			break
		}
	}
	if group == nil {
		return nil, Recheck{}, false
	}
	candidate := group.withTrigger(t)
	if _, ok := book.RecheckTarget(k, candidate.Key()); ok {
		return group, candidate, true
	}
	// Outside the closing group, batch only siblings from that same closure.
	group = b.mergeGroup(thread, thread.closedHead, t)
	if group != nil {
		candidate = group.withTrigger(t)
	} else {
		candidate = Recheck{ID: t.CommentID, PendingFrom: thread.closedGroup, PR: k, RootID: thread.RootID,
			DraftID: thread.DraftID, FindingID: thread.Finding.ID, Head: thread.closedHead, Triggers: []Trigger{t}}
	}
	if _, eligible := book.RecheckTarget(k, candidate.Key()); !eligible {
		return nil, Recheck{}, false
	}
	return group, candidate, true
}

// QueueOptions configures local commit hooks and concurrency for QueueRechecksWithOptions.
type QueueOptions struct {
	Commit         func(func() error) error
	HeadSeq        func() uint64
	ResolveHead    func(k state.PRKey, fetchedHead string, beforeSeq uint64) string
	MaxConcurrency int
}

// PendingCommandFindings returns finding IDs on k that already have a
// discovered /margo recheck command in the durable inbox awaiting
// authorization (not yet moved into b.Rechecks). Quarantined PRs are ignored.
func PendingCommandFindings(st *state.Store, book *state.Book, host string, viewer int64, k state.PRKey) map[string]bool {
	if st == nil || book == nil || viewer <= 0 {
		return nil
	}
	repo := k.FullName()
	b, err := LoadInbox(st, host, viewer, repo)
	if err != nil || len(b.Pending) == 0 {
		return nil
	}
	if fail, ok := b.PRFailures[k.Number]; ok && fail.Quarantined() {
		return nil
	}
	idx := Registered(book, viewer, func(pk state.PRKey) bool { return pk == k })[repo]
	if len(idx.roots) == 0 {
		return nil
	}
	var out map[string]bool
	for id, versions := range b.Pending {
		if len(versions) == 0 {
			continue
		}
		r := versions[len(versions)-1]
		if r.ID != id || r.Number != k.Number || r.CreatedAt.Before(b.Enabled) {
			continue
		}
		if _, seen := b.Request(id); seen {
			continue
		}
		thread, ok := idx.lookupPending(r.PullComment)
		if !ok || thread.PublisherID != viewer || thread.PR != k {
			continue
		}
		if _, cmd := ParseRecheck(r.Body); !cmd {
			continue
		}
		if out == nil {
			out = make(map[string]bool)
		}
		out[thread.Finding.ID] = true
	}
	return out
}

// QueueRechecksAtWithCommit runs all GitHub network reads outside commit, then
// executes local book reconciliation and atomic inbox persistence inside commit.
// When commit is nil, the local commit runs directly.
func QueueRechecksAtWithCommit(ctx context.Context, st *state.Store, book *state.Book, c *gh.Client, login, repo string, idx Index, now time.Time, commit func(func() error) error) error {
	return QueueRechecksWithOptions(ctx, st, book, c, login, repo, idx, now, QueueOptions{Commit: commit})
}

// QueueRechecksWithOptions runs all GitHub network reads outside opts.Commit,
// then executes local book reconciliation and atomic inbox persistence inside
// opts.Commit. When opts.ResolveHead is non-nil, it can advance a stale fetched
// PR head to a newer head whose whole-PR review started or completed during
// network authorization.
func QueueRechecksWithOptions(ctx context.Context, st *state.Store, book *state.Book, c *gh.Client, login, repo string, idx Index, now time.Time, opts QueueOptions) error {
	viewer := c.ViewerID(login)
	if viewer <= 0 {
		return context.Canceled
	}
	b, err := LoadInbox(st, c.BaseURL, viewer, repo)
	if err != nil {
		return err
	}
	pending := map[state.PRKey][]gh.ReplyComment{}
	var seenIDs []int64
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
			seenIDs = append(seenIDs, id)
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
	var pruneFailures []int
	for prNum := range b.PRFailures {
		if !activePRs[prNum] {
			pruneFailures = append(pruneFailures, prNum)
		}
	}

	type rowAuth struct {
		checked bool
		allowed bool
		err     bool
	}
	type fetchedPR struct {
		key              state.PRKey
		beforeSeq        uint64
		clearFailure     bool
		failure          *PRFailure
		pr               gh.PR
		comments         []gh.PullComment
		current          map[int64]gh.PullComment
		rows             []gh.ReplyComment
		incomplete       map[int64]bool
		deleteIncomplete map[int64]bool
		auths            map[int64]rowAuth
	}

	type prFetchResult struct {
		ok      bool
		fetched fetchedPR
		readErr error
	}
	type prJob struct {
		idx int
		key state.PRKey
	}

	var authCache recheckAuthCache
	fetchPR := func(k state.PRKey) prFetchResult {
		rows := pending[k]
		var beforeSeq uint64
		if opts.HeadSeq != nil {
			beforeSeq = opts.HeadSeq()
		}
		pr, err := c.GetPR(ctx, k.Owner, k.Repo, k.Number)
		if err != nil {
			return prFetchResult{readErr: err}
		}
		if pr.State != "open" || !pr.Matches(k.Owner, k.Repo, k.Number) || pr.HeadSHA == "" {
			if _, ok := b.PRFailures[k.Number]; ok {
				return prFetchResult{ok: true, fetched: fetchedPR{key: k, clearFailure: true}}
			}
			return prFetchResult{}
		}
		comments, err := c.ListPullComments(ctx, k.Owner, k.Repo, k.Number)
		if err != nil {
			if isPRLocalFailure(err) {
				fail := b.PRFailures[k.Number]
				fail.Count++
				fail.Code = gh.ReadErrorCode(err)
				fail.LastAt = now
				fail.NextTryAt = now.Add(prFailureBackoff(fail.Count))
				res := prFetchResult{ok: true, fetched: fetchedPR{key: k, failure: &fail}}
				if fail.Count < prQuarantineThreshold {
					res.readErr = err
				}
				return res
			}
			return prFetchResult{readErr: err}
		}
		live := Build(book.PublishedPR(k), Snapshot{PR: pr, Monitored: true, ViewerID: viewer, Comments: comments})
		current := make(map[int64]gh.PullComment, len(comments))
		for _, r := range comments {
			current[r.ID] = r
		}
		slices.SortFunc(rows, func(a, b gh.ReplyComment) int {
			return (state.RecheckKey{UpdatedAt: a.UpdatedAt, CommentID: a.ID}).CompareVersion(state.RecheckKey{UpdatedAt: b.UpdatedAt, CommentID: b.ID})
		})
		f := fetchedPR{
			key:              k,
			beforeSeq:        beforeSeq,
			clearFailure:     true,
			pr:               pr,
			comments:         comments,
			current:          current,
			rows:             rows,
			incomplete:       make(map[int64]bool),
			deleteIncomplete: make(map[int64]bool),
			auths:            make(map[int64]rowAuth),
		}
		var localReadErr error
		prSim := Inbox{Rechecks: cloneRechecksForPR(b.Rechecks, k)}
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
						localReadErr = errors.Join(localReadErr, err)
					}
				}
				if deleted[id] {
					f.deleteIncomplete[row.ID] = true
					break
				}
			}
			if incomplete {
				f.incomplete[row.ID] = true
				continue
			}
			r := current[row.ID]
			thread, ok := live.lookupPending(r)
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
				var eligible bool
				group, candidate, eligible = findRetryTarget(&prSim, book, k, thread, t)
				if !eligible {
					continue
				}
			}
			allowed, err := authCache.canRecheck(ctx, c, pr, r)
			if err != nil {
				f.auths[row.ID] = rowAuth{err: true}
				localReadErr = errors.Join(localReadErr, err)
				continue
			}
			f.auths[row.ID] = rowAuth{checked: true, allowed: allowed}
			if allowed {
				if thread.retryOnly() && group == nil {
					prSim.Rechecks = append(prSim.Rechecks, candidate)
				} else if group != nil {
					group.Triggers = append(group.Triggers, t)
				} else {
					prSim.enqueue(thread, pr.HeadSHA, t)
				}
			}
		}
		return prFetchResult{ok: true, fetched: f, readErr: localReadErr}
	}

	results := make([]prFetchResult, len(prKeys))
	if len(prKeys) > 0 {
		if ctx.Err() != nil || c.ViewerID(login) != viewer {
			return context.Canceled
		}
		jobs := make([]prJob, 0, len(prKeys))
		for i, k := range prKeys {
			if fail, ok := b.PRFailures[k.Number]; ok && now.Before(fail.NextTryAt) {
				continue
			}
			jobs = append(jobs, prJob{idx: i, key: k})
		}
		maxConcurrency := opts.MaxConcurrency
		if maxConcurrency <= 0 {
			maxConcurrency = defaultRecheckPRConcurrency
		}
		workerCount := min(maxConcurrency, len(jobs))
		if workerCount == 1 {
			for _, job := range jobs {
				if ctx.Err() != nil || c.ViewerID(login) != viewer {
					return context.Canceled
				}
				if c.ReadBlockedUntil("core").After(now) {
					break
				}
				results[job.idx] = fetchPR(job.key)
			}
		} else if workerCount > 1 {
			var nextIdx atomic.Int64
			var aborted atomic.Bool
			var wg sync.WaitGroup
			for range workerCount {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for {
						if ctx.Err() != nil || c.ViewerID(login) != viewer {
							aborted.Store(true)
							return
						}
						if c.ReadBlockedUntil("core").After(now) {
							return
						}
						j := int(nextIdx.Add(1) - 1)
						if j >= len(jobs) {
							return
						}
						job := jobs[j]
						results[job.idx] = fetchPR(job.key)
					}
				}()
			}
			wg.Wait()
			if aborted.Load() || ctx.Err() != nil || c.ViewerID(login) != viewer {
				return context.Canceled
			}
		}
	}

	var fetched []fetchedPR
	for i := range results {
		if results[i].readErr != nil {
			readErr = errors.Join(readErr, results[i].readErr)
		}
		if results[i].ok {
			fetched = append(fetched, results[i].fetched)
		}
	}
	if len(seenIDs) == 0 && len(pruneFailures) == 0 && len(fetched) == 0 {
		return readErr
	}
	apply := func() error {
		if ctx.Err() != nil || c.ViewerID(login) != viewer {
			return context.Canceled
		}
		dirty := false
		for _, id := range seenIDs {
			delete(b.Pending, id)
			dirty = true
		}
		for _, prNum := range pruneFailures {
			delete(b.PRFailures, prNum)
			dirty = true
		}
		for _, f := range fetched {
			if f.failure != nil {
				if b.PRFailures == nil {
					b.PRFailures = make(map[int]PRFailure)
				}
				b.PRFailures[f.key.Number] = *f.failure
				dirty = true
				continue
			}
			if f.clearFailure {
				if _, ok := b.PRFailures[f.key.Number]; ok {
					delete(b.PRFailures, f.key.Number)
					dirty = true
				}
			}
			if len(f.rows) == 0 {
				continue
			}
			// Re-evaluate against fresh local book state inside the commit phase.
			live := Build(book.PublishedPR(f.key), Snapshot{PR: f.pr, Monitored: true, ViewerID: viewer, Comments: f.comments})
			head := f.pr.HeadSHA
			if opts.ResolveHead != nil {
				if resolved := opts.ResolveHead(f.key, head, f.beforeSeq); resolved != "" {
					head = resolved
				}
			}
			var rejectedFindings map[string]bool
			for _, row := range f.rows {
				if f.incomplete[row.ID] {
					if f.deleteIncomplete[row.ID] {
						delete(b.Pending, row.ID)
						dirty = true
					}
					continue
				}
				r := f.current[row.ID]
				thread, ok := live.lookupPending(r)
				delete(b.Pending, row.ID)
				dirty = true
				if !ok || r.InReplyToID != row.InReplyToID || r.Body != row.Body || r.AuthorID != row.AuthorID || row.CreatedAt.Before(b.Enabled) {
					if ok && !thread.retryOnly() {
						if rejectedFindings == nil {
							rejectedFindings = make(map[string]bool)
						}
						rejectedFindings[thread.Finding.ID] = true
					}
					continue
				}
				reason, command := ParseRecheck(r.Body)
				if !command {
					if !thread.retryOnly() {
						if rejectedFindings == nil {
							rejectedFindings = make(map[string]bool)
						}
						rejectedFindings[thread.Finding.ID] = true
					}
					continue
				}
				t := Trigger{CommentID: r.ID, AuthorID: r.AuthorID, UpdatedAt: row.UpdatedAt, Body: r.Body, Reason: reason}
				var group *Recheck
				var candidate Recheck
				if thread.retryOnly() {
					var eligible bool
					group, candidate, eligible = findRetryTarget(&b, book, f.key, thread, t)
					if !eligible {
						continue
					}
				}
				auth := f.auths[row.ID]
				if auth.err || !auth.checked {
					b.Pending[row.ID] = []gh.ReplyComment{row}
					continue
				}
				if auth.allowed {
					if thread.retryOnly() && group == nil {
						b.Rechecks = append(b.Rechecks, candidate)
					} else if group != nil {
						group.Triggers = append(group.Triggers, t)
					} else {
						b.enqueue(thread, head, t)
					}
				} else if !thread.retryOnly() {
					if rejectedFindings == nil {
						rejectedFindings = make(map[string]bool)
					}
					rejectedFindings[thread.Finding.ID] = true
				}
			}
			// If an unverified command was rejected after a push review already
			// ran on head without consuming an earlier authorized open-finding
			// request (held because of that pending command), advance the
			// unconsumed request to head so it is not orphaned on the old head.
			if len(rejectedFindings) > 0 && head != "" {
				_, _, reviewedHeads := book.Facts(f.key)
				coveredHeads := book.CoveredHeads(f.key)
				lowerHead := strings.ToLower(head)
				if reviewedHeads[lowerHead] || coveredHeads[lowerHead] {
					for i := range b.Rechecks {
						q := &b.Rechecks[i]
						if q.PR != f.key || !rejectedFindings[q.FindingID] || strings.EqualFold(q.Head, head) {
							continue
						}
						row, ok := book.RecheckTarget(f.key, q.Key())
						if !ok || row.ClosedByRecheck() || row.HasRecheckHandoff() {
							continue
						}
						q.Head = head
						dirty = true
					}
				}
			}
		}
		if !dirty {
			return nil
		}
		data, err := json.Marshal(b)
		if err != nil {
			return err
		}
		if ctx.Err() != nil || c.ViewerID(login) != viewer {
			return context.Canceled
		}
		return st.WriteFileAtomic(inboxName(c.BaseURL, viewer, repo), data)
	}
	var commitErr error
	if opts.Commit != nil {
		commitErr = opts.Commit(apply)
	} else {
		commitErr = apply()
	}
	return errors.Join(readErr, commitErr)
}
