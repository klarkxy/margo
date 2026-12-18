package tray

import (
	"context"
	"fmt"
	"image/png"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func TestDiscoveryT10Shots(t *testing.T) {
	dir := os.Getenv("MARGO_SHOTS")
	if dir == "" {
		t.Skip()
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	render := func(m *Model, name string, w, h int) {
		t.Helper()
		_ = ui.Render(m.View, w, h, 1)
		time.Sleep(90 * time.Millisecond)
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
	newModel := func(cfg store.Config, inv *api.WatchInventory) (*Model, *fakeClient) {
		t.Helper()
		f := &fakeClient{status: api.Status{Language: "zh", Version: "dev", APIVersion: api.APIVersion, FormatVersion: state.FormatVersion}, cfg: cfg, hasCfg: true, inventory: inv, githubLogin: "reviewer[bot]"}
		m := NewModel(f)
		m.SetWindowVisible(true)
		m.SetActivePage(PageRepos)
		if _, err := m.Refresh(context.Background()); err != nil {
			t.Fatal(err)
		}
		m.syncConfigFormUI()
		return m, f
	}

	scopeCfg := store.DefaultConfig()
	scopeCfg.Watch.Owners = []string{"klarkxy", "acme"}
	scopeCfg.Watch.Who = "requested"
	scopeCfg.Repos = []store.RepoConfig{{Name: "klarkxy/margo", WatchMode: store.RepoWatchInclude, Model: "magpie/klarkxy/deepseek-v4.1-flash", Effort: "high"}}
	scope, _ := newModel(scopeCfg, discoveryF58(false))
	scope.repoTab, scope.advRepoRulesOpen = reposScope, true
	render(scope, "t10-scope-1180x760", 1180, 760)
	render(scope, "t10-scope-480x750", 480, 750)
	render(scope, "t10-scope-360x550", 360, 550)

	emptyCfg := scopeCfg
	emptyCfg.Watch.Authors = []string{}
	empty, _ := newModel(emptyCfg, discoveryF58(false))
	empty.repoTab = reposScope
	render(empty, "t10-scope-roles-empty-480x750", 480, 750)

	pickerCfg := store.DefaultConfig()
	pickerCfg.Watch.Owners = []string{"klarkxy"}
	pickerCfg.Watch.Who = "all"
	pickerCfg.Repos = []store.RepoConfig{{
		Name: "klarkxy/source", WatchMode: store.RepoWatchExclude, Model: "source-model", Effort: "high",
		Intensity: store.IntensityHeavy, Plan: "groups", Language: "ja", Timeout: "20m", IdleTimeout: "2m",
		TokensPerDay: 500_000, MaxLines: 12, AutoPost: boolPtr(true),
	}}
	invalidPicker, _ := newModel(pickerCfg, discoveryF58(false))
	invalidPicker.openRepositoryPicker()
	invalidPicker.cfgForm.NewRepoName = "not a repository"
	invalidPicker.cfgForm.NewRepoMode = 1
	render(invalidPicker, "t10-picker-invalid-480x750", 480, 750)

	copyPicker, _ := newModel(pickerCfg, discoveryF58(false))
	copyPicker.openRepositoryPicker()
	copyPicker.cfgForm.NewRepoName = "https://github.com/klarkxy/new-repo"
	copyPicker.cfgForm.NewRepoMode = 1
	copyPicker.repoCopyOpen = true
	render(copyPicker, "t10-picker-copy-480x750", 480, 750)

	conflictCfg := store.DefaultConfig()
	conflictCfg.Watch.Owners = []string{"klarkxy"}
	conflictCfg.Repos = []store.RepoConfig{
		{Name: "klarkxy/margo", Model: "model-a", Effort: "high", Intensity: store.IntensityLight, Language: "zh", AutoPost: boolPtr(true), WatchMode: store.RepoWatchInclude},
		{Name: "Klarkxy/Margo", Model: "model-b", Effort: "low", Intensity: store.IntensityHeavy, Language: "en", AutoPost: boolPtr(false), WatchMode: store.RepoWatchExclude},
	}
	conflict, _ := newModel(conflictCfg, discoveryF58(false))
	conflict.mu.Lock()
	conflict.cfgBase = conflictCfg
	conflict.cfgForm = newConfigForm(conflictCfg)
	conflict.mu.Unlock()
	conflict.repoTab = reposList
	conflict.repoQuery = "klarkxy/margo"
	conflict.SetExpanded("inventory:klarkxy/margo", true)
	render(conflict, "t10-conflict-1180x760", 1180, 760)
	render(conflict, "t10-conflict-480x750", 480, 750)
	choice := conflict.repositoryChoices("klarkxy/margo")
	choice.Name, choice.Mode, choice.Model, choice.Effort, choice.Intensity, choice.Language, choice.AutoPost = 2, 2, 2, 2, 2, 2, 2
	conflict.resolveRepoConflict([]int{0, 1}, *choice)
	conflict.repoQuery = "klarkxy/margo"
	render(conflict, "t10-conflict-resolved-480x750", 480, 750)

	localCfg := store.DefaultConfig()
	localCfg.Watch.Owners = []string{"klarkxy"}
	localCfg.Repos = []store.RepoConfig{
		{Name: "D:/legacy/app", Model: "old", WatchMode: store.RepoWatchInclude},
		{Name: "d:/legacy/app", Model: "new", WatchMode: store.RepoWatchExclude},
	}
	local, _ := newModel(localCfg, nil)
	local.mu.Lock()
	local.cfgBase = localCfg
	local.cfgForm = newConfigForm(localCfg)
	local.mu.Unlock()
	local.repoTab = reposList
	render(local, "t10-conflict-local-path-480x750", 480, 750)

	confirmCfg := store.DefaultConfig()
	confirmCfg.Watch.AutoPost = true
	confirmCfg.Watch.Who = "all"
	confirmCfg.Watch.Owners = []string{"klarkxy"}
	confirmCfg.Repos = []store.RepoConfig{{Name: "klarkxy/margo", WatchMode: store.RepoWatchInclude}}
	confirm, confirmF := newModel(confirmCfg, discoveryF58(false))
	confirmF.preview = api.WatchPreview{Added: []string{"new-org/app"}, UnknownOwners: []string{"new-org"}, RequiresConfirmation: true}
	confirm.cfgForm.WatchOwners = "klarkxy,new-org"
	confirm.stageConfigEdit()
	confirm.saveForm()
	waitPhaseB(t, func() bool { return confirm.autoPostState().done })
	render(confirm, "t10-confirm-480x750", 480, 750)
	render(confirm, "t10-confirm-360x550", 360, 550)

	remove, _ := newModel(scopeCfg, discoveryF58(false))
	repo := store.CloneRepoConfig(remove.cfgForm.Repos[0])
	remove.removeRepo = &repo
	render(remove, "t10-remove-480x750", 480, 750)
	_ = fmt.Sprint(confirm.autoPostState().scope)
}
