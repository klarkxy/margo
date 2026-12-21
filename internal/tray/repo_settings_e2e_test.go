package tray

import (
	"context"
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

func repoJourney(t *testing.T, lang string, joined, globalPost bool) (*Model, *fakeClient) {
	t.Helper()
	cfg := store.DefaultConfig()
	cfg.GitHub.User = "reviewer"
	cfg.Watch.Owners = []string{"team"}
	cfg.Watch.Who = "all"
	cfg.Watch.AutoPost = globalPost
	cfg.Model = "p/default"
	cfg.Providers = []store.ProviderConfig{{Name: "p", BaseURL: "https://p.example/v1"}}
	cfg.People = []store.PersonConfig{{Login: "sam", Effort: "low"}}
	cfg.Routes = []store.RouteConfig{
		{Name: "external", Repos: []string{"outside/*"}, Authors: []string{"@guest"}, Model: "p/review"},
		{Name: "depth", Repos: []string{outsideProject}, Authors: []string{"CONTRIBUTOR"}, Effort: "high"},
	}
	cfg.Repos = []store.RepoConfig{
		{Name: "team/core", Watch: true, AutoPost: new(true)},
		{Name: "team/fork", WatchMode: "exclude", AutoPost: new(false)},
		{Name: "team/blocked", WatchMode: "inherit"},
	}
	inv := &api.WatchInventory{
		Login: "reviewer", InventoryVersion: "sample.1", ConfigRevision: "current", State: "complete",
		Owners:  []api.WatchOwner{{Name: "team", State: "complete", Persistence: "ok"}},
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

func journeyClick(t *testing.T, v *ui.Tester, label string) {
	t.Helper()
	if err := v.Click(label); err != nil {
		t.Fatal(err, v.Texts())
	}
	v.Frame()
}

func journeyPreview(t *testing.T, m *Model, v *ui.Tester, f *fakeClient) {
	t.Helper()
	if !m.cfgDirty || f.saveCalls != 0 || m.confirmAutoPost != nil {
		t.Fatal("expected an unsaved draft before Apply")
	}
	clickConfigApply(t, m, v)
	waitPhaseB(t, func() bool { return m.autoPostState().done })
	v.Frame()
	v.Frame()
	if !v.HasText(m.Text("discoveryConfirm")) || !m.cfgDirty || f.saveCalls != 0 {
		t.Fatal("preview must leave the draft unsaved")
	}
}

func journeyConfirm(t *testing.T, m *Model, v *ui.Tester) {
	t.Helper()
	// The footer and the dialog both say Apply. Only the dialog shares a row with Cancel.
	cancel, ok := v.Find(m.Text("cancel"))
	if !ok {
		t.Fatal("missing dialog cancel")
	}
	y := cancel.Y + cancel.H/2
	for _, a := range v.AccessAll() {
		b := a.Bounds
		if a.Role != ui.RoleButton || a.Name != m.Text("cfgApplyChanges") || a.Disabled || !a.Focusable {
			continue
		}
		if b.X >= cancel.X+cancel.W && b.Y <= y && y < b.Y+b.H {
			v.ClickAt(b.X+b.W/2, b.Y+b.H/2)
			return
		}
	}
	t.Fatal("missing enabled confirmation button")
}

type journeyStore struct {
	*fakeClient
	revision string
	attempts []string
}

func (f *journeyStore) Config(context.Context) (api.ConfigSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return api.ConfigSnapshot{Config: f.cfg, Revision: f.revision}, nil
}

func (f *journeyStore) SaveConfig(_ context.Context, cfg store.Config, expected string) (api.ConfigSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.attempts = append(f.attempts, expected)
	if expected != f.revision {
		return api.ConfigSnapshot{}, store.ErrConfigConflict
	}
	f.cfg = cfg
	f.saveCalls++
	f.revision = fmt.Sprintf("saved-%d", f.saveCalls)
	return api.ConfigSnapshot{Config: cfg, Revision: f.revision}, nil
}

func TestRepoSettingsEndToEnd(t *testing.T) {
	t.Run("add and reload", func(t *testing.T) {
		m, f := repoJourney(t, "en", false, true)
		before := f.cfgSnapshot()
		v := ui.NewTester(m.View, 1164, 1500)
		v.Frame()
		journeyClick(t, v, m.Text("cfgAddRepo"))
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
		if repoWatchModeAt(m.cfgForm.NewRepoMode) != store.RepoWatchInherit {
			t.Fatal("expected Follow discovery before choosing Always watch")
		}
		journeyClick(t, v, m.Text("repoWatchInclude"))
		if repoWatchModeAt(m.cfgForm.NewRepoMode) != store.RepoWatchInclude {
			t.Fatal("Always watch did not select explicit inclusion")
		}
		clickLowestButton(t, v, m.Text("cfgAddRepo"))
		v.Frame()
		if m.repoQuery != outsideProject || f.saveCalls != 0 {
			t.Fatal("add did not locate the draft")
		}
		f.preview.Added = []string{outsideProject}
		journeyPreview(t, m, v, f)
		if !reflect.DeepEqual(f.cfgSnapshot(), before) {
			t.Fatal("changed stored configuration before confirmation")
		}
		journeyConfirm(t, m, v)
		waitPhaseB(t, func() bool { v.Frame(); return !m.cfgDirty && m.confirmAutoPost == nil })
		saved := f.cfgSnapshot()
		added := findRepoConfig(saved.Repos, outsideProject)
		if f.saveCalls != 1 || added == nil || added.EffectiveWatchMode() != store.RepoWatchInclude || !reflect.DeepEqual(m.cfgBase, saved) {
			t.Fatal("confirmed repository was not saved exactly once")
		}
		// A service-only change distinguishes a real reload from resetting to the cached form.
		f.mu.Lock()
		f.cfg.Repos = store.CloneRepos(saved.Repos)
		findRepoConfig(f.cfg.Repos, outsideProject).TokensPerDay = 731000
		f.mu.Unlock()
		journeyClick(t, v, m.Text("repoWatchInherit"))
		journeyClick(t, v, m.Text("cfgDiscardReload"))
		if !m.confirmReload || !m.cfgDirty || findRepoConfig(m.cfgForm.Repos, outsideProject).TokensPerDay != 0 {
			t.Fatal("discard skipped the reload confirmation")
		}
		journeyClick(t, v, m.Text("cfgReloadDiscard"))
		waitPhaseB(t, func() bool { v.Frame(); return !m.cfgDirty && !m.confirmReload })
		if findRepoConfig(m.cfgForm.Repos, outsideProject).TokensPerDay != 731000 || !reflect.DeepEqual(m.cfgBase, f.cfgSnapshot()) {
			t.Fatal("reload did not read the latest service configuration")
		}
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
		journeyClick(t, v, m.Text("repoWatchInherit"))
		if !m.cfgDirty || findRepoConfig(m.cfgForm.Repos, outsideProject).EffectiveWatchMode() != store.RepoWatchInherit {
			t.Fatal("follow did not change the draft")
		}
		if !strings.Contains(strings.Join(v.Texts(), " "), "Automatic discovery excludes outside") {
			t.Fatal("missing exit explanation")
		}
		journeyClick(t, v, fmt.Sprintf(m.Text("cfgChangeCount"), 1))
		journeyClick(t, v, m.Text("cfgRevertOne"))
		if m.cfgDirty || v.HasText(m.Text("cfgApplyChanges")) {
			t.Fatal("undo left pending changes")
		}
		if findRepoConfig(m.cfgForm.Repos, outsideProject).WatchMode != "include" || f.saveCalls != 1 {
			t.Fatal("undo lost manual inclusion")
		}
	})
	t.Run("local draft and emergency stop", func(t *testing.T) {
		m, f := repoJourney(t, "en", true, false)
		m.openRepoList(outsideProject)
		v := ui.NewTester(m.View, 1164, 1600)
		v.Frame()
		if err := v.Click(m.Text("overviewLocal")); err != nil {
			t.Fatal(err)
		}
		v.Frame()
		journeyClick(t, v, m.Text("repoResetSettings"))
		journeyClick(t, v, m.Text("repoResetConfirm"))
		if f.saveCalls != 0 {
			t.Fatal("saved before apply")
		}
		clickConfigApply(t, m, v)
		waitPhaseB(t, func() bool { v.Frame(); return !m.cfgDirty })
		checkPost := func(global bool, saves int) {
			t.Helper()
			cfg := f.cfgSnapshot()
			if f.saveCalls != saves || cfg.Watch.AutoPost != global || !reflect.DeepEqual(m.cfgBase, cfg) {
				t.Fatalf("expected global auto-post %t after %d saves", global, saves)
			}
			r := findRepoConfig(cfg.Repos, outsideProject)
			if r == nil || r.TokensPerDay != 0 || r.EffectiveWatchMode() != store.RepoWatchInclude || r.AutoPost == nil || *r.AutoPost {
				t.Fatal("local draft or watch selection was lost")
			}
			if !cfg.EffectiveAutoPost("team/core") || cfg.EffectiveAutoPost("team/fork") || cfg.EffectiveAutoPost("team/blocked") != global ||
				findRepoConfig(cfg.Repos, "team/blocked").AutoPost != nil {
				t.Fatal("changed another repository's publishing policy")
			}
		}
		checkPost(false, 1)
		journeyClick(t, v, m.Text("navConfig"))
		journeyClick(t, v, m.Text("subPublish"))
		journeyClick(t, v, m.Text("cfgAutoPost"))
		waitPhaseB(t, func() bool { return m.autoPostState().done })
		v.Frame()
		checkPost(false, 1)
		journeyClick(t, v, m.Text("cfgAutoPostEnable"))
		waitPhaseB(t, func() bool { v.Frame(); return m.confirmAutoPost == nil && m.cfgBase.Watch.AutoPost })
		checkPost(true, 2)
		journeyClick(t, v, m.Text("cfgStopAutoPost"))
		waitPhaseB(t, func() bool { v.Frame(); return !m.configSaveInFlight() && !m.cfgBase.AnyAutoPostEnabled() })
		saved := f.cfgSnapshot()
		r := findRepoConfig(saved.Repos, outsideProject)
		if f.saveCalls != 3 || saved.AnyAutoPostEnabled() || r.AutoPost == nil || *r.AutoPost || r.WatchMode != "include" {
			t.Fatal("emergency stop lost opt-out or left publishing enabled")
		}
	})
	t.Run("screening and exceptions", func(t *testing.T) {
		m, f := repoJourney(t, "en", true, true)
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
		visibleLabel(t, v, m.Text("routeTryHint"), 1164, 1300)
		enterGuestPreview(t, m, v)
		visibleLabel(t, v, fmt.Sprintf(m.Text("routeMatched"), "#1, #2"), 1164, 1300)
		checkRow := func(key, value, source string) {
			t.Helper()
			label := visibleLabel(t, v, m.Text(key), 1164, 1300)
			for _, text := range []string{value, source} {
				r := visibleLabel(t, v, text, 1164, 1300)
				if r.Y >= label.Y+label.H || r.Y+r.H <= label.Y {
					t.Fatalf("%s is not on the %s row", text, key)
				}
			}
		}
		checkRow("runPreviewModel", "p/review", fmt.Sprintf(m.Text("sourceRoute"), "external"))
		checkRow("runPreviewEffort", m.Text("effortHigh"), fmt.Sprintf(m.Text("sourceRoute"), "depth"))
		if d := decide(); d.Reason != policy.ReasonAuthorNotAllowed || m.cfgDirty || f.saveCalls != 0 {
			t.Fatalf("preview changed screening or configuration: %v", d)
		}
		click("repoBackToList")
		if m.repoQuery != outsideProject || !m.IsExpanded("inventory:"+outsideProject) {
			t.Fatal("lost repository")
		}
		click("pickerEditScope")
		roles := m.Text("roleOwner") + m.Text("pickerRoleSep") + m.Text("roleMember") + m.Text("pickerRoleOr") + m.Text("roleCollab")
		explanation := m.Text("pickerAll") + " " + fmt.Sprintf(m.Text("pickerIntersection"), roles) + " " + m.Text("pickerDefaultFilter") + "\n" + m.Text("pickerRuntime")
		visibleLabel(t, v, explanation, 1164, 1300)
		click("repoRolesAll")
		if v.HasText(explanation) || !strings.Contains(strings.Join(v.Texts(), " "), m.Text("pickerAllRoles")) {
			t.Fatal("scope summary did not change after expanding roles")
		}
		if !v.HasText(m.Text("repoScopeGlobal")) || decide().Action != policy.ActionRun {
			t.Fatal("role expansion missing")
		}
		journeyPreview(t, m, v, f)
		// The scope page stays mounted behind the dialog. Check the complete impact row inside its content area.
		title := visibleLabel(t, v, m.Text("discoveryConfirm"), 1164, 1300)
		cancel := visibleLabel(t, v, m.Text("cancel"), 1164, 1300)
		added := []string{m.Text("roleContrib"), m.Text("roleFirstContrib"), m.Text("roleFirstTimer"), m.Text("roleNone")}
		top := title.Y + title.H
		for _, text := range []string{
			m.Text("impactPR"),
			m.Text("repoScopeGlobal") + " · " + m.Text("cfgAuthors"),
			fmt.Sprintf(m.Text("impactMoreAuthors"), strings.Join(added, m.Text("pickerRoleSep"))),
			m.Text("cfgEffortAuto") + " · OWNER, MEMBER, COLLABORATOR → " + m.Text("pickerAllRoles"),
		} {
			r := visibleLabel(t, v, text, 1164, 1300)
			if r.X < title.X || r.X+r.W > title.X+title.W || r.Y < top || r.Y+r.H > cancel.Y {
				t.Fatalf("%q outside the ordered confirmation content: %+v", text, r)
			}
			top = r.Y + r.H
		}
		click("cancel")
		if m.confirmAutoPost != nil || !m.cfgDirty || f.saveCalls != 0 || decide().Action != policy.ActionRun {
			t.Fatal("cancel saved or discarded edits")
		}
	})
	for _, change := range []string{"identity", "revision"} {
		t.Run(change, func(t *testing.T) {
			_, f := repoJourney(t, "en", true, true)
			const token = "revision-31"
			f.inventory.ConfigRevision = token
			service := &journeyStore{fakeClient: f, revision: token}
			m := NewModel(service)
			m.SetActivePage(PageRepos)
			m.SetWindowVisible(true)
			if _, err := m.Refresh(t.Context()); err != nil {
				t.Fatal(err)
			}
			v := ui.NewTester(m.View, 1164, 1100)
			v.Frame()
			journeyClick(t, v, m.Text("repoScopeTab"))
			journeyClick(t, v, m.Text("repoRolesAll"))
			journeyPreview(t, m, v, f)
			draftRoles := m.cfgForm.WatchAuthors
			if m.autoPostState().scope.preview.Revision != token || len(splitCSV(draftRoles)) != len(knownRoles) {
				t.Fatal("wrong preview revision")
			}
			original, _ := service.Config(t.Context())
			want := original
			if original.Revision != token || len(service.attempts) != 0 {
				t.Fatal("preview unexpectedly wrote configuration")
			}
			if change == "identity" {
				f.mu.Lock()
				f.githubLogin = "second"
				f.mu.Unlock()
			} else {
				// Discovery still serves the preview snapshot while another writer updates the config.
				other := original.Config
				other.Model = "p/external"
				var err error
				want, err = service.SaveConfig(t.Context(), other, original.Revision)
				if err != nil || want.Revision == token {
					t.Fatalf("external write did not advance revision: %v", err)
				}
			}
			if current, _ := service.Config(t.Context()); !reflect.DeepEqual(current, want) || current.Revision == token && change == "revision" {
				t.Fatal("unexpected service state before confirming")
			}
			journeyConfirm(t, m, v)
			waitPhaseB(t, func() bool { return m.autoPostState().enableDone })
			err := m.autoPostState().enableErr
			v.Frame()
			got, _ := service.Config(t.Context())
			if err == nil || !reflect.DeepEqual(got, want) || !m.cfgDirty || m.cfgForm.UseDefaultAuthors || m.cfgForm.WatchAuthors != draftRoles {
				t.Fatalf("lost draft or overwrote configuration: %v", err)
			}
			if change == "revision" {
				if !errors.Is(err, store.ErrConfigConflict) || !slices.Equal(service.attempts, []string{token, token}) || f.saveCalls != 1 || got.Config.Model != "p/external" {
					t.Fatalf("expected rejection of stale token, attempts %v, error %v", service.attempts, err)
				}
			} else if len(service.attempts) != 0 {
				t.Fatal("changed identity reached save")
			}
		})
	}
	t.Run("views", repoJourneyViews)
}

func enterGuestPreview(t *testing.T, m *Model, v *ui.Tester) {
	t.Helper()
	modelSource := fmt.Sprintf(m.Text("sourceRoute"), "external")
	effortSource := fmt.Sprintf(m.Text("sourceRoute"), "depth")
	if v.HasText(modelSource) || v.HasText(effortSource) {
		t.Fatal("rules matched before author or role was supplied")
	}
	for _, a := range v.AccessAll() {
		if a.Role == ui.RoleTextField && a.Placeholder == "@login" && !a.Disabled && !a.Offscreen {
			b := a.Bounds
			v.ClickAt(b.X+b.W/2, b.Y+b.H/2)
			break
		}
	}
	if active, _ := v.TextInputActive(); !active {
		t.Fatal("missing preview author input")
	}
	v.Type("guest")
	v.Frame()
	if !v.HasText(modelSource) || v.HasText(effortSource) {
		t.Fatal("guest should match only the model rule", v.Texts())
	}
	journeyClick(t, v, m.Text("roleContrib"))
	v.Advance(100 * time.Millisecond)
	v.Advance(time.Second)
	v.Frame()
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

type ownerPreviewClient struct {
	*fakeClient
	requestedOwners []string
}

func (f *ownerPreviewClient) PreviewWatch(ctx context.Context, cfg store.Config, revision string) (api.WatchPreview, error) {
	p, err := f.fakeClient.PreviewWatch(ctx, cfg, revision)
	if err != nil {
		return p, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requestedOwners = slices.Clone(cfg.Watch.Owners)
	for _, name := range cfg.Watch.Owners {
		if !slices.ContainsFunc(f.inventory.Owners, func(o api.WatchOwner) bool {
			return strings.EqualFold(o.Name, name) && o.State == "complete" && o.Persistence == "ok"
		}) {
			p.UnknownOwners = append(p.UnknownOwners, name)
		}
	}
	return p, nil
}

func checkRepoWindow(t *testing.T, dir, name, lang string, mode, w, h int) {
	m, f := repoJourney(t, lang, true, true)
	service := &ownerPreviewClient{fakeClient: f}
	m.client = service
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
	click("pickerEditRoutes")
	enterGuestPreview(t, m, v)
	if w == 360 {
		v.Scroll(float32(w)/2, float32(h)*0.7, 0, 160)
		v.Frame()
		v.Advance(100 * time.Millisecond)
		v.Advance(time.Second)
		v.Frame()
	}
	show("preview", fmt.Sprintf(m.Text("routeMatched"), "#1, #2"))
	for _, label := range []string{"p/review", m.Text("effortHigh"), fmt.Sprintf(m.Text("sourceRoute"), "external"), fmt.Sprintf(m.Text("sourceRoute"), "depth")} {
		visibleLabel(t, v, label, float32(w), float32(h)-28)
	}
	click("repoBackToList")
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
	click("repoDiscoveryTab")
	for _, a := range v.AccessAll() {
		if a.Role == ui.RoleTextField && a.Placeholder == "org-or-user" && !a.Disabled && !a.Offscreen && a.Value == "team" {
			b := a.Bounds
			v.ClickAt(b.X+b.W/2, b.Y+b.H/2)
			break
		}
	}
	if active, _ := v.TextInputActive(); !active {
		t.Fatal("source editor did not receive focus")
	}
	v.Key(ui.Cmd, ui.KeyA)
	const rawOwners = "team, TEAM,  missing"
	v.Type(rawOwners)
	v.Frame()
	journeyPreview(t, m, v, f)
	service.mu.Lock()
	owners := slices.Clone(service.requestedOwners)
	service.mu.Unlock()
	if !slices.Equal(owners, []string{"team", "missing"}) {
		t.Fatalf("PreviewWatch received owners %q", owners)
	}
	warning := m.Text("discoveryUnknownOwners") + " · missing · " + m.Text("impactDiscover")
	show("confirm", fmt.Sprintf(m.Text("impactCounts"), "0", "0"), warning)
	visibleLabel(t, v, warning, float32(w), float32(h))
	click("cancel")
	if m.confirmAutoPost != nil || f.saveCalls != 0 || !m.cfgDirty ||
		m.cfgForm.WatchOwners != rawOwners || !slices.Equal(f.cfgSnapshot().Watch.Owners, []string{"team"}) {
		t.Fatal("cancel saved changes or lost the source draft")
	}
}
