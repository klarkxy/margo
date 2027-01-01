package engine

import (
	"fmt"
	"maps"
	"reflect"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func TestPublishedCountersAgeWhileActorIsBusy(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.Local)
	e := seedEngineHistory(0, 0, now)
	view := &AttemptView{ID: "watch", PR: "acme/app#1", Trigger: policy.TriggerWatch,
		StartedAt: now.Add(-30 * time.Minute), FinishedAt: now, Outcome: state.OutcomeSucceeded,
		Usage: &state.Usage{Output: 37}}
	e.indexStartedAttempt(view)
	_, midnight := policy.DayWindow(now)
	m := &statusMetrics{at: now, nextDay: midnight}
	m.summary = e.collectStatusSummary(now, &m.watchStarts)
	snap := &Snapshot{metrics: m}
	for _, at := range []time.Time{now, view.StartedAt.Add(time.Hour), midnight, view.StartedAt.Add(24 * time.Hour), now} {
		if got, want := snap.StatusSummary(at), e.statusSummary(at); !reflect.DeepEqual(got, want) {
			t.Fatalf("at %v: got %+v, want %+v", at, got, want)
		}
	}
}

func seedEngineHistory(n, recent int, now time.Time) *Engine {
	e := &Engine{
		attempts: make(map[string]*AttemptView, n),
		prs:      make(map[state.PRKey]*prState, min(n, 64)),
	}
	oldCount := max(n-recent, 0)
	for i := 0; i < oldCount; i++ {
		id := fmt.Sprintf("old-%06d", i)
		pr := e.pr(state.NewPRKey("Owner", "OldRepo", (i%50)+1))
		started := now.Add(-time.Duration(60*24+i%365) * time.Hour)
		finished := started.Add(2 * time.Minute)
		outcome := state.OutcomeSucceeded
		if i%11 == 0 {
			outcome = state.OutcomeFailed
		}
		attempt := &AttemptView{
			ID:         id,
			PR:         pr.key.String(),
			Trigger:    policy.TriggerWatch,
			StartedAt:  started,
			FinishedAt: finished,
			Outcome:    outcome,
			Model:      "m-old",
			Usage:      &state.Usage{UncachedInput: 500, Output: 100},
		}
		if i%3 == 0 {
			attempt.Publish = &state.Publication{Status: "posted", ReviewID: int64(i + 1)}
		}
		e.indexStartedAttempt(attempt)
		e.indexFinishedAttempt(pr, attempt)
	}
	for i := 0; i < recent; i++ {
		id := fmt.Sprintf("recent-%03d", i)
		pr := e.pr(state.NewPRKey("Owner", "RecentRepo", (i%10)+1))
		started := now.Add(-time.Duration(recent-i) * 30 * time.Minute)
		finished := started.Add(time.Minute)
		attempt := &AttemptView{
			ID:         id,
			PR:         pr.key.String(),
			Trigger:    policy.TriggerWatch,
			StartedAt:  started,
			FinishedAt: finished,
			Outcome:    state.OutcomeSucceeded,
			Model:      "m-recent",
			Usage:      &state.Usage{UncachedInput: 1000, Output: 250},
			Publish:    &state.Publication{Status: "posted", ReviewID: int64(100000 + i)},
		}
		e.indexStartedAttempt(attempt)
		e.indexFinishedAttempt(pr, attempt)
	}
	return e
}

func fullScanStatusSummary(attempts []AttemptView, now time.Time) StatusSummary {
	dayStart, nextDay := policy.DayWindow(now)
	counts := map[string]int{}
	publish := map[string]int{}
	var watchHour, watchDay int
	var dayTokens int64
	var repoDayTokens map[string]int64
	for _, a := range attempts {
		if a.Outcome == "" {
			counts["running"]++
		} else {
			counts[a.Outcome]++
		}
		if a.Publish != nil {
			publish[a.Publish.Status]++
		}
		if a.Trigger == policy.TriggerWatch {
			if now.Sub(a.StartedAt) < time.Hour {
				watchHour++
			}
			if now.Sub(a.StartedAt) < 24*time.Hour {
				watchDay++
			}
		}
		if a.Usage != nil {
			ts := a.FinishedAt
			if ts.IsZero() {
				ts = a.StartedAt
			}
			if !ts.Before(dayStart) && ts.Before(nextDay) {
				if tok := a.Usage.Total(); tok > 0 {
					dayTokens += tok
					if k, err := state.ParsePRKey(a.PR); err == nil {
						if repoDayTokens == nil {
							repoDayTokens = map[string]int64{}
						}
						repoDayTokens[k.FullName()] += tok
					}
				}
			}
		}
	}
	return StatusSummary{
		Attempts:      counts,
		Publish:       publish,
		WatchHour:     watchHour,
		WatchDay:      watchDay,
		DayTokens:     dayTokens,
		RepoDayTokens: repoDayTokens,
	}
}

func fullScanWindow(attempts []AttemptView, since, until time.Time) []AttemptView {
	if since.IsZero() && until.IsZero() {
		return attempts
	}
	out := []AttemptView{}
	for _, a := range attempts {
		ts := a.FinishedAt
		if ts.IsZero() {
			ts = a.StartedAt
		}
		if ts.IsZero() {
			continue
		}
		if !since.IsZero() && ts.Before(since) {
			continue
		}
		if !until.IsZero() && ts.After(until) {
			continue
		}
		out = append(out, a)
	}
	return out
}

func BenchmarkAttemptHistoryQueries(b *testing.B) {
	key := state.NewPRKey("owner", "repo", 1)
	for _, n := range []int{1_000, 100_000} {
		e := &Engine{
			attempts: make(map[string]*AttemptView, n),
			prs:      make(map[state.PRKey]*prState, n),
		}
		for i := 0; i < n; i++ {
			id := fmt.Sprintf("attempt-%d", i)
			pr := e.pr(state.NewPRKey("owner", "repo", i+1))
			attempt := &AttemptView{ID: id, PR: pr.key.String(), Outcome: state.OutcomeSucceeded}
			e.indexStartedAttempt(attempt)
			e.indexFinishedAttempt(pr, attempt)
		}
		b.Run(fmt.Sprintf("latest/%d", n), func(b *testing.B) {
			b.ReportAllocs()
			for range b.N {
				if last := e.lastFinished(key); last == nil || last.ID != "attempt-0" {
					b.Fatal("wrong latest attempt")
				}
			}
		})
		b.Run(fmt.Sprintf("deep-page/%d", n), func(b *testing.B) {
			b.ReportAllocs()
			for range b.N {
				if page := e.attemptsPage("attempt-100", 50); len(page) != 50 || page[0].ID != "attempt-99" {
					b.Fatal("wrong page")
				}
			}
		})
	}
}

func BenchmarkStatusSummaryAndWindowedQueries(b *testing.B) {
	now := time.Date(2026, 12, 24, 15, 0, 0, 0, time.UTC)
	since24h := now.Add(-24 * time.Hour)
	for _, n := range []int{1_000, 25_000, 100_000} {
		e := seedEngineHistory(n, 20, now)
		b.Run(fmt.Sprintf("status-summary/%d", n), func(b *testing.B) {
			b.ReportAllocs()
			for range b.N {
				s := e.statusSummary(now)
				if s.WatchDay != 20 {
					b.Fatalf("WatchDay = %d, want 20", s.WatchDay)
				}
			}
		})
		b.Run(fmt.Sprintf("window-24h/%d", n), func(b *testing.B) {
			b.ReportAllocs()
			for range b.N {
				got := e.attemptsInWindow(since24h, now)
				if len(got) != 20 {
					b.Fatalf("len(window) = %d, want 20", len(got))
				}
			}
		})
	}
}

func TestIncrementalStatusSummaryAndWindowParity(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	loc := time.FixedZone("UTC+8", 8*3600)
	now := time.Date(2026, 12, 24, 13, 30, 0, 0, loc)
	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	book, err := state.OpenBook(st, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	// Seed journal with out-of-order finish, out-of-order publish, preflight failure,
	// deferred publish, recheck trigger, and multi-day attempts.
	events := []state.AttemptEvent{
		// Out-of-order: finish before start (started 10 days ago, finished today!)
		{Ev: state.EvFinished, ID: "a-long", At: now.Add(-20 * time.Minute), PR: "OrgA/RepoOne#1", Outcome: state.OutcomeSucceeded, DraftID: "d-long", Usage: &state.Usage{UncachedInput: 100, Output: 50}},
		{Ev: state.EvPublished, ID: "a-long", At: now.Add(-19 * time.Minute), DraftID: "d-long", Publish: &state.Publication{Status: "posted", ReviewID: 1}},
		{Ev: state.EvStarted, ID: "a-long", At: now.Add(-10 * 24 * time.Hour), PR: "OrgA/RepoOne#1", Trigger: string(policy.TriggerWatch)},
		// Started yesterday 23:55, finished today 00:05 (counts in today's tokens & 24h watch)
		{Ev: state.EvStarted, ID: "a-midnight", At: time.Date(2026, 12, 23, 23, 55, 0, 0, loc), PR: "orgA/RepoTwo#2", Trigger: string(policy.TriggerWatch)},
		{Ev: state.EvFinished, ID: "a-midnight", At: time.Date(2026, 12, 24, 0, 5, 0, 0, loc), PR: "orgA/RepoTwo#2", Outcome: state.OutcomeSucceeded, DraftID: "d-mid", Publish: &state.Publication{Status: PublicationDeferred, Reason: ReasonRecheckPending}, Usage: &state.Usage{UncachedInput: 200}},
		// Preflight failure
		{Ev: state.EvPreflightFailed, ID: "a-preflight", At: now.Add(-30 * time.Minute), PR: "OrgA/RepoOne#3", Trigger: string(policy.TriggerWatch), Outcome: state.OutcomeFailed, ErrorClass: string(policy.ErrClassUnverified)},
		// Manual trigger in last hour (must NOT count in WatchHour/WatchDay)
		{Ev: state.EvStarted, ID: "a-manual", At: now.Add(-15 * time.Minute), PR: "OrgA/RepoOne#4", Trigger: string(policy.TriggerManual)},
		{Ev: state.EvFinished, ID: "a-manual", At: now.Add(-14 * time.Minute), PR: "OrgA/RepoOne#4", Outcome: state.OutcomeFailed, Usage: &state.Usage{UncachedInput: 300}},
		// Recheck trigger (returns early in applyFinish before indexFinishedAttempt)
		{Ev: state.EvStarted, ID: "a-recheck", At: now.Add(-10 * time.Minute), PR: "OrgA/RepoOne#5", Trigger: string(triggerRecheck)},
		{Ev: state.EvFinished, ID: "a-recheck", At: now.Add(-9 * time.Minute), PR: "OrgA/RepoOne#5", Outcome: state.OutcomeSucceeded, Usage: &state.Usage{Output: 75}},
		// Old attempt 45 days ago
		{Ev: state.EvStarted, ID: "a-old", At: now.Add(-45 * 24 * time.Hour), PR: "OrgA/RepoOne#6", Trigger: string(policy.TriggerWatch)},
		{Ev: state.EvFinished, ID: "a-old", At: now.Add(-45*24*time.Hour + time.Minute), PR: "OrgA/RepoOne#6", Outcome: state.OutcomeTimedOut, Usage: &state.Usage{UncachedInput: 999}},
	}
	for _, ev := range events {
		if err := st.AppendAttempt(ev); err != nil {
			t.Fatal(err)
		}
	}
	e, err := New(Options{
		Store: st,
		Book:  book,
		Clock: fixedTestClock{now: now},
	})
	if err != nil {
		t.Fatal(err)
	}
	if readiness := e.recoverStartup(t.Context()); readiness != "ready" {
		t.Fatalf("readiness = %q", readiness)
	}

	assertSummaryParity := func(step string) StatusSummary {
		t.Helper()
		all := e.attemptsPage("", 0)
		gotSummary := e.statusSummary(now)
		wantSummary := fullScanStatusSummary(all, now)
		if !maps.Equal(gotSummary.Attempts, wantSummary.Attempts) {
			t.Fatalf("%s: Attempts = %+v, want %+v", step, gotSummary.Attempts, wantSummary.Attempts)
		}
		if !maps.Equal(gotSummary.Publish, wantSummary.Publish) {
			t.Fatalf("%s: Publish = %+v, want %+v", step, gotSummary.Publish, wantSummary.Publish)
		}
		if gotSummary.WatchHour != wantSummary.WatchHour || gotSummary.WatchDay != wantSummary.WatchDay {
			t.Fatalf("%s: Watch = (%d, %d), want (%d, %d)", step, gotSummary.WatchHour, gotSummary.WatchDay, wantSummary.WatchHour, wantSummary.WatchDay)
		}
		if gotSummary.DayTokens != wantSummary.DayTokens || !maps.Equal(gotSummary.RepoDayTokens, wantSummary.RepoDayTokens) {
			t.Fatalf("%s: DayTokens = (%d, %+v), want (%d, %+v)", step, gotSummary.DayTokens, gotSummary.RepoDayTokens, wantSummary.DayTokens, wantSummary.RepoDayTokens)
		}
		return gotSummary
	}

	// Mutate live: add a running attempt, transition deferred -> skipped, then reconcile publish.
	pr1 := e.pr(state.NewPRKey("OrgA", "RepoOne", 10))
	running := &AttemptView{
		ID:        "a-running",
		PR:        pr1.key.String(),
		Trigger:   policy.TriggerWatch,
		StartedAt: now.Add(-5 * time.Minute),
		Usage:     &state.Usage{UncachedInput: 40},
	}
	e.indexStartedAttempt(running)
	e.recordPublication(e.pr(state.NewPRKey("orgA", "RepoTwo", 2)), "a-midnight", "d-mid", state.Publication{Status: "skipped", Reason: ReasonHeadChanged})
	afterRecordPub := assertSummaryParity("after recordPublication")
	if afterRecordPub.Publish["skipped"] != 1 || afterRecordPub.Publish[PublicationDeferred] != 0 {
		t.Fatalf("after recordPublication: Publish = %+v, want skipped=1 deferred=0", afterRecordPub.Publish)
	}

	e.recordReconciledPublish("d-mid", store.PostRecord{ReviewID: 99, HTMLURL: "https://example.test/99"})
	afterReconcile := assertSummaryParity("after recordReconciledPublish")
	if afterReconcile.Publish["posted"] != 2 || afterReconcile.Publish["skipped"] != 0 {
		t.Fatalf("after recordReconciledPublish: Publish = %+v, want posted=2 skipped=0", afterReconcile.Publish)
	}

	// Check full-scan parity for AttemptsInWindow across multiple ranges.
	all := e.attemptsPage("", 0)
	windows := []struct {
		name         string
		since, until time.Time
	}{
		{"all", time.Time{}, time.Time{}},
		{"today", time.Date(2026, 12, 24, 0, 0, 0, 0, loc), now},
		{"24h", now.Add(-24 * time.Hour), now},
		{"7d", now.Add(-7 * 24 * time.Hour), now},
		{"30d", now.Add(-30 * 24 * time.Hour), now},
		{"since-only", now.Add(-24 * time.Hour), time.Time{}},
		{"until-only", time.Time{}, now.Add(-24 * time.Hour)},
		{"inverted", now, now.Add(-time.Hour)},
	}
	for _, w := range windows {
		t.Run(w.name, func(t *testing.T) {
			got := e.attemptsInWindow(w.since, w.until)
			want := fullScanWindow(all, w.since, w.until)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("window %s mismatch:\ngot  = %+v\nwant = %+v", w.name, got, want)
			}
		})
	}
}

type fixedTestClock struct{ now time.Time }

func (c fixedTestClock) Now() time.Time { return c.now }
func (c fixedTestClock) AfterFunc(time.Duration, func()) func() bool {
	return func() bool { return true }
}

func TestAttemptHistoryIndexPreservesStartOrder(t *testing.T) {
	e := &Engine{attempts: map[string]*AttemptView{}, prs: map[state.PRKey]*prState{}}
	key := state.NewPRKey("owner", "repo", 1)
	other := state.NewPRKey("owner", "repo", 2)
	pr := e.pr(key)
	e.pr(other)
	first := &AttemptView{ID: "first", PR: key.String()}
	second := &AttemptView{ID: "second", PR: key.String()}
	third := &AttemptView{ID: "third", PR: other.String()}
	for _, a := range []*AttemptView{first, second, third} {
		e.indexStartedAttempt(a)
	}
	if got := e.lastFinished(key); got != nil {
		t.Fatalf("running attempt considered finished: %+v", got)
	}
	for _, a := range []*AttemptView{second, first} {
		a.Outcome = state.OutcomeSucceeded
		a.DraftID = "shared-draft"
		e.indexFinishedAttempt(pr, a)
	}
	if got := e.lastFinished(key); got == nil || got.ID != "second" {
		t.Fatalf("latest follows completion rather than start order: %+v", got)
	}
	if got := e.lastByDraft["shared-draft"]; got != "second" {
		t.Fatalf("latest by draft = %q", got)
	}
	second.Publish = &state.Publication{Status: "posted", ReviewID: 42}
	if got := e.lastFinished(key); got.Publish == nil || got.Publish.ReviewID != 42 {
		t.Fatalf("latest snapshot didn't see publication: %+v", got)
	}
	if got := e.lastFinished(other); got != nil {
		t.Fatalf("unfinished other PR included: %+v", got)
	}
	if page := e.attemptsPage("third", 1); len(page) != 1 || page[0].ID != "second" {
		t.Fatalf("cursor next page: %+v", page)
	}
	if page := e.attemptsPage("missing", 10); len(page) != 0 {
		t.Fatalf("unknown cursor returned a page: %+v", page)
	}
}

func TestIndexStartedAttemptDuplicateIDEvictsPrior(t *testing.T) {
	now := time.Date(2026, 12, 24, 15, 0, 0, 0, time.UTC)
	e := &Engine{
		attempts: map[string]*AttemptView{},
		prs:      map[state.PRKey]*prState{},
	}
	prKey := state.NewPRKey("Org", "Repo", 1)
	e.pr(prKey)

	first := &AttemptView{
		ID:         "dup-1",
		PR:         prKey.String(),
		Trigger:    policy.TriggerWatch,
		StartedAt:  now.Add(-20 * time.Minute),
		FinishedAt: now.Add(-15 * time.Minute),
		Outcome:    state.OutcomeFailed,
		Publish:    &state.Publication{Status: PublicationDeferred},
		Usage:      &state.Usage{UncachedInput: 100},
	}
	other := &AttemptView{
		ID:         "other-1",
		PR:         prKey.String(),
		Trigger:    policy.TriggerWatch,
		StartedAt:  now.Add(-10 * time.Minute),
		FinishedAt: now.Add(-5 * time.Minute),
		Outcome:    state.OutcomeSucceeded,
		Publish:    &state.Publication{Status: "posted"},
		Usage:      &state.Usage{UncachedInput: 200},
	}
	e.indexStartedAttempt(first)
	e.indexStartedAttempt(other)

	// Re-index dup-1 with a different day, trigger, outcome, and publication status.
	replacement := &AttemptView{
		ID:         "dup-1",
		PR:         prKey.String(),
		Trigger:    policy.TriggerManual,
		StartedAt:  now.Add(-48 * time.Hour),
		FinishedAt: now.Add(-47 * time.Hour),
		Outcome:    state.OutcomeSucceeded,
		Publish:    &state.Publication{Status: "skipped"},
		Usage:      &state.Usage{UncachedInput: 50},
	}
	e.indexStartedAttempt(replacement)

	all := e.attemptsPage("", 0)
	if len(all) != 2 || all[0].ID != "dup-1" || all[1].ID != "other-1" {
		t.Fatalf("attemptsPage = %+v, want [dup-1, other-1]", all)
	}
	gotSummary := e.statusSummary(now)
	wantSummary := fullScanStatusSummary(all, now)
	if !maps.Equal(gotSummary.Attempts, wantSummary.Attempts) {
		t.Fatalf("Attempts = %+v, want %+v", gotSummary.Attempts, wantSummary.Attempts)
	}
	if !maps.Equal(gotSummary.Publish, wantSummary.Publish) {
		t.Fatalf("Publish = %+v, want %+v", gotSummary.Publish, wantSummary.Publish)
	}
	if gotSummary.WatchHour != wantSummary.WatchHour || gotSummary.WatchDay != wantSummary.WatchDay {
		t.Fatalf("Watch = (%d, %d), want (%d, %d)", gotSummary.WatchHour, gotSummary.WatchDay, wantSummary.WatchHour, wantSummary.WatchDay)
	}
	if gotSummary.DayTokens != wantSummary.DayTokens || !maps.Equal(gotSummary.RepoDayTokens, wantSummary.RepoDayTokens) {
		t.Fatalf("DayTokens = (%d, %+v), want (%d, %+v)", gotSummary.DayTokens, gotSummary.RepoDayTokens, wantSummary.DayTokens, wantSummary.RepoDayTokens)
	}
	gotWindow := e.attemptsInWindow(now.Add(-24*time.Hour), now)
	wantWindow := fullScanWindow(all, now.Add(-24*time.Hour), now)
	if !reflect.DeepEqual(gotWindow, wantWindow) {
		t.Fatalf("attemptsInWindow = %+v, want %+v", gotWindow, wantWindow)
	}
}

func fullScanPRAttemptsPage(e *Engine, key state.PRKey, beforeID string, limit int) []AttemptView {
	end := len(e.order)
	if beforeID != "" {
		var ok bool
		if end, ok = e.attemptPositions[beforeID]; !ok {
			return []AttemptView{}
		}
	}
	want := key.String()
	out := make([]AttemptView, 0, min(end, 32))
	for i := end - 1; i >= 0 && (limit <= 0 || len(out) < limit); i-- {
		view := e.attempts[e.order[i]]
		if view == nil || view.PR != want {
			continue
		}
		out = append(out, view.displayAttempt())
	}
	return out
}

func TestPRAttemptsPageParity(t *testing.T) {
	assertParity := func(t *testing.T, e *Engine, keys []state.PRKey, cursors []string, limits []int) {
		t.Helper()
		for _, k := range keys {
			positions := e.attemptsByPR[k.String()]
			for i := 1; i < len(positions); i++ {
				if positions[i] <= positions[i-1] {
					t.Fatalf("attemptsByPR[%q] not strictly ascending: %v", k.String(), positions)
				}
			}
			for _, before := range cursors {
				for _, limit := range limits {
					got := e.prAttemptsPage(k, before, limit)
					want := fullScanPRAttemptsPage(e, k, before, limit)
					if got == nil {
						t.Fatalf("prAttemptsPage(%s, %q, %d) returned nil slice, want non-nil", k, before, limit)
					}
					if !reflect.DeepEqual(got, want) {
						t.Fatalf("prAttemptsPage(%s, %q, %d) mismatch:\ngot  = %+v\nwant = %+v", k, before, limit, got, want)
					}
				}
			}
		}
	}

	prA := state.NewPRKey("Org", "Repo", 1)
	prB := state.NewPRKey("Org", "Repo", 2)
	prC := state.NewPRKey("Org", "Repo", 3)
	prEmpty := state.NewPRKey("Org", "Repo", 99)

	t.Run("empty history", func(t *testing.T) {
		e := &Engine{attempts: map[string]*AttemptView{}, prs: map[state.PRKey]*prState{}}
		assertParity(t, e, []state.PRKey{prA, prEmpty}, []string{"", "missing"}, []int{-1, 0, 1, 10})
	})

	t.Run("single PR pagination", func(t *testing.T) {
		e := &Engine{attempts: map[string]*AttemptView{}, prs: map[state.PRKey]*prState{}}
		e.pr(prA)
		ids := []string{"a1", "a2", "a3", "a4", "a5"}
		for _, id := range ids {
			e.indexStartedAttempt(&AttemptView{ID: id, PR: prA.String(), Outcome: state.OutcomeSucceeded})
		}
		cursors := append([]string{"", "missing"}, ids...)
		assertParity(t, e, []state.PRKey{prA, prEmpty}, cursors, []int{-1, 0, 1, 2, 5, 10})
	})

	t.Run("multi PR interleaving and cross-PR cursors", func(t *testing.T) {
		e := &Engine{attempts: map[string]*AttemptView{}, prs: map[state.PRKey]*prState{}}
		for _, k := range []state.PRKey{prA, prB, prC} {
			e.pr(k)
		}
		seq := []struct {
			id string
			pr state.PRKey
		}{
			{"b0", prB},
			{"a1", prA},
			{"b1", prB},
			{"c1", prC},
			{"a2", prA},
			{"b2", prB},
			{"a3", prA},
			{"c2", prC},
		}
		cursors := []string{"", "unknown"}
		for _, item := range seq {
			e.indexStartedAttempt(&AttemptView{ID: item.id, PR: item.pr.String(), Outcome: state.OutcomeSucceeded})
			cursors = append(cursors, item.id)
		}
		assertParity(t, e, []state.PRKey{prA, prB, prC, prEmpty}, cursors, []int{-1, 0, 1, 2, 3, 10})
	})

	t.Run("duplicate ID re-indexing and eviction", func(t *testing.T) {
		e := &Engine{attempts: map[string]*AttemptView{}, prs: map[state.PRKey]*prState{}}
		for _, k := range []state.PRKey{prA, prB, prC} {
			e.pr(k)
		}
		e.indexStartedAttempt(&AttemptView{ID: "a1", PR: prA.String(), Outcome: state.OutcomeFailed})
		e.indexStartedAttempt(&AttemptView{ID: "b1", PR: prB.String(), Outcome: state.OutcomeSucceeded})
		e.indexStartedAttempt(&AttemptView{ID: "a2", PR: prA.String(), Outcome: state.OutcomeSucceeded})
		e.indexStartedAttempt(&AttemptView{ID: "c1", PR: prC.String(), Outcome: state.OutcomeSucceeded})

		// Re-index a1 under the same PR (evicts pos 0, appends at pos 4).
		e.indexStartedAttempt(&AttemptView{ID: "a1", PR: prA.String(), Outcome: state.OutcomeSucceeded})
		cursors := []string{"", "missing", "a1", "a2", "b1", "c1"}
		assertParity(t, e, []state.PRKey{prA, prB, prC}, cursors, []int{-1, 0, 1, 2, 5})

		// Re-index c1 under prA (evicts sole attempt of prC -> prC map entry deleted).
		e.indexStartedAttempt(&AttemptView{ID: "c1", PR: prA.String(), Outcome: state.OutcomeSucceeded})
		if _, exists := e.attemptsByPR[prC.String()]; exists {
			t.Fatalf("expected empty PR %s to be deleted from attemptsByPR", prC)
		}
		assertParity(t, e, []state.PRKey{prA, prB, prC}, cursors, []int{-1, 0, 1, 2, 5})

		// Direct eviction of remaining attempt for prB cleans up prB map key.
		e.evictAttemptAt(e.attemptPositions["b1"])
		if _, exists := e.attemptsByPR[prB.String()]; exists {
			t.Fatalf("expected evicted PR %s to be deleted from attemptsByPR", prB)
		}
		delete(e.attemptPositions, "b1")
		assertParity(t, e, []state.PRKey{prA, prB, prC}, cursors, []int{-1, 0, 1, 2, 5})
	})
}

func BenchmarkPRAttemptsPage(b *testing.B) {
	targetKey := state.NewPRKey("Owner", "TargetRepo", 7)
	for _, n := range []int{1_000, 25_000, 100_000} {
		e := &Engine{
			attempts: make(map[string]*AttemptView, n),
			prs:      make(map[state.PRKey]*prState, 64),
			events:   make(chan func(), 64),
			loopDone: make(chan struct{}),
		}
		targetPR := e.pr(targetKey)
		// Place 3 target PR attempts early/spread across global history.
		targetPositions := map[int]bool{0: true, n / 2: true, n - 10: true}
		for i := range n {
			pr := e.pr(state.NewPRKey("Owner", "NoiseRepo", (i%50)+1))
			if targetPositions[i] {
				pr = targetPR
			}
			a := &AttemptView{
				ID:      fmt.Sprintf("attempt-%06d", i),
				PR:      pr.key.String(),
				Outcome: state.OutcomeSucceeded,
			}
			e.indexStartedAttempt(a)
			e.indexFinishedAttempt(pr, a)
		}

		b.Run(fmt.Sprintf("prAttemptsPage/%d", n), func(b *testing.B) {
			b.ReportAllocs()
			for range b.N {
				page := e.prAttemptsPage(targetKey, "", 41)
				if len(page) != 3 {
					b.Fatalf("len(page) = %d, want 3", len(page))
				}
			}
		})

		done := make(chan struct{})
		go func() {
			defer close(done)
			for fn := range e.events {
				fn()
			}
		}()
		b.Run(fmt.Sprintf("PRAttempts/%d", n), func(b *testing.B) {
			b.ReportAllocs()
			for range b.N {
				page := e.PRAttempts(targetKey, "", 41)
				if len(page) != 3 {
					b.Fatalf("len(page) = %d, want 3", len(page))
				}
			}
		})
		close(e.events)
		<-done
		close(e.loopDone)
	}
}
