package tray

import (
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func closedJobPR(repo string, number int, title string) engine.PRView {
	view := testPRView(repo, number)
	view.State = "closed"
	view.Reason = policy.ReasonClosed
	view.Eligible = false
	view.Title = title
	return view
}

func openJobDetailModel(t *testing.T, width, height int, attempt engine.AttemptView, pr engine.PRView) (*Model, *ui.Tester) {
	t.Helper()
	m := NewModel(&fakeClient{
		status:   api.Status{Language: "en"},
		attempts: []engine.AttemptView{attempt},
		prs:      []engine.PRView{pr},
	})
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.SetWBMode(wbModeJobs)
	v := ui.NewTester(m.View, width, height)
	if err := v.Click(pr.Title); err != nil {
		t.Fatalf("click job card: %v; texts=%q", err, v.Texts())
	}
	v.Frame()
	if m.selectedAttempt != attempt.ID {
		t.Fatalf("selected attempt = %q, want %q", m.selectedAttempt, attempt.ID)
	}
	return m, v
}

func TestJobsClickClosedPRAttemptOpensJobDetailWide(t *testing.T) {
	attempt := testAttempt("job-205", "klarkxy/margo", 205, state.OutcomeSucceeded)
	attempt.Model = "magpie/klarkxy/deepseek-v4.1-flash"
	attempt.ModelSource = "route external-contributors"
	pr := closedJobPR("klarkxy/margo", 205, "fix: merged pull request")
	_, v := openJobDetailModel(t, 1180, 760, attempt, pr)
	if !v.HasText("klarkxy/margo#205") || !v.HasText("Runtime") || !v.HasText(attempt.Model) {
		t.Fatalf("job detail missing header/runtime data: %q", v.Texts())
	}
	if _, ok := v.AccessByRole(ui.RoleButton, "View PR details"); ok {
		t.Fatal("View PR details appeared for a PR outside the review groups")
	}
}

func TestJobsClickAttemptOpensJobDetailCompact(t *testing.T) {
	attempt := testAttempt("job-compact", "o/r", 7, state.OutcomeSucceeded)
	attempt.Model = "provider/model-full"
	pr := closedJobPR("o/r", 7, "compact job title")
	m, v := openJobDetailModel(t, 480, 740, attempt, pr)
	if !m.compactDetail || !v.HasText(m.Text("backToList")) || !v.HasText("Runtime") || !v.HasText("provider/model-full") {
		t.Fatalf("compact job detail missing: %q", v.Texts())
	}
}

func TestJobDetailShowsFullMultilineError(t *testing.T) {
	attempt := testAttempt("job-error", "o/r", 7, state.OutcomeFailed)
	attempt.ErrorClass = policy.ErrClassInternal
	attempt.Error = "first line\nsecond line with detail"
	pr := closedJobPR("o/r", 7, "failed job title")
	_, v := openJobDetailModel(t, 1180, 760, attempt, pr)
	if !v.HasText("second line with detail") {
		t.Fatalf("full error text missing: %q", v.Texts())
	}
}

func TestJobDetailShowsDraftFindingsAndUsage(t *testing.T) {
	d := draft("draft-job")
	d.Title = "drafted review"
	d.Findings = []finding.Finding{
		{ID: "crit", Kind: finding.KindBug, Severity: finding.SeverityCritical, Title: "critical finding title"},
		{ID: "info", Kind: finding.KindInvestigate, Severity: finding.SeverityInfo, Title: "investigation finding title"},
	}
	attempt := testAttempt("job-draft", "o/r", 7, state.OutcomeSucceeded)
	attempt.DraftID = d.ID
	attempt.Usage = &state.Usage{UncachedInput: 12345, CacheRead: 6789, CacheWrite: 234, Output: 3456, Reasoning: 111}
	pr := closedJobPR("o/r", 7, "draft job title")
	f := &fakeClient{
		status:   api.Status{Language: "en"},
		attempts: []engine.AttemptView{attempt},
		prs:      []engine.PRView{pr},
		drafts:   []store.Draft{d},
	}
	m := NewModel(f)
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	sum := store.SummarizeDraft(d, false)
	version := fullDraftVersion(sum)
	m.fullDrafts = map[string]store.Draft{d.ID: d}
	m.fullDraftKeys = map[string]string{d.ID: version}
	m.fullDraftErr = map[string]error{}
	m.fullDraftErrKeys = map[string]string{}
	m.fullDraftLoad = map[string]bool{}
	m.SetWBMode(wbModeJobs)
	v := ui.NewTester(m.View, 1180, 760)
	if err := v.Click(pr.Title); err != nil {
		t.Fatalf("click job card: %v; texts=%q", err, v.Texts())
	}
	v.Frame()
	for _, want := range []string{"critical finding title", "investigation finding title", "12.3K", "6.8K", "3.5K"} {
		if !v.HasText(want) {
			t.Fatalf("job detail missing %q: %q", want, v.Texts())
		}
	}
}

func TestJobDetailViewPRButtonOnlyWhenPRIsGrouped(t *testing.T) {
	attempt := testAttempt("job-open-pr", "o/r", 7, state.OutcomeSucceeded)
	pr := testPRView("o/r", 7)
	pr.Title = "open grouped PR"
	m, v := openJobDetailModel(t, 1180, 760, attempt, pr)
	if _, ok := v.AccessByRole(ui.RoleButton, m.Text("jobViewPR")); !ok {
		t.Fatalf("View PR details missing for grouped PR: %q", v.Texts())
	}
	if err := v.Click(m.Text("jobViewPR")); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if m.selectedAttempt != "" || v.HasText(m.Text("jobRuntime")) {
		t.Fatalf("View PR details did not switch to the PR detail; selected=%q texts=%q", m.selectedAttempt, v.Texts())
	}
}

func TestJobFindingSummaryIncludesSeveritiesAndRechecks(t *testing.T) {
	m := &Model{status: api.Status{Language: "en"}}
	d := draft("summary")
	d.Findings = []finding.Finding{{Severity: finding.SeverityHigh}, {Severity: finding.SeverityHigh}, {Severity: finding.SeverityLow}}
	d.Rechecks = []finding.Recheck{{}}
	got := jobFindingSummary(m, d)
	if got != "High 2 · Low 1 · Rechecks 1" {
		t.Fatalf("summary = %q", got)
	}
}
