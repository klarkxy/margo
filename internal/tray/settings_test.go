package tray

import (
	"testing"

	"github.com/egoist/mygo/ui"

	"github.com/klarkxy/margo/internal/store"
)

func TestAdvancedSettingsFoldUntilCustomized(t *testing.T) {
	for _, tc := range []struct {
		section, basic, advanced string
		customize                func(*store.Config)
	}{
		{"review", "field.intensity", "set.surveyMax", func(c *store.Config) { c.SurveyTurns.Max = 30 }},
		{"schedule", "set.concurrent", "set.jobTimeout", func(c *store.Config) { c.Watch.JobTimeout = "1h" }},
		{"general", "set.theme", "set.keep", func(c *store.Config) { c.Logs.KeepDays = 3 }},
	} {
		t.Run(tc.section, func(t *testing.T) {
			for _, customized := range []bool{false, true} {
				f := sampleClient()
				a := newTestApp(f)
				a.drain()
				a.cfg.work.SurveyTurns, a.cfg.work.ReviewerTurns = store.TurnLimits{}, store.ReviewerTurns{}
				a.cfg.work.IdleTimeout, a.cfg.work.GeneratedGlobs, a.cfg.work.ConservativeFilter = "", nil, nil
				a.cfg.work.WorkerConcurrency, a.cfg.work.ProcessPriority = 0, ""
				a.cfg.work.Watch.MaxRetries, a.cfg.work.Watch.JobTimeout = nil, ""
				a.cfg.work.Logs, a.cfg.work.FS.Backend = store.LogsConfig{}, ""
				if customized {
					tc.customize(&a.cfg.work)
				}
				a.jumpSettings(tc.section)
				tt := openTester(t, a.View, 1180, 1400, ui.TesterOptions{})
				settleFrames(tt)
				if !tt.HasText(a.T(tc.basic)) || !tt.HasText(a.T("set.advanced")) {
					t.Fatalf("missing common fields: %q", tt.Texts())
				}
				if tt.HasText(a.T(tc.advanced)) != customized {
					t.Fatalf("customized=%v, advanced shown=%v", customized, !customized)
				}
				if !customized {
					click(t, tt, a.T("set.advanced"))
					settleFrames(tt)
					if !tt.HasText(a.T(tc.advanced)) {
						t.Fatal("advanced fields did not open")
					}
				}
			}
		})
	}
}

func TestSettingsSearchReachesAdvancedFields(t *testing.T) {
	a := newTestApp(sampleClient())
	a.drain()
	a.navigate(PageSettings)
	a.settings.search = a.T("set.jobTimeout")
	tt := openTester(t, a.View, 1180, 760, ui.TesterOptions{})
	settleFrames(tt)
	// The matching section is named because no tab is selected.
	if !tt.HasText(a.T("set.schedule")) || !tt.HasText(a.T("set.jobTimeout")) || tt.HasText(a.T("set.advanced")) {
		t.Fatalf("search missed a folded field: %q", tt.Texts())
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
		if !tt.HasText(a.T(want)) {
			t.Fatalf("searching %q missed %s: %q", a.T("set.advanced"), want, tt.Texts())
		}
	}
	for _, unwanted := range []string{"field.intensity", "set.concurrent", "set.uiLang", "set.notify", "set.defaultModel"} {
		if tt.HasText(a.T(unwanted)) {
			t.Fatalf("searching %q unexpectedly included basic field %s", a.T("set.advanced"), unwanted)
		}
	}
}

func TestAdvancedSettingsReopenWhenCustomizedAfterFolded(t *testing.T) {
	a := newTestApp(sampleClient())
	a.drain()
	a.cfg.work.SurveyTurns, a.cfg.work.ReviewerTurns = store.TurnLimits{}, store.ReviewerTurns{}
	a.cfg.work.IdleTimeout, a.cfg.work.GeneratedGlobs, a.cfg.work.ConservativeFilter = "", nil, nil
	a.cfg.work.WorkerConcurrency, a.cfg.work.ProcessPriority = 0, ""
	a.cfg.work.Watch.MaxRetries, a.cfg.work.Watch.JobTimeout = nil, ""
	a.cfg.work.Logs, a.cfg.work.FS.Backend = store.LogsConfig{}, ""
	a.jumpSettings("schedule")

	tt := openTester(t, a.View, 1180, 1400, ui.TesterOptions{})
	settleFrames(tt)
	if tt.HasText(a.T("set.jobTimeout")) {
		t.Fatal("schedule advanced section should start folded")
	}

	// Edit an advanced field via search, then clear search to return to the tab.
	a.settings.search = a.T("set.jobTimeout")
	syncFrame(a, tt)
	if !tt.HasText(a.T("set.jobTimeout")) {
		t.Fatal("search did not surface set.jobTimeout")
	}
	a.cfg.work.Watch.JobTimeout = "1h"
	a.settings.search = ""
	syncFrame(a, tt)
	if !tt.HasText(a.T("set.jobTimeout")) {
		t.Fatalf("advanced section stayed folded after customization via search: %q", tt.Texts())
	}

	// An explicit fold by the user is respected while customized remains true.
	click(t, tt, a.T("set.advanced"))
	settleFrames(tt)
	if tt.HasText(a.T("set.jobTimeout")) {
		t.Fatal("explicit fold did not collapse advanced section")
	}
	syncFrame(a, tt)
	if tt.HasText(a.T("set.jobTimeout")) {
		t.Fatal("refresh reopened an explicitly folded advanced section")
	}

	// Live config customization while staying on a folded tab also opens it.
	a.jumpSettings("general")
	syncFrame(a, tt)
	if tt.HasText(a.T("set.keep")) {
		t.Fatal("general advanced section should start folded")
	}
	a.cfg.work.Logs.KeepDays = 3
	syncFrame(a, tt)
	if !tt.HasText(a.T("set.keep")) {
		t.Fatalf("general advanced section did not reopen on live customization: %q", tt.Texts())
	}
}
