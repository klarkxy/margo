package tray

import (
	"context"
	"fmt"
	"image/png"
	"os"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/store"
)

func TestZZShots(t *testing.T) {
	dir := os.Getenv("MARGO_SHOTS")
	if dir == "" {
		t.Skip()
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := store.DefaultConfig()
	cfg.Model = "magpie/klarkxy/deepseek-v4.1-flash"
	cfg.Providers = []store.ProviderConfig{{Name: "magpie", Protocol: llm.ProtocolOpenAIResponses, BaseURL: "http://127.0.0.1:3425/v1"}}
	cfg.Repos = []store.RepoConfig{{Name: "klarkxy/margo", WatchMode: store.RepoWatchInclude}}
	client := &fakeClient{
		status: api.Status{Language: "zh", Version: "shot", APIVersion: api.APIVersion},
		cfg:    cfg, hasCfg: true,
		providerStatuses: []api.ProviderStatus{{Name: "magpie", Protocol: llm.ProtocolOpenAIResponses, BaseURL: "http://127.0.0.1:3425/v1", KeySource: "magpie"}},
		providerModels: map[string][]llm.ProviderModel{"magpie": {
			{ID: "klarkxy/deepseek-v4.1-flash", ContextWindow: 131072},
			{ID: "qwen3-coder", ContextWindow: 262144},
		}},
		metrics: api.Metrics{Doctor: []store.DoctorResult{{Provider: "magpie", Model: "klarkxy/deepseek-v4.1-flash", Protocol: llm.ProtocolOpenAIResponses, SystemOK: true, ToolsOK: true, CacheOK: true, CheckedAt: time.Now()}}},
	}
	m := NewModel(client)
	shot := func(name string, setup func()) {
		setup()
		for i := 0; i < 3; i++ {
			_, _ = m.Refresh(context.Background())
			_ = ui.Render(m.View, 1280, 2600, 1)
			time.Sleep(100 * time.Millisecond)
		}
		img := ui.Render(m.View, 1280, 2600, 1)
		f, err := os.Create(fmt.Sprintf("%s/%s.png", dir, name))
		if err != nil {
			t.Fatal(err)
		}
		_ = png.Encode(f, img)
		_ = f.Close()
	}
	shot("1-workbench", func() { m.SetActivePage(PageWorkbench); m.SetWBMode(0) })
	shot("2-jobs", func() { m.SetWBMode(wbModeJobs) })
	shot("3-repos", func() {
		client.effective = api.EffectiveConfig{Notices: []store.ConfigNotice{
			{Field: "repos[2]", Code: store.NoticeLegacyPathOnlyRepo, Value: "D:/legacy/app"},
			{Field: "routes[0].repos[1]", Code: store.NoticeRoutePathPattern, Value: "D:/workspace/app"},
		}}
		m.SetActivePage(PageRepos)
		_, _ = m.Refresh(context.Background())
	})
	shot("4-telemetry", func() { m.SetActivePage(PageTelemetry) })
	shot("5-cfg-model", func() { m.SetActivePage(PageConfig); m.SetConfigSubPage(ConfigSubModel); m.modelTab = modelsDefault })
	shot("5b-cfg-providers", func() { m.modelTab = modelsProviders })
	shot("6-cfg-review", func() { m.SetConfigSubPage(ConfigSubReview) })
	shot("7-cfg-polling", func() { m.SetConfigSubPage(ConfigSubPolling) })
	shot("8-cfg-publish", func() { m.SetConfigSubPage(ConfigSubPublish) })
	shot("9-cfg-ui", func() { m.SetConfigSubPage(ConfigSubUI) })
	shot("10-cfg-model-invalid-fix", func() {
		client.cfg.Model = "klarkxy/deepseek-v4.1-flash"
		client.providerStatuses = []api.ProviderStatus{{Name: "magpie", Protocol: llm.ProtocolOpenAIResponses, BaseURL: "http://127.0.0.1:3425/v1", KeySource: "none"}}
		m.cfgForm.Model = client.cfg.Model
		m.providerModelRequested = map[string]bool{}
		m.providerStatusLoaded = false
		m.SetActivePage(PageConfig)
		m.SetConfigSubPage(ConfigSubModel)
		m.modelTab = modelsProviders
	})
	shot("11-cfg-provider-add-openai", func() {
		m.modelTab = modelsProviders
		m.toggleProviderTemplate(providerTemplates[1])
	})
	shot("12-repos-picker-open", func() {
		m.SetActivePage(PageRepos)
		m.modelPickerOpen["repo:klarkxy/margo"] = true
	})
	shot("13-repos-add-form", func() {
		client.inventory = discoveryF58(false)
		m.SetActivePage(PageRepos)
		m.openRepositoryPicker()
		m.cfgForm.NewRepoName = "acme/new-repo"
		m.cfgForm.NewRepoMode = 1
	})
	shot("discovery-empty-roles", func() {
		client.cfg.Watch.Authors = []string{}
		client.cfg.Watch.Owners = []string{"klarkxy", "acme"}
		m = NewModel(client)
		m.SetWindowVisible(true)
		m.SetActivePage(PageRepos)
		m.repoTab = reposScope
	})
	for _, lang := range []string{"zh", "en", "ja"} {
		shot("discovery-"+lang, func() {
			client.status.Language = lang
			client.cfg = cfg
			client.cfg.Watch.Owners = []string{"klarkxy"}
			client.cfg.Repos = nil
			client.inventory = discoveryF58(false)
			m = NewModel(client)
			m.SetWindowVisible(true)
			m.SetActivePage(PageRepos)
			m.repoQuery = "margo"
			m.SetExpanded("inventory:klarkxy/margo", true)
		})
	}
}
