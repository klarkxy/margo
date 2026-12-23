package tray

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/state"
)

func TestCurrentPRStatusVersusFailedAttempt(t *testing.T) {
	first := testAttempt("first", "o/r", 7, state.OutcomeFailed)
	first.Error = "503 Service Unavailable"
	done := testAttempt("second", "o/r", 7, state.OutcomeSucceeded)
	pr := testPRView("o/r", 7)
	pr.Last = &first
	history := []engine.AttemptView{first}
	m := &Model{online: true, status: api.Status{Language: "en"}}
	list := func(c *ui.Context) {
		ui.Column(c).Fill().Children(func() { m.jobsQueue(c, history, []engine.PRView{pr}, nil, nil) })
	}
	for _, phase := range []string{"github", "retry", "done"} {
		pr.Current = &engine.RunStatus{State: phase, LastFailure: &first, Latest: &first, Attempts: 1}
		if phase == "retry" {
			pr.Current.NextAt = time.Date(2030, 1, 2, 3, 4, 5, 0, time.Local)
		}
		if phase == "done" {
			pr.Current.Latest, pr.Current.Attempts = &done, 2
			pr.Last = &done
		}
		m.queueFilter = queueFilterAll
		v := ui.NewTester(list, 480, 750)
		if _, retry := v.AccessByRole(ui.RoleButton, m.Text("jobRetryShort")); retry || !v.HasText(m.runStateLabel(phase)) || v.HasText(first.Error) {
			t.Fatalf("%s current row: %q", phase, v.Texts())
		}
		m.queueFilter = queueFilterFailed
		v.Frame()
		if !v.HasText(m.Text("qNoJobs")) || v.HasText(pr.Title) {
			t.Fatalf("%s leaked into failed filter: %q", phase, v.Texts())
		}
		m.queueFilter = queueFilterHistory
		v.Frame()
		if _, retry := v.AccessByRole(ui.RoleButton, m.Text("jobRetryShort")); retry ||
			!slices.Contains(v.Texts(), first.Error) || !v.HasText(attemptStatusText(m, first)) ||
			strings.Contains(strings.Join(v.Texts(), "\n"), m.Text("jobRetryShort")) {
			t.Fatalf("%s history: %q", phase, v.Texts())
		}
	}
	m.queueFilter = queueFilterDone
	v := ui.NewTester(list, 480, 750)
	if err := v.Click(pr.Title); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if m.selectedAttempt.ID != done.ID {
		t.Fatalf("current row selected %q, want latest outside the page", m.selectedAttempt.ID)
	}
	m.queueFilter = queueFilterHistory
	v.Frame()
	if err := v.Click(pr.Title); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	history = []engine.AttemptView{done}
	v.Frame()
	if m.selectedAttempt.ID != first.ID {
		t.Fatalf("selected %q after history changed, want first", m.selectedAttempt.ID)
	}
	m.queueFilter = queueFilterDone
	v.Frame()
	if err := v.Click(pr.Title); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	history = nil
	v.Frame()
	if m.selectedAttempt.ID != done.ID {
		t.Fatalf("selected %q after page change, want second", m.selectedAttempt.ID)
	}
	pr.Head = "new"
	if queueLatest(pr) != nil {
		t.Fatal("new head linked to old attempt")
	}
}

func TestQueueCurrentCountsIgnoreHistory(t *testing.T) {
	history := make([]engine.AttemptView, 327)
	for i := range history {
		history[i] = testAttempt(fmt.Sprint(i), "o/r", i+1, state.OutcomeFailed)
	}
	prs := make([]engine.PRView, 248)
	for i := range prs {
		prs[i] = testPRView("o/r", i+1)
		prs[i].Current = &engine.RunStatus{State: "candidate"}
	}
	for i, phase := range []string{"running", "ci", "retry", "verify", "github"} {
		prs[i].Current.State = phase
	}
	if got := activeRunCount(history, prs); got != 248 {
		t.Fatalf("active = %d, want 248", got)
	}
	for i, phase := range []string{"failed", "done", "publish", "unknown", "filtered"} {
		prs[i].Current.State = phase
	}
	prs[5].Current = nil
	prs[5].Last = &history[5]
	if got := activeRunCount(append(history, testRunningAttempt("running", "o/r", 6)), prs); got != 242 {
		t.Fatalf("active = %d, want 242", got)
	}
	for i, pr := range prs {
		if matchesQueueFilter(pr, queueFilterFailed) != (i == 0) || matchesQueueFilter(pr, queueFilterDone) != (i == 1) {
			t.Fatalf("incorrect terminal filter for %s", pr.Key.String())
		}
	}
	if queueState(prs[5]) != "unknown" {
		t.Fatal("legacy service inferred a decision from history")
	}
}

func TestQueueRunningAndWaitingFilterSeparation(t *testing.T) {
	runningAttempt := testRunningAttempt("run-1", "o/r", 1)
	runningPR := testPRView("o/r", 1)
	runningPR.Title = "Running review PR"
	runningPR.Running = &runningAttempt
	runningPR.Current = &engine.RunStatus{State: "running", Latest: &runningAttempt, Attempts: 1}

	waitingStates := []struct {
		num   int
		state string
		title string
	}{
		{2, "candidate", "Candidate queued PR"},
		{3, "ci", "Waiting CI PR"},
		{4, "verify", "Waiting verify PR"},
		{5, "github", "Waiting GitHub PR"},
		{6, "retry", "Waiting retry PR"},
	}
	prs := []engine.PRView{runningPR}
	for _, w := range waitingStates {
		pr := testPRView("o/r", w.num)
		pr.Title = w.title
		pr.Current = &engine.RunStatus{State: w.state}
		prs = append(prs, pr)
	}
	failedPR := errorPRView("o/r", 7, "fail-7")
	failedPR.Title = "Failed PR"
	failedPR.Current = &engine.RunStatus{State: "failed", Latest: failedPR.Last, LastFailure: failedPR.Last}
	donePR := testPRView("o/r", 8)
	donePR.Title = "Done PR"
	donePR.Current = &engine.RunStatus{State: "done"}
	prs = append(prs, failedPR, donePR)

	if got := activeRunCount(nil, prs); got != 1+len(waitingStates) {
		t.Fatalf("activeRunCount = %d, want %d", got, 1+len(waitingStates))
	}

	for _, lang := range []string{"zh", "en", "ja"} {
		t.Run(lang, func(t *testing.T) {
			m := &Model{online: true, status: api.Status{Language: lang}}
			list := func(c *ui.Context) {
				ui.Column(c).Fill().Children(func() { m.jobsQueue(c, nil, prs, nil, nil) })
			}
			v := ui.NewTester(list, 360, 750)
			for _, key := range []string{"qAllJobs", "qRunning", "qWaiting", "filterError", "qDone"} {
				visibleLabel(t, v, m.Text(key), 360, 750)
			}

			if err := v.Click(m.Text("qRunning")); err != nil {
				t.Fatalf("click running filter: %v; texts=%q", err, v.Texts())
			}
			v.Frame()
			if m.queueFilter != queueFilterRunning {
				t.Fatalf("queueFilter = %d, want %d", m.queueFilter, queueFilterRunning)
			}
			if !v.HasText(runningPR.Title) {
				t.Fatalf("running filter missing running PR: %q", v.Texts())
			}
			for _, w := range waitingStates {
				if v.HasText(w.title) {
					t.Fatalf("running filter leaked waiting state %q: %q", w.state, v.Texts())
				}
			}
			if v.HasText(failedPR.Title) || v.HasText(donePR.Title) {
				t.Fatalf("running filter leaked terminal PR: %q", v.Texts())
			}

			if err := v.Click(m.Text("qWaiting")); err != nil {
				t.Fatalf("click waiting filter: %v; texts=%q", err, v.Texts())
			}
			v.Frame()
			if m.queueFilter != queueFilterWaiting {
				t.Fatalf("queueFilter = %d, want %d", m.queueFilter, queueFilterWaiting)
			}
			if v.HasText(runningPR.Title) {
				t.Fatalf("waiting filter leaked running PR: %q", v.Texts())
			}
			for _, w := range waitingStates {
				if !v.HasText(w.title) {
					t.Fatalf("waiting filter missing %q PR: %q", w.state, v.Texts())
				}
			}
			if v.HasText(failedPR.Title) || v.HasText(donePR.Title) {
				t.Fatalf("waiting filter leaked terminal PR: %q", v.Texts())
			}
		})
	}
}
