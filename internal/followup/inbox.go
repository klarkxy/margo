package followup

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/state"
)

// ErrReplyPagesChanged leaves the cursor in place for the next poll.
var ErrReplyPagesChanged = errors.New("reply pages changed during scan")

// PRFailure tracks consecutive ListPullComments failures for one PR so a single
// poison-pill PR backs off and is isolated from other PRs in the same repo.
type PRFailure struct {
	Count     int       `json:"count"`
	Code      string    `json:"code,omitempty"`
	LastAt    time.Time `json:"last_at,omitzero"`
	NextTryAt time.Time `json:"next_try_at,omitzero"`
}

// Inbox is a single writer's checkpoint for one GitHub identity and repository.
// Pending contains only local thread candidates. Readers must recheck ownership
// and the current reply before acting on a version.
type Inbox struct {
	Enabled    time.Time
	Since      time.Time
	ETag       string              `json:"empty_page_etag,omitempty"` // Older validators may cover skipped rows.
	Covered    []int64             `json:"covered_roots,omitempty"`   // Legacy roots shared Since.
	RootSince  map[int64]time.Time `json:"root_since,omitempty"`
	Pending    map[int64][]gh.ReplyComment
	Rechecks   []Recheck         `json:",omitempty"`
	PRFailures map[int]PRFailure `json:"pr_failures,omitempty"`
}

func inboxName(host string, viewer int64, repo string) string {
	return fmt.Sprintf("replies-%x.json", sha256.Sum256([]byte(fmt.Sprintf("%s/%d/%s", host, viewer, repo))))
}

func LoadInbox(st *state.Store, host string, viewer int64, repo string) (Inbox, error) {
	data, err := st.ReadFile(inboxName(host, viewer, repo))
	if err != nil {
		return Inbox{}, err
	}
	var b Inbox
	if err = json.Unmarshal(data, &b); err != nil {
		return Inbox{}, err
	}
	if b.Enabled.IsZero() || b.Since.IsZero() || b.Pending == nil {
		return Inbox{}, errors.New("invalid reply checkpoint")
	}
	return b, nil
}

const overlap = time.Minute

// Poll stages every matching page before moving Since. A failed or interrupted
// pass starts again at page one, since page numbers are not stable cursors.
func Poll(ctx context.Context, st *state.Store, c *gh.Client, login, repo string, idx Index, enabled time.Time) error {
	return PollWithCommit(ctx, st, c, login, repo, idx, enabled, nil, nil)
}

// PollWithCommit runs all GitHub network reads outside commit, then re-checks
// newly discovered replies against fresh (when non-nil) and writes the inbox
// inside commit. Pre-existing Pending entries are never removed by Poll.
func PollWithCommit(ctx context.Context, st *state.Store, c *gh.Client, login, repo string, idx Index, enabled time.Time, fresh func() Index, commit func(func() error) error) error {
	viewer := c.ViewerID(login)
	if viewer <= 0 || len(idx.roots) == 0 {
		return nil
	}
	host := c.BaseURL
	b, err := LoadInbox(st, host, viewer, repo)
	runCommit := func(fn func() error) error {
		if commit != nil {
			return commit(fn)
		}
		return fn()
	}
	saveLocked := func() error {
		if ctx.Err() != nil || c.ViewerID(login) != viewer {
			return context.Canceled
		}
		data, err := json.Marshal(b)
		if err != nil {
			return err
		}
		return st.WriteFileAtomic(inboxName(host, viewer, repo), data)
	}
	var cutoff time.Time
	if errors.Is(err, os.ErrNotExist) {
		enabled = enabled.UTC().Truncate(time.Second)
		b = Inbox{Enabled: enabled, Since: enabled.Add(-overlap), Pending: make(map[int64][]gh.ReplyComment)}
		err = runCommit(saveLocked)
	}
	if err != nil {
		return err
	}
	if b.RootSince == nil {
		b.RootSince = make(map[int64]time.Time)
		for _, root := range b.Covered {
			b.RootSince[root] = b.Since
		}
		b.Covered = nil
	}
	// Inactive roots keep their last complete window. For a new root, GitHub's
	// review submission precedes any public reply. Legacy records without it
	// need the entire enabled window. All roots share one list request.
	var since time.Time
	for root, thread := range idx.roots {
		if thread.retryOnly() {
			continue
		}
		boundary, ok := b.RootSince[root]
		if !ok {
			boundary = b.Enabled
			if thread.PostedAt.After(boundary) {
				boundary = thread.PostedAt
			}
			boundary = boundary.UTC().Truncate(time.Second).Add(-overlap)
		}
		if since.IsZero() || boundary.Before(since) {
			since = boundary
		}
	}
	if since.IsZero() {
		return nil
	}
	if !since.Equal(b.Since) {
		b.ETag = ""
	}
	// Offset pagination can silently drop a row when an earlier comment moves
	// during the scan. Require two matching passes before advancing a paged range.
	type stamp struct {
		ID      int64
		Updated time.Time
	}
	type verifiedPage struct {
		etag, next string
		start, end int
	}
	var previous []stamp
	var validators map[string]verifiedPage
	for pass := 0; pass < 3; pass++ {
		var current []stamp
		pages := make(map[string]verifiedPage)
		next, tag := "", b.ETag
		for {
			if ctx.Err() != nil || c.ViewerID(login) != viewer {
				return context.Canceled
			}
			cached, revalidate := validators[next]
			if revalidate {
				tag = cached.etag
			}
			page, err := c.ReplyPage(ctx, repo, since, next, tag)
			if err != nil {
				return err
			}
			if pass == 0 && next == "" {
				cutoff = page.Date.Add(-overlap)
			}
			start := len(current)
			if page.NotModified {
				if !revalidate {
					if page.Next != "" {
						// A cached empty page cannot account for a continuation.
						// Read it unconditionally before moving the cursor.
						tag = ""
						continue
					}
					return nil // persisted validator for an empty single page
				}
				// A 304 verifies just this page. Keep checking the chain,
				// even if the response omitted the original Link header.
				current = append(current, previous[cached.start:cached.end]...)
				if page.Next == "" {
					page.Next = cached.next
				}
			}
			var candidates []gh.ReplyComment
			for _, r := range page.Comments {
				current = append(current, stamp{r.ID, r.UpdatedAt})
				thread, ok := idx.Lookup(r.PullComment)
				if !ok || thread.PublisherID != viewer || thread.PR.Number != r.Number || thread.PR.FullName() != repo || r.CreatedAt.Before(b.Enabled) {
					continue
				}
				if slices.ContainsFunc(b.Pending[r.ID], func(old gh.ReplyComment) bool { return old.UpdatedAt.Equal(r.UpdatedAt) && old.Body == r.Body }) {
					continue
				}
				candidates = append(candidates, r)
			}
			stageCandidates := func(checkIdx Index) bool {
				staged := false
				for _, r := range candidates {
					thread, ok := checkIdx.Lookup(r.PullComment)
					if !ok || thread.PublisherID != viewer || thread.PR.Number != r.Number || thread.PR.FullName() != repo || r.CreatedAt.Before(b.Enabled) {
						continue
					}
					if slices.ContainsFunc(b.Pending[r.ID], func(old gh.ReplyComment) bool { return old.UpdatedAt.Equal(r.UpdatedAt) && old.Body == r.Body }) {
						continue
					}
					b.Pending[r.ID] = append(b.Pending[r.ID], r)
					staged = true
				}
				return staged
			}
			single := page.Next == "" && next == "" && pass == 0
			finalVerified := page.Next == "" && (single || slices.Equal(previous, current))
			if finalVerified {
				return runCommit(func() error {
					checkIdx := idx
					if fresh != nil {
						checkIdx = fresh()
					}
					stageCandidates(checkIdx)
					b.ETag = ""
					if since.After(b.Since) {
						b.Since = since
					}
					if len(current) > 0 && cutoff.After(b.Since) {
						b.Since = cutoff
					} else if single && len(current) == 0 && since.Equal(b.Since) {
						b.ETag = page.ETag
					}
					for root, thread := range idx.roots {
						if !thread.retryOnly() {
							b.RootSince[root] = b.Since
						}
					}
					return saveLocked()
				})
			}
			if len(candidates) > 0 {
				if err := runCommit(func() error {
					checkIdx := idx
					if fresh != nil {
						checkIdx = fresh()
					}
					if !stageCandidates(checkIdx) {
						return nil
					}
					b.ETag = ""
					return saveLocked()
				}); err != nil {
					return err
				}
			}
			// Scope validators to the exact request in the previous pass.
			// Always refetch the last page: the body may be unchanged even
			// though a newly appended page now follows it.
			if page.Next != "" && page.ETag != "" {
				pages[next] = verifiedPage{page.ETag, page.Next, start, len(current)}
			}
			if page.Next == "" {
				previous = current
				validators = pages
				b.ETag = ""
				break
			}
			next, tag = page.Next, ""
		}
	}
	return ErrReplyPagesChanged
}
