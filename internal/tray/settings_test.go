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
