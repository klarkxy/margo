package tray

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/store"
)

func TestRouteBuilderSelectionDoesNotWatch(t *testing.T) {
	cfg := store.Config{Model: "global", Pools: map[string]store.PoolConfig{"fast": {Models: []string{"small"}}}}
	m := NewModel(&fakeClient{})
	m.cfgBase, m.cfgForm, m.cfgFormInit = cfg, newConfigForm(cfg), true
	m.status.Language = "en"
	m.discovery.inventory = api.WatchInventory{State: "complete", Repos: []api.WatchRepo{{Name: "org/app"}, {Name: "ORG/App"}, {Name: "other/*"}, {Name: "org/kit"}}}
	m.prs = []engine.PRView{{Author: "alex"}, {Author: "Alex"}, {Author: "OWNER"}, {Author: "@*bot*"}}
	choices := m.routeChoices()
	if !slices.Equal(choices.repos, []string{"org/app", "org/kit"}) || !slices.Equal(choices.authors, []string{"@OWNER", "@alex"}) {
		t.Fatalf("unsafe or duplicate menu entry: %+v", choices)
	}
	m.routeAddOpen = true
	v := ui.NewTester(func(c *ui.Context) { m.configRoutesSection(c, lightPalette) }, 480, 960)
	if !v.HasText(m.Text("routeMatchAll")) {
		t.Fatal(v.Texts())
	}
	choose := func(label, value string) {
		t.Helper()
		for _, a := range v.AccessAll() {
			if a.Name == label && a.Focusable {
				v.ClickAt(a.Bounds.X+a.Bounds.W/2, a.Bounds.Y+a.Bounds.H/2)
				v.Type(value)
				v.Key(0, ui.KeyEnter)
				v.Frame()
				return
			}
		}
		t.Fatalf("missing picker: %s: %q", label, v.Texts())
	}
	choose(m.Text("runPreviewRepo"), "org/app")
	choose(m.Text("routeLoginRole"), "@OWNER")
	if m.cfgForm.NewRouteRepos != "org/app" || m.cfgForm.NewRouteAuthors != "@OWNER" || v.HasText(m.Text("routeMatchAll")) {
		t.Fatalf("repo=%q author=%q %q", m.cfgForm.NewRouteRepos, m.cfgForm.NewRouteAuthors, v.Texts())
	}
	choose(m.Text("routeLoginRole"), m.roleLabel("OWNER"))
	if m.cfgForm.NewRouteAuthors != "OWNER" {
		t.Fatalf("role became login: %q", m.cfgForm.NewRouteAuthors)
	}
	if err := v.Click(m.Text("ruleModelOptions")); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if err := v.Click(m.Text("modelChange")); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if err := v.Click("@fast"); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	m.runPreviewRepo, m.runPreviewRoleIdx = "org/app", 1
	p, err := m.resolveRunPreview()
	if err != nil || p.Model.Value != "@fast" || m.cfgDirty || len(m.cfgForm.Routes) != 0 {
		t.Fatalf("unexpected preview or early staging: %+v, %v", p, err)
	}
	if err := v.Click("+ " + m.Text("ruleCreateBtnNew")); err != nil {
		t.Fatal(err)
	}
	next, err := m.cfgForm.toConfig(cfg)
	if err != nil || len(next.Routes) != 1 || next.Routes[0].Name != "org/app · OWNER" || next.Routes[0].Model != "@fast" {
		t.Fatalf("route: %+v, %v", next.Routes, err)
	}
	if fields, err := m.cfgForm.changedFields(cfg); err != nil || !slices.Equal(fields, []string{"routes"}) {
		t.Fatalf("watch changed: %q %v", fields, err)
	}
}

func TestRouteBuilderAdvancedRoundTrip(t *testing.T) {
	rule := store.RouteConfig{Name: "private", Repos: []string{"/workspace/Repo,One", "org/*", "!org/Old"}, Authors: []string{"@*bot*", "!@Alice", "OWNER"}, Plan: "groups", Timeout: "13m", Effort: "medium", Intensity: "light", Model: "previous"}
	cfg := store.Config{Model: "global", Routes: []store.RouteConfig{rule}, Pools: map[string]store.PoolConfig{"fast": {Models: []string{"small"}}}}
	m := NewModel(&fakeClient{})
	m.cfgBase, m.cfgForm, m.cfgFormInit = cfg, newConfigForm(cfg), true
	m.status.Language = "en"
	m.discovery = discoveryRead{err: errors.New("offline"), inventory: api.WatchInventory{Repos: []api.WatchRepo{{Name: "org/stale"}}}}
	if len(m.routeChoices().repos) != 0 {
		t.Fatal("stale inventory offered")
	}
	v := ui.NewTester(func(c *ui.Context) { m.configRoutesSection(c, lightPalette) }, 900, 1300)
	if err := v.Click(m.Text("routeEditBtn")); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if v.HasText(m.Text("routeBasic")) || !v.HasText(m.Text("routeAdvanced")) || !strings.Contains(m.routeSummary(rule), "13m") || !strings.Contains(m.routeSummary(rule), m.planValueLabel("groups")) {
		t.Fatalf("%q", v.Texts())
	}
	clickTestFieldPlaceholder(t, v, "external-contributors")
	v.Type("-edited")
	v.Frame()
	if !strings.Contains(m.cfgForm.Routes[0].Name, "-edited") {
		t.Fatal("rename failed")
	}
	check := func(model string) {
		next, err := m.cfgForm.toConfig(cfg)
		want := rule
		want.Name = m.cfgForm.Routes[0].Name
		want.Model = model
		if err != nil || !reflect.DeepEqual(next.Routes, []store.RouteConfig{want}) || !reflect.DeepEqual(cfg.Routes, []store.RouteConfig{rule}) {
			t.Fatalf("lossy edit: %+v, %v", next.Routes, err)
		}
	}
	check("previous")
	// Model options start expanded when overrides already exist; verify collapse/re-expand works.
	if err := v.Click(m.Text("ruleModelOptions")); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if v.HasText(m.Text("modelChange")) {
		t.Fatal("model options did not collapse when clicked")
	}
	if err := v.Click(m.Text("ruleModelOptions")); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if err := v.Click(m.Text("modelChange")); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if err := v.Click("@fast"); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	check("@fast")
}

func TestRouteBuilderOrderPreviewUsesSameSample(t *testing.T) {
	cfg := store.Config{Model: "global", Routes: []store.RouteConfig{
		{Name: "team", Repos: []string{"org/*"}, Model: "first", Effort: "low"},
		{Name: "custom", Authors: []string{"@alex"}, Model: "second", Plan: "groups"},
	}}
	m := NewModel(&fakeClient{})
	m.cfgBase, m.cfgForm, m.cfgFormInit = cfg, newConfigForm(cfg), true
	m.status.Language = "en"
	m.runPreviewRepo, m.runPreviewAuthor, m.runPreviewRoleIdx = "org/app", "alex", 2
	v := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).FillWidth().Children(func() { m.configRoutesSection(c, lightPalette); m.runPreviewPanel(c, lightPalette) })
	}, 900, 1300)
	verify := func(model string) {
		p, err := m.resolveRunPreview()
		candidate, projErr := m.cfgForm.toConfig(cfg)
		run, runErr := store.ResolveRunFor(candidate, store.RunScope{RepoName: "org/app", Author: "alex", AuthorAssociation: "MEMBER"})
		if err != nil || projErr != nil || runErr != nil || run.Model != model || p.Model.Value != run.Model || p.Model.Source != run.ModelExplain || p.Effort.Source != run.EffortSource || p.Plan.Source != run.PlanSource || p.Effort.Value != "low" || p.Plan.Value != "groups" {
			t.Fatalf("resolved=%+v, preview=%+v, %v/%v/%v", run, p, err, projErr, runErr)
		}
	}
	verify("first")
	if err := v.Click(m.Text("poolMoveUp")); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	verify("second")
	if !v.HasText(m.Text("routeOrderChange")) || !strings.Contains(strings.Join(v.Texts(), " | "), "first (Routing rule team) → second (Routing rule custom)") || m.runPreviewAuthor != "alex" || m.runPreviewRepo != "org/app" || m.runPreviewRoleIdx != 2 {
		t.Fatal(v.Texts())
	}
	m.runPreviewAuthor = "other"
	v.Frame()
	if !v.HasText(m.Text("routeNoChange")) {
		t.Fatal(v.Texts())
	}
	m.stageConfigEdit()
	v.Frame()
	if v.HasText(m.Text("routeOrderChange")) {
		t.Fatal("stale comparison survived a later edit")
	}
}

func TestRouteBuilderUndoPatternEdit(t *testing.T) {
	for _, tc := range []struct {
		label string
		rule  store.RouteConfig
	}{
		{"routeRepoPatterns", store.RouteConfig{Authors: []string{"@*bot*"}, Model: "bot"}},
		{"routeAuthorPatterns", store.RouteConfig{Repos: []string{"/workspace/Repo,One", "!org/old"}, Plan: "groups", Timeout: "13m"}},
	} {
		t.Run(tc.label, func(t *testing.T) {
			cfg := store.Config{Model: "global", Routes: []store.RouteConfig{tc.rule}}
			m := NewModel(&fakeClient{})
			m.cfgBase, m.cfgForm, m.cfgFormInit = cfg, newConfigForm(cfg), true
			v := ui.NewTester(func(c *ui.Context) { m.configRoutesSection(c, lightPalette) }, 900, 1300)
			click := func(label string) {
				t.Helper()
				if err := v.Click(label); err != nil {
					t.Fatal(err)
				}
				v.Frame()
			}
			click(m.Text("routeEditBtn"))
			click(m.Text(tc.label) + " +")
			if !m.cfgDirty {
				t.Fatal("new pattern was not staged")
			}
			click(m.Text(tc.label) + " 1 −")
			fields, err := m.cfgForm.changedFields(cfg)
			if err != nil || len(fields) != 0 || m.cfgDirty || !reflect.DeepEqual(m.cfgForm.Routes, cfg.Routes) {
				t.Fatalf("undo left routes=%#v dirty=%v fields=%q err=%v", m.cfgForm.Routes, m.cfgDirty, fields, err)
			}
			click(m.Text("routeDoneBtn"))
			if len(m.routeEditing) != 0 {
				t.Fatalf("editor state survived close: %v", m.routeEditing)
			}
		})
	}
}

func TestRouteBuilderEmptyDraftEquivalence(t *testing.T) {
	cfg := store.Config{Model: "global", Routes: []store.RouteConfig{{Repos: []string{}, Authors: []string{}, Model: "default"}}}
	m := NewModel(&fakeClient{})
	m.cfgBase, m.cfgForm, m.cfgFormInit = cfg, newConfigForm(cfg), true
	r := &m.cfgForm.Routes[0]
	r.Repos, r.Authors = nil, nil // Selecting "all" in both menus.
	m.stageConfigEdit()
	if m.cfgDirty {
		t.Fatal("empty lists and omitted matchers should both match all")
	}
	r.Timeout = "1m"
	m.stageConfigEdit()
	if !m.cfgDirty {
		t.Fatal("comparison lost an unrelated change")
	}
}

func TestRouteBuilderBotOrderPreview(t *testing.T) {
	cfg := store.Config{Model: "global", Routes: []store.RouteConfig{
		{Name: "team", Repos: []string{"org/app"}, Model: "first"},
		{Name: "bots", Authors: []string{"@dependabot[bot]"}, Model: "second"},
	}}
	m := NewModel(&fakeClient{})
	m.cfgBase, m.cfgForm, m.cfgFormInit = cfg, newConfigForm(cfg), true
	m.status.Language = "en"
	m.prs = []engine.PRView{{Author: "dependabot[bot]"}}
	if !m.routeChoices().simple(cfg.Routes[1]) {
		t.Fatal("bot login not selectable")
	}
	v := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).FillWidth().Children(func() { m.configRoutesSection(c, lightPalette); m.runPreviewPanel(c, lightPalette) })
	}, 900, 1300)
	if err := v.Click(m.Text("poolMoveUp")); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if m.runPreviewAuthor != "dependabot[bot]" || m.runPreviewRepo != "org/app" || !strings.Contains(strings.Join(v.Texts(), " | "), "first (Routing rule team) → second (Routing rule bots)") {
		t.Fatalf("repo=%q author=%q rows=%q", m.runPreviewRepo, m.runPreviewAuthor, v.Texts())
	}
}

func TestRouteBuilderResetOnlyIndexedEditors(t *testing.T) {
	m := NewModel(&fakeClient{})
	m.routeEditing["route-edit:1:advanced"] = true
	m.routeEditing["route-new:advanced"] = true
	m.modelPickerOpen["route:1:model"] = true
	m.modelPickerOpen["route-new:model"] = true
	m.modelPickerText["route:1:model:manual"] = "stale"
	m.modelPickerText["other"] = "keep"
	m.clearIndexedRouteEditors()
	if len(m.routeEditing) != 1 || !m.routeEditing["route-new:advanced"] ||
		len(m.modelPickerOpen) != 1 || !m.modelPickerOpen["route-new:model"] ||
		len(m.modelPickerText) != 1 || m.modelPickerText["other"] != "keep" {
		t.Fatalf("editors=%v pickers=%v text=%v", m.routeEditing, m.modelPickerOpen, m.modelPickerText)
	}
}

func TestRouteBuilderTracksOriginalNamesThroughMoveAndDelete(t *testing.T) {
	cfg := store.Config{Model: "global", Routes: []store.RouteConfig{{Name: " keep ", Model: "first"}}}
	m := NewModel(&fakeClient{})
	m.cfgBase, m.cfgForm, m.cfgFormInit = cfg, newConfigForm(cfg), true
	m.cfgForm.NewRouteName, m.cfgForm.NewRouteModel = "new", "second"
	if !m.saveNewRouteDraft() {
		t.Fatal("new route not staged")
	}
	v := ui.NewTester(func(c *ui.Context) { m.configRoutesSection(c, lightPalette) }, 900, 900)
	click := func(label string) {
		t.Helper()
		if err := v.Click(m.Text(label)); err != nil {
			t.Fatal(err)
		}
		v.Frame()
	}
	click("poolMoveUp")
	next, err := m.cfgForm.toConfig(cfg)
	if err != nil || len(next.Routes) != 2 || next.Routes[0].Name != "new" || next.Routes[1].Name != " keep " {
		t.Fatalf("reorder changed names: %+v, %v", next.Routes, err)
	}
	m.modelPickerText["route:0:model:manual"] = "stale"
	click("cfgDelete")
	if m.cfgDirty || !slices.Equal(m.cfgForm.routeOriginalNames, []string{" keep "}) || len(m.modelPickerText) != 0 {
		t.Fatalf("delete did not restore draft: dirty=%v names=%q pickers=%v", m.cfgDirty, m.cfgForm.routeOriginalNames, m.modelPickerText)
	}
}
