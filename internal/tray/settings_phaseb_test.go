package tray

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/store"
)

func waitPhaseB(t *testing.T, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out waiting for tray action")
}

func phaseBFixture(t *testing.T, cfg store.Config) (*Model, *fakeClient) {
	t.Helper()
	f := &fakeClient{status: api.Status{Language: "zh", APIVersion: api.APIVersion}, cfg: cfg, hasCfg: true}
	m := NewModel(f)
	m.SetActivePage(PageConfig)
	m.modelTab = modelsProviders
	m.SetWindowVisible(true)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	m.syncConfigFormUI()
	return m, f
}

func TestSettingsTabOrderAndProfessionalLabels(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Providers = []store.ProviderConfig{{Name: "magpie"}}
	m, _ := phaseBFixture(t, cfg)
	view := ui.NewTester(m.View, 1180, 900)
	if err := view.Click(m.Text("navConfig")); err != nil {
		t.Fatal(err)
	}
	view.Frame()
	texts := strings.Join(view.Texts(), " | ")
	pos := 0
	for _, label := range []string{"审查", "仓库", "模型", "用量", "设置", "审查默认值", "调度与额度", "发布", "通用"} {
		next := strings.Index(texts[pos:], label)
		if next < 0 {
			t.Fatalf("tab missing or out of order %q in %q", label, texts)
		}
		pos += next + len(label)
	}
	for _, old := range []string{"用什么模型审", "什么时候审", "审完之后", "运行档位"} {
		if strings.Contains(texts, old) {
			t.Fatalf("old colloquial/preset label %q still rendered", old)
		}
	}
}

func TestAddProviderWithKeySavesBeforeStoringKeyAndNeverRendersKey(t *testing.T) {
	cfg := store.DefaultConfig()
	m, f := phaseBFixture(t, cfg)
	m.cfgForm.NewProvName = "openai"
	m.cfgForm.NewProvProto = llm.ProtocolOpenAIResponses
	m.cfgForm.NewProvURL = "https://api.openai.com/v1"
	secret := "sk-phase-b-secret"
	m.providerAddKey = secret
	m.addProviderWithOptionalKey()
	waitPhaseB(t, func() bool { return len(f.actionOrderSnapshot()) >= 2 })
	order := f.actionOrderSnapshot()
	if order[0] != "save" || order[1] != "setkey:openai" {
		t.Fatalf("provider key action order %#v", order)
	}
	if f.providerKeySnapshot("openai") != secret {
		t.Fatal("provider key was not sent to the service")
	}
	if strings.Contains(fmt.Sprintf("%+v", f.cfgSnapshot()), secret) {
		t.Fatal("key was persisted into config")
	}
	view := ui.NewTester(m.View, 1180, 1000)
	if strings.Contains(strings.Join(view.Texts(), " | "), secret) {
		t.Fatal("key appeared in rendered view")
	}
	if m.ActionError() != nil && strings.Contains(m.ActionError().Error(), secret) {
		t.Fatal("key appeared in recorded error")
	}
}

func TestModelPickerWritesProviderQualifiedSlashModelID(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Providers = []store.ProviderConfig{{Name: "magpie"}}
	m, _ := phaseBFixture(t, cfg)
	m.chooseModel("default", "magpie", "klarkxy/deepseek-v4.1-flash", func(next string) { m.cfgForm.Model = next })
	if m.cfgForm.Model != "magpie/klarkxy/deepseek-v4.1-flash" {
		t.Fatalf("selection %q", m.cfgForm.Model)
	}
}

func TestInvalidLegacySelectionNoticeAndOneClickFix(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Providers = []store.ProviderConfig{{Name: "magpie", BaseURL: "http://127.0.0.1:3425/v1"}}
	cfg.Model = "klarkxy/deepseek-v4.1-flash"
	m, f := phaseBFixture(t, cfg)
	f.providerModels = map[string][]llm.ProviderModel{"magpie": {{ID: "klarkxy/deepseek-v4.1-flash"}}}
	m.SetConfigSubPage(ConfigSubModel)
	m.setModelSection(modelsDefault)
	view := ui.NewTester(m.View, 1180, 1100)
	clickAccessByName(t, view, m.Text("modelChangeDefault"))
	waitPhaseB(t, func() bool { models, _, _ := m.providerModelsSnapshot("magpie"); return len(models) == 1 })
	view.Frame()
	if !view.HasText(fmt.Sprintf(m.Text("invalidModelSelection"), cfg.Model, "klarkxy")) {
		t.Fatalf("invalid selection notice missing: %q", view.Texts())
	}
	fixed := "magpie/klarkxy/deepseek-v4.1-flash"
	if err := view.Click(fmt.Sprintf(m.Text("fixModelSelection"), fixed)); err != nil {
		t.Fatalf("click one-click fix: %v; texts %q", err, view.Texts())
	}
	if m.cfgForm.Model != fixed {
		t.Fatalf("fixed model %q", m.cfgForm.Model)
	}
	if f.cfgSnapshot().Model != cfg.Model {
		t.Fatal("model fix saved without Apply")
	}
	clickConfigApply(t, m, view)
	waitPhaseB(t, func() bool { return f.cfgSnapshot().Model == fixed })
}

func TestProbeProviderRendersResults(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Providers = []store.ProviderConfig{{Name: "magpie"}}
	cfg.Model = "magpie/model-a"
	m, f := phaseBFixture(t, cfg)
	f.probeResults = []store.DoctorResult{{Provider: "magpie", Model: "model-a", Protocol: llm.ProtocolAnthropic, Error: "anthropic unsupported"}, {Provider: "magpie", Model: "model-a", Protocol: llm.ProtocolOpenAIResponses, SystemOK: true, ToolsOK: true, CacheOK: true}}
	f.probeSelected = llm.ProtocolOpenAIResponses
	m.probeModel("magpie", "model-a")
	waitPhaseB(t, func() bool {
		results, _, _, running := m.probeSnapshot("magpie", "model-a")
		return len(f.probeCallsSnapshot()) == 1 && !running && len(results) > 0
	})
	if got := f.probeCallsSnapshot(); len(got) != 1 || got[0] != "magpie/model-a" {
		t.Fatalf("probe calls %#v", f.probeCallsSnapshot())
	}
	f.providerModels = map[string][]llm.ProviderModel{"magpie": {{ID: "model-a"}}}
	m.SetConfigSubPage(ConfigSubModel)
	view := ui.NewTester(m.View, 1180, 1100)
	clickAccessByName(t, view, m.Text("providerTestDiagnostics"))
	waitPhaseB(t, func() bool {
		models, _, loading := m.providerModelsSnapshot("magpie")
		return !loading && len(models) == 1
	})
	view.Frame()
	for _, text := range []string{m.Text("probePassed"), m.Text("probeSystem")} {
		if !view.HasText(text) {
			t.Fatalf("probe result missing %q in %q", text, view.Texts())
		}
	}
}

func TestPresetAndHardcodedModelsNoLongerRender(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Providers = []store.ProviderConfig{{Name: "magpie"}}
	m, _ := phaseBFixture(t, cfg)
	m.SetConfigSubPage(ConfigSubModel)
	view := ui.NewTester(m.View, 1180, 1000)
	for _, text := range []string{"Grok 4.7", "Claude Sonnet 4", "Gemini 2.5 Pro", "DeepSeek V3", "运行档位"} {
		if view.HasText(text) {
			t.Fatalf("removed preset/model %q still rendered", text)
		}
	}
}

func TestSetupModelNotDoneForInvalidSelection(t *testing.T) {
	m := NewModel(&fakeClient{})
	cfg := api.ConfigSnapshot{Config: store.Config{Model: "unknown/model"}}
	steps := m.setupSteps(true, cfg, api.Status{}, nil)
	if setupTestStep(t, steps, "setupModel").Done {
		t.Fatal("invalid provider-prefixed model marked setup complete")
	}
}

func TestSaveProviderKeyConcurrentViewNoRace(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Providers = []store.ProviderConfig{{Name: "openai", Protocol: llm.ProtocolOpenAIResponses, BaseURL: "https://api.openai.com/v1"}}
	m, f := phaseBFixture(t, cfg)
	m.SetConfigSubPage(ConfigSubModel)
	m.providerKeyEditing["openai"] = true
	m.providerKeyInputs["openai"] = "sk-concurrent-test"
	m.saveProviderKey("openai", "sk-concurrent-test")
	for range 20 {
		_ = ui.Render(m.View, 1180, 1000, 1)
	}
	waitPhaseB(t, func() bool { return f.providerKeySnapshot("openai") == "sk-concurrent-test" })
	waitPhaseB(t, func() bool {
		_ = ui.Render(m.View, 1180, 1000, 1)
		return !m.providerKeyEditing["openai"] && m.providerKeyInputs["openai"] == ""
	})
}

func TestLocalMagpieAutoAuthModelSelectionValid(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.AllowLocalMagpie = true
	cfg.Model = "magpie/gpt-5"
	m, f := phaseBFixture(t, cfg)
	f.providerStatuses = []api.ProviderStatus{{Name: store.LocalMagpieProviderName, KeySource: "magpie"}}
	m.refreshProviderStatuses()
	waitPhaseB(t, func() bool {
		_, ok := m.providerStatus(store.LocalMagpieProviderName)
		return ok
	})
	if notice := m.invalidModelSelectionNotice(); notice != "" {
		t.Fatalf("unexpected invalid notice for local magpie: %q", notice)
	}
	statuses, _ := m.providerStateSnapshot()
	prov, modelID := splitSelectionDefault(m.cfgForm.Providers, statuses, m.cfgBase.AllowLocalMagpie, cfg.Model)
	if prov != store.LocalMagpieProviderName || modelID != "gpt-5" {
		t.Fatalf("splitSelectionDefault = (%q, %q), want (magpie, gpt-5)", prov, modelID)
	}
	steps := m.setupSteps(true, api.ConfigSnapshot{Config: cfg}, api.Status{}, nil)
	if !setupTestStep(t, steps, "setupModel").Done {
		t.Fatal("local magpie model should mark setupModel done")
	}
}

func TestQuickTemplatePreservesAPIKeyEnv(t *testing.T) {
	cfg := store.DefaultConfig()
	m, _ := phaseBFixture(t, cfg)
	m.SetConfigSubPage(ConfigSubModel)
	view := ui.NewTester(m.View, 1180, 1000)
	if err := view.Click("+ OpenAI"); err != nil {
		t.Fatalf("click + OpenAI: %v", err)
	}
	if m.cfgForm.NewProvKeyEnv != "OPENAI_API_KEY" {
		t.Fatalf("NewProvKeyEnv = %q, want OPENAI_API_KEY", m.cfgForm.NewProvKeyEnv)
	}
}

func TestChooseModelTrimsAndDoesNotAutoSaveDraft(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Providers = []store.ProviderConfig{{Name: "magpie"}}
	m, f := phaseBFixture(t, cfg)
	var picked string
	m.chooseModel("person-new", " magpie ", " klarkxy/deepseek-v4.1-flash ", func(next string) { picked = next })
	if picked != "magpie/klarkxy/deepseek-v4.1-flash" {
		t.Fatalf("picked = %q", picked)
	}
	if len(f.actionOrderSnapshot()) != 0 {
		t.Fatalf("draft chooseModel unexpectedly triggered save: %#v", f.actionOrderSnapshot())
	}
}

func TestWorkbenchEmptyHeroQuickActionsNavigate(t *testing.T) {
	cfg := store.DefaultConfig()
	f := &fakeClient{status: api.Status{Language: "zh", APIVersion: api.APIVersion}, cfg: cfg, hasCfg: true}
	m := NewModel(f)
	m.SetActivePage(PageWorkbench)
	m.SetWindowVisible(true)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	m.setup.progress.Hidden = true // ordinary empty state after dismissing onboarding
	view := ui.NewTester(m.View, 1180, 900)
	if !view.HasText(m.Text("emptyHint")) {
		t.Fatalf("empty workbench hint missing: %q", view.Texts())
	}
	if err := view.Click(m.Text("customLinkToggle")); err != nil {
		t.Fatalf("click manual review quick action: %v", err)
	}
	view.Frame()
	if !m.enqueueAdvOpen {
		t.Fatal("expected customLinkToggle to expand manual enqueue form")
	}
	if m.WBMode() != wbModeInbox {
		t.Fatalf("WBMode = %d, want wbModeInbox (%d)", m.WBMode(), wbModeInbox)
	}
	if err := view.Click(m.Text("subModel")); err != nil {
		t.Fatalf("click model services quick action: %v", err)
	}
	if m.ActivePage() != PageConfig || m.ConfigSubPage() != ConfigSubModel {
		t.Fatalf("got page=%d sub=%d, want PageConfig/ConfigSubModel", m.ActivePage(), m.ConfigSubPage())
	}
}

func TestReposPageAuthorRolesVisibleByDefault(t *testing.T) {
	cfg := store.DefaultConfig()
	m, _ := phaseBFixture(t, cfg)
	m.SetActivePage(PageRepos)
	m.repoTab = reposRoutes
	view := ui.NewTester(m.View, 1180, 900)
	if !view.HasText(m.Text("rulesSectionTitleNew")) || !view.HasText("+ "+m.Text("ruleAddToggleNew")) {
		t.Fatalf("rules UI missing from Rules tab: %q", view.Texts())
	}
}

func TestProviderTemplateCancelResetsDraft(t *testing.T) {
	cfg := store.DefaultConfig()
	m, _ := phaseBFixture(t, cfg)
	m.SetConfigSubPage(ConfigSubModel)
	view := ui.NewTester(m.View, 1180, 1000)
	if err := view.Click("+ OpenAI"); err != nil {
		t.Fatalf("click + OpenAI: %v", err)
	}
	view.Frame()
	if !m.customProvOpen || m.cfgForm.NewProvName != "openai" {
		t.Fatalf("open=%v name=%q, want true/openai", m.customProvOpen, m.cfgForm.NewProvName)
	}
	if err := view.Click(m.Text("cancel")); err != nil {
		t.Fatalf("click cancel: %v", err)
	}
	view.Frame()
	if m.customProvOpen || m.cfgForm.NewProvName != "" {
		t.Fatalf("after cancel open=%v name=%q, want false/empty", m.customProvOpen, m.cfgForm.NewProvName)
	}
}

func TestInvalidModelSelectionNotDuplicatedInStatusBarOnModelSubpage(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Providers = []store.ProviderConfig{{Name: "magpie"}}
	cfg.Model = "klarkxy/deepseek-v4.1-flash"
	m, _ := phaseBFixture(t, cfg)
	m.SetConfigSubPage(ConfigSubModel)
	if got := m.statusBarError("", nil); got != "" {
		t.Fatalf("expected statusBarError empty on ConfigSubModel, got %q", got)
	}
	m.SetActivePage(PageWorkbench)
	if got := m.statusBarError("", nil); got == "" {
		t.Fatal("expected statusBarError to surface invalid model notice on workbench")
	}
}

func TestModelSettingsMasterDetailFriendlyNotFoundAndNoDuplicateLabel(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Providers = []store.ProviderConfig{{Name: "magpie", BaseURL: "http://127.0.0.1:3425/v1"}}
	m, f := phaseBFixture(t, cfg)
	f.providerModelsErr = map[string]error{"magpie": errors.New("Not Found")}
	m.SetConfigSubPage(ConfigSubModel)
	view := ui.NewTester(m.View, 1180, 1100)
	clickAccessByName(t, view, m.Text("providerTestDiagnostics"))
	waitPhaseB(t, func() bool {
		_, err, loading := m.providerModelsSnapshot("magpie")
		return !loading && err != nil
	})
	view.Frame()
	if !view.HasText(m.Text("modelsErrNotFound")) {
		t.Fatalf("expected friendly 404 hint %q in %q", m.Text("modelsErrNotFound"), view.Texts())
	}
	if view.HasText("Not Found") {
		t.Fatalf("raw 'Not Found' should be translated, got %q", view.Texts())
	}
	modelIDCount := 0
	for _, txt := range view.Texts() {
		if txt == m.Text("modelID") {
			modelIDCount++
		}
	}
	if modelIDCount > 1 {
		t.Fatalf("duplicate modelID labels rendered (%d): %q", modelIDCount, view.Texts())
	}
}

func TestModelSettingsProbeDetailsFoldedUntilExpanded(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Providers = []store.ProviderConfig{{Name: "magpie", Protocol: llm.ProtocolOpenAIResponses, BaseURL: "http://127.0.0.1:3425/v1"}}
	cfg.Model = "magpie/model-a"
	m, f := phaseBFixture(t, cfg)
	f.probeResults = []store.DoctorResult{
		{Provider: "magpie", Model: "model-a", Protocol: llm.ProtocolOpenAIResponses, SystemOK: true, ToolsOK: true, CacheOK: true},
		{Provider: "magpie", Model: "model-a", Protocol: llm.ProtocolAnthropic, Error: "anthropic unsupported"},
	}
	f.probeSelected = llm.ProtocolOpenAIResponses
	f.providerModels = map[string][]llm.ProviderModel{"magpie": {{ID: "model-a"}}}
	m.probeModel("magpie", "model-a")
	waitPhaseB(t, func() bool {
		results, _, _, running := m.probeSnapshot("magpie", "model-a")
		return !running && len(results) == 2
	})
	m.SetConfigSubPage(ConfigSubModel)
	view := ui.NewTester(m.View, 1180, 1100)
	clickAccessByName(t, view, m.Text("providerTestDiagnostics"))
	waitPhaseB(t, func() bool {
		models, _, loading := m.providerModelsSnapshot("magpie")
		return !loading && len(models) == 1
	})
	view.Frame()
	if !view.HasText(m.Text("probePassed")) || !view.HasText(m.Text("probeSystem")) {
		t.Fatalf("expected active protocol probe summary, got %q", view.Texts())
	}
	if view.HasText("anthropic unsupported") {
		t.Fatalf("extra failed protocol error should be folded by default: %q", view.Texts())
	}
	if err := view.Click(fmt.Sprintf(m.Text("probeShowDetails"), 1)); err != nil {
		t.Fatalf("click probe details toggle: %v", err)
	}
	view.Frame()
	if !view.HasText("anthropic unsupported") {
		t.Fatalf("expected extra protocol error after expanding details, got %q", view.Texts())
	}
}

func TestModelSettingsMainstreamTemplatesIncludeMagpieAndGemini(t *testing.T) {
	cfg := store.DefaultConfig()
	m, _ := phaseBFixture(t, cfg)
	m.SetConfigSubPage(ConfigSubModel)
	view := ui.NewTester(m.View, 1180, 1000)
	for _, label := range []string{"+ Magpie", "+ OpenAI", "+ Anthropic", "+ DeepSeek", "+ Gemini"} {
		if !view.HasText(label) {
			t.Fatalf("missing mainstream template %q in %q", label, view.Texts())
		}
	}
}

func TestProbeUnmatchedFixedProtocolShowsNotProbed(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Providers = []store.ProviderConfig{{Name: "openai", Protocol: llm.ProtocolOpenAIResponses, BaseURL: "https://api.openai.com/v1"}}
	cfg.Model = "openai/gpt-4.1"
	m, f := phaseBFixture(t, cfg)
	f.providerModels = map[string][]llm.ProviderModel{"openai": {{ID: "gpt-4.1"}}}
	m.mu.Lock()
	m.metrics = api.Metrics{
		Doctor: []store.DoctorResult{
			{Provider: "openai", Model: "openai/gpt-4.1", Protocol: llm.ProtocolOpenAIChat, SystemOK: true, ToolsOK: true, CacheOK: true},
		},
	}
	m.mu.Unlock()
	m.SetConfigSubPage(ConfigSubModel)
	view := ui.NewTester(m.View, 1180, 1100)
	clickAccessByName(t, view, m.Text("providerTestDiagnostics"))
	waitPhaseB(t, func() bool {
		_, _, loading := m.providerModelsSnapshot("openai")
		return !loading
	})
	view.Frame()
	if !view.HasText(m.Text("probeNone")) {
		t.Fatalf("expected probeNone when configured protocol has no doctor record, got %q", view.Texts())
	}
	if view.HasText(fmt.Sprintf(m.Text("probeFailed"), "")) {
		t.Fatalf("must not render empty probeFailed for unmatched protocol: %q", view.Texts())
	}
}

func TestFriendlyModelsErrorDistinguishesDaemon404FromUpstream404(t *testing.T) {
	cfg := store.DefaultConfig()
	m, _ := phaseBFixture(t, cfg)
	if got := m.friendlyModelsError(&api.Error{Status: http.StatusNotFound, Message: "Not Found"}); got != m.Text("providerStatusNotFound") {
		t.Fatalf("local daemon 404 = %q, want %q", got, m.Text("providerStatusNotFound"))
	}
	if got := m.friendlyModelsError(&api.Error{Status: http.StatusBadGateway, Message: "upstream 404 Not Found"}); got != m.Text("modelsErrNotFound") {
		t.Fatalf("upstream 502/404 = %q, want %q", got, m.Text("modelsErrNotFound"))
	}
}

func TestReposPageAuthorRolesAutoExpandedWhenCustomized(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Routes = []store.RouteConfig{{Name: "owners", Authors: []string{"OWNER"}, Action: store.RouteActionReview}}
	m, _ := phaseBFixture(t, cfg)
	m.SetActivePage(PageRepos)
	m.repoTab = reposRoutes
	view := ui.NewTester(m.View, 1180, 900)
	if !view.HasText("#1 owners") {
		t.Fatalf("rule card missing on Rules tab: %q", view.Texts())
	}
}

func TestExplicitDiscardReloadClearsProviderDraftState(t *testing.T) {
	cfg := store.DefaultConfig()
	m, _ := phaseBFixture(t, cfg)
	m.customProvOpen = true
	m.providerAddKey = "sk-draft"
	m.providerKeyEditing["openai"] = true
	m.providerKeyInputs["openai"] = "sk-edit"
	m.mu.Lock()
	m.pendingCfg = &pendingConfig{
		ConfigSnapshot: api.ConfigSnapshot{Config: cfg, Revision: "rev-2"},
		explicit:       true,
		saved:          false,
		editRev:        m.cfgEditRev,
	}
	m.mu.Unlock()
	m.syncConfigFormUI()
	if m.customProvOpen || m.providerAddKey != "" || len(m.providerKeyEditing) != 0 || len(m.providerKeyInputs) != 0 {
		t.Fatalf("expected transient provider draft state cleared on explicit discard")
	}
}
