package tray

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/store"
)

func TestRepoPostDestinationAndPermission(t *testing.T) {
	const name = "org/app"
	for _, global := range []bool{false, true} {
		for _, tc := range []struct {
			choice string
			value  *bool
			post   bool
		}{
			{"repoPostGlobal", nil, global},
			{"overviewLocal", new(false), false},
			{"repoPostGitHub", new(true), true},
		} {
			t.Run(fmt.Sprintf("global=%t/%s", global, tc.choice), func(t *testing.T) {
				cfg := store.DefaultConfig()
				cfg.Watch.AutoPost = global
				cfg.Repos = []store.RepoConfig{{Name: name, WatchMode: store.RepoWatchInclude, AutoPost: new(!tc.post)}}
				m, f := phaseBFixture(t, cfg)
				row := repoRow{Name: name, Watched: true, Inventory: true}
				view := ui.NewTester(func(c *ui.Context) {
					ui.Column(c).FillWidth().Children(func() {
						m.repoOverview(c, pal(c), api.WatchRepo{Name: name, InScope: true, ReadPulls: "available"}, row, api.WatchInventory{Login: "reviewer"}, false)
						m.repoEditor(c, pal(c), row)
					})
				}, 960, 1600)
				globalKey := "overviewLocal"
				if global {
					globalKey = "repoPostGitHub"
				}
				inherit := fmt.Sprintf(m.Text("repoPostGlobal"), m.Text(globalKey))
				label := m.Text(tc.choice)
				if tc.value == nil {
					label = inherit
				}
				view.Frame()
				if !view.HasText(inherit) {
					t.Fatal(view.Texts())
				}
				if err := view.Click(label); err != nil {
					t.Fatal(err)
				}
				view.Frame()
				text := strings.Join(view.Texts(), " ")
				for _, key := range []string{"discoveryCurrent", "discoveryAfter", "overviewGitHub", "repoPostConditions"} {
					if !strings.Contains(text, m.Text(key)) {
						t.Fatalf("missing %s in %s", key, text)
					}
				}
				next, err := m.cfgForm.toConfig(m.cfgBase)
				if err != nil {
					t.Fatal(err)
				}
				data, err := json.Marshal(next)
				if err != nil {
					t.Fatal(err)
				}
				var saved store.Config
				if err := json.Unmarshal(data, &saved); err != nil {
					t.Fatal(err)
				}
				if saved.EffectiveAutoPost(name) != tc.post || (saved.Repos[0].AutoPost == nil) != (tc.value == nil) {
					t.Fatal(string(data))
				}
				base := newConfigForm(m.cfgBase)
				m.configChange("repos.org/app.auto_post", &base).undo()
				m.stageConfigEdit()
				if m.cfgDirty || f.saveCalls != 0 {
					t.Fatal("undo did not restore the saved preference locally")
				}
				m.cfgBase, m.cfgForm = saved, newConfigForm(saved)
				view.Frame()
				want := "overviewLocal"
				if tc.post {
					want = "overviewGitHub"
				}
				if !view.HasText(m.Text("overviewDestination") + "   " + m.Text(want)) {
					t.Fatal(view.Texts())
				}
				m.cfgForm.WatchAutoPost = !global
				m.stageConfigEdit()
				view.Frame()
				var destination string
				for _, text := range view.Texts() {
					if strings.HasPrefix(text, m.Text("overviewDestination")+"   ") {
						destination = text
						break
					}
				}
				if destination == "" || strings.Contains(destination, m.Text("discoveryAfter")) != (tc.value == nil) {
					t.Fatal(view.Texts())
				}
			})
		}
	}
	for _, tc := range []struct{ scenario, key string }{
		{"post-unknown", "repoPostUnknown"}, {"post-denied", "overviewWriteDenied"},
		{"post-paused", "discoveryPaused"}, {"denied", "overviewReadDenied"},
	} {
		t.Run(tc.scenario, func(t *testing.T) {
			m, f := overviewFixture(t, "zh", tc.scenario)
			v := ui.NewTester(m.View, 1164, 1200)
			v.Frame()
			if !strings.Contains(strings.Join(v.Texts(), " "), m.Text(tc.key)) {
				t.Fatal(v.Texts())
			}
			if tc.scenario == "post-unknown" {
				if !m.cfgBase.AnyAutoPostEnabled() || m.cfgBase.Watch.AutoPost {
					t.Fatal("repo-only posting must support emergency stop")
				}
				m.mu.Lock()
				m.configSnap.ActiveGitHubUser = "other"
				m.mu.Unlock()
				v.Frame()
				text := strings.Join(v.Texts(), " ")
				if strings.Contains(text, "@reviewer[bot]") || !strings.Contains(text, m.Text("setupIdentityPending")) {
					t.Fatal(text)
				}
				m.mu.Lock()
				m.configSnap.ActiveGitHubUser = ""
				m.ghAuth = gitHubAuthUIState{loaded: true}
				m.mu.Unlock()
				v.Frame()
				if text := strings.Join(v.Texts(), " "); strings.Contains(text, "@reviewer[bot]") || !strings.Contains(text, m.Text("setupIdentityPending")) {
					t.Fatalf("removed account still active: %s", text)
				}
				if err := v.Click(m.Text("repoPostAccount")); err != nil {
					t.Fatal(err)
				}
				if m.ActivePage() != PageConfig || m.ConfigSubPage() != ConfigSubPublish {
					t.Fatal("missing account repair navigation")
				}
			}
			if f.saveCalls != 0 || m.cfgDirty {
				t.Fatal("inspecting access changed configuration")
			}
		})
	}
}
