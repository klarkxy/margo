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
	if !tt.HasExactText(a.T("scope.global")) || tt.HasExactText(a.T("trial.calculate")) || tt.HasExactText(a.T("overview.watch")) || tt.HasExactText(a.T("overview.which")) {
		t.Fatalf("unexpected settings header or missing tools: %q", tt.Texts())
	}
	for _, tc := range []struct{ title, field string }{
		{"overview.model", "overview.modelOrPool"}, {"scope.providers", "model.providers"},
		{"overview.review", "field.intensity"}, {"overview.when", "set.concurrent"}, {"overview.post", "field.auto"},
		{"overview.limits", "field.tokens"}, {"set.github", "gh.verify"}, {"set.general", "set.theme"},
		{"set.backend", "set.fs.localTitle"}, {"set.advanced", "set.surveyMax"}, {"set.about", "set.configPath"},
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
	click(t, tt, a.T("overview.review"))
	click(t, tt, a.T("overview.when"))
	if !tt.HasExactText(a.T("field.intensity")) || !tt.HasExactText(a.T("set.concurrent")) {
		t.Fatal("opening the second editor closed the first")
	}
	if err := tt.Focus(a.T("overview.review")); err != nil {
		t.Fatal(err)
	}
	tt.Key(0, ui.KeyEnter)
	settleFrames(tt)
	if !tt.HasExactText(a.T("set.concurrent")) || tt.HasExactText(a.T("field.intensity")) {
		t.Fatal("closing one editor affected its sibling")
	}
	if a.cfg.dirty() || f.called("save config") {
		t.Fatal("disclosure changed configuration")
	}
}

func TestSettingsKeyboardAndDeepLinks(t *testing.T) {
	f := sampleClient()
	a := newTestApp(f)
	a.drain()
	a.jumpSettings("defaultModel")
	tt := openTester(t, a.View, 800, 560, ui.TesterOptions{})
	settleFrames(tt)
	if !tt.HasText(a.T("overview.modelOrPool")) || settingsDisclosure(t, tt, a.T("overview.model")).Offscreen {
		t.Fatal("initial model link did not reveal the editor")
	}
	if err := tt.Focus(a.T("overview.model")); err != nil {
		t.Fatal(err)
	}
	tt.Key(0, ui.KeyDown)
	tt.Frame()
	if !tt.Focused(a.T("overview.review")) {
		t.Fatal("Down did not reach next disclosure")
	}
	tt.Key(0, ui.KeySpace)
	tt.Frame()
	if !settingsDisclosure(t, tt, a.T("overview.review")).Expanded || !settingsDisclosure(t, tt, a.T("overview.model")).Expanded {
		t.Fatal("Space did not open an independent disclosure")
	}
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	if settingsDisclosure(t, tt, a.T("overview.review")).Expanded {
		t.Fatal("Enter did not close disclosure")
	}
	tt.Key(0, ui.KeyEnd)
	tt.Frame()
	if !tt.Focused(a.T("set.about")) || settingsDisclosure(t, tt, a.T("set.about")).Offscreen {
		t.Fatal("End did not reveal About")
	}
	tt.Key(0, ui.KeyHome)
	tt.Frame()
	if !tt.Focused(a.T("overview.model")) {
		t.Fatal("Home did not reach the default model")
	}
	for _, tc := range []struct{ id, title, field string }{
		{"models", "scope.providers", "model.new"}, {"review", "overview.review", "field.intensity"},
		{"schedule", "overview.when", "set.debounce"}, {"post", "overview.post", "field.auto"},
		{"limits", "overview.limits", "service.hourStarts"}, {"github", "set.github", "gh.verify"},
		{"general", "set.general", "set.uiLang"}, {"fs", "set.backend", "set.fs.localTitle"},
		{"advanced", "set.advanced", "set.surveyFirst"},
		{"about", "set.about", "set.configPath"}, {"defaultModel", "overview.model", "overview.modelOrPool"},
		{"limits", "overview.limits", "service.hourStarts"},
	} {
		a.jumpSettings(tc.id)
		syncFrame(a, tt)
		settleFrames(tt)
		row := settingsDisclosure(t, tt, a.T(tc.title))
		if !row.Expanded || row.Offscreen || !tt.HasExactText(a.T(tc.field)) || a.currentFocus().Section != tc.id {
			t.Fatalf("link %s missed its editor, focus=%+v row=%+v", tc.id, a.currentFocus(), row)
		}
	}
	a.jumpSettings("overview")
	syncFrame(a, tt)
	settleFrames(tt)
	if a.currentFocus().Section != "overview" {
		t.Fatalf("setup link did not reset settings focus: %+v", a.currentFocus())
	}
	if f.called("save config") {
		t.Fatal("jump changed configuration")
	}
}

func TestSettingsSearchReachesAdvancedFields(t *testing.T) {
	a, tt := newWindow(t, sampleClient())
	a.jumpSettings("schedule")
	syncFrame(a, tt)
	click(t, tt, a.T("set.search"))
	tt.Type(a.T("set.jobTimeout"))
	settleFrames(tt)
	if !settingsDisclosure(t, tt, a.T("set.advanced")).Expanded || !tt.HasExactText(a.T("set.schedule")) || tt.HasExactText(a.T("set.concurrent")) {
		t.Fatalf("search missed a folded field: %q", tt.Texts())
	}
	focusSetting(t, tt, a.T("set.jobTimeout"))
	tt.Key(ui.Ctrl, ui.KeyA)
	tt.Type("1h")
	if a.cfg.work.Watch.JobTimeout != "1h" || !tt.Focused(a.T("set.jobTimeout")) {
		t.Fatal("search used a detached draft")
	}
	click(t, tt, a.T("set.search"))
	waitForApplied(t, a, tt)
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if a.settings.search != "" || !tt.HasExactText(a.T("set.concurrent")) || !tt.HasExactText(a.T("set.jobTimeout")) || a.cfg.base.Watch.JobTimeout != "1h" {
		t.Fatalf("clearing search lost the original or edited section: %q", tt.Texts())
	}
	if err := tt.Focus(a.T("set.advanced")); err != nil {
		t.Fatal(err)
	}
	tt.Key(0, ui.KeyEnter)
	syncFrame(a, tt)
	if tt.HasExactText(a.T("set.jobTimeout")) {
		t.Fatal("a refresh reopened a manually closed section")
	}
}

func TestSettingsSearchReachesAdvancedLabel(t *testing.T) {
	a := newTestApp(sampleClient())
	a.drain()
	a.navigate(PageSettings)
	a.settings.search = a.T("set.advanced")
	tt := openTester(t, a.View, 1180, 1600, ui.TesterOptions{})
	settleFrames(tt)
	for _, want := range []string{"set.review", "set.surveyMax", "set.schedule", "set.jobTimeout", "set.general", "set.keep"} {
		if !tt.HasExactText(a.T(want)) {
			t.Fatalf("search missed %s: %q", want, tt.Texts())
		}
	}
	for _, unwanted := range []string{"field.intensity", "set.concurrent", "set.uiLang", "set.notify", "set.defaultModel"} {
		if tt.HasExactText(a.T(unwanted)) {
			t.Fatalf("advanced search included %s", unwanted)
		}
	}
}

func TestSettingsSearchPathsAndUniqueEditors(t *testing.T) {
	a, tt := newWindow(t, sampleClient())
	a.navigate(PageSettings)
	for _, tc := range []struct{ query, title, field string }{
		{"context_window", "scope.providers", "model.individual"},
		{"max_output", "scope.providers", "model.individual"},
		{"watch.include_forks", "overview.when", "repo.forks"},
		{"watch.limits.per_day", "overview.limits", "service.dayStarts"},
		{"watch.max_retries", "set.advanced", "set.retries"},
		{"fs.layerfs.root", "set.backend", "set.fs.layerfsTitle"},
		{a.T("set.labels"), "overview.post", "set.reviewer"},
		{a.T("set.defaultModel"), "overview.model", "overview.modelOrPool"},
	} {
		a.settings.search = tc.query
		syncFrame(a, tt)
		settleFrames(tt)
		if !settingsDisclosure(t, tt, a.T(tc.title)).Expanded || !tt.HasExactText(a.T(tc.field)) {
			t.Fatalf("search %q missed %s: %q", tc.query, tc.field, tt.Texts())
		}
	}
	a.cfg.work.FS.Backend = "layerfs"
	for _, key := range strings.Fields(layerFSFieldKeys) {
		for _, query := range []string{a.T(key), strings.Replace(key, "set.", "fs.", 1)} {
			a.settings.search = query
			syncFrame(a, tt)
			if !tt.HasExactText(a.T("set.layerfs.root")) || !tt.HasExactText(a.T("set.layerfs.edit")) {
				t.Fatalf("query %q did not reach LayerFS", query)
			}
		}
	}
	a.settings.search = "no-such-option"
	syncFrame(a, tt)
	if !tt.HasExactText(a.T("set.noResults")) {
		t.Fatal("missing no-results state")
	}
	a.jumpSettings("defaultModel")
	syncFrame(a, tt)
	for _, id := range []string{"review", "post", "advanced"} {
		a.jumpSettings(id)
		syncFrame(a, tt)
	}
	if a.settings.search != "" {
		t.Fatal("jump did not clear search")
	}
	var modelCount int
	for _, node := range tt.AccessAll() {
		if node.Role == ui.RoleComboBox && node.Name == a.T("field.model") {
			modelCount++
		}
	}
	if modelCount != 1 {
		t.Fatalf("default model has %d editors", modelCount)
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
