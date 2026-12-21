package tray

import (
	"testing"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/store"
)

func TestDiscoveryAccountSwitch(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.GitHub.User = "reviewer"
	inv := &api.WatchInventory{Login: "Reviewer", State: "complete",
		Owners: []api.WatchOwner{{Name: "team", State: "complete"}},
		Repos:  []api.WatchRepo{{Name: "team/private", WriteReview: "allowed"}},
	}
	f := &ghAuthFakeClient{fakeClient: &fakeClient{cfg: cfg, hasCfg: true, inventory: inv}}
	m := NewModel(f)
	m.SetWindowVisible(true)
	m.SetActivePage(PageRepos)
	refresh := func() api.WatchInventory {
		t.Helper()
		if _, err := m.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		return m.discoverySnapshot().inventory
	}
	if got := refresh(); len(got.Repos) != 1 {
		t.Fatal("case variant of current login lost its inventory")
	}
	m.rediscovery = api.WatchRefresh{RefreshID: "old", State: "running"}
	f.cfg.GitHub.User = "second"
	m.syncConfigAfterGitHubMutation(t.Context())
	if len(m.discoverySnapshot().inventory.Repos) != 0 || m.refreshProgress().RefreshID != "" {
		t.Fatal("previous permissions or scan survived switch")
	}
	if got := refresh(); got.Login != "" || len(got.Owners)+len(got.Repos) != 0 {
		t.Fatal("late inventory restored previous account")
	}
	f.inventory = &api.WatchInventory{Login: "second", State: "complete"}
	if got := refresh(); got.Login != "second" || len(got.Repos) != 0 {
		t.Fatal("new identity did not replace old inventory")
	}
	f.cfg.GitHub.User = ""
	m.syncConfigAfterGitHubMutation(t.Context())
	if m.discoverySnapshot().inventory.Login != "" {
		t.Fatal("previous login retained when returning to default credentials")
	}
}
