package tray

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/store"
)

func clickSetup(t *testing.T, m *Model, view *ui.Tester, key string) {
	t.Helper()
	if err := view.Click(m.Text(key)); err != nil {
		t.Fatalf("%s: %v; visible=%v", key, err, view.Texts())
	}
	view.Frame()
}

func assertSetupReadOnly(t *testing.T, m *Model, f *fakeClient) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.saveCalls != 0 || f.postCalls != 0 || len(f.reviewRequests)+len(f.setKeyOrder)+len(f.probeCalls) != 0 || m.cfgSaveSeq != 0 || m.confirmAutoPost != nil {
		t.Fatal("guide changed settings, started work or granted auto-post consent")
	}
}

func TestGuideLocalChoicesAndResume(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tray.json")
	if err := os.WriteFile(path, []byte(`{"theme":"dark"}`), 0600); err != nil {
		t.Fatal(err)
	}
	read := func() Prefs {
		p, err := LoadPrefs(path)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	if p := read(); p.Theme != "dark" || p.Setup != (SetupProgress{}) {
		t.Fatalf("legacy prefs: %+v", p)
	}
	writes := 0
	save := func(p Prefs) error { writes++; return SavePrefs(path, p) }
	m, f := phaseBFixture(t, store.DefaultConfig())
	m.BindPrefs(read(), save)
	m.SetConfigSubPage(ConfigSubUI)
	v := ui.NewTester(m.View, 1164, 751)
	clickSetup(t, m, v, "setupReopen")
	if !v.HasText(m.Text("setupTitle")) {
		t.Fatal("guide did not reopen")
	}
	v.Key(0, ui.KeyEscape)
	v.Frame()
	if v.HasText(m.Text("setupTitle")) || writes != 0 {
		t.Fatal("opening and escaping must be transient")
	}
	m.openSetupGuide()
	v.Frame()
	clickSetup(t, m, v, "setupSkip")
	clickSetup(t, m, v, "setupManual")
	clickSetup(t, m, v, "setupKeepLocal")
	if p := read(); p.Theme != "dark" || p.Setup != (SetupProgress{SkipModel: true, ManualOnly: true, KeepLocal: true}) || writes != 3 {
		t.Fatalf("unexpected progress: %+v writes=%d", p, writes)
	}
	m.SetThemeMode(1)
	if p := read(); p.Theme != "light" || p.Setup != m.setup.progress {
		t.Fatalf("theme overwrote guide: %+v", p)
	}
	assertSetupReadOnly(t, m, f)
	m, f = phaseBFixture(t, store.DefaultConfig())
	m.BindPrefs(read(), save)
	m.SetActivePage(PageWorkbench)
	v = ui.NewTester(m.View, 480, 750)
	if g := m.setupGuide(); g.model.state != "setupSkipped" || g.scope.state != "setupStateDone" || g.watching || g.autoPost {
		t.Fatalf("resume: %+v", g)
	}
	clickSetup(t, m, v, "setupResume")
	if p := read(); p.Setup.SkipModel || p.Theme != "light" || !p.Setup.ManualOnly || !p.Setup.KeepLocal {
		t.Fatalf("resume overwrote choices: %+v", p)
	}
	clickSetup(t, m, v, "setupHide")
	if !read().Setup.Hidden || m.setupGuide() != nil {
		t.Fatal("explicit hide should survive restart")
	}
	m.SetActivePage(PageConfig)
	m.SetConfigSubPage(ConfigSubUI)
	v = ui.NewTester(m.View, 1164, 751)
	clickSetup(t, m, v, "setupReopen")
	clickSetup(t, m, v, "setupSkip")
	if !read().Setup.Hidden || !read().Setup.SkipModel || !v.HasText(m.Text("setupTitle")) {
		t.Fatal("temporary reopen changed the hidden preference or closed on skip")
	}
	clickSetup(t, m, v, "setupResume")
	clickSetup(t, m, v, "setupHide")
	assertSetupReadOnly(t, m, f)
	m, f = phaseBFixture(t, store.DefaultConfig())
	m.BindPrefs(read(), save)
	m.SetActivePage(PageWorkbench)
	if ui.NewTester(m.View, 480, 750).HasText(m.Text("setupTitle")) || !read().Setup.Hidden || read().Setup.SkipModel {
		t.Fatal("hidden guide reappeared after restart")
	}
	assertSetupReadOnly(t, m, f)
}

func TestGuidePreservesExistingAndStagedSettings(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Model = "auto/grok-4.7"
	cfg.Providers = []store.ProviderConfig{{Name: "auto"}}
	cfg.Repos = []store.RepoConfig{{Name: "org/repo", WatchMode: store.RepoWatchInclude}}
	cfg.Watch.AutoPost = true
	m, f := phaseBFixture(t, cfg)
	m.BindPrefs(Prefs{}, func(Prefs) error { t.Fatal("unexpected preferences write"); return nil })
	m.SetActivePage(PageWorkbench)
	v := ui.NewTester(m.View, 1164, 751)
	if v.HasText(m.Text("setupTitle")) || m.setupGuide() != nil {
		t.Fatal("existing installation was enrolled")
	}
	m.configSnap.ActiveGitHubUser = "octocat"
	m.cfgForm.WatchAutoPost = false
	m.cfgForm.LimitPerHour = "59"
	m.cfgDirty = true
	m.openSetupGuide()
	v.Frame()
	if !strings.Contains(strings.Join(v.Texts(), " "), m.Text("setupPostingOn")) || v.HasText(m.Text("setupKeepLocal")) || v.HasText(m.Text("setupManual")) {
		t.Fatal("guide must reflect active scope and publication, not the staged form")
	}
	clickSetup(t, m, v, "setupPosting")
	if m.ConfigSubPage() != ConfigSubPublish || !m.cfgDirty || m.cfgForm.WatchAutoPost || m.cfgForm.LimitPerHour != "59" || !f.cfgSnapshot().Watch.AutoPost {
		t.Fatal("navigation altered staged or active settings")
	}
	assertSetupReadOnly(t, m, f)
}

func TestGuideScopeCoverageAndAccess(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Watch.Owners = []string{"org"}
	m, f := phaseBFixture(t, cfg)
	m.openSetupGuide()
	m.configSnap.ActiveGitHubUser = "octocat"
	inv := api.WatchInventory{State: "loading", ConfigRevision: "current", Login: "octocat"}
	check := func(want string) {
		t.Helper()
		m.discovery = discoveryRead{inventory: inv}
		if g := m.setupGuide(); g.scope.state != want {
			t.Fatalf("scope=%+v want %s", g.scope, want)
		}
	}
	check("setupStatePending")
	inv.State = "partial"
	check("setupStatePending")
	inv.State = "complete"
	inv.Summary.InScope = 1
	check("setupStatePending")
	inv.Summary.Success = 1
	inv.ConfigRevision = "old"
	check("setupStatePending")
	inv.ConfigRevision = "current"
	inv.Login = "other"
	check("setupStatePending")
	inv.Login = "octocat"
	check("setupStateDone")
	inv.Repos = []api.WatchRepo{{InScope: true, Name: "org/repo", ReadPulls: "no_access"}}
	check("setupStateNotDone")
	v := ui.NewTester(m.View, 1164, 751)
	clickSetup(t, m, v, "setupPicker")
	if m.ActivePage() != PageRepos || m.repoQuery != "org/repo" || m.manualRepoOpen {
		t.Fatal("wrong access-failure destination")
	}
	assertSetupReadOnly(t, m, f)
}

func TestGuidePartialPoolCredentialsAndIdentity(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Providers = []store.ProviderConfig{{Name: "auto"}}
	cfg.Pools = map[string]store.PoolConfig{"daily": {Models: []string{"auto/grok-4.7", "auto/other"}}}
	cfg.Model = "@daily"
	m, f := phaseBFixture(t, cfg)
	m.openSetupGuide()
	m.metrics.Doctor = passingDoctorResults()
	m.providerStatusLoaded = true
	g := m.setupGuide()
	if g.model.state != "setupStatePending" || !strings.Contains(g.model.detail, "1/2") {
		t.Fatalf("partial pool: %+v", g.model)
	}
	m.metrics.Doctor = append(m.metrics.Doctor, m.metrics.Doctor[0])
	m.metrics.Doctor[1].Model = "other"
	m.configSnap.ActiveGitHubUser = "octocat"
	m.setup.progress = SetupProgress{ManualOnly: true, KeepLocal: true}
	if g = m.setupGuide(); g.model.state != "setupStateDone" || g.scope.state != "setupStateDone" || g.publish.state != "setupStateDone" {
		t.Fatalf("valid manual-only: %+v", g)
	}
	m.modelProbeRunning["auto\x00other"] = true
	if g = m.setupGuide(); g.model.state != "setupStatePending" || !strings.Contains(g.model.detail, m.Text("probeRunning")) {
		t.Fatalf("running probe: %+v", g.model)
	}
	delete(m.modelProbeRunning, "auto\x00other")
	m.providerStatuses = []api.ProviderStatus{{Name: "auto", KeySource: "none", APIKeyEnv: "TEST_KEY"}}
	m.status.Health = &api.DaemonHealth{PollSummary: &api.PollSummary{FailureKind: "identity"}}
	if g = m.setupGuide(); g.model.state != "setupStateNotDone" || g.modelProvider != "auto" || !strings.Contains(g.model.detail, m.Text("providerKeyMissing")) || g.publish.state != "setupStateNotDone" || !g.identityFailed {
		t.Fatalf("credential failure: %+v", g)
	}
	v := ui.NewTester(m.View, 1164, 751)
	clickSetup(t, m, v, "suggestModel")
	if m.selectedProvider != "auto" || !m.providerPaneExpanded || m.modelTab != modelsProviders {
		t.Fatal("wrong provider destination")
	}
	m.setOffline(api.ErrNotRunning)
	if g = m.setupGuide(); g.warning != "serviceOffline" || g.publish.state != "" {
		t.Fatalf("offline: %+v", g)
	}
	assertSetupReadOnly(t, m, f)
}

func TestGuideFailedPreferenceWrite(t *testing.T) {
	m, f := phaseBFixture(t, store.DefaultConfig())
	m.BindPrefs(Prefs{}, func(Prefs) error { return errors.New("private failure") })
	m.openSetupGuide()
	v := ui.NewTester(m.View, 480, 750)
	clickSetup(t, m, v, "setupHide")
	if m.setup.progress.Hidden || !v.HasText(m.Text("setupSaveFailed")) || strings.Contains(strings.Join(v.Texts(), " "), "private failure") {
		t.Fatal("failed save hid the guide, claimed success, or exposed private error")
	}
	assertSetupReadOnly(t, m, f)
}

func TestGuideSkipEachAndResumeWithoutWritingSettings(t *testing.T) {
	m, f := phaseBFixture(t, store.DefaultConfig())
	m.openSetupGuide()
	v := ui.NewTester(m.View, 480, 750)
	for range 3 {
		clickSetup(t, m, v, "setupSkip")
	}
	if g := m.setupGuide(); g.model.state != "setupSkipped" || g.scope.state != "setupSkipped" || g.publish.state != "setupSkipped" {
		t.Fatalf("skip: %+v", g)
	}
	for range 3 {
		clickSetup(t, m, v, "setupResume")
	}
	if m.setup.progress != (SetupProgress{}) {
		t.Fatalf("resume: %+v", m.setup.progress)
	}
	assertSetupReadOnly(t, m, f)
}

func TestGuideEscapingFreshInstallDoesNotCreatePrefs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tray.json")
	prefs, err := LoadPrefs(path)
	if err != nil {
		t.Fatal(err)
	}
	m, f := phaseBFixture(t, store.DefaultConfig())
	m.BindPrefs(prefs, func(p Prefs) error { return SavePrefs(path, p) })
	m.openSetupGuide()
	v := ui.NewTester(m.View, 480, 750)
	v.Key(0, ui.KeyEscape)
	v.Frame()
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected prefs file: %v", err)
	}
	assertSetupReadOnly(t, m, f)
}

func TestGuideCompletedChoicesDismissUntilReopened(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tray.json")
	cfg := store.DefaultConfig()
	cfg.Model = "auto/grok-4.7"
	cfg.Providers = []store.ProviderConfig{{Name: "auto"}}
	start := func() (*Model, *fakeClient, *ui.Tester) {
		t.Helper()
		m, f := phaseBFixture(t, cfg)
		m.BindPrefsFile(path)
		m.metrics.Doctor = passingDoctorResults()
		m.configSnap.ActiveGitHubUser = "octocat"
		m.SetActivePage(PageWorkbench)
		v := ui.NewTester(m.View, 1164, 751)
		waitPhaseB(t, m.providerStatusReady)
		v.Frame()
		return m, f, v
	}
	m, f, v := start()
	clickSetup(t, m, v, "setupPosting")
	if m.ConfigSubPage() != ConfigSubPublish || m.setup.opened {
		t.Fatal("following a step pinned the guide")
	}
	m.SetActivePage(PageWorkbench)
	v.Frame()
	clickSetup(t, m, v, "setupManual")
	clickSetup(t, m, v, "setupKeepLocal")
	if v.HasText(m.Text("setupTitle")) || m.setupGuide() != nil || m.setup.opened {
		t.Error("completed guide stayed pinned to inbox")
	}
	assertSetupReadOnly(t, m, f)
	m, f, v = start()
	if v.HasText(m.Text("setupTitle")) || m.setupGuide() != nil {
		t.Error("completed guide reappeared after restart")
	}
	m.SetActivePage(PageConfig)
	m.SetConfigSubPage(ConfigSubUI)
	v.Frame()
	clickSetup(t, m, v, "setupReopen")
	if !v.HasText(m.Text("setupTitle")) {
		t.Fatal("explicit reopen hid completed guide")
	}
	v.Key(0, ui.KeyEscape)
	v.Frame()
	if v.HasText(m.Text("setupTitle")) {
		t.Fatal("could not dismiss reopened guide")
	}
	assertSetupReadOnly(t, m, f)
}

func TestGuideColdInboxLoadsProviderStatus(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Model = "auto/grok-4.7"
	cfg.Providers = []store.ProviderConfig{{Name: "auto"}}
	m, f := phaseBFixture(t, cfg)
	m.metrics.Doctor = passingDoctorResults()
	m.configSnap.ActiveGitHubUser = "octocat"
	m.setup.progress = SetupProgress{ManualOnly: true, KeepLocal: true}
	f.providerStatuses = []api.ProviderStatus{{Name: "auto", KeySource: "none", APIKeyEnv: "TEST_KEY"}}
	m.SetActivePage(PageWorkbench)
	m.actionErr = errors.New("previous action")
	v := ui.NewTester(m.View, 1164, 751)
	waitPhaseB(t, m.providerStatusReady)
	for range 3 {
		v.Frame()
	}
	g := m.setupGuide()
	if g == nil || g.modelProvider != "auto" || g.model.state != "setupStateNotDone" || !strings.Contains(strings.Join(v.Texts(), " "), m.Text("providerKeyMissing")) {
		t.Fatalf("cold guide ignored missing key: %+v", g)
	}
	m.mu.Lock()
	gen, actionErr := m.providerStatusGen, m.actionErr
	m.mu.Unlock()
	if gen != 1 || actionErr == nil {
		t.Fatalf("status refreshes=%d or lost action error: %v", gen, actionErr)
	}
	assertSetupReadOnly(t, m, f)
}

func TestGuideLegacyDiscovery(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Repos = []store.RepoConfig{{Name: "org/repo", WatchMode: store.RepoWatchInclude}}
	cfg.Watch.AutoPost = true
	m, f := phaseBFixture(t, cfg)
	m.configSnap.ActiveGitHubUser = "octocat"
	m.openSetupGuide()
	if g := m.setupGuide(); g.scope.state != "setupStateDone" || g.scope.detail != m.Text("discoveryLegacy") || g.publish.state != "setupStateDone" {
		t.Errorf("legacy explicit scope: %+v", g)
	}
	m.configSnap.Config.Repos = nil
	m.configSnap.Config.Watch.Owners = []string{"org"}
	if g := m.setupGuide(); g.scope.state != "setupStateDone" || g.scope.detail != m.Text("discoveryLegacy") {
		t.Errorf("legacy owner-only scope: %+v", g)
	}
	m.discovery.err = &api.Error{Status: 500}
	if g := m.setupGuide(); g.scope.state != "setupStateNotDone" || g.scope.detail != m.Text("discoverySetupFailed") {
		t.Errorf("real failure was masked: %+v", g)
	}
	assertSetupReadOnly(t, m, f)
}

func TestGuideFileRecoveryMergesOnlyExplicitChange(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tray.json")
	write := func(data string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	broken := `{"theme":"dark","setup":{"hidden":"yes"}}`
	write(broken)
	m, f := phaseBFixture(t, store.DefaultConfig())
	m.BindPrefsFile(path)
	m.SetActivePage(PageWorkbench)
	v := ui.NewTester(m.View, 480, 750)
	m.SetThemeMode(1)
	clickSetup(t, m, v, "setupHide")
	if data, err := os.ReadFile(path); err != nil || string(data) != broken || !v.HasText(m.Text("setupSaveFailed")) || m.setup.progress.Hidden {
		t.Fatalf("unreadable file overwritten or hide reported success: %v", err)
	}
	write(`{"theme":"dark","setup":{"skip_model":true}}`)
	clickSetup(t, m, v, "setupHide")
	p, err := LoadPrefs(path)
	if err != nil || p.Theme != "dark" || p.Setup != (SetupProgress{Hidden: true, SkipModel: true}) || v.HasText(m.Text("setupTitle")) {
		t.Fatalf("repair lost restored choices: %+v %v", p, err)
	}
	write(`{"theme":"auto"}`)
	m.SetThemeMode(2)
	if data, err := os.ReadFile(path); err != nil || string(data) != `{"theme":"auto"}` {
		t.Fatalf("unrecognized theme overwritten: %v", err)
	}
	write(`{"theme":"system","setup":{"hidden":true,"manual_only":true}}`)
	m.SetThemeMode(1)
	p, err = LoadPrefs(path)
	if err != nil || p.Theme != "light" || p.Setup != (SetupProgress{Hidden: true, ManualOnly: true}) {
		t.Fatalf("theme recovery lost restored choices: %+v %v", p, err)
	}
	assertSetupReadOnly(t, m, f)
}

func TestGuideOfflineSkipsProviderRead(t *testing.T) {
	m, f := phaseBFixture(t, store.DefaultConfig())
	m.setOffline(api.ErrNotRunning)
	m.SetActivePage(PageWorkbench)
	v := ui.NewTester(m.View, 1164, 751)
	m.mu.Lock()
	gen := m.providerStatusGen
	m.mu.Unlock()
	if !v.HasText(m.Text("serviceOffline")) || gen != 0 {
		t.Fatalf("offline guide loaded providers: %d, %v", gen, v.Texts())
	}
	assertSetupReadOnly(t, m, f)
}

func TestGuideOutageDoesNotReenrollCompletedInstallations(t *testing.T) {
	cases := []struct {
		name     string
		tweak    func(*store.Config)
		progress SetupProgress
	}{
		{"watching keep-local", func(cfg *store.Config) {
			cfg.Model = "auto/grok-4.7"
			cfg.Providers = []store.ProviderConfig{{Name: "auto"}}
			cfg.Repos = []store.RepoConfig{{Name: "org/repo", WatchMode: store.RepoWatchInclude}}
		}, SetupProgress{KeepLocal: true}},
		{"manual-only auto-post", func(cfg *store.Config) {
			cfg.Model = "auto/grok-4.7"
			cfg.Providers = []store.ProviderConfig{{Name: "auto"}}
			cfg.Watch.AutoPost = true
		}, SetupProgress{ManualOnly: true}},
		{"manual-only keep-local", func(cfg *store.Config) {
			cfg.Model = "auto/grok-4.7"
			cfg.Providers = []store.ProviderConfig{{Name: "auto"}}
		}, SetupProgress{ManualOnly: true, KeepLocal: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := store.DefaultConfig()
			tc.tweak(&cfg)
			m, _ := phaseBFixture(t, cfg)
			m.SetActivePage(PageWorkbench)
			m.setup.progress = tc.progress
			m.setOffline(api.ErrNotRunning)
			if g := m.setupGuide(); g != nil {
				t.Fatalf("completed installation re-enrolled during outage: %+v", g)
			}
			m.openSetupGuide()
			if g := m.setupGuide(); g == nil || g.warning != "serviceOffline" {
				t.Fatalf("explicit reopen lost the outage warning: %+v", g)
			}
		})
	}
}

func TestGuideServiceNotReadyShowsNoRestartAction(t *testing.T) {
	m, _ := phaseBFixture(t, store.DefaultConfig())
	m.SetActivePage(PageWorkbench)
	m.openSetupGuide()
	m.mu.Lock()
	m.configReady = false
	m.mu.Unlock()
	started := false
	m.StartService = func() { started = true }
	v := ui.NewTester(m.View, 480, 750)
	v.Frame()
	if g := m.setupGuide(); g == nil || g.warning != "serviceNotReady" {
		t.Fatalf("config read not-ready warning missing: %+v", g)
	}
	if !v.HasText(m.Text("serviceNotReady")) || v.HasText(m.Text("offlineHint")) {
		t.Fatalf("online not-ready guide looked offline: %q", v.Texts())
	}
	if _, ok := v.AccessByRole(ui.RoleButton, m.Text("startService")); ok || started {
		t.Fatalf("online not-ready guide offered Start service: %q", v.Texts())
	}
}
