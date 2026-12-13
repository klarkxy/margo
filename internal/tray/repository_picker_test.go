package tray

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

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
	if m.cfgForm.NewRepoName != "klarkxy/margo" || !v.HasText(fmt.Sprintf(m.Text("discoverySuccess"), 0)) || v.HasText(m.Text("cfgRepoPath")) {
		t.Fatalf("wrong selection: %s", m.cfgForm.NewRepoName)
	}
	if err := v.Click(m.Text("repoWatchInclude")); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if v.HasText(m.Text("cfgRepoPath")) {
		t.Fatal("owner already supplies scope")
	}
	clickLowestButton(t, v, m.Text("cfgAddRepo"))
	v.Frame()
	if len(m.cfgForm.Repos) != 1 || m.cfgForm.Repos[0].EffectiveWatchMode() != store.RepoWatchInclude || f.saveCalls != 0 || !m.IsExpanded("inventory:klarkxy/margo") {
		t.Fatalf("selection not staged: %+v", m.cfgForm.Repos)
	}
	m.cfgForm.Repos[0].Path = "/keep"
	m.cfgForm.Repos[0].Model = "existing"
	m.cfgForm.NewRepoName = "https://github.com/KLARKXY/Margo/pull/7"
	m.cfgForm.NewRepoMode = 2
	if err := m.addRepoDraft(); err != nil {
		t.Fatal(err)
	}
	if len(m.cfgForm.Repos) != 1 || m.cfgForm.Repos[0].Path != "/keep" || m.cfgForm.Repos[0].Model != "existing" || m.cfgForm.Repos[0].EffectiveWatchMode() != store.RepoWatchInclude || m.repoQuery != "KLARKXY/Margo" {
		t.Fatal("duplicate rewrote the original")
	}
}

func TestPickerPathAndScopeGate(t *testing.T) {
	m, f := repoPickerFixture(t, discoveryF58(true))
	f.preview = api.WatchPreview{Added: []string{"outside/app"}, RequiresConfirmation: true}
	ready := make(chan struct{}, 8)
	m.Redraw = func() { ready <- struct{}{} }
	wait := func() {
		t.Helper()
		select {
		case <-ready:
		case <-time.After(4 * time.Second):
			t.Fatal("timeout")
		}
	}
	m.PickRepoDirectory = func(name string) (string, error) { return "/repos/other", nil }
	v := ui.NewTester(m.View, 480, 960)
	clickTestFieldPlaceholder(t, v, "owner/repo")
	v.Type("https://github.com/outside/app/pull/3")
	v.Frame()
	if v.HasText(m.Text("pickerBrowse")) {
		t.Fatal("inherit should not need a path")
	}
	if err := v.Click(m.Text("repoWatchInclude")); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if !v.HasText(m.Text("cfgRepoPathNeeded")) || m.addRepoDraft() == nil {
		t.Fatal("missing path allowed")
	}
	if err := v.Click(m.Text("pickerBrowse")); err != nil {
		t.Fatal(err)
	}
	wait()
	v.Frame()
	if m.cfgForm.NewRepoPath != "/repos/other" || !v.HasText(fmt.Sprintf(m.Text("pickerDifferent"), "outside/app")) {
		t.Fatalf("no mismatch warning for %q", m.cfgForm.NewRepoPath)
	}
	clickLowestButton(t, v, m.Text("cfgAddRepo"))
	v.Frame()
	next, err := m.cfgForm.toConfig(f.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(next.Watch.Owners, f.cfg.Watch.Owners) || len(next.Repos) != 1 || next.Repos[0].Path != "/repos/other" || !watchMayExpand(f.cfg, next) {
		t.Fatal("staging changed owner or lost path")
	}
	m.saveForm()
	wait()
	if c := m.autoPostState(); !c.done || !slices.Contains(c.scope.preview.Added, "outside/app") || f.saveCalls != 0 {
		t.Fatal("scope expansion bypassed preview")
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
			m.PickRepoDirectory = nil
			m.cfgForm.NewRepoName = "outside/app"
			m.cfgForm.NewRepoMode = 1
			v := ui.NewTester(m.View, 1164, 1150)
			if !strings.Contains(strings.Join(v.Texts(), " "), m.Text("pickerManual")) || v.HasText(m.Text("pickerBrowse")) {
				t.Fatal("manual fallback unavailable")
			}
			clickTestFieldPlaceholder(t, v, m.Text("cfgRepoPath"))
			v.Type("/repos/app")
			v.Frame()
			if !v.HasText(fmt.Sprintf(m.Text("pickerUnverified"), "outside/app")) {
				t.Fatal("directory is unverified even if basename matches")
			}
			clickLowestButton(t, v, m.Text("cfgAddRepo"))
			v.Frame()
			if len(m.cfgForm.Repos) != 1 || m.cfgForm.Repos[0].Path != "/repos/app" || f.saveCalls != 0 {
				t.Fatal("manual path not staged")
			}
		})
	}
}

func TestPickerRejectLateFolder(t *testing.T) {
	m, _ := repoPickerFixture(t, discoveryF58(true))
	m.cfgForm.NewRepoName = "outside/b"
	m.cfgForm.NewRepoMode = 1
	done := make(chan folderSelection, 1)
	m.folderResult = done
	done <- folderSelection{key: "outside/a", adding: true, path: "/old", edit: m.cfgEditRev, revision: m.cfgRevision}
	m.consumeFolderSelection()
	if m.cfgForm.NewRepoPath != "" || m.folderResult != nil {
		t.Fatal("late picker overwrote the new repository")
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

func TestPickerExcludedEntryDoesNotPersistHiddenPath(t *testing.T) {
	m, _ := repoPickerFixture(t, discoveryF58(true))
	m.cfgForm.NewRepoName = "https://github.com/outside/app"
	m.cfgForm.NewRepoPath = "/hidden"
	m.cfgForm.NewRepoMode = 2
	if err := m.addRepoDraft(); err != nil {
		t.Fatal(err)
	}
	if r := m.cfgForm.Repos[0]; r.Path != "" || r.EffectiveWatchMode() != store.RepoWatchExclude {
		t.Fatal("excluded repository picked up a hidden path")
	}
}
