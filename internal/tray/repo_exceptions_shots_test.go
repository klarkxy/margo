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

func TestZZShotsRepoExceptions(t *testing.T) {
	dir := os.Getenv("MARGO_SHOTS")
	if dir == "" {
		t.Skip()
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	for _, lang := range []string{"zh", "en", "ja"} {
		for _, size := range [][2]int{{1164, 751}, {480, 750}, {360, 550}} {
			m, _ := repoTaskFixture(t, lang)
			m.repoTab = reposRoutes
			w, h := size[0], size[1]
			var v *ui.Tester
			save := func(state string) {
				t.Helper()
				if v == nil {
					v = ui.NewTester(m.View, w, h)
				}
				v.Frame()
				img := v.Image()
				f, err := os.Create(filepath.Join(dir, fmt.Sprintf("r09-%s-%s-%dx%d.png", lang, state, w, h)))
				if err != nil {
					t.Fatal(err)
				}
				err = png.Encode(f, img)
				if e := f.Close(); e != nil {
					t.Fatal(e)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			save("empty")
			cfg := m.cfgBase
			cfg.Model = "p1/global"
			cfg.Providers = []store.ProviderConfig{{Name: "p1", BaseURL: "https://p1.example/v1"}}
			cfg.Routes = []store.RouteConfig{
				{Name: "team", Repos: []string{"klarkxy/*"}, Model: "p1/review"},
				{Name: "depth", Repos: []string{"klarkxy/margo"}, Effort: "high"},
				{Name: "fallback", Authors: []string{"@alice"}, Model: "p1/other", Effort: "low"},
			}
			m.cfgBase, m.cfgForm = cfg, newConfigForm(cfg)
			m.runPreviewRepo, m.runPreviewAuthor = "klarkxy/margo", "alice"
			save("rules")
			const repo = "klarkxy/margo"
			m.repoQuery, m.inventoryFilter = "margo", inventoryAll
			m.SetExpanded("inventory:"+repo, true)
			if w == 360 {
				m.cfgForm.Repos[0].TokensPerDay = 731000
				m.stageConfigEdit()
				m.repoTab = reposList
				v.Frame()
				if err := v.Click(m.Text("pickerEditRoutes")); err != nil {
					t.Fatal(err)
				}
				v.Frame()
				if m.runPreviewRepo != repo || !m.previewOpen {
					t.Fatal("missing repository context")
				}
			} else {
				m.openRepoSettings(repo, reposRoutes)
			}
			m.runPreviewAuthor = "alice"
			save("preview")
			m.previewDetails = true
			save("sources")
			if w != 360 {
				continue
			}
			scroll := func(y float32) { v.Scroll(180, 370, 0, y); v.Frame() }
			scroll(120)
			save("context")
			scroll(150)
			save("fields")
			scroll(125)
			save("defaults")
			scroll(100)
			save("timeouts")
			m.previewDetails = false
			v.Frame()
			scroll(2000)
			clickAccessByName(t, v, m.Text("poolMoveUp")+" #3")
			if m.cfgForm.Routes[1].Name != "fallback" {
				t.Fatal("move failed")
			}
			scroll(-2000)
			save("moved")
			scroll(300)
			save("comparison")
			scroll(80)
			save("changed")
			scroll(-80)
			if err := v.Click(m.Text("routeUndoMove")); err != nil {
				t.Fatal(err)
			}
			v.Frame()
			if m.cfgForm.Routes[1].Name != "depth" || m.runPreviewAuthor != "alice" {
				t.Fatal("undo failed")
			}
			scroll(-40)
			save("undo")
			scroll(2000)
			save("order")
			scroll(-120)
			save("middle")
			scroll(-2000)
			if err := v.Click(m.Text("repoBackToList")); err != nil {
				t.Fatal(err)
			}
			v.Frame()
			save("return")
			if m.repoSelection != repo || m.repoQuery != "margo" || !m.cfgDirty || m.cfgForm.Repos[0].TokensPerDay != 731000 {
				t.Fatal("draft lost")
			}
			scroll(450)
			save("draft")
		}
	}
}
