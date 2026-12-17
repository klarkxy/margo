package tray

import (
	"fmt"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func TestPickerRepoName(t *testing.T) {
	for _, raw := range []string{" Acme/App ", "Acme/App#7", "https://github.com/Acme/App/", "https://github.com/Acme/App/pull/8", "https://github.com/Acme/App/pull/9/files?x=1#review"} {
		if got := pickerRepoName(raw); got != "Acme/App" {
			t.Errorf("%q -> %q", raw, got)
		}
	}
	for _, raw := range []string{"Acme", "Acme/..", "Acme/App#0", "http://github.com/Acme/App", "https://git.example/Acme/App", "https://user@github.com/Acme/App/pull/1", "https://github.com/Acme%2FApp", "https://github.com/Acme/App/issues/1", "https://github.com/Acme/App/pull/0", "https://github.com/Acme/App/pull/8/extra", "https://github.com/Acme/App/pull/99999999999999999999999"} {
		if got := pickerRepoName(raw); got != "" {
			t.Errorf("unexpectedly accepted %q as %q", raw, got)
		}
	}
}

func repoPickerFixture(t *testing.T, inv *api.WatchInventory) (*Model, *fakeClient) {
	t.Helper()
	cfg := store.DefaultConfig()
	cfg.Watch.Owners = []string{"klarkxy"}
	cfg.Watch.Who = "all"
	cfg.Watch.AutoPost = true
	f := &fakeClient{githubLogin: "reviewer[bot]", cfg: cfg, hasCfg: true, inventory: inv, status: api.Status{Language: "en", Version: "dev", APIVersion: api.APIVersion, FormatVersion: state.FormatVersion}}
	m := NewModel(f)
	m.SetWindowVisible(true)
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.syncConfigFormUI()
	m.openRepositoryPicker()
	return m, f
}

func TestPickerChooseAndLocate(t *testing.T) {
	m, f := repoPickerFixture(t, discoveryF58(true))
	v := ui.NewTester(m.View, 1164, 950)
	clickTestFieldPlaceholder(t, v, "owner/repo")
	v.Type("marg")
	v.Frame()
	if err := v.Click("klarkxy/margo"); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if m.cfgForm.NewRepoName != "klarkxy/margo" || !v.HasText(fmt.Sprintf(m.Text("discoverySuccess"), 0)) {
		t.Fatalf("wrong selection: %s", m.cfgForm.NewRepoName)
	}
	if err := v.Click(m.Text("repoWatchInclude")); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if !v.HasText(m.Text("pickerRepoOnly")) {
		t.Fatal("repository-only scope hint missing")
	}
	clickLowestButton(t, v, m.Text("cfgAddRepo"))
	v.Frame()
	if len(m.cfgForm.Repos) != 1 || m.cfgForm.Repos[0].EffectiveWatchMode() != store.RepoWatchInclude || f.saveCalls != 0 || !m.IsExpanded("inventory:klarkxy/margo") {
		t.Fatalf("selection not staged: %+v", m.cfgForm.Repos)
	}
	m.cfgForm.Repos[0].Model = "existing"
	m.cfgForm.NewRepoName = "https://github.com/KLARKXY/Margo/pull/7"
	m.cfgForm.NewRepoMode = 2
	if err := m.addRepoDraft(); err != nil {
		t.Fatal(err)
	}
	if len(m.cfgForm.Repos) != 1 || m.cfgForm.Repos[0].Model != "existing" || m.cfgForm.Repos[0].EffectiveWatchMode() != store.RepoWatchInclude || m.repoQuery != "KLARKXY/Margo" {
		t.Fatal("duplicate rewrote the original")
	}
}

func TestPickerManualFallback(t *testing.T) {
	for _, state := range []string{"partial", "failed", "legacy"} {
		t.Run(state, func(t *testing.T) {
			inv := discoveryF58(true)
			inv.State = state
			if state == "legacy" {
				inv = nil
			}
			m, f := repoPickerFixture(t, inv)
			m.cfgForm.NewRepoName = "outside/app"
			m.cfgForm.NewRepoMode = 1
			v := ui.NewTester(m.View, 1164, 1150)
			if !strings.Contains(strings.Join(v.Texts(), " "), m.Text("pickerManual")) {
				t.Fatal("manual fallback unavailable")
			}
			clickLowestButton(t, v, m.Text("cfgAddRepo"))
			v.Frame()
			if len(m.cfgForm.Repos) != 1 || m.cfgForm.Repos[0].Name != "outside/app" || m.cfgForm.Repos[0].EffectiveWatchMode() != store.RepoWatchInclude || f.saveCalls != 0 {
				t.Fatal("manual repository not staged")
			}
		})
	}
}

func TestPickerRoleSummary(t *testing.T) {
	m, _ := repoPickerFixture(t, discoveryF58(true))
	cfg := store.DefaultConfig()
	cfg.Watch.Who = "all"
	for _, tc := range []struct {
		authors []string
		want    string
	}{
		{nil, m.Text("pickerDefaultFilter")},
		{[]string{}, m.Text("repoRolesEmpty")},
		{[]string{"FUTURE_ROLE"}, fmt.Sprintf(m.Text("pickerRoleUnknown"), "FUTURE_ROLE")},
	} {
		cfg.Watch.Authors = tc.authors
		m.cfgForm = newConfigForm(cfg)
		if got := m.repoScopeSummary(); !strings.Contains(got, tc.want) || tc.authors != nil && strings.Contains(got, m.Text("pickerDefaultFilter")) {
			t.Fatalf("roles %v: %s", tc.authors, got)
		}
	}
}

func TestPickerScanAndBlocker(t *testing.T) {
	inv := discoveryF58(true)
	inv.Repos = []api.WatchRepo{
		{Name: "klarkxy/new", Scan: "not_attempted", InScope: true},
		{Name: "klarkxy/restricted", Scan: "blocked", ReadPulls: "no_access", InScope: true},
	}
	m, _ := repoPickerFixture(t, inv)
	m.cfgForm.NewRepoName = "klarkxy/new"
	v := ui.NewTester(m.View, 1164, 950)
	if !v.HasText(m.Text("discovery_not_attempted")) || v.HasText(fmt.Sprintf(m.Text("discoverySuccess"), 0)) {
		t.Fatal("unscanned reported as zero")
	}
	m.cfgForm.NewRepoName = "klarkxy/restricted"
	v.Frame()
	if err := v.Click(m.Text("pickerBlockers")); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if m.manualRepoOpen || m.repoQuery != "klarkxy/restricted" || !m.IsExpanded("inventory:klarkxy/restricted") || !strings.Contains(strings.Join(v.Texts(), " "), m.Text("repoAccess_no_access")) {
		t.Fatal("did not locate denied repository")
	}
}

func TestPickerCloneAndSingleCommit(t *testing.T) {
	for _, raw := range []string{
		"Acme/App.git", "Acme/App.GIT#8", "https://GitHub.com/Acme/App.Git/",
		"https://github.com/Acme/App.git/pull/8/commits/aBc0123?view=1#discussion",
		"https://github.com/Acme/App/pull/8/files/0123456789abcdef0123456789abcdef01234567",
	} {
		if got := pickerRepoName(raw); got != "Acme/App" {
			t.Errorf("%q -> %q", raw, got)
		}
	}
	for _, raw := range []string{
		"Acme/.git", "Acme/..git", "Acme/.git#9", "https://github.com/Acme/.GIT",
		"https://github.com:80/Acme/App.git", "https://github.com.evil/Acme/App.git",
		"https://user@github.com/Acme/App.git", "https://github.com/Acme/App%2egit",
		"https://github.com/Acme/App/pull/7/checks/abc1234", "https://github.com/Acme/App/pull/7/files/no-sha",
		"https://github.com/Acme/App/pull/7/commits/..", "https://github.com/Acme/App/pull/7/commits/abc1234/extra",
		"https://github.com/Acme/App/pull/7/extra/abc1234", "https://github.com/Acme/App/pull/7/files/%61bc1234",
	} {
		if got := pickerRepoName(raw); got != "" {
			t.Errorf("%q -> %q", raw, got)
		}
	}
}

func TestPickerCloneLocatesExistingAndResetsMode(t *testing.T) {
	m, f := repoPickerFixture(t, discoveryF58(true))
	r := store.RepoConfig{Name: "klarkxy/margo", WatchMode: store.RepoWatchInclude}
	m.cfgForm.Repos = []store.RepoConfig{r}
	m.cfgForm.NewRepoName = "https://github.com/Klarkxy/Margo.git"
	m.cfgForm.NewRepoMode = 2
	if err := m.addRepoDraft(); err != nil {
		t.Fatal(err)
	}
	if len(m.cfgForm.Repos) != 1 || m.cfgForm.Repos[0] != r || m.cfgForm.NewRepoMode != 0 || m.repoQuery != "Klarkxy/Margo" || f.saveCalls != 0 {
		t.Fatal("clone reference did not locate and preserve the existing rule")
	}
}

func TestPickerExactMatchKeepsAlternatives(t *testing.T) {
	inv := discoveryF58(true)
	inv.Repos = []api.WatchRepo{
		{Name: "klarkxy/app", Scan: "success", OpenCount: new(int), InScope: true},
		{Name: "klarkxy/app-web", Scan: "not_attempted", InScope: true},
	}
	m, _ := repoPickerFixture(t, inv)
	m.repoQuery = "unrelated"
	m.cfgForm.NewRepoName = "klarkxy/app"
	view := ui.NewTester(m.View, 1164, 950)
	if !view.HasText(fmt.Sprintf(m.Text("discoverySuccess"), 0)) || view.HasText(m.Text("discovery_not_attempted")) {
		t.Fatal("lost exact match status")
	}
	if err := view.Click("klarkxy/app-web"); err != nil {
		t.Fatal(err)
	}
	view.Frame()
	if m.cfgForm.NewRepoName != "klarkxy/app-web" {
		t.Fatal("alternative not selected")
	}
}

func TestPickerRoleChipProjection(t *testing.T) {
	m, _ := repoPickerFixture(t, discoveryF58(true))
	f := &m.cfgForm
	for _, wantDefault := range []bool{false, true} {
		f.WatchAuthors = toggleCSVRole(f.WatchAuthors, "CONTRIBUTOR")
		authors, _, err := f.watchInputs(m.cfgBase)
		label := m.repoScopeSummary()
		if err != nil || (authors == nil) != wantDefault || strings.Contains(label, m.Text("pickerRoleDefault")) != wantDefault || strings.Contains(label, m.Text("pickerDefaultFilter")) != wantDefault {
			t.Fatalf("role summary diverged from staged policy: authors=%v, label=%q, error=%v", authors, label, err)
		}
	}
	f.UseDefaultAuthors = false
	f.WatchAuthors = strings.Join(store.DefaultWatchAuthors(), ", ")
	if strings.Contains(m.repoScopeSummary(), m.Text("pickerRoleDefault")) {
		t.Fatal("explicit roles shown as inherited")
	}
}
