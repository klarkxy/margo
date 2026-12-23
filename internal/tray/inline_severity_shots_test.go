package tray

import (
	"context"
	"image/png"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/store"
)

func TestZZShotsInlineSeverity(t *testing.T) {
	dir := os.Getenv("MARGO_SHOTS")
	if dir == "" {
		t.Skip()
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := store.DefaultConfig()
	cfg.Model = "magpie/klarkxy/deepseek-v4.1-flash"
	cfg.InlineMinSeverity = store.InlineMinSeverityWarning
	cfg.Providers = []store.ProviderConfig{{Name: "magpie", Protocol: llm.ProtocolOpenAIResponses, BaseURL: "http://127.0.0.1:3425/v1"}}
	cfg.Repos = []store.RepoConfig{{Name: "klarkxy/margo", WatchMode: store.RepoWatchInclude, InlineMinSeverity: store.InlineMinSeverityError}}
	client := &fakeClient{
		status: api.Status{Language: "zh", Version: "shot", APIVersion: api.APIVersion},
		cfg:    cfg, hasCfg: true,
		providerStatuses: []api.ProviderStatus{{Name: "magpie", Protocol: llm.ProtocolOpenAIResponses, BaseURL: "http://127.0.0.1:3425/v1", KeySource: "magpie"}},
		providerModels: map[string][]llm.ProviderModel{"magpie": {
			{ID: "klarkxy/deepseek-v4.1-flash", ContextWindow: 131072},
		}},
	}
	m := NewModel(client)
	m.SetWindowVisible(true)
	shot := func(name string, w, h int) {
		t.Helper()
		for i := 0; i < 3; i++ {
			_, _ = m.Refresh(context.Background())
			_ = ui.Render(m.View, w, h, 1)
			time.Sleep(100 * time.Millisecond)
		}
		img := ui.Render(m.View, w, h, 1)
		f, err := os.Create(filepath.Join(dir, name+".png"))
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if err := png.Encode(f, img); err != nil {
			t.Fatal(err)
		}
	}
	m.SetActivePage(PageConfig)
	m.SetConfigSubPage(ConfigSubPublish)
	shot("inline-severity-publish-zh", 1180, 1500)
	client.status.Language = "en"
	shot("inline-severity-publish-en", 1180, 1500)
	client.status.Language = "ja"
	shot("inline-severity-publish-ja", 1180, 1500)
	client.status.Language = "zh"

	m.SetActivePage(PageRepos)
	m.repoTab = reposList
	shot("inline-severity-repos", 1180, 1800)

	d := draft("inline-demo")
	d.Owner, d.Repo, d.Number, d.HeadSHA = "klarkxy", "margo", 154, "32cca84"
	d.Findings = []finding.Finding{
		{ID: "error", Kind: finding.KindBug, Severity: finding.SeverityError, Path: "internal/tray/model.go", StartLine: 983, EndLine: 991, Title: "错误级意见照常发行内评论", Inline: true},
		{ID: "warning", Kind: finding.KindBug, Severity: finding.SeverityWarning, Path: "internal/tray/view.go", StartLine: 218, EndLine: 223, Title: "警告级意见在当前单仓门槛下折叠", Inline: true},
		{ID: "info", Kind: finding.KindBug, Severity: finding.SeverityInfo, Path: "internal/tray/theme.go", StartLine: 40, EndLine: 44, Title: "info 意见默认收入折叠区块", Inline: true},
	}
	client.prs = []engine.PRView{testPRView("klarkxy/margo", 154)}
	client.prs[0].Head = d.HeadSHA
	client.drafts = []store.Draft{d}
	m.SetActivePage(PageWorkbench)
	m.Select("klarkxy/margo", 154)
	shot("inline-severity-review", 1180, 1100)
}
