package tray

import (
	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/store"
	"testing"
)

func TestCustomLimitKeepsZeroWhileTyping(t *testing.T) {
	m, _ := phaseBFixture(t, store.DefaultConfig())
	m.SetConfigSubPage(ConfigSubReview)
	v := ui.NewTester(m.View, 1164, 900)
	label := m.Text("cfgTimeout")
	chooseLimit(t, v, label, m.Text("limitCustomValue"))
	if m.cfgDirty || len(m.cfgForm.emptyLimits) != 0 {
		t.Fatal("opening empty custom changed draft")
	}
	if _, err := m.cfgForm.toConfig(m.cfgBase); err != nil {
		t.Fatal(err)
	}
	editLimit(t, v, label, "0")
	if !hasLimitEditor(v, label) || m.cfgForm.Timeout != "0" {
		t.Fatal("zero hid custom editor")
	}
	editLimit(t, v, label, "0s")
	if !hasLimitEditor(v, label) {
		t.Fatal("zero duration hid custom editor")
	}
	editLimit(t, v, label, "05m")
	if !hasLimitEditor(v, label) || m.cfgForm.Timeout != "05m" {
		t.Fatal("leading zero was lost")
	}
	chooseLimit(t, v, label, m.Text("cfgTimeoutNone"))
	if hasLimitEditor(v, label) || m.cfgForm.Timeout != "" {
		t.Fatal("unlimited did not restore default")
	}
}

func TestAutoPostScopeIgnoresInvalidRepository(t *testing.T) {
	m, _ := onboardingModel(t, "en", nil)
	cfg := store.DefaultConfig()
	yes := true
	cfg.Repos = []store.RepoConfig{{Name: "invalid", AutoPost: &yes}}
	v := ui.NewTester(func(c *ui.Context) { m.autoPostScopeLines(c, cfg) }, 600, 350)
	if !v.HasText(m.Text("cfgAutoPostScopeOff")) {
		t.Fatalf("invalid repository shown as enabled: %v", v.Texts())
	}
}
