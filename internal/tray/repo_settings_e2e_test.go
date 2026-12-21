package tray

import (
	"errors"
	"fmt"
	"image/png"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/store"
)

const outsideProject = "outside/project"

func repoJourney(t *testing.T, lang string, joined bool) (*Model, *fakeClient) {
	t.Helper()
	cfg := store.DefaultConfig()
	cfg.GitHub.User = "reviewer"
	cfg.Watch.Owners = []string{"team"}
	cfg.Watch.Who = "all"
	cfg.Watch.AutoPost = true
	cfg.Model = "p/default"
	cfg.Providers = []store.ProviderConfig{{Name: "p", BaseURL: "https://p.example/v1"}}
	cfg.People = []store.PersonConfig{{Login: "sam", Effort: "low"}}
	cfg.Routes = []store.RouteConfig{
		{Name: "external", Repos: []string{"outside/*"}, Model: "p/review"},
		{Name: "depth", Repos: []string{outsideProject}, Effort: "high"},
	}
	cfg.Repos = []store.RepoConfig{
		{Name: "team/core", Watch: true, AutoPost: new(true)},
		{Name: "team/fork", WatchMode: "exclude", AutoPost: new(false)},
		{Name: "team/blocked", WatchMode: "inherit"},
	}
	inv := &api.WatchInventory{
		Login: "reviewer", InventoryVersion: "sample.1", ConfigRevision: "current", State: "complete",
		Owners:  []api.WatchOwner{{Name: "team", State: "complete"}},
		Summary: api.WatchSummary{Discovered: 5, InScope: 3, Success: 1, Blocked: 1, NotAttempted: 1},
		Repos: []api.WatchRepo{
			{Name: "team/core", InScope: true, WatchMode: "include", ScopeReason: "explicit_include", Scan: "success", ReadPulls: "available", OpenCount: new(0), WriteReview: "allowed"},
			{Name: "team/fork", Flags: []string{"fork"}, WatchMode: "exclude", ScopeReason: "explicit_exclude"},
			{Name: "team/archive", Flags: []string{"archived"}, WatchMode: "inherit", ScopeReason: "archived"},
			{Name: "team/blocked", WatchMode: "inherit", ScopeReason: "owner", InScope: true, Scan: "blocked", ReadPulls: "no_access"},
			{Name: "team/long-repository-name-for-checking-line-wrapping-on-narrow-windows", WatchMode: "inherit", ScopeReason: "owner", InScope: true, Scan: "not_attempted", ReadPulls: "undetermined", WriteReview: "undetermined"},
		}}
	for i := range inv.Repos {
		inv.Repos[i].Sources = []string{"owner"}
		if findRepoConfig(cfg.Repos, inv.Repos[i].Name) != nil {
			inv.Repos[i].Sources = append(inv.Repos[i].Sources, "config")
		}
	}
	if joined {
		cfg.Repos = append(cfg.Repos, store.RepoConfig{Name: outsideProject, WatchMode: "include", TokensPerDay: 500000})
		inv.Repos = append(inv.Repos, api.WatchRepo{Name: outsideProject, Sources: []string{"config"}, WatchMode: "include", ScopeReason: "explicit_include", InScope: true, Scan: "success", ReadPulls: "available", OpenCount: new(323), WriteReview: "undetermined"})
		inv.Summary.InScope++
		inv.Summary.Success++
	}
	m, f := discoveryT10Fixture(t, cfg, inv)
	f.status.Language = lang
	f.githubLogin = "reviewer"
	f.preview = api.WatchPreview{Added: []string{}, Removed: []string{}, UnknownOwners: []string{}, RequiresConfirmation: true}
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.syncConfigFormUI()
	m.inventoryFilter = inventoryAll
	return m, f
}

func TestRepoSettingsEndToEnd(t *testing.T) {
	t.Run("add and reload", func(t *testing.T) {
		m, f := repoJourney(t, "en", false)
		before := f.cfgSnapshot()
		m.openRepositoryPicker()
		v := ui.NewTester(m.View, 1164, 1500)
		v.Frame()
		label := visibleLabel(t, v, m.Text("pickerInput"), 1164, 1500)
		for _, a := range v.AccessAll() {
			if a.Role == ui.RoleTextField && a.Bounds.Y > label.Y {
				b := a.Bounds
				v.ClickAt(b.X+b.W/2, b.Y+b.H/2)
				break
			}
		}
		if active, _ := v.TextInputActive(); !active {
			t.Fatal("repository input did not receive focus")
		}
		v.Type(outsideProject)
		v.Frame()
		if m.cfgForm.NewRepoName != outsideProject {
			t.Fatal("typing missed the repository field")
		}
		if err := v.Click(m.Text("discoverySetAlways")); err != nil {
			t.Fatal(err)
		}
		v.Frame()
		clickLowestButton(t, v, m.Text("cfgAddRepo"))
		v.Frame()
		if m.repoQuery != outsideProject || f.saveCalls != 0 {
			t.Fatal("add did not locate the draft")
		}
		f.preview.Added = []string{outsideProject}
		m.saveForm()
		waitPhaseB(t, func() bool { return m.autoPostState().done })
		m.enableAutoPost()
		waitPhaseB(t, func() bool { return m.autoPostState().enableDone })
		if err := m.autoPostState().enableErr; err != nil {
			t.Fatal(err)
		}
		v.Frame()
		if err := m.reloadConfig(t.Context(), m.cfgEditRev); err != nil {
			t.Fatal(err)
		}
		v.Frame()
		got := m.cfgBase
		if f.saveCalls != 1 || !slices.Equal(got.Watch.Owners, []string{"team"}) || len(got.Repos) != 4 {
			t.Fatal("expected one save for a single repository, with team as the only owner")
		}
		if !reflect.DeepEqual(got.People, before.People) || !reflect.DeepEqual(got.Routes, before.Routes) ||
			!slices.Equal(got.Watch.Authors, before.Watch.Authors) || got.Watch.Who != "all" {
			t.Fatal("adding one repository changed unrelated settings")
		}
		for _, old := range before.Repos {
			r := findRepoConfig(got.Repos, old.Name)
			if r == nil || !reflect.DeepEqual(r.AutoPost, old.AutoPost) || r.EffectiveWatchMode() != old.EffectiveWatchMode() {
				t.Fatalf("changed %s", old.Name)
			}
		}
		r := findRepoConfig(m.cfgForm.Repos, outsideProject)
		if r == nil || r.WatchMode != "include" {
			t.Fatal("missing explicit inclusion")
		}
		m.applyRepoWatchMode(r, 0)
		v.Frame()
		if !strings.Contains(strings.Join(v.Texts(), " "), "Automatic discovery excludes outside") {
			t.Fatal("missing exit explanation")
		}
		base := newConfigForm(got)
		m.configChange("repos.outside/project.watch", &base).undo()
		m.stageConfigEdit()
		if findRepoConfig(m.cfgForm.Repos, outsideProject).WatchMode != "include" || f.saveCalls != 1 {
			t.Fatal("undo lost manual inclusion")
		}
	})
	t.Run("local draft and emergency stop", func(t *testing.T) {
		m, f := repoJourney(t, "en", true)
		m.openRepoList(outsideProject)
		v := ui.NewTester(m.View, 1164, 1600)
		v.Frame()
		if err := v.Click(m.Text("overviewLocal")); err != nil {
			t.Fatal(err)
		}
		v.Frame()
		m.openRepoAction(repoReset, *findRepoConfig(m.cfgForm.Repos, outsideProject))
		m.applyRepoAction(m.repoAction)
		for _, global := range []bool{false, true} {
			m.cfgForm.WatchAutoPost = global
			m.stageConfigEdit()
			cfg, err := m.cfgForm.toConfig(m.cfgBase)
			if err != nil {
				t.Fatal(err)
			}
			r := findRepoConfig(cfg.Repos, outsideProject)
			if r.TokensPerDay != 0 || r.WatchMode != "include" || r.AutoPost == nil || cfg.EffectiveAutoPost(outsideProject) || !cfg.EffectiveAutoPost("team/core") || cfg.EffectiveAutoPost("team/fork") || cfg.EffectiveAutoPost("team/blocked") != global {
				t.Fatal("reset or global toggle changed overrides")
			}
		}
		m.saveForm()
		waitPhaseB(t, func() bool { v.Frame(); return !m.cfgDirty })
		if err := m.prepareStopAutoPost()(t.Context()); err != nil {
			t.Fatal(err)
		}
		saved := f.cfgSnapshot()
		r := findRepoConfig(saved.Repos, outsideProject)
		if saved.AnyAutoPostEnabled() || r.AutoPost == nil || *r.AutoPost || r.WatchMode != "include" {
			t.Fatal("emergency stop lost opt-out or left publishing enabled")
		}
	})
	t.Run("screening and exceptions", func(t *testing.T) {
		m, f := repoJourney(t, "en", true)
		m.openRepoList(outsideProject)
		v := ui.NewTester(m.View, 1164, 1300)
		v.Frame()
		click := func(key string) {
			t.Helper()
			if err := v.Click(m.Text(key)); err != nil {
				t.Fatal(err)
			}
			v.Frame()
		}
		decide := func() policy.Decision {
			cfg, err := m.cfgForm.toConfig(m.cfgBase)
			if err != nil {
				t.Fatal(err)
			}
			w, err := store.ResolveWatch(cfg)
			if err != nil {
				t.Fatal(err)
			}
			w.WaitForChecks = false
			now := time.Now()
			return policy.Decide(policy.Input{Now: now, Me: "reviewer", Settings: w, Repo: policy.RepoScope{Watched: true}, Pull: &policy.Observation{State: "open", HeadSHA: "abc", HeadSeenAt: now.Add(-time.Hour), Author: "guest", AuthorAssociation: "CONTRIBUTOR", ReviewersKnown: true}})
		}
		if d := decide(); d.Reason != policy.ReasonAuthorNotAllowed {
			t.Fatal(d)
		}
		click("pickerEditRoutes")
		m.runPreviewAuthor = "guest"
		resolved, err := m.resolveRunPreview()
		if err != nil || resolved.Model.Value != "p/review" || resolved.Effort.Value != "high" || decide().Reason != policy.ReasonAuthorNotAllowed {
			t.Fatalf("exception preview %v %v", resolved, err)
		}
		click("repoBackToList")
		if m.repoQuery != outsideProject || !m.IsExpanded("inventory:"+outsideProject) {
			t.Fatal("lost repository")
		}
		click("pickerEditScope")
		click("repoRolesAll")
		if !v.HasText(m.Text("repoScopeGlobal")) || decide().Action != policy.ActionRun {
			t.Fatal("role expansion missing")
		}
		m.saveForm()
		waitPhaseB(t, func() bool { return m.autoPostState().done })
		v.Frame()
		v.Frame()
		click("cancel")
		if m.confirmAutoPost != nil || !m.cfgDirty || f.saveCalls != 0 || decide().Action != policy.ActionRun {
			t.Fatal("cancel saved or discarded edits")
		}
	})
	for _, change := range []string{"identity", "revision"} {
		t.Run(change, func(t *testing.T) {
			m, f := repoJourney(t, "en", true)
			m.cfgForm.WatchAuthors = strings.Join(knownRoles, ", ")
			m.cfgForm.UseDefaultAuthors = false
			m.stageConfigEdit()
			m.saveForm()
			waitPhaseB(t, func() bool { return m.autoPostState().done })
			f.mu.Lock()
			if change == "identity" {
				f.githubLogin = "second"
			} else {
				f.saveErr = store.ErrConfigConflict
			}
			f.mu.Unlock()
			m.enableAutoPost()
			waitPhaseB(t, func() bool { return m.autoPostState().enableDone })
			err := m.autoPostState().enableErr
			if err == nil || change == "revision" && !errors.Is(err, store.ErrConfigConflict) || f.saveCalls != 0 || !m.cfgDirty {
				t.Fatalf("stale confirmation: %v", err)
			}
		})
	}
	t.Run("views", repoJourneyViews)
}

func repoJourneyViews(t *testing.T) {
	dir := os.Getenv("MARGO_REPO_SETTINGS_SHOTS")
	if dir != "" {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	for _, lang := range []string{"zh", "en", "ja"} {
		for theme, mode := range map[string]int{"light": 1, "dark": 2} {
			for _, size := range [][2]int{{1164, 751}, {480, 750}, {1180, 760}, {360, 550}} {
				w, h := size[0], size[1]
				name := fmt.Sprintf("%s-%s-%dx%d", lang, theme, w, h)
				t.Run(name, func(t *testing.T) { checkRepoWindow(t, dir, name, lang, mode, w, h) })
			}
		}
	}
}

func checkRepoWindow(t *testing.T, dir, name, lang string, mode, w, h int) {
	m, f := repoJourney(t, lang, true)
	m.SetThemeMode(mode)
	v := ui.NewTester(m.View, w, h)
	show := func(state string, want ...string) {
		t.Helper()
		v.Frame()
		v.Frame()
		text := strings.Join(v.Texts(), " ")
		for _, label := range want {
			if !strings.Contains(text, label) {
				t.Fatalf("%s %d %s missing %q in %s", lang, w, state, label, text)
			}
		}
		if dir == "" {
			return
		}
		file, err := os.Create(filepath.Join(dir, name+"-"+state+".png"))
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		if err := png.Encode(file, v.Image()); err != nil {
			t.Fatal(err)
		}
	}
	click := func(key string) {
		t.Helper()
		label := m.Text(key)
		visibleLabel(t, v, label, float32(w), float32(h))
		if err := v.Click(label); err != nil {
			t.Fatal(err)
		}
		v.Frame()
	}
	show("list")
	click("repoDiscoveryTab")
	show("sources", m.Text("cfgOwners"))
	click("repoScopeTab")
	show("scope", m.Text("repoScopeGlobal"))
	click("routesTab")
	show("exceptions", m.Text("routesSectionTitle"))
	click("repoListTab")
	for _, a := range v.AccessAll() {
		if a.Role == ui.RoleTextField {
			b := a.Bounds
			v.ClickAt(b.X+b.W/2, b.Y+b.H/2)
			break
		}
	}
	v.Type("long-repository")
	show("search", "long-repository")
	if m.repoQuery != "long-repository" || v.HasText("team/core") {
		t.Fatal("search did not filter the list")
	}
	m.openRepoList(outsideProject)
	show("detail", m.Text("discoveryColOpen")+" 323", m.Text("repoPostUnknown"))
	m.mu.Lock()
	m.discovery.inventory.Repos = slices.Clone(m.discovery.inventory.Repos)
	m.discovery.inventory.Repos[len(m.discovery.inventory.Repos)-1].WriteReview = "no_access"
	m.mu.Unlock()
	show("denied", m.Text("overviewWriteDenied"))
	m.mu.Lock()
	m.discovery.inventory.Paused = true
	m.mu.Unlock()
	show("paused", m.Text("discoveryPaused"))
	if w <= 480 {
		click("repoBackToList")
		if !v.HasText(m.Text("cfgAddRepo")) {
			t.Fatal("back did not restore list")
		}
	}
	m.openRepoList("team/blocked")
	show("blocked", m.Text("overviewReadDenied"))
	m.cfgForm.WatchOwners = "team, missing"
	m.stageConfigEdit()
	f.preview.UnknownOwners = []string{"missing"}
	f.preview.Added = nil
	m.saveForm()
	waitPhaseB(t, func() bool { return m.autoPostState().done })
	show("confirm", fmt.Sprintf(m.Text("impactCounts"), m.Text("impactUnknown"), "0"))
	click("cancel")
	if m.confirmAutoPost != nil || f.saveCalls != 0 {
		t.Fatal("cancel failed")
	}
}
