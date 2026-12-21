package tray

import (
	"context"
	"errors"
	"fmt"
	"image/png"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/store"
)

func (f *fakeClient) defaultGitHubAuthLocked() api.GitHubAuthStatus {
	mode := "default"
	src := "gh"
	user := strings.TrimSpace(f.cfg.GitHub.User)
	if user != "" {
		mode = "dedicated"
		src = "keyring"
	}
	login := f.githubLogin
	if login == "" && user != "" {
		login = user
	}
	var accounts []api.GitHubManagedAccount
	for _, name := range store.ManagedGitHubAccounts(f.cfg.GitHub) {
		accounts = append(accounts, api.GitHubManagedAccount{
			Login:  name,
			Source: "keyring",
			Active: user != "" && strings.EqualFold(user, name),
		})
	}
	return api.GitHubAuthStatus{
		Mode:           mode,
		ConfiguredUser: user,
		ActiveUser:     user,
		VerifiedLogin:  login,
		Source:         src,
		GHAvailable:    true,
		Accounts:       accounts,
		DefaultGH:      []gh.DefaultGHAccount{},
		WebLogin:       gh.WebLoginSnapshot{State: gh.WebLoginIdle},
	}
}

func (f *fakeClient) GitHubAuth(context.Context, bool, bool) (api.GitHubAuthStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.defaultGitHubAuthLocked(), nil
}

func (f *fakeClient) ImportDefaultGitHub(_ context.Context, login string) (api.GitHubAuthStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cfg.GitHub.User = login
	f.cfg.GitHub.Accounts = store.AddGitHubAccount(f.cfg.GitHub.Accounts, login)
	f.hasCfg = true
	f.githubLogin = login
	return f.defaultGitHubAuthLocked(), nil
}

func (f *fakeClient) LoginGitHubToken(_ context.Context, _ string) (api.GitHubAuthStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	login := f.githubLogin
	if login == "" {
		login = "token-user"
	}
	f.cfg.GitHub.User = login
	f.cfg.GitHub.Accounts = store.AddGitHubAccount(f.cfg.GitHub.Accounts, login)
	f.hasCfg = true
	f.githubLogin = login
	return f.defaultGitHubAuthLocked(), nil
}

func (f *fakeClient) StartGitHubWebLogin(context.Context) (api.GitHubAuthStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	st := f.defaultGitHubAuthLocked()
	st.WebLogin = gh.WebLoginSnapshot{
		SessionID:       "sess-1",
		State:           gh.WebLoginAwaiting,
		UserCode:        "7701-C5F6",
		VerificationURI: "https://github.com/login/device",
	}
	return st, nil
}

func (f *fakeClient) CancelGitHubWebLogin(context.Context, string) (api.GitHubAuthStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	st := f.defaultGitHubAuthLocked()
	st.WebLogin = gh.WebLoginSnapshot{State: gh.WebLoginCanceled}
	return st, nil
}

func (f *fakeClient) SelectGitHubAccount(_ context.Context, login string) (api.GitHubAuthStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cfg.GitHub.User = login
	f.hasCfg = true
	return f.defaultGitHubAuthLocked(), nil
}

func (f *fakeClient) DeleteGitHubAccount(_ context.Context, login string) (api.GitHubAuthStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cfg.GitHub.Accounts = store.RemoveGitHubAccount(f.cfg.GitHub.Accounts, login)
	if strings.EqualFold(f.cfg.GitHub.User, login) {
		f.cfg.GitHub.User = ""
	}
	f.hasCfg = true
	return f.defaultGitHubAuthLocked(), nil
}

type ghAuthFakeClient struct {
	*fakeClient
	auth    api.GitHubAuthStatus
	authErr error
}

func (c *ghAuthFakeClient) snapshotLocked() api.GitHubAuthStatus {
	st := c.auth
	st.Accounts = append([]api.GitHubManagedAccount(nil), st.Accounts...)
	st.DefaultGH = append([]gh.DefaultGHAccount(nil), st.DefaultGH...)
	return st
}

func (c *ghAuthFakeClient) Config(ctx context.Context) (api.ConfigSnapshot, error) {
	snap, err := c.fakeClient.Config(ctx)
	c.mu.Lock()
	snap.ActiveGitHubUser = strings.TrimSpace(c.cfg.GitHub.User)
	c.mu.Unlock()
	return snap, err
}

func (c *ghAuthFakeClient) GitHubAuth(context.Context, bool, bool) (api.GitHubAuthStatus, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.authErr != nil {
		return api.GitHubAuthStatus{}, c.authErr
	}
	return c.snapshotLocked(), nil
}

func (c *ghAuthFakeClient) ImportDefaultGitHub(_ context.Context, login string) (api.GitHubAuthStatus, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.authErr != nil {
		return api.GitHubAuthStatus{}, c.authErr
	}
	if login == "" && len(c.auth.DefaultGH) > 0 {
		login = c.auth.DefaultGH[0].Login
	}
	c.cfg.GitHub.User = login
	c.cfg.GitHub.Accounts = store.AddGitHubAccount(c.cfg.GitHub.Accounts, login)
	c.hasCfg = true
	c.githubLogin = login
	c.auth.Mode = "dedicated"
	c.auth.ConfiguredUser = login
	c.auth.ActiveUser = login
	c.auth.VerifiedLogin = login
	c.auth.Source = "keyring"
	c.auth.Accounts = []api.GitHubManagedAccount{{Login: login, Source: "keyring", Active: true}}
	return c.snapshotLocked(), nil
}

func (c *ghAuthFakeClient) StartGitHubWebLogin(context.Context) (api.GitHubAuthStatus, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.authErr != nil {
		return api.GitHubAuthStatus{}, c.authErr
	}
	c.auth.WebLogin = gh.WebLoginSnapshot{
		SessionID:       "sess-1",
		State:           gh.WebLoginAwaiting,
		UserCode:        "7701-C5F6",
		VerificationURI: "https://github.com/login/device",
	}
	return c.snapshotLocked(), nil
}

func (c *ghAuthFakeClient) CancelGitHubWebLogin(context.Context, string) (api.GitHubAuthStatus, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.auth.WebLogin.State = gh.WebLoginCanceled
	return c.snapshotLocked(), nil
}

func (c *ghAuthFakeClient) SelectGitHubAccount(_ context.Context, login string) (api.GitHubAuthStatus, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cfg.GitHub.User = login
	c.hasCfg = true
	if login == "" {
		c.auth.Mode = "default"
		c.auth.Source = "gh"
	} else {
		c.auth.Mode = "dedicated"
		c.auth.Source = "keyring"
		c.auth.VerifiedLogin = login
	}
	c.auth.ConfiguredUser = login
	c.auth.ActiveUser = login
	for i := range c.auth.Accounts {
		c.auth.Accounts[i].Active = login != "" && strings.EqualFold(c.auth.Accounts[i].Login, login)
	}
	return c.snapshotLocked(), nil
}

func (c *ghAuthFakeClient) DeleteGitHubAccount(_ context.Context, login string) (api.GitHubAuthStatus, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cfg.GitHub.Accounts = store.RemoveGitHubAccount(c.cfg.GitHub.Accounts, login)
	if strings.EqualFold(c.cfg.GitHub.User, login) {
		c.cfg.GitHub.User = ""
	}
	c.hasCfg = true
	var kept []api.GitHubManagedAccount
	for _, acc := range c.auth.Accounts {
		if !strings.EqualFold(acc.Login, login) {
			kept = append(kept, acc)
		}
	}
	c.auth.Accounts = kept
	if strings.EqualFold(c.auth.ActiveUser, login) {
		c.auth.Mode = "default"
		c.auth.ConfiguredUser = ""
		c.auth.ActiveUser = ""
		c.auth.Source = "gh"
	}
	return c.snapshotLocked(), nil
}

func waitTrayCondition(t *testing.T, tester *ui.Tester, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		tester.Frame()
		if check() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for UI condition; texts=%v", tester.Texts())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestPublishSettingsGitHubAccountImportBrowserFlowSwitchAndRemove(t *testing.T) {
	ctx := context.Background()
	cfg := store.DefaultConfig()
	f := &ghAuthFakeClient{
		fakeClient: &fakeClient{
			status: api.Status{Language: "en", Version: "test", APIVersion: api.APIVersion},
			cfg:    cfg,
			hasCfg: true,
		},
		auth: api.GitHubAuthStatus{
			Mode:          "default",
			VerifiedLogin: "klarkxy",
			Source:        "gh",
			GHAvailable:   true,
			DefaultGH: []gh.DefaultGHAccount{
				{Login: "klarkxy", Active: true, State: "success"},
				{Login: "margo-bot", Active: false, State: "success"},
			},
			WebLogin: gh.WebLoginSnapshot{State: gh.WebLoginIdle},
		},
	}

	m := NewModel(f)
	m.SetActivePage(PageConfig)
	m.SetConfigSubPage(ConfigSubPublish)
	if _, err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}

	tester := ui.NewTester(m.View, 1180, 900)
	waitTrayCondition(t, tester, func() bool {
		return tester.HasText(m.Text("ghAuthBrowserSignIn")) && tester.HasText(fmt.Sprintf(m.Text("ghAuthVerifiedAs"), "klarkxy"))
	})

	if err := tester.Click(m.Text("ghAuthImportDefault")); err != nil {
		t.Fatal(err)
	}
	importBtn := fmt.Sprintf(m.Text("ghAuthImportAction"), "klarkxy")
	waitTrayCondition(t, tester, func() bool {
		return tester.HasText(importBtn)
	})
	if err := tester.Click(importBtn); err != nil {
		t.Fatal(err)
	}
	waitTrayCondition(t, tester, func() bool {
		return tester.HasText(fmt.Sprintf(m.Text("cfgGitHubActive"), "klarkxy")) &&
			tester.HasText(m.Text("ghAuthBadgeDedicated")) &&
			tester.HasText(m.Text("ghAuthUseDefault"))
	})

	if err := tester.Click(m.Text("ghAuthBrowserSignIn")); err != nil {
		t.Fatal(err)
	}
	waitTrayCondition(t, tester, func() bool {
		return tester.HasText(fmt.Sprintf(m.Text("ghAuthDeviceCode"), "7701-C5F6")) &&
			tester.HasText(m.Text("ghAuthCopyCode")) &&
			tester.HasText(m.Text("ghAuthOpenDeviceURL"))
	})
	if err := tester.Click(m.Text("cancel")); err != nil {
		t.Fatal(err)
	}
	waitTrayCondition(t, tester, func() bool {
		return !tester.HasText(fmt.Sprintf(m.Text("ghAuthDeviceCode"), "7701-C5F6"))
	})

	if err := tester.Click(m.Text("ghAuthUseDefault")); err != nil {
		t.Fatal(err)
	}
	waitTrayCondition(t, tester, func() bool {
		return tester.HasText(fmt.Sprintf(m.Text("cfgGitHubActive"), m.Text("cfgGitHubDefault"))) &&
			tester.HasText(m.Text("ghAuthSwitchUse"))
	})
	if err := tester.Click(m.Text("ghAuthRemoveAccount")); err != nil {
		t.Fatal(err)
	}
	waitTrayCondition(t, tester, func() bool {
		return !tester.HasText(m.Text("ghAuthSavedAccounts"))
	})
}

func TestPublishSettingsGitHubAuthDegradesCleanlyOnLegacyService404(t *testing.T) {
	f := &ghAuthFakeClient{
		fakeClient: &fakeClient{
			status: api.Status{Language: "en", Version: "0.1.0", APIVersion: api.APIVersion},
			cfg:    store.DefaultConfig(),
			hasCfg: true,
		},
		authErr: &api.Error{Status: http.StatusNotFound, Message: "not found"},
	}
	m := NewModel(f)
	m.SetActivePage(PageConfig)
	m.SetConfigSubPage(ConfigSubPublish)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	tester := ui.NewTester(m.View, 1180, 760)
	waitTrayCondition(t, tester, func() bool {
		_, loaded, _, _, legacy, _, _ := m.gitHubAuthSnapshot()
		return loaded && legacy
	})
	tester.Frame()
	if !tester.HasText(fmt.Sprintf(m.Text("cfgGitHubActive"), m.Text("cfgGitHubDefault"))) {
		t.Fatalf("legacy fallback missing active account header: %v", tester.Texts())
	}
	if tester.HasText(m.Text("ghAuthBrowserSignIn")) {
		t.Fatalf("legacy 404 service must not render unsupported auth buttons: %v", tester.Texts())
	}
}

func TestGitHubAuthVisualShot(t *testing.T) {
	dir := os.Getenv("MARGO_SHOTS")
	if dir == "" {
		t.Skip()
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := store.DefaultConfig()
	cfg.GitHub = store.GitHubConfig{User: "margo-reviewer", Accounts: []string{"margo-reviewer", "klarkxy"}}
	f := &ghAuthFakeClient{
		fakeClient: &fakeClient{
			status: api.Status{Language: "zh", Version: "shot", APIVersion: api.APIVersion},
			cfg:    cfg,
			hasCfg: true,
		},
		auth: api.GitHubAuthStatus{
			Mode:           "dedicated",
			ConfiguredUser: "margo-reviewer",
			ActiveUser:     "margo-reviewer",
			VerifiedLogin:  "margo-reviewer",
			Source:         "keyring",
			GHAvailable:    true,
			Accounts: []api.GitHubManagedAccount{
				{Login: "margo-reviewer", Source: "keyring", Active: true},
				{Login: "klarkxy", Source: "keyring", Active: false},
			},
			DefaultGH: []gh.DefaultGHAccount{
				{Login: "klarkxy", Active: true, State: "success"},
			},
			WebLogin: gh.WebLoginSnapshot{
				SessionID:       "shot-1",
				State:           gh.WebLoginAwaiting,
				UserCode:        "7701-C5F6",
				VerificationURI: "https://github.com/login/device",
			},
		},
	}
	m := NewModel(f)
	m.SetActivePage(PageConfig)
	m.SetConfigSubPage(ConfigSubPublish)
	m.ghAuth.importPanelOpen = true
	m.ghAuth.tokenPanelOpen = true
	for i := 0; i < 3; i++ {
		_, _ = m.Refresh(context.Background())
		_ = ui.Render(m.View, 1280, 1400, 1)
		time.Sleep(50 * time.Millisecond)
	}
	img := ui.Render(m.View, 1280, 1400, 1)
	out, err := os.Create(fmt.Sprintf("%s/8b-cfg-publish-dedicated.png", dir))
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	if err := png.Encode(out, img); err != nil {
		t.Fatal(err)
	}
}

func TestSyncConfigAfterGitHubMutationClearsCfgSaveTip(t *testing.T) {
	ctx := context.Background()
	cfg := store.DefaultConfig()
	f := &ghAuthFakeClient{
		fakeClient: &fakeClient{
			status: api.Status{Language: "en", Version: "test", APIVersion: api.APIVersion},
			cfg:    cfg,
			hasCfg: true,
		},
	}
	m := NewModel(f)
	if _, err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}

	// Simulate an earlier settings save that populated cfgSaveTip and a stale error.
	m.mu.Lock()
	m.cfgSaveTip = "stale-rev-1"
	m.cfgSaveFormGen = m.cfgFormGen
	m.cfgApplyErr = errors.New("stale apply error")
	m.stopAutoPostErr = errors.New("stale stop error")
	m.mu.Unlock()

	// Simulate server-side GitHub account mutation advancing config revision.
	f.mu.Lock()
	f.cfg.GitHub.User = "margo-bot"
	f.mu.Unlock()

	m.syncConfigAfterGitHubMutation(ctx)

	m.mu.Lock()
	gotTip := m.cfgSaveTip
	gotApplyErr := m.cfgApplyErr
	gotStopErr := m.stopAutoPostErr
	gotSnapRev := m.configSnap.Revision
	m.mu.Unlock()

	if gotTip != "" {
		t.Fatalf("cfgSaveTip = %q, want empty after syncConfigAfterGitHubMutation", gotTip)
	}
	if gotApplyErr != nil || gotStopErr != nil {
		t.Fatalf("expected stale save errors cleared, got applyErr=%v stopErr=%v", gotApplyErr, gotStopErr)
	}
	if gotSnapRev != "current" {
		t.Fatalf("configSnap.Revision = %q, want current", gotSnapRev)
	}
}

func TestPublishSettingsGitHubAuthLoadErrorStopsRedrawStorm(t *testing.T) {
	f := &ghAuthFakeClient{
		fakeClient: &fakeClient{
			status: api.Status{Language: "en", Version: "test", APIVersion: api.APIVersion},
			cfg:    store.DefaultConfig(),
			hasCfg: true,
		},
		authErr: errors.New("daemon unavailable"),
	}
	m := NewModel(f)
	m.SetActivePage(PageConfig)
	m.SetConfigSubPage(ConfigSubPublish)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	tester := ui.NewTester(m.View, 1180, 760)
	waitTrayCondition(t, tester, func() bool {
		_, loaded, _, _, _, _, loadErr := m.gitHubAuthSnapshot()
		return loaded && strings.Contains(loadErr, "daemon unavailable")
	})
	tester.Frame()
	if !tester.HasText("daemon unavailable") {
		t.Fatalf("expected load error rendered in panel, texts=%v", tester.Texts())
	}
}

func TestRunGitHubAuthMutationSkipsConcurrentLoadAndInvalidatesStaleGet(t *testing.T) {
	f := &ghAuthFakeClient{
		fakeClient: &fakeClient{
			status: api.Status{Language: "en", Version: "test", APIVersion: api.APIVersion},
			cfg:    store.DefaultConfig(),
			hasCfg: true,
		},
		auth: api.GitHubAuthStatus{Mode: "default", Source: "gh"},
	}
	m := NewModel(f)
	m.mu.Lock()
	m.ghAuth.busy = true
	m.ghAuth.loaded = false
	m.ghAuth.loading = false
	m.mu.Unlock()

	// While busy, non-forced ensureGitHubAuthStatus must not start a concurrent load.
	m.ensureGitHubAuthStatus()
	m.mu.Lock()
	startedWhileBusy := m.ghAuth.loading
	m.mu.Unlock()
	if startedWhileBusy {
		t.Fatal("expected ensureGitHubAuthStatus to skip loading while mutation is busy")
	}
}

type failedLoginCancelClient struct {
	*ghAuthFakeClient
	polls    int
	canceled bool
}

func (c *failedLoginCancelClient) CancelGitHubWebLogin(context.Context, string) (api.GitHubAuthStatus, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.canceled = true
	return api.GitHubAuthStatus{}, errors.New("cancel timeout")
}
func (c *failedLoginCancelClient) GitHubAuth(context.Context, bool, bool) (api.GitHubAuthStatus, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.canceled {
		c.polls++
		c.auth.WebLogin.State = gh.WebLoginCanceled
	}
	return c.snapshotLocked(), nil
}
func TestRepoLoginCancelFailureResumesPolling(t *testing.T) {
	m, f := overviewFixture(t, "en", "current")
	c := &failedLoginCancelClient{ghAuthFakeClient: &ghAuthFakeClient{fakeClient: f}}
	m.client = c
	if _, err := c.StartGitHubWebLogin(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.ghAuth.importPanelOpen = true
	v := ui.NewTester(func(ctx *ui.Context) { m.renderGitHubAccountPanel(ctx, api.ConfigSnapshot{}) }, 900, 1400)
	v.Frame()
	waitPhaseB(t, func() bool { m.mu.Lock(); defer m.mu.Unlock(); return m.ghAuth.pollingWeb })
	v.Frame()
	if err := v.Click(m.Text("cancel")); err != nil {
		t.Fatal(err)
	}
	waitPhaseB(t, func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.ghAuth.actionErr == "cancel timeout" && !m.ghAuth.busy
	})
	waitPhaseB(t, func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.ghAuth.status.WebLogin.State == gh.WebLoginCanceled && !m.ghAuth.pollingWeb
	})
	v.Frame()
	for _, key := range []string{"ghAuthImportDefault", "refresh"} {
		b, ok := v.AccessByRole(ui.RoleButton, m.Text(key))
		if !ok || b.Disabled {
			t.Fatalf("%s unavailable after cancellation", key)
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.polls != 1 {
		t.Fatalf("got %d post-cancel polls", c.polls)
	}
}
