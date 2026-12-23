package tray

import (
	"fmt"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/store"
)

func TestInlineMinSeverityDraftFieldsAndUndo(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Model = "m"
	cfg.Repos = []store.RepoConfig{{Name: "org/app", Watch: true, WatchMode: store.RepoWatchInclude}}
	m, _ := phaseBFixture(t, cfg)
	m.cfgForm.InlineMinSeverityIdx = indexOfStr(inlineSeverityValues, store.InlineMinSeverityError)
	m.cfgForm.Repos[0].InlineMinSeverity = store.InlineMinSeverityWarning
	m.stageConfigEdit()
	next, err := m.cfgForm.toConfig(m.cfgBase)
	if err != nil {
		t.Fatal(err)
	}
	if next.InlineMinSeverity != store.InlineMinSeverityError || next.Repos[0].InlineMinSeverity != store.InlineMinSeverityWarning {
		t.Fatalf("projected config = %#v", next)
	}
	checkDraftFields(t, m, "inline_min_severity", "repos.org/app.inline_min_severity")
	summary := m.configGroupSummary(next.Repos)
	if !strings.Contains(summary, m.Text("inlineMinSeverityLabel")) || !strings.Contains(summary, m.severityText(finding.SeverityWarning)) {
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
	if err := v.Click(m.Text("severityError")); err != nil {
		t.Fatal(err)
	}
	if m.cfgForm.InlineMinSeverityIdx != indexOfStr(inlineSeverityValues, store.InlineMinSeverityError) {
		t.Fatalf("publish selector did not stage error: %d", m.cfgForm.InlineMinSeverityIdx)
	}
	checkDraftFields(t, m, "inline_min_severity")

	row := repoRow{Name: "org/app", Owner: "org", Index: 0, Mode: store.RepoWatchInclude, Watched: true, Status: repoRowWatchedAlways}
	m.SetExpanded("repo-advanced:org/app:inline", true)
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
	cfg.Repos = []store.RepoConfig{{Name: "o/r", InlineMinSeverity: store.InlineMinSeverityError}}
	m, _ := phaseBFixture(t, cfg)
	findingAt := func(id string, sev finding.Severity, line int) finding.Finding {
		return finding.Finding{ID: id, Kind: finding.KindBug, Severity: sev, Path: "x.go", StartLine: line, EndLine: line, Title: id + " title", Scenario: "scenario", Inline: true}
	}
	high := findingAt("fhigh", finding.SeverityError, 1)
	low := findingAt("flow", finding.SeverityWarning, 2)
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

func TestInlineMinSeverityRepositoryCopyAndPendingObject(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Model = "m"
	cfg.Repos = []store.RepoConfig{{
		Name: "org/source", Watch: true, WatchMode: store.RepoWatchInclude,
		InlineMinSeverity: store.InlineMinSeverityError, AutoPost: boolPtr(true),
	}}
	m, _ := phaseBFixture(t, cfg)

	if !hasCopyableReviewSettings(m.cfgForm.Repos[0]) {
		t.Fatal("repository with only inline_min_severity is not copyable")
	}
	sources := m.copyableRepoSources("org/new")
	if len(sources) != 1 || sources[0].Name != "org/source" || sources[0].InlineMinSeverity != store.InlineMinSeverityError {
		t.Fatalf("copyable sources = %+v", sources)
	}
	m.cfgForm.NewRepoName = "org/new"
	m.cfgForm.NewRepoMode = 1
	if err := m.addRepoFromSource(sources[0]); err != nil {
		t.Fatal(err)
	}
	copied := findRepoConfig(m.cfgForm.Repos, "org/new")
	if copied == nil || copied.InlineMinSeverity != store.InlineMinSeverityError {
		t.Fatalf("copied repository dropped inline_min_severity: %+v", copied)
	}
	if copied.AutoPost != nil {
		t.Fatalf("copied repository kept auto_post override: %+v", *copied.AutoPost)
	}

	base := newConfigForm(m.cfgBase)
	if got := m.configChange("inline_min_severity", &base).object; got != m.Text("cfgObjectPublish") {
		t.Fatalf("global inline_min_severity pending object = %q, want Publish", got)
	}
}

func TestInlineMinSeverityConflictResolutionSummary(t *testing.T) {
	t.Run("selected threshold keeps source and diff", func(t *testing.T) {
		cfg := store.Config{Repos: []store.RepoConfig{
			{Name: "Org/App", Model: "model-a", Effort: "high", InlineMinSeverity: store.InlineMinSeverityError, WatchMode: store.RepoWatchInclude},
			{Name: "org/app", Model: "model-b", Effort: "low", InlineMinSeverity: store.InlineMinSeverityWarning, WatchMode: store.RepoWatchExclude},
		}}
		m := NewModel(&fakeClient{status: api.Status{Language: "en"}})
		m.cfgForm = newConfigForm(cfg)
		var action func()
		v := ui.NewTester(func(c *ui.Context) {
			if next := m.conflictEditor(c, pal(c), "org/app", []int{0, 1}); next != nil {
				action = next
			}
		}, 980, 800)
		texts := strings.Join(v.Texts(), " | ")
		if !strings.Contains(texts, "inline_min_severity") || !strings.Contains(texts, `[0] "error"`) || !strings.Contains(texts, `[1] "warning"`) {
			t.Fatalf("conflict editor missing inline_min_severity candidates: %q", texts)
		}
		for _, label := range []string{`[1] "org/app"`, `[1] "exclude"`, `[1] "model-b"`, `[1] "low"`, `[1] "warning"`} {
			if err := v.Click(label); err != nil {
				t.Fatalf("select %q: %v", label, err)
			}
			v.Frame()
		}
		if choice := m.repositoryChoices("org/app"); choice.InlineMinSeverity != 2 {
			t.Fatalf("inline_min_severity selection = %d, want 2 (%+v)", choice.InlineMinSeverity, *choice)
		}
		if err := v.Click(m.Text("repoResolve")); err != nil {
			t.Fatal(err)
		}
		v.Frame()
		if action == nil {
			t.Fatal("resolve action missing")
		}
		action()
		if len(m.cfgForm.Repos) != 1 || m.cfgForm.Repos[0].InlineMinSeverity != store.InlineMinSeverityWarning {
			t.Fatalf("resolved threshold = %+v", m.cfgForm.Repos)
		}
		res, ok := m.repoResolutions["org/app"]
		if !ok || res.Sources["inline_min_severity"] != 1 || !res.Diffs["inline_min_severity"] {
			t.Fatalf("resolution sources=%v diffs=%v, want source [1] and diff", res.Sources, res.Diffs)
		}
		summary := m.repoResolutionSummary(res)
		if !strings.Contains(summary, m.Text("inlineMinSeverityLabel")) || !strings.Contains(summary, m.severityText(finding.SeverityWarning)) ||
			!strings.Contains(summary, fmt.Sprintf(m.Text("repoSourceLabel"), 1)) {
			t.Fatalf("pending summary missing inline_min_severity: %q", summary)
		}
	})
	t.Run("selected inherit still listed in pending summary", func(t *testing.T) {
		cfg := store.Config{Repos: []store.RepoConfig{
			{Name: "org/app", InlineMinSeverity: store.InlineMinSeverityError},
			{Name: "org/app"},
		}}
		m := NewModel(&fakeClient{status: api.Status{Language: "en"}})
		m.cfgForm = newConfigForm(cfg)
		m.resolveRepoConflict([]int{0, 1}, repoChoices{Name: 1, Mode: 1, Model: 1, Effort: 1, InlineMinSeverity: 2})
		if len(m.cfgForm.Repos) != 1 || m.cfgForm.Repos[0].InlineMinSeverity != "" {
			t.Fatalf("resolved threshold = %+v", m.cfgForm.Repos)
		}
		res := m.repoResolutions["org/app"]
		if res.Sources["inline_min_severity"] != 1 || !res.Diffs["inline_min_severity"] {
			t.Fatalf("resolution sources=%v diffs=%v, want source [1] and diff", res.Sources, res.Diffs)
		}
		summary := m.repoResolutionSummary(res)
		if !strings.Contains(summary, m.Text("inlineMinSeverityLabel")+"=—") || !strings.Contains(summary, fmt.Sprintf(m.Text("repoSourceLabel"), 1)) {
			t.Fatalf("pending summary missing cleared threshold: %q", summary)
		}
	})
}
