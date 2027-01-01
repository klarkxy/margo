package tray

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/store"
)

func TestWorkbenchShotsModelPicker(t *testing.T) {
	dir := os.Getenv("MARGO_WORKBENCH_SHOTS")
	if dir == "" {
		t.Skip("set MARGO_WORKBENCH_SHOTS to render model settings")
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	for _, dark := range []bool{false, true} {
		theme := "light"
		if dark {
			theme = "dark"
		}
		for _, lang := range []string{"zh", "en", "ja"} {
			t.Run(lang+"-"+theme, func(t *testing.T) {
				f := modelTestClient()
				f.config.Config.Providers = append(f.config.Config.Providers, store.ProviderConfig{Name: "second", BaseURL: "https://second.example.org/v1"})
				f.config.Config.Models = map[string]store.ModelSettings{"gateway/alpha": {ContextWindow: 128037, MaxOutput: 8193, MaxPRConcurrency: 8, MaxConcurrency: 32}}
				a := newTestApp(f)
				a.drain()
				t.Cleanup(a.stopAssistantStream)
				a.jumpSettings("models")
				a.mu.Lock()
				a.lang = lang
				a.mu.Unlock()
				a.models.catalog = map[string][]llm.ProviderModel{
					"gateway": {{ID: "alpha"}, {ID: "org/beta"}},
					"second":  {{ID: "alpha"}},
				}
				w, h := float32(800), float32(560)
				if lang == "zh" {
					w, h = 1164, 800
				}
				tt := openTester(t, a.View, w, h, ui.TesterOptions{Dark: dark})
				shot := func(name string) {
					syncFrame(a, tt)
					writePNG(t, filepath.Join(dir, "models-"+lang+"-"+name+"-"+theme+".png"), tt)
				}
				settleFrames(tt)
				if lang == "zh" {
					shot("overview")
					a.jumpSettings("defaultModel")
					syncFrame(a, tt)
					settleFrames(tt)
					click(t, tt, a.T("field.model"))
					shot("picker")
					tt.Key(0, ui.KeyEscape)
					tt.Frame()
					a.models.provider = providerForm{prefer: true, name: "second", index: 1, rev: a.cfg.revision}
					shot("prefer")
					click(t, tt, a.T("common.cancel"))
					a.models.provider = providerForm{
						test: true, name: "gateway", rev: a.cfg.revision, model: "org/beta", testedModel: "org/beta",
						selected: store.ProtocolOpenAIChat,
						results:  []store.DoctorResult{{Protocol: store.ProtocolOpenAIChat, SystemOK: true, ToolsOK: true, CacheOK: true}},
					}
					shot("probe")
					click(t, tt, a.T("common.close"))
				}
				a.openSingle("gateway/alpha")
				shot("limits")
				click(t, tt, a.T("common.cancel"))
				if lang == "zh" {
					a.openPool("daily")
					a.models.member = "alpha"
					shot("pool")
				}
				if a.cfg.dirty() || f.called("save config") {
					t.Fatal("rendering model controls changed settings")
				}
			})
		}
	}
}
