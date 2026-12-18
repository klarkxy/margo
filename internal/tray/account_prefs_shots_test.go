package tray

import (
	"context"
	"fmt"
	"image/png"
	"os"
	"path/filepath"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/store"
)

type restartSnapshotAuthClient struct {
	*ghAuthFakeClient
	resolved string
}

func (c *restartSnapshotAuthClient) Config(ctx context.Context) (api.ConfigSnapshot, error) {
	snap, err := c.ghAuthFakeClient.Config(ctx)
	snap.ActiveGitHubUser = c.resolved
	snap.RestartRequired = true
	return snap, err
}

func TestZZShotsAccountPrefs(t *testing.T) {
	dir := os.Getenv("MARGO_SHOTS")
	if dir == "" {
		t.Skip()
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	save := func(name string, m *Model, w, h int) {
		t.Helper()
		view := ui.NewTester(m.View, w, h)
		view.Frame()
		view.Frame()
		file, err := os.Create(filepath.Join(dir, name+".png"))
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		if err := png.Encode(file, view.Image()); err != nil {
			t.Fatal(err)
		}
	}
	readyAuth := func(t *testing.T, m *Model) {
		t.Helper()
		m.ensureGitHubAuthStatus()
		waitPhaseB(t, func() bool {
			_, loaded, _, _, _, _, _ := m.gitHubAuthSnapshot()
			return loaded
		})
	}

	baseCfg := func() store.Config {
		cfg := store.DefaultConfig()
		cfg.GitHub.User = "margo-bot"
		cfg.GitHub.Accounts = []string{"margo-bot", "klarkxy"}
		return cfg
	}

	t.Run("publish-enabled", func(t *testing.T) {
		cfg := baseCfg()
		cfg.Watch.AutoPost = true
		cfg.Repos = []store.RepoConfig{
			{Name: "acme/opt-out", WatchMode: store.RepoWatchInclude, AutoPost: boolPtr(false)},
			{Name: "acme/app", WatchMode: store.RepoWatchInclude},
		}
		auth := accountPrefsAuth("margo-bot")
		auth.Accounts = []api.GitHubManagedAccount{
			{Login: "margo-bot", Source: "keyring", Active: true},
			{Login: "klarkxy", Source: "keyring", Active: false},
		}
		m := NewModel(accountPrefsClient(cfg, auth))
		openAccountPrefsPage(t, m, ConfigSubPublish)
		readyAuth(t, m)
		for _, size := range baselineSizes {
			save(fmt.Sprintf("t14-publish-enabled-%dx%d", size.w, size.h), m, size.w, size.h)
		}
	})

	t.Run("publish-repo-on", func(t *testing.T) {
		cfg := baseCfg()
		cfg.Watch.AutoPost = false
		cfg.Repos = []store.RepoConfig{
			{Name: "acme/opt-in", WatchMode: store.RepoWatchInclude, AutoPost: boolPtr(true)},
			{Name: "acme/plain", WatchMode: store.RepoWatchInclude},
		}
		m := NewModel(accountPrefsClient(cfg, accountPrefsAuth("margo-bot")))
		openAccountPrefsPage(t, m, ConfigSubPublish)
		readyAuth(t, m)
		for _, size := range baselineSizes {
			save(fmt.Sprintf("t14-publish-repo-on-%dx%d", size.w, size.h), m, size.w, size.h)
		}
	})

	t.Run("publish-stopping", func(t *testing.T) {
		cfg := baseCfg()
		cfg.Watch.AutoPost = false
		cfg.Repos = []store.RepoConfig{{Name: "acme/opt-in", WatchMode: store.RepoWatchInclude, AutoPost: boolPtr(true)}}
		m := NewModel(accountPrefsClient(cfg, accountPrefsAuth("margo-bot")))
		openAccountPrefsPage(t, m, ConfigSubPublish)
		readyAuth(t, m)
		m.mu.Lock()
		m.stopAutoPostBusy = true
		m.mu.Unlock()
		for _, size := range baselineSizes {
			save(fmt.Sprintf("t14-publish-stopping-%dx%d", size.w, size.h), m, size.w, size.h)
		}
	})

	t.Run("publish-warning", func(t *testing.T) {
		cfg := baseCfg()
		cfg.Watch.AutoPost = true
		m := NewModel(accountPrefsClient(cfg, accountPrefsAuth("margo-bot")))
		openAccountPrefsPage(t, m, ConfigSubPublish)
		readyAuth(t, m)
		m.mu.Lock()
		m.stopAutoPostErr = store.ErrConfigConflict
		m.mu.Unlock()
		for _, size := range baselineSizes {
			save(fmt.Sprintf("t14-publish-warning-%dx%d", size.w, size.h), m, size.w, size.h)
		}
	})

	t.Run("publish-legacy-pending", func(t *testing.T) {
		cfg := baseCfg()
		cfg.Watch.AutoPost = true
		f := accountPrefsClient(cfg, api.GitHubAuthStatus{})
		f.authErr = &api.Error{Status: 404, Message: "not found"}
		m := NewModel(f)
		openAccountPrefsPage(t, m, ConfigSubPublish)
		m.mu.Lock()
		m.status.APIVersion = 1
		m.mu.Unlock()
		m.cfgForm.WatchAutoPost = false
		m.stageConfigEdit()
		readyAuth(t, m)
		for _, size := range baselineSizes {
			save(fmt.Sprintf("t14-publish-legacy-%dx%d", size.w, size.h), m, size.w, size.h)
		}
	})

	t.Run("publish-unknown", func(t *testing.T) {
		cfg := baseCfg()
		cfg.Watch.AutoPost = true
		f := accountPrefsClient(cfg, accountPrefsAuth("margo-bot"))
		f.fakeClient.effective = api.EffectiveConfig{UnknownKeys: []store.UnknownKey{{Path: "watxh.auto_post", Suggestion: "watch.auto_post"}}}
		m := NewModel(f)
		openAccountPrefsPage(t, m, ConfigSubPublish)
		readyAuth(t, m)
		for _, size := range baselineSizes {
			save(fmt.Sprintf("t14-publish-unknown-%dx%d", size.w, size.h), m, size.w, size.h)
		}
	})

	t.Run("publish-restart", func(t *testing.T) {
		cfg := baseCfg()
		cfg.GitHub.User = "new-bot"
		cfg.GitHub.Accounts = []string{"new-bot", "old-bot"}
		auth := accountPrefsAuth("old-bot")
		auth.RestartRequired = true
		auth.ActiveUser = "old-bot"
		auth.ConfiguredUser = "new-bot"
		auth.Accounts = []api.GitHubManagedAccount{
			{Login: "old-bot", Source: "keyring", Active: true},
			{Login: "new-bot", Source: "keyring", Active: false},
		}
		client := &restartSnapshotAuthClient{ghAuthFakeClient: accountPrefsClient(cfg, auth), resolved: "old-bot"}
		m := NewModel(client)
		openAccountPrefsPage(t, m, ConfigSubPublish)
		readyAuth(t, m)
		for _, size := range baselineSizes {
			save(fmt.Sprintf("t14-publish-restart-%dx%d", size.w, size.h), m, size.w, size.h)
		}
	})

	t.Run("general-prefs", func(t *testing.T) {
		cfg := baseCfg()
		f := accountPrefsClient(cfg, accountPrefsAuth("margo-bot"))
		f.fakeClient.effective = api.EffectiveConfig{UnknownKeys: []store.UnknownKey{{Path: "watxh.auto_post", Suggestion: "watch.auto_post"}}}
		m := NewModel(f)
		openAccountPrefsPage(t, m, ConfigSubUI)
		readyAuth(t, m)
		for _, size := range baselineSizes {
			save(fmt.Sprintf("t14-general-%dx%d", size.w, size.h), m, size.w, size.h)
		}
	})
}
