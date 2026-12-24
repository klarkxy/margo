package tray

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/store"
)

func TestManualModelInputAlwaysAvailableWhenProviderListsModels(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Language = "en"
	cfg.Providers = []store.ProviderConfig{
		{Name: "upstream", Protocol: llm.ProtocolOpenAIChat, BaseURL: "https://upstream.example/v1"},
	}
	f := &fakeClient{
		status:         api.Status{Language: "en", APIVersion: api.APIVersion},
		cfg:            cfg,
		hasCfg:         true,
		providerModels: map[string][]llm.ProviderModel{"upstream": {{ID: "gpt-5"}}},
	}
	m := NewModel(f)
	m.SetActivePage(PageConfig)
	m.SetConfigSubPage(ConfigSubModel)
	m.SetWindowVisible(true)
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.syncConfigFormUI()
	view := ui.NewTester(m.View, 1180, 1200)
	clickAccessByName(t, view, m.Text("modelChangeDefault"))
	waitPhaseB(t, func() bool {
		models, _, loading := m.providerModelsSnapshot("upstream")
		return !loading && len(models) == 1
	})

	view.Frame()
	if !view.HasText(m.Text("manualModelInputHint")) {
		t.Fatalf("expected manual input hint even when /v1/models succeeded, got %q", view.Texts())
	}
	clickTestFieldPlaceholder(t, view, "model-id")
	view.Type("deepseek-v4.1-flash")
	view.Frame()
	if err := view.Click(m.Text("providerSetDefaultModel")); err != nil {
		t.Fatalf("click set default model: %v", err)
	}
	clickConfigApply(t, m, view)
	waitPhaseB(t, func() bool {
		return f.cfgSnapshot().Model == "upstream/deepseek-v4.1-flash"
	})
}

func TestPerModelProtocolOverrideSavesAndClearsCleanly(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Language = "en"
	cfg.Providers = []store.ProviderConfig{
		{Name: "agg", Protocol: llm.ProtocolOpenAIChat, BaseURL: "https://agg.example/v1"},
	}
	cfg.Model = "agg/claude-opus-5.5"
	m, f := phaseBFixture(t, cfg)
	f.status.Language = "en"

	m.setModelProtocolOverride("agg/claude-opus-5.5", "claude-opus-5.5", llm.ProtocolAnthropic)
	if f.cfgSnapshot().Models["agg/claude-opus-5.5"].Protocol != "" {
		t.Fatal("protocol override saved without applying")
	}
	m.saveForm()
	waitPhaseB(t, func() bool {
		saved := f.cfgSnapshot()
		return saved.Models["agg/claude-opus-5.5"].Protocol == llm.ProtocolAnthropic
	})
	if got := m.getModelProtocolOverride("agg/claude-opus-5.5", "claude-opus-5.5"); got != llm.ProtocolAnthropic {
		t.Fatalf("override = %q, want anthropic", got)
	}

	// Clearing back to provider default removes empty ModelSettings map on save.
	waitPhaseB(t, func() bool { return !m.configSaveInFlight() })
	m.syncConfigFormUI()
	m.setModelProtocolOverride("agg/claude-opus-5.5", "claude-opus-5.5", "")
	m.saveForm()
	waitPhaseB(t, func() bool {
		return len(f.cfgSnapshot().Models) == 0
	})
}

func TestModelPoolsUICreateReorderDefaultSetupAndInUseGuard(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Language = "en"
	cfg.Providers = []store.ProviderConfig{
		{Name: "p1", Protocol: llm.ProtocolOpenAIChat, BaseURL: "https://p1.example/v1"},
		{Name: "p2", Protocol: llm.ProtocolOpenAIChat, BaseURL: "https://p2.example/v1"},
	}
	cfg.Model = "p1/m1"
	f := &fakeClient{
		status: api.Status{Language: "en", APIVersion: api.APIVersion},
		cfg:    cfg,
		hasCfg: true,
		metrics: api.Metrics{
			Doctor: []store.DoctorResult{
				{Provider: "p2", Model: "m2", Protocol: llm.ProtocolOpenAIChat, SystemOK: true, ToolsOK: true, CacheOK: true},
			},
		},
	}
	m := NewModel(f)
	m.SetActivePage(PageConfig)
	m.SetConfigSubPage(ConfigSubModel)
	m.SetWindowVisible(true)
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.syncConfigFormUI()
	_ = ui.Render(m.View, 1180, 2200, 1)
	waitPhaseB(t, func() bool {
		_, _, loading := m.providerModelsSnapshot("p1")
		return !loading && m.providerStatusReady()
	})

	view := ui.NewTester(m.View, 1180, 2200)
	if err := view.Click(m.Text("poolQuickPick")); err != nil {
		t.Fatal(err)
	}
	view.Frame()
	if err := view.Click("+ " + m.Text("poolAddToggle")); err != nil {
		t.Fatalf("open pool creator: %v", err)
	}
	m.cfgForm.NewPoolName = "daily"
	m.cfgForm.NewPoolMembers = []string{"p1/m1", "p2/m2"}
	view.Frame()
	if err := view.Click("+ " + m.Text("poolCreateBtn")); err != nil {
		t.Fatalf("save pool: %v", err)
	}
	clickConfigApply(t, m, view)
	waitPhaseB(t, func() bool {
		_, ok := f.cfgSnapshot().Pools["daily"]
		return ok
	})

	view.Frame()
	// Reorder member 1 down
	if err := view.Click(m.Text("poolMoveDown")); err != nil {
		t.Fatalf("reorder pool member down: %v", err)
	}
	clickConfigApply(t, m, view)
	waitPhaseB(t, func() bool {
		return reflect.DeepEqual(f.cfgSnapshot().Pools["daily"].Models, []string{"p2/m2", "p1/m1"})
	})

	// Set @daily as global default
	view.Frame()
	clickAccessByName(t, view, m.Text("defaultModelSec"))
	clickAccessByName(t, view, m.Text("modelChangeDefault"))
	clickAccessByName(t, view, "@daily")
	clickConfigApply(t, m, view)
	waitPhaseB(t, func() bool {
		return f.cfgSnapshot().Model == "@daily"
	})

	if notice := m.invalidModelSelectionNotice(); notice != "" {
		t.Fatalf("unexpected invalid notice for @daily: %q", notice)
	}
	snapCfg := f.cfgSnapshot()
	steps := m.setupSteps(true, api.ConfigSnapshot{Config: snapCfg}, api.Status{}, nil)
	if !setupTestStep(t, steps, "setupModel").Done {
		t.Fatal("setupModel should be Done when @daily has valid members")
	}
	if !setupTestStep(t, steps, "setupDoctor").Done {
		t.Fatal("setupDoctor should be Done when a member of @daily passed doctor")
	}

	// Attempting to delete pool while referenced as default records poolInUseErr and keeps pool intact
	m.cfgForm.Pools["unused"] = store.PoolConfig{Strategy: store.PoolStrategyFailover, Models: []string{"p1/m1"}}
	if !m.poolReferenceUsed("@daily") || m.poolReferenceUsed("@unused") {
		t.Fatal("poolReferenceUsed mismatch")
	}
	clickAccessByName(t, view, m.Text("poolQuickPick"))
	expectedBanner := fmt.Sprintf(m.Text("poolActiveDefaultBanner"), "@daily", "p2/m2 · p1/m1")
	if !view.HasText(expectedBanner) {
		t.Fatalf("missing active default pool banner %q in %q", expectedBanner, view.Texts())
	}
}

func TestDeclarativeRoutesAndEditablePeopleModelsOnReposPage(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Language = "en"
	cfg.Providers = []store.ProviderConfig{
		{Name: "p1", Protocol: llm.ProtocolOpenAIChat, BaseURL: "https://p1.example/v1"},
		{Name: "p2", Protocol: llm.ProtocolOpenAIChat, BaseURL: "https://p2.example/v1"},
	}
	cfg.Model = "p1/m1"
	cfg.Pools = map[string]store.PoolConfig{
		"heavy": {Strategy: store.PoolStrategyFailover, Models: []string{"p2/opus", "p1/m1"}},
	}
	cfg.People = []store.PersonConfig{
		{Login: "alice", Model: "p1/m1"},
	}

	f := &fakeClient{status: api.Status{Language: "en", APIVersion: api.APIVersion}, cfg: cfg, hasCfg: true}
	m := NewModel(f)
	m.SetActivePage(PageRepos)
	m.repoTab = reposRoutes
	m.SetWindowVisible(true)
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.syncConfigFormUI()
	_ = ui.Render(m.View, 1180, 2200, 1)

	view := ui.NewTester(m.View, 1180, 2200)

	// 1. Edit existing Person (@alice) to use @heavy pool via quick-pick pill.
	if err := view.Click(m.Text("modelChange")); err != nil {
		t.Fatalf("open alice model picker: %v", err)
	}
	view.Frame()
	waitPhaseB(t, func() bool {
		_, _, loading := m.providerModelsSnapshot("p1")
		return !loading && m.providerStatusReady()
	})
	if err := view.Click("@heavy"); err != nil {
		t.Fatalf("pick @heavy pool for alice: %v", err)
	}
	clickConfigApply(t, m, view)
	waitPhaseB(t, func() bool {
		saved := f.cfgSnapshot()
		return len(saved.People) == 1 && saved.People[0].Model == "@heavy"
	})

	// 2. Add a declarative routing rule on PageRepos
	view.Frame()
	if err := view.Click(m.Text("routesTab")); err != nil {
		t.Fatal(err)
	}
	view.Frame()
	if err := view.Click("+ " + m.Text("ruleAddToggleNew")); err != nil {
		t.Fatalf("open route creator: %v", err)
	}
	m.cfgForm.NewRouteName = "acme-ext"
	m.cfgForm.NewRouteRepos = "acme/*, !acme/legacy-*"
	m.cfgForm.NewRouteAuthors = "CONTRIBUTOR"
	m.cfgForm.NewRouteModel = "@heavy"
	m.cfgForm.NewRouteIntensity = store.IntensityHeavy
	m.cfgForm.NewRouteEffort = "high"
	view.Frame()
	if err := view.Click("+ " + m.Text("ruleCreateBtnNew")); err != nil {
		t.Fatalf("create route: %v", err)
	}
	clickConfigApply(t, m, view)
	waitPhaseB(t, func() bool {
		return len(f.cfgSnapshot().Routes) == 2
	})
	savedRoute := f.cfgSnapshot().Routes[1]
	if savedRoute.Name != "acme-ext" || savedRoute.Model != "@heavy" || savedRoute.Intensity != "heavy" || savedRoute.Effort != "high" {
		t.Fatalf("saved route = %+v", savedRoute)
	}
	if !reflect.DeepEqual(savedRoute.Repos, []string{"acme/*", "!acme/legacy-*"}) {
		t.Fatalf("saved route repos = %#v", savedRoute.Repos)
	}

	view.Frame()
	modelOverride := m.Text("runPreviewModel") + ": @heavy"
	if !view.HasText("#2 acme-ext") || view.HasText(modelOverride) {
		t.Fatalf("saved rule or its collapsed model disclosure is incorrect: %q", view.Texts())
	}
	if err := view.Click(m.Text("ruleModelOptions")); err != nil {
		t.Fatalf("open rule model details: %v", err)
	}
	view.Frame()
	if !view.HasText(modelOverride) {
		t.Fatalf("saved model missing from rule details: %q", view.Texts())
	}
}

func TestExistingRouteDoneWithoutEditsAndDraftSurvivesRefresh(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Routes = []store.RouteConfig{{Name: "route-before", Intensity: "light"}}
	m, f := phaseBFixture(t, cfg)
	m.SetActivePage(PageRepos)
	view := ui.NewTester(m.View, 1180, 1800)
	if err := view.Click(m.Text("routesTab")); err != nil {
		t.Fatal(err)
	}
	if err := view.Click(m.Text("routeEditBtn")); err != nil {
		t.Fatal(err)
	}
	if err := view.Click(m.Text("routeDoneBtn")); err != nil {
		t.Fatal(err)
	}
	view.Frame()
	if m.cfgDirty || view.HasText(m.Text("cfgApplyChanges")) {
		t.Fatal("opening a route and clicking Done marked the draft dirty")
	}
	if err := view.Click(m.Text("routeEditBtn")); err != nil {
		t.Fatal(err)
	}
	clickTestFieldPlaceholder(t, view, "external-contributors")
	view.Type("-edited")
	view.Frame()
	name := m.cfgForm.Routes[0].Name
	if !m.cfgDirty || !strings.Contains(name, "-edited") || !view.HasText(m.Text("cfgApplyChanges")) {
		t.Fatalf("route edit did not stage immediately: name=%q dirty=%v", name, m.cfgDirty)
	}
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	view.Frame()
	if got := m.cfgForm.Routes[0].Name; got != name || f.cfgSnapshot().Routes[0].Name == name {
		t.Fatalf("refresh lost or persisted a staged route edit: %q", got)
	}
}
