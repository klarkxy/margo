package tray

import (
	"fmt"
	"image/png"
	"os"
	"path/filepath"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/store"
)

func TestRepoActionShots(t *testing.T) {
	dir := os.Getenv("MARGO_SHOTS")
	if dir == "" {
		t.Skip()
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}

	for _, lang := range []string{"zh", "en", "ja"} {
		for _, size := range [][2]int{{1164, 751}, {480, 750}} {
			for _, state := range []string{"edit", "remove", "reset", "stale"} {
				cfg := store.DefaultConfig()
				cfg.Watch.Owners = []string{"team"}
				name, mode := "team/project", store.RepoWatchExclude
				if state == "reset" {
					name, mode = "outside/project", store.RepoWatchInclude
				}
				draft := false
				cfg.Watch.AutoPost = true
				cfg.Repos = []store.RepoConfig{{
					Name: name, WatchMode: mode, AutoPost: &draft,
					Model: "review-model", Effort: "high", Language: "en", Timeout: "30m",
					MaxLines: 800, TokensPerDay: 100000, InlineMinSeverity: "info",
				}}
				m, f := discoveryT10Fixture(t, cfg, nil)
				m.SetExpanded("inventory:"+name, true)
				f.mu.Lock()
				f.status.Language = lang
				f.mu.Unlock()
				if _, err := m.Refresh(t.Context()); err != nil {
					t.Fatal(err)
				}
				m.repoTab = reposList
				switch state {
				case "stale":
					m.openRepoAction(repoActionStale, m.cfgForm.Repos[0])
				case "remove":
					m.openRepoAction(repoRemove, m.cfgForm.Repos[0])
				case "reset":
					m.openRepoAction(repoReset, m.cfgForm.Repos[0])
				}
				w, h := size[0], size[1]
				_ = ui.Render(m.View, w, h, 1)
				img := ui.Render(m.View, w, h, 1)
				file, err := os.Create(filepath.Join(dir, fmt.Sprintf("r08-%s-%s-%dx%d.png", lang, state, w, h)))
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
