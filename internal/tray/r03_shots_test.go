package tray

import (
	"fmt"
	"image/png"
	"os"
	"path/filepath"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/store"
)

func TestRepoWatchModeShots(t *testing.T) {
	dir := os.Getenv("MARGO_SHOTS")
	if dir == "" {
		t.Skip()
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	const name = "outside/project"
	for _, lang := range []string{"zh", "en", "ja"} {
		for _, size := range [][2]int{{1164, 751}, {480, 750}} {
			for _, state := range []string{"add", "edit", "follow", "live", "undo"} {
				cfg := store.DefaultConfig()
				cfg.Watch.Owners = []string{"team"}
				if state != "add" {
					cfg.Repos = []store.RepoConfig{{Name: name, WatchMode: store.RepoWatchInclude}}
				}
				var inv *api.WatchInventory
				if state == "live" || state == "undo" {
					inv = &api.WatchInventory{InventoryVersion: "sample.1", ConfigRevision: "current", State: "complete", Login: "reviewer[bot]", Owners: []api.WatchOwner{{Name: "team", State: "complete"}}, Summary: api.WatchSummary{InScope: 1}, Repos: []api.WatchRepo{{Name: name, WatchMode: store.RepoWatchInclude, ScopeReason: "explicit_include", InScope: true}}}
				}
				m, f := discoveryT10Fixture(t, cfg, inv)
				m.SetExpanded("inventory:"+name, true)
				f.mu.Lock()
				f.status.Language = lang
				f.mu.Unlock()
				if _, err := m.Refresh(t.Context()); err != nil {
					t.Fatal(err)
				}
				m.repoTab = reposList
				switch state {
				case "add":
					m.openRepositoryPicker()
					m.cfgForm.NewRepoName = name
					m.cfgForm.NewRepoMode = 0
				case "follow", "undo":
					m.applyRepoWatchMode(&m.cfgForm.Repos[0], 0)
				}
				w, h := size[0], size[1]
				_ = ui.Render(m.View, w, h, 1)
				img := ui.Render(m.View, w, h, 1)
				file, err := os.Create(filepath.Join(dir, fmt.Sprintf("r03-%s-%s-%dx%d.png", lang, state, w, h)))
				if err != nil {
					t.Fatal(err)
				}
				err = png.Encode(file, img)
				if e := file.Close(); e != nil {
					t.Fatal(e)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
		}
	}
}
