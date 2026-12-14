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
	r := store.RepoConfig{Name: "klarkxy/margo", Path: "/keep", WatchMode: store.RepoWatchInclude}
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

func TestPickerOwnerPathOptional(t *testing.T) {
	m, f := repoPickerFixture(t, discoveryF58(true))
	m.manualRepoOpen = false
	name := "klarkxy/margo"
	m.openRepoList(name)
	m.cfgForm.Repos = []store.RepoConfig{{Name: name, WatchMode: store.RepoWatchInclude}}
	m.PickRepoDirectory = func(string) (string, error) { return "/x", nil }
	view := ui.NewTester(m.View, 1164, 1100)
	edit := func() {
		t.Helper()
		if err := view.Click(m.Text("cfgRepoPath")); err != nil {
			t.Fatal(err)
		}
		view.Frame()
		if view.HasText(m.Text("cfgRepoPathNeeded")) || !view.HasText(m.Text("pickerBrowse")) {
			t.Fatal("optional binding unavailable or marked mandatory")
		}
	}
	edit()
	if err := view.Click(m.Text("pickerBrowse")); err != nil {
		t.Fatal(err)
	}
	waitPhaseB(t, func() bool { view.Frame(); return m.cfgForm.Repos[0].Path == "/x" })
	edit()
	clickTestFieldPlaceholder(t, view, m.Text("cfgRepoPath"))
	view.Key(0, ui.KeyBackspace)
	view.Key(0, ui.KeyBackspace)
	view.Frame()
	if m.cfgForm.Repos[0].Path != "" || view.HasText(m.Text("cfgRepoPathNeeded")) || m.hasMissingWatchedRepoPath() {
		t.Fatalf("cleared optional path treated as required: %q", m.cfgForm.Repos[0].Path)
	}
	view.Key(0, ui.KeyEnter)
	view.Frame()
	cfg, err := m.cfgForm.toConfig(m.cfgBase)
	if err != nil || cfg.Repos[0].Path != "" || f.saveCalls != 0 {
		t.Fatalf("optional binding not cleared in draft: %v", err)
	}
	m.cfgForm.WatchOwners = ""
	view.Frame()
	if !m.hasMissingWatchedRepoPath() || !view.HasText(m.Text("cfgRepoPathNeeded")) {
		t.Fatal("removed owner did not restore mandatory path")
	}
}

func TestPickerFolderCollapseForgetsActiveEditor(t *testing.T) {
	m, f := repoPickerFixture(t, discoveryF58(true))
	key := "klarkxy/margo"
	m.cfgForm.Repos = []store.RepoConfig{{Name: key, WatchMode: store.RepoWatchInclude}}
	m.editingRepoPaths[key] = true
	m.cfgActiveFields["repo.path."+key] = &cfgFieldEdit{value: &m.cfgForm.Repos[0].Path, commit: func() { t.Fatal("unmounted field committed twice") }}
	done := make(chan folderSelection, 1)
	m.folderResult = done
	done <- folderSelection{key: key, path: "/chosen", edit: m.cfgEditRev, revision: m.cfgRevision}
	m.consumeFolderSelection()
	m.flushUnmountedCfgFields()
	if m.cfgForm.Repos[0].Path != "/chosen" || m.editingRepoPaths[key] || !m.cfgDirty || f.saveCalls != 0 {
		t.Fatal("folder selection did not stage just the binding")
	}
}

func TestPickerOptionalPathIdleExit(t *testing.T) {
	for _, exit := range []string{"collapse", "blur", "browseCancel", "browseFromField", "navigate", "enter", "otherDraft"} {
		t.Run(exit, func(t *testing.T) {
			const name = "klarkxy/margo"
			m, f := repoPickerFixture(t, discoveryF58(true))
			m.manualRepoOpen = false
			m.openRepoList(name)
			m.cfgBase.Repos = []store.RepoConfig{{Name: name, WatchMode: store.RepoWatchInclude}}
			m.cfgForm = newConfigForm(m.cfgBase)
			if exit == "otherDraft" {
				m.cfgForm.LimitPerDay = "23"
				m.stageConfigEdit()
			}
			dirty, edit, draft := m.cfgDirty, m.cfgEditRev, m.cfgDraftRev
			picked := false
			m.PickRepoDirectory = func(string) (string, error) {
				if exit == "browseFromField" {
					return "/chosen", nil
				}
				return "", nil
			}
			v := ui.NewTester(m.View, 1164, 1100)
			click := func(key string) {
				t.Helper()
				if err := v.Click(m.Text(key)); err != nil {
					t.Fatal(err)
				}
				v.Frame()
			}
			click("cfgRepoPath")
			if !v.HasText(m.Text("pickerBrowse")) {
				t.Fatal("path editor did not open")
			}
			switch exit {
			case "collapse", "otherDraft":
				click("pickerCollapse")
			case "navigate":
				click("navConfig")
				if m.hasIncompleteWatchedRepo() {
					t.Fatal("navigation left a path gate")
				}
				click("navRepos")
			case "blur", "enter":
				clickTestFieldPlaceholder(t, v, m.Text("cfgRepoPath"))
				if exit == "blur" {
					click("manualAddToggle")
				} else {
					v.Key(0, ui.KeyEnter)
					v.Frame()
				}
			case "browseCancel", "browseFromField":
				if exit == "browseFromField" {
					clickTestFieldPlaceholder(t, v, m.Text("cfgRepoPath"))
				}
				click("pickerBrowse")
				waitPhaseB(t, func() bool { v.Frame(); return m.folderResult == nil })
				picked = exit == "browseFromField"
			}
			v.Frame()
			if m.hasIncompleteWatchedRepo() || m.editingRepoPaths[name] || m.cfgActiveFields["repo.path."+name] != nil || v.HasText(m.Text("pickerBrowse")) || f.saveCalls != 0 {
				t.Fatal("path editor stayed active or blocked auto-post")
			}
			if picked {
				if !m.cfgDirty || m.cfgForm.Repos[0].Path != "/chosen" {
					t.Fatal("blur swallowed browse selection")
				}
				return
			}
			if m.cfgForm.Repos[0].Path != "" || m.cfgDirty != dirty || m.cfgEditRev != edit || m.cfgDraftRev != draft || v.HasText(m.Text("cfgPendingChanges")) != dirty {
				t.Fatal("idle exit altered draft or pending status")
			}
			if dirty && m.cfgForm.LimitPerDay != "23" {
				t.Fatal("unrelated edit lost")
			}
		})
	}
}

func TestPickerRequiredPathStaysBlockedOnCancel(t *testing.T) {
	m, f := repoPickerFixture(t, discoveryF58(true))
	m.manualRepoOpen = false
	m.openRepoList("outside/app")
	m.cfgForm.Repos = []store.RepoConfig{{Name: "outside/app", WatchMode: store.RepoWatchInclude}}
	m.PickRepoDirectory = func(string) (string, error) { return "", nil }
	v := ui.NewTester(m.View, 1164, 1100)
	if err := v.Click(m.Text("pickerBrowse")); err != nil {
		t.Fatal(err)
	}
	waitPhaseB(t, func() bool { v.Frame(); return m.folderResult == nil })
	if !m.hasIncompleteWatchedRepo() || !v.HasText(m.Text("cfgRepoPathNeeded")) || v.HasText(m.Text("pickerCollapse")) || f.saveCalls != 0 {
		t.Fatal("required path gate bypassed")
	}
}

func TestPickerRevertedPathUnmount(t *testing.T) {
	const name = "klarkxy/margo"
	for _, leave := range []string{"page", "tab", "filter"} {
		t.Run(leave, func(t *testing.T) {
			m, f := repoPickerFixture(t, discoveryF58(true))
			m.manualRepoOpen = false
			m.openRepoList(name)
			m.cfgBase.Repos = []store.RepoConfig{{Name: name, WatchMode: store.RepoWatchInclude}}
			m.cfgForm = newConfigForm(m.cfgBase)
			m.PickRepoDirectory = func(string) (string, error) { return "", nil }
			v := ui.NewTester(m.View, 1164, 1100)
			if err := v.Click(m.Text("cfgRepoPath")); err != nil {
				t.Fatal(err)
			}
			v.Frame()
			clickTestFieldPlaceholder(t, v, m.Text("cfgRepoPath"))
			v.Type("x")
			v.Key(0, ui.KeyBackspace)
			v.Frame()
			if m.cfgForm.Repos[0].Path != "" || m.cfgActiveFields["repo.path."+name] == nil || !m.editingRepoPaths[name] {
				t.Fatal("expected an active reverted edit")
			}
			// Unmount without a preceding pointer-down blur frame.
			switch leave {
			case "page":
				m.SetActivePage(PageConfig)
			case "tab":
				m.repoTab = reposScope
			case "filter":
				m.repoQuery = "other/repo"
			}
			v.Frame()
			v.Frame()
			if m.hasIncompleteWatchedRepo() || m.cfgDirty || v.HasText(m.Text("cfgPendingChanges")) || m.cfgActiveFields["repo.path."+name] != nil {
				t.Fatalf("reverted field left a path gate or pending changes: editing=%v dirty=%v", m.editingRepoPaths, m.cfgDirty)
			}
			// A missing identity must still block, but not a nonexistent path edit.
			m.confirmAutoPost = &autoPostConfirmation{done: true}
			m.enableAutoPost()
			if err := m.confirmAutoPost.enableErr; err == nil || err.Error() != m.Text("discoveryChanged") || f.saveCalls != 0 {
				t.Fatalf("unexpected auto-post gate: %v, writes=%d", err, f.saveCalls)
			}
		})
	}
}

func TestPickerBrowseAfterTyping(t *testing.T) {
	for _, tc := range []struct{ name, choice, want string }{
		{"klarkxy/margo", "/chosen", "/chosen"},
		{"klarkxy/margo", "", "/typed"},
		{"outside/app", "/chosen", "/chosen"},
	} {
		t.Run(tc.name+tc.choice, func(t *testing.T) {
			m, f := repoPickerFixture(t, discoveryF58(true))
			m.manualRepoOpen = false
			m.openRepoList(tc.name)
			m.cfgBase.Repos = []store.RepoConfig{{Name: tc.name, WatchMode: store.RepoWatchInclude}}
			m.cfgForm = newConfigForm(m.cfgBase)
			picked := make(chan string, 1)
			m.PickRepoDirectory = func(name string) (string, error) {
				picked <- name
				return tc.choice, nil
			}
			v := ui.NewTester(m.View, 1164, 1100)
			if !m.cfgForm.repoNeedsPath(m.cfgForm.Repos[0]) {
				if err := v.Click(m.Text("cfgRepoPath")); err != nil {
					t.Fatal(err)
				}
				v.Frame()
			}
			clickTestFieldPlaceholder(t, v, m.Text("cfgRepoPath"))
			v.Type("/typed")
			v.Frame()
			r := visibleLabel(t, v, m.Text("pickerBrowse"), 1164, 1100)
			x, y := r.X+r.W/2, r.Y+r.H/2
			v.Press(x, y)
			v.Frame()
			if !v.HasText(m.Text("pickerBrowse")) || m.folderResult != nil || m.cfgForm.Repos[0].Path != "/typed" {
				t.Fatal("browse or draft did not survive pointer down")
			}
			v.Release(x, y)
			waitPhaseB(t, func() bool { v.Frame(); return m.folderResult == nil })
			select {
			case got := <-picked:
				if got != tc.name {
					t.Fatalf("picker target = %q, want %q", got, tc.name)
				}
			default:
				t.Fatal("blur swallowed browse release")
			}
			if got := m.cfgForm.Repos[0].Path; got != tc.want || !m.cfgDirty || m.hasIncompleteWatchedRepo() || m.openRepoPath != "" || f.saveCalls != 0 {
				t.Fatalf("path = %q, want %q staged only", got, tc.want)
			}
		})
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
