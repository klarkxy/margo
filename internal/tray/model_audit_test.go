package tray

import (
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/store"
)

func modelAuditFixture(t *testing.T) *Model {
	t.Helper()
	cfg := store.DefaultConfig()
	cfg.Model = "@daily"
	cfg.Providers = []store.ProviderConfig{providerTemplates[1]}
	cfg.Pools = map[string]store.PoolConfig{"daily": {Models: []string{"openai/a", "openai/b"}}}
	m, _ := phaseBFixture(t, cfg)
	m.providerStatusLoaded = true
	m.providerStatuses = []api.ProviderStatus{{Name: "openai", KeySource: "env"}}
	m.providerModelRequested["openai"] = true
	m.providerModelCache["openai"] = []llm.ProviderModel{{ID: "a", ContextWindow: 1000}, {ID: "b"}}
	return m
}

func modelAuditHasModelField(v *ui.Tester, m *Model) bool {
	_, ok := v.AccessByRole(ui.RoleTextField, m.Text("modelID"))
	return ok
}

func TestModelAuditDefaultChooser(t *testing.T) {
	m := modelAuditFixture(t)
	v := ui.NewTester(func(c *ui.Context) { m.configModelDefaultOverview(c, lightPalette) }, 920, 650)
	v.Frame()
	if !v.HasText("@daily") || modelAuditHasModelField(v, m) {
		t.Fatalf("pool default should appear without an open editor: %q", v.Texts())
	}
	clickAccessByName(t, v, m.Text("modelChangeDefault"))
	if !modelAuditHasModelField(v, m) {
		t.Fatal("model field not available after opening chooser")
	}
	if err := v.Click("a"); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if m.cfgForm.Model != "openai/a" || !m.cfgDirty || m.IsExpanded(defaultModelDisclosure) {
		t.Fatalf("choose model: model=%q dirty=%v open=%v", m.cfgForm.Model, m.cfgDirty, m.IsExpanded(defaultModelDisclosure))
	}
	clickAccessByName(t, v, m.Text("modelChangeDefault"))
	clickAccessByName(t, v, "@daily")
	if m.cfgForm.Model != "@daily" || m.cfgDirty || m.IsExpanded(defaultModelDisclosure) {
		t.Fatalf("restore pool: model=%q dirty=%v open=%v", m.cfgForm.Model, m.cfgDirty, m.IsExpanded(defaultModelDisclosure))
	}
}

func TestModelAuditProviderDiagnostics(t *testing.T) {
	m := modelAuditFixture(t)
	v := ui.NewTester(func(c *ui.Context) { m.configSubModel(c) }, 1020, 1100)
	v.Frame()
	if v.HasText(m.Text("providerStepProtocol")) || modelAuditHasModelField(v, m) || !v.HasText("@daily") {
		t.Fatalf("provider summary exposes diagnostics or misses default: %q", v.Texts())
	}
	clickAccessByName(t, v, m.Text("providerTestDiagnostics"))
	if err := v.Click("a"); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if !v.HasText(m.Text("probe")) || !v.HasText(m.Text("providerStepProtocol")) || m.cfgForm.Model != "@daily" || m.cfgDirty {
		t.Fatalf("diagnostics must allow probing without changing the default: %q", v.Texts())
	}
	clickAccessByName(t, v, m.Text("modelChangeDefault"))
	if m.modelTab != modelsDefault || !m.IsExpanded(defaultModelDisclosure) {
		t.Fatal("provider change action did not open the shared default chooser")
	}
}

func TestModelAuditPoolAdvanced(t *testing.T) {
	m := modelAuditFixture(t)
	m.SetExpanded("pool:daily", true)
	v := ui.NewTester(func(c *ui.Context) { m.configModelPoolsSection(c, lightPalette) }, 920, 850)
	v.Frame()
	if !v.HasText("openai/a") || !v.HasText("openai/b") || !v.HasText(m.Text("poolFailoverSummary")) || v.HasText(m.Text("poolOverflowLabel")) {
		t.Fatalf("pool summary: %q", v.Texts())
	}
	clickAccessByName(t, v, m.Text("poolAdvanced")+" @daily")
	if !v.HasText(m.Text("poolOverflowLabel")) || !v.HasText(m.Text("modelConcurrencyShort")) {
		t.Fatalf("expanded pool diagnostics: %q", v.Texts())
	}
	clickAccessByName(t, v, m.Text("cfgDelete")+" @daily")
	if m.ActionError() == nil || len(m.cfgForm.Pools) != 1 {
		t.Fatal("in-use pool deletion guard was lost")
	}
}
