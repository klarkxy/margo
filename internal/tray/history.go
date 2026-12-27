package tray

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/state"
)

const historyPageSize = 100

var errAttemptCursor = errors.New("invalid attempt cursor")

// The attempt browser and the PR list share one journal read. Only the
// latter collapses attempts by PR, and the live PR always takes precedence.
type historyPage struct {
	rows     []PRItem
	attempts []engine.AttemptView
	before   string
	done     bool
	err      error
	account  string

	pending                      *Snapshot
	generation                   uint64
	checked                      time.Time
	lastCounts, lastPublications map[string]int
	retryMore                    bool

	query, selected string
	filter, index   int
	list            ui.ListState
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

func (a *App) ensureHistory() {
	p, s := &a.prs.history, a.snap
	if !s.Online || a.isBusy("history") {
		return
	}
	age := s.FetchedAt.Sub(p.checked)
	if p.checked.IsZero() || s.generation != p.generation || age >= time.Minute ||
		age >= 10*time.Second && (!maps.Equal(s.Status.Attempts, p.lastCounts) || !maps.Equal(s.Status.Publish, p.lastPublications)) {
		a.loadHistory(false)
	}
}

// readHistory refreshes the visible depth in batches supported by the API.
// Reaching the old cursor preserves earlier pages when newer runs arrive.
// A missing cursor (e.g. journal rotation) cannot cause an unbounded read.
func (a *App) readHistory(ctx context.Context, before, stop string, limit int) ([]engine.AttemptView, bool, error) {
	var rows []engine.AttemptView
	seen := map[string]bool{before: true}
	for len(rows) < limit {
		size := min(1000, limit-len(rows))
		page, err := a.client.Attempts(ctx, size, before)
		if err != nil {
			return nil, false, err
		}
		for i, at := range page {
			if at.ID == "" || seen[at.ID] {
				return nil, false, errAttemptCursor
			}
			seen[at.ID] = true
			rows = append(rows, at)
			if at.ID == stop {
				return rows, len(page) < size && i == len(page)-1, nil
			}
		}
		if len(page) < size {
			return rows, true, nil
		}
		before = page[len(page)-1].ID
	}
	return rows, false, nil
}

func (a *App) loadHistory(more bool) {
	p, s := &a.prs.history, a.snap
	if !s.Online || a.isBusy("history") || more && p.done {
		return
	}
	account := p.account
	p.pending = s
	before, stop := "", ""
	limit := historyPageSize
	if more {
		before = p.before
	} else if len(p.attempts) > 0 {
		stop = p.before
		limit += len(p.attempts)
	}
	var rows []engine.AttemptView
	var done bool
	a.query("history", func(ctx context.Context) error {
		var err error
		rows, done, err = a.readHistory(ctx, before, stop, limit)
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
			p.lastCounts, p.lastPublications = s.Status.Attempts, s.Status.Publish
		}
		if err != nil {
			return
		}
		if more {
			existing := make(map[string]bool, len(p.attempts))
			for _, at := range p.attempts {
				existing[at.ID] = true
			}
			if slices.ContainsFunc(rows, func(at engine.AttemptView) bool { return existing[at.ID] }) {
				p.err, p.retryMore = errAttemptCursor, false
				return
			}
			rows = append(slices.Clone(p.attempts), rows...)
		}
		p.setAttempts(rows, done)
	})
}

func (p *historyPage) setAttempts(entries []engine.AttemptView, done bool) {
	p.before, p.done, p.attempts = "", done, entries
	if len(entries) > 0 {
		p.before = entries[len(entries)-1].ID
	}
	p.rows = nil
	seen := map[string]bool{}
	for i := range entries {
		at := &entries[i]
		key, err := state.ParsePRKey(at.PR)
		if err != nil || seen[key.String()] {
			continue
		}
		seen[key.String()] = true
		// A past attempt is never eligible for a current action.
		v := engine.PRView{Key: key, Last: at, Head: at.Head, Current: &engine.RunStatus{Latest: at, State: "filtered"}}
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

func (a *App) historyFooter(c *ui.Context) {
	p := &a.prs.history
	disabled := a.isBusy("history") || !a.snap.Online
	if p.err != nil {
		message := firstLine(errText(p.err))
		if errors.Is(p.err, errAttemptCursor) {
			message = a.T("history.badCursor")
		}
		muted(c, a.Tf("history.failedRead", message)).FillWidth().Padding(0, sp3).MaxLines(2)
		if ui.Button(c, a.T("common.retry")).Disabled(disabled).FillWidth().Margin(sp2, sp3).Clicked() {
			a.loadHistory(p.retryMore)
		}
	} else if !p.done {
		if ui.Button(c, a.T("pr.history")).Disabled(disabled).FillWidth().Margin(sp2, sp3).Clicked() {
			a.loadHistory(true)
		}
	}
}
