package followup

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/state"
)

// Inbox is a single writer's checkpoint for one GitHub identity and repository.
// Pending contains only local thread candidates. Readers must recheck ownership
// and the current reply before acting on a version.
type Inbox struct {
	Enabled time.Time
	Since   time.Time
	ETag    string  `json:"empty_page_etag,omitempty"` // Older validators may cover skipped rows.
	Covered []int64 `json:"covered_roots,omitempty"`
	Pending map[int64][]gh.ReplyComment
}

func inboxName(host string, viewer int64, repo string) string {
	return fmt.Sprintf("replies-%x.json", sha256.Sum256([]byte(fmt.Sprintf("%s/%d/%s", host, viewer, repo))))
}

func LoadInbox(st *state.Store, host string, viewer int64, repo string) (Inbox, error) {
	data, err := os.ReadFile(filepath.Join(st.Dir(), inboxName(host, viewer, repo)))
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
	viewer := c.ViewerID(login)
	if viewer <= 0 || len(idx.roots) == 0 {
		return nil
	}
	host := c.BaseURL
	b, err := LoadInbox(st, host, viewer, repo)
	save := func() error {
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
		err = save()
	}
	if err != nil {
		return err
	}
	// Since only covers roots present at the last completed scan. A delayed
	// publication can expose older replies. Replay the original window once for
	// all new roots, keeping the durable cursor intact until the scan succeeds.
	roots := slices.Sorted(maps.Keys(idx.roots))
	since := b.Since
	for _, root := range roots {
		if _, ok := slices.BinarySearch(b.Covered, root); !ok {
			since = b.Enabled.Add(-overlap)
			b.ETag = ""
			break
		}
	}
	// Offset pagination can silently drop a row when an earlier comment moves
	// during the scan. Require two matching passes before advancing a paged range.
	type stamp struct {
		ID      int64
		Updated time.Time
	}
	var previous []stamp
	for pass := 0; pass < 3; pass++ {
		var current []stamp
		next, tag := "", b.ETag
		for {
			if ctx.Err() != nil || c.ViewerID(login) != viewer {
				return context.Canceled
			}
			page, err := c.ReplyPage(ctx, repo, since, next, tag)
			if err != nil {
				return err
			}
			if pass == 0 && next == "" {
				cutoff = page.Date.Add(-overlap)
			}
			if page.NotModified {
				return nil
			}
			dirty := false
			for _, r := range page.Comments {
				current = append(current, stamp{r.ID, r.UpdatedAt})
				thread, ok := idx.Lookup(r.PullComment)
				if !ok || thread.PublisherID != viewer || thread.PR.Number != r.Number || thread.PR.FullName() != repo || r.CreatedAt.Before(b.Enabled) {
					continue
				}
				if slices.ContainsFunc(b.Pending[r.ID], func(old gh.ReplyComment) bool { return old.UpdatedAt.Equal(r.UpdatedAt) && old.Body == r.Body }) {
					continue
				}
				b.Pending[r.ID] = append(b.Pending[r.ID], r)
				dirty = true
			}
			if dirty {
				b.ETag = ""
				if err := save(); err != nil {
					return err
				}
			}
			if page.Next == "" {
				single := next == "" && pass == 0
				if single || slices.Equal(previous, current) {
					b.Covered = roots
					b.ETag = ""
					if len(current) > 0 && cutoff.After(b.Since) {
						b.Since = cutoff
					} else if single && len(current) == 0 && since.Equal(b.Since) {
						b.ETag = page.ETag
					}
					return save()
				}
				previous = current
				b.ETag = ""
				break
			}
			next, tag = page.Next, ""
		}
	}
	return errors.New("reply pages changed during scan")
}
