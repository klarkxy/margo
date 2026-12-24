package tray

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func t04Status() api.Status {
	return api.Status{Language: "zh", APIVersion: api.APIVersion, FormatVersion: state.FormatVersion, Version: "dev"}
}

func t04PRFor(d store.Draft) engine.PRView {
	pr := testPRView(d.Owner+"/"+d.Repo, d.Number)
	pr.Title = d.Title
	pr.Author = "klarkxy"
	pr.Head = d.HeadSHA
	if d.HTMLURL != "" {
		pr.HTMLURL = d.HTMLURL
	}
	return pr
}

func t04FindingsFixture(t *testing.T, drafts []store.Draft, prs []engine.PRView, attempts []engine.AttemptView) (*Model, *fakeClient) {
	t.Helper()
	cfg := store.DefaultConfig()
	f := &fakeClient{
		status:   t04Status(),
		cfg:      cfg,
		hasCfg:   true,
		prs:      prs,
		drafts:   drafts,
		attempts: attempts,
	}
	m := NewModel(f)
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	return m, f
}

func t04PublishBoxes(v *ui.Tester, name string) []ui.AccessInfo {
	var boxes []ui.AccessInfo
	for _, a := range v.AccessAll() {
		if a.Role == ui.RoleCheckBox && a.Name == name {
			boxes = append(boxes, a)
		}
	}
	return boxes
}

func t04ClickPublishBox(t *testing.T, v *ui.Tester, name string, index int) {
	t.Helper()
	boxes := t04PublishBoxes(v, name)
	if index < 0 || index >= len(boxes) {
		t.Fatalf("publish checkbox %d of %d missing", index, len(boxes))
	}
	b := boxes[index].Bounds
	v.ClickAt(b.X+b.W/2, b.Y+b.H/2)
	v.Frame()
}

func TestUIFindingsVerdictAndScope(t *testing.T) {
	const repo = "o/r"

	t.Run("approved with must-fix keeps verdict and still publishes", func(t *testing.T) {
		d := draft("t04-conflict")
		d.Number = 7
		d.Title = "fix: keep detail hierarchy readable"
		d.HeadSHA = "abcdef123456"
		d.FullReason = "base changed"
		d.Assessment = &finding.Assessment{
			Verdict:   finding.AssessmentApproved,
			Summary:   "核验了详情页说明链路，确认结论、草稿状态与发布范围分开显示，并且长摘要只保留首行。",
			Direction: "把发布范围与模型建议分开，并保留原有动作条件与解释。",
		}
		d.Findings = []finding.Finding{
			{ID: "b", Kind: finding.KindBug, Severity: finding.SeverityError, Title: "切换后旧请求覆盖当前草稿", Path: "internal/tray/model.go", StartLine: 983, EndLine: 991},
			{ID: "s", Kind: finding.KindSecurity, Severity: finding.SeverityCritical, Title: "未校验回执来源", Path: "internal/tray/view.go", StartLine: 218, EndLine: 223},
			{ID: "i", Kind: finding.KindInvestigate, Severity: finding.SeverityWarning, Title: "确认慢速连接下的超时策略", Path: "internal/api/client.go", StartLine: 77, EndLine: 80},
		}
		run := testAttempt("run-7", repo, 7, state.OutcomeSucceeded)
		run.Trigger = policy.TriggerManual
		run.DraftID = d.ID
		run.Head = d.HeadSHA
		m, f := t04FindingsFixture(t, []store.Draft{d}, []engine.PRView{t04PRFor(d)}, []engine.AttemptView{run})
		m.Select(repo, 7)
		scope := fmt.Sprintf(m.Text("findingsScope"), 3, 2, 1)
		actions := fmt.Sprintf(m.Text("draftWillPublish"), 2, 2)
		v := ui.NewTester(m.View, 1180, 760)
		baselineSettle(t, m, v, func(v *ui.Tester) bool {
			return v.HasText(scope) && v.HasText(actions)
		})
		texts := v.Texts()
		joined := strings.Join(texts, "\n")
		for _, want := range []string{
			d.Title, d.HeadSHA[:7], "@klarkxy", "base changed",
			m.Text("pending"), m.Text("draftOriginManual"), m.Text("fullReview"),
			m.Text("findingsComposition"), scope,
			m.Text("modelSuggestion"), m.Text("reviewSummary"), m.Text("publishLabelApproved"),
			fmt.Sprintf(m.Text("verdictConflictApproved"), 2),
			fmt.Sprintf("%s %d", m.Text("resultsTab"), 3),
			actions, m.Text("discardDraft"),
		} {
			if !strings.Contains(joined, want) {
				t.Fatalf("conflict detail missing %q in texts:\n%s", want, joined)
			}
		}
		comp, model := t04ExactIndex(texts, m.Text("findingsComposition")), t04ExactIndex(texts, m.Text("modelSuggestion"))
		if comp < 0 || model < 0 || comp >= model {
			t.Fatalf("composition must render before the model suggestion: composition=%d model=%d texts=%q", comp, model, texts)
		}
		boxes := t04PublishBoxes(v, m.Text("publish"))
		if len(boxes) != 2 {
			t.Fatalf("publishable findings = %d, want 2", len(boxes))
		}
		for _, box := range boxes {
			if !box.Checked {
				t.Fatalf("approved conflict must not auto-uncheck must-fix findings: %+v", boxes)
			}
		}
		if dropped := m.DropList(d.ID); len(dropped) != 0 {
			t.Fatalf("approved conflict changed the local selection: %v", dropped)
		}
		if d.Assessment.Verdict != finding.AssessmentApproved {
			t.Fatalf("conflict changed the verdict: %q", d.Assessment.Verdict)
		}
		button, ok := v.AccessByRole(ui.RoleButton, m.Text("draftPreviewPublish"))
		if !ok || button.Disabled {
			t.Fatalf("conflict must not disable summary publish: %+v ok=%v", button, ok)
		}
		if err := v.Click(m.Text("draftPreviewPublish")); err != nil {
			t.Fatal(err)
		}
		baselineSettle(t, m, v, func(v *ui.Tester) bool { return v.HasText(m.Text("confirmPublish")) })
		if f.postCalls != 0 {
			t.Fatalf("preview wrote through the client: %d", f.postCalls)
		}
		if err := v.Click(m.Text("cancel")); err != nil {
			t.Fatal(err)
		}
		baselineSettle(t, m, v, func(v *ui.Tester) bool { return !v.HasText(m.Text("confirmPublish")) })
	})

	t.Run("zero findings keeps the assessment and summary publish", func(t *testing.T) {
		d := draft("t04-zero")
		d.Number = 7
		d.Title = "docs: explain the review verdict"
		d.HeadSHA = "abcdef123456"
		d.Findings = nil
		longSummary := strings.Repeat("核验了详情页说明链路并且确认零意见仍呈现有效评估。", 3)
		longDirection := strings.Repeat("方向评估在长文时需要折叠显示，并保留展开入口。", 3)
		d.Assessment = &finding.Assessment{
			Verdict:   finding.AssessmentApproved,
			Summary:   longSummary,
			Direction: longDirection,
		}
		m, _ := t04FindingsFixture(t, []store.Draft{d}, []engine.PRView{t04PRFor(d)}, nil)
		m.Select(repo, 7)
		scope := fmt.Sprintf(m.Text("findingsScope"), 0, 0, 0)
		actions := fmt.Sprintf(m.Text("draftWillPublish"), 0, 0)
		v := ui.NewTester(m.View, 1180, 760)
		baselineSettle(t, m, v, func(v *ui.Tester) bool { return v.HasText(scope) && v.HasText(actions) })
		joined := strings.Join(v.Texts(), "\n")
		for _, want := range []string{d.Title, scope, m.Text("modelSuggestion"), m.Text("reviewSummary"), m.Text("publishLabelApproved"), m.Text("directionAssessment"), longSummary, longDirection, actions} {
			if !strings.Contains(joined, want) {
				t.Fatalf("zero-finding detail missing %q in texts:\n%s", want, joined)
			}
		}
		if strings.Contains(joined, "模型建议通过，但仍有") {
			t.Fatalf("zero findings must not show the approved conflict warning: %q", joined)
		}
		if r, ok := v.Find(longSummary); !ok || r.H <= 0 || r.H > 30 {
			t.Fatalf("summary must keep one meaningful line: %+v ok=%v", r, ok)
		}
		button, ok := v.AccessByRole(ui.RoleButton, m.Text("draftPreviewPublish"))
		if !ok || button.Disabled {
			t.Fatalf("zero findings must not disable summary publish: %+v ok=%v", button, ok)
		}
		expand, ok := v.AccessByRole(ui.RoleButton, m.Text("expand"))
		if !ok {
			t.Fatalf("long direction has no expand toggle: %q", v.Texts())
		}
		_ = expand
		if err := v.Click(m.Text("expand")); err != nil {
			t.Fatal(err)
		}
		v.Frame()
		if !m.IsExpanded(directionExpandKey(d.ID)) || !v.HasText(m.Text("collapse")) {
			t.Fatalf("direction did not expand: expanded=%v texts=%q", m.IsExpanded(directionExpandKey(d.ID)), v.Texts())
		}
		if err := v.Click(m.Text("collapse")); err != nil {
			t.Fatal(err)
		}
		v.Frame()
		if m.IsExpanded(directionExpandKey(d.ID)) || !v.HasText(m.Text("expand")) {
			t.Fatalf("direction did not collapse: expanded=%v texts=%q", m.IsExpanded(directionExpandKey(d.ID)), v.Texts())
		}
		if err := v.Click(m.Text("draftPreviewPublish")); err != nil {
			t.Fatal(err)
		}
		baselineSettle(t, m, v, func(v *ui.Tester) bool { return v.HasText(m.Text("confirmPublish")) })
		if err := v.Click(m.Text("cancel")); err != nil {
			t.Fatal(err)
		}
		baselineSettle(t, m, v, func(v *ui.Tester) bool { return !v.HasText(m.Text("confirmPublish")) })
	})

	t.Run("only investigate findings stay local and never conflict", func(t *testing.T) {
		d := draft("t04-local")
		d.Number = 7
		d.Title = "feat: investigate slow connections"
		d.HeadSHA = "abcdef123456"
		d.Assessment = &finding.Assessment{Verdict: finding.AssessmentApproved, Summary: "只有待核实项，没有必改问题。"}
		d.Findings = []finding.Finding{
			{ID: "i1", Kind: finding.KindInvestigate, Severity: finding.SeverityWarning, Title: "确认慢速连接下的超时策略", Path: "internal/api/client.go", StartLine: 77, EndLine: 80},
		}
		m, _ := t04FindingsFixture(t, []store.Draft{d}, []engine.PRView{t04PRFor(d)}, nil)
		m.Select(repo, 7)
		scope := fmt.Sprintf(m.Text("findingsScope"), 1, 0, 1)
		actions := fmt.Sprintf(m.Text("draftWillPublish"), 0, 0)
		v := ui.NewTester(m.View, 1180, 760)
		baselineSettle(t, m, v, func(v *ui.Tester) bool { return v.HasText(scope) && v.HasText(actions) })
		joined := strings.Join(v.Texts(), "\n")
		for _, want := range []string{d.Title, scope, m.Text("localOnly"), fmt.Sprintf("%s %d", m.Text("resultsTab"), 1), actions} {
			if !strings.Contains(joined, want) {
				t.Fatalf("local-only detail missing %q in texts:\n%s", want, joined)
			}
		}
		if strings.Contains(joined, "模型建议通过，但仍有") {
			t.Fatalf("investigate-only findings must not show the approved conflict warning: %q", joined)
		}
		if boxes := t04PublishBoxes(v, m.Text("publish")); len(boxes) != 0 {
			t.Fatalf("investigate findings must not expose publish checkboxes: %+v", boxes)
		}
		button, ok := v.AccessByRole(ui.RoleButton, m.Text("draftPreviewPublish"))
		if !ok || button.Disabled {
			t.Fatalf("investigate-only draft must still allow summary publish: %+v ok=%v", button, ok)
		}
	})

	t.Run("info-only postable findings do not conflict with approved verdict", func(t *testing.T) {
		d := draft("t04-info-only")
		d.Number = 7
		d.Title = "docs: align CLI help text"
		d.HeadSHA = "abcdef123456"
		d.Assessment = &finding.Assessment{Verdict: finding.AssessmentApproved, Summary: "只有提示级问题，可以直接通过。"}
		d.Findings = []finding.Finding{
			{ID: "info-bug", Kind: finding.KindBug, Severity: finding.SeverityInfo, Title: "帮助文案与新上限不一致", Path: "scripts/collect.py", StartLine: 10, EndLine: 10},
			{ID: "info-inv", Kind: finding.KindInvestigate, Severity: finding.SeverityInfo, Title: "确认是否需要登记隐私规格", Path: "scripts/collect.py", StartLine: 20, EndLine: 20},
		}
		m, _ := t04FindingsFixture(t, []store.Draft{d}, []engine.PRView{t04PRFor(d)}, nil)
		m.Select(repo, 7)
		scope := fmt.Sprintf(m.Text("findingsScope"), 2, 1, 1)
		actions := fmt.Sprintf(m.Text("draftWillPublish"), 1, 1)
		v := ui.NewTester(m.View, 1180, 760)
		baselineSettle(t, m, v, func(v *ui.Tester) bool { return v.HasText(scope) && v.HasText(actions) })
		joined := strings.Join(v.Texts(), "\n")
		if strings.Contains(joined, "模型建议通过，但仍有") {
			t.Fatalf("info-only postable findings must not show the approved conflict warning: %q", joined)
		}
		if !v.HasText(m.Text("findingFolded")) {
			t.Fatalf("info bug finding should show folded badge under default warning threshold: %q", v.Texts())
		}
	})

	t.Run("all findings unselected keeps publish available and history keeps selection", func(t *testing.T) {
		d := draft("t04-none")
		d.Number = 7
		d.Title = "fix: uncheck findings"
		d.HeadSHA = "abcdef123456"
		d.Assessment = &finding.Assessment{Verdict: finding.AssessmentApproved, Summary: "两条警告及以上问题。"}
		d.Findings[0].Severity = finding.SeverityError
		d.Findings[1].Severity = finding.SeverityCritical
		d.Findings[2].Severity = finding.SeverityWarning
		run := testAttempt("run-7", repo, 7, state.OutcomeSucceeded)
		run.DraftID = d.ID
		run.Head = d.HeadSHA
		m, _ := t04FindingsFixture(t, []store.Draft{d}, []engine.PRView{t04PRFor(d)}, []engine.AttemptView{run})
		m.Select(repo, 7)
		scope := fmt.Sprintf(m.Text("findingsScope"), 3, 2, 1)
		actions := fmt.Sprintf(m.Text("draftWillPublish"), 2, 2)
		v := ui.NewTester(m.View, 1180, 760)
		baselineSettle(t, m, v, func(v *ui.Tester) bool { return v.HasText(scope) && v.HasText(actions) })
		label := m.Text("publish")
		t04ClickPublishBox(t, v, label, 0)
		oneOfTwo := fmt.Sprintf(m.Text("draftWillPublish"), 1, 2)
		baselineSettle(t, m, v, func(v *ui.Tester) bool { return v.HasText(oneOfTwo) })
		if !v.HasText("已选 1 / 2 条可发布意见") {
			t.Fatalf("one unselected finding lost its scope copy: %q", v.Texts())
		}
		t04ClickPublishBox(t, v, label, 1)
		noneOfTwo := fmt.Sprintf(m.Text("draftWillPublish"), 0, 2)
		baselineSettle(t, m, v, func(v *ui.Tester) bool { return v.HasText(noneOfTwo) })
		if !v.HasText("已选 0 / 2 条可发布意见") {
			t.Fatalf("all unselected lost its scope copy: %q", v.Texts())
		}
		if !strings.Contains(strings.Join(v.Texts(), "\n"), fmt.Sprintf(m.Text("verdictConflictApproved"), 2)) {
			t.Fatalf("approved conflict disappeared after unchecking: %q", v.Texts())
		}
		button, ok := v.AccessByRole(ui.RoleButton, m.Text("draftPreviewPublish"))
		if !ok || button.Disabled {
			t.Fatalf("zero selected must not disable summary publish: %+v ok=%v", button, ok)
		}
		if err := v.Click(fmt.Sprintf("%s %d", m.Text("historyTab"), 1)); err != nil {
			t.Fatal(err)
		}
		baselineSettle(t, m, v, func(v *ui.Tester) bool {
			return m.historyDraft == d.ID && !v.HasText(m.Text("draftPreviewPublish")) && !v.HasText(noneOfTwo)
		})
		if err := v.Click(fmt.Sprintf("%s %d", m.Text("resultsTab"), 3)); err != nil {
			t.Fatal(err)
		}
		baselineSettle(t, m, v, func(v *ui.Tester) bool { return v.HasText(noneOfTwo) })
		if dropped := m.DropList(d.ID); len(dropped) != 2 {
			t.Fatalf("history round trip lost the selection: %v", dropped)
		}
		if boxes := t04PublishBoxes(v, label); len(boxes) != 2 || boxes[0].Checked || boxes[1].Checked {
			t.Fatalf("history round trip flipped checkbox state: %+v", boxes)
		}
		if err := v.Click(m.Text("draftSelectAll")); err != nil {
			t.Fatal(err)
		}
		baselineSettle(t, m, v, func(v *ui.Tester) bool { return v.HasText(actions) })
		boxes := t04PublishBoxes(v, label)
		if len(boxes) != 2 || !boxes[0].Checked || !boxes[1].Checked {
			t.Fatalf("select all did not restore both findings: %+v", boxes)
		}
	})

	t.Run("two drafts with the same finding id keep expansion separate", func(t *testing.T) {
		d1 := draft("t04-one")
		d1.Number, d1.Title, d1.HeadSHA = 7, "first draft", "aaa1111"
		d1.Assessment = &finding.Assessment{Verdict: finding.AssessmentApproved, Summary: "第一份草稿。"}
		d1.Findings = []finding.Finding{
			{ID: "shared", Kind: finding.KindBug, Severity: finding.SeverityError, Title: "共享意见一", Path: "a.go", StartLine: 1, EndLine: 2, Scenario: "场景一说明"},
		}
		d2 := draft("t04-two")
		d2.Number, d2.Title, d2.HeadSHA = 8, "second draft", "bbb2222"
		d2.Assessment = &finding.Assessment{Verdict: finding.AssessmentApproved, Summary: "第二份草稿。"}
		d2.Findings = []finding.Finding{
			{ID: "shared", Kind: finding.KindBug, Severity: finding.SeverityError, Title: "共享意见二", Path: "b.go", StartLine: 3, EndLine: 4, Scenario: "场景二说明"},
		}
		m, _ := t04FindingsFixture(t, []store.Draft{d1, d2}, []engine.PRView{t04PRFor(d1), t04PRFor(d2)}, nil)
		m.Select(repo, 7)
		v := ui.NewTester(m.View, 1180, 760)
		baselineSettle(t, m, v, func(v *ui.Tester) bool { return v.HasText("共享意见一") })
		key1, key2 := findingExpandKey(d1.ID, "shared"), findingExpandKey(d2.ID, "shared")
		if key1 == key2 || m.IsExpanded(key1) || m.IsExpanded(key2) {
			t.Fatalf("finding expansion keys must include the draft: %q %q", key1, key2)
		}
		if err := v.Click(m.Text("details")); err != nil {
			t.Fatal(err)
		}
		baselineSettle(t, m, v, func(v *ui.Tester) bool { return m.IsExpanded(key1) && v.HasText("场景一说明") })

		m.Select(repo, 8)
		baselineSettle(t, m, v, func(v *ui.Tester) bool { return v.HasText("共享意见二") && !v.HasText("共享意见一") })
		if m.IsExpanded(key2) || v.HasText("场景二说明") {
			t.Fatalf("same finding id leaked expansion into the second draft: key2=%v texts=%q", m.IsExpanded(key2), v.Texts())
		}
		if !m.IsExpanded(key1) {
			t.Fatal("switching drafts dropped the first draft's expansion")
		}
		if err := v.Click(m.Text("details")); err != nil {
			t.Fatal(err)
		}
		baselineSettle(t, m, v, func(v *ui.Tester) bool { return m.IsExpanded(key2) && v.HasText("场景二说明") })

		m.Select(repo, 7)
		baselineSettle(t, m, v, func(v *ui.Tester) bool { return v.HasText("共享意见一") && v.HasText("场景一说明") })
		if v.HasText("场景二说明") {
			t.Fatalf("second draft details leaked back into the first: %q", v.Texts())
		}
	})
}

func t04ExactIndex(texts []string, want string) int {
	for i, text := range texts {
		if text == want {
			return i
		}
	}
	return -1
}

type t04DraftGateClient struct {
	*fakeClient
	mu      sync.Mutex
	gate    chan struct{}
	started chan struct{}
	err     error
}

func (c *t04DraftGateClient) setError(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.err = err
}

func (c *t04DraftGateClient) DraftPreview(ctx context.Context, id string, drop []string) (store.Draft, string, error) {
	if c.started != nil {
		select {
		case c.started <- struct{}{}:
		default:
		}
	}
	if c.gate != nil {
		select {
		case <-c.gate:
		case <-ctx.Done():
			return store.Draft{}, "", ctx.Err()
		}
	}
	c.mu.Lock()
	err := c.err
	c.mu.Unlock()
	if err != nil {
		return store.Draft{}, "", err
	}
	return c.fakeClient.DraftPreview(ctx, id, drop)
}

func TestUIFindingsLoadingAndFailureKeepPublishDisabled(t *testing.T) {
	t.Run("loading shows summary and progress without publish", func(t *testing.T) {
		d := draft("t04-loading")
		d.Title = "feat: show loading summary"
		d.HeadSHA = "abcdef123456"
		f := &fakeClient{status: t04Status(), cfg: store.DefaultConfig(), hasCfg: true, prs: []engine.PRView{t04PRFor(d)}, drafts: []store.Draft{d}}
		gate, started := make(chan struct{}), make(chan struct{}, 1)
		c := &t04DraftGateClient{fakeClient: f, gate: gate, started: started}
		m := NewModel(c)
		if _, err := m.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		m.Select("o/r", 7)
		v := ui.NewTester(m.View, 1180, 760)
		v.Frame()
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("full draft request did not start")
		}
		v.Frame()
		summary := fmt.Sprintf(m.Text("draftSummaryBrief"), 3, 2)
		if !v.HasText(m.Text("draftLoading")) || !v.HasText(summary) {
			t.Fatalf("loading detail missing progress or summary: %q", v.Texts())
		}
		if _, ok := v.AccessByRole(ui.RoleButton, m.Text("draftPreviewPublish")); ok {
			t.Fatal("loading detail exposed publish before the full draft loaded")
		}
		close(gate)
		baselineSettle(t, m, v, func(v *ui.Tester) bool {
			return v.HasText(fmt.Sprintf(m.Text("draftWillPublish"), 2, 2))
		})
		if _, ok := v.AccessByRole(ui.RoleButton, m.Text("draftPreviewPublish")); !ok {
			t.Fatal("loaded detail did not enable publish")
		}
	})

	t.Run("failure offers retry and blocks publish until recovery", func(t *testing.T) {
		d := draft("t04-error")
		d.Title = "feat: retry failed full draft"
		d.HeadSHA = "abcdef123456"
		f := &fakeClient{status: t04Status(), cfg: store.DefaultConfig(), hasCfg: true, prs: []engine.PRView{t04PRFor(d)}, drafts: []store.Draft{d}}
		c := &t04DraftGateClient{fakeClient: f, err: errors.New("draft preview unavailable")}
		m := NewModel(c)
		if _, err := m.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		m.Select("o/r", 7)
		v := ui.NewTester(m.View, 1180, 760)
		baselineSettle(t, m, v, func(v *ui.Tester) bool { return v.HasText("draft preview unavailable") })
		if !v.HasText(fmt.Sprintf(m.Text("draftSummaryBrief"), 3, 2)) {
			t.Fatalf("failed detail lost its summary: %q", v.Texts())
		}
		if _, ok := v.AccessByRole(ui.RoleButton, m.Text("retry")); !ok {
			t.Fatal("failed detail lost its retry action")
		}
		if _, ok := v.AccessByRole(ui.RoleButton, m.Text("draftPreviewPublish")); ok {
			t.Fatal("failed detail exposed publish before recovery")
		}
		c.setError(nil)
		if err := v.Click(m.Text("retry")); err != nil {
			t.Fatal(err)
		}
		baselineSettle(t, m, v, func(v *ui.Tester) bool {
			return v.HasText(fmt.Sprintf(m.Text("draftWillPublish"), 2, 2))
		})
		if _, ok := v.AccessByRole(ui.RoleButton, m.Text("draftPreviewPublish")); !ok {
			t.Fatal("recovered detail did not enable publish")
		}
	})
}

func TestFindingCardBadgesAndSeverityTones(t *testing.T) {
	toneCases := []struct {
		severity finding.Severity
		want     tone
	}{
		{finding.SeverityCritical, toneDanger},
		{finding.SeverityError, toneDanger},
		{finding.Severity("high"), toneDanger},
		{finding.SeverityWarning, toneWarning},
		{finding.Severity("medium"), toneWarning},
		{finding.Severity("low"), toneWarning},
		{finding.SeverityInfo, toneInfo},
		{"", toneNeutral},
		{"unknown", toneNeutral},
	}
	for _, tc := range toneCases {
		if got := findingSeverityTone(tc.severity); got != tc.want {
			t.Fatalf("findingSeverityTone(%q) = %v, want %v", tc.severity, got, tc.want)
		}
	}

	if got := findingApprovalConflictCount([]finding.Finding{
		{ID: "crit", Kind: finding.KindSecurity, Severity: finding.SeverityCritical},
		{ID: "warn", Kind: finding.KindBug, Severity: finding.SeverityWarning},
		{ID: "info", Kind: finding.KindBug, Severity: finding.SeverityInfo},
		{ID: "inv", Kind: finding.KindInvestigate, Severity: finding.SeverityError},
		{ID: "unrated", Kind: finding.KindBug},
		{ID: "unknown", Kind: finding.KindBug, Severity: finding.Severity("unknown")},
	}); got != 2 {
		t.Fatalf("findingApprovalConflictCount = %d, want 2", got)
	}

	cfg := store.DefaultConfig()
	m, _ := phaseBFixture(t, cfg)
	d := store.Draft{ID: "badge-draft", Owner: "o", Repo: "r", Number: 1}
	renderCard := func(f finding.Finding) []string {
		v := ui.NewTester(func(c *ui.Context) {
			m.findingCardForDraft(c, d, f, true, true)
		}, 900, 240)
		return v.Texts()
	}

	t.Run("bug with warning shows severity badge only", func(t *testing.T) {
		texts := renderCard(finding.Finding{ID: "w", Kind: finding.KindBug, Severity: finding.SeverityWarning, Title: "warning bug"})
		if exactTextCount(texts, m.Text("severityWarning")) != 1 {
			t.Fatalf("missing warning badge: %q", texts)
		}
		for _, unwanted := range []string{m.Text("kindBug"), m.Text("kindSecurity"), m.Text("investigate"), m.Text("findingFolded")} {
			if exactTextCount(texts, unwanted) != 0 {
				t.Fatalf("unexpected badge %q in %q", unwanted, texts)
			}
		}
	})

	t.Run("bug with info shows info and folded badges", func(t *testing.T) {
		texts := renderCard(finding.Finding{ID: "i", Kind: finding.KindBug, Severity: finding.SeverityInfo, Title: "info bug"})
		if exactTextCount(texts, m.Text("severityInfo")) != 1 || exactTextCount(texts, m.Text("findingFolded")) != 1 {
			t.Fatalf("expected info + folded badges, got %q", texts)
		}
		if exactTextCount(texts, m.Text("kindBug")) != 0 {
			t.Fatalf("unexpected fallback bug badge in %q", texts)
		}
	})

	t.Run("security finding shows both severity and security badges", func(t *testing.T) {
		texts := renderCard(finding.Finding{ID: "s", Kind: finding.KindSecurity, Severity: finding.SeverityCritical, Title: "sec bug"})
		if exactTextCount(texts, m.Text("severityCritical")) != 1 || exactTextCount(texts, m.Text("kindSecurity")) != 1 {
			t.Fatalf("expected critical + security badges, got %q", texts)
		}
	})

	t.Run("investigate finding shows severity investigate and local only", func(t *testing.T) {
		texts := renderCard(finding.Finding{ID: "inv", Kind: finding.KindInvestigate, Severity: finding.SeverityInfo, Title: "inv item"})
		if exactTextCount(texts, m.Text("severityInfo")) != 1 || exactTextCount(texts, m.Text("investigate")) != 1 || exactTextCount(texts, m.Text("localOnly")) != 1 {
			t.Fatalf("expected info + investigate + localOnly badges, got %q", texts)
		}
		if exactTextCount(texts, m.Text("findingFolded")) != 0 {
			t.Fatalf("local-only investigate finding must not show folded badge: %q", texts)
		}
	})

	t.Run("bug without severity falls back to bug badge", func(t *testing.T) {
		texts := renderCard(finding.Finding{ID: "u", Kind: finding.KindBug, Title: "unrated bug"})
		if exactTextCount(texts, m.Text("kindBug")) != 1 {
			t.Fatalf("expected fallback bug badge, got %q", texts)
		}
	})
}
