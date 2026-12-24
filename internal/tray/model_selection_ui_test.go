package tray

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/store"
)

type blockingProbeClient struct {
	*fakeClient
	mu      sync.Mutex
	calls   int
	started chan struct{}
	release chan struct{}
}

func (c *blockingProbeClient) ProbeProvider(_ context.Context, name, model string) ([]store.DoctorResult, string, error) {
	c.mu.Lock()
	c.calls++
	c.mu.Unlock()
	select {
	case c.started <- struct{}{}:
	default:
	}
	<-c.release
	return []store.DoctorResult{{
		Provider: name, Model: model, Protocol: llm.ProtocolOpenAIResponses,
		SystemOK: true, ToolsOK: true, CacheOK: true,
	}}, llm.ProtocolOpenAIResponses, nil
}

func (c *blockingProbeClient) probeCallCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

type blockingModelsClient struct {
	*fakeClient
	blockName string
	started   chan struct{}
	release   chan struct{}
}

func (c *blockingModelsClient) ProviderModels(_ context.Context, name string, refresh bool) ([]llm.ProviderModel, error) {
	if name == c.blockName {
		select {
		case c.started <- struct{}{}:
		default:
		}
		<-c.release
	}
	return c.fakeClient.ProviderModels(context.Background(), name, refresh)
}

func waitModelReady(t *testing.T, m *Model, view *ui.Tester, providers ...string) {
	t.Helper()
	waitPhaseB(t, func() bool {
		if view != nil {
			view.Frame()
		}
		if !m.providerStatusReady() {
			return false
		}
		for _, name := range providers {
			_, _, loading := m.providerModelsSnapshot(name)
			if loading {
				return false
			}
		}
		return true
	})
}

func chooseModelSource(t *testing.T, view *ui.Tester, label, value string) {
	t.Helper()
	for _, info := range view.AccessAll() {
		if info.Role == ui.RolePopUpButton && info.Name == label && info.Focusable {
			view.ClickAt(info.Bounds.X+info.Bounds.W/2, info.Bounds.Y+info.Bounds.H/2)
			view.Frame()
			if err := view.Click(value); err != nil {
				t.Fatalf("select %q option %q: %v; texts=%q", label, value, err, view.Texts())
			}
			view.Frame()
			return
		}
	}
	t.Fatalf("missing select %q: %q", label, view.Texts())
}

func modelTextCount(view *ui.Tester, value string) int {
	count := 0
	for _, text := range view.Texts() {
		if text == value {
			count++
		}
	}
	for _, info := range view.AccessAll() {
		if info.Value == value {
			count++
		}
	}
	return count
}

func newModelsModel(t *testing.T, cfg store.Config, f *fakeClient) (*Model, *ui.Tester) {
	t.Helper()
	m := NewModel(f)
	m.SetWindowVisible(true)
	m.SetActivePage(PageConfig)
	m.SetConfigSubPage(ConfigSubModel)
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.syncConfigFormUI()
	view := ui.NewTester(m.View, 1180, 1200)
	waitModelReady(t, m, view)
	return m, view
}

func TestUIModelsSingleEditor(t *testing.T) {
	t.Run("first entry shows default model and selects a slash model once", func(t *testing.T) {
		cfg := store.DefaultConfig()
		cfg.Language = "en"
		cfg.Providers = []store.ProviderConfig{
			{Name: "alpha", Protocol: llm.ProtocolOpenAIChat, BaseURL: "https://alpha.example/v1"},
			{Name: "beta", Protocol: llm.ProtocolOpenAIChat, BaseURL: "https://beta.example/v1"},
		}
		cfg.Model = "alpha/alpha-1"
		f := &fakeClient{
			status: api.Status{Language: "en", APIVersion: api.APIVersion},
			cfg:    cfg, hasCfg: true,
			providerStatuses: []api.ProviderStatus{
				{Name: "alpha", Protocol: llm.ProtocolOpenAIChat, BaseURL: "https://alpha.example/v1", KeySource: "keyring"},
				{Name: "beta", Protocol: llm.ProtocolOpenAIChat, BaseURL: "https://beta.example/v1", KeySource: "keyring"},
			},
			providerModels: map[string][]llm.ProviderModel{
				"alpha": {{ID: "alpha-1", ContextWindow: 131072}, {ID: "team/model-v1"}},
				"beta":  {{ID: "beta-1"}},
			},
		}
		m, view := newModelsModel(t, cfg, f)
		waitModelReady(t, m, view, "alpha")
		if m.modelTab != modelsDefault {
			t.Fatalf("first model destination tab = %d, want default", m.modelTab)
		}
		view.Frame()
		if !view.HasText(m.Text("defaultModelSec")) {
			t.Fatalf("default model page missing: %q", view.Texts())
		}
		if _, ok := fieldAccess(view, "model-id"); ok {
			t.Fatal("default editor should start folded")
		}
		clickAccessByName(t, view, m.Text("modelChangeDefault"))
		waitModelReady(t, m, view, "alpha")
		field, ok := fieldAccess(view, "model-id")
		if !ok || field.Value != "alpha-1" {
			t.Fatalf("single model input = %+v, want alpha-1", field)
		}
		if got := modelTextCount(view, "alpha-1"); got != 1 {
			t.Fatalf("unedited model ID appeared %d times, want 1: %q", got, view.Texts())
		}
		if view.HasText("team/model-v1") {
			t.Fatalf("unedited candidates should stay folded: %q", view.Texts())
		}

		clickTestFieldPlaceholder(t, view, "model-id")
		view.Key(ui.Cmd, ui.KeyA)
		view.Type("team/model-v1")
		view.Frame()
		if m.cfgForm.Model != "alpha/alpha-1" || m.cfgDirty {
			t.Fatalf("typing a filter changed the draft: model=%q dirty=%v", m.cfgForm.Model, m.cfgDirty)
		}
		if err := view.Click(m.Text("providerSetDefaultModel")); err != nil {
			t.Fatalf("confirm manual model: %v; texts=%q", err, view.Texts())
		}
		view.Frame()
		if m.cfgForm.Model != "alpha/team/model-v1" {
			t.Fatalf("manual slash model = %q, want alpha/team/model-v1", m.cfgForm.Model)
		}
		if f.cfgSnapshot().Model != "alpha/alpha-1" {
			t.Fatal("model changed before Apply")
		}
		clickConfigApply(t, m, view)
		waitPhaseB(t, func() bool { return f.cfgSnapshot().Model == "alpha/team/model-v1" })

		// The model destination remembers the tab after the first entry.
		if err := view.Click(m.Text("cfgProvSec")); err != nil {
			t.Fatalf("open provider tab: %v", err)
		}
		view.Frame()
		if m.modelTab != modelsProviders {
			t.Fatalf("provider tab = %d, want modelsProviders", m.modelTab)
		}
		m.navigate(navReviews)
		m.navigate(navModels)
		if m.modelTab != modelsProviders {
			t.Fatalf("remembered model tab = %d, want modelsProviders", m.modelTab)
		}
		m.setModelSection(modelsPools)
		m.JumpToModelSettings()
		if m.modelTab != modelsProviders {
			t.Fatalf("JumpToModelSettings tab = %d, want modelsProviders", m.modelTab)
		}
	})

	t.Run("source switch keeps the default, clears unconfirmed text, Esc restores", func(t *testing.T) {
		cfg := store.DefaultConfig()
		cfg.Language = "en"
		cfg.Providers = []store.ProviderConfig{
			{Name: "alpha", Protocol: llm.ProtocolOpenAIChat, BaseURL: "https://alpha.example/v1"},
			{Name: "beta", Protocol: llm.ProtocolOpenAIChat, BaseURL: "https://beta.example/v1"},
		}
		cfg.Model = "alpha/alpha-1"
		f := &fakeClient{
			status: api.Status{Language: "en", APIVersion: api.APIVersion},
			cfg:    cfg, hasCfg: true,
			providerStatuses: []api.ProviderStatus{
				{Name: "alpha", Protocol: llm.ProtocolOpenAIChat, BaseURL: "https://alpha.example/v1", KeySource: "keyring"},
				{Name: "beta", Protocol: llm.ProtocolOpenAIChat, BaseURL: "https://beta.example/v1", KeySource: "keyring"},
			},
			providerModels: map[string][]llm.ProviderModel{
				"alpha": {{ID: "alpha-1"}, {ID: "alpha-2"}},
				"beta":  {{ID: "beta-1"}, {ID: "beta/team/x"}},
			},
		}
		m, view := newModelsModel(t, cfg, f)
		waitModelReady(t, m, view, "alpha", "beta")
		view.Frame()
		clickAccessByName(t, view, m.Text("modelChangeDefault"))

		clickTestFieldPlaceholder(t, view, "model-id")
		view.Key(ui.Cmd, ui.KeyA)
		view.Type("unconfirmed-old")
		view.Frame()
		if m.cfgForm.Model != "alpha/alpha-1" || m.cfgDirty {
			t.Fatalf("unconfirmed text changed draft: %q dirty=%v", m.cfgForm.Model, m.cfgDirty)
		}
		chooseModelSource(t, view, m.Text("modelProvider"), "beta")
		view.Frame()
		waitModelReady(t, m, view, "beta")
		view.Frame()
		if m.cfgForm.Model != "alpha/alpha-1" || m.cfgDirty {
			t.Fatalf("source switch changed default: %q dirty=%v", m.cfgForm.Model, m.cfgDirty)
		}
		if field, _ := fieldAccess(view, "model-id"); field.Value != "" {
			t.Fatalf("source switch leaked old input: %q", field.Value)
		}
		if view.HasText("unconfirmed-old") {
			t.Fatalf("unconfirmed text still rendered: %q", view.Texts())
		}
		_, betaCandidate := view.AccessByRole(ui.RoleButton, "beta-1")
		_, alphaCandidate := view.AccessByRole(ui.RoleButton, "alpha-1")
		if !betaCandidate || alphaCandidate {
			t.Fatalf("candidates should follow the new source: %q", view.Texts())
		}
		if err := view.Click("beta-1"); err != nil {
			t.Fatalf("click candidate: %v; texts=%q", err, view.Texts())
		}
		view.Frame()
		if m.cfgForm.Model != "beta/beta-1" {
			t.Fatalf("candidate choice = %q, want beta/beta-1", m.cfgForm.Model)
		}
		clickAccessByName(t, view, m.Text("modelChangeDefault"))
		clickTestFieldPlaceholder(t, view, "model-id")
		view.Key(ui.Cmd, ui.KeyA)
		view.Type("throwaway")
		view.Frame()
		if m.cfgForm.Model != "beta/beta-1" {
			t.Fatal("typing changed confirmed model before Esc")
		}
		view.Key(0, ui.KeyEscape)
		view.Frame()
		if field, _ := fieldAccess(view, "model-id"); field.Value != "beta-1" {
			t.Fatalf("Esc did not restore the committed model: %q", field.Value)
		}
		if view.HasText("throwaway") {
			t.Fatalf("Esc left the unconfirmed text: %q", view.Texts())
		}
	})

	t.Run("empty source offers a connect entry", func(t *testing.T) {
		cfg := store.DefaultConfig()
		cfg.Language = "en"
		f := &fakeClient{
			status: api.Status{Language: "en", APIVersion: api.APIVersion},
			cfg:    cfg, hasCfg: true,
		}
		m, view := newModelsModel(t, cfg, f)
		waitModelReady(t, m, view)
		if !view.HasText(m.Text("defaultModelEmptyGuide")) || !view.HasText(m.Text("modelConnectAction")) {
			t.Fatalf("empty default page missing connect entry: %q", view.Texts())
		}
		if err := view.Click(m.Text("modelConnectAction")); err != nil {
			t.Fatalf("click connect entry: %v", err)
		}
		view.Frame()
		if m.modelTab != modelsProviders {
			t.Fatalf("connect entry landed on tab %d, want providers", m.modelTab)
		}
	})

	t.Run("pool default shows pool name and manage entry", func(t *testing.T) {
		cfg := store.DefaultConfig()
		cfg.Language = "en"
		cfg.Providers = []store.ProviderConfig{{Name: "alpha", Protocol: llm.ProtocolOpenAIChat, BaseURL: "https://alpha.example/v1"}}
		cfg.Pools = map[string]store.PoolConfig{"daily": {Strategy: store.PoolStrategyFailover, Models: []string{"alpha/alpha-1"}}}
		cfg.Model = "@daily"
		f := &fakeClient{
			status: api.Status{Language: "en", APIVersion: api.APIVersion},
			cfg:    cfg, hasCfg: true,
			providerStatuses: []api.ProviderStatus{{Name: "alpha", Protocol: llm.ProtocolOpenAIChat, BaseURL: "https://alpha.example/v1", KeySource: "keyring"}},
			providerModels:   map[string][]llm.ProviderModel{"alpha": {{ID: "alpha-1"}}},
		}
		m, view := newModelsModel(t, cfg, f)
		waitModelReady(t, m, view, "alpha")
		view.Frame()
		if !view.HasText("@daily") || !view.HasText(m.Text("modelPoolManage")) {
			t.Fatalf("pool default missing name or manage entry: %q", view.Texts())
		}
		if err := view.Click(m.Text("modelPoolManage")); err != nil {
			t.Fatalf("click pool manage: %v", err)
		}
		view.Frame()
		if m.modelTab != modelsPools {
			t.Fatalf("pool manage landed on tab %d, want pools", m.modelTab)
		}
	})

	t.Run("invalid old value stays fixable and keeps inner slashes", func(t *testing.T) {
		cfg := store.DefaultConfig()
		cfg.Language = "en"
		cfg.Providers = []store.ProviderConfig{{Name: "alpha", Protocol: llm.ProtocolOpenAIChat, BaseURL: "https://alpha.example/v1"}}
		cfg.Model = "legacy/team/model-v1"
		f := &fakeClient{
			status: api.Status{Language: "en", APIVersion: api.APIVersion},
			cfg:    cfg, hasCfg: true,
			providerStatuses: []api.ProviderStatus{{Name: "alpha", Protocol: llm.ProtocolOpenAIChat, BaseURL: "https://alpha.example/v1", KeySource: "keyring"}},
			providerModels:   map[string][]llm.ProviderModel{"alpha": {{ID: "legacy/team/model-v1"}}},
		}
		m, view := newModelsModel(t, cfg, f)
		waitModelReady(t, m, view, "alpha")
		view.Frame()
		clickAccessByName(t, view, m.Text("modelChangeDefault"))
		waitModelReady(t, m, view, "alpha")
		notice := ""
		for _, text := range view.Texts() {
			if strings.Contains(text, "legacy/team/model-v1") && strings.Contains(text, "legacy") {
				notice = text
				break
			}
		}
		if notice == "" {
			t.Fatalf("invalid legacy notice missing: %q", view.Texts())
		}
		fixed := "alpha/legacy/team/model-v1"
		if err := view.Click(strings.Replace(m.Text("fixModelSelection"), "%s", fixed, 1)); err != nil {
			t.Fatalf("click fix: %v; texts=%q", err, view.Texts())
		}
		view.Frame()
		if m.cfgForm.Model != fixed {
			t.Fatalf("fixed model = %q, want %q", m.cfgForm.Model, fixed)
		}
		if field, _ := fieldAccess(view, "model-id"); field.Value != "legacy/team/model-v1" {
			t.Fatalf("fixed input model ID = %q", field.Value)
		}
	})

	t.Run("magpie auto auth folds provider connection", func(t *testing.T) {
		cfg := store.DefaultConfig()
		cfg.Language = "en"
		cfg.AllowLocalMagpie = true
		cfg.Model = "magpie/model-a"
		f := &fakeClient{
			status: api.Status{Language: "en", APIVersion: api.APIVersion},
			cfg:    cfg, hasCfg: true,
			providerStatuses: []api.ProviderStatus{{Name: "magpie", Protocol: llm.ProtocolOpenAIChat, BaseURL: "http://127.0.0.1:3425/v1", KeySource: "magpie"}},
			providerModels:   map[string][]llm.ProviderModel{"magpie": {{ID: "model-a"}}},
		}
		m, view := newModelsModel(t, cfg, f)
		waitModelReady(t, m, view, "magpie")
		view.Frame()
		clickAccessByName(t, view, m.Text("modelChangeDefault"))
		if field, _ := fieldAccess(view, "model-id"); field.Value != "model-a" {
			t.Fatalf("magpie default input = %q", field.Value)
		}
		m.JumpToModelSettings()
		view.Frame()
		waitModelReady(t, m, view, "magpie")
		view.Frame()
		if m.modelTab != modelsProviders {
			t.Fatalf("JumpToModelSettings tab = %d", m.modelTab)
		}
		if !view.HasText(m.Text("providerKeyMagpie")) {
			t.Fatalf("magpie auto-auth summary missing: %q", view.Texts())
		}
		if view.HasText(m.Text("providerAPIKey")) || view.HasText("Base URL") {
			t.Fatalf("ready connection details should stay folded: %q", view.Texts())
		}
	})

	t.Run("repeated probe is single-flight and key never renders", func(t *testing.T) {
		cfg := store.DefaultConfig()
		cfg.Language = "en"
		cfg.Providers = []store.ProviderConfig{providerTemplates[1]}
		cfg.Model = "openai/model-a"
		f := &fakeClient{
			status: api.Status{Language: "en", APIVersion: api.APIVersion},
			cfg:    cfg, hasCfg: true,
			providerStatuses: []api.ProviderStatus{{Name: "openai", Protocol: llm.ProtocolOpenAIResponses, BaseURL: cfg.Providers[0].BaseURL, KeySource: "none", APIKeyEnv: "OPENAI_API_KEY"}},
			providerModels:   map[string][]llm.ProviderModel{"openai": {{ID: "model-a"}}},
		}
		client := &blockingProbeClient{fakeClient: f, started: make(chan struct{}, 1), release: make(chan struct{})}
		m := NewModel(client)
		m.SetWindowVisible(true)
		m.SetActivePage(PageConfig)
		m.SetConfigSubPage(ConfigSubModel)
		if _, err := m.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		m.syncConfigFormUI()
		m.JumpToModelSettings()
		view := ui.NewTester(m.View, 1180, 1300)
		waitModelReady(t, m, view, "openai")
		view.Frame()
		if !view.HasText(m.Text("providerAPIKey")) {
			t.Fatalf("missing credential should auto-expand connection: %q", view.Texts())
		}
		const secret = "sk-ui-never-render"
		clickTestFieldPlaceholder(t, view, "sk-...")
		view.Type(secret)
		view.Frame()
		if strings.Contains(strings.Join(view.Texts(), " | "), secret) {
			t.Fatalf("secret appeared in Texts: %q", view.Texts())
		}
		clickAccessByName(t, view, m.Text("providerTestDiagnostics"))
		if err := view.Click(m.Text("probe")); err != nil {
			t.Fatalf("click probe: %v; texts=%q", err, view.Texts())
		}
		view.Frame()
		select {
		case <-client.started:
		case <-time.After(2 * time.Second):
			t.Fatal("probe did not start")
		}
		waitPhaseB(t, func() bool {
			_, _, _, running := m.probeSnapshot("openai", "model-a")
			return running
		})
		if err := view.Click(m.Text("probe")); err != nil {
			t.Fatalf("second probe click: %v", err)
		}
		view.Frame()
		time.Sleep(20 * time.Millisecond)
		if got := client.probeCallCount(); got != 1 {
			t.Fatalf("probe calls while running = %d, want 1", got)
		}
		close(client.release)
		waitPhaseB(t, func() bool {
			results, _, _, running := m.probeSnapshot("openai", "model-a")
			return !running && len(results) == 1
		})
		view.Frame()
		if !view.HasText(m.Text("probePassed")) {
			t.Fatalf("probe result missing: %q", view.Texts())
		}
	})

	t.Run("late model list for an old source cannot override the new source", func(t *testing.T) {
		cfg := store.DefaultConfig()
		cfg.Language = "en"
		cfg.Providers = []store.ProviderConfig{
			{Name: "alpha", Protocol: llm.ProtocolOpenAIChat, BaseURL: "https://alpha.example/v1"},
			{Name: "beta", Protocol: llm.ProtocolOpenAIChat, BaseURL: "https://beta.example/v1"},
		}
		cfg.Model = "alpha/alpha-1"
		f := &fakeClient{
			status: api.Status{Language: "en", APIVersion: api.APIVersion},
			cfg:    cfg, hasCfg: true,
			providerStatuses: []api.ProviderStatus{
				{Name: "alpha", Protocol: llm.ProtocolOpenAIChat, BaseURL: "https://alpha.example/v1", KeySource: "keyring"},
				{Name: "beta", Protocol: llm.ProtocolOpenAIChat, BaseURL: "https://beta.example/v1", KeySource: "keyring"},
			},
			providerModels: map[string][]llm.ProviderModel{
				"alpha": {{ID: "late-old-model"}},
				"beta":  {{ID: "beta-1"}},
			},
		}
		client := &blockingModelsClient{fakeClient: f, blockName: "alpha", started: make(chan struct{}, 1), release: make(chan struct{})}
		m := NewModel(client)
		m.SetWindowVisible(true)
		m.SetActivePage(PageConfig)
		m.SetConfigSubPage(ConfigSubModel)
		if _, err := m.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		m.syncConfigFormUI()
		view := ui.NewTester(m.View, 1180, 1200)
		view.Frame()
		clickAccessByName(t, view, m.Text("modelChangeDefault"))
		select {
		case <-client.started:
		case <-time.After(2 * time.Second):
			t.Fatal("alpha model load did not start")
		}
		chooseModelSource(t, view, m.Text("modelProvider"), "beta")
		view.Frame()
		waitPhaseB(t, func() bool {
			view.Frame()
			models, _, loading := m.providerModelsSnapshot("beta")
			return !loading && len(models) == 1
		})
		view.Frame()
		if !view.HasText("beta-1") {
			t.Fatalf("new source candidates missing: %q", view.Texts())
		}
		close(client.release)
		waitPhaseB(t, func() bool {
			models, _, loading := m.providerModelsSnapshot("alpha")
			return !loading && len(models) == 1
		})
		view.Frame()
		if !view.HasText("beta-1") || view.HasText("late-old-model") {
			t.Fatalf("late models from the old source overrode the new source: %q", view.Texts())
		}
	})
	t.Run("secret input clears and protocol override switches with the editor model", func(t *testing.T) {
		cfg := store.DefaultConfig()
		cfg.Language = "en"
		cfg.Providers = []store.ProviderConfig{providerTemplates[1]}
		cfg.Model = "openai/model-a"
		f := &fakeClient{
			status: api.Status{Language: "en", APIVersion: api.APIVersion},
			cfg:    cfg, hasCfg: true,
			providerStatuses: []api.ProviderStatus{{
				Name: "openai", Protocol: llm.ProtocolOpenAIResponses, BaseURL: cfg.Providers[0].BaseURL,
				KeySource: "keyring", APIKeyEnv: "OPENAI_API_KEY", EnvSet: true,
			}},
			providerModels: map[string][]llm.ProviderModel{"openai": {{ID: "model-a"}}},
		}
		m := NewModel(f)
		m.WindowControls = &WindowControls{Close: func() {}, Minimize: func() {}, ToggleMaximize: func() {}}
		m.SetWindowVisible(true)
		m.SetActivePage(PageConfig)
		m.SetConfigSubPage(ConfigSubModel)
		if _, err := m.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		m.syncConfigFormUI()
		m.JumpToModelSettings()
		view := ui.NewTester(m.View, 1180, 1300)
		waitModelReady(t, m, view, "openai")
		view.Frame()
		if view.HasText("Base URL") || view.HasText(m.Text("providerAPIKey")) {
			t.Fatalf("authenticated connection should start folded: %q", view.Texts())
		}
		if err := view.Click(m.Text("advancedToggle")); err != nil {
			t.Fatalf("expand connection: %v", err)
		}
		view.Frame()
		if !view.HasText(m.Text("providerClearKey")) {
			t.Fatalf("stored key actions missing after expanding: %q", view.Texts())
		}
		if err := view.Click(m.Text("providerChangeKey")); err != nil {
			t.Fatalf("edit key: %v", err)
		}
		view.Frame()
		const secret = "sk-temp-secret"
		clickTestFieldPlaceholder(t, view, "sk-...")
		view.Type(secret)
		view.Frame()
		if strings.Contains(strings.Join(view.Texts(), " | "), secret) {
			t.Fatalf("secret appeared in Texts: %q", view.Texts())
		}
		if err := view.Click(m.Text("cancel")); err != nil {
			t.Fatalf("cancel key edit: %v", err)
		}
		view.Frame()
		if len(m.providerKeyInputs) != 0 || m.providerKeyEditing["openai"] {
			t.Fatalf("cancel did not clear key edit state: %v %v", m.providerKeyInputs, m.providerKeyEditing)
		}
		clickProtocolChoice := func(name string) {
			t.Helper()
			var target *ui.AccessInfo
			for _, info := range view.AccessAll() {
				if info.Role == ui.RoleTab && info.Name == name {
					copy := info
					if target == nil || copy.Bounds.Y > target.Bounds.Y {
						target = &copy
					}
				}
			}
			if target == nil {
				t.Fatalf("protocol choice %q missing: %q", name, view.Texts())
			}
			view.ClickAt(target.Bounds.X+target.Bounds.W/2, target.Bounds.Y+target.Bounds.H/2)
			view.Frame()
		}
		clickAccessByName(t, view, m.Text("providerTestDiagnostics"))
		clickProtocolChoice("anthropic")
		if got := m.getModelProtocolOverride("openai/model-a", "model-a"); got != llm.ProtocolAnthropic {
			t.Fatalf("model protocol override = %q, want anthropic", got)
		}
		view.Advance(400 * time.Millisecond)
		view.Frame()
		if err := view.Click(m.Text("protocolInheritProvider")); err != nil {
			t.Fatalf("click inherit protocol: %v; texts=%q", err, view.Texts())
		}
		view.Frame()
		if got := m.getModelProtocolOverride("openai/model-a", "model-a"); got != "" {
			t.Fatalf("cleared model protocol override = %q, want empty", got)
		}
	})
}

func TestUIModelsProviderConnectionDisclosure(t *testing.T) {
	openAICfg := func() store.Config {
		cfg := store.DefaultConfig()
		cfg.Language = "en"
		cfg.Providers = []store.ProviderConfig{providerTemplates[1]}
		cfg.Model = "openai/model-a"
		return cfg
	}
	statusBody := func() api.Status { return api.Status{Language: "en", APIVersion: api.APIVersion} }
	providerClient := func(cfg store.Config, status api.ProviderStatus) *fakeClient {
		return &fakeClient{
			status: statusBody(), cfg: cfg, hasCfg: true,
			providerStatuses: []api.ProviderStatus{status},
			providerModels:   map[string][]llm.ProviderModel{"openai": {{ID: "model-a"}}},
		}
	}
	openProviderPage := func(t *testing.T, f *fakeClient) (*Model, *ui.Tester) {
		t.Helper()
		m := NewModel(f)
		m.WindowControls = &WindowControls{Close: func() {}, Minimize: func() {}, ToggleMaximize: func() {}}
		m.SetWindowVisible(true)
		m.SetActivePage(PageConfig)
		m.SetConfigSubPage(ConfigSubModel)
		if _, err := m.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		m.syncConfigFormUI()
		m.JumpToModelSettings()
		view := ui.NewTester(m.View, 1180, 1300)
		waitModelReady(t, m, view, "openai")
		view.Frame()
		return m, view
	}

	t.Run("first status load does not flash the credential form", func(t *testing.T) {
		cfg := openAICfg()
		f := &fakeClient{status: statusBody(), cfg: cfg, hasCfg: true}
		m := NewModel(f)
		m.WindowControls = &WindowControls{Close: func() {}, Minimize: func() {}, ToggleMaximize: func() {}}
		m.SetWindowVisible(true)
		m.SetActivePage(PageConfig)
		m.SetConfigSubPage(ConfigSubModel)
		m.modelTab = modelsProviders
		if _, err := m.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		m.syncConfigFormUI()
		m.mu.Lock()
		m.providerStatusLoading = true
		m.providerStatusLoaded = false
		m.providerStatusGen++
		m.mu.Unlock()
		view := ui.NewTester(m.View, 1180, 1200)
		view.Frame()
		if m.providerStatusReady() {
			t.Fatal("fixture should still be waiting for the first provider status")
		}
		if view.HasText(m.Text("providerAPIKey")) || view.HasText("Base URL") {
			t.Fatalf("loading status flashed the connection form: %q", view.Texts())
		}
		m.mu.Lock()
		m.providerStatusLoading = false
		m.providerStatusLoaded = true
		m.providerStatuses = []api.ProviderStatus{{
			Name: "openai", Protocol: llm.ProtocolOpenAIResponses, BaseURL: cfg.Providers[0].BaseURL,
			KeySource: "none", APIKeyEnv: "OPENAI_API_KEY",
		}}
		m.providerStatusGen++
		m.mu.Unlock()
		view.Frame()
		if !view.HasText(m.Text("providerAPIKey")) {
			t.Fatalf("missing credential did not expand after status loaded: %q", view.Texts())
		}
		if _, ok := view.AccessByRole(ui.RoleDisclosure, m.Text("advancedToggle")); ok {
			t.Fatal("error expansion must not show a collapse toggle")
		}
	})

	t.Run("ready connection expands and collapses through the toggle", func(t *testing.T) {
		cfg := openAICfg()
		status := api.ProviderStatus{
			Name: "openai", Protocol: llm.ProtocolOpenAIResponses, BaseURL: cfg.Providers[0].BaseURL,
			KeySource: "keyring", APIKeyEnv: "OPENAI_API_KEY", EnvSet: true,
		}
		m, view := openProviderPage(t, providerClient(cfg, status))
		if view.HasText(m.Text("providerClearKey")) || view.HasText("Base URL") {
			t.Fatalf("ready connection should start folded: %q", view.Texts())
		}
		button, ok := view.AccessByRole(ui.RoleDisclosure, m.Text("advancedToggle"))
		if !ok || button.Expanded {
			t.Fatalf("collapsed toggle state = %+v ok=%v", button, ok)
		}
		if err := view.Click(m.Text("advancedToggle")); err != nil {
			t.Fatalf("expand connection: %v", err)
		}
		view.Frame()
		button, ok = view.AccessByRole(ui.RoleDisclosure, m.Text("advancedToggle"))
		if !ok || !button.Expanded || !view.HasText(m.Text("providerClearKey")) {
			t.Fatalf("expanded connection missing details or state: %+v ok=%v texts=%q", button, ok, view.Texts())
		}
		if err := view.Click(m.Text("advancedToggle")); err != nil {
			t.Fatalf("collapse connection: %v", err)
		}
		view.Frame()
		button, ok = view.AccessByRole(ui.RoleDisclosure, m.Text("advancedToggle"))
		if !ok || button.Expanded || view.HasText(m.Text("providerClearKey")) || m.providerDetailAdvanced {
			t.Fatalf("connection did not collapse: %+v ok=%v advanced=%v texts=%q", button, ok, m.providerDetailAdvanced, view.Texts())
		}
	})

	t.Run("key edit cancel unlocks collapse and missing key has no toggle", func(t *testing.T) {
		cfg := openAICfg()
		status := api.ProviderStatus{
			Name: "openai", Protocol: llm.ProtocolOpenAIResponses, BaseURL: cfg.Providers[0].BaseURL,
			KeySource: "keyring", APIKeyEnv: "OPENAI_API_KEY", EnvSet: true,
		}
		m, view := openProviderPage(t, providerClient(cfg, status))
		if err := view.Click(m.Text("advancedToggle")); err != nil {
			t.Fatalf("expand connection: %v", err)
		}
		view.Frame()
		if err := view.Click(m.Text("providerChangeKey")); err != nil {
			t.Fatalf("start key edit: %v", err)
		}
		view.Frame()
		if _, ok := view.AccessByRole(ui.RoleDisclosure, m.Text("advancedToggle")); ok {
			t.Fatal("key edit error must hide the collapse toggle")
		}
		if err := view.Click(m.Text("cancel")); err != nil {
			t.Fatalf("cancel key edit: %v", err)
		}
		view.Frame()
		button, ok := view.AccessByRole(ui.RoleDisclosure, m.Text("advancedToggle"))
		if !ok || !button.Expanded {
			t.Fatalf("cancel should restore the ready toggle: %+v ok=%v", button, ok)
		}
		if err := view.Click(m.Text("advancedToggle")); err != nil {
			t.Fatalf("collapse after cancel: %v", err)
		}
		view.Frame()
		button, ok = view.AccessByRole(ui.RoleDisclosure, m.Text("advancedToggle"))
		if !ok || button.Expanded || view.HasText(m.Text("providerClearKey")) || m.providerDetailAdvanced {
			t.Fatalf("connection stayed locked open after cancel: %+v ok=%v advanced=%v", button, ok, m.providerDetailAdvanced)
		}

		missing := status
		missing.KeySource, missing.EnvSet = "none", false
		missingModel, missingView := openProviderPage(t, providerClient(openAICfg(), missing))
		if !missingView.HasText(missingModel.Text("providerAPIKey")) {
			t.Fatalf("missing key should auto-expand: %q", missingView.Texts())
		}
		if _, ok := missingView.AccessByRole(ui.RoleDisclosure, missingModel.Text("advancedToggle")); ok {
			t.Fatal("missing key state must not expose a collapse toggle")
		}
	})

	t.Run("persisted invalid Base URL error expands the editor", func(t *testing.T) {
		cfg := openAICfg()
		status := api.ProviderStatus{
			Name: "openai", Protocol: llm.ProtocolOpenAIResponses, BaseURL: cfg.Providers[0].BaseURL,
			KeySource: "env", APIKeyEnv: "OPENAI_API_KEY", EnvSet: true,
		}
		m, view := openProviderPage(t, providerClient(cfg, status))
		if view.HasText("Base URL") {
			t.Fatalf("ready provider should start folded: %q", view.Texts())
		}
		m.recordConfigApplyError(fieldConfigError("provider.url.openai", errors.New("invalid base_url: missing host")), m.cfgDraftRev)
		view.Frame()
		if !view.HasText("Base URL") || !view.HasText("invalid base_url: missing host") {
			t.Fatalf("persisted Base URL error stayed folded: %q", view.Texts())
		}
		if _, ok := view.AccessByRole(ui.RoleDisclosure, m.Text("advancedToggle")); ok {
			t.Fatal("field error expansion must not expose a collapse toggle")
		}
	})
}

func TestUIModelsEditorResetsOnConfigLifecycle(t *testing.T) {
	t.Run("discard changes resets unconfirmed editor input", func(t *testing.T) {
		cfg := store.DefaultConfig()
		cfg.Language = "en"
		cfg.Providers = []store.ProviderConfig{
			{Name: "alpha", Protocol: llm.ProtocolOpenAIChat, BaseURL: "https://alpha.example/v1"},
			{Name: "beta", Protocol: llm.ProtocolOpenAIChat, BaseURL: "https://beta.example/v1"},
		}
		cfg.Model = "alpha/alpha-1"
		f := &fakeClient{
			status: api.Status{Language: "en", APIVersion: api.APIVersion},
			cfg:    cfg, hasCfg: true,
			providerStatuses: []api.ProviderStatus{
				{Name: "alpha", Protocol: llm.ProtocolOpenAIChat, BaseURL: "https://alpha.example/v1", KeySource: "keyring"},
				{Name: "beta", Protocol: llm.ProtocolOpenAIChat, BaseURL: "https://beta.example/v1", KeySource: "keyring"},
			},
			providerModels: map[string][]llm.ProviderModel{
				"alpha": {{ID: "alpha-1"}},
				"beta":  {{ID: "beta-1"}},
			},
		}
		m, view := newModelsModel(t, cfg, f)
		waitModelReady(t, m, view, "alpha", "beta")
		view.Frame()
		clickAccessByName(t, view, m.Text("modelChangeDefault"))
		chooseModelSource(t, view, m.Text("modelProvider"), "beta")
		view.Frame()
		waitModelReady(t, m, view, "beta")
		view.Frame()
		clickTestFieldPlaceholder(t, view, "model-id")
		view.Type("draft-filter")
		view.Frame()
		if field, _ := fieldAccess(view, "model-id"); field.Value != "draft-filter" {
			t.Fatalf("fixture input = %q", field.Value)
		}
		m.cfgForm.Concurrency = "3"
		m.stageConfigEdit()
		view.Frame()
		genBefore := m.modelEditorGen
		if err := view.Click(m.Text("cfgDiscardReload")); err != nil {
			t.Fatalf("click discard changes: %v", err)
		}
		view.Frame()
		if !m.confirmReload {
			t.Fatal("discard confirmation did not open")
		}
		if err := view.Click(m.Text("cfgReloadDiscard")); err != nil {
			t.Fatalf("confirm discard reload: %v", err)
		}
		waitPhaseB(t, func() bool {
			view.Frame()
			return m.modelEditorGen > genBefore && !m.cfgDirty && !m.confirmReload
		})
		view.Frame()
		if field, _ := fieldAccess(view, "model-id"); field.Value != "alpha-1" {
			t.Fatalf("discard left unconfirmed input: %q", field.Value)
		}
		if view.HasText("draft-filter") {
			t.Fatalf("discard kept unconfirmed text: %q", view.Texts())
		}
		if m.cfgForm.Model != "alpha/alpha-1" || m.modelEditors[modelsDefaultEditorTarget].source != "alpha" {
			t.Fatalf("discard did not restore the committed source/model: %q %+v", m.cfgForm.Model, m.modelEditors[modelsDefaultEditorTarget])
		}
	})

	t.Run("same-tab JumpToModelSettings resets provider editor text", func(t *testing.T) {
		cfg := store.DefaultConfig()
		cfg.Language = "en"
		cfg.Providers = []store.ProviderConfig{providerTemplates[1]}
		cfg.Model = "openai/model-a"
		f := &fakeClient{
			status: api.Status{Language: "en", APIVersion: api.APIVersion},
			cfg:    cfg, hasCfg: true,
			providerStatuses: []api.ProviderStatus{{
				Name: "openai", Protocol: llm.ProtocolOpenAIResponses, BaseURL: cfg.Providers[0].BaseURL,
				KeySource: "keyring", APIKeyEnv: "OPENAI_API_KEY", EnvSet: true,
			}},
			providerModels: map[string][]llm.ProviderModel{"openai": {{ID: "model-a"}}},
		}
		m := NewModel(f)
		m.WindowControls = &WindowControls{Close: func() {}, Minimize: func() {}, ToggleMaximize: func() {}}
		m.SetWindowVisible(true)
		m.SetActivePage(PageConfig)
		m.SetConfigSubPage(ConfigSubModel)
		if _, err := m.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		m.syncConfigFormUI()
		m.JumpToModelSettings()
		view := ui.NewTester(m.View, 1180, 1300)
		waitModelReady(t, m, view, "openai")
		view.Frame()
		if m.modelTab != modelsProviders {
			t.Fatalf("provider tab = %d", m.modelTab)
		}
		clickAccessByName(t, view, m.Text("providerTestDiagnostics"))
		clickTestFieldPlaceholder(t, view, "model-id")
		view.Key(ui.Cmd, ui.KeyA)
		view.Type("unconfirmed-provider-model")
		view.Frame()
		if field, _ := fieldAccess(view, "model-id"); field.Value != "unconfirmed-provider-model" {
			t.Fatalf("fixture input = %q", field.Value)
		}
		m.navigate(navReviews)
		view.Frame()
		m.JumpToModelSettings()
		view.Frame()
		if field, _ := fieldAccess(view, "model-id"); field.Value != "model-a" {
			t.Fatalf("same-tab JumpToModelSettings kept unconfirmed input: %q", field.Value)
		}
		if view.HasText("unconfirmed-provider-model") {
			t.Fatalf("same-tab JumpToModelSettings leaked unconfirmed text: %q", view.Texts())
		}
	})

	t.Run("switching model tabs resets default editor text", func(t *testing.T) {
		cfg := store.DefaultConfig()
		cfg.Language = "en"
		cfg.Providers = []store.ProviderConfig{{Name: "alpha", Protocol: llm.ProtocolOpenAIChat, BaseURL: "https://alpha.example/v1"}}
		cfg.Model = "alpha/alpha-1"
		f := &fakeClient{
			status: api.Status{Language: "en", APIVersion: api.APIVersion},
			cfg:    cfg, hasCfg: true,
			providerStatuses: []api.ProviderStatus{{Name: "alpha", Protocol: llm.ProtocolOpenAIChat, BaseURL: "https://alpha.example/v1", KeySource: "keyring"}},
			providerModels:   map[string][]llm.ProviderModel{"alpha": {{ID: "alpha-1"}}},
		}
		m, view := newModelsModel(t, cfg, f)
		waitModelReady(t, m, view, "alpha")
		view.Frame()
		clickAccessByName(t, view, m.Text("modelChangeDefault"))
		clickTestFieldPlaceholder(t, view, "model-id")
		view.Key(ui.Cmd, ui.KeyA)
		view.Type("tab-draft")
		view.Frame()
		if err := view.Click(m.Text("cfgProvSec")); err != nil {
			t.Fatalf("open provider tab: %v", err)
		}
		view.Frame()
		if err := view.Click(m.Text("defaultModelSec")); err != nil {
			t.Fatalf("return to default tab: %v", err)
		}
		view.Frame()
		if field, _ := fieldAccess(view, "model-id"); field.Value != "alpha-1" {
			t.Fatalf("tab round trip kept unconfirmed input: %q", field.Value)
		}
		if view.HasText("tab-draft") {
			t.Fatalf("tab round trip leaked unconfirmed text: %q", view.Texts())
		}
	})
}

func TestUIModelsLocalMagpieInvalidCandidateFix(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Language = "en"
	cfg.AllowLocalMagpie = true
	cfg.Model = "legacy/team/model-v1"
	f := &fakeClient{
		status: api.Status{Language: "en", APIVersion: api.APIVersion},
		cfg:    cfg, hasCfg: true,
		providerStatuses: []api.ProviderStatus{{
			Name: "magpie", Protocol: llm.ProtocolOpenAIResponses, BaseURL: "http://127.0.0.1:3425/v1", KeySource: "magpie",
		}},
		providerModels: map[string][]llm.ProviderModel{"magpie": {{ID: "legacy/team/model-v1"}}},
	}
	m, view := newModelsModel(t, cfg, f)
	waitModelReady(t, m, view, "magpie")
	view.Frame()
	clickAccessByName(t, view, m.Text("modelChangeDefault"))
	waitModelReady(t, m, view, "magpie")
	fixed := "magpie/legacy/team/model-v1"
	label := strings.Replace(m.Text("fixModelSelection"), "%s", fixed, 1)
	if err := view.Click(label); err != nil {
		t.Fatalf("click local magpie fix %q: %v; texts=%q", label, err, view.Texts())
	}
	view.Frame()
	if m.cfgForm.Model != fixed {
		t.Fatalf("local magpie fix = %q, want %q", m.cfgForm.Model, fixed)
	}
}
