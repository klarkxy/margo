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
		name    string
		attempt engine.AttemptView
		want    string
	}{
		{
			name: "running stage and elapsed",
			attempt: func() engine.AttemptView {
				a := testRunningAttempt("a1", "o/r", 7)
				a.Stage = "review"
				a.StartedAt = now.Add(-90 * time.Second)
				return a
			}(),
			want: "review · 1m30s",
		},
		{
			name: "failure outcome error retry model",
			attempt: func() engine.AttemptView {
				a := testAttempt("a2", "o/r", 7, state.OutcomeFailed)
				a.Error = "first line\nsecond line"
				a.Retry = 2
				a.Model = "provider/model-x"
				return a
			}(),
			want: state.OutcomeFailed + " · first line · Retry: 2 · model-x",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := queueAttemptDetail(m, tc.attempt, now); got != tc.want {
				t.Errorf("queue detail = %q, want %q", got, tc.want)
			}
		})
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

func TestAttemptRowShowsCancelForRunningAndRetryForError(t *testing.T) {
	m := &Model{status: api.Status{Language: "en"}}
	m.SetWindowVisible(true)
	for _, tc := range []struct {
		name    string
		attempt engine.AttemptView
		button  string
	}{
		{"running", testRunningAttempt("run", "o/r", 7), "cancel"},
		{"error", testAttempt("err", "o/r", 7, state.OutcomeFailed), "retry"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			view := ui.NewTester(func(c *ui.Context) { m.attemptRow(c, tc.attempt, true) }, 640, 120)
			if _, ok := view.AccessByRole(ui.RoleButton, m.Text(tc.button)); !ok {
				t.Errorf("missing %s button", tc.button)
			}
		})
	}
}
