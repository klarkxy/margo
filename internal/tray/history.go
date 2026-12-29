package tray

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/state"
)

const historyPageSize = 100

var errAttemptCursor = errors.New("invalid attempt cursor")

// The attempt browser and the PR list share one journal read. Only the
// latter collapses attempts by PR, and the live PR always takes precedence.
type historyPage struct {
	rows []PRItem
	// Keep the complete cursor order, including ID-only placeholders for
	// filtered attempts. Both views use only the visible records below.
	journal  []engine.AttemptView
	attempts []*engine.AttemptView
	before   string
	done     bool
	err      error
	account  string

	pending                      *Snapshot
	generation                   uint64
	revision                     uint64
	checked, fullRead            time.Time
	lastCounts, lastPublications map[string]int
	retryMore                    bool

	query, selected string
	filter, index   int
}

func normalizePRQuery(raw string) string {
	q := strings.ToLower(strings.TrimSpace(raw))
	if strings.HasPrefix(q, "https://") {
		if repo, number, ok := pastedPR(q); ok {
			return prRef(repo, number)
		}
	}
	return q
}

func matchesPRQuery(it PRItem, q string) bool {
	if q == "" {
		return true
	}
	// The repository link from Usage searches the identifier, never a
	// coincidental mention in a title or a suffix of another owner's name.
	if repo, number, ok := strings.Cut(q, "#"); ok && strings.Count(repo, "/") == 1 && !strings.ContainsAny(repo, " \t") {
		if number == "" {
			return strings.EqualFold(it.Repo, repo)
		}
		if n, err := strconv.Atoi(number); err == nil && n > 0 {
			return strings.EqualFold(it.Repo, repo) && it.Number == n
		}
	}
	return strings.Contains(strings.ToLower(it.Key+" "+it.Title+" @"+it.Author), q)
}

func (a *App) canLoadHistory() bool {
	return a.snap.Online && !a.snap.accountPending && a.currentAccount(a.snap.accountEpoch) &&
		!a.isBusy("github.action") && !a.isBusy("history")
}

func (a *App) ensureHistory() {
	p, s := &a.prs.history, a.snap
	if !a.canLoadHistory() {
		return
	}
	age := s.FetchedAt.Sub(p.checked)
	if p.checked.IsZero() || s.generation != p.generation || age >= time.Minute {
		a.loadHistory(false)
	} else if age >= 10*time.Second {
		if p.err != nil || s.FetchedAt.Sub(p.fullRead) >= time.Minute || !maps.Equal(s.Status.Publish, p.lastPublications) {
			a.loadHistory(false)
		} else if !maps.Equal(s.Status.Attempts, p.lastCounts) {
			// The live journal appends attempts in start order. Only the
			// newest entries and previously unfinished attempts can change
			// here. Manual refresh, publication updates and reconnects
			// always re-read the complete loaded range.
			a.fetchHistory(false, true)
		}
	}
}

// Refresh through the previous tail using the same page size as the initial
// load. Combining several pages in one response can exceed the API byte cap.
// A rotated tail stops at the end of the journal. Reject a cycling cursor.
func (a *App) readHistory(ctx context.Context, before, stop string, endKnown bool) ([]engine.AttemptView, bool, error) {
	var rows []engine.AttemptView
	seen := map[string]bool{before: true}
	for {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		page, err := a.client.Attempts(ctx, historyPageSize, before)
		if err != nil {
			return nil, false, err
		}
		if len(page) > historyPageSize {
			return nil, false, errAttemptCursor
		}
		for i, at := range page {
			if at.ID == "" || seen[at.ID] {
				return nil, false, errAttemptCursor
			}
			seen[at.ID] = true
			rows = append(rows, at)
			if at.ID == stop {
				return rows, i == len(page)-1 && (len(page) < historyPageSize || endKnown), nil
			}
		}
		if len(page) < historyPageSize || stop == "" {
			return rows, len(page) < historyPageSize, nil
		}
		before = page[len(page)-1].ID
	}
}

func (a *App) loadHistory(more bool) {
	a.fetchHistory(more, false)
}

func (a *App) fetchHistory(more, incremental bool) {
	p, s := &a.prs.history, a.snap
	if !a.canLoadHistory() || more && p.done {
		return
	}
	account := p.account
	p.pending = s
	before, stop := "", ""
	endKnown := p.done
	var tail []engine.AttemptView
	if more {
		before = p.before
	} else if len(p.journal) > 0 {
		stop = p.before
		if incremental {
			i := len(p.journal) - 1
			for i > 0 && (p.journal[i].PR == "" || p.journal[i].Outcome != "") {
				i--
			}
			stop, tail = p.journal[i].ID, p.journal[i+1:]
		}
	}
	var rows []engine.AttemptView
	var done bool
	a.query("history", func(ctx context.Context) error {
		var err error
		rows, done, err = a.readHistory(ctx, before, stop, endKnown)
		return err
	}, func(err error) {
		if p.pending != s {
			return
		}
		p.pending = nil
		if p.account != account || a.snap.generation != s.generation || !a.snap.Online {
			return
		}
		p.err, p.retryMore = err, more
		if !more {
			p.checked, p.generation = s.FetchedAt, s.generation
		}
		if err != nil {
			return
		}
		if !more {
			p.lastCounts, p.lastPublications = s.Status.Attempts, s.Status.Publish
			if !incremental {
				p.fullRead = s.FetchedAt
			}
		}
		if len(tail) > 0 && len(rows) > 0 && rows[len(rows)-1].ID == stop {
			rows, done = append(rows, tail...), endKnown
		}
		if more {
			existing := make(map[string]bool, len(p.journal))
			for _, at := range p.journal {
				existing[at.ID] = true
			}
			if slices.ContainsFunc(rows, func(at engine.AttemptView) bool { return existing[at.ID] }) {
				p.err, p.retryMore = errAttemptCursor, false
				return
			}
			rows = append(slices.Clone(p.journal), rows...)
		}
		p.setAttempts(rows, done, a.snap.reviewScope())
	})
}

func (p *historyPage) setAttempts(entries []engine.AttemptView, done bool, scope reviewScope) {
	p.revision++
	p.before, p.done, p.journal = "", done, entries
	if len(entries) > 0 {
		p.before = entries[len(entries)-1].ID
	}
	p.rows, p.attempts = nil, nil
	seen := map[string]bool{}
	for i := range entries {
		at := &entries[i]
		key, err := state.ParsePRKey(at.PR)
		if err != nil || !scope.includes(key.FullName(), attemptLogin(at)) {
			*at = engine.AttemptView{ID: at.ID}
			continue
		}
		p.attempts = append(p.attempts, at)
		if seen[key.String()] {
			continue
		}
		seen[key.String()] = true
		// A past attempt is never eligible for a current action.
		v := engine.PRView{Key: key, Last: at, Head: at.Head, AttemptsRevision: p.revision, Current: &engine.RunStatus{Latest: at, State: "filtered"}}
		switch at.Outcome {
		case state.OutcomeSucceeded:
			v.Current.State = "done"
		case state.OutcomeTimedOut, state.OutcomeFailed:
			v.Current.State = "failed"
		}
		row := classifyPRs([]engine.PRView{v}, nil)[0]
		row.Historical, row.Attention = true, attnNone
		row.Title = at.Model + "  " + shortHead(at.Head)
		p.rows = append(p.rows, row)
	}
}

func (a *App) historyFooter() {
	p := &a.prs.history
	disabled := func() bool {
		a.watch()
		return !a.canLoadHistory()
	}
	ui.Show(func() bool {
		a.watch()
		return p.err != nil
	}, func() {
		ui.Column().Style(fillW).Children(func() {
			muted(func() string {
				a.watch()
				if p.err == nil {
					return ""
				}
				message := firstLine(errText(p.err))
				if errors.Is(p.err, errAttemptCursor) {
					message = a.T("history.badCursor")
				}
				return a.Tf("history.failedRead", message)
			}).Style(fillW, s.Padding(0, sp3), s.MaxLines(2))
			actionButton(a.T("common.retry"), func() {
				a.loadHistory(p.retryMore)
			}).Disabled(disabled).Style(fillW, s.Margin(sp2, sp3))
		})
	}, func() {
		ui.Show(func() bool {
			a.watch()
			return !p.done
		}, func() {
			actionButton(a.T("pr.history"), func() {
				a.loadHistory(true)
			}).Disabled(disabled).Style(fillW, s.Margin(sp2, sp3))
		})
	})
}
