package tray

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/store"
)

// Exercise the real settings page, including the smallest supported window,
// using only the in-memory service.
func TestWorkbenchShotsInlineSettings(t *testing.T) {
	dir := os.Getenv("MARGO_WORKBENCH_SHOTS")
	if dir == "" {
		t.Skip("set MARGO_WORKBENCH_SHOTS to render settings")
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	for _, dark := range []bool{false, true} {
		theme := "light"
		if dark {
			theme = "dark"
		}
		for _, tc := range []struct {
			lang          string
			width, height float32
		}{{"zh", 1164, 721}, {"en", 800, 560}, {"ja", 800, 560}} {
			t.Run(theme+"-"+tc.lang, func(t *testing.T) {
				f := sampleClient()
				f.config.Config.InlineMinSeverity = store.InlineMinSeverityNone
				f.config.Config.Watch.MaxJobs = 2
				f.config.Config.Routes = append(f.config.Config.Routes, store.DefaultRoutes()...)
				a := newTestApp(f)
				a.drain()
				a.navigate(PageSettings)
				a.mu.Lock()
				a.lang = tc.lang
				a.mu.Unlock()
				tt := openTester(t, a.View, tc.width, tc.height, ui.TesterOptions{Dark: dark})
				defer a.stopAssistantStream()
				shot := func(name string) {
					writePNG(t, filepath.Join(dir, "inline-"+tc.lang+"-"+name+"-"+theme+".png"), tt)
				}
				jump := func(id string) {
					a.jumpSettings(id)
					syncFrame(a, tt)
					settleFrames(tt)
				}
				settleFrames(tt)
				switch tc.lang {
				case "zh":
					shot("summary")
					a.jumpWatchSettings("Acme")
					syncFrame(a, tt)
					settleFrames(tt)
					shot("owner")
					jump("rules")
					shot("rules")
					click(t, tt, a.T("rule.add"))
					shot("rule-editor")
					click(t, tt, a.T("common.cancel"))
					jump("overview")
					click(t, tt, a.T("overview.review"))
					click(t, tt, a.T("overview.when"))
					shot("review-schedule")
					click(t, tt, a.T("set.search"))
					tt.Type(a.T("set.reviewerInterval"))
					shot("search")
				case "en":
					shot("summary")
					jump("models")
					shot("model")
					jump("post")
					if !tt.HasText(a.T("field.summaryOnly")) {
						t.Fatalf("summary-only setting missing: %v", tt.Texts())
					}
					shot("post")
					jump("github")
					shot("github")
					jump("general")
					shot("general")
					a.jumpRepos(repoFilterAll)
					syncFrame(a, tt)
					settleFrames(tt)
					click(t, tt, "Acme/Web-App")
					shot("repo-detail")
					a.jumpRules(rulesTrial)
					syncFrame(a, tt)
					settleFrames(tt)
					shot("repo-test")
				case "ja":
					jump("watch")
					shot("scope")
					click(t, tt, a.T("repo.add"))
					focusSetting(t, tt, a.T("repo.target"))
					tt.Type("org/unlisted")
					tt.Frame()
					shot("manual-scope")
					click(t, tt, a.T("common.cancel"))
					jump("rules")
					shot("rules")
					jump("limits")
					shot("limits")
					jump("advanced")
					shot("advanced")
					jump("about")
					shot("about")
				}
				if a.cfg.dirty() || f.called("save config") {
					t.Fatal("navigating or searching changed settings")
				}
			})
		}
	}
}
