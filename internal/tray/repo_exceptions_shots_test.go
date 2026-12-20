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
		for _, size := range [][2]int{{1164, 751}, {480, 750}} {
			m, _ := repoTaskFixture(t, lang)
			m.repoTab = reposRoutes
			w, h := size[0], size[1]
			save := func(state string) {
				t.Helper()
				img := ui.Render(m.View, w, h, 1)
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
			m.openRepoSettings("klarkxy/margo", reposRoutes)
			m.runPreviewAuthor = "alice"
			save("preview")
			m.previewDetails = true
			save("sources")
		}
	}
}
