package tray

import (
	"fmt"
	"slices"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/diff"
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

// jobsModel opens the Jobs tab with every client draft already loaded in full.
func jobsModel(t *testing.T, f *fakeClient) *Model {
	t.Helper()
	if f.status.Language == "" {
		f.status = api.Status{Language: "en"}
	}
	m := NewModel(f)
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.fullDrafts, m.fullDraftKeys = map[string]store.Draft{}, map[string]string{}
	m.fullDraftErr, m.fullDraftErrKeys, m.fullDraftLoad = map[string]error{}, map[string]string{}, map[string]bool{}
	for _, d := range f.drafts {
		m.fullDrafts[d.ID] = d
		m.fullDraftKeys[d.ID] = fullDraftVersion(store.SummarizeDraft(d, false))
	}
	m.SetActivePage(PageRuns)
	if len(f.attempts) > 0 {
		m.queueFilter = queueFilterHistory
	}
	return m
}

func clickJob(t *testing.T, m *Model, width, height int, title string) *ui.Tester {
	t.Helper()
	v := ui.NewTester(m.View, width, height)
	if err := v.Click(title); err != nil {
		t.Fatalf("click job card: %v; texts=%q", err, v.Texts())
	}
	v.Frame()
	return v
}

func openJobDetailModel(t *testing.T, width, height int, attempt engine.AttemptView, pr engine.PRView) (*Model, *ui.Tester) {
	t.Helper()
	m := jobsModel(t, &fakeClient{attempts: []engine.AttemptView{attempt}, prs: []engine.PRView{pr}})
	v := clickJob(t, m, width, height, pr.Title)
	if m.selectedAttempt.ID != attempt.ID {
		t.Fatalf("selected attempt = %q, want %q", m.selectedAttempt.ID, attempt.ID)
	}
	return m, v
}

func openDraftJobDetail(t *testing.T, language string, attempt engine.AttemptView, d store.Draft) (*Model, *ui.Tester) {
	t.Helper()
	attempt.DraftID = d.ID
	pr := closedJobPR("o/r", 7, "draft job title")
	m := jobsModel(t, &fakeClient{
		status:   api.Status{Language: language},
		attempts: []engine.AttemptView{attempt},
		prs:      []engine.PRView{pr},
		drafts:   []store.Draft{d},
	})
	return m, clickJob(t, m, 1180, 760, pr.Title)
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
	attempt.Usage = &state.Usage{UncachedInput: 12345, CacheRead: 6789, CacheWrite: 234, Output: 3456, Reasoning: 111}
	_, v := openDraftJobDetail(t, "en", attempt, d)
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
	if m.selectedAttempt.ID != "" || v.HasText(m.Text("jobRuntime")) {
		t.Fatalf("View PR details did not switch to the PR detail; selected=%q texts=%q", m.selectedAttempt.ID, v.Texts())
	}
}

func TestJobFindingSummaryCountsEveryFinding(t *testing.T) {
	m := &Model{status: api.Status{Language: "en"}}
	for _, tc := range []struct {
		name       string
		severities []finding.Severity
		rechecks   int
		want       string
	}{
		{"rated with rechecks", []finding.Severity{finding.SeverityError, finding.SeverityError, finding.SeverityWarning}, 1, "Error 2 · Warning 1 · Rechecks 1"},
		{"unrated only", []finding.Severity{""}, 0, "Unrated 1"},
		{"rated and unknown", []finding.Severity{finding.SeverityWarning, "", "blocker"}, 0, "Warning 1 · Unrated 2"},
		{"none", nil, 1, "No findings · Rechecks 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := draft("summary")
			d.Findings = nil
			for _, severity := range tc.severities {
				d.Findings = append(d.Findings, finding.Finding{Severity: severity})
			}
			d.Rechecks = make([]finding.Recheck, tc.rechecks)
			if got := jobFindingSummary(m, d); got != tc.want {
				t.Fatalf("summary = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRunCardClickReplacesManualReviewEditor(t *testing.T) {
	attempt := testAttempt("job-manual", "o/r", 7, state.OutcomeSucceeded)
	pr := closedJobPR("o/r", 7, "closed job title")
	m := jobsModel(t, &fakeClient{attempts: []engine.AttemptView{attempt}, prs: []engine.PRView{pr}})
	v := ui.NewTester(m.View, 1180, 760)
	if err := v.Click(m.Text("customLinkToggle")); err != nil {
		t.Fatal(err)
	}
	const pasted = "https://github.com/o/other/pull/9"
	m.enqueuePR = pasted
	v.Frame()
	if !v.HasText(m.Text("refHint")) {
		t.Fatalf("manual editor missing: %q", v.Texts())
	}
	if err := v.Click(pr.Title); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if v.HasText(m.Text("refHint")) || !v.HasText(m.Text("jobRuntime")) {
		t.Fatalf("run card click left the manual editor in the detail pane: %q", v.Texts())
	}
	if err := v.Click(m.Text("customLinkToggle")); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if m.enqueuePR != pasted || !v.HasText(m.Text("refHint")) {
		t.Fatalf("reopened editor lost the pasted link: %q", m.enqueuePR)
	}
}

func TestPRRowClickReplacesPastedLinkEditor(t *testing.T) {
	target := testPRView("o/r", 8)
	m := jobsModel(t, &fakeClient{prs: []engine.PRView{testPRView("o/r", 7), target}})
	m.SetWBMode(wbModePRs)
	m.Select("o/r", 7)
	v := ui.NewTester(m.View, 1180, 760)
	if err := v.Click(m.Text("customLinkToggle")); err != nil {
		t.Fatal(err)
	}
	const pasted = "https://github.com/o/other/pull/9"
	m.enqueuePR = pasted
	v.Frame()
	if err := v.Click(m.Text("navWorkbench")); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if err := v.Click(target.Title); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if repo, n := m.Selection(); repo != "o/r" || n != 8 || v.HasText(m.Text("refHint")) {
		t.Fatalf("row click selected %s#%d and kept the editor: %q", repo, n, v.Texts())
	}
	if m.enqueuePR != pasted {
		t.Fatalf("row click discarded the pasted link: %q", m.enqueuePR)
	}
}

func TestJobDetailModelRowWithoutResolvedModel(t *testing.T) {
	attempt := testAttempt("job-no-model", "o/r", 7, state.OutcomeFailed)
	attempt.ErrorClass = policy.ErrClassInternal
	attempt.ModelSource = "config"
	m, v := openJobDetailModel(t, 1180, 760, attempt, closedJobPR("o/r", 7, "early failure"))
	if want := m.Text("sourceGlobalDefault"); !slices.Contains(v.Texts(), want) {
		t.Fatalf("model row is not exactly %q: %q", want, v.Texts())
	}
}

func TestJobDetailLocalizesParams(t *testing.T) {
	attempt := testAttempt("job-params", "o/r", 7, state.OutcomeSucceeded)
	attempt.Params = &state.ReviewParams{Effort: "high", Plan: "groups", Intensity: string(store.IntensityHeavy), Timeout: "20m"}
	pr := closedJobPR("o/r", 7, "params job")
	m := jobsModel(t, &fakeClient{status: api.Status{Language: "zh"}, attempts: []engine.AttemptView{attempt}, prs: []engine.PRView{pr}})
	v := clickJob(t, m, 1180, 760, pr.Title)
	if want := "思考深度 高 · 规划方式 按目录分组 · 分组上限 不限组数 · 时限 20m"; !slices.Contains(v.Texts(), want) {
		t.Fatalf("params row is not %q: %q", want, v.Texts())
	}
}

func TestJobDetailShowsAssessmentWithoutFindings(t *testing.T) {
	d := draft("draft-assessed")
	d.Findings = nil
	d.Assessment = &finding.Assessment{Verdict: finding.AssessmentApproved, Summary: "Checked the job detail path end to end."}
	m, v := openDraftJobDetail(t, "en", testAttempt("job-assessed", "o/r", 7, state.OutcomeSucceeded), d)
	for _, want := range []string{m.Text("reviewSummary"), m.Text("publishLabelApproved"), d.Assessment.Summary} {
		if !v.HasText(want) {
			t.Fatalf("job detail missing assessment text %q: %q", want, v.Texts())
		}
	}
}

func TestJobDetailNamesFilesThatMadeDraftIncomplete(t *testing.T) {
	d := draft("draft-excluded")
	d.Excluded = []store.DraftExcluded{
		{Path: "pkg/a.go", Reason: diff.ExclusionAgentFailed},
		{Path: "pkg/b.go", Reason: diff.ExclusionTimedOut},
		{Path: "big.bin", Reason: diff.ExclusionSizeLimit},
	}
	_, v := openDraftJobDetail(t, "en", testAttempt("job-excluded", "o/r", 7, state.OutcomeSucceeded), d)
	if want := "Incomplete draft, files not reviewed: pkg/a.go"; !slices.Contains(v.Texts(), want) {
		t.Fatalf("incomplete warning is not %q: %q", want, v.Texts())
	}
	if want := "Incomplete draft, files not reviewed because the review timed out: pkg/b.go"; !slices.Contains(v.Texts(), want) {
		t.Fatalf("timeout warning is not %q: %q", want, v.Texts())
	}
	if v.HasText("Incomplete draft: ") {
		t.Fatalf("empty directions warning shown: %q", v.Texts())
	}
}

func TestJobDetailTimeoutWarningInEveryLanguage(t *testing.T) {
	d := draft("draft-timed-out")
	d.Excluded = []store.DraftExcluded{{Path: "pkg/b.go", Reason: diff.ExclusionTimedOut}}
	for _, language := range []string{"zh", "en", "ja"} {
		m, v := openDraftJobDetail(t, language, testAttempt("job-timed-out-"+language, "o/r", 7, state.OutcomeSucceeded), d)
		if want := fmt.Sprintf(m.Text("jobIncompleteTimedOut"), "pkg/b.go"); !slices.Contains(v.Texts(), want) {
			t.Fatalf("%s: timeout warning is not %q: %q", language, want, v.Texts())
		}
		if v.HasText(fmt.Sprintf(m.Text("jobIncompleteFiles"), "pkg/b.go")) {
			t.Fatalf("%s: timed-out file also listed as a plain failure: %q", language, v.Texts())
		}
	}
}

func TestJobDetailKeepsRunThatLeftAttemptsSnapshot(t *testing.T) {
	old := testAttempt("job-old", "o/r", 7, state.OutcomeSucceeded)
	old.Model = "provider/old-model"
	pr := closedJobPR("o/r", 7, "closed old job")
	f := &fakeClient{attempts: []engine.AttemptView{old}, prs: []engine.PRView{pr, testPRView("o/r", 8)}}
	m := jobsModel(t, f)
	v := clickJob(t, m, 1180, 760, pr.Title)
	f.attempts = []engine.AttemptView{testAttempt("job-new", "o/r", 8, state.OutcomeSucceeded)}
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if !v.HasText(m.Text("jobRuntime")) || !v.HasText(old.Model) {
		t.Fatalf("job detail vanished after its run left the snapshot: %q", v.Texts())
	}
	if repo, n := m.Selection(); repo != "o/r" || n != 7 {
		t.Fatalf("selection moved to %s#%d", repo, n)
	}
}

func TestErrorNotificationShowsStatusAndOpensLog(t *testing.T) {
	m := NewModel(&fakeClient{status: api.Status{Language: "en"}})
	attempt := testAttempt("job-notify", "o/r", 7, state.OutcomeFailed)
	attempt.ErrorClass = policy.ErrClassInternal
	attempt.LogDir = "D:/logs/job-notify"
	var opened string
	m.OpenPath = func(path string) error {
		opened = path
		return nil
	}
	v := ui.NewTester(func(c *ui.Context) {
		m.notificationObject(c, &notificationDetail{repo: "o/r", number: 7, attempt: &attempt})
	}, 1180, 760)
	if want := attemptStatusText(m, attempt); !slices.Contains(v.Texts(), want) {
		t.Fatalf("status badge %q missing: %q", want, v.Texts())
	}
	if err := v.Click(m.Text("openLog")); err != nil {
		t.Fatalf("open log: %v; texts=%q", err, v.Texts())
	}
	if opened != attempt.LogDir {
		t.Fatalf("opened %q, want %q", opened, attempt.LogDir)
	}
}
