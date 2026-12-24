package tray

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/store"
)

func clickOnboarding(t *testing.T, view *ui.Tester, label string) {
	t.Helper()
	if err := view.Click(label); err != nil {
		t.Fatalf("click %q: %v", label, err)
	}
	view.Frame()
}

func TestProviderOnboardingSwitchAndEditTarget(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Providers = []store.ProviderConfig{{Name: "OpenAI", BaseURL: "https://one.example"}, {Name: "openai-2", BaseURL: "https://two.example"}}
	m, f := phaseBFixture(t, cfg)
	view := ui.NewTester(m.View, 1180, 1100)
	clickOnboarding(t, view, "+ OpenAI")
	if m.cfgForm.NewProvName != "openai-3" || !view.HasText("https://api.openai.com/v1") || view.HasText("Base URL") || view.HasText(m.Text("providerProtocol")) {
		t.Fatal("expected compact template with unique name and visible destination")
	}
	const secret = "sk-synthetic"
	enterKey := func() {
		t.Helper()
		clickTestFieldPlaceholder(t, view, "sk-...")
		view.Type(secret)
		if m.providerAddKey != secret || strings.Contains(strings.Join(view.Texts(), " "), secret) {
			t.Fatal("expected a masked pending key")
		}
	}
	enterKey()
	clickOnboarding(t, view, "+ DeepSeek")
	if m.providerAddKey != "" || m.cfgForm.NewProvKeyEnv != "DEEPSEEK_API_KEY" {
		t.Fatal("template switch carried previous credentials")
	}
	enterKey()
	clickOnboarding(t, view, m.Text("advancedToggle"))
	clickTestFieldPlaceholder(t, view, "https://api.openai.com/v1")
	view.Type("x")
	if m.providerAddKey != "" || m.cfgForm.NewProvKeyEnv != "" {
		t.Fatal("edited endpoint retained credentials")
	}
	clickOnboarding(t, view, m.Text("advancedToggle"))
	if !view.HasText("Base URL") || !view.HasText(m.Text("providerProtocol")) {
		t.Fatal("custom target hid endpoint or protocol")
	}
	enterKey()
	clickOnboarding(t, view, "openai-2")
	if m.providerAddKey != "" {
		t.Fatal("provider switch kept new-provider key")
	}
	clickTestFieldPlaceholder(t, view, "sk-...")
	view.Type(secret)
	if m.providerKeyInputs["openai-2"] != secret {
		t.Fatal("did not enter existing provider key")
	}
	clickOnboarding(t, view, "OpenAI")
	if len(m.providerKeyInputs) != 0 {
		t.Fatal("provider switch retained a key")
	}
	clickTestFieldPlaceholder(t, view, "sk-...")
	view.Type(secret)
	clickTestFieldPlaceholder(t, view, "https://api.openai.com/v1")
	view.Type("x")
	if len(m.providerKeyInputs) != 0 || !view.HasText(m.Text("providerApplyTarget")) {
		t.Fatal("edits to saved URL must clear and block key entry until applied")
	}
	clickOnboarding(t, view, "+ Anthropic")
	if !view.HasText(m.Text("cfgProviderApplyFirst")) {
		t.Fatal("pending draft must block adding a provider")
	}
	m.addProviderWithOptionalKey()
	if m.providerAdding() || len(f.actionOrderSnapshot()) != 0 {
		t.Fatal("add saved a pending draft")
	}
}

func TestProviderOnboardingCredentialsAndManualModel(t *testing.T) {
	for _, tc := range []struct{ label, name, source, env string }{
		{"OpenAI", "openai", "env", "OPENAI_API_KEY"},
		{"Magpie", "magpie", "magpie", ""},
	} {
		t.Run(tc.label, func(t *testing.T) {
			m, f := phaseBFixture(t, store.DefaultConfig())
			f.providerModelsErr = map[string]error{tc.name: errors.New("Not Found")}
			view := ui.NewTester(m.View, 1180, 1100)
			clickOnboarding(t, view, "+ "+tc.label)
			if tc.source == "magpie" && view.HasText(m.Text("providerAPIKeyOptional")) {
				t.Fatal("local Magpie should not prompt for credentials")
			}
			f.mu.Lock()
			f.providerStatuses = []api.ProviderStatus{{Name: tc.name, KeySource: tc.source, BaseURL: m.cfgForm.NewProvURL, APIKeyEnv: tc.env, EnvSet: tc.env != ""}}
			f.mu.Unlock()
			clickOnboarding(t, view, m.Text("cfgAddApplyProvider"))
			waitPhaseB(t, func() bool {
				view.Frame()
				return !m.customProvOpen && m.providerStatusReady() && view.HasText(m.Text("providerAwaitingTest"))
			})
			view.Frame()
			if !slices.Equal(f.actionOrderSnapshot(), []string{"save"}) || view.HasText(m.Text("providerAPIKey")) || view.HasText(m.Text("providerStepProtocol")) {
				t.Fatal("active credential should not require input or extra writes")
			}
			cfg := f.cfgSnapshot()
			if len(cfg.Providers) != 1 || cfg.Providers[0].APIKeyEnv != tc.env || tc.source == "magpie" && !cfg.AllowLocalMagpie {
				t.Fatal("template defaults missing")
			}
			clickAccessByName(t, view, m.Text("providerChooseDefault"))
			waitPhaseB(t, func() bool {
				view.Frame()
				_, err, loading := m.providerModelsSnapshot(tc.name)
				return !loading && err != nil
			})
			clickTestFieldPlaceholder(t, view, "model-id")
			view.Type("manual-v1")
			clickOnboarding(t, view, m.Text("providerSetDefaultModel"))
			if m.cfgForm.Model != tc.name+"/manual-v1" || !m.cfgDirty || f.cfgSnapshot().Model == m.cfgForm.Model {
				t.Fatal("manual model should be staged even when listing failed")
			}
			clickAccessByName(t, view, m.Text("cfgProvSec"))
			clickAccessByName(t, view, m.Text("providerTestDiagnostics"))
			clickOnboarding(t, view, m.Text("probe"))
			waitPhaseB(t, func() bool { return slices.Equal(f.probeCallsSnapshot(), []string{tc.name + "/manual-v1"}) })
			f.mu.Lock()
			delete(f.providerModelsErr, tc.name)
			f.providerModels = map[string][]llm.ProviderModel{tc.name: {{ID: "available"}}}
			f.mu.Unlock()
			clickOnboarding(t, view, m.Text("providerFetchModels"))
			waitPhaseB(t, func() bool { models, _, _ := m.providerModelsSnapshot(tc.name); return len(models) == 1 })
		})
	}
}

type failFirstKeyClient struct {
	*fakeClient
	calls atomic.Int32
}

func (c *failFirstKeyClient) SetProviderKey(ctx context.Context, name, key string) (api.ProviderStatus, error) {
	if c.calls.Add(1) == 1 {
		return api.ProviderStatus{}, fmt.Errorf("mock keyring echoed %s", key)
	}
	return c.fakeClient.SetProviderKey(ctx, name, key)
}

func TestProviderOnboardingRetryOnlyKey(t *testing.T) {
	m, f := phaseBFixture(t, store.DefaultConfig())
	m.client = &failFirstKeyClient{fakeClient: f}
	view := ui.NewTester(m.View, 1180, 1100)
	clickOnboarding(t, view, "+ "+m.Text("customProvider"))
	if !view.HasText("Base URL") || !view.HasText(m.Text("providerProtocol")) {
		t.Fatal("custom form must show both address and protocol")
	}
	clickTestFieldPlaceholder(t, view, "openai")
	view.Type("custom-gateway")
	clickTestFieldPlaceholder(t, view, "https://api.openai.com/v1")
	view.Type("http://gateway.example")
	clickOnboarding(t, view, m.Text("cfgAddApplyProvider"))
	if m.providerAdding() || len(f.actionOrderSnapshot()) > 0 {
		t.Fatal("insecure endpoint accepted")
	}
	m.cfgForm.NewProvURL = "https://gateway.example"
	view.Frame()
	const secret = "sk-synthetic-failure"
	clickTestFieldPlaceholder(t, view, "sk-...")
	view.Type(secret)
	clickOnboarding(t, view, m.Text("cfgAddApplyProvider"))
	waitPhaseB(t, func() bool { view.Frame(); return view.HasText(m.Text("cfgKeySaveFailed")) })
	if m.customProvOpen || m.providerAddKey != "" || strings.Contains(fmt.Sprint(view.Texts(), m.ActionError(), f.cfgSnapshot()), secret) {
		t.Fatal("failed key must not linger in form or leak through recorded error/config")
	}
	clickTestFieldPlaceholder(t, view, "sk-...")
	view.Type(secret)
	clickOnboarding(t, view, m.Text("save"))
	waitPhaseB(t, func() bool { return f.providerKeySnapshot("custom-gateway") == secret })
	if !slices.Equal(f.actionOrderSnapshot(), []string{"save", "setkey:custom-gateway"}) || len(f.cfgSnapshot().Providers) != 1 {
		t.Fatal("retry must not save a second provider")
	}
}

func TestProviderOnboardingPreservesConcurrentDraft(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Providers = []store.ProviderConfig{{Name: "existing", BaseURL: "https://existing.example"}}
	m, f := phaseBFixture(t, cfg)
	m.toggleProviderTemplate(providerTemplates[1])
	m.providerAddKey = "synthetic-key"
	m.addProviderWithOptionalKey()
	waitPhaseB(t, func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.providerAddingName == "" && m.providerAddLastName == "openai"
	})
	// Save has returned but the settings UI hasn't consumed the pending snapshot.
	m.SetConfigSubPage(ConfigSubReview)
	m.cfgForm.EffortIdx = indexOfStr(effortValues, "high")
	m.stageConfigEdit()
	if name, _ := m.consumeProviderUIUpdates(); name != "" {
		t.Fatal("consumed provider before its row was available")
	}
	m.saveForm()
	if !slices.Equal(f.actionOrderSnapshot(), []string{"save", "setkey:openai"}) {
		t.Fatal("Apply raced the unsynced provider save")
	}
	view := ui.NewTester(m.View, 1180, 1100)
	view.Frame()
	expected := []store.ProviderConfig{cfg.Providers[0], providerTemplates[1]}
	if !m.cfgDirty || !slices.Equal(m.cfgForm.Providers, expected) || m.cfgForm.EffortIdx != indexOfStr(effortValues, "high") {
		t.Fatal("add must preserve the provider row and unrelated edits")
	}
	m.SetConfigSubPage(ConfigSubModel)
	view.Frame()
	if m.selectedProvider != "openai" || m.customProvOpen || m.providerAdding() || m.providerAddKey != "" {
		t.Fatal("provider did not become selectable after sync")
	}
	clickOnboarding(t, view, m.Text("cfgApplyChanges"))
	waitPhaseB(t, func() bool { return f.cfgSnapshot().Effort == "high" })
	if !slices.Equal(f.cfgSnapshot().Providers, expected) || f.providerKeySnapshot("openai") != "synthetic-key" {
		t.Fatal("applying the draft lost the new provider")
	}
}

func TestProviderOnboardingEditSavedAddress(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Providers = []store.ProviderConfig{providerTemplates[1]}
	m, f := phaseBFixture(t, cfg)
	view := ui.NewTester(m.View, 1180, 1100)
	view.Frame()
	waitPhaseB(t, m.providerStatusReady)
	view.Frame()
	if !view.HasText(m.Text("providerKeyEnvName")) {
		t.Fatal("missing credential should auto-expand the editable environment reference")
	}
	if _, ok := view.AccessByRole(ui.RoleDisclosure, m.Text("advancedToggle")); ok {
		t.Fatal("automatic error expansion must not expose a collapse toggle")
	}
	clickTestFieldPlaceholder(t, view, "https://api.openai.com/v1")
	view.Key(ui.Cmd, ui.KeyA)
	view.Type("https://gateway.example")
	view.Frame()
	if p := m.cfgForm.Providers[0]; p.APIKeyEnv != "" || p.BaseURL != "https://gateway.example" || !m.cfgDirty {
		t.Fatal("changed address must not inherit the previous environment credential")
	}
	clickTestFieldPlaceholder(t, view, "OPENAI_API_KEY")
	view.Type("TEST_GATEWAY_ENV")
	clickOnboarding(t, view, m.Text("cfgApplyChanges"))
	waitPhaseB(t, func() bool { return f.cfgSnapshot().Providers[0].APIKeyEnv == "TEST_GATEWAY_ENV" })
	if !slices.Equal(f.actionOrderSnapshot(), []string{"save"}) {
		t.Fatal("editing an environment reference must not write to the keyring")
	}
}

func TestProviderOnboardingStoredKeyAddress(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Providers = []store.ProviderConfig{providerTemplates[1]}
	m, f := phaseBFixture(t, cfg)
	f.mu.Lock()
	f.providerStatuses = []api.ProviderStatus{{Name: "openai", KeySource: "keyring"}}
	f.mu.Unlock()
	view := ui.NewTester(m.View, 1180, 1100)
	view.Frame()
	waitPhaseB(t, m.providerStatusReady)
	clickOnboarding(t, view, m.Text("advancedToggle"))
	if !view.HasText(m.Text("providerClearBeforeURL")) || !view.HasText(m.Text("providerClearKey")) || view.HasText("Base URL") {
		t.Fatal("address changes require explicit removal of the stored key")
	}
}

func TestProviderOnboardingMagpieHintFollowsKey(t *testing.T) {
	m, _ := phaseBFixture(t, store.DefaultConfig())
	view := ui.NewTester(m.View, 1180, 1100)
	clickOnboarding(t, view, "+ Magpie")
	clickOnboarding(t, view, m.Text("advancedToggle"))
	clickTestFieldPlaceholder(t, view, "sk-...")
	view.Type("synthetic")
	view.Frame()
	if view.HasText(m.Text("providerTryMagpie")) {
		t.Fatal("a supplied key overrides local Magpie auth")
	}
	clickOnboarding(t, view, "+ "+m.Text("customProvider"))
	clickTestFieldPlaceholder(t, view, "openai")
	view.Type("magpie")
	view.Frame()
	if !view.HasText(m.Text("providerTryMagpie")) {
		t.Fatal("manual Magpie provider needs the same local-auth disclosure")
	}
}

func TestProviderOnboardingVisibleProtocolOverrides(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Providers = []store.ProviderConfig{providerTemplates[1]}
	cfg.Model = "openai/current"
	cfg.Models = map[string]store.ModelSettings{
		"current":             {Protocol: llm.ProtocolOpenAIChat},
		"openai/other":        {Protocol: llm.ProtocolAnthropic},
		"elsewhere/unrelated": {Protocol: llm.ProtocolOpenAIChat},
	}
	m, _ := phaseBFixture(t, cfg)
	view := ui.NewTester(m.View, 1180, 1100)
	view.Frame()
	if m.providerDetailAdvanced || view.HasText(m.Text("providerStepProtocol")) {
		t.Fatal("provider protocol details should start folded")
	}
	clickAccessByName(t, view, m.Text("providerTestDiagnostics"))
	if !view.HasText(m.Text("providerStepProtocol")) ||
		!view.HasText(fmt.Sprintf(m.Text("modelProtocolOverride"), "current")) ||
		!view.HasText("other · "+llm.ProtocolAnthropic) || view.HasText("unrelated · "+llm.ProtocolOpenAIChat) {
		t.Fatal("diagnostics must show this provider's protocol overrides only")
	}
}
