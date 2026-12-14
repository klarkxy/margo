package tray

import (
	"fmt"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func TestReviewLimitsAcrossTray(t *testing.T) {
	for _, lang := range []string{"zh", "ja", "en"} {
		t.Run(lang, func(t *testing.T) {
			cfg := store.DefaultConfig()
			cfg.Language, cfg.Effort, cfg.Intensity, cfg.Plan = lang, "high", store.IntensityLight, "survey"
			cfg.Concurrency, cfg.Timeout, cfg.Watch.JobTimeout = 2, "20m", "45m"
			cfg.Watch.Limits.PerHour, cfg.Watch.Limits.PerDay = 1000, 10000
			status := api.Status{Language: lang, Version: "dev", APIVersion: api.APIVersion, FormatVersion: state.FormatVersion}
			status.Watch.Hour, status.Watch.HourLimit = 999, 1000
			status.Watch.Day, status.Watch.DayLimit = 9999, 10000
			f := &fakeClient{status: status, cfg: cfg, hasCfg: true, prs: []engine.PRView{errorPRView("o/r", 7, "err")}}
			m := NewModel(f)
			if _, err := m.Refresh(t.Context()); err != nil {
				t.Fatal(err)
			}
			m.navigate(navSettings)
			m.SetConfigSubPage(ConfigSubReview)
			v := ui.NewTester(m.View, 1164, 751)
			if v.HasText(m.Text("cfgIntensityDesc")) || v.HasText(m.Text("cfgConcurrency")) {
				t.Fatal("execution controls must start collapsed; concurrency belongs to scheduling")
			}
			if err := v.Click(m.Text("cfgExecution")); err != nil {
				t.Fatal(err)
			}
			v.Frame()
			for _, key := range []string{"cfgIntensity", "cfgPlanDesc", "cfgTimeout", "cfgTimeoutNone"} {
				visibleLabel(t, v, m.Text(key), 1164, 751)
			}

			for i, value := range intensityValues {
				label := m.intensityValueLabel(value)
				visibleLabel(t, v, label, 1164, 751)
				if m.intensityChoiceLabels()[i+1] != label || intensityChoice(i+1) != value {
					t.Fatalf("group option %d does not map to %s", i+1, value)
				}
			}
			v.SetSize(480, 750)
			for _, label := range []string{m.Text("statusQuotaHour") + " 999/1000", m.Text("statusQuotaDay") + " 9999/10000"} {
				visibleLabel(t, v, label, 480, 750)
			}
			if err := v.Click(m.Text("statusQuotaDay") + " 9999/10000"); err != nil {
				t.Fatal(err)
			}
			v.Frame()
			visibleLabel(t, v, m.Text("cfgWaitForChecksDesc"), 480, 750)
			visibleLabel(t, v, fmt.Sprintf(m.Text("cfgPRCount"), "2"), 480, 750)
			m.navigate(navReviews)
			m.Select("o/r", 7)
			m.compactDetail = true
			v.Frame()
			visibleLabel(t, v, m.Text("manualAdjust"), 480, 750)
			if err := v.Click(m.Text("manualAdjust")); err != nil {
				t.Fatal(err)
			}
			v.Frame()
			if m.enqueuePR != "o/r#7" || m.manualEnqueueForm().params() != (state.ReviewParams{}) {
				t.Fatalf("opening the panel changed the target or inherited options: %+v", m.manualEnqueueForm())
			}
			visibleLabel(t, v, m.Text("cfgIntensity"), 480, 750)
			for _, label := range m.intensityChoiceLabels() {
				visibleLabel(t, v, label, 480, 750)
			}
			if m.cfgDirty || f.saveCalls != 0 {
				t.Fatal("visiting settings should not change saved or staged values")
			}
		})
	}
}
