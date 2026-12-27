package tray

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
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
		{"retry", PagePRs, "zh", func(a *App) {
			for _, it := range a.snap.Items {
				if it.Attention == attnFailed {
					a.reviewAgain(it)
					break
				}
			}
		}},
		{"batch", PagePRs, "zh", func(a *App) { a.prs.batch = sampleBatch(a) }},
		{"batch-missing", PagePRs, "en", func(a *App) {
			b := sampleBatch(a)
			b.pending = engine.BatchCommit{Account: a.identity(), BatchID: b.id, PreviewID: b.preview.ID, AttemptIDs: []string{"two"}}
			b.preview.Items = b.preview.Items[1:2]
			b.notice = "batch.missing"
			a.prs.batch = b
		}},
		{"batch-unknown", PagePRs, "ja", func(a *App) {
			b := sampleBatch(a)
			b.pending = engine.BatchCommit{Account: a.identity(), BatchID: b.id, PreviewID: b.preview.ID, AttemptIDs: []string{"one", "two"}}
			b.preview.Items = b.preview.Items[:2]
			b.notice = "batch.unknown"
			a.prs.batch = b
		}},
		{"batch-unavailable", PagePRs, "en", func(a *App) {
			items := sampleBatch(a).preview.Items[:2]
			a.prs.batch = batchView{id: "sample", open: true, notice: "batch.unavailable", others: []string{"other"},
				progress: engine.BatchProgress{BatchID: "sample", Account: a.identity(), Items: items}}
		}},
		{"batch-running", PagePRs, "ja", func(a *App) {
			items := sampleBatch(a).preview.Items[:2]
			items[0].Status, items[1].Status = "running", "queued"
			a.prs.batch = batchView{id: "sample", open: true, others: []string{"other"},
				progress: engine.BatchProgress{BatchID: "sample", Account: a.identity(), Items: items}}
		}},
		{"batch-stopping", PagePRs, "zh", func(a *App) {
			items := sampleBatch(a).preview.Items[:2]
			items[0].Status, items[1].Status = "running", "stopped"
			a.prs.batch = batchView{id: "sample", open: true, others: []string{"other"},
				progress: engine.BatchProgress{BatchID: "sample", Account: a.identity(), Stopped: true, Items: items}}
		}},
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
func sampleBatch(a *App) batchView {
	return batchView{open: true, revision: a.snap.Config.Revision, id: "sample", excluded: map[string]bool{}, preview: engine.BatchPreview{ID: "sample-preview", Account: a.identity(), Retryable: 1, Verify: 1, Items: []engine.BatchItem{
		{Key: mustKey("fei-craft/ds-bot#4616"), Status: "ready", AttemptID: "one", Head: "aaa111"},
		{Key: mustKey("klarkxy/doro#12"), Status: "verify", AttemptID: "two", Head: "bbb222"},
		{Key: mustKey("klarkxy/margo#414"), Status: "skipped", Reason: "head_changed", AttemptID: "three", Head: "ccc333"},
	}}}
}

func init() {
	extraShots["repo-open"] = func(a *App) { a.page = string(PageRepos); a.repos.selected = "Fei-Craft/DS-Bot" }
	extraShots["pr-draft"] = func(a *App) { a.openPR("klarkxy/dorothy", 7); a.OpenURL = func(string) error { return nil } }
	extraShots["settings-providers"] = func(a *App) { a.page = string(PageSettings); a.settings.jump = "models" }
}
