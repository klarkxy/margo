package tray

import (
	"fmt"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/store"
)

func TestSettingsShowEffectiveDefaults(t *testing.T) {
	for _, lang := range []string{"zh", "en", "ja"} {
		t.Run(lang, func(t *testing.T) {
			f := sampleClient()
			f.config.Config.Watch.AutoPost = false
			a := newTestApp(f)
			a.drain()
			a.navigate(PageSettings)
			a.mu.Lock()
			a.lang = lang
			a.mu.Unlock()
			tt := openTester(t, a.View, 1164, 721, ui.TesterOptions{})
			defer a.stopAssistantStream()
			a.settings.search = a.T("field.timeout")
			syncFrame(a, tt)
			settleFrames(tt)
			field, ok := tt.AccessByRole(ui.RoleTextField, a.T("field.timeout"))
			if !ok || field.Placeholder != a.Tf("common.defaultV", a.T("field.autoTime")) {
				t.Fatalf("unexpected service timeout placeholder %q", field.Placeholder)
			}
			st := store.EffectiveSetting{Key: "timeout", Value: "no limit", Source: "default"}
			if a.settingValue(st) != a.T("field.autoTime") {
				t.Fatal("trial lost default time allocation")
			}
			st.Source, st.Explicit = "config", "0s"
			if a.settingValue(st) != a.T("field.noReviewLimit") {
				t.Fatal("explicit zero shown as automatic")
			}
			a.settings.search = ""
			a.jumpSettings("rules")
			syncFrame(a, tt)
			settleFrames(tt)
			click(t, tt, a.T("rule.add"))
			settleFrames(tt)
			if !tt.HasText(a.T("rule.inherit")) || !tt.HasText(a.T("rule.matchesRest")) {
				t.Fatalf("missing inherited scope or catch-all hint: %q", tt.Texts())
			}
			a.repos.rule.draft.Repos = []string{"acme/app"}
			syncFrame(a, tt)
			if tt.HasText(a.T("rule.matchesRest")) {
				t.Fatal("catch-all hint survived an explicit condition")
			}
			click(t, tt, a.T("common.cancel"))
			if a.cfg.dirty() || f.called("save config") {
				t.Fatal("viewing defaults changed the configuration")
			}
		})
	}
}

func TestTrialDiffShowsAutoToExplicitZeroTimeout(t *testing.T) {
	a := newTestApp(sampleClient())
	a.drain()
	row := api.RuleEffect{
		Before: []store.EffectiveSetting{
			{Key: "timeout", Value: "no limit", Source: "default"},
		},
		After: []store.EffectiveSetting{
			{Key: "timeout", Value: "no limit", Source: "config", Explicit: "0s"},
		},
	}
	tt := openTester(t, func() { a.ruleSummaryLine(row) }, 720, 240, ui.TesterOptions{})
	defer a.stopAssistantStream()
	want := fmt.Sprintf("%s   %s  →  %s", a.settingName("timeout"), a.T("field.autoTime"), a.T("field.noReviewLimit"))
	if !tt.HasText(want) {
		t.Fatalf("expected timeout transition %q in trial diff, got %q", want, tt.Texts())
	}
}
