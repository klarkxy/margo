package tray

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/store"
)

func clickAccessByName(t *testing.T, v *ui.Tester, name string) {
	t.Helper()
	for _, a := range v.AccessAll() {
		if a.Name == name && a.Focusable {
			v.ClickAt(a.Bounds.X+a.Bounds.W/2, a.Bounds.Y+a.Bounds.H/2)
			v.Frame()
			return
		}
	}
	t.Fatalf("missing accessible control %q: %q", name, v.Texts())
}

func chooseAccessValue(t *testing.T, v *ui.Tester, label, value string) {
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
	t.Fatalf("missing picker %q: %q", label, v.Texts())
}

func TestUIRulesFieldOrigins(t *testing.T) {
	t.Run("two partial rules keep per-field origins through move and revert", func(t *testing.T) {
		cfg := store.Config{
			Model:     "p/global",
			Providers: []store.ProviderConfig{{Name: "p", BaseURL: "https://p.example/v1"}},
			Routes: []store.RouteConfig{
				{Name: "models", Repos: []string{"org/*"}, Model: "p/model"},
				{Name: "efforts", Repos: []string{"org/app"}, Effort: "high"},
			},
		}
		m := NewModel(&fakeClient{})
		m.cfgBase, m.cfgForm, m.cfgFormInit = cfg, newConfigForm(cfg), true
		m.status.Language = "en"
		m.runPreviewRepo = "org/app"
		v := ui.NewTester(func(c *ui.Context) {
			ui.Column(c).FillWidth().Children(func() {
				m.configRoutesSection(c, lightPalette)
				m.runPreviewPanel(c, lightPalette)
			})
		}, 900, 1500)
		wantModelSource := fmt.Sprintf(m.Text("sourceRoute"), "models")
		wantEffortSource := fmt.Sprintf(m.Text("sourceRoute"), "efforts")
		origins := func() (string, string, string, string) {
			t.Helper()
			p, err := m.resolveRunPreview()
			if err != nil {
				t.Fatal(err)
			}
			return p.Model.Value, m.localizedResolutionSource(p.Model.Source), p.Effort.Value, m.localizedResolutionSource(p.Effort.Source)
		}
		modelVal, modelSrc, effortVal, effortSrc := origins()
		if modelVal != "p/model" || modelSrc != wantModelSource || effortVal != "high" || effortSrc != wantEffortSource {
			t.Fatalf("origins model=%q/%q effort=%q/%q", modelVal, modelSrc, effortVal, effortSrc)
		}
		if !v.HasText("p/model") || !v.HasText(wantModelSource) || !v.HasText(wantEffortSource) {
			t.Fatalf("preview missing origins: %q", v.Texts())
		}

		// Editing state is keyed by row index. Opening rule #1, inspecting it,
		// and staging a rename must not let the wrong rule inherit the edit
		// after the order changes.
		clickAccessByName(t, v, fmt.Sprintf("%s #%d", m.Text("routeEditBtn"), 1))
		clickAccessByName(t, v, fmt.Sprintf("%s #%d", m.Text("routeInspectToggle"), 1))
		if !m.routeEditing["route-edit:0"] || !m.routeEditing["route-edit:0:inspect"] {
			t.Fatalf("editor not opened on rule 1: %v", m.routeEditing)
		}
		m.cfgForm.Routes[0].Name = "models-renamed"
		m.stageConfigEdit()
		renamedModelSource := fmt.Sprintf(m.Text("sourceRoute"), "models-renamed")
		clickAccessByName(t, v, fmt.Sprintf("%s #%d", m.Text("poolMoveUp"), 2))
		if got := []string{m.cfgForm.Routes[0].Name, m.cfgForm.Routes[1].Name}; !slices.Equal(got, []string{"efforts", "models-renamed"}) {
			t.Fatalf("after move: %v", got)
		}
		if len(m.routeEditing) != 0 {
			t.Fatalf("indexed editors survived move: %v", m.routeEditing)
		}
		modelVal, modelSrc, effortVal, effortSrc = origins()
		if modelVal != "p/model" || modelSrc != renamedModelSource || effortVal != "high" || effortSrc != wantEffortSource {
			t.Fatalf("origins after move model=%q/%q effort=%q/%q", modelVal, modelSrc, effortVal, effortSrc)
		}

		clickAccessByName(t, v, fmt.Sprintf("%s #%d", m.Text("poolMoveDown"), 1))
		if got := []string{m.cfgForm.Routes[0].Name, m.cfgForm.Routes[1].Name}; !slices.Equal(got, []string{"models-renamed", "efforts"}) {
			t.Fatalf("after revert: %v", got)
		}
		if len(m.routeEditing) != 0 {
			t.Fatalf("editors survived revert: %v", m.routeEditing)
		}
		if !m.cfgDirty {
			t.Fatal("staged rename was lost")
		}
		m.cfgForm.Routes[0].Name = "models"
		m.stageConfigEdit()
		fields, err := m.cfgForm.changedFields(cfg)
		if err != nil || len(fields) != 0 || m.cfgDirty || !reflect.DeepEqual(m.cfgForm.Routes, cfg.Routes) {
			t.Fatalf("revert left draft dirty=%v fields=%q routes=%+v err=%v", m.cfgDirty, fields, m.cfgForm.Routes, err)
		}
		if !slices.Equal(m.cfgForm.routeOriginalNames, []string{"models", "efforts"}) {
			t.Fatalf("original names: %q", m.cfgForm.routeOriginalNames)
		}
		_ = v
	})

	t.Run("referenced pool reports dependencies and members can change", func(t *testing.T) {
		cfg := store.Config{
			Model:     "@daily",
			Providers: []store.ProviderConfig{{Name: "p1", BaseURL: "https://p1.example/v1"}},
			Pools: map[string]store.PoolConfig{
				"daily": {Strategy: store.PoolStrategyFailover, Models: []string{"p1/m1"}},
				"spare": {Strategy: store.PoolStrategyRoundRobin, Models: []string{"p1/m9", "p1/m8"}},
			},
			Repos:  []store.RepoConfig{{Name: "org/app", Model: "@daily"}},
			People: []store.PersonConfig{{Login: "alice", Model: "@daily", Effort: "high"}},
			Routes: []store.RouteConfig{{Name: "team", Repos: []string{"org/*"}, Model: "@daily"}},
		}
		m := NewModel(&fakeClient{})
		m.cfgBase, m.cfgForm, m.cfgFormInit = cfg, newConfigForm(cfg), true
		m.status.Language = "en"
		m.providerStatusLoaded = true
		m.providerModelRequested["p1"] = true
		m.providerModelCache["p1"] = []llm.ProviderModel{{ID: "m1"}, {ID: "m2"}, {ID: "m3"}}
		v := ui.NewTester(func(c *ui.Context) { m.configModelPoolsSection(c, lightPalette) }, 900, 1400)
		if v.HasText(fmt.Sprintf(m.Text("poolRefCount"), 4)) || v.HasText(m.Text("poolUnused")) ||
			!v.HasText(m.Text("poolStrategyFailover")) || !v.HasText(m.Text("poolStrategyRoundRobin")) ||
			!v.HasText(fmt.Sprintf(m.Text("poolMembersCount"), 1)) {
			t.Fatalf("pool summary missing: %q", v.Texts())
		}
		if disc, ok := v.AccessByRole(ui.RoleDisclosure, fmt.Sprintf(m.Text("poolMembersCount"), 1)); ok && disc.Expanded {
			t.Fatal("pool members should start collapsed")
		}
		clickAccessByName(t, v, fmt.Sprintf(m.Text("poolMembersCount"), 1))
		if !m.IsExpanded("pool:daily") {
			t.Fatal("disclosure did not expand the pool")
		}

		if !v.HasText(m.Text("poolFailoverSummary")) {
			t.Fatal("expanded pool did not explain failover")
		}
		clickAccessByName(t, v, m.Text("poolAdvanced")+" @daily")
		if !v.HasText(fmt.Sprintf(m.Text("poolRefCount"), 4)) {
			t.Fatal("advanced pool details did not show references")
		}
		deleteName := fmt.Sprintf("%s %s", m.Text("cfgDelete"), "@daily")
		clickAccessByName(t, v, deleteName)
		err := m.ActionError()
		if err == nil {
			t.Fatal("referenced pool deletion was not refused")
		}
		for _, want := range []string{m.Text("poolRefDefault"), "org/app", "@alice", "team"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("dependency error %q missing %q", err.Error(), want)
			}
		}
		if _, ok := m.cfgForm.Pools["daily"]; !ok {
			t.Fatal("referenced pool was deleted")
		}

		if err := v.Click("+ " + m.Text("poolAddMemberBtn")); err != nil {
			t.Fatalf("open member picker: %v", err)
		}
		v.Frame()
		chooseAccessValue(t, v, m.Text("modelID"), "m2")
		if got := m.cfgForm.Pools["daily"].Models; !slices.Equal(got, []string{"p1/m1", "p1/m2"}) {
			t.Fatalf("add member: %v", got)
		}
		if !m.cfgDirty {
			t.Fatal("member addition was not staged")
		}
		// Duplicate canonical member is refused instead of creating two slots.
		if err := v.Click("+ " + m.Text("poolAddMemberBtn")); err != nil {
			t.Fatalf("reopen member picker: %v", err)
		}
		v.Frame()
		chooseAccessValue(t, v, m.Text("modelID"), "m1")
		if got := m.cfgForm.Pools["daily"].Models; !slices.Equal(got, []string{"p1/m1", "p1/m2"}) {
			t.Fatalf("duplicate member added: %v", got)
		}
		if err := m.ActionError(); err == nil || !strings.Contains(err.Error(), "p1/m1") {
			t.Fatalf("duplicate member error: %v", err)
		}

		clickAccessByName(t, v, fmt.Sprintf("%s %s", m.Text("cfgDelete"), "p1/m2"))
		if got := m.cfgForm.Pools["daily"].Models; !slices.Equal(got, []string{"p1/m1"}) {
			t.Fatalf("remove member: %v", got)
		}
		if m.cfgDirty {
			t.Fatal("removing the added member did not restore the draft")
		}

		// An unreferenced pool can be deleted from its own advanced details.
		clickAccessByName(t, v, fmt.Sprintf(m.Text("poolMembersCount"), 1))
		clickAccessByName(t, v, fmt.Sprintf(m.Text("poolMembersCount"), 2))
		clickAccessByName(t, v, m.Text("poolAdvanced")+" @spare")
		if !v.HasText(m.Text("poolUnused")) {
			t.Fatal("advanced details did not mark the unreferenced pool")
		}
		clickAccessByName(t, v, fmt.Sprintf("%s %s", m.Text("cfgDelete"), "@spare"))
		if _, ok := m.cfgForm.Pools["spare"]; ok {
			t.Fatal("unreferenced pool was kept")
		}
	})

	t.Run("pool validation keeps empty duplicate and invalid names", func(t *testing.T) {
		cfg := store.Config{
			Model:     "p1/m1",
			Providers: []store.ProviderConfig{{Name: "p1", BaseURL: "https://p1.example/v1"}},
		}
		m := NewModel(&fakeClient{})
		m.cfgBase, m.cfgForm, m.cfgFormInit = cfg, newConfigForm(cfg), true
		m.status.Language = "en"
		m.cfgForm.NewPoolName = "bad name"
		if m.saveNewPoolDraft() || m.ActionError() == nil {
			t.Fatal("invalid pool name accepted")
		}
		m.cfgForm.NewPoolName = "empty"
		if m.saveNewPoolDraft() || m.ActionError() == nil {
			t.Fatal("empty pool accepted")
		}
		m.cfgForm.NewPoolName = "daily"
		m.cfgForm.NewPoolMembers = []string{"p1/m1", "p1/m1"}
		if !m.saveNewPoolDraft() || !slices.Equal(m.cfgForm.Pools["daily"].Models, []string{"p1/m1"}) {
			t.Fatalf("exact duplicates should collapse: %+v", m.cfgForm.Pools)
		}
		m.cfgForm.NewPoolName = "dup"
		m.cfgForm.NewPoolMembers = []string{"m2", "p1/m2"}
		if m.saveNewPoolDraft() || m.ActionError() == nil {
			t.Fatal("canonical duplicate member accepted")
		}
		if _, ok := m.cfgForm.Pools["dup"]; ok {
			t.Fatal("invalid pool entered the draft")
		}
	})

	t.Run("manual per-model protocol override sets and clears", func(t *testing.T) {
		cfg := store.Config{Providers: []store.ProviderConfig{{Name: "p", BaseURL: "https://p.example/v1"}}}
		m := NewModel(&fakeClient{})
		m.cfgBase, m.cfgForm, m.cfgFormInit = cfg, newConfigForm(cfg), true
		m.status.Language = "en"
		v := ui.NewTester(func(c *ui.Context) {
			m.configPerModelProtocolSection(c, lightPalette, "p", "m1")
		}, 480, 320)
		if err := v.Click(llm.ProtocolAnthropic); err != nil {
			t.Fatalf("pick anthropic: %v", err)
		}
		v.Advance(400 * time.Millisecond)
		v.Frame()
		if got := m.getModelProtocolOverride("p/m1", "m1"); got != llm.ProtocolAnthropic {
			t.Fatalf("override = %q", got)
		}
		next, err := m.cfgForm.toConfig(cfg)
		if err != nil || next.Models["p/m1"].Protocol != llm.ProtocolAnthropic || !m.cfgDirty {
			t.Fatalf("protocol draft: %+v err=%v dirty=%v", next.Models, err, m.cfgDirty)
		}
		if err := v.Click(m.Text("protocolInheritProvider")); err != nil {
			t.Fatalf("clear override: %v", err)
		}
		v.Frame()
		if got := m.getModelProtocolOverride("p/m1", "m1"); got != "" || m.cfgDirty {
			t.Fatalf("cleared override = %q dirty=%v", got, m.cfgDirty)
		}
	})

	t.Run("unknown role masks only affected fields and missing sample stays uncertain", func(t *testing.T) {
		cfg := store.Config{
			Model:     "p/global",
			Effort:    "low",
			Providers: []store.ProviderConfig{{Name: "p", BaseURL: "https://p.example/v1"}},
			Routes: []store.RouteConfig{
				{Name: "owners", Repos: []string{"org/*"}, Authors: []string{"OWNER"}, Model: "p/owner"},
			},
		}
		m := NewModel(&fakeClient{})
		m.cfgBase, m.cfgForm, m.cfgFormInit = cfg, newConfigForm(cfg), true
		m.status.Language = "en"
		m.runPreviewRepo = "org/app"
		m.runPreviewAuthor = "alex"
		v := ui.NewTester(func(c *ui.Context) {
			ui.Column(c).FillWidth().Children(func() {
				m.configRoutesSection(c, lightPalette)
				m.runPreviewPanel(c, lightPalette)
			})
		}, 900, 1500)
		clickAccessByName(t, v, fmt.Sprintf("%s #%d", m.Text("routeEditBtn"), 1))
		clickAccessByName(t, v, fmt.Sprintf("%s #%d", m.Text("routeInspectToggle"), 1))
		p, err := m.resolveRunPreview()
		if err != nil {
			t.Fatal(err)
		}
		if p.Model.Unknown != "previewRole" || p.Effort.Value != "low" || p.Effort.Source != "config" {
			t.Fatalf("unknown role masked unrelated fields: %+v", p)
		}
		if !v.HasText(m.Text("previewRole")) || !v.HasText(m.Text("effortLow")) {
			t.Fatalf("missing role preview: %q", v.Texts())
		}
		clickLowestButton(t, v, m.roleLabel("OWNER"))
		v.Frame()
		p, err = m.resolveRunPreview()
		wantRoleSource := fmt.Sprintf(m.Text("sourceRoute"), "owners")
		if err != nil || p.Model.Value != "p/owner" || m.localizedResolutionSource(p.Model.Source) != wantRoleSource {
			t.Fatalf("owner role: %+v err=%v", p, err)
		}
		clickLowestButton(t, v, m.roleLabel("NONE"))
		v.Frame()
		p, err = m.resolveRunPreview()
		if err != nil || p.Model.Value != "p/global" || m.localizedResolutionSource(p.Model.Source) != m.Text("sourceGlobalDefault") {
			t.Fatalf("definite miss should fall back: %+v err=%v", p, err)
		}
		if m.cfgDirty || len(m.cfgForm.Routes) != len(cfg.Routes) {
			t.Fatal("sample changes entered the draft")
		}

		// No sample data at all: rows explain uncertainty instead of inventing a value.
		noSampleCfg := store.Config{
			Model:     "p/global",
			Effort:    "low",
			Providers: []store.ProviderConfig{{Name: "p", BaseURL: "https://p.example/v1"}},
			Routes:    []store.RouteConfig{{Name: "personal", Authors: []string{"@alex"}, Model: "p/route"}},
		}
		nm := NewModel(&fakeClient{})
		nm.cfgBase, nm.cfgForm, nm.cfgFormInit = noSampleCfg, newConfigForm(noSampleCfg), true
		nm.status.Language = "en"
		nv := ui.NewTester(func(c *ui.Context) {
			ui.Column(c).FillWidth().Children(func() {
				nm.configRoutesSection(c, lightPalette)
				nm.runPreviewPanel(c, lightPalette)
			})
		}, 900, 1500)
		clickAccessByName(t, nv, fmt.Sprintf("%s #%d", nm.Text("routeEditBtn"), 1))
		clickAccessByName(t, nv, fmt.Sprintf("%s #%d", nm.Text("routeInspectToggle"), 1))
		np, err := nm.resolveRunPreview()
		if err != nil || np.Model.Unknown != "previewAuthor" || np.Effort.Value != "low" {
			t.Fatalf("no sample preview: %+v err=%v", np, err)
		}
		if !nv.HasText(nm.Text("routeInspectNoSamples")) || !nv.HasText(nm.Text("previewAuthor")) {
			t.Fatalf("missing no-sample explanation: %q", nv.Texts())
		}
	})
}

func TestUIRulesInspectSamplesAndInvalidDraft(t *testing.T) {
	cfg := store.Config{
		Model:     "p/global",
		Effort:    "low",
		Providers: []store.ProviderConfig{{Name: "p", BaseURL: "https://p.example/v1"}},
		Routes: []store.RouteConfig{
			{Name: "team", Repos: []string{"org/*"}, Authors: []string{"@alex"}, Model: "p/team", Effort: "high"},
		},
	}
	m := NewModel(&fakeClient{})
	m.cfgBase, m.cfgForm, m.cfgFormInit = cfg, newConfigForm(cfg), true
	m.status.Language = "en"
	m.discovery.inventory = api.WatchInventory{State: "complete", Repos: []api.WatchRepo{{Name: "org/app"}}}
	m.prs = []engine.PRView{{Author: "alex"}}
	v := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).FillWidth().Children(func() {
			m.configRoutesSection(c, lightPalette)
			m.runPreviewPanel(c, lightPalette)
		})
	}, 900, 1500)
	clickAccessByName(t, v, fmt.Sprintf("%s #%d", m.Text("routeEditBtn"), 1))
	clickAccessByName(t, v, fmt.Sprintf("%s #%d", m.Text("routeInspectToggle"), 1))
	if !v.HasText(m.Text("routeInspectSample")) || !v.HasText(m.Text("routeFieldColumn")) || !v.HasText(m.Text("routeSourceColumn")) {
		t.Fatalf("inspect header missing: %q", v.Texts())
	}
	if err := v.Click("org/app"); err != nil {
		t.Fatalf("pick repo sample: %v", err)
	}
	v.Frame()
	if err := v.Click("@alex"); err != nil {
		t.Fatalf("pick account sample: %v", err)
	}
	v.Frame()
	p, err := m.resolveRunPreview()
	if err != nil || p.Model.Value != "p/team" || m.runPreviewRepo != "org/app" || m.runPreviewAuthor != "alex" {
		t.Fatalf("sample state: %+v repo=%q author=%q err=%v", p, m.runPreviewRepo, m.runPreviewAuthor, err)
	}
	clickLowestButton(t, v, m.roleLabel("MEMBER"))
	v.Frame()
	p, err = m.resolveRunPreview()
	wantSource := fmt.Sprintf(m.Text("sourceRoute"), "team")
	if err != nil || p.Model.Value != "p/team" || p.Effort.Value != "high" || m.localizedResolutionSource(p.Model.Source) != wantSource {
		t.Fatalf("resolved sample: %+v err=%v", p, err)
	}
	if !v.HasText(wantSource) || !v.HasText("p/team") || !v.HasText(m.effortValueLabel("high")) {
		t.Fatalf("inspect rows missing result/source: %q", v.Texts())
	}
	if m.cfgDirty || len(m.cfgForm.Repos) != 0 || m.cfgForm.WatchOwners != "" || len(cfg.Repos) != 0 || len(cfg.Watch.Owners) != 0 {
		t.Fatalf("samples touched draft or watch: dirty=%v repos=%+v owners=%q", m.cfgDirty, m.cfgForm.Repos, m.cfgForm.WatchOwners)
	}

	// Invalid drafts replace stale rows with the validation error.
	m.cfgForm.Routes[0].Timeout = "bad"
	m.routeEditing["route-edit:0:inspect"] = true
	iv := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).FillWidth().Padding(12, 12).Children(func() {
			m.routeInspectPanel(c, lightPalette, m.routeChoices())
		})
	}, 700, 900)
	invalidPrefix, _, _ := strings.Cut(m.Text("routeInspectInvalid"), "%s")
	if !iv.HasText(invalidPrefix) || !iv.HasText("routes[0].timeout") || iv.HasText("p/team") {
		t.Fatalf("invalid draft kept stale rows: %q", iv.Texts())
	}
}

func TestUIRulesNoticesFollowMovedAndDeletedRules(t *testing.T) {
	t.Run("reorder keeps notices on the rule that owns the pattern", func(t *testing.T) {
		cfg := store.Config{
			Model:     "p/global",
			Providers: []store.ProviderConfig{{Name: "p", BaseURL: "https://p.example/v1"}},
			Routes: []store.RouteConfig{
				{Name: "bad-pattern", Repos: []string{"org/*", "/work/app", "org/["}, Model: "p/model"},
				{Name: "clean", Repos: []string{"org/app"}, Model: "p/other"},
			},
		}
		m := NewModel(&fakeClient{})
		m.cfgBase, m.cfgForm, m.cfgFormInit = cfg, newConfigForm(cfg), true
		m.status.Language = "en"
		m.configNotices = []store.ConfigNotice{
			{Field: "routes[0].repos[1]", Code: store.NoticeRoutePathPattern, Value: "/work/app"},
			{Field: "routes[0].repos[2]", Code: store.NoticeInvalidRepoPattern, Value: "org/["},
		}
		v := ui.NewTester(func(c *ui.Context) {
			ui.Column(c).FillWidth().Padding(12, 12).Children(func() { m.configRoutesSection(c, lightPalette) })
		}, 900, 1300)
		pathBefore := fmt.Sprintf(m.Text("noticeRoutePathPattern"), "routes[0].repos[1]", "/work/app")
		invalidBefore := fmt.Sprintf(m.Text("noticeInvalidRepoPattern"), "routes[0].repos[2]", "org/[")
		if !v.HasText(pathBefore) || !v.HasText(invalidBefore) {
			t.Fatalf("initial notices missing: %q", v.Texts())
		}

		clickAccessByName(t, v, fmt.Sprintf("%s #%d", m.Text("poolMoveUp"), 2))
		if got := []string{m.cfgForm.Routes[0].Name, m.cfgForm.Routes[1].Name}; !slices.Equal(got, []string{"clean", "bad-pattern"}) {
			t.Fatalf("order after move: %v", got)
		}
		texts := v.Texts()
		pathMoved := fmt.Sprintf(m.Text("noticeRoutePathPattern"), "routes[1].repos[1]", "/work/app")
		invalidMoved := fmt.Sprintf(m.Text("noticeInvalidRepoPattern"), "routes[1].repos[2]", "org/[")
		pos := func(s string) int { return slices.Index(texts, s) }
		if pos(pathMoved) < 0 || pos(invalidMoved) < 0 {
			t.Fatalf("moved notices missing: %q", texts)
		}
		if pos(pathBefore) >= 0 || pos(invalidBefore) >= 0 {
			t.Fatalf("old index notice remained after move: %q", texts)
		}
		title2 := "#2 bad-pattern"
		if pos(title2) < 0 || pos(title2) > pos(pathMoved) || pos(pathMoved) > pos(invalidMoved) {
			t.Fatalf("moved notices not attached under rule 2: title=%d path=%d invalid=%d texts=%q", pos(title2), pos(pathMoved), pos(invalidMoved), texts)
		}

		// Moving it back restores the original index and still follows the rule.
		clickAccessByName(t, v, fmt.Sprintf("%s #%d", m.Text("poolMoveDown"), 1))
		texts = v.Texts()
		if !v.HasText(pathBefore) || !v.HasText(invalidBefore) || slices.Contains(texts, pathMoved) || slices.Contains(texts, invalidMoved) {
			t.Fatalf("notices after reverting order: %q", texts)
		}
		if pos := func(s string) int { return slices.Index(texts, s) }; pos(pathBefore) < pos("#1 bad-pattern") || pos(pathBefore) > pos("#2 clean") {
			t.Fatalf("reverted notice not inside rule 1: %q", texts)
		}
	})

	t.Run("deleting a preceding rule keeps the notice on its original rule", func(t *testing.T) {
		cfg := store.Config{
			Model:     "p/global",
			Providers: []store.ProviderConfig{{Name: "p", BaseURL: "https://p.example/v1"}},
			Routes: []store.RouteConfig{
				{Name: "clean", Repos: []string{"org/app"}, Model: "p/model"},
				{Name: "bad-pattern", Repos: []string{"org/*", "/work/app"}, Model: "p/other"},
			},
		}
		m := NewModel(&fakeClient{})
		m.cfgBase, m.cfgForm, m.cfgFormInit = cfg, newConfigForm(cfg), true
		m.status.Language = "en"
		m.configNotices = []store.ConfigNotice{
			{Field: "routes[1].repos[1]", Code: store.NoticeRoutePathPattern, Value: "/work/app"},
		}
		v := ui.NewTester(func(c *ui.Context) {
			ui.Column(c).FillWidth().Padding(12, 12).Children(func() { m.configRoutesSection(c, lightPalette) })
		}, 900, 1300)
		before := fmt.Sprintf(m.Text("noticeRoutePathPattern"), "routes[1].repos[1]", "/work/app")
		if !v.HasText(before) {
			t.Fatalf("initial notice missing: %q", v.Texts())
		}
		clickAccessByName(t, v, fmt.Sprintf("%s #%d", m.Text("cfgDelete"), 1))
		if len(m.cfgForm.Routes) != 1 || m.cfgForm.Routes[0].Name != "bad-pattern" || !slices.Equal(m.cfgForm.Routes[0].Repos, []string{"org/*", "/work/app"}) {
			t.Fatalf("draft after deleting rule 1: %+v", m.cfgForm.Routes)
		}
		texts := v.Texts()
		after := fmt.Sprintf(m.Text("noticeRoutePathPattern"), "routes[0].repos[1]", "/work/app")
		if slices.Contains(texts, before) || !v.HasText(after) {
			t.Fatalf("notice kept old index after deletion: %q", texts)
		}
		if title := "#1 bad-pattern"; slices.Index(texts, title) < 0 || slices.Index(texts, title) > slices.Index(texts, after) {
			t.Fatalf("notice not attached to the surviving bad rule: %q", texts)
		}
	})
}

func TestUIRulesInlineNoticesAndPeopleDraftPreservation(t *testing.T) {
	cfg := store.Config{
		Model:     "p/global",
		Providers: []store.ProviderConfig{{Name: "p", BaseURL: "https://p.example/v1"}},
		Repos:     []store.RepoConfig{{Name: "org/app"}},
		People:    []store.PersonConfig{{Login: "alice", Model: "p/personal", Effort: "high"}},
		Pools:     map[string]store.PoolConfig{"heavy": {Models: []string{"p/heavy"}}},
		Routes: []store.RouteConfig{{
			Name: "bad-pattern", Repos: []string{"/work/app", "org/["}, Authors: []string{"MEMBER"}, Model: "p/route",
		}},
	}
	// Keep the async provider-model refresh on the same status and config so
	// opening the person model picker cannot relabel or reset the fixture.
	m := NewModel(&fakeClient{status: api.Status{Language: "en", APIVersion: api.APIVersion}, cfg: cfg, hasCfg: true})
	m.cfgBase, m.cfgForm, m.cfgFormInit = cfg, newConfigForm(cfg), true
	m.status.Language = "en"
	m.providerStatusLoaded = true
	m.configNotices = []store.ConfigNotice{
		{Field: "routes[0].repos[0]", Code: store.NoticeRoutePathPattern, Value: "/work/app"},
		{Field: "routes[0].repos[1]", Code: store.NoticeInvalidRepoPattern, Value: "org/["},
	}
	v := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).FillWidth().Children(func() {
			m.configRoutesSection(c, lightPalette)
		})
	}, 900, 1300)
	for _, want := range []string{
		fmt.Sprintf(m.Text("noticeRoutePathPattern"), "routes[0].repos[0]", "/work/app"),
		fmt.Sprintf(m.Text("noticeInvalidRepoPattern"), "routes[0].repos[1]", "org/["),
	} {
		if !v.HasText(want) {
			t.Fatalf("rule row missing notice %q: %q", want, v.Texts())
		}
	}
	// Simple -> advanced -> simple round-trips without touching the draft.
	simpleCfg := cfg
	simpleCfg.Routes = []store.RouteConfig{{Name: "simple", Repos: []string{"org/app"}, Authors: []string{"MEMBER"}, Model: "p/route"}}
	sm := NewModel(&fakeClient{})
	sm.cfgBase, sm.cfgForm, sm.cfgFormInit = simpleCfg, newConfigForm(simpleCfg), true
	sm.status.Language = "en"
	sv := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).FillWidth().Children(func() { sm.configRoutesSection(c, lightPalette) })
	}, 900, 1300)
	clickAccessByName(t, sv, fmt.Sprintf("%s #%d", sm.Text("routeEditBtn"), 1))
	if err := sv.Click(sm.Text("routeAdvanced")); err != nil {
		t.Fatalf("advanced: %v", err)
	}
	sv.Frame()
	if err := sv.Click(sm.Text("routeBasic")); err != nil {
		t.Fatalf("basic: %v", err)
	}
	sv.Frame()
	if sm.cfgDirty || !reflect.DeepEqual(sm.cfgForm.Routes, simpleCfg.Routes) {
		t.Fatalf("round trip changed draft: dirty=%v routes=%+v", sm.cfgDirty, sm.cfgForm.Routes)
	}
	// An unknown repository token forces advanced mode and is kept verbatim.
	unknownCfg := cfg
	unknownCfg.Routes = []store.RouteConfig{{Name: "unknown", Repos: []string{"org/*", "!org/old"}, Model: "p/route"}}
	um := NewModel(&fakeClient{})
	um.cfgBase, um.cfgForm, um.cfgFormInit = unknownCfg, newConfigForm(unknownCfg), true
	um.status.Language = "en"
	uv := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).FillWidth().Children(func() { um.configRoutesSection(c, lightPalette) })
	}, 900, 1300)
	clickAccessByName(t, uv, fmt.Sprintf("%s #%d", um.Text("routeEditBtn"), 1))
	if !uv.HasText(um.Text("routeAdvanced")) || uv.HasText(um.Text("routeBasic")) {
		t.Fatalf("unknown patterns should stay advanced: %q", uv.Texts())
	}
	if !slices.Equal(um.cfgForm.Routes[0].Repos, []string{"org/*", "!org/old"}) {
		t.Fatalf("unknown patterns changed: %q", um.cfgForm.Routes[0].Repos)
	}

	// People overrides keep their untouched fields such as effort when the
	// model changes, and the layout applies the draft only on Apply.
	pv := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).FillWidth().Padding(12, 12).Children(func() {
			m.configPeopleSection(c, lightPalette)
		})
	}, 700, 500)
	if err := pv.Click(m.Text("modelChange")); err != nil {
		t.Fatalf("open person picker: %v", err)
	}
	pv.Frame()
	if err := pv.Click("@heavy"); err != nil {
		t.Fatalf("pick pool for person: %v", err)
	}
	pv.Frame()
	if m.cfgForm.People[0].Model != "@heavy" || m.cfgForm.People[0].Effort != "high" || !m.cfgDirty {
		t.Fatalf("person edit lost fields: %+v dirty=%v", m.cfgForm.People[0], m.cfgDirty)
	}
	next, err := m.cfgForm.toConfig(cfg)
	if err != nil || next.People[0].Model != "@heavy" || next.People[0].Effort != "high" || next.Routes[0].Repos[0] != "/work/app" {
		t.Fatalf("people projection: %+v err=%v", next.People, err)
	}
}

func TestPoolOverflowAndModelConcurrencyUI(t *testing.T) {
	t.Run("pool overflow toggle and per-member max_concurrency edit validate and undo", func(t *testing.T) {
		cfg := store.Config{
			Model: "@daily",
			Providers: []store.ProviderConfig{
				{Name: "p1", BaseURL: "https://p1.example/v1"},
				{Name: "p2", BaseURL: "https://p2.example/v1"},
			},
			Pools: map[string]store.PoolConfig{
				"daily": {Strategy: store.PoolStrategyFailover, Models: []string{"p1/m1", "p2/m2"}},
			},
		}
		m := NewModel(&fakeClient{})
		m.cfgBase, m.cfgForm, m.cfgFormInit = cfg, newConfigForm(cfg), true
		m.status.Language = "en"
		m.SetExpanded("pool:daily", true)

		v := ui.NewTester(func(c *ui.Context) { m.configModelPoolsSection(c, lightPalette) }, 900, 1200)
		if v.HasText(m.Text("poolOverflowLabel")) {
			t.Fatal("overflow should start folded")
		}
		clickAccessByName(t, v, m.Text("poolAdvanced")+" @daily")
		if !v.HasText(m.Text("poolOverflowLabel")) {
			t.Fatalf("missing overflow switch: %q", v.Texts())
		}
		clickAccessByName(t, v, m.Text("poolOverflowLabel"))
		if !m.cfgForm.Pools["daily"].Overflow || !m.cfgDirty {
			t.Fatalf("overflow toggle did not stage: %+v dirty=%v", m.cfgForm.Pools["daily"], m.cfgDirty)
		}
		summary := m.configGroupSummary(m.cfgForm.Pools)
		if !strings.Contains(summary, m.Text("poolOverflowTag")) || strings.Contains(summary, m.Text("effortFollowDefault")) {
			t.Fatalf("pool summary unexpected: %q", summary)
		}

		// Edit member concurrency inline.
		fieldLabel := fmt.Sprintf(m.Text("modelConcurrencyFor"), "p1/m1")
		clickAccessByName(t, v, fieldLabel)
		v.Type("20")
		v.Frame()
		next, err := m.cfgForm.toConfig(cfg)
		if err != nil || next.Models["p1/m1"].MaxConcurrency != 20 {
			t.Fatalf("member max_concurrency projection: %+v err=%v", next.Models, err)
		}
		modelSummary := m.configGroupSummary(next.Models)
		if !strings.Contains(modelSummary, "20") || strings.Contains(modelSummary, m.Text("effortFollowDefault")) {
			t.Fatalf("model summary unexpected: %q", modelSummary)
		}

		// Valid-then-invalid edit produces only 1 pending concurrency entry, not a duplicate "models" group.
		m.setModelConcurrencyInput("p1/m1", "", "abc")
		v.Frame()
		if _, err := m.cfgForm.toConfig(cfg); err == nil {
			t.Fatal("expected invalid max_concurrency error")
		}
		fields := m.pendingConfigFields()
		if !slices.Contains(fields, "models.p1/m1.max_concurrency") || slices.Contains(fields, "models") {
			t.Fatalf("pending fields should only contain single invalid concurrency entry: %v", fields)
		}
		// Single-field undo preserves staged Protocol override on the same model.
		m.setModelProtocolOverride("p1/m1", "m1", llm.ProtocolAnthropic)
		b := newConfigForm(m.cfgBase)
		ch := m.configChange("models.p1/m1.max_concurrency", &b)
		ch.undo()
		m.stageConfigEdit()
		next, err = m.cfgForm.toConfig(cfg)
		if err != nil || next.Models["p1/m1"].MaxConcurrency != 0 || next.Models["p1/m1"].Protocol != llm.ProtocolAnthropic {
			t.Fatalf("undo did not preserve protocol while clearing invalid concurrency: %+v err=%v", next.Models, err)
		}
		m.setModelProtocolOverride("p1/m1", "m1", "")

		// Creating a new pool preserves NewPoolOverflow across background keepPendingAdditions.
		m.cfgForm.NewPoolName = "burst"
		m.cfgForm.NewPoolMembers = []string{"p1/m1", "p2/m2"}
		m.cfgForm.NewPoolOverflow = true
		rebuilt := newConfigForm(cfg)
		rebuilt.keepPendingAdditions(m.cfgForm)
		if !rebuilt.NewPoolOverflow {
			t.Fatal("keepPendingAdditions dropped NewPoolOverflow")
		}
		if !m.saveNewPoolDraft() {
			t.Fatalf("saveNewPoolDraft failed: %v", m.ActionError())
		}
		if !m.cfgForm.Pools["burst"].Overflow || m.cfgForm.NewPoolOverflow {
			t.Fatalf("new pool overflow = %v, form reset = %v", m.cfgForm.Pools["burst"].Overflow, m.cfgForm.NewPoolOverflow)
		}
	})

	t.Run("coexisting bare and canonical keys, jumpToConfigField, and legacy dirty recovery", func(t *testing.T) {
		cfg := store.Config{
			Model: "@daily",
			Providers: []store.ProviderConfig{
				{Name: "p1", BaseURL: "https://p1.example/v1"},
			},
			Models: map[string]store.ModelSettings{
				"p1/m1": {Protocol: llm.ProtocolAnthropic},
				"m1":    {MaxConcurrency: 12},
			},
			Pools: map[string]store.PoolConfig{
				"daily": {Strategy: store.PoolStrategyFailover, Models: []string{"p1/m1"}},
			},
			Watch: store.WatchConfig{Owners: []string{"bad owner"}},
		}
		m := NewModel(&fakeClient{})
		m.cfgBase, m.cfgForm, m.cfgFormInit = cfg, newConfigForm(cfg), true
		m.status.Language = "en"

		// Reading finds active bare MaxConcurrency=12 even when canonical key holds Protocol.
		if _, raw := m.getModelConcurrencyInput("p1/m1", "m1"); raw != "12" {
			t.Fatalf("coexisting bare+canon read = %q, want 12", raw)
		}
		// Clearing to default clears the bare override so runtime restores unlimited (0).
		m.setModelConcurrencyInput("p1/m1", "m1", "")
		if got := store.ModelConcurrency(m.cfgForm.reviewDraft(cfg), "p1/m1"); got != 0 {
			t.Fatalf("after clearing default, ModelConcurrency = %d, want 0 (unlimited)", got)
		}

		// Restoring original value under a legacy invalid owner config does not leave cfgDirty stuck.
		m.setModelConcurrencyInput("p1/m1", "m1", "12")
		if m.cfgDirty {
			t.Fatalf("cfgDirty stuck true after restoring baseline under legacy error: inputs=%v models=%+v", m.cfgForm.ModelConcurrencyInputs, m.cfgForm.Models)
		}

		// jumpToConfigField routes models.<key>.max_concurrency to Model Pools and expands + sets pool-scoped focus key.
		m.SetActivePage(PageConfig)
		m.SetConfigSubPage(ConfigSubPolling)
		m.SetExpanded("pool:daily", false)
		m.jumpToConfigField("models.m1.max_concurrency")
		if m.ConfigSubPage() != ConfigSubModel || m.modelTab != modelsPools || !m.IsExpanded("pool:daily") {
			t.Fatalf("jumpToConfigField landed on sub=%d tab=%d expanded=%v", m.ConfigSubPage(), m.modelTab, m.IsExpanded("pool:daily"))
		}
		if m.focusConfigKey != poolMemberConcurrencyFocusKey("daily", "m1") {
			t.Fatalf("focusConfigKey = %q", m.focusConfigKey)
		}
	})

	t.Run("polling shortcut and concrete model concurrency presets work", func(t *testing.T) {
		cfg := store.DefaultConfig()
		cfg.Language = "en"
		cfg.Model = "@daily"
		cfg.Providers = []store.ProviderConfig{{Name: "magpie", BaseURL: "http://127.0.0.1:3425/v1"}}
		cfg.Pools = map[string]store.PoolConfig{
			"daily": {Strategy: store.PoolStrategyFailover, Models: []string{"magpie/deepseek-v4.1-flash"}},
		}
		m, _ := phaseBFixture(t, cfg)
		m.SetActivePage(PageConfig)
		m.SetConfigSubPage(ConfigSubPolling)
		v := ui.NewTester(m.View, 1180, 900)
		if err := v.Click(m.Text("advancedToggle")); err != nil {
			t.Fatal(err)
		}
		v.Frame()
		wantPoolSummary := fmt.Sprintf(m.Text("cfgWorkerLimitPoolUnlimited"), "@daily")
		if !v.HasText(wantPoolSummary) {
			t.Fatalf("missing pool worker limit summary %q on polling page: %q", wantPoolSummary, v.Texts())
		}
		if err := v.Click(m.Text("cfgEditModelConcurrency")); err != nil {
			t.Fatalf("click edit model concurrency: %v", err)
		}
		v.Frame()
		if m.ConfigSubPage() != ConfigSubModel || m.modelTab != modelsPools || !m.IsExpanded("pool:daily") {
			t.Fatalf("polling shortcut landed on sub=%d tab=%d expanded=%v", m.ConfigSubPage(), m.modelTab, m.IsExpanded("pool:daily"))
		}
		// Focus key should have been consumed by the mounted inline concurrency input.
		if m.focusConfigKey != "" {
			t.Fatalf("focusConfigKey was not consumed: %q", m.focusConfigKey)
		}

		// Concrete default model shows unlimited summary by default, presets, and saves max_concurrency cleanly.
		m.cfgForm.Model = "magpie/deepseek-v4.1-flash"
		m.cfgBase.Model = "magpie/deepseek-v4.1-flash"
		if got := m.pollingWorkerLimitSummary(); got != m.Text("cfgWorkerLimitUnlimited") {
			t.Fatalf("concrete polling summary = %q", got)
		}
		m.JumpToModelConcurrency()
		if m.modelTab != modelsDefault {
			t.Fatalf("concrete default model landed on tab %d, want modelsDefault", m.modelTab)
		}
		dv := ui.NewTester(func(c *ui.Context) { m.configModelDefaultOverview(c, lightPalette) }, 900, 900)
		if err := dv.Click("16"); err != nil {
			t.Fatalf("click preset 16: %v", err)
		}
		dv.Frame()
		next, err := m.cfgForm.toConfig(m.cfgBase)
		if err != nil || next.Models["magpie/deepseek-v4.1-flash"].MaxConcurrency != 16 {
			t.Fatalf("preset 16 projection: %+v err=%v", next.Models, err)
		}
		if err := dv.Click(m.Text("modelConcurrencyUnlimited")); err != nil {
			t.Fatalf("click unlimited preset: %v", err)
		}
		dv.Frame()
		next, err = m.cfgForm.toConfig(m.cfgBase)
		if err != nil || len(next.Models) != 0 || m.cfgDirty {
			t.Fatalf("default preset did not restore clean state: %+v err=%v dirty=%v", next.Models, err, m.cfgDirty)
		}
	})
}
