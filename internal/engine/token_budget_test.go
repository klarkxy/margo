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
		{Name: "o/r1", Path: t.TempDir(), Watch: true, TokensPerDay: 1000},
		{Name: "o/r2", Path: t.TempDir(), Watch: true},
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

func TestEngineTokenBudgetSurvivesRestartRecovery(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.Debounce = "1ms"
	h.cfg.Watch.Limits.TokensPerDay = 1000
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
	if pv == nil || pv.Action != policy.ActionWait || pv.Reason != policy.ReasonTokenBudgetGlobal {
		t.Fatalf("recovered budget PR view = %+v, want wait/token_budget_global", pv)
	}

	if _, err := h.engine.Request(context.Background(), state.NewPRKey("o", "r", 1), state.ReviewParams{}, "test"); err != nil {
		t.Fatalf("manual request failed: %v", err)
	}
	manual := h.awaitStarted()
	if manual.Trigger != policy.TriggerManual {
		t.Fatalf("trigger = %v, want manual", manual.Trigger)
	}
	h.finishAndWait(manual.ID, ExecResult{Draft: draftFor("o", "r", 1, "aaa111")})
}
