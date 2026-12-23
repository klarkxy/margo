package tray

import (
	"fmt"
	"image/png"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/store"
)

func TestZZShotsRepoImpact(t *testing.T) {
	dir := os.Getenv("MARGO_SHOTS")
	if dir == "" {
		t.Skip()
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	for _, lang := range []string{"zh", "en", "ja"} {
		for _, size := range [][2]int{{1164, 751}, {480, 750}, {480, 660}, {360, 550}} {
			w, h := size[0], size[1]
			cfg := store.DefaultConfig()
			cfg.Watch.AutoPost = true
			cfg.Watch.Owners = []string{"acme"}
			cfg.Repos = []store.RepoConfig{{Name: "acme/app", WatchMode: store.RepoWatchInclude, AutoPost: boolPtr(false)}}
			inv := discoveryF58(false)
			inv.Repos = []api.WatchRepo{{Name: "acme/app", InScope: true}}
			for i := 1; i <= 40; i++ {
				inv.Repos = append(inv.Repos, api.WatchRepo{Name: fmt.Sprintf("acme/service-%02d", i), InScope: true})
			}
			m, f := discoveryT10Fixture(t, cfg, inv)
			f.preview = api.WatchPreview{Added: []string{}, Removed: []string{}, UnknownOwners: []string{"new-team"}}
			f.status.Language = lang
			if _, err := m.Refresh(t.Context()); err != nil {
				t.Fatal(err)
			}
			m.repoTab = reposRoutes
			next := cfg
			next.Watch.Owners = []string{"acme", "new-team"}
			next.Watch.Authors = knownRoles
			next.Repos = store.CloneRepos(cfg.Repos)
			next.Repos[0].AutoPost = nil
			m.cfgForm = newConfigForm(next)
			m.cfgDirty = true
			m.changesOpen = true
			v := ui.NewTester(m.View, w, h)
			save := func(state string) {
				t.Helper()
				v.Frame()
				file, err := os.Create(filepath.Join(dir, fmt.Sprintf("impact-%s-%dx%d-%s.png", lang, w, h, state)))
				if err != nil {
					t.Fatal(err)
				}
				defer file.Close()
				if err := png.Encode(file, v.Image()); err != nil {
					t.Fatal(err)
				}
			}
			save("changes")
			preview := func() {
				t.Helper()
				if err := m.prepareWatchConfirmation(next, true)(t.Context()); err != nil {
					t.Fatal(err)
				}
				v.Frame()
				v.Frame()
			}
			preview()
			save("confirm")
			cancel := visibleLabel(t, v, m.Text("cancel"), float32(w), float32(h))
			v.Scroll(float32(w)/2, float32(h)/2, 0, 290)
			save("policy")
			for i := 0; i < 20; i++ {
				v.Scroll(float32(w)/2, float32(h)/2, 0, 240)
			}
			save("end")
			if visibleLabel(t, v, m.Text("cancel"), float32(w), float32(h)) != cancel {
				t.Fatal("cancel moved")
			}
			if err := v.Click(m.Text("cancel")); err != nil {
				t.Fatal(err)
			}
			v.Frame()
			if m.confirmAutoPost != nil || !m.cfgDirty || f.saveCalls != 0 {
				t.Fatal("cancel changed draft or saved")
			}
			preview()
			confirmation := m.confirmAutoPost
			for _, a := range v.AccessAll() {
				b := a.Bounds
				if a.Focusable && a.Name == m.Text("cfgApplyChanges") && b.Y <= cancel.Y+cancel.H/2 && b.Y+b.H >= cancel.Y+cancel.H/2 && b.X >= cancel.X+cancel.W && b.X+b.W <= float32(w) {
					v.ClickAt(b.X+b.W/2, b.Y+b.H/2)
					break
				}
			}
			deadline := time.Now().Add(2 * time.Second)
			for m.confirmAutoPost != nil && !m.autoPostState().enableDone && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			m.mu.Lock()
			state := *confirmation
			m.mu.Unlock()
			if !state.enableDone || state.enableErr != nil || f.saveCalls != 1 {
				t.Fatalf("%s %dx%d confirmation: %v, saves %d", lang, w, h, state.enableErr, f.saveCalls)
			}
			t.Logf("%s %dx%d: canceled, reopened and applied once", lang, w, h)
		}
	}
}
