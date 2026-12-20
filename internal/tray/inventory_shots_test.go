package tray

import (
	"image/png"
	"os"
	"path/filepath"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/store"
)

// Inventory states added by T09. Kept in their own file so parallel UI work
// does not collide at the end of the shared shot tests.
func TestUIInventoryShots(t *testing.T) {
	dir := os.Getenv("MARGO_SHOTS")
	if dir == "" {
		t.Skip()
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	shot := func(m *Model, name string, w, h int, setup func(*ui.Tester)) {
		t.Helper()
		v := ui.NewTester(m.View, w, h)
		baselineSettle(t, m, v, nil)
		if setup != nil {
			setup(v)
			baselineSettle(t, m, v, nil)
		}
		file, err := os.Create(filepath.Join(dir, name+".png"))
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		if err := png.Encode(file, v.Image()); err != nil {
			t.Fatal(err)
		}
	}

	m, _ := inventoryPageFixture(t, discoveryF58(false), store.DefaultConfig(), nil)
	shot(m, "inventory-wide-1180x760", 1180, 760, nil)
	shot(m, "inventory-mid-900x740", 900, 740, nil)
	shot(m, "inventory-compact-480x750", 480, 750, nil)
	shot(m, "inventory-narrow-360x550", 360, 550, nil)
	m.SetExpanded("inventory:klarkxy/ds-dot", true)
	m.SetExpanded("repo-advanced:klarkxy/ds-dot:model", true)
	shot(m, "inventory-expanded-1180x760", 1180, 760, nil)
	m.SetExpanded("repo-advanced:klarkxy/ds-dot:model", false)
	m.SetExpanded("inventory:klarkxy/ds-dot", false)
	m.legacyNoticesOpen = true
	shot(m, "inventory-notices-open-1180x760", 1180, 760, nil)
	m.legacyNoticesOpen = false
	m.repoQuery, m.inventoryFilter = "DeepSeek", inventoryAll
	m.SetExpanded("inventory:klarkxy/deepseek-bot", true)
	shot(m, "inventory-excluded-edit-1180x760", 1180, 760, nil)
	m.SetExpanded("inventory:klarkxy/deepseek-bot", false)

	std := store.DefaultConfig()
	pm, _ := inventoryPageFixture(t, discoveryF58(false), std, nil)
	pm.cfgForm.Repos = append(pm.cfgForm.Repos, store.RepoConfig{Name: "example/preview", WatchMode: store.RepoWatchInclude})
	pm.stageConfigEdit()
	shot(pm, "inventory-staged-preview-1180x760", 1180, 760, nil)

	denied := discoveryF58(false)
	denied.Repos = []api.WatchRepo{{
		Name: "klarkxy/margo", InScope: true, WatchMode: store.RepoWatchInherit,
		Sources: []string{"owner"}, ScopeReason: "owner",
		Scan: "blocked", ReadPulls: "no_access", WriteReview: "no_access",
	}}
	denied.Summary = api.WatchSummary{Discovered: 1, InScope: 1, Blocked: 1}
	dm, _ := inventoryPageFixture(t, denied, store.DefaultConfig(), []gh.RepoAccess{{Repo: "klarkxy/margo", ReadPulls: gh.AccessNoAccess, WriteReview: gh.AccessNoAccess, Blocked: true}})
	shot(dm, "inventory-denied-1180x760", 1180, 760, nil)
}
