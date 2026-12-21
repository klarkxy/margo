package tray

import (
	"errors"
	"fmt"
	"image/png"
	"os"
	"path/filepath"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/store"
)

func repoTaskFixture(t *testing.T, lang string) (*Model, *fakeClient) {
	t.Helper()
	cfg := store.DefaultConfig()
	cfg.Watch.Owners = []string{"klarkxy"}
	cfg.Watch.Who = "requested"
	cfg.Repos = []store.RepoConfig{{Name: "klarkxy/margo", WatchMode: store.RepoWatchInclude, TokensPerDay: 500000}}
	m, f := discoveryT10Fixture(t, cfg, discoveryF58(false))
	f.mu.Lock()
	f.status.Language = lang
	f.mu.Unlock()
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	return m, f
}

func TestRepoTaskShots(t *testing.T) {
	dir := os.Getenv("MARGO_SHOTS")
	if dir == "" {
		t.Skip()
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	for _, lang := range []string{"zh", "ja", "en"} {
		for _, size := range [][2]int{{1164, 751}, {480, 750}, {360, 550}} {
			for name, tab := range map[string]int{"filtered": reposList, "list": reposList, "discovery": reposDiscovery, "scope": reposScope, "routes": reposRoutes} {
				m, _ := repoTaskFixture(t, lang)
				m.repoTab = tab
				if name == "filtered" {
					m.inventoryFilter = inventoryIssues
					m.repoResume = &repoReturnState{name: "klarkxy/margo", filter: inventoryIssues}
				}
				w, h := size[0], size[1]
				img := ui.Render(m.View, w, h, 1)
				file, err := os.Create(filepath.Join(dir, fmt.Sprintf("r01-%s-%s-%dx%d.png", lang, name, w, h)))
				if err != nil {
					t.Fatal(err)
				}
				err = png.Encode(file, img)
				if e := file.Close(); e != nil {
					t.Fatal(e)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
		}
	}
}

func TestRepoSettingsTaskNavigation(t *testing.T) {
	t.Run("default model shortcut", func(t *testing.T) {
		m, _ := repoTaskFixture(t, "en")
		m.openRepoSettings("klarkxy/margo", reposScope)
		m.navigate(navModels)
		v := ui.NewTester(m.View, 1164, 751)
		v.Frame()
		if err := v.Click(m.Text("noticeRepairRoutes")); err != nil {
			t.Fatal(err)
		}
		v.Frame()
		if m.ActivePage() != PageRepos || m.repoTab != reposRoutes || v.HasText(m.Text("repoBackToList")) || !v.HasText(m.Text("routesSectionTitle")) {
			t.Fatal("model shortcut missed repository exceptions")
		}
	})
	t.Run("exception return", testRepoTaskReturn)
	t.Run("budget stays with repository", testRepoTaskDraft)
	for _, lang := range []string{"zh", "ja", "en"} {
		t.Run(lang, func(t *testing.T) {
			m, f := repoTaskFixture(t, lang)
			v := ui.NewTester(m.View, 360, 550)
			v.Frame()
			for _, dest := range []struct {
				key string
				tab int
			}{{"repoDiscoveryTab", reposDiscovery}, {"repoScopeTab", reposScope}, {"routesTab", reposRoutes}, {"repoListTab", reposList}} {
				label := m.Text(dest.key)
				visibleLabel(t, v, label, 360, 550)
				if err := v.Click(label); err != nil {
					t.Fatal(err)
				}
				v.Frame()
				if m.repoTab != dest.tab {
					t.Fatalf("%s opened %d, want %d", label, m.repoTab, dest.tab)
				}
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.saveCalls != 0 {
				t.Fatalf("switching tabs saved %d times", f.saveCalls)
			}
		})
	}
	t.Run("field ownership and error destinations", func(t *testing.T) {
		cfg := store.DefaultConfig()
		cfg.People = []store.PersonConfig{{Login: "alice", Effort: "high"}}
		m, _ := discoveryT10Fixture(t, cfg, discoveryF58(false))
		v := ui.NewTester(m.View, 1164, 2100)
		for _, tc := range []struct {
			field string
			tab   int
		}{{"watch.owners", reposDiscovery}, {"watch.who", reposScope}, {"watch.authors", reposScope}, {"routes[0].repos[0]", reposRoutes}} {
			m.navigate(navModels)
			m.jumpToConfigField(tc.field)
			v.Frame()
			if m.ActivePage() != PageRepos || m.repoTab != tc.tab {
				t.Fatalf("%s opened page %v tab %d", tc.field, m.ActivePage(), m.repoTab)
			}
			for key, owner := range map[string]int{"cfgOwners": reposDiscovery, "cfgWho": reposScope, "cfgAuthors": reposScope, "routesSectionTitle": reposRoutes, "cfgPeopleSec": reposRoutes} {
				n := 0
				for _, txt := range v.Texts() {
					if txt == m.Text(key) {
						n++
					}
				}
				if (owner == tc.tab && n != 1) || (owner != tc.tab && n != 0) {
					t.Errorf("%s shows %s %d times", tc.field, key, n)
				}
			}
		}
	})
}

func testRepoTaskDraft(t *testing.T) {
	const repo = "klarkxy/margo"
	const budget = "repos.klarkxy/margo.tokens_per_day"
	m, f := repoTaskFixture(t, "en")
	m.repoQuery, m.inventoryFilter = "margo", inventoryAll
	m.SetExpanded("inventory:"+repo, true)
	m.SetExpanded("repo-advanced:"+repo+":resources", true)
	v := ui.NewTester(m.View, 1164, 1500)
	v.Frame()
	field, ok := v.AccessByRole(ui.RoleTextField, repo+" · "+m.Text("quotaTokensDay"))
	if !ok {
		t.Fatalf("budget missing: %q", v.Texts())
	}
	b := field.Bounds
	v.ClickAt(b.X+b.W/2, b.Y+b.H/2)
	v.Key(ui.Cmd, ui.KeyA)
	v.Type("731000")
	if active, _ := v.TextInputActive(); !active {
		t.Fatal("budget lost focus before navigation")
	}
	click := func(key string) {
		t.Helper()
		if err := v.Click(m.Text(key)); err != nil {
			t.Fatal(err)
		}
		v.Frame()
	}
	click("pickerEditScope")
	click("discoveryAllAuthors")
	click("repoBackToList")
	if m.repoTab != reposList || m.repoQuery != "margo" || m.inventoryFilter != inventoryAll || !m.IsExpanded("inventory:"+repo) {
		t.Fatal("return lost the filtered repository editor")
	}
	assertDraft := func(tokens int64, who string) {
		t.Helper()
		cfg, err := m.cfgForm.toConfig(m.cfgBase)
		row := findRepoConfig(cfg.Repos, repo)
		if err != nil || row == nil || row.TokensPerDay != tokens || cfg.Watch.Who != who {
			t.Fatalf("draft repo=%+v who=%s err=%v", row, cfg.Watch.Who, err)
		}
	}
	assertDraft(731000, "all")
	base := newConfigForm(m.cfgBase)
	for _, key := range []string{"watch.who", budget} {
		change := m.configChange(key, &base)
		if change.undo == nil {
			t.Fatalf("cannot undo %s", key)
		}
		change.undo()
		m.stageConfigEdit()
		v.Frame()
		if key == "watch.who" {
			assertDraft(731000, "requested")
			checkDraftFields(t, m, budget)
		}
	}
	assertDraft(500000, "requested")
	checkDraftFields(t, m)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.saveCalls != 0 {
		t.Fatalf("switch or undo saved %d times", f.saveCalls)
	}
}

func testRepoTaskReturn(t *testing.T) {
	const name = "klarkxy/margo"
	m, _ := repoTaskFixture(t, "zh")
	m.inventoryFilter, m.repoQuery = inventoryAll, "margo"
	m.SetExpanded("repo-advanced:"+name+":resources", true)
	m.SetExpanded("inventory:"+name, true)
	v := ui.NewTester(m.View, 1164, 751)
	v.Frame()
	v.Scroll(600, 480, 0, 90)
	v.Frame()
	pos := visibleLabel(t, v, m.Text("pickerEditRoutes"), 1164, 751)
	if m.repoDetailScroll.Y <= 0 {
		t.Fatal("list did not scroll")
	}
	click := func(key string) {
		t.Helper()
		if err := v.Click(m.Text(key)); err != nil {
			t.Fatal(err)
		}
		v.Frame()
	}
	click("pickerEditRoutes")
	if m.repoTab != reposRoutes {
		t.Fatal("repository shortcut missed exceptions")
	}
	v.SetSize(360, 550)
	v.Frame()
	visibleLabel(t, v, m.Text("repoBackToList"), 360, 550)
	click("repoBackToList")
	v.SetSize(1164, 751)
	v.Frame()
	if got := visibleLabel(t, v, m.Text("pickerEditRoutes"), 1164, 751); got.Y != pos.Y {
		t.Fatalf("shortcut moved from %v to %v", pos, got)
	}
	click("pickerEditRoutes")
	m.mu.Lock()
	m.discovery.inventory.Repos = nil
	m.mu.Unlock()
	m.cfgForm.Repos = nil
	click("repoBackToList")
	if m.repoTab != reposList || m.repoQuery != "" || m.IsExpanded("inventory:"+name) || !v.HasText(fmt.Sprintf(m.Text("repoReturnMissing"), name)) {
		t.Fatalf("missing repository not explained: %q", v.Texts())
	}

	m.mu.Lock()
	m.discovery.inventory = *discoveryF58(false)
	m.mu.Unlock()
	v.Frame()
	if v.HasText(fmt.Sprintf(m.Text("repoReturnMissing"), name)) {
		t.Fatal("stale removal notice")
	}
}

func TestRepoReturnHiddenDraft(t *testing.T) {
	const name = "team/draft"
	m, _ := repoTaskFixture(t, "en")
	m.cfgForm.Repos = append(m.cfgForm.Repos, store.RepoConfig{Name: name, WatchMode: store.RepoWatchInclude})
	m.stageConfigEdit()
	m.repoQuery, m.inventoryFilter = "other", inventoryAll
	m.openRepoSettings(name, reposRoutes)
	v := ui.NewTester(m.View, 360, 550)
	v.Frame()
	if err := v.Click(m.Text("repoBackToList")); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if m.repoQuery != "other" || v.HasText(m.Text("pickerEditRoutes")) {
		t.Fatal("return ignored the saved search")
	}
	if err := v.Click(m.Text("repoShowTarget")); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if !v.HasText(name) || !v.HasText(m.Text("pickerEditRoutes")) {
		t.Fatal("draft editor did not reopen")
	}
}

func TestRepoReturnRefresh(t *testing.T) {
	const name = "team/project"
	for _, offline := range []bool{true, false} {
		t.Run(fmt.Sprintf("offline=%t", offline), func(t *testing.T) {
			inv := discoveryF58(false)
			inv.Repos = []api.WatchRepo{{Name: name, Scan: "failed", InScope: true}}
			m, _ := discoveryT10Fixture(t, store.DefaultConfig(), inv)
			m.repoQuery, m.inventoryFilter = "project", inventoryIssues
			m.SetExpanded("inventory:"+name, true)
			v := ui.NewTester(m.View, 1164, 751)
			v.Frame()
			v.Scroll(600, 480, 0, 70)
			v.Frame()
			pos := visibleLabel(t, v, m.Text("pickerEditRoutes"), 1164, 751)
			click := func(k string) {
				t.Helper()
				if err := v.Click(m.Text(k)); err != nil {
					t.Fatal(err)
				}
				v.Frame()
			}
			click("pickerEditRoutes")
			m.mu.Lock()
			if offline {
				m.discovery = discoveryRead{err: errors.New("offline")}
			} else {
				m.discovery.inventory.Repos = []api.WatchRepo{{Name: name, InScope: true, Scan: "success"}}
			}
			m.mu.Unlock()
			click("repoBackToList")
			if m.repoQuery != "project" || m.inventoryFilter != inventoryIssues || v.HasText(fmt.Sprintf(m.Text("repoReturnMissing"), name)) {
				t.Fatal("return lost filter or reported a false removal")
			}
			if offline {
				m.mu.Lock()
				m.discovery = discoveryRead{inventory: *inv}
				m.mu.Unlock()
				v.Frame()
				v.Frame()
				if got := visibleLabel(t, v, m.Text("pickerEditRoutes"), 1164, 751); got.Y != pos.Y {
					t.Fatalf("position changed %v -> %v", pos, got)
				}
			} else {
				click("repoShowTarget")
				if !v.HasText(name) || !v.HasText(m.Text("pickerEditRoutes")) {
					t.Fatal("target editor hidden")
				}
			}
		})
	}
}
