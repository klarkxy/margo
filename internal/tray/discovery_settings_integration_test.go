package tray

import (
	"slices"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/store"
)

func TestDiscoveryApplyWithOpenPathEditor(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Watch.AutoPost = true
	cfg.Repos = []store.RepoConfig{{Name: "acme/app", Path: "/repos/app", WatchMode: store.RepoWatchInclude}}
	f := &fakeClient{cfg: cfg, hasCfg: true, githubLogin: "reviewer", inventory: &api.WatchInventory{
		State: "complete", InventoryVersion: "v1", ConfigRevision: "current", Login: "reviewer",
		Repos: []api.WatchRepo{{Name: "acme/app", WatchMode: store.RepoWatchInclude, InScope: true}},
	}}
	m := NewModel(f)
	m.SetWindowVisible(true)
	m.SetActivePage(PageRepos)
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.syncConfigFormUI()
	m.SetExpanded("inventory:acme/app", true)
	v := ui.NewTester(m.View, 1180, 1000)
	if err := v.Click("/repos/app"); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	clickTestFieldPlaceholder(t, v, m.Text("cfgRepoPath"))
	redraw := make(chan struct{}, 2)
	m.Redraw = func() { redraw <- struct{}{} }
	wait := func() {
		t.Helper()
		select {
		case <-redraw:
		case <-time.After(4 * time.Second):
			t.Fatal("tray action timed out")
		}
	}
	m.cfgForm.WatchOwners = "new-org"
	m.stageConfigEdit()
	clickConfigApply(t, m, v)
	wait()
	if state := m.autoPostState(); !state.scope.apply || state.previewErr != nil || f.saveCalls != 0 {
		t.Fatalf("expected scope preview before writing: %v", state.previewErr)
	}
	// Drive the dialog separately: the footer underneath has an identically named button.
	dialog := ui.NewTester(m.configConfirmDialog, 1180, 1000)
	clickConfigApply(t, m, dialog)
	if err := m.autoPostState().enableErr; err != nil {
		t.Fatal(err)
	}
	wait()
	if err := m.autoPostState().enableErr; err != nil {
		t.Fatal(err)
	}
	if f.saveCalls != 1 || f.postCalls != 0 || !slices.Equal(f.cfg.Repos, cfg.Repos) || !slices.Equal(f.cfg.Watch.Owners, []string{"new-org"}) || !f.cfg.Watch.AutoPost {
		t.Fatal("expected only the confirmed scope change")
	}
}

func TestDiscoveryApplyStillRejectsMissingPath(t *testing.T) {
	f := &fakeClient{githubLogin: "reviewer", inventory: &api.WatchInventory{State: "complete", InventoryVersion: "v1", ConfigRevision: "current", Login: "reviewer"}}
	m := NewModel(f)
	m.cfgRevision = "current"
	cfg := store.DefaultConfig()
	cfg.Watch.AutoPost = true
	cfg.Repos = []store.RepoConfig{{Name: "acme/app", Path: " ", WatchMode: store.RepoWatchInclude}}
	m.cfgForm = newConfigForm(cfg)
	if err := m.prepareWatchConfirmation(cfg, true)(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.enableAutoPost()
	if err := m.autoPostState().enableErr; err == nil || err.Error() != m.Text("cfgAutoPostRepoPath") || m.cfgSaveSeq != 0 {
		t.Fatalf("missing path was not blocked: %v", err)
	}
}

func TestDiscoveryFillKnownRepoFromFooter(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Watch.Owners = []string{"acme"}
	cfg.Repos = []store.RepoConfig{{Name: "Acme/App.v2", WatchMode: store.RepoWatchInclude}}
	f := &fakeClient{cfg: cfg, hasCfg: true, inventory: &api.WatchInventory{State: "complete", ConfigRevision: "current", InventoryVersion: "v1", Repos: []api.WatchRepo{
		{Name: "acme/app.v2-extra", InScope: true}, {Name: "acme/app.v2", InScope: true, WatchMode: store.RepoWatchInclude},
	}}}
	m := NewModel(f)
	m.SetWindowVisible(true)
	m.SetActivePage(PageConfig)
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.syncConfigFormUI()
	m.cfgForm.WatchOwners = ""
	m.stageConfigEdit()
	m.inventoryFilter = inventoryExcluded
	v := ui.NewTester(m.View, 480, 750)
	if err := v.Click(m.Text("cfgGoFillRepo")); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	v.Frame()
	if m.ActivePage() != PageRepos || !m.IsExpanded("inventory:acme/app.v2") || m.IsExpanded("inventory:acme/app.v2-extra") || m.focusConfigKey != "" {
		t.Fatalf("expected only the blocked inventory editor to open, focus=%q", m.focusConfigKey)
	}
	v.Type("/repos/target")
	v.Key(0, ui.KeyEnter)
	v.Frame()
	if m.cfgForm.Repos[0].Path != "/repos/target" || m.hasMissingWatchedRepoPath() || f.saveCalls != 0 {
		t.Fatal("failed to edit the targeted path without saving")
	}
}

func TestDiscoveryLegacyOwnerOnlySetup(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Watch.Owners = []string{"acme"}
	m, _ := phaseBFixture(t, cfg)
	snap := api.ConfigSnapshot{Config: cfg}
	if step := m.discoverySetup(true, snap, nil); !step.Done {
		t.Fatalf("owner-only setup incomplete on legacy service: %v", step)
	}
	if m.discoverySetup(false, snap, nil).Done {
		t.Fatal("offline is not legacy")
	}
	snap.Config.Watch.Owners = nil
	if m.discoverySetup(true, snap, nil).Done {
		t.Fatal("no sources configured")
	}
	snap.Config.Watch.Owners = []string{"bad/org"}
	if m.discoverySetup(true, snap, nil).Done {
		t.Fatal("invalid owner must not complete setup")
	}
}

func TestDiscoveryFooterUndoRebindsFocusedPath(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Repos = []store.RepoConfig{{Name: "acme/second", Path: "/second", WatchMode: store.RepoWatchInclude}}
	m, f := phaseBFixture(t, cfg)
	m.cfgForm.Repos = slices.Insert(m.cfgForm.Repos, 0, store.RepoConfig{Name: "acme/first", Path: "/first", WatchMode: store.RepoWatchInclude})
	m.stageConfigEdit()
	for i, r := range m.cfgForm.Repos {
		m.editingRepoPaths[r.Name] = true
		m.cfgActiveFields["repo.path."+r.Name] = &cfgFieldEdit{value: &m.cfgForm.Repos[i].Path, start: r.Path, commit: func() { t.Error("shifted field committed") }}
	}
	v := ui.NewTester(func(c *ui.Context) { m.configChangeList(c, m.pendingConfigFields(), true) }, 800, 600)
	if err := v.Click(m.Text("cfgRevertOne")); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(m.cfgForm.Repos, cfg.Repos) || m.cfgActiveFields["repo.path.acme/first"] != nil || m.editingRepoPaths["acme/first"] || !m.editingRepoPaths["acme/second"] || m.cfgActiveFields["repo.path.acme/second"].value != &m.cfgForm.Repos[0].Path {
		t.Fatal("undo left stale focused path bindings")
	}
	m.flushUnmountedCfgFields()
	if f.saveCalls != 0 {
		t.Fatal("undo must remain local")
	}
}
