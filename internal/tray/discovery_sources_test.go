package tray

import (
	"fmt"
	"slices"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/store"
)

func TestDiscoverySourceListAndIdentity(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Watch.Owners = []string{"team"}
	cfg.Repos = []store.RepoConfig{{Name: "outside/project"}, {Name: "team/keep"}, {Name: "team/skip"}}
	cfg.Repos[0].SetWatchMode(store.RepoWatchInclude)
	cfg.Repos[1].SetWatchMode(store.RepoWatchInclude)
	cfg.Repos[2].SetWatchMode(store.RepoWatchExclude)
	inv := &api.WatchInventory{Login: "reviewer", State: "complete", ConfigRevision: "current",
		Owners: []api.WatchOwner{{Name: "TEAM", State: "complete"}},
		Repos: []api.WatchRepo{
			{Name: "Team/follow", WatchMode: "", InScope: true},
			{Name: "team/fork", WatchMode: ""},
			{Name: "team/keep", WatchMode: store.RepoWatchInclude, InScope: true},
			{Name: "team/skip", WatchMode: store.RepoWatchExclude},
			{Name: "outside/project", WatchMode: store.RepoWatchInclude, InScope: true},
		},
	}
	m, f := discoveryT10Fixture(t, cfg, inv)
	m.repoTab = reposList
	m.autoDiscoveryOpen = true
	v := ui.NewTester(m.View, 1164, 900)
	v.Frame()
	identity := fmt.Sprintf(m.Text("cfgGitHubActive"), "@reviewer")
	if !v.HasText(identity) || !v.HasText("team") || !v.HasText(fmt.Sprintf(m.Text("sourceCount"), 1)) {
		t.Fatalf("source and identity: %q", v.Texts())
	}
	if err := v.Click(m.Text("sourceRemove")); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if !v.HasText(identity) || !v.HasText(m.Text("sourceEmpty")) || !m.cfgDirty || m.cfgForm.WatchOwners != "" || !slices.EqualFunc(m.cfgForm.Repos, cfg.Repos, store.EqualRepoConfig) {
		t.Fatalf("removal changed more than the draft source: %q", v.Texts())
	}
	inv.Refresh = &api.WatchRefresh{RefreshID: "local", State: "running"}
	for _, key := range []string{"discoveryRefresh", "cfgDiscardReload", "cfgReloadDiscard"} {
		if err := v.Click(m.Text(key)); err != nil {
			t.Fatal(err)
		}
		if key == "discoveryRefresh" {
			waitPhaseB(t, func() bool { return m.refreshProgress().State == "running" })
			if !m.cfgDirty || m.cfgForm.WatchOwners != "" || f.saveCalls != 0 {
				t.Fatal("rediscovery applied or discarded the removal")
			}
		}
		v.Frame()
	}
	waitPhaseB(t, func() bool { v.Frame(); return !m.cfgDirty && !m.confirmReload })
	if m.cfgForm.WatchOwners != "team" || !v.HasText(identity) || !slices.EqualFunc(m.cfgForm.Repos, cfg.Repos, store.EqualRepoConfig) {
		t.Fatal("discard did not restore the original sources and rules")
	}
	if err := v.Click(m.Text("sourceRemove")); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if err := v.Click(m.Text("manualAddToggle")); err != nil {
		t.Fatal(err)
	}
	if m.repoTab != reposList || !m.manualRepoOpen || !m.cfgDirty || !m.cfgBase.Watch.HasOwner("team") {
		t.Fatal("picker lost or applied the draft")
	}

	m.repoTab = reposList
	m.autoDiscoveryOpen = true
	const raw = "team，TEAM,other\n@bad"
	m.cfgForm.WatchOwners = raw
	m.stageConfigEdit()
	v.Frame()
	if !v.HasText(fmt.Sprintf(m.Text("sourcePrefix"), 4, "@bad")) || !v.HasText(m.Text("sourceDraft")) || m.cfgForm.WatchOwners != raw {
		t.Fatalf("invalid paste: %q", v.Texts())
	}
	if _, _, err := m.cfgForm.watchInputs(cfg); err == nil {
		t.Fatal("invalid paste accepted")
	}
	m.cfgForm.WatchOwners = "team，TEAM,other\nbad"
	_, owners, err := m.cfgForm.watchInputs(cfg)
	if err != nil || !slices.Equal(owners, []string{"team", "other", "bad"}) {
		t.Fatalf("corrected owners %v: %v", owners, err)
	}

	inv.State = "partial"
	inv.Owners = []api.WatchOwner{{Name: "TEAM", State: "failed", Persistence: "failed", Errors: []string{"primary:timeout"}}}
	failed, _ := discoveryT10Fixture(t, cfg, inv)
	failed.repoTab = reposList
	failed.autoDiscoveryOpen = true
	view := ui.NewTester(failed.View, 480, 1000)
	view.Frame()
	for _, text := range []string{failed.Text("discovery_failed"), failed.Text("discovery_persistence_failed"), failed.discoveryReadError("primary:timeout"), failed.Text("discoveryRefresh")} {
		if !view.HasText(text) {
			t.Fatalf("missing %q: %q", text, view.Texts())
		}
	}
	for _, n := range []int{0, 1} {
		if view.HasText(fmt.Sprintf(failed.Text("sourceCount"), n)) {
			t.Fatal("unknown impact rendered as a count")
		}
	}
}
