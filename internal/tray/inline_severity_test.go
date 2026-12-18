package tray

import (
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/store"
)

func TestInlineMinSeverityDraftFieldsAndUndo(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Model = "m"
	cfg.Repos = []store.RepoConfig{{Name: "org/app", Watch: true, WatchMode: store.RepoWatchInclude}}
	m, _ := phaseBFixture(t, cfg)
	m.cfgForm.InlineMinSeverityIdx = indexOfStr(inlineSeverityValues, store.InlineMinSeverityHigh)
	m.cfgForm.Repos[0].InlineMinSeverity = store.InlineMinSeverityLow
	m.stageConfigEdit()
	next, err := m.cfgForm.toConfig(m.cfgBase)
	if err != nil {
		t.Fatal(err)
	}
	if next.InlineMinSeverity != store.InlineMinSeverityHigh || next.Repos[0].InlineMinSeverity != store.InlineMinSeverityLow {
		t.Fatalf("projected config = %#v", next)
	}
	checkDraftFields(t, m, "inline_min_severity", "repos.org/app.inline_min_severity")
	summary := m.configGroupSummary(next.Repos)
	if !strings.Contains(summary, m.Text("inlineMinSeverityLabel")) || !strings.Contains(summary, m.severityText(finding.SeverityLow)) {
		t.Fatalf("configGroupSummary missing inline severity: %q", summary)
	}

	base := newConfigForm(m.cfgBase)
	global := m.configChange("inline_min_severity", &base)
	if global.undo == nil {
		t.Fatalf("missing global undo: %+v", global)
	}
	global.undo()
	m.stageConfigEdit()
	checkDraftFields(t, m, "repos.org/app.inline_min_severity")

	base = newConfigForm(m.cfgBase)
	repo := m.configChange("repos.org/app.inline_min_severity", &base)
	if repo.undo == nil {
		t.Fatalf("missing repo undo: %+v", repo)
	}
	repo.undo()
	m.stageConfigEdit()
	checkDraftFields(t, m)
	after, err := m.cfgForm.toConfig(m.cfgBase)
	if err != nil {
		t.Fatal(err)
	}
	if after.InlineMinSeverity != "" || after.Repos[0].InlineMinSeverity != "" {
		t.Fatalf("undo did not restore inheritance: %#v", after)
	}
}

func TestInlineMinSeverityPublishSelectorAndRepoEditor(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Model = "m"
	cfg.Repos = []store.RepoConfig{{Name: "org/app", Watch: true, WatchMode: store.RepoWatchInclude}}
	m, _ := phaseBFixture(t, cfg)
	m.SetConfigSubPage(ConfigSubPublish)
	v := ui.NewTester(m.View, 1180, 2600)
	v.Frame()
	if !v.HasText(m.Text("inlineMinSeverityLabel")) || !v.HasText(m.Text("inlineMinSeverityDefault")) {
		t.Fatalf("publish settings missing inline severity selector: %v", v.Texts())
	}
	if err := v.Click(m.Text("severityHigh")); err != nil {
		t.Fatal(err)
	}
	if m.cfgForm.InlineMinSeverityIdx != indexOfStr(inlineSeverityValues, store.InlineMinSeverityHigh) {
		t.Fatalf("publish selector did not stage high: %d", m.cfgForm.InlineMinSeverityIdx)
	}
	checkDraftFields(t, m, "inline_min_severity")

	row := repoRow{Name: "org/app", Owner: "org", Index: 0, Mode: store.RepoWatchInclude, Watched: true, Status: repoRowWatchedAlways}
	repoView := ui.NewTester(func(c *ui.Context) { m.repoEditor(c, pal(c), row) }, 960, 1700)
	if !repoView.HasText(m.Text("inlineMinSeverityLabel")) {
		t.Fatalf("repo editor missing inline severity selector: %v", repoView.Texts())
	}
	if err := repoView.Click(m.Text("severityInfo")); err != nil {
		t.Fatal(err)
	}
	if m.cfgForm.Repos[0].InlineMinSeverity != store.InlineMinSeverityInfo {
		t.Fatalf("repo selector did not stage info: %#v", m.cfgForm.Repos[0])
	}
	checkDraftFields(t, m, "inline_min_severity", "repos.org/app.inline_min_severity")
}

func TestFindingCardMarksFoldedFindings(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Model = "m"
	cfg.Repos = []store.RepoConfig{{Name: "o/r", InlineMinSeverity: store.InlineMinSeverityMedium}}
	m, _ := phaseBFixture(t, cfg)
	findingAt := func(id string, sev finding.Severity, line int) finding.Finding {
		return finding.Finding{ID: id, Kind: finding.KindBug, Severity: sev, Path: "x.go", StartLine: line, EndLine: line, Title: id + " title", Scenario: "scenario", Inline: true}
	}
	high := findingAt("fhigh", finding.SeverityHigh, 1)
	low := findingAt("flow", finding.SeverityLow, 2)
	info := findingAt("finfo", finding.SeverityInfo, 3)
	draft := store.Draft{ID: "d1", Owner: "o", Repo: "r", Number: 1, Findings: []finding.Finding{high, low, info}}
	render := func(d store.Draft, dropped bool) []string {
		v := ui.NewTester(func(c *ui.Context) {
			ui.Column(c).FillWidth().Children(func() {
				m.findingCardForDraft(c, d, high, true, true)
				m.findingCardForDraft(c, d, low, !dropped, true)
				m.findingCardForDraft(c, d, info, true, true)
			})
		}, 900, 900)
		return v.Texts()
	}
	if got := exactTextCount(render(draft, false), m.Text("findingFolded")); got != 2 {
		t.Fatalf("folded badges = %d, want 2", got)
	}
	if got := exactTextCount(render(draft, true), m.Text("findingFolded")); got != 1 {
		t.Fatalf("dropped finding kept a folded badge: %d badges, want 1", got)
	}
	draft.Posted = &store.PostRecord{InlineMinSeverity: store.InlineMinSeverityInfo}
	if got := exactTextCount(render(draft, false), m.Text("findingFolded")); got != 0 {
		t.Fatalf("published snapshot with info threshold showed %d folded badges", got)
	}
}
