package tray

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func t04ShotFixture(t *testing.T, drafts []store.Draft, attempts []engine.AttemptView) *Model {
	t.Helper()
	cfg := store.DefaultConfig()
	cfg.Repos = []store.RepoConfig{{Name: "klarkxy/margo", WatchMode: store.RepoWatchInclude}}
	prs := make([]engine.PRView, 0, len(drafts))
	for _, d := range drafts {
		prs = append(prs, t04PRFor(d))
	}
	f := &fakeClient{
		status:   t04Status(),
		cfg:      cfg,
		hasCfg:   true,
		prs:      prs,
		drafts:   drafts,
		attempts: attempts,
	}
	m := NewModel(f)
	m.SetWindowVisible(true)
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	return m
}

func t04ShotDraft(id string, number int, title string, assessment *finding.Assessment) store.Draft {
	d := draft(id)
	d.Owner, d.Repo, d.Number = "klarkxy", "margo", number
	d.Title = title
	d.HeadSHA = "32cca84"
	d.FullReason = "base changed"
	d.Assessment = assessment
	return d
}

func TestWorkbenchShots04DetailStates(t *testing.T) {
	if os.Getenv("MARGO_WORKBENCH_SHOTS") == "" {
		t.Skip()
	}
	render := func(name string, m *Model, w, h int, compact bool, want func(*ui.Tester) bool) {
		t.Helper()
		m.compactDetail = compact
		v := ui.NewTester(m.View, w, h)
		baselineSettle(t, m, v, want)
		baselineNoOverflow(t, v, baselineSize{name: name, w: w, h: h})
		baselineShot(t, name, v)
	}

	conflict := t04ShotDraft("t04-shot-conflict", 154, "fix(tray): separate the verdict from publish scope", &finding.Assessment{
		Verdict:   finding.AssessmentApproved,
		Summary:   "核验了草稿选中态刷新链路与失败回退缓存，确认跨仓库切换时保留本地筛选状态，长摘要只保留一行且不遮住发布操作。",
		Direction: "把异步拉取序号收口到模型状态锁统一校验，避免在视图渲染层分散比对草稿编号，分层边界清晰且维护成本低。",
	})
	conflict.Findings = []finding.Finding{
		{ID: "race", Kind: finding.KindBug, Severity: finding.SeverityError, Path: "internal/tray/model.go", StartLine: 983, EndLine: 991, Title: "切换仓库后，较早返回的请求可能覆盖当前草稿", Scenario: "前一个请求晚于新请求完成时，界面仍会写入旧结果。", Fix: "在写入前核对草稿 ID 和请求序号。"},
		{ID: "cache", Kind: finding.KindBug, Severity: finding.SeverityWarning, Path: "internal/tray/view.go", StartLine: 218, EndLine: 223, Title: "刷新失败时清空了上次可用的结果"},
		{ID: "timeout", Kind: finding.KindInvestigate, Severity: finding.SeverityWarning, Path: "internal/api/client.go", StartLine: 77, EndLine: 80, Title: "确认慢速连接下的超时策略是否符合预期"},
	}
	run := testAttempt("run-154", "klarkxy/margo", 154, state.OutcomeSucceeded)
	run.Trigger = policy.TriggerManual
	run.DraftID, run.Head = conflict.ID, conflict.HeadSHA
	m := t04ShotFixture(t, []store.Draft{conflict}, []engine.AttemptView{run})
	m.Select("klarkxy/margo", 154)
	actions := fmt.Sprintf(m.Text("draftWillPublish"), 2, 2)
	wantConflict := func(v *ui.Tester) bool {
		return v.HasText(actions) && v.HasText(fmt.Sprintf(m.Text("verdictConflictApproved"), 2))
	}
	render("review-conflict", m, 1180, 760, false, wantConflict)
	render("review-conflict-compact", m, 480, 750, true, wantConflict)
	render("review-conflict-narrow", m, 360, 550, true, wantConflict)

	zero := t04ShotDraft("t04-shot-zero", 155, "docs: keep the assessment when there are no findings", &finding.Assessment{
		Verdict:   finding.AssessmentApproved,
		Summary:   "核验了详情页说明链路，确认零意见时仍然展示有效评估与结论。",
		Direction: strings.Repeat("方向评估在长文时需要折叠显示并保留展开入口。", 2),
	})
	zero.Findings = nil
	m = t04ShotFixture(t, []store.Draft{zero}, nil)
	m.Select("klarkxy/margo", 155)
	render("review-zero-findings", m, 1180, 760, false, func(v *ui.Tester) bool {
		return v.HasText(fmt.Sprintf(m.Text("draftWillPublish"), 0, 0))
	})

	local := t04ShotDraft("t04-shot-local", 156, "feat: keep investigate findings local", &finding.Assessment{
		Verdict: finding.AssessmentApproved,
		Summary: "只有待核实项，没有必改问题。",
	})
	local.Findings = []finding.Finding{
		{ID: "timeout", Kind: finding.KindInvestigate, Severity: finding.SeverityWarning, Path: "internal/api/client.go", StartLine: 77, EndLine: 80, Title: "确认慢速连接下的超时策略是否符合预期"},
	}
	m = t04ShotFixture(t, []store.Draft{local}, nil)
	m.Select("klarkxy/margo", 156)
	render("review-local-only", m, 1180, 760, false, func(v *ui.Tester) bool {
		return v.HasText(fmt.Sprintf(m.Text("draftWillPublish"), 0, 0))
	})

	unselected := t04ShotDraft("t04-shot-unselected", 157, "fix: record which findings stay selected", &finding.Assessment{
		Verdict:   finding.AssessmentApproved,
		Summary:   "两条必改问题都已取消勾选，仍可只发布摘要与结论。",
		Direction: "勾选范围与发布动作分开展示。",
	})
	unselected.Findings = []finding.Finding{
		{ID: "b", Kind: finding.KindBug, Severity: finding.SeverityError, Path: "internal/tray/model.go", StartLine: 983, EndLine: 991, Title: "切换仓库后，较早返回的请求可能覆盖当前草稿"},
		{ID: "s", Kind: finding.KindSecurity, Severity: finding.SeverityCritical, Path: "internal/tray/view.go", StartLine: 218, EndLine: 223, Title: "刷新失败时清空了上次可用的结果"},
	}
	m = t04ShotFixture(t, []store.Draft{unselected}, nil)
	m.Select("klarkxy/margo", 157)
	m.SetDropped(unselected.ID, "b", true)
	m.SetDropped(unselected.ID, "s", true)
	render("review-all-unselected", m, 1180, 760, false, func(v *ui.Tester) bool {
		return v.HasText(fmt.Sprintf(m.Text("draftWillPublish"), 0, 2))
	})
}
