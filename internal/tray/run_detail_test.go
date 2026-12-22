package tray

import (
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
)

func TestRunDetailDecisionAndHistoricalResult(t *testing.T) {
	m := jobsModel(t, &fakeClient{})
	pr := errorPRView("o/r", 7, "first")
	failed := pr.Last
	failed.ErrorClass, failed.Error = policy.ErrClassGitHubTransient, "HTTP 503"
	pr.Current = &engine.RunStatus{State: "retry", Attempts: 1, LastFailure: failed, Latest: failed, Reason: string(policy.ReasonRetryBackoff)}
	v := ui.NewTester(func(c *ui.Context) {
		m.jobDetail(c, *failed, []engine.PRView{pr}, nil, nil)
	}, 480, 750)
	check := func(retry bool, want ...string) {
		t.Helper()
		v.Frame()
		for _, text := range append(want, "HTTP 503") {
			if !v.HasText(text) {
				t.Fatalf("missing %q in %q", text, v.Texts())
			}
		}
		for _, key := range []string{"jobRetryOriginal", "jobRerunCurrent"} {
			if v.HasText(m.Text(key)) != retry {
				t.Fatalf("%s visibility should be %t in %q", key, retry, v.Texts())
			}
		}
	}
	check(false, "Waiting for automatic retry", "Attempts made: 1", "Retry automatically after the wait")
	if v.HasText("Earliest") || v.HasText(m.Text("errClass_github_transient")) || v.HasText(m.Text("jobRetryCount")) {
		t.Fatalf("unexpected time or retry advice in %q", v.Texts())
	}
	pr.Current.NextAt = time.Date(2026, 1, 8, 15, 20, 0, 0, time.Local)
	check(false, "Earliest 2026-01-08 15:20:00")
	pr.Current = &engine.RunStatus{State: "failed", Attempts: 1, Latest: failed, LastFailure: failed}
	check(true, "Final failure")
	done := testAttempt("second", "o/r", 7, state.OutcomeSucceeded)
	pr.Last = &done
	pr.Current = &engine.RunStatus{State: "done", Attempts: 2, Latest: &done, LastFailure: failed}
	check(false, "Completed", "Attempts made: 2", "Last failure", "No retry needed")
	pr.Head = "newcommit"
	pr.Current = &engine.RunStatus{State: "verify", Reason: string(policy.ReasonAccessBlocked)}
	check(false, "Current commit newcommit", "Check repository access", "Awaiting verification")
	if v.HasText(m.Text("runLastFailure")) {
		t.Fatalf("new commit inherited failure in %q", v.Texts())
	}
	pr.Current = nil
	check(false, "Current status unknown", "Refresh or update the service")
}

func TestRunDetailPublicationUsesReviewEntry(t *testing.T) {
	m := jobsModel(t, &fakeClient{})
	a := testAttempt("publish", "o/r", 7, state.OutcomeSucceeded)
	a.Publish = &state.Publication{Status: "failed", Error: "receipt missing"}
	pr := testPRView("o/r", 7)
	pr.Current = &engine.RunStatus{State: "publish", Latest: &a, Attempts: 1}
	groups := []RepoGroup{{Repo: "o/r", Items: []PRItem{{Repo: "o/r", Number: 7, View: pr}}}}
	m.openJob(a)
	v := ui.NewTester(func(c *ui.Context) {
		m.jobDetail(c, a, []engine.PRView{pr}, groups, nil)
	}, 1164, 751)
	if !v.HasText("receipt missing") || v.HasText(m.Text("jobRetryOriginal")) {
		t.Fatalf("publication failure details = %q", v.Texts())
	}
	if err := v.Click(m.Text("reconcileDraft")); err != nil || m.selectedAttempt.ID != "" {
		t.Fatalf("open PR for publication check: %v, selected %q", err, m.selectedAttempt.ID)
	}
}

func TestRunDetailStateTranslations(t *testing.T) {
	for _, language := range []string{"zh", "en", "ja"} {
		for _, state := range []string{"candidate", "ci", "verify", "github", "retry", "running", "done", "failed", "publish", "filtered", "unknown"} {
			for _, key := range []string{"runState_" + state, "runNext_" + state} {
				if key == "runNext_publish" {
					key = "reconcileDraft"
				}
				if stringTable[language][key] == "" {
					t.Errorf("missing %s in %s", key, language)
				}
			}
		}
	}
}

func TestRunDetailLegacyWait(t *testing.T) {
	m := jobsModel(t, &fakeClient{})
	pr := errorPRView("o/r", 7, "legacy")
	pr.Action, pr.Reason = policy.ActionWait, "github_read_server"
	v := ui.NewTester(func(c *ui.Context) { m.jobDetail(c, *pr.Last, []engine.PRView{pr}, nil, nil) }, 480, 750)
	for _, wait := range []bool{true, false} {
		if !wait {
			pr.Action, pr.Reason = policy.ActionIdle, policy.ReasonFailed
		}
		v.Frame()
		if !v.HasText(m.Text("runNext_unknown")) || canRetryPR(pr) == wait || v.HasText(m.Text("jobRetryOriginal")) == wait || v.HasText(m.Text("jobRerunCurrent")) == wait {
			t.Errorf("wait=%v: %q", wait, v.Texts())
		}
	}
}
