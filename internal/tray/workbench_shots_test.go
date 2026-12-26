package tray

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/store"
)

// Additional panels exercise the real window's minimum dimensions. The same
// fixtures run without rendering files in ordinary local and CI test runs.
func TestWorkbenchShots(t *testing.T) {
	dir := os.Getenv("MARGO_WORKBENCH_SHOTS")
	if dir != "" {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name    string
		page    Page
		lang    string
		prepare func(*App)
	}{
		{"draft", PagePRs, "en", func(a *App) { a.openPR("klarkxy/dorothy", 7) }},
		{"manual", PagePRs, "ja", func(a *App) { a.prs.manual.open = true }},
		{"reviewing", PagePRs, "zh", func(a *App) { a.openPR("klarkxy/margo", 414) }},
		{"rules", PageRepos, "zh", func(a *App) { a.repos.tab = 1 }},
		{"edit-rule", PageRepos, "en", func(a *App) { a.repos.tab = 1; a.editRule(0) }},
		{"editor", PageRepos, "zh", func(a *App) { a.repos.selected = "Fei-Craft/DS-Bot" }},
		{"discover", PageRepos, "en", func(a *App) {
			a.repos.editorRev = a.cfg.revision
			a.repos.owners = []string{"klarkxy"}
			a.repos.discovery = true
		}},
		{"usage-small", PageUsage, "en", func(a *App) {}},
		{"provider", PageSettings, "zh", func(a *App) { a.settings.jump = "models"; a.editProvider(0) }},
		{"models", PageSettings, "en", func(a *App) { a.settings.jump = "models" }},
		{"github", PageSettings, "en", func(a *App) { a.settings.jump = "github" }},
		{"pool", PageSettings, "zh", func(a *App) { a.openPool("daily") }},
		{"setup", PagePRs, "zh", func(a *App) {
			s := *a.snap
			s.Auth = api.GitHubAuthStatus{GHAvailable: true}
			s.Providers = nil
			a.snap = &s
			a.cfg.base = store.DefaultConfig()
			a.cfg.work = store.DefaultConfig()
			a.setup.force = true
		}},
		{"save", PageSettings, "ja", func(a *App) { a.cfg.work.Effort = "high"; a.settings.jump = "limits" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, dark := range []bool{false, true} {
				a := newTestApp(sampleClient())
				a.drain()
				a.navigate(tc.page)
				a.OpenURL = func(string) error { return nil }
				a.mu.Lock()
				a.lang = tc.lang
				a.mu.Unlock()
				tc.prepare(a)
				tt := ui.NewTesterWith(a.View, 800, 560, ui.TesterOptions{Dark: dark})
				for range 6 {
					tt.Frame()
				}
				if dir != "" {
					name := tc.name
					if dark {
						name += "-dark"
					}
					writePNG(t, filepath.Join(dir, name+".png"), tt)
				}
			}
		})
	}
}
func init() {
	extraShots["repo-open"] = func(a *App) { a.page = string(PageRepos); a.repos.selected = "Fei-Craft/DS-Bot" }
	extraShots["pr-draft"] = func(a *App) { a.openPR("klarkxy/dorothy", 7); a.OpenURL = func(string) error { return nil } }
	extraShots["settings-providers"] = func(a *App) { a.page = string(PageSettings); a.settings.jump = "models" }
}
