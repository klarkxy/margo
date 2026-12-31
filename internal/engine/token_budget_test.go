package engine

import (
	"context"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

func (e *Engine) dailyTokenUsage(now time.Time, repo string) (globalUsed, repoUsed int64) {
	b := e.dailyTokenBudget(now, repo)
	return b.GlobalUsed, b.RepoUsed
}

func TestEngineTokenBudgetGlobalBlocksAndResetsAtMidnight(t *testing.T) {
	h := newHarness(t)
	h.cfg.Concurrency = 1
	h.cfg.Watch.Debounce = "1ms"
	h.cfg.Watch.Limits.TokensPerDay = 1000
	h.watcher.results = []watch.Result{
		{Me: "me", Outcome: &watch.PollOutcome{}, Repos: []watch.RepoPulls{
			{Repo: "o/r1", Owner: "o", RepoName: "r1", Pulls: []gh.Pull{openPull(1, "me", "h1")}},
			{Repo: "o/r2", Owner: "o", RepoName: "r2", Pulls: []gh.Pull{openPull(2, "me", "h2")}},
			{Repo: "o/r3", Owner: "o", RepoName: "r3", Pulls: []gh.Pull{openPull(3, "me", "h3")}},
		}},
	}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)

	first := h.awaitStarted()
	h.finishAndWait(first.ID, ExecResult{
		Draft: draftFor(first.PR.Owner, first.PR.Repo, first.PR.Number, first.Head),
		Usage: &state.Usage{UncachedInput: 600, Output: 400},
	})
	h.expectNoStart()

	_, nextDay := policy.DayWindow(h.clock.Now())
	var blocked []*PRView
	for _, pv := range h.engine.Snapshot().PRs {
		if pv.Key == first.PR {
			continue
		}
		if pv.Action != policy.ActionWait || pv.Reason != policy.ReasonTokenBudgetGlobal || !pv.At.Equal(nextDay) {
			t.Fatalf("PR %s = %+v, want wait/token_budget_global at %v", pv.Key, pv, nextDay)
		}
		blocked = append(blocked, pv)
	}
	if len(blocked) != 2 {
		t.Fatalf("expected 2 blocked PRs, got %d", len(blocked))
	}

	manualTarget := blocked[0].Key
	if _, err := h.engine.Request(context.Background(), manualTarget, state.ReviewParams{}, "test"); err != nil {
		t.Fatalf("manual request failed: %v", err)
	}
	manual := h.awaitStarted()
	if manual.PR != manualTarget || manual.Trigger != policy.TriggerManual {
		t.Fatalf("manual attempt = %+v, want manual on %s", manual, manualTarget)
	}
	h.finishAndWait(manual.ID, ExecResult{
		Draft: draftFor(manual.PR.Owner, manual.PR.Repo, manual.PR.Number, manual.Head),
		Usage: &state.Usage{UncachedInput: 300, Output: 100},
	})
	h.expectNoStart()

	remaining := blocked[1].Key
	h.advance(nextDay.Sub(h.clock.Now()) + time.Second)
	afterMidnight := h.awaitStarted()
	if afterMidnight.PR != remaining || afterMidnight.Trigger != policy.TriggerWatch {
		t.Fatalf("after midnight attempt = %+v, want watch on %s", afterMidnight, remaining)
	}
	h.finishAndWait(afterMidnight.ID, ExecResult{
		Draft: draftFor(afterMidnight.PR.Owner, afterMidnight.PR.Repo, afterMidnight.PR.Number, afterMidnight.Head),
	})
}

func TestEngineTokenBudgetRepoBlocksOnlyTargetRepo(t *testing.T) {
	h := newHarness(t)
	h.cfg.Concurrency = 1
	h.cfg.Watch.Debounce = "1ms"
	h.cfg.Repos = []store.RepoConfig{
		{Name: "o/r1", Watch: true, TokensPerDay: 1000},
		{Name: "o/r2", Watch: true},
	}
	h.watcher.results = []watch.Result{
		{Me: "me", Outcome: &watch.PollOutcome{}, Repos: []watch.RepoPulls{
			{Repo: "o/r1", Owner: "o", RepoName: "r1", Pulls: []gh.Pull{
				openPull(1, "me", "h1"),
				openPull(2, "me", "h2"),
			}},
			{Repo: "o/r2", Owner: "o", RepoName: "r2", Pulls: []gh.Pull{
				openPull(1, "me", "h3"),
			}},
		}},
	}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)

	first := h.awaitStarted()
	if first.PR != state.NewPRKey("o", "r1", 1) {
		t.Fatalf("first PR = %s, want o/r1#1", first.PR)
	}
	h.finishAndWait(first.ID, ExecResult{
		Draft: draftFor("o", "r1", 1, "h1"),
		Usage: &state.Usage{UncachedInput: 800, Output: 200},
	})

	second := h.awaitStarted()
	if second.PR != state.NewPRKey("o", "r2", 1) {
		t.Fatalf("second PR = %s, want o/r2#1 while o/r1#2 is budget-blocked", second.PR)
	}
	h.finishAndWait(second.ID, ExecResult{
		Draft: draftFor("o", "r2", 1, "h3"),
	})
	h.expectNoStart()

	var blockedPR *PRView
	for _, pv := range h.engine.Snapshot().PRs {
		if pv.Key == state.NewPRKey("o", "r1", 2) {
			blockedPR = pv
		}
	}
	if blockedPR == nil || blockedPR.Action != policy.ActionWait || blockedPR.Reason != policy.ReasonTokenBudgetRepo {
		t.Fatalf("o/r1#2 view = %+v, want wait/token_budget_repo", blockedPR)
	}
}

func TestEngineTokenBudgetSharedAcrossOwner(t *testing.T) {
	h := newHarness(t)
	h.cfg.Concurrency = 1
	h.cfg.Watch.Debounce = "1ms"
	h.cfg.Owners = []store.OwnerConfig{{Name: "Acme", TokensPerDay: 1000}}
	h.watcher.results = []watch.Result{
		{Me: "me", Outcome: &watch.PollOutcome{}, Repos: []watch.RepoPulls{
			{Repo: "acme/a", Owner: "acme", RepoName: "a", Pulls: []gh.Pull{openPull(1, "me", "h1")}},
			{Repo: "acme/b", Owner: "acme", RepoName: "b", Pulls: []gh.Pull{openPull(2, "me", "h2")}},
			{Repo: "acme/c", Owner: "acme", RepoName: "c", Pulls: []gh.Pull{openPull(3, "me", "h3")}},
			{Repo: "acmez/d", Owner: "acmez", RepoName: "d", Pulls: []gh.Pull{openPull(4, "me", "h4")}},
		}},
	}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)
	for _, repo := range []string{"a", "b", "d"} {
		a := h.awaitStarted()
		if a.PR.Repo != repo {
			t.Fatalf("started %v, want repository %s", a.PR, repo)
		}
		h.finishAndWait(a.ID, ExecResult{
			Draft: draftFor(a.PR.Owner, repo, a.PR.Number, a.Head),
			Usage: &state.Usage{UncachedInput: 300, CacheRead: 100, Output: 100},
		})
	}
	h.expectNoStart()
	key := state.NewPRKey("acme", "c", 3)
	_, midnight := policy.DayWindow(h.clock.Now())
	var blocked *PRView
	for _, pr := range h.engine.Snapshot().PRs {
		if pr.Key == key {
			blocked = pr
		}
	}
	if blocked == nil || blocked.Action != policy.ActionWait || blocked.Reason != policy.ReasonTokenBudgetOwner || !blocked.At.Equal(midnight) {
		t.Fatalf("expected owner wait until %v, got %+v", midnight, blocked)
	}
	s := h.engine.StatusSummary(h.clock.Now())
	if s.DayTokens != 1500 || s.OwnerDayTokens["acme"] != 1000 || s.OwnerDayTokens["acmez"] != 500 {
		t.Fatalf("incorrect owner attribution: %+v", s)
	}
	h.advance(midnight.Sub(h.clock.Now()) + time.Second)
	a := h.awaitStarted()
	if a.PR != key || a.Trigger != policy.TriggerWatch {
		t.Fatalf("unexpected job after reset: %+v", a)
	}
	h.finishAndWait(a.ID, ExecResult{Draft: draftFor(key.Owner, key.Repo, key.Number, a.Head)})
}

func TestEngineTokenBudgetSurvivesRestartRecovery(t *testing.T) {
	t.Run("global", func(t *testing.T) { checkRecoveredTokenBudget(t, policy.ReasonTokenBudgetGlobal) })
	t.Run("owner", func(t *testing.T) { checkRecoveredTokenBudget(t, policy.ReasonTokenBudgetOwner) })
}

func checkRecoveredTokenBudget(t *testing.T, reason policy.Reason) {
	h := newHarness(t)
	h.cfg.Watch.Debounce = "1ms"
	if reason == policy.ReasonTokenBudgetOwner {
		h.cfg.Owners = []store.OwnerConfig{{Name: "O", TokensPerDay: 1000}}
	} else {
		h.cfg.Watch.Limits.TokensPerDay = 1000
	}
	now := h.clock.Now()

	for _, seed := range []struct {
		id    string
		at    time.Time
		usage state.Usage
	}{
		{"0000000000001old", now.Add(-49 * time.Hour), state.Usage{UncachedInput: 5000}},
		{"0000000000002day", now.Add(-time.Hour), state.Usage{UncachedInput: 700, Output: 300}},
	} {
		if err := h.store.AppendAttempt(state.AttemptEvent{
			Ev: state.EvStarted, ID: seed.id, At: seed.at, PR: "o/prev#1", Head: "old", Trigger: "watch",
		}); err != nil {
			t.Fatal(err)
		}
		u := seed.usage
		if err := h.store.AppendAttempt(state.AttemptEvent{
			Ev: state.EvFinished, ID: seed.id, At: seed.at.Add(time.Minute), PR: "o/prev#1", Outcome: state.OutcomeSucceeded, Usage: &u,
		}); err != nil {
			t.Fatal(err)
		}
	}

	h.watcher.results = []watch.Result{
		pullResult("o/r", "o", "r", openPull(1, "me", "aaa111")),
	}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)
	h.expectNoStart()

	var pv *PRView
	for _, p := range h.engine.Snapshot().PRs {
		if p.Key == state.NewPRKey("o", "r", 1) {
			pv = p
		}
	}
	if pv == nil || pv.Action != policy.ActionWait || pv.Reason != reason {
		t.Fatalf("recovered budget PR view = %+v, want wait/%s", pv, reason)
	}

	if _, err := h.engine.Request(context.Background(), state.NewPRKey("o", "r", 1), state.ReviewParams{}, "test"); err != nil {
		t.Fatalf("manual request failed: %v", err)
	}
	manual := h.awaitStarted()
	if manual.Trigger != policy.TriggerManual {
		t.Fatalf("trigger = %v, want manual", manual.Trigger)
	}
	h.finishAndWait(manual.ID, ExecResult{Draft: draftFor("o", "r", 1, "aaa111"), Usage: &state.Usage{Output: 25}})
	if got := h.engine.StatusSummary(h.clock.Now()).OwnerDayTokens["o"]; got != 1025 {
		t.Fatalf("owner usage after recovery and manual review = %d, want 1025", got)
	}
}
