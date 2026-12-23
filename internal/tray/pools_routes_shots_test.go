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

func TestZZShotsPoolsRoutes(t *testing.T) {
	dir := os.Getenv("MARGO_SHOTS")
	if dir == "" {
		t.Skip()
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	save := func(name string, v *ui.Tester) {
		t.Helper()
		file, err := os.Create(filepath.Join(dir, name+".png"))
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		if err := png.Encode(file, v.Image()); err != nil {
			t.Fatal(err)
		}
	}

	poolCfg := store.Config{
		Model:     "@daily",
		Providers: []store.ProviderConfig{{Name: "p1", BaseURL: "https://p1.example/v1"}, {Name: "p2", BaseURL: "https://p2.example/v1"}},
		Models: map[string]store.ModelSettings{
			"p1/m1": {MaxConcurrency: 20},
		},
		Pools: map[string]store.PoolConfig{
			"daily": {Strategy: store.PoolStrategyFailover, Overflow: true, Models: []string{"p1/m1", "p2/m2"}},
			"spare": {Strategy: store.PoolStrategyRoundRobin, Models: []string{"p2/other"}},
		},
		Repos:  []store.RepoConfig{{Name: "org/app", Model: "@daily"}},
		People: []store.PersonConfig{{Login: "alice", Model: "@daily", Effort: "high"}},
		Routes: []store.RouteConfig{{Name: "team", Repos: []string{"org/*"}, Model: "@daily"}},
	}
	pm := NewModel(&fakeClient{})
	pm.cfgBase, pm.cfgForm, pm.cfgFormInit = poolCfg, newConfigForm(poolCfg), true
	pm.status.Language = "zh"
	pm.providerStatusLoaded = true
	pm.providerModelRequested["p1"] = true
	pm.providerModelRequested["p2"] = true
	poolsView := func(c *ui.Context) {
		pal := pal(c)
		ui.Scroll(c).Key("shots:pools").Fill().Grow(1).Background(pal.Canvas).Children(func() {
			ui.Column(c).FillWidth().Padding(16, 16, 16, 16).Gap(12).Children(func() {
				pm.configModelPoolsSection(c, pal)
			})
		})
	}
	for _, size := range [][2]int{{1180, 760}, {480, 750}, {360, 550}} {
		pm.SetExpanded("pool:daily", false)
		v := ui.NewTester(poolsView, size[0], size[1])
		save(fmt.Sprintf("pools-collapsed-%dx%d", size[0], size[1]), v)
		pm.SetExpanded("pool:daily", true)
		v = ui.NewTester(poolsView, size[0], size[1])
		save(fmt.Sprintf("pools-expanded-%dx%d", size[0], size[1]), v)
	}

	routeCfg := store.Config{
		Model:     "p1/global",
		Providers: []store.ProviderConfig{{Name: "p1", BaseURL: "https://p1.example/v1"}, {Name: "p2", BaseURL: "https://p2.example/v1"}},
		Pools:     map[string]store.PoolConfig{"daily": {Strategy: store.PoolStrategyFailover, Models: []string{"p1/m1", "p2/m2"}}},
		Repos:     []store.RepoConfig{{Name: "org/app"}},
		People:    []store.PersonConfig{{Login: "alice", Model: "p1/m1"}},
		Routes: []store.RouteConfig{
			{Name: "external-contributors", Repos: []string{"org/*", "/work/app"}, Authors: []string{"CONTRIBUTOR"}, Model: "@daily", Effort: "high"},
			{Name: "owners", Repos: []string{"org/app"}, Authors: []string{"OWNER"}, Intensity: store.IntensityHeavy},
		},
	}
	rm := NewModel(&fakeClient{})
	rm.cfgBase, rm.cfgForm, rm.cfgFormInit = routeCfg, newConfigForm(routeCfg), true
	rm.status.Language = "zh"
	rm.runPreviewRepo = "org/app"
	rm.runPreviewAuthor = "alice"
	rm.routeEditing["route-edit:0"] = true
	rm.routeEditing["route-edit:0:inspect"] = true
	rm.configNotices = []store.ConfigNotice{{Field: "routes[0].repos[1]", Code: store.NoticeRoutePathPattern, Value: "/work/app"}}
	routesView := func(c *ui.Context) {
		pal := pal(c)
		ui.Scroll(c).Key("shots:routes").Fill().Grow(1).Background(pal.Canvas).Children(func() {
			ui.Column(c).FillWidth().Padding(16, 16, 16, 16).Gap(12).Children(func() {
				rm.configRoutesSection(c, pal)
				rm.runPreviewPanel(c, pal)
			})
		})
	}
	for _, size := range [][2]int{{1180, 760}, {480, 750}, {360, 550}} {
		v := ui.NewTester(routesView, size[0], size[1])
		if size[0] < 900 {
			for i := 0; i < 6; i++ {
				v.Scroll(float32(size[0])/2, float32(size[1])/2, 0, 120)
			}
			v.Frame()
		}
		save(fmt.Sprintf("routes-inspect-%dx%d", size[0], size[1]), v)
	}
}
