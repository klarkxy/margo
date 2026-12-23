package tray

import (
	"fmt"
	"image/png"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/store"
)

func TestRepoAdvancedRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		field string
		edit  func(*store.RepoConfig)
	}{
		{"model", func(r *store.RepoConfig) { r.Model = "reviewer" }},
		{"intensity", func(r *store.RepoConfig) { r.Intensity = store.IntensityMedium }},
		{"effort", func(r *store.RepoConfig) { r.Effort = "high" }},
		{"plan", func(r *store.RepoConfig) { r.Plan = "groups" }},
		{"language", func(r *store.RepoConfig) { r.Language = "ja" }},
		{"tokens_per_day", func(r *store.RepoConfig) { r.TokensPerDay = 0 }},
		{"max_lines", func(r *store.RepoConfig) { r.MaxLines = 0 }},
		{"timeout", func(r *store.RepoConfig) { r.Timeout = "12m" }},
		{"idle_timeout", func(r *store.RepoConfig) { r.IdleTimeout = "2m" }},
		{"inline_min_severity", func(r *store.RepoConfig) { r.InlineMinSeverity = store.InlineMinSeverityInfo }},
	} {
		t.Run(tc.field, func(t *testing.T) {
			t.Cleanup(store.SetConfigDirForTest(t.TempDir()))
			t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
			cfg := store.DefaultConfig()
			cfg.Model = "default-model"
			cfg.InlineMinSeverity = store.InlineMinSeverityError
			cfg.Repos = []store.RepoConfig{{Name: "org/app", WatchMode: store.RepoWatchInclude, Watch: true, TokensPerDay: 321, MaxLines: 456}, {Name: "org/other", Timeout: "90s", Language: "en", WatchMode: store.RepoWatchInclude}}
			if err := store.SaveConfig(cfg); err != nil {
				t.Fatal(err)
			}
			load := func() *Model {
				m := NewModel(limitDiskClient{&fakeClient{status: api.Status{Language: "en", APIVersion: api.APIVersion}}})
				m.SetWindowVisible(true)
				if _, err := m.Refresh(t.Context()); err != nil {
					t.Fatal(err)
				}
				m.syncConfigFormUI()
				return m
			}
			m := load()
			key := "repos.org/app." + tc.field
			edit := func() { tc.edit(&m.cfgForm.Repos[0]); m.stageConfigEdit(); checkDraftFields(t, m, key) }
			edit()
			base := newConfigForm(m.cfgBase)
			change := m.configChange(key, &base)
			if change.undo == nil {
				t.Fatal("missing undo")
			}
			change.undo()
			m.stageConfigEdit()
			checkDraftFields(t, m)
			restored, err := m.cfgForm.toConfig(m.cfgBase)
			if err != nil || !reflect.DeepEqual(restored, m.cfgBase) {
				t.Fatalf("undo changed configuration: %v, %+v", err, restored.Repos)
			}
			edit()
			want := m.cfgBase
			want.Repos = append([]store.RepoConfig(nil), want.Repos...)
			tc.edit(&want.Repos[0])
			next, err := m.cfgForm.toConfig(m.cfgBase)
			if err != nil {
				t.Fatal(err)
			}
			if err := m.prepareConfigSave(next, m.cfgRevision)(t.Context()); err != nil {
				t.Fatal(err)
			}
			fresh := load()
			if !reflect.DeepEqual(fresh.cfgBase, want) {
				t.Fatalf("reloaded repos %+v, want %+v", fresh.cfgBase.Repos, want.Repos)
			}
			checkDraftFields(t, fresh)
		})
	}
}

func TestRepoAdvancedShots(t *testing.T) {
	dir := os.Getenv("MARGO_SHOTS")
	if dir == "" {
		t.Skip()
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	for _, lang := range []string{"zh", "en", "ja"} {
		for _, size := range [][2]int{{1164, 751}, {480, 750}} {
			for _, group := range []string{"current", "collapsed", "model", "resources", "inline", "error"} {
				m, _ := overviewFixture(t, lang, "current")
				w, h := size[0], size[1]
				if group != "current" {
					m.syncConfigFormUI()
					m.cfgForm.Providers = []store.ProviderConfig{{Name: "provider", BaseURL: "https://provider.example/v1"}}
					m.cfgForm.Model = "provider/team/long-context-review-model"
					m.cfgForm.LimitTokensPerDay = "2M"
					m.cfgForm.MaxLines = "850"
					m.cfgForm.Repos[0].TokensPerDay = 0
					m.stageConfigEdit()
					if group != "collapsed" {
						m.SetExpanded("repo-advanced:orbit/core:"+group, true)
					}
					m.repoDetailScroll.Y = 10000
					if group == "model" && w == 480 {
						m.repoDetailScroll.Y = 310
					}
					if group == "error" {
						m.cfgForm.RepoTokenInputs = map[string]string{"orbit/core": "5x"}
						m.stageConfigEdit()
						m.saveForm()
						if !m.hasConfigFieldError("repos.orbit/core.tokens_per_day") {
							t.Fatal("expected invalid budget")
						}
					}
				}
				img := ui.Render(m.View, w, h, 1)
				file, err := os.Create(filepath.Join(dir, fmt.Sprintf("r07-%s-%s-%dx%d.png", lang, group, w, h)))
				if err != nil {
					t.Fatal(err)
				}
				err = png.Encode(file, img)
				if closeErr := file.Close(); closeErr != nil {
					t.Fatal(closeErr)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
		}
	}
}
