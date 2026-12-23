package tray

import (
	"fmt"
	"reflect"
	"slices"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/store"
)

func TestRepoExceptionsContextAndPreview(t *testing.T) {
	click := func(t *testing.T, v *ui.Tester, label string) {
		t.Helper()
		if err := v.Click(label); err != nil {
			t.Fatal(err)
		}
		v.Frame()
	}
	for _, lang := range []string{"zh", "en", "ja"} {
		t.Run(lang, func(t *testing.T) {
			cfg := store.Config{Model: "global", People: []store.PersonConfig{{Login: "alex", Effort: "high"}}}
			m := NewModel(&fakeClient{})
			m.status.Language = lang
			m.cfgBase, m.cfgForm, m.cfgFormInit = cfg, newConfigForm(cfg), true
			v := ui.NewTester(func(c *ui.Context) {
				ui.Column(c).FillWidth().Children(func() { m.configRepoExceptions(c, lightPalette) })
			}, 480, 1200)
			if !v.HasText(m.Text("rulesEmptyNew")) || !v.HasText(m.Text("cfgPeopleSec")) || v.HasText(m.Text("runPreviewRole")) || !v.HasText("+ "+m.Text("ruleAddToggleNew")) {
				t.Fatal(v.Texts())
			}
			click(t, v, m.Text("routeTry"))
			m.runPreviewRepo, m.runPreviewAuthor = "other/app", "@alex"
			v.Frame()
			if !v.HasText(m.Text("routeTryHint")) || !v.HasText(m.Text("sourcePersonShort")) || v.HasText(m.Text("previewJob")) {
				t.Fatal(v.Texts())
			}
			click(t, v, m.Text("routeAllResults"))
			if !v.HasText(m.Text("previewJob")) || m.cfgDirty || len(m.cfgForm.Routes) != 0 || len(m.cfgForm.Repos) != 0 {
				t.Fatal(v.Texts())
			}
		})
	}
	t.Run("compact repository preview", func(t *testing.T) {
		m, _ := repoTaskFixture(t, "en")
		m.repoQuery = "margo"
		m.SetExpanded("inventory:klarkxy/margo", true)
		v := ui.NewTester(m.View, 360, 550)
		v.Frame()
		click(t, v, m.Text("pickerEditRoutes"))
		visibleLabel(t, v, m.Text("repoBackToList"), 360, 550)
		visibleLabel(t, v, m.Text("routeTryHint"), 360, 550)
		if m.runPreviewRepo != "klarkxy/margo" {
			t.Fatal("missing repository sample")
		}
	})
	t.Run("undo only the move with an invalid draft", func(t *testing.T) {
		m, _ := repoTaskFixture(t, "en")
		m.repoTab = reposRoutes
		cfg := m.cfgBase
		cfg.Routes = []store.RouteConfig{{Name: "team", Model: "first"}, {Name: "other", Model: "second"}}
		m.cfgBase, m.cfgForm = cfg, newConfigForm(cfg)
		m.cfgForm.Routes[0].Effort = "high"
		m.cfgForm.WatchTimeout = "0s"
		m.stageConfigEdit()
		before := slices.Clone(m.cfgForm.Routes)
		v := ui.NewTester(m.View, 1164, 1500)
		v.Frame()
		clickAccessByName(t, v, m.Text("poolMoveUp")+" #2")
		if m.cfgForm.Routes[0].Name != "other" || !v.HasText("watch.job_timeout") || v.HasText(m.Text("routeAllResults")) {
			t.Fatal(v.Texts())
		}
		click(t, v, m.Text("routeUndoMove"))
		if !reflect.DeepEqual(m.cfgForm.Routes, before) || m.cfgForm.WatchTimeout != "0s" || !m.cfgDirty || m.previewOpen {
			t.Fatal("undo lost earlier edits or preview state")
		}
	})
	t.Run("reorder and return to excluded repository", func(t *testing.T) {
		const repo = "klarkxy/archive-01"
		cfg := store.DefaultConfig()
		cfg.Model = "global"
		cfg.Watch.Authors = []string{"OWNER"}
		cfg.Watch.AutoPost = false
		cfg.Routes = []store.RouteConfig{
			{Name: "org", Repos: []string{"klarkxy/*", "!klarkxy/private"}, Model: "first"},
			{Name: "role", Authors: []string{"CONTRIBUTOR"}, Model: "second"},
			{Name: "person", Authors: []string{"@alex"}, Effort: "high"},
		}
		m, f := discoveryT10Fixture(t, cfg, discoveryF58(false))
		m.repoQuery = "archive-01"
		m.inventoryFilter = inventoryAll
		m.SetExpanded("inventory:"+repo, true)
		m.cfgForm.NewRouteRepos = "other/*, !other/private"
		m.runPreviewRepo = "other/app"
		v := ui.NewTester(m.View, 1164, 1700)
		click(t, v, m.Text("pickerEditRoutes"))
		if m.runPreviewRepo != repo || m.runPreviewAuthor != "" || m.runPreviewRoleIdx != 0 || !v.HasText(m.Text("routeTryHint")) {
			t.Fatal(v.Texts())
		}
		m.runPreviewAuthor = "@alex"
		m.runPreviewRoleIdx = slices.Index(knownRoles, "CONTRIBUTOR") + 1
		v.Frame()
		matches := fmt.Sprintf(m.Text("routeMatched"), "#1, #2, #3")
		verify := func(model, rule string) {
			t.Helper()
			p, err := m.resolveRunPreview()
			if err != nil || p.Model.Value != model || p.Effort.Value != "high" || !v.HasText(matches) || !v.HasText(fmt.Sprintf(m.Text("sourceRoute"), rule)) || !v.HasText(fmt.Sprintf(m.Text("sourceRoute"), "person")) {
				t.Fatalf("%+v %v %q", p, err, v.Texts())
			}
		}
		verify("first", "org")
		clickAccessByName(t, v, m.Text("poolMoveUp")+" #2")
		verify("second", "role")
		m.runPreviewAuthor = "someone"
		v.Frame()
		click(t, v, m.Text("routeUndoMove"))
		verify("first", "org")
		if m.cfgDirty || !reflect.DeepEqual(m.cfgForm.Routes, cfg.Routes) {
			t.Fatal("undo did not restore the original draft")
		}
		m.runPreviewRoleIdx = 0
		v.Frame()
		if !v.HasText(fmt.Sprintf(m.Text("routeUncertain"), "#2")) || !v.HasText(fmt.Sprintf(m.Text("sourceRoute"), "org")) {
			t.Fatal(v.Texts())
		}
		m.cfgForm.WatchTimeout = "0s"
		v.Frame()
		if v.HasText(fmt.Sprintf(m.Text("sourceRoute"), "org")) || v.HasText(m.Text("routeAllResults")) || !v.HasText("watch.job_timeout") {
			t.Fatal(v.Texts())
		}
		m.cfgForm.WatchTimeout = newConfigForm(cfg).WatchTimeout
		click(t, v, m.Text("repoBackToList"))
		if m.repoTab != reposList || m.repoSelection != repo || m.repoQuery != "archive-01" || m.inventoryFilter != inventoryAll || m.cfgForm.NewRouteRepos != "other/*, !other/private" || m.runPreviewRepo != "other/app" {
			t.Fatal("return lost selection, query, filter or input")
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.saveCalls != 0 || m.cfgDirty || !slices.Equal(m.cfgBase.Watch.Authors, []string{"OWNER"}) || m.cfgBase.Watch.AutoPost || len(m.cfgForm.Repos) != 0 {
			t.Fatal("preview changed screening, authorization or watched repositories")
		}
	})
}

func TestRouteMoveAcrossRepositoryVisits(t *testing.T) {
	for _, action := range []string{"undo", "different repository", "edit", "discard", "new generation"} {
		t.Run(action, func(t *testing.T) {
			const repo = "klarkxy/margo"
			cfg := store.DefaultConfig()
			cfg.Model = "global"
			cfg.Routes = []store.RouteConfig{{Name: "first", Model: "first"}, {Name: "second", Model: "second"}}
			m, _ := discoveryT10Fixture(t, cfg, discoveryF58(false))
			m.repoQuery = "margo"
			m.SetExpanded("inventory:"+repo, true)
			v := ui.NewTester(m.View, 1164, 1700)
			v.Frame()
			click := func(key string) {
				t.Helper()
				if err := v.Click(m.Text(key)); err != nil {
					t.Fatal(err)
				}
				v.Frame()
			}
			click("pickerEditRoutes")
			m.runPreviewAuthor = "alice"
			v.Frame()
			clickAccessByName(t, v, m.Text("poolMoveUp")+" #2")
			if !v.HasText(m.Text("routeUndoMove")) {
				t.Fatal("move missing")
			}
			click("repoBackToList")
			switch action {
			case "different repository":
				m.openRepoList("klarkxy/archive-01")
				m.inventoryFilter = inventoryAll
				m.SetExpanded("inventory:klarkxy/archive-01", true)
			case "edit":
				m.cfgForm.Routes[0].Effort = "high"
				m.stageConfigEdit()
			case "discard":
				if err := m.prepareConfigReload()(t.Context()); err != nil {
					t.Fatal(err)
				}
				m.syncConfigFormUI()
				if m.cfgDirty || !reflect.DeepEqual(m.cfgForm.Routes, cfg.Routes) {
					t.Fatal("discard failed")
				}
			case "new generation":
				m.cfgFormGen++
			}
			v.Frame()
			click("pickerEditRoutes")
			if action == "different repository" {
				click("routeUndoMove")
				if m.runPreviewRepo != "klarkxy/archive-01" || m.runPreviewAuthor != "" || !reflect.DeepEqual(m.cfgForm.Routes, cfg.Routes) {
					t.Fatal("undo replaced another repository's sample")
				}
				return
			}
			if action != "undo" {
				if v.HasText(m.Text("routeUndoMove")) || m.canUndoRouteMove() {
					t.Fatal("expired move revived")
				}
				return
			}
			if m.cfgForm.Routes[0].Name != "second" || !v.HasText(m.Text("routeUndoMove")) {
				t.Fatal("return lost pending move")
			}
			click("routeUndoMove")
			if m.cfgDirty || !reflect.DeepEqual(m.cfgForm.Routes, cfg.Routes) || m.runPreviewAuthor != "alice" {
				t.Fatal("undo lost order or sample")
			}
			click("repoBackToList")
			click("pickerEditRoutes")
			if v.HasText(m.Text("routeUndoMove")) {
				t.Fatal("consumed move revived")
			}
		})
	}
}
