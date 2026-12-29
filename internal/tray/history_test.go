package tray

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
)

func sampleAttempts() []engine.AttemptView {
	now := time.Now()
	makeRun := func(id, pr, outcome, model string, age time.Duration) engine.AttemptView {
		return engine.AttemptView{ID: id, PR: pr, Head: "4ee799d5f395e6", Outcome: outcome, StartedAt: now.Add(-age), FinishedAt: now.Add(-age + time.Minute), Trigger: policy.TriggerWatch, Model: model, Stage: "save", Usage: &state.Usage{UncachedInput: 30000, CacheRead: 270000, Output: 3500}}
	}
	runs := []engine.AttemptView{
		makeRun("run-42", "klarkxy/margo#414", state.OutcomeFailed, "magpie/codex/gpt-6.3-astra", 6*time.Minute),
		makeRun("run-41", "klarkxy/dorothy#7", state.OutcomeSucceeded, "magpie/remote-magpie/group/deepseek-v4.1-flash", 14*time.Minute),
		makeRun("run-40", "klarkxy/margo#414", state.OutcomeTimedOut, "magpie/codex/gpt-6.3-astra", 25*time.Minute),
		makeRun("run-39", "klarkxy/doro#12", state.OutcomeSuperseded, "magpie/codex/gpt-6.3-astra", time.Hour),
	}
	runs[0].Stage, runs[0].ErrorClass, runs[0].Error = "survey", policy.ErrClassProviderQuota, "HTTP 429: usage_limit_reached"
	runs[2].Stage, runs[2].ErrorClass, runs[2].Error = "recheck", policy.ErrClassTimeout, "context deadline exceeded"
	return runs
}

func showSampleHistory(a *App) {
	a.drain()
	a.navigate(PageHistory)
	p := &a.prs.history
	p.setAttempts(sampleAttempts(), true, a.snap.reviewScope())
	p.generation, p.checked = a.snap.generation, a.snap.FetchedAt
}

type runBrowserClient struct {
	*fakeClient
	entries []engine.AttemptView
	wait    chan struct{}
	err     error
	repeat  bool
	limits  []int
}

func (f *runBrowserClient) Attempts(ctx context.Context, count int, before string) ([]engine.AttemptView, error) {
	f.limits = append(f.limits, count)
	if f.wait != nil {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-f.wait:
		}
	}
	if f.err != nil {
		return nil, f.err
	}
	start := 0
	if before != "" {
		start = slices.IndexFunc(f.entries, func(e engine.AttemptView) bool { return e.ID == before })
		if start < 0 {
			return nil, nil
		}
		if !f.repeat {
			start++
		}
	}
	return slices.Clone(f.entries[start:min(len(f.entries), start+count)]), nil
}

func TestHistoryRefreshKeepsLoadedRangeAcrossLargeBursts(t *testing.T) {
	entries := make([]engine.AttemptView, 1151)
	for i := range entries {
		entries[i] = engine.AttemptView{ID: fmt.Sprintf("r-%d", i), PR: "acme/tool#1", Head: "abc", Outcome: state.OutcomeSucceeded}
	}
	a, f := newBrowser(t, slices.Clone(entries[151:]))
	p := &a.prs.history
	read := func(more bool) {
		t.Helper()
		a.loadHistory(more)
		settle(t, a, func() bool { return !a.isBusy("history") })
		if p.err != nil {
			t.Fatal(p.err)
		}
	}
	read(false)
	f.entries = slices.Clone(entries)
	read(false)
	if p.done || len(p.attempts) != 251 || p.before != "r-250" {
		t.Fatalf("lost first page after a burst: %d %s done=%v", len(p.attempts), p.before, p.done)
	}
	f.entries = slices.Clone(entries[151:])
	read(false)
	for i := 0; i < 10; i++ {
		read(true)
	}
	if len(p.attempts) != 1000 || !p.done {
		t.Fatal("missing confirmed end of journal")
	}
	read(false)
	if len(p.attempts) != 1000 || !p.done || slices.Max(f.limits) > historyPageSize {
		t.Fatalf("unexpected page size or tail: %v %v", f.limits, p.done)
	}
	f.limits = nil
	f.entries = slices.Clone(entries)
	s := *a.snap
	s.FetchedAt = s.FetchedAt.Add(15 * time.Second)
	s.Status.Attempts = map[string]int{"succeeded": 1151}
	a.snap = &s
	a.ensureHistory()
	settle(t, a, func() bool { return !a.isBusy("history") })
	if len(p.attempts) != 1151 || !p.done || len(f.limits) != 2 || p.before != "r-1150" {
		t.Fatalf("incremental refresh lost rows or reloaded stable history: %d %v", len(p.attempts), f.limits)
	}
	f.entries = f.entries[:12]
	read(false)
	if len(p.attempts) != 12 || !p.done || p.before != "r-11" {
		t.Fatal("a rotated journal retained stale records")
	}
}

func TestHistoryRefreshUpdatesEarlierInFlightAttemptAndSameHeadTimeline(t *testing.T) {
	entries := make([]engine.AttemptView, 215)
	for i := range entries {
		entries[i] = engine.AttemptView{ID: fmt.Sprint(i), PR: "acme/tool#1", Head: "abc", Outcome: state.OutcomeFailed}
	}
	entries[132].Outcome = ""
	a, f := newBrowser(t, entries)
	p := &a.prs.history
	for _, more := range []bool{false, true, true} {
		a.loadHistory(more)
		settle(t, a, func() bool { return !a.isBusy("history") })
	}
	old := a.details(p.rows[0])
	settle(t, a, func() bool { return !old.loading })
	f.entries[132].Outcome = state.OutcomeTimedOut
	next := entries[0]
	next.ID = "replacement"
	f.entries = append([]engine.AttemptView{next}, entries...)
	s := *a.snap
	s.FetchedAt = s.FetchedAt.Add(12 * time.Second)
	s.Status.Attempts = map[string]int{"timeouts": 1}
	a.snap = &s
	a.ensureHistory()
	settle(t, a, func() bool { return !a.isBusy("history") })
	if len(p.attempts) != 216 || p.attempts[133].Outcome != state.OutcomeTimedOut || !p.done {
		t.Fatal("an older active row did not finish during refresh")
	}
	current := a.details(p.rows[0])
	if current == old || !current.loading || p.rows[0].View.Last.ID != next.ID {
		t.Fatal("same head and outcome kept a stale timeline")
	}
	settle(t, a, func() bool { return !current.loading })
}

func newBrowser(t *testing.T, entries []engine.AttemptView) (*App, *runBrowserClient) {
	t.Helper()
	f := &runBrowserClient{fakeClient: sampleClient(), entries: entries}
	// The pagination fixtures include unlabelled attempts for this repository.
	f.inventory.Repos = append(f.inventory.Repos, engine.WatchRepo{Name: "acme/tool", ReadPulls: "ok"})
	a := NewApp(f)
	a.SetWindowVisible(true)
	if _, err := a.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	a.drain()
	return a, f
}

func TestHistoryPreservesEveryAttemptAndRefreshesClosedPRs(t *testing.T) {
	var entries []engine.AttemptView
	for i := range 114 {
		entries = append(entries, engine.AttemptView{ID: fmt.Sprint(200 - i), PR: fmt.Sprintf("acme/tool#%d", i+1), Outcome: state.OutcomeFailed})
	}
	entries[100].PR = entries[0].PR
	a, f := newBrowser(t, entries)
	p := &a.prs.history
	read := func(more bool) {
		t.Helper()
		a.loadHistory(more)
		settle(t, a, func() bool { return !a.isBusy("history") })
	}
	read(false)
	if len(p.attempts) != 100 || p.done || p.before != "101" {
		t.Fatal(p.before, p.done, len(p.attempts))
	}
	f.repeat = true
	read(true)
	if !errors.Is(p.err, errAttemptCursor) || len(p.attempts) != 100 {
		t.Fatal("cursor loop was accepted")
	}
	f.repeat = false
	read(true)
	if len(p.attempts) != 114 || len(p.rows) != 113 || !p.done {
		t.Fatal(len(p.attempts), len(p.rows), p.done)
	}
	tail := p.before
	f.entries = append([]engine.AttemptView{{ID: "201", PR: "acme/tool#1", Head: "new", Outcome: state.OutcomeSucceeded}}, entries...)
	s := *a.snap
	s.FetchedAt = s.FetchedAt.Add(20 * time.Second)
	s.Status.Attempts = map[string]int{"succeeded": 1}
	a.snap = &s
	a.ensureHistory()
	settle(t, a, func() bool { return !a.isBusy("history") })
	if len(p.attempts) != 115 || p.before != tail || p.rows[0].Kind != kindDone || p.rows[0].View.Last.ID != "201" || p.rows[0].Attention != attnNone {
		t.Fatalf("ended page did not refresh or old failure won: %s %d", p.before, len(p.attempts))
	}
	f.err = errors.New("request failed")
	read(false)
	if p.err == nil || p.before != tail || len(p.attempts) != 115 {
		t.Fatal("read failure lost loaded data")
	}
	f.err = nil
	f.entries = append([]engine.AttemptView{{ID: "202", PR: "acme/tool#500", Outcome: state.OutcomeFailed}}, f.entries...)
	s.generation++
	a.ensureHistory()
	settle(t, a, func() bool { return !a.isBusy("history") })
	if p.err != nil || p.rows[0].Number != 500 {
		t.Fatal("reconnect did not refresh history")
	}
}

func TestHistoryFiltersBothViewsAcrossIncrementalAndFullRefresh(t *testing.T) {
	entries := sampleAttempts()
	entries[0].ReviewLogin, entries[3].ReviewLogin = "previous", "previous"
	entries[2].ReviewLogin = "MARGORITA"
	a, f := newBrowser(t, entries)
	p := &a.prs.history
	check := func(want ...string) {
		t.Helper()
		settle(t, a, func() bool { return !a.isBusy("history") })
		var ids []string
		for _, at := range p.matches() {
			ids = append(ids, at.ID)
		}
		if p.err != nil || !p.done || p.before != "run-39" || !slices.Equal(ids, want) || len(p.rows) != 2 {
			t.Fatalf("history=%v rows=%d tail=%q done=%t err=%v", ids, len(p.rows), p.before, p.done, p.err)
		}
		for _, row := range p.rows {
			if row.View.Last.ReviewLogin == "previous" {
				t.Fatal("foreign attempt displaced visible PR history")
			}
		}
		for _, at := range p.journal {
			if at.ID == "run-42" || at.ID == "run-39" {
				if at.PR != "" || at.Model != "" || at.Error != "" || at.Usage != nil {
					t.Fatal("foreign attempt was cached beyond its cursor")
				}
			}
		}
	}
	a.loadHistory(false)
	check("run-41", "run-40")
	next := entries[2]
	next.ID = "run-43"
	f.entries = append([]engine.AttemptView{next}, entries...)
	a.fetchHistory(false, true)
	check("run-43", "run-41", "run-40")
	a.loadHistory(false)
	check("run-43", "run-41", "run-40")
	if entries[0].Error == "" || entries[3].PR == "" {
		t.Fatal("modified the journal returned by the service")
	}
}

func TestHistoryFooterFollowsQueueScope(t *testing.T) {
	a, f := newBrowser(t, sampleAttempts())
	f.err = errors.New("history unavailable")
	a.prs.filter, a.prs.filterChosen = prFilterAll, true
	a.selectQueue(queueFailed)
	tt := openTester(t, a.View, 1180, 760, ui.TesterOptions{})
	settleFrames(tt)
	if a.isBusy("history") || !a.prs.history.checked.IsZero() || tt.HasText(a.T("pr.history")) {
		t.Fatal("queue shortcut requested or offered historical rows")
	}
	click(t, tt, a.T("queue.back"))
	framesUntil(t, tt, func() bool { return !a.isBusy("history") })
	if !a.prs.showHistory() || !tt.HasText(a.Tf("history.failedRead", f.err.Error())) {
		t.Fatal("returning to All did not load history and show its footer")
	}
	click(t, tt, a.T("queue.failed"))
	if a.prs.scope != queueFailed || tt.HasText(f.err.Error()) {
		t.Fatal("history footer leaked into the failed queue")
	}
}

func TestRunBrowserNavigationAndSearch(t *testing.T) {
	a, _ := newBrowser(t, sampleAttempts())
	tt := openTester(t, a.View, 1180, 760, ui.TesterOptions{})
	settleFrames(tt)
	click(t, tt, a.T("nav.history"))
	framesUntil(t, tt, func() bool { return !a.isBusy("history") })
	if !tt.HasText("HTTP 429") || !tt.HasText("90.0%") || tt.HasText(a.T("pr.publish")) || len(a.prs.history.matches()) != 4 {
		t.Fatalf("missing attempt details: %q", tt.Texts())
	}
	click(t, tt, a.T("history.succeeded"))
	if a.prs.history.selected != "run-41" || a.prs.history.index != 0 {
		t.Fatal("filtering out the first row lost the selection at the same index")
	}
	// The queue shortcut has the same label. Move within the focused
	// result filter from Succeeded to Failed.
	tt.Key(0, ui.KeyLeft)
	tt.Frame()
	if a.page != string(PageHistory) || a.prs.history.filter != historyFailures || len(a.prs.history.matches()) != 2 {
		t.Fatal("failures for same PR were collapsed")
	}
	click(t, tt, a.T("history.find"))
	tt.Type("run-40")
	tt.Frame()
	if !tt.HasText("context deadline exceeded") || a.prs.history.selected != "run-40" {
		t.Fatal("search selected wrong attempt")
	}
	click(t, tt, a.T("history.openPR"))
	if a.page != string(PagePRs) || a.prs.selected != "klarkxy/margo#414" {
		t.Fatal("navigation lost PR")
	}
}

func TestHistoryDoesNotAcceptPreviousAccountResponse(t *testing.T) {
	a, f := newBrowser(t, sampleAttempts())
	f.wait = make(chan struct{})
	a.loadHistory(false)
	a.prs.history = historyPage{account: a.prs.history.account}
	close(f.wait)
	settle(t, a, func() bool { return !a.isBusy("history") })
	if len(a.prs.history.attempts) != 0 {
		t.Fatal("previous account response leaked through a switch back")
	}
}

func TestUsageDrillDownMatchesOnlyExactRepo(t *testing.T) {
	a, _ := newBrowser(t, nil)
	a.prs.filter = prFilterAll
	a.snap.Items = []PRItem{
		{Key: "myacme/lib#10", Repo: "myacme/lib", Number: 10},
		{Key: "o/repo#1", Repo: "o/repo", Title: "fix acme/lib#1"},
		{Key: "acme/lib#10", Repo: "acme/lib", Number: 10},
		{Key: "acme/lib#1", Repo: "acme/lib", Number: 1},
	}
	a.prs.query = "ACME/lib#"
	if len(a.visiblePRs()) != 2 {
		t.Fatal("included colliding repo or title")
	}
	a.prs.query = "acme/lib#1"
	if got := a.visiblePRs(); len(got) != 1 || got[0].Key != "acme/lib#1" {
		t.Fatal(got)
	}
}
