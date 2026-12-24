package tray

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/store"
)

func accountPrefsClient(cfg store.Config, auth api.GitHubAuthStatus) *ghAuthFakeClient {
	return &ghAuthFakeClient{
		fakeClient: &fakeClient{
			status: api.Status{Language: "en", Version: "test", APIVersion: api.APIVersion},
			cfg:    cfg,
			hasCfg: true,
		},
		auth: auth,
	}
}

func accountPrefsAuth(login string) api.GitHubAuthStatus {
	return api.GitHubAuthStatus{
		Mode:           "dedicated",
		ConfiguredUser: login,
		ActiveUser:     login,
		VerifiedLogin:  login,
		Source:         "keyring",
		GHAvailable:    true,
		Accounts:       []api.GitHubManagedAccount{{Login: login, Source: "keyring", Active: true}},
		WebLogin:       gh.WebLoginSnapshot{State: gh.WebLoginIdle},
	}
}

func openAccountPrefsPage(t *testing.T, m *Model, sub int) {
	t.Helper()
	m.SetActivePage(PageConfig)
	m.SetConfigSubPage(sub)
	m.SetWindowVisible(true)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	m.syncConfigFormUI()
}

func countExactText(texts []string, want string) int {
	n := 0
	for _, text := range texts {
		if text == want {
			n++
		}
	}
	return n
}

func waitForAction(t *testing.T, ok func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

type stopFlowAuthClient struct {
	*ghAuthFakeClient
	saving  chan struct{}
	proceed chan struct{}
	once    sync.Once
}

func (c *stopFlowAuthClient) SaveConfig(ctx context.Context, cfg store.Config, revision string) (api.ConfigSnapshot, error) {
	c.once.Do(func() { close(c.saving) })
	<-c.proceed
	return c.ghAuthFakeClient.SaveConfig(ctx, cfg, revision)
}

type unconfirmedStopAuthClient struct {
	*ghAuthFakeClient
	reply api.ConfigSnapshot
}

func (c *unconfirmedStopAuthClient) SaveConfig(context.Context, store.Config, string) (api.ConfigSnapshot, error) {
	return c.reply, nil
}

func TestUIAccountTruthfulStop(t *testing.T) {
	t.Run("global off repo on shows scope and stop on first screen", func(t *testing.T) {
		cfg := store.DefaultConfig()
		cfg.GitHub.User = "margo-bot"
		cfg.GitHub.Accounts = []string{"margo-bot"}
		cfg.Watch.AutoPost = false
		cfg.Repos = []store.RepoConfig{
			{Name: "acme/opt-in", WatchMode: store.RepoWatchInclude, AutoPost: boolPtr(true)},
			{Name: "acme/plain", WatchMode: store.RepoWatchInclude},
		}
		f := accountPrefsClient(cfg, accountPrefsAuth("margo-bot"))
		m := NewModel(f)
		openAccountPrefsPage(t, m, ConfigSubPublish)
		m.cfgForm.Concurrency = "4"
		m.stageConfigEdit()

		view := ui.NewTester(m.View, 360, 550)
		waitTrayCondition(t, view, func() bool {
			_, loaded, _, _, legacy, _, _ := m.gitHubAuthSnapshot()
			return loaded && !legacy
		})
		view.Frame()
		identity := fmt.Sprintf(m.Text("cfgPublishIdentity"), "margo-bot")
		scope := fmt.Sprintf(m.Text("cfgAutoPostScopeRepoOn"), "acme/opt-in")
		desc := fmt.Sprintf(m.Text("cfgAutoPostDesc"), "margo-bot")
		for _, want := range []string{identity, scope, desc, m.Text("topAutoPostOn")} {
			if !view.HasText(want) {
				t.Fatalf("publish page missing %q: %q", want, view.Texts())
			}
		}
		visibleLabel(t, view, identity, 360, 550)
		visibleLabel(t, view, scope, 360, 550)
		visibleLabel(t, view, m.Text("cfgStopAutoPost"), 360, 550)
		if view.HasText(m.Text("cfgStopAutoPostLegacy")) {
			t.Fatal("service able to stop immediately showed a legacy pending-off hint")
		}
		if !m.cfgDirty || m.cfgForm.Concurrency != "4" {
			t.Fatal("viewing publish settings lost the unsaved draft")
		}
		if n := countExactText(view.Texts(), fmt.Sprintf(m.Text("cfgGitHubActive"), "margo-bot")); n != 1 {
			t.Fatalf("active account shown %d times, want once", n)
		}
		if n := countExactText(view.Texts(), m.Text("ghAuthBadgeDedicated")); n != 1 {
			t.Fatalf("credential source badge shown %d times, want once: %q", n, view.Texts())
		}
	})

	t.Run("stopping blocks duplicate submit and keeps draft", func(t *testing.T) {
		cfg := store.DefaultConfig()
		cfg.GitHub.User = "margo-bot"
		cfg.GitHub.Accounts = []string{"margo-bot"}
		cfg.Watch.AutoPost = false
		cfg.Repos = []store.RepoConfig{{Name: "acme/opt-in", WatchMode: store.RepoWatchInclude, AutoPost: boolPtr(true)}}
		f := accountPrefsClient(cfg, accountPrefsAuth("margo-bot"))
		c := &stopFlowAuthClient{ghAuthFakeClient: f, saving: make(chan struct{}), proceed: make(chan struct{})}
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(c.proceed) }) }
		defer release()
		m := NewModel(c)
		openAccountPrefsPage(t, m, ConfigSubPublish)
		m.cfgForm.Concurrency = "4"
		m.stageConfigEdit()

		view := ui.NewTester(m.View, 1180, 760)
		waitTrayCondition(t, view, func() bool {
			_, loaded, _, _, legacy, _, _ := m.gitHubAuthSnapshot()
			return loaded && !legacy
		})
		if err := view.Click(m.Text("cfgStopAutoPost")); err != nil {
			t.Fatal(err)
		}
		select {
		case <-c.saving:
		case <-time.After(2 * time.Second):
			t.Fatal("stop save never started")
		}
		view.Frame()
		if !view.HasText(m.Text("topAutoPostOn")) || !view.HasText(m.Text("cfgAutoPostSaving")) {
			t.Fatalf("stopping state lost warning or progress: %q", view.Texts())
		}
		if m.prepareStopAutoPost() != nil {
			t.Fatal("stop allowed a duplicate submission while pending")
		}
		if a, ok := view.AccessByRole(ui.RoleButton, m.Text("cfgStopAutoPost")); ok && !a.Disabled {
			t.Fatal("stop button stayed enabled while the stop was in flight")
		}
		if !m.cfgDirty || m.cfgForm.Concurrency != "4" {
			t.Fatal("stopping cleared the unsaved draft")
		}
		release()
		waitPhaseB(t, func() bool {
			view.Frame()
			return !m.configSaveInFlight() && !m.cfgBase.AnyAutoPostEnabled()
		})
		if f.cfgSnapshot().Watch.AutoPost || f.cfgSnapshot().AnyAutoPostEnabled() {
			t.Fatal("stop did not persist")
		}
		if !m.cfgDirty || m.cfgForm.Concurrency != "4" || !view.HasText(m.Text("cfgPendingChanges")) {
			t.Fatalf("stop lost the unrelated draft: dirty=%v concurrency=%q texts=%q", m.cfgDirty, m.cfgForm.Concurrency, view.Texts())
		}
		if view.HasText(m.Text("cfgStopAutoPost")) || !view.HasText(m.Text("topAutoPostOff")) {
			t.Fatalf("UI did not reflect the confirmed stop: %q", view.Texts())
		}
	})

	t.Run("unconfirmed stop keeps warning and stop action", func(t *testing.T) {
		cfg := store.DefaultConfig()
		cfg.GitHub.User = "margo-bot"
		cfg.GitHub.Accounts = []string{"margo-bot"}
		cfg.Watch.AutoPost = true
		f := accountPrefsClient(cfg, accountPrefsAuth("margo-bot"))
		c := &unconfirmedStopAuthClient{ghAuthFakeClient: f, reply: api.ConfigSnapshot{}}
		m := NewModel(c)
		openAccountPrefsPage(t, m, ConfigSubPublish)
		m.cfgForm.Concurrency = "4"
		m.stageConfigEdit()

		view := ui.NewTester(m.View, 1180, 760)
		waitTrayCondition(t, view, func() bool {
			_, loaded, _, _, legacy, _, _ := m.gitHubAuthSnapshot()
			return loaded && !legacy
		})
		if err := view.Click(m.Text("cfgStopAutoPost")); err != nil {
			t.Fatal(err)
		}
		waitPhaseB(t, func() bool {
			view.Frame()
			return !m.configSaveInFlight() && m.stopAutoPostErr != nil
		})
		view.Frame()
		warning := fmt.Sprintf(m.Text("cfgStopAutoPostFailed"), firstLine(store.ErrConfigConflict.Error()))
		for _, want := range []string{m.Text("topAutoPostOn"), warning, m.Text("cfgStopAutoPost"), m.Text("cfgReload")} {
			if !view.HasText(want) {
				t.Fatalf("unconfirmed stop missing %q: %q", want, view.Texts())
			}
		}
		if !f.cfgSnapshot().Watch.AutoPost {
			t.Fatal("unconfirmed response turned auto-post off in displayed state")
		}
		if !m.cfgDirty || m.cfgForm.Concurrency != "4" {
			t.Fatal("unconfirmed stop lost the unsaved draft")
		}
	})

	t.Run("legacy service and 404 auth show pending off not fake stop", func(t *testing.T) {
		cfg := store.DefaultConfig()
		cfg.Watch.AutoPost = true
		f := accountPrefsClient(cfg, api.GitHubAuthStatus{})
		f.authErr = &api.Error{Status: http.StatusNotFound, Message: "not found"}
		m := NewModel(f)
		openAccountPrefsPage(t, m, ConfigSubPublish)
		m.mu.Lock()
		m.status.APIVersion = 1
		m.mu.Unlock()
		m.cfgForm.Concurrency = "4"
		m.stageConfigEdit()

		view := ui.NewTester(m.View, 1180, 760)
		waitTrayCondition(t, view, func() bool {
			_, loaded, _, _, legacy, _, _ := m.gitHubAuthSnapshot()
			return loaded && legacy
		})
		view.Frame()
		if !view.HasText(m.Text("cfgAuthLegacyHint")) || view.HasText(m.Text("ghAuthBrowserSignIn")) {
			t.Fatalf("legacy auth card did not explain unsupported service: %q", view.Texts())
		}
		if view.HasText(m.Text("cfgStopAutoPost")) || !view.HasText(m.Text("cfgStopAutoPostLegacy")) {
			t.Fatalf("legacy service pretended immediate stop is available: %q", view.Texts())
		}
		if err := view.Click(m.Text("cfgAutoPost")); err != nil {
			t.Fatal(err)
		}
		view.Frame()
		if !view.HasText(m.Text("cfgAutoPostPendingOff")) || !m.cfgDirty || m.cfgForm.WatchAutoPost {
			t.Fatalf("legacy stop did not stage a pending off switch: %q", view.Texts())
		}
		if !f.cfgSnapshot().Watch.AutoPost || m.cfgForm.Concurrency != "4" {
			t.Fatal("legacy staged stop wrote service config or lost the draft")
		}
	})

	t.Run("unknown config blocks stop and shows suggestion", func(t *testing.T) {
		cfg := store.DefaultConfig()
		cfg.Watch.AutoPost = true
		f := accountPrefsClient(cfg, accountPrefsAuth("margo-bot"))
		f.fakeClient.effective = api.EffectiveConfig{UnknownKeys: []store.UnknownKey{{Path: "watxh.auto_post", Suggestion: "watch.auto_post"}}}
		m := NewModel(f)
		openAccountPrefsPage(t, m, ConfigSubPublish)
		m.cfgForm.Concurrency = "4"
		m.stageConfigEdit()

		view := ui.NewTester(m.View, 1180, 760)
		waitTrayCondition(t, view, func() bool {
			_, loaded, _, _, legacy, _, _ := m.gitHubAuthSnapshot()
			return loaded && !legacy
		})
		view.Frame()
		blockedHint := fmt.Sprintf(m.Text("cfgStopAutoPostUnknown"), "watxh.auto_post")
		if view.HasText(m.Text("cfgStopAutoPost")) || !view.HasText(blockedHint) {
			t.Fatalf("unknown config did not block stop with explanation: %q", view.Texts())
		}
		m.SetConfigSubPage(ConfigSubUI)
		view.Frame()
		warning := fmt.Sprintf(m.Text("unknownKeysWarn"), fmt.Sprintf(m.Text("unknownKeysSuggest"), "watxh.auto_post", "watch.auto_post"))
		if !view.HasText(warning) {
			t.Fatalf("general page missing original prompt and correction suggestion %q: %q", warning, view.Texts())
		}
		m.SetConfigSubPage(ConfigSubPublish)
		view.Frame()
		if err := view.Click(m.Text("cfgAutoPost")); err != nil {
			t.Fatal(err)
		}
		view.Frame()
		if !view.HasText(m.Text("cfgAutoPostPendingOff")) || !m.cfgDirty || m.cfgForm.Concurrency != "4" {
			t.Fatalf("blocked switch did not stage pending off or lost draft: %q", view.Texts())
		}
	})

	t.Run("restart, waiting and verification failure never pretend signed in", func(t *testing.T) {
		cfg := store.DefaultConfig()
		cfg.GitHub.User = "new-bot"
		cfg.GitHub.Accounts = []string{"new-bot"}
		auth := accountPrefsAuth("old-bot")
		auth.RestartRequired = true
		auth.VerifiedLogin = "old-bot"
		auth.ConfiguredUser = "new-bot"
		auth.ActiveUser = "old-bot"
		f := accountPrefsClient(cfg, auth)
		m := NewModel(f)
		openAccountPrefsPage(t, m, ConfigSubPublish)
		view := ui.NewTester(m.View, 1180, 760)
		waitTrayCondition(t, view, func() bool {
			_, loaded, _, _, legacy, _, _ := m.gitHubAuthSnapshot()
			return loaded && !legacy
		})
		view.Frame()
		if !view.HasText(m.Text("cfgRestartNeeded")) {
			t.Fatalf("restart pending not shown: %q", view.Texts())
		}
		if n := countExactText(view.Texts(), fmt.Sprintf(m.Text("ghAuthVerifiedAs"), "old-bot")); n != 1 {
			t.Fatalf("verified account shown %d times, want once", n)
		}

		waiting := &waitingAuthClient{
			ghAuthFakeClient: accountPrefsClient(cfg, accountPrefsAuth("new-bot")),
			started:          make(chan struct{}),
			release:          make(chan struct{}),
		}
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(waiting.release) }) }
		defer release()
		wm := NewModel(waiting)
		openAccountPrefsPage(t, wm, ConfigSubPublish)
		wv := ui.NewTester(wm.View, 1180, 760)
		wv.Frame()
		select {
		case <-waiting.started:
		case <-time.After(2 * time.Second):
			t.Fatal("auth status load never started")
		}
		wv.Frame()
		if !wv.HasText(wm.Text("cfgCheckingIdentity")) {
			t.Fatalf("waiting auth state not shown: %q", wv.Texts())
		}
		if a, ok := wv.AccessByRole(ui.RoleButton, wm.Text("ghAuthBrowserSignIn")); ok && !a.Disabled {
			t.Fatal("sign-in button enabled before auth verification completed")
		}
		release()
		waitTrayCondition(t, wv, func() bool {
			_, loaded, _, _, legacy, _, _ := wm.gitHubAuthSnapshot()
			return loaded && !legacy
		})

		failed := accountPrefsClient(cfg, accountPrefsAuth("new-bot"))
		failed.auth.VerifiedLogin = ""
		failed.auth.IdentityError = "identity check failed"
		fm := NewModel(failed)
		openAccountPrefsPage(t, fm, ConfigSubPublish)
		fv := ui.NewTester(fm.View, 1180, 760)
		waitTrayCondition(t, fv, func() bool {
			_, loaded, _, _, legacy, _, _ := fm.gitHubAuthSnapshot()
			return loaded && !legacy
		})
		fv.Frame()
		if !fv.HasText("identity check failed") || fv.HasText(fmt.Sprintf(fm.Text("ghAuthVerifiedAs"), "new-bot")) {
			t.Fatalf("verification failure was hidden or shown as verified: %q", fv.Texts())
		}
	})

	t.Run("auth mutation clears secrets and rejects concurrent submit", func(t *testing.T) {
		cfg := store.DefaultConfig()
		cfg.GitHub.User = "margo-bot"
		cfg.GitHub.Accounts = []string{"margo-bot", "klarkxy"}
		auth := accountPrefsAuth("margo-bot")
		auth.Accounts = []api.GitHubManagedAccount{
			{Login: "margo-bot", Source: "keyring", Active: true},
			{Login: "klarkxy", Source: "keyring", Active: false},
		}
		f := accountPrefsClient(cfg, auth)
		m := NewModel(f)
		openAccountPrefsPage(t, m, ConfigSubPublish)
		view := ui.NewTester(m.View, 1180, 900)
		waitTrayCondition(t, view, func() bool {
			_, loaded, _, _, legacy, _, _ := m.gitHubAuthSnapshot()
			return loaded && !legacy
		})
		m.ghAuth.tokenPanelOpen = true
		m.ghAuth.tokenInput = "ghp_secret_value"
		view.Frame()
		if err := view.Click(m.Text("cancel")); err != nil {
			t.Fatal(err)
		}
		view.Frame()
		if m.ghAuth.tokenInput != "" || m.ghAuth.tokenPanelOpen {
			t.Fatal("cancel did not clear the typed token")
		}
		m.ghAuth.tokenPanelOpen = true
		m.ghAuth.tokenInput = "ghp_secret_value"
		view.Frame()
		if err := view.Click(m.Text("ghAuthSwitchUse")); err != nil {
			t.Fatal(err)
		}
		waitPhaseB(t, func() bool {
			m.mu.Lock()
			defer m.mu.Unlock()
			return !m.ghAuth.busy
		})
		if m.ghAuth.tokenInput != "" || m.ghAuth.tokenPanelOpen {
			t.Fatal("account switch did not clear sensitive token state")
		}
		called := false
		m.mu.Lock()
		m.ghAuth.busy = true
		m.mu.Unlock()
		m.runGitHubAuthMutation(func(context.Context) (api.GitHubAuthStatus, error) {
			called = true
			return api.GitHubAuthStatus{}, errors.New("unexpected")
		})
		if called {
			t.Fatal("busy auth mutation accepted a duplicate submit")
		}
	})
}

type waitingAuthClient struct {
	*ghAuthFakeClient
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (c *waitingAuthClient) GitHubAuth(ctx context.Context, discover, force bool) (api.GitHubAuthStatus, error) {
	c.once.Do(func() { close(c.started) })
	select {
	case <-c.release:
		return c.ghAuthFakeClient.GitHubAuth(ctx, discover, force)
	case <-ctx.Done():
		return api.GitHubAuthStatus{}, ctx.Err()
	}
}

func TestUIAccountGeneralPrefs(t *testing.T) {
	before := func(t *testing.T, view *ui.Tester, first, second string) bool {
		t.Helper()
		a, ok := view.Find(first)
		if !ok || a.W <= 0 || a.H <= 0 {
			t.Fatalf("label %q not visible: %q", first, view.Texts())
		}
		b, ok := view.Find(second)
		if !ok || b.W <= 0 || b.H <= 0 {
			t.Fatalf("label %q not visible: %q", second, view.Texts())
		}
		if a.Y < b.Y-1 {
			return true
		}
		if a.Y <= b.Y+1 && a.X < b.X {
			return true
		}
		t.Fatalf("label %q at %+v should come before %q at %+v", first, a, second, b)
		return false
	}

	t.Run("general order kinds and immediate vs pending edits", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "tray.json")
		if err := os.WriteFile(path, []byte("{\"theme\":\"dark\",\"setup\":{\"hidden\":true}}"), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg := store.DefaultConfig()
		f := accountPrefsClient(cfg, accountPrefsAuth("margo-bot"))
		m := NewModel(f)
		m.BindPrefsFile(path)
		openAccountPrefsPage(t, m, ConfigSubUI)
		view := ui.NewTester(m.View, 1180, 1200)
		view.Frame()
		theme, language := m.Text("cfgThemeMode"), m.Text("cfgLanguage")
		notifications, reopen := m.Text("cfgNotifications"), m.Text("setupReopen")
		keep, cfgPath, service := m.Text("qKeepDays"), m.Text("cfgPath"), m.Text("cfgServiceVersion")
		before(t, view, theme, language)
		before(t, view, language, notifications)
		before(t, view, notifications, reopen)
		before(t, view, reopen, m.Text("limitDiagnostics"))
		if view.HasText(keep) {
			t.Fatal("diagnostics were expanded by default")
		}
		if err := view.Click(m.Text("limitDiagnostics")); err != nil {
			t.Fatal(err)
		}
		view.Frame()
		before(t, view, reopen, keep)
		before(t, view, keep, cfgPath)
		before(t, view, cfgPath, service)
		if !view.HasText(m.Text("cfgLocalPrefTag")) || !view.HasText(m.Text("cfgPendingConfigTag")) || !view.HasText(m.Text("cfgPendingConfigHint")) {
			t.Fatalf("local/pending preference labels missing: %q", view.Texts())
		}
		if m.cfgDirty || f.saveCalls != 0 {
			t.Fatal("opening general settings staged or saved service config")
		}

		if err := view.Click(m.Text("themeLight")); err != nil {
			t.Fatal(err)
		}
		prefs, err := LoadPrefs(path)
		if err != nil || m.ThemeMode() != 1 || prefs.Theme != "light" || m.cfgDirty || f.saveCalls != 0 {
			t.Fatalf("theme change was not immediate local prefs: mode=%d prefs=%+v dirty=%v err=%v saves=%d", m.ThemeMode(), prefs, m.cfgDirty, err, f.saveCalls)
		}
		beforeNotify := m.NotificationsEnabled()
		if err := view.Click(m.Text("cfgNotifications")); err != nil {
			t.Fatal(err)
		}
		prefs, err = LoadPrefs(path)
		if err != nil || m.NotificationsEnabled() == beforeNotify || prefs.Notifications == nil || *prefs.Notifications != !beforeNotify || m.cfgDirty || f.saveCalls != 0 {
			t.Fatalf("notification change was not immediate local prefs: prefs=%+v dirty=%v err=%v saves=%d", prefs, m.cfgDirty, err, f.saveCalls)
		}
		// The tray menu and window share the model value and persistence hook.
		menuValue := !m.NotificationsEnabled()
		m.SetNotificationsEnabled(menuValue)
		prefs, err = LoadPrefs(path)
		if err != nil || prefs.Notifications == nil || *prefs.Notifications != menuValue || m.NotificationsEnabled() != menuValue {
			t.Fatalf("tray-menu path did not sync notification preference: %+v %v", prefs, err)
		}
		view.Frame()
		found := false
		for _, a := range view.AccessAll() {
			if a.Name == m.Text("cfgNotifications") && a.Role == ui.RoleSwitch {
				found = true
				if a.Checked != menuValue {
					t.Fatalf("window switch checked=%v, want tray value %v", a.Checked, menuValue)
				}
			}
		}
		if !found {
			t.Fatalf("notification switch not found in accessibility tree: %q", view.Texts())
		}

		if err := view.Click("日本語"); err != nil {
			t.Fatal(err)
		}
		view.Frame()
		if !m.cfgDirty || m.cfgForm.LangIdx != 1 || f.saveCalls != 0 || !view.HasText(m.Text("cfgPendingChanges")) {
			t.Fatalf("language change was not staged as pending config: dirty=%v idx=%d saves=%d texts=%q", m.cfgDirty, m.cfgForm.LangIdx, f.saveCalls, view.Texts())
		}
	})

	t.Run("corrupt prefs file is preserved", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "tray.json")
		broken := `{"theme":"auto"}`
		if err := os.WriteFile(path, []byte(broken), 0o600); err != nil {
			t.Fatal(err)
		}
		m := NewModel(accountPrefsClient(store.DefaultConfig(), accountPrefsAuth("margo-bot")))
		m.BindPrefsFile(path)
		m.SetThemeMode(2)
		m.SetNotificationsEnabled(!m.NotificationsEnabled())
		data, err := os.ReadFile(path)
		if err != nil || string(data) != broken {
			t.Fatalf("corrupt prefs overwritten: data=%q err=%v", string(data), err)
		}
	})

	t.Run("auto-post switch only publish and labels under advanced", func(t *testing.T) {
		cfg := store.DefaultConfig()
		cfg.Repos = []store.RepoConfig{{Name: "acme/app", WatchMode: store.RepoWatchInclude}}
		m := NewModel(accountPrefsClient(cfg, accountPrefsAuth("margo-bot")))
		openAccountPrefsPage(t, m, ConfigSubModel)
		view := ui.NewTester(m.View, 1180, 900)
		view.Frame()
		for _, sub := range []int{ConfigSubModel, ConfigSubReview, ConfigSubPolling, ConfigSubUI} {
			m.SetConfigSubPage(sub)
			view.Frame()
			if view.HasText(m.Text("cfgAutoPost")) {
				t.Fatalf("auto-post switch leaked to settings subpage %d", sub)
			}
		}
		m.SetConfigSubPage(ConfigSubPublish)
		publishView := ui.NewTester(m.View, 1180, 1000)
		publishView.Frame()
		if !publishView.HasText(m.Text("cfgAutoPost")) || !publishView.HasText(m.Text("cfgLabelsSec")) {
			t.Fatalf("publish subpage missing auto-post switch or label section: %q", publishView.Texts())
		}
		labels := []string{"publishLabelApproved", "publishLabelChanges", "publishLabelDecision", "publishLabelReReview", "publishLabelReviewer"}
		for _, key := range labels {
			if publishView.HasText(m.Text(key)) {
				t.Fatalf("advanced label field %s visible before expanding advanced", key)
			}
		}
		if err := publishView.Click(m.Text("advancedToggle")); err != nil {
			t.Fatalf("click advanced disclosure: %v", err)
		}
		publishView.Frame()
		if !m.customLabelOpen {
			t.Fatalf("advanced click did not open label fields: %q", publishView.Texts())
		}
		for _, key := range labels {
			visibleLabel(t, publishView, m.Text(key), 1180, 1000)
		}
	})

	t.Run("manual review note and auth capability entries", func(t *testing.T) {
		cfg := store.DefaultConfig()
		cfg.GitHub.User = "margo-bot"
		cfg.GitHub.Accounts = []string{"margo-bot", "klarkxy"}
		auth := accountPrefsAuth("margo-bot")
		auth.Accounts = []api.GitHubManagedAccount{
			{Login: "margo-bot", Source: "keyring", Active: true},
			{Login: "klarkxy", Source: "keyring", Active: false},
		}
		m := NewModel(accountPrefsClient(cfg, auth))
		openAccountPrefsPage(t, m, ConfigSubPublish)
		view := ui.NewTester(m.View, 1180, 900)
		waitTrayCondition(t, view, func() bool {
			_, loaded, _, _, legacy, _, _ := m.gitHubAuthSnapshot()
			return loaded && !legacy
		})
		view.Frame()
		for _, want := range []string{m.Text("ghAuthBrowserSignIn"), m.Text("ghAuthImportDefault"), m.Text("ghAuthTokenSignIn"), m.Text("ghAuthRemoveAccount"), m.Text("ghAuthSwitchUse")} {
			if !view.HasText(want) {
				t.Fatalf("publish page missing auth entry %q: %q", want, view.Texts())
			}
		}
		desc := fmt.Sprintf(m.Text("cfgAutoPostDesc"), "margo-bot")
		if !view.HasText(desc) {
			t.Fatalf("publish page missing manual review local-draft note %q: %q", desc, view.Texts())
		}
	})
}
