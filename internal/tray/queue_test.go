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

func TestQueueAttemptDetail(t *testing.T) {
	m := &Model{status: api.Status{Language: "en"}}
	now := time.Date(2030, 1, 2, 3, 4, 5, 0, time.Local)
	for _, tc := range []struct {
		name           string
		attempt        engine.AttemptView
		includeStage   bool
		includeElapsed bool
		want           string
	}{
		{
			name: "queue card running omits elapsed shown in header",
			attempt: func() engine.AttemptView {
				a := testRunningAttempt("a1", "o/r", 7)
				a.Stage = "review"
				a.StartedAt = now.Add(-90 * time.Second)
				return a
			}(),
			includeStage:   true,
			includeElapsed: false,
			want:           "review",
		},
		{
			name: "attempt row running omits stage pill shown in header",
			attempt: func() engine.AttemptView {
				a := testRunningAttempt("a1", "o/r", 7)
				a.Stage = "review"
				a.StartedAt = now.Add(-90 * time.Second)
				return a
			}(),
			includeStage:   false,
			includeElapsed: true,
			want:           "1m30s",
		},
		{
			name: "failure omits duplicate error and outcome text",
			attempt: func() engine.AttemptView {
				a := testAttempt("a2", "o/r", 7, state.OutcomeFailed)
				a.Error = "first line\nsecond line"
				a.Retry = 2
				a.Model = "provider/model-x"
				return a
			}(),
			includeStage:   true,
			includeElapsed: false,
			want:           "Retry: 2 · model-x",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := queueAttemptDetail(m, tc.attempt, now, tc.includeStage, tc.includeElapsed); got != tc.want {
				t.Errorf("queue detail = %q, want %q", got, tc.want)
			}
		})
	}

	// Outcome labels are localized across languages instead of raw enum strings.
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

func TestQueueEntriesAndFilters(t *testing.T) {
	now := time.Now()
	queued := testPRView("o/r", 7)
	queued.Request = &state.Request{Via: "tray"}
	queued.Action = policy.ActionWait
	queued.Reason = policy.ReasonManualRequest
	retrying := testPRView("o/r", 8)
	retrying.Reason = policy.ReasonRetryBackoff
	retrying.At = now.Add(time.Minute)
	running := testRunningAttempt("run", "o/r", 9)
	done := testAttempt("done", "o/r", 10, state.OutcomeSucceeded)
	failed := testAttempt("failed", "o/r", 11, state.OutcomeFailed)
	publishFailedAttempt := testAttempt("pubfail", "o/r", 12, state.OutcomeSucceeded)
	publishFailedAttempt.DraftID = "d1"
	publishFailedAttempt.Publish = &state.Publication{Status: "failed", Error: "post failed"}

	entries := queueEntries([]engine.AttemptView{done, running, failed, publishFailedAttempt}, []engine.PRView{queued, retrying})
	if len(entries) != 6 || entries[0].pr == nil || entries[1].pr == nil || entries[2].attempt == nil {
		t.Fatalf("queue entries not ordered as PR rows then attempts: %#v", entries)
	}
	resolved := map[string]bool{}
	for _, tc := range []struct {
		filter int
		want   int
	}{
		{0, 6}, {1, 1}, {2, 2}, {3, 2}, {4, 2},
	} {
		got := 0
		for _, entry := range entries {
			if matchesQueueFilter(entry, tc.filter, resolved) {
				got++
			}
		}
		if got != tc.want {
			t.Errorf("filter %d matched %d entries, want %d", tc.filter, got, tc.want)
		}
	}
	resolved["d1"] = true
	if matchesQueueFilter(queueEntry{attempt: &publishFailedAttempt}, 3, resolved) {
		t.Error("resolved publish failure still matched the error filter")
	}
}

func TestAttemptRowShowsCancelForRunningAndRetryOnlyForLatestRelevantError(t *testing.T) {
	m := &Model{status: api.Status{Language: "en"}}
	m.SetWindowVisible(true)
	running := testRunningAttempt("run", "o/r", 7)
	latestErr := testAttempt("err-latest", "o/r", 7, state.OutcomeFailed)
	oldErr := testAttempt("err-old", "o/r", 7, state.OutcomeFailed)
	succeeded := testAttempt("ok", "o/r", 7, state.OutcomeSucceeded)

	// Running attempt shows cancel.
	runView := ui.NewTester(func(c *ui.Context) { m.attemptRow(c, running, true, false) }, 640, 120)
	if _, ok := runView.AccessByRole(ui.RoleButton, m.Text("cancel")); !ok {
		t.Error("missing cancel button for running attempt")
	}

	// Latest relevant error shows retry; historical error does not.
	errPR := testPRView("o/r", 7)
	errPR.Last = &latestErr
	itemWithLatestErr := PRItem{Repo: "o/r", Number: 7, View: errPR, Attempts: []engine.AttemptView{latestErr, oldErr}}
	listView := ui.NewTester(func(c *ui.Context) { m.attemptList(c, itemWithLatestErr) }, 640, 260)
	if _, ok := listView.AccessByRole(ui.RoleButton, m.Text("retry")); !ok {
		t.Error("missing retry button on latest relevant error attempt")
	}
	if canRetryAttempt(oldErr, errPR, nil) {
		t.Error("historical failed attempt should not be retryable")
	}

	// Once PR is running or succeeded, failed attempt is not retryable.
	runningPR := testPRView("o/r", 7)
	runningPR.Running = &running
	runningPR.Last = &latestErr
	if canRetryAttempt(latestErr, runningPR, nil) {
		t.Error("failed attempt should not be retryable while PR is running")
	}
	succeededPR := testPRView("o/r", 7)
	succeededPR.Last = &succeeded
	if canRetryAttempt(latestErr, succeededPR, nil) {
		t.Error("failed attempt should not be retryable after PR succeeded")
	}

	// queuePRCard gates Cancel on Running != nil || Request != nil.
	watchQueued := testPRView("o/r", 8)
	watchQueued.Action = policy.ActionRun
	qWatchView := ui.NewTester(func(c *ui.Context) { m.queuePRCard(c, watchQueued, false) }, 640, 120)
	if _, ok := qWatchView.AccessByRole(ui.RoleButton, m.Text("cancel")); ok {
		t.Error("watch-queued PR should not show no-op cancel button in queue")
	}
	manualQueued := testPRView("o/r", 9)
	manualQueued.Request = &state.Request{Via: "tray"}
	qManualView := ui.NewTester(func(c *ui.Context) { m.queuePRCard(c, manualQueued, false) }, 640, 120)
	if _, ok := qManualView.AccessByRole(ui.RoleButton, m.Text("cancel")); !ok {
		t.Error("manual-requested PR should show cancel button in queue")
	}
}
