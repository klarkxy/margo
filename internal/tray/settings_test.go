package tray

import (
	"slices"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/store"
)

// Every row is a single native disclosure, including during search.
func settingsDisclosure(t *testing.T, tt *ui.Tester, title string) ui.AccessInfo {
	t.Helper()
	var rows []ui.AccessInfo
	for _, node := range tt.AccessAll() {
		if node.Role == ui.RoleDisclosure && node.Name == title {
			rows = append(rows, node)
		}
	}
	if len(rows) != 1 || !rows[0].Focusable || rows[0].Description == "" {
		t.Fatalf("expected one named disclosure with summary for %q, got %+v", title, rows)
	}
	return rows[0]
}

func TestSettingsIndependentDisclosures(t *testing.T) {
	f := sampleClient()
	a, tt := newWindow(t, f)
	click(t, tt, a.T("nav.settings"))
	if tt.HasExactText(a.T("set.overview")) || !tt.HasExactText(a.T("overview.ask")) || !tt.HasExactText(a.T("trial.calculate")) {
		t.Fatalf("unexpected settings header or missing tools: %q", tt.Texts())
	}
	for _, tc := range []struct{ title, field string }{
		{"overview.model", "model.providers"},
		{"overview.review", "field.intensity"}, {"overview.when", "set.concurrent"}, {"overview.post", "field.auto"},
		{"overview.limits", "field.tokens"}, {"set.github", "gh.verify"}, {"set.general", "set.theme"},
		{"set.advanced", "set.surveyMax"}, {"set.about", "set.configPath"},
	} {
		title, field := a.T(tc.title), a.T(tc.field)
		if settingsDisclosure(t, tt, title).Expanded || tt.HasExactText(field) {
			t.Fatalf("%s was open before being requested", title)
		}
		click(t, tt, title)
		settleFrames(tt)
		if !settingsDisclosure(t, tt, title).Expanded || !tt.HasExactText(field) || a.page != string(PageSettings) {
			t.Fatalf("%s did not expose %s inline: %q", title, field, tt.Texts())
		}
		click(t, tt, title)
		settleFrames(tt)
		if settingsDisclosure(t, tt, title).Expanded || tt.HasExactText(field) {
			t.Fatalf("%s did not close", title)
		}
	}
	if a.cfg.dirty() || f.called("save config") {
		t.Fatal("disclosure changed configuration")
	}
}

func TestSettingsSummaryUsesEngineDefaults(t *testing.T) {
	a := newTestApp(sampleClient())
	a.drain()
	a.cfg.work = store.Config{Concurrency: 10, Watch: store.WatchConfig{MaxJobs: 2}}
	want := a.Tf("overview.delay", "5m", 10) + "  ·  " + a.T("overview.ci")
	if got := a.settingsSummary("schedule"); got != want {
		t.Fatalf("legacy watch.max_jobs won: %q", got)
	}
	a.cfg.work.Concurrency = 0
	a.cfg.work.Watch.MaxJobs = 71
	if !strings.Contains(a.settingsSummary("schedule"), a.Tf("overview.delay", "5m", store.DefaultConfig().Concurrency)) {
		t.Fatal("engine fallback missing")
	}
	w, err := store.ResolveWatch(store.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if a.settingsSummary("limits") != a.Tf("overview.quota", w.PerHour, w.PerDay) {
		t.Fatal("watch defaults differ")
	}
	a.cfg.work.Watch.Limits.TokensPerDay = 123456789
	a.cfg.work.Watch.Debounce = "unfinished"
	if !strings.Contains(a.settingsSummary("limits"), "123456789") {
		t.Fatal("a partial duration hid or rounded the exact budget")
	}
	for _, label := range []string{"opt.light", "opt.zh", "opt.survey"} {
		if !strings.Contains(a.settingsSummary("review"), a.T(label)) {
			t.Errorf("review summary missed %s", label)
		}
	}
	a.cfg.work.Routes = store.DefaultRoutes()
	if a.settingsSummary("rules") != a.T("overview.mine") {
		t.Fatal("default routing is not shown")
	}
	a.cfg.work.Routes[0].Who = nil
	if a.settingsSummary("rules") != a.T("overview.all") {
		t.Fatal("unrestricted routing is not shown")
	}
	a.cfg.work.Routes = slices.Delete(a.cfg.work.Routes, 0, 1)
	if a.settingsSummary("rules") != a.T("overview.noReview") {
		t.Fatal("no active routes reported as active")
	}
}
