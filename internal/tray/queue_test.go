package tray

import (
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
)

func TestAttemptDurationAndStatusText(t *testing.T) {
	now := time.Date(2030, 1, 2, 3, 4, 5, 0, time.Local)
	running := testRunningAttempt("a1", "o/r", 7)
	running.StartedAt = now.Add(-90 * time.Second)
	if got := attemptDurationText(running, now); got != "1m30s" {
		t.Errorf("running duration = %q, want 1m30s", got)
	}
	finished := testAttempt("a2", "o/r", 7, state.OutcomeSucceeded)
	finished.StartedAt = now.Add(-2 * time.Minute)
	finished.FinishedAt = now.Add(-30 * time.Second)
	if got := attemptDurationText(finished, now); got != "1m30s" {
		t.Errorf("finished duration = %q, want 1m30s", got)
	}
	if got := attemptDurationText(engine.AttemptView{}, now); got != "" {
		t.Errorf("attempt without a start time duration = %q, want empty", got)
	}

	for _, lang := range []string{"en", "zh", "ja"} {
		ml := &Model{status: api.Status{Language: lang}}
		for _, outcome := range []string{state.OutcomeTimedOut, state.OutcomeSuperseded, state.OutcomeStopped, state.OutcomeInterrupted} {
			got := attemptStatusText(ml, engine.AttemptView{Outcome: outcome})
			if got == "" || got == outcome || got == "TIMED_OUT" || got == "SUPERSEDED" {
				t.Errorf("lang=%s outcome=%s gave unlocalized %q", lang, outcome, got)
			}
		}
	}
}

func TestAttemptRowsMoveRetryFromPRDetailToQueue(t *testing.T) {
	m := &Model{status: api.Status{Language: "en"}}
	m.SetWindowVisible(true)
	running := testRunningAttempt("run", "o/r", 7)
	latestErr := testAttempt("err-latest", "o/r", 7, state.OutcomeFailed)
	oldErr := testAttempt("err-old", "o/r", 7, state.OutcomeFailed)
	succeeded := testAttempt("ok", "o/r", 7, state.OutcomeSucceeded)

	runningItem := PRItem{Repo: "o/r", Number: 7, Attempts: []engine.AttemptView{running}}
	runListView := ui.NewTester(func(c *ui.Context) { m.attemptList(c, runningItem) }, 640, 120)
	if _, ok := runListView.AccessByRole(ui.RoleButton, m.Text("cancel")); ok {
		t.Error("read-only PR detail attemptList must not render cancel button")
	}

	errPR := testPRView("o/r", 7)
	errPR.Last = &latestErr
	errPR.Current = &engine.RunStatus{State: "failed", Latest: &latestErr, LastFailure: &latestErr, Attempts: 2}
	itemWithLatestErr := PRItem{Repo: "o/r", Number: 7, View: errPR, Attempts: []engine.AttemptView{latestErr, oldErr}}
	listView := ui.NewTester(func(c *ui.Context) { m.attemptList(c, itemWithLatestErr) }, 640, 260)
	if _, ok := listView.AccessByRole(ui.RoleButton, m.Text("retry")); ok {
		t.Error("PR detail attempt history still shows a retry button")
	}
	queueView := ui.NewTester(func(c *ui.Context) { m.queuePRCard(c, errPR, true, false) }, 640, 140)
	if _, ok := queueView.AccessByRole(ui.RoleButton, m.Text("jobRetryShort")); ok {
		t.Error("read-only queue card must not render inline retry button")
	}
	if canRetryAttempt(oldErr, errPR) {
		t.Error("historical failed attempt should not be retryable")
	}

	runningPR := testPRView("o/r", 7)
	runningPR.Running = &running
	runningPR.Last = &latestErr
	if canRetryAttempt(latestErr, runningPR) {
		t.Error("failed attempt should not be retryable while PR is running")
	}
	succeededPR := testPRView("o/r", 7)
	succeededPR.Last = &succeeded
	if canRetryAttempt(latestErr, succeededPR) {
		t.Error("failed attempt should not be retryable after PR succeeded")
	}

	watchQueued := testPRView("o/r", 8)
	watchQueued.Action = policy.ActionRun
	qWatchView := ui.NewTester(func(c *ui.Context) { m.queuePRCard(c, watchQueued, false, false) }, 640, 120)
	if _, ok := qWatchView.AccessByRole(ui.RoleButton, m.Text("cancel")); ok {
		t.Error("watch-queued PR should not show no-op cancel button in queue")
	}
	manualQueued := testPRView("o/r", 9)
	manualQueued.Request = &state.Request{Via: "tray"}
	manualQueued.Current = &engine.RunStatus{State: "candidate"}
	qManualView := ui.NewTester(func(c *ui.Context) { m.queuePRCard(c, manualQueued, false, false) }, 640, 120)
	if _, ok := qManualView.AccessByRole(ui.RoleButton, m.Text("cancel")); ok {
		t.Error("read-only queue should not show cancel button")
	}
}
