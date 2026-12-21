package tray

import (
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/store"
)

func TestRepoAdvancedFieldNavigation(t *testing.T) {
	for _, field := range []string{"model", "intensity", "effort", "plan", "language", "inline_min_severity"} {
		m := NewModel(&fakeClient{})
		m.jumpToConfigField("repos.Org/app.lib." + field)
		group := "model"
		if field == "inline_min_severity" {
			group = "inline"
		}
		if m.ActivePage() != PageRepos || !m.IsExpanded("inventory:org/app.lib") || !m.IsExpanded("repo-advanced:org/app.lib:"+group) {
			t.Errorf("%s did not reveal %s for org/app.lib", field, group)
		}
	}
}

func TestRepoAdvancedNameRepairNavigation(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Repos = []store.RepoConfig{{Name: "other/used"}, {Name: "D:/legacy/app"}}
	m, _ := phaseBFixture(t, cfg)
	m.SetActivePage(PageConfig)
	m.SetExpanded("repo-advanced:d:/legacy/app:model", true)
	m.saveForm()
	if m.ActivePage() != PageRepos || !m.IsExpanded("inventory:d:/legacy/app") {
		t.Fatal("apply did not select the invalid repository")
	}
	v := ui.NewTester(m.View, 1164, 1050)
	v.Frame()
	v.Type("org/app")
	v.Frame()
	if err := v.Click(m.Text("repoRename")); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if !m.IsExpanded("repo-advanced:org/app:model") || m.IsExpanded("repo-advanced:d:/legacy/app:model") {
		t.Fatal("rename did not move the open model group")
	}
	m.deleteRepoRule(1)
	if m.IsExpanded("repo-advanced:org/app:model") {
		t.Fatal("removed repository retained its open model group")
	}
}

func TestRepoAdvancedConflictAndReload(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Repos = []store.RepoConfig{{Name: "org/app"}, {Name: "Org/App"}}
	m, _ := phaseBFixture(t, cfg)
	m.jumpToConfigField("repos[1].name")
	if !m.IsExpanded("inventory:org/app") || m.focusConfigKey != "" {
		t.Fatal("duplicate name should select the conflict editor")
	}
	m.SetExpanded("repo-advanced:org/app:inline", true)
	m.resolveRepoConflict([]int{0, 1}, repoChoices{Name: 1, Mode: 1, Model: 1, Effort: 1})
	if m.IsExpanded("repo-advanced:org/app:inline") {
		t.Fatal("merged repository retained its open inline group")
	}
	m.SetExpanded("repo-advanced:org/app:resources", true)
	m.SetExpanded("unrelated", true)
	m.pendingCfg = &pendingConfig{
		ConfigSnapshot: api.ConfigSnapshot{Config: cfg, Revision: "rev-2"},
		explicit:       true,
		editRev:        m.cfgEditRev,
	}
	m.syncConfigFormUI()
	if m.IsExpanded("repo-advanced:org/app:resources") || !m.IsExpanded("unrelated") {
		t.Fatal("reload should reset only repository groups")
	}
}
