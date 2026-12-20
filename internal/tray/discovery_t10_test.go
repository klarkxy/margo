package tray

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func discoveryT10Fixture(t *testing.T, cfg store.Config, inv *api.WatchInventory) (*Model, *fakeClient) {
	t.Helper()
	f := &fakeClient{
		status:      api.Status{Language: "en", Version: "dev", APIVersion: api.APIVersion, FormatVersion: state.FormatVersion},
		cfg:         cfg,
		hasCfg:      true,
		inventory:   inv,
		githubLogin: "reviewer[bot]",
	}
	m := NewModel(f)
	m.SetActivePage(PageRepos)
	m.SetWindowVisible(true)
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.syncConfigFormUI()
	return m, f
}

func findRepoConfig(repos []store.RepoConfig, name string) *store.RepoConfig {
	for i := range repos {
		if store.RepoKey(repos[i].Name) == store.RepoKey(name) {
			return &repos[i]
		}
	}
	return nil
}

func TestUIDiscoveryScopeAndRepair(t *testing.T) {
	t.Run("scope order who hints and role tri-state", func(t *testing.T) {
		cfg := store.DefaultConfig()
		cfg.Watch.Owners = []string{"klarkxy"}
		cfg.Watch.Who = "requested"
		m, _ := discoveryT10Fixture(t, cfg, discoveryF58(false))
		m.repoTab, m.advRepoRulesOpen = reposScope, true
		v := ui.NewTester(m.View, 1180, 1400)
		v.Frame()

		_, okOwner := v.Find(m.Text("cfgOwners"))
		who, okWho := v.Find(m.Text("cfgWho"))
		authors, okAuthors := v.Find(m.Text("cfgAuthors"))
		summary, okSummary := v.Find(m.Text("repoScopeSummaryLabel"))
		if okOwner || !okWho || !okAuthors || !okSummary {
			t.Fatalf("missing scope sections: %q", v.Texts())
		}
		if !(who.Y < authors.Y && authors.Y < summary.Y) {
			t.Fatalf("scope sections out of order: who=%v authors=%v summary=%v", who.Y, authors.Y, summary.Y)
		}

		for _, tc := range []struct{ button, hint string }{
			{"whoMine", "whoMineHint"},
			{"whoReq", "whoReqHint"},
			{"discoveryAllAuthors", "whoAllHint"},
		} {
			if err := v.Click(m.Text(tc.button)); err != nil {
				t.Fatal(err)
			}
			v.Frame()
			if !v.HasText(m.Text(tc.hint)) {
				t.Fatalf("who %s missing role-restriction hint: %q", tc.button, v.Texts())
			}
		}

		base := m.cfgBase
		formBase := newConfigForm(base)
		if !m.cfgForm.usesDefaultAuthors() {
			t.Fatal("default roles should start inherited")
		}
		if next, err := m.cfgForm.toConfig(base); err != nil || next.Watch.Authors != nil {
			t.Fatalf("default roles should serialize as nil: %#v, %v", next.Watch.Authors, err)
		}

		if err := v.Click(m.Text("repoRolesCustom")); err != nil {
			t.Fatal(err)
		}
		v.Frame()
		if m.cfgForm.usesDefaultAuthors() {
			t.Fatal("custom roles still reported as default")
		}
		next, err := m.cfgForm.toConfig(base)
		if err != nil || next.Watch.Authors == nil || !slices.Equal(next.Watch.Authors, store.DefaultWatchAuthors()) {
			t.Fatalf("custom roles did not serialize explicitly: %#v, %v", next.Watch.Authors, err)
		}
		change := m.configChange("watch.authors", &formBase)
		change.undo()
		m.stageConfigEdit()
		v.Frame()
		if !m.cfgForm.usesDefaultAuthors() {
			t.Fatal("undo did not restore default role mode")
		}

		if err := v.Click(m.Text("repoRolesNone")); err != nil {
			t.Fatal(err)
		}
		v.Frame()
		if !v.HasText(m.Text("repoRolesEmpty")) || m.cfgForm.usesDefaultAuthors() {
			t.Fatalf("explicit empty roles not shown separately: %q", v.Texts())
		}
		next, err = m.cfgForm.toConfig(base)
		if err != nil || next.Watch.Authors == nil || len(next.Watch.Authors) != 0 {
			t.Fatalf("explicit empty roles not serialized as []: %#v, %v", next.Watch.Authors, err)
		}
		change = m.configChange("watch.authors", &formBase)
		change.undo()
		m.stageConfigEdit()
		v.Frame()
		if !m.cfgForm.usesDefaultAuthors() {
			t.Fatal("undo did not restore default role mode after empty")
		}

		if err := v.Click(m.Text("repoRolesCustom")); err != nil {
			t.Fatal(err)
		}
		v.Frame()
		for _, role := range store.DefaultWatchAuthors() {
			labelKey := map[string]string{"OWNER": "roleOwner", "MEMBER": "roleMember", "COLLABORATOR": "roleCollab"}[role]
			if err := v.Click(m.Text(labelKey)); err != nil {
				t.Fatal(err)
			}
			v.Frame()
			next, err = m.cfgForm.toConfig(base)
			if err != nil || slices.Contains(next.Watch.Authors, role) {
				t.Fatalf("removing %s left it in the draft: %#v, %v", role, next.Watch.Authors, err)
			}
			if err := v.Click(m.Text(labelKey)); err != nil {
				t.Fatal(err)
			}
			v.Frame()
			next, err = m.cfgForm.toConfig(base)
			if err != nil || !slices.Contains(next.Watch.Authors, role) {
				t.Fatalf("restoring %s failed: %#v, %v", role, next.Watch.Authors, err)
			}
		}
		if err := v.Click(m.Text("repoRolesDefault")); err != nil {
			t.Fatal(err)
		}
		v.Frame()
		if !m.cfgForm.usesDefaultAuthors() {
			t.Fatal("switching back to default roles failed")
		}
		if next, err := m.cfgForm.toConfig(base); err != nil || next.Watch.Authors != nil {
			t.Fatalf("default role mode did not return to nil: %#v, %v", next.Watch.Authors, err)
		}

		// Special configurations expand automatically and keep repair entries.
		special := store.DefaultConfig()
		special.Watch.Authors = []string{}
		special.Watch.Owners = []string{"a,b"}
		sm, _ := discoveryT10Fixture(t, special, discoveryF58(false))
		sm.repoTab = reposScope
		sv := ui.NewTester(sm.View, 1180, 1300)
		if !sv.HasText(sm.Text("cfgAuthors")) || !sv.HasText(sm.Text("repoRolesNone")) || !sv.HasText(sm.Text("repoRolesEmpty")) {
			t.Fatalf("special scope config not expanded or repair entry missing: %q", sv.Texts())
		}
		sm.repoTab = reposDiscovery
		sv.Frame()
		if !sv.HasText(sm.Text("repoConfirmOwners")) || !sv.HasText(sm.Text("cfgOwners")) {
			t.Fatalf("owner repair missing from discovery: %q", sv.Texts())
		}
		legacy := store.DefaultConfig()
		legacy.Watch.Authors = []string{"FUTURE_ROLE", "CONTRIBUTOR"}
		lm, _ := discoveryT10Fixture(t, legacy, discoveryF58(false))
		lm.repoTab = reposScope
		lv := ui.NewTester(lm.View, 1180, 1300)
		if !lv.HasText(lm.Text("cfgAuthors")) || !lv.HasText("FUTURE_ROLE") {
			t.Fatalf("legacy role repair entry not visible: %q", lv.Texts())
		}
	})

	t.Run("add repository validation copy config and duplicate locate", func(t *testing.T) {
		cfg := store.DefaultConfig()
		cfg.Watch.Owners = []string{"klarkxy"}
		cfg.Watch.Who = "all"
		cfg.Repos = []store.RepoConfig{{
			Name: "klarkxy/source", WatchMode: store.RepoWatchExclude, Model: "source-model", Effort: "high",
			Intensity: store.IntensityHeavy, Plan: "groups", Language: "ja", Timeout: "20m", IdleTimeout: "2m",
			TokensPerDay: 500_000, MaxLines: 12, InlineMinSeverity: store.InlineMinSeverityMedium, AutoPost: boolPtr(true),
		}}
		m, f := discoveryT10Fixture(t, cfg, discoveryF58(false))
		m.openRepositoryPicker()
		v := ui.NewTester(m.View, 1164, 1200)
		clickTestFieldPlaceholder(t, v, "owner/repo")
		v.Type("marg")
		v.Frame()
		if !v.HasText(m.Text("pickerInvalid")) || !v.HasText("klarkxy/margo") {
			t.Fatalf("invalid bare input lacked inline error or candidates: %q", v.Texts())
		}
		if err := m.addRepoDraft(); err == nil || !strings.Contains(err.Error(), m.Text("pickerInvalid")) {
			t.Fatalf("invalid input was accepted: %v", err)
		}
		if len(m.cfgForm.Repos) != 1 || f.saveCalls != 0 {
			t.Fatalf("invalid input changed the draft or saved: %+v", m.cfgForm.Repos)
		}

		m.cfgForm.NewRepoName = "https://git.example/klarkxy/app"
		m.cfgEditRev++
		v.Frame()
		if !v.HasText(m.Text("pickerInvalid")) {
			t.Fatal("unsupported address lacked inline error")
		}
		m.cfgForm.NewRepoName = "https://github.com/Klarkxy/New-App/pull/5"
		m.cfgForm.NewRepoMode = 2
		m.cfgEditRev++
		v.Frame()
		if v.HasText(m.Text("pickerInvalid")) || !v.HasText("Klarkxy/New-App") || !v.HasText(m.Text("pickerRepoOnly")) {
			t.Fatalf("valid PR link did not resolve cleanly: %q", v.Texts())
		}
		if err := v.Click(m.Text("pickerCopyToggle")); err != nil {
			t.Fatal(err)
		}
		v.Frame()
		if !v.HasText(m.Text("pickerCopyHint")) {
			t.Fatalf("copy settings hint missing: %q", v.Texts())
		}
		if err := v.Click("klarkxy/source"); err != nil {
			t.Fatal(err)
		}
		v.Frame()
		if len(m.cfgForm.Repos) != 2 {
			t.Fatalf("copied repository not staged: %+v", m.cfgForm.Repos)
		}
		copied := findRepoConfig(m.cfgForm.Repos, "klarkxy/new-app")
		if copied == nil || copied.Name != "Klarkxy/New-App" || copied.Model != "source-model" || copied.Effort != "high" ||
			copied.Intensity != store.IntensityHeavy || copied.Plan != "groups" || copied.Language != "ja" ||
			copied.Timeout != "20m" || copied.IdleTimeout != "2m" || copied.TokensPerDay != 500_000 || copied.MaxLines != 12 ||
			copied.InlineMinSeverity != store.InlineMinSeverityMedium ||
			copied.AutoPost != nil || copied.EffectiveWatchMode() != store.RepoWatchExclude {
			t.Fatalf("copied repository settings mismatch: %+v", copied)
		}
		if m.manualRepoOpen || m.repoCopyOpen || m.repoQuery != "Klarkxy/New-App" || !m.cfgDirty || f.saveCalls != 0 || len(f.cfg.Repos) != 1 {
			t.Fatalf("copy action staged=%+v dirty=%v saves=%d persisted=%d", m.cfgForm.Repos, m.cfgDirty, f.saveCalls, len(f.cfg.Repos))
		}
		if fields := m.pendingConfigFields(); !slices.ContainsFunc(fields, func(f string) bool { return strings.HasPrefix(f, "repos.") }) {
			t.Fatalf("staged copy not reported as pending change: %v", fields)
		}

		// Rediscovery is independent from applying configuration.
		if err := m.rediscover(t.Context()); err != nil {
			t.Fatal(err)
		}
		if m.refreshProgress().State != "queued" || len(m.cfgForm.Repos) != 2 || !m.cfgDirty || f.saveCalls != 0 {
			t.Fatalf("rediscovery applied or cleared the draft: progress=%+v saves=%d", m.refreshProgress(), f.saveCalls)
		}

		// Duplicate targets locate the existing row instead of creating a second one.
		m.openRepositoryPicker()
		m.cfgForm.NewRepoName = "https://github.com/KLARKXY/new-app/"
		m.cfgForm.NewRepoMode = 1
		m.cfgEditRev++
		v.Frame()
		if !v.HasText(m.Text("pickerLocate")) {
			t.Fatalf("duplicate target did not switch to locate: %q", v.Texts())
		}
		clickLowestButton(t, v, m.Text("pickerLocate"))
		v.Frame()
		if len(m.cfgForm.Repos) != 2 || !strings.EqualFold(m.repoQuery, "klarkxy/new-app") || f.saveCalls != 0 || m.manualRepoOpen {
			t.Fatalf("duplicate add created or overwrote a row: repos=%+v query=%q", m.cfgForm.Repos, m.repoQuery)
		}
		if got := findRepoConfig(m.cfgForm.Repos, "klarkxy/new-app"); got == nil || got.Model != "source-model" || got.EffectiveWatchMode() != store.RepoWatchExclude {
			t.Fatalf("duplicate locate rewrote existing settings: %+v", got)
		}

		// Scope edit and cancel keep the rest of the draft untouched.
		m.openRepositoryPicker()
		m.cfgForm.NewRepoName = "outside/new"
		m.cfgForm.NewRepoMode = 1
		m.cfgEditRev++
		v.Frame()
		if err := v.Click(m.Text("pickerEditScope")); err != nil {
			t.Fatal(err)
		}
		v.Frame()
		if m.repoTab != reposScope || m.cfgForm.NewRepoName != "outside/new" {
			t.Fatal("edit scope lost the pending repository input")
		}
		m.repoTab = reposList
		v.Frame()
		if err := v.Click(m.Text("cancel")); err != nil {
			t.Fatal(err)
		}
		v.Frame()
		if m.manualRepoOpen || m.repoCopyOpen || m.cfgForm.NewRepoName != "" || m.cfgForm.NewRepoMode != 0 || len(m.cfgForm.Repos) != 2 || f.saveCalls != 0 {
			t.Fatalf("cancel did not restore picker state: open=%v name=%q repos=%d saves=%d", m.manualRepoOpen, m.cfgForm.NewRepoName, len(m.cfgForm.Repos), f.saveCalls)
		}
	})

	t.Run("offline legacy and all blocked manual entry", func(t *testing.T) {
		blocked := discoveryF58(false)
		blocked.State = "partial"
		blocked.Summary.Blocked = blocked.Summary.InScope
		for i, r := range blocked.Repos {
			if r.InScope {
				r.Scan, r.ReadPulls = "blocked", "no_access"
				r.LastOpenCount, r.OpenCount = r.OpenCount, nil
				blocked.Repos[i] = r
			}
		}
		for _, tc := range []struct {
			name     string
			inv      *api.WatchInventory
			watchErr error
			pageText string
		}{
			{"offline", discoveryF58(false), api.ErrNotRunning, "serviceOffline"},
			{"legacy", nil, nil, "discoveryLegacy"},
			{"blocked", blocked, nil, "discoveryAllBlocked"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cfg := store.DefaultConfig()
				cfg.Watch.Owners = []string{"klarkxy"}
				m, f := discoveryT10Fixture(t, cfg, tc.inv)
				if tc.watchErr != nil {
					f.watchErr = tc.watchErr
					if _, err := m.Refresh(t.Context()); err != nil {
						t.Fatal(err)
					}
					m.syncConfigFormUI()
				}
				m.openRepositoryPicker()
				m.cfgForm.NewRepoName = "outside/app"
				m.cfgForm.NewRepoMode = 1
				m.cfgEditRev++
				v := ui.NewTester(m.View, 1164, 1100)
				if !v.HasText(m.Text(tc.pageText)) || !strings.Contains(strings.Join(v.Texts(), " "), m.Text("pickerManual")) {
					t.Fatalf("missing state or manual fallback: %q", v.Texts())
				}
				if tc.name == "blocked" {
					m.cfgForm.NewRepoName = "klarkxy/margo"
					m.cfgForm.NewRepoMode = 0
					m.cfgEditRev++
					v.Frame()
					if err := v.Click(m.Text("pickerBlockers")); err != nil {
						t.Fatal(err)
					}
					v.Frame()
					if m.manualRepoOpen || !m.IsExpanded("inventory:klarkxy/margo") || !v.HasText(m.Text("overviewReadDenied")) {
						t.Fatalf("blocked repository did not expose permission reason: %q", v.Texts())
					}
					m.openRepositoryPicker()
					m.cfgForm.NewRepoName, m.cfgForm.NewRepoMode = "outside/app", 1
					m.cfgEditRev++
					v.Frame()
				}
				clickLowestButton(t, v, m.Text("cfgAddRepo"))
				v.Frame()
				if m.cfgForm.NewRepoName != "" || findRepoConfig(m.cfgForm.Repos, "outside/app") == nil || f.saveCalls != 0 || !m.cfgDirty {
					t.Fatalf("manual entry failed: %+v saves=%d", m.cfgForm.Repos, f.saveCalls)
				}
			})
		}
	})

	t.Run("conflict repair keeps sources and explains local paths", func(t *testing.T) {
		cfg := store.Config{
			Watch: store.WatchConfig{Owners: []string{"org"}},
			Repos: []store.RepoConfig{
				{Name: "Org/App", Model: "model-a", Effort: "high", Intensity: store.IntensityLight, Plan: "survey", Language: "zh", AutoPost: boolPtr(true), Watch: true, WatchMode: store.RepoWatchInclude},
				{Name: "org/app", Model: "model-b", Effort: "low", Intensity: store.IntensityHeavy, Plan: "survey", Language: "en", AutoPost: boolPtr(false), WatchMode: store.RepoWatchExclude},
			},
		}
		m := NewModel(&fakeClient{status: api.Status{Language: "en"}})
		m.cfgForm = newConfigForm(cfg)
		var action func()
		v := ui.NewTester(func(c *ui.Context) {
			if next := m.conflictEditor(c, pal(c), "org/app", []int{0, 1}); next != nil {
				action = next
			}
		}, 980, 800)
		texts := strings.Join(v.Texts(), " | ")
		if !strings.Contains(texts, m.Text("repoConflictSources")) || !strings.Contains(texts, `[0] "model-a"`) || !strings.Contains(texts, `[1] "model-b"`) || !strings.Contains(texts, `[0] "true"`) || !strings.Contains(texts, `[1] "false"`) || v.HasText("plan") {
			t.Fatalf("conflict editor missing field candidates or sources: %q", texts)
		}
		for _, label := range []string{`[1] "org/app"`, `[1] "exclude"`, `[1] "model-b"`, `[1] "low"`, `[1] "heavy"`, `[1] "en"`, `[1] "false"`} {
			if err := v.Click(label); err != nil {
				t.Fatalf("select %q: %v", label, err)
			}
			v.Frame()
		}
		choice := m.repositoryChoices("org/app")
		if choice.Name != 2 || choice.Mode != 2 || choice.Model != 2 || choice.Effort != 2 || choice.Intensity != 2 || choice.Language != 2 || choice.AutoPost != 2 {
			t.Fatalf("selections were not retained across frames: %+v", *choice)
		}
		if err := v.Click(m.Text("repoResolve")); err != nil {
			t.Fatal(err)
		}
		v.Frame()
		if action == nil {
			t.Fatal("resolve action missing")
		}
		action()
		if len(m.cfgForm.Repos) != 1 || m.cfgForm.Repos[0].Model != "model-b" || m.cfgForm.Repos[0].Effort != "low" || m.cfgForm.Repos[0].AutoPost == nil || *m.cfgForm.Repos[0].AutoPost || m.cfgForm.Repos[0].EffectiveWatchMode() != store.RepoWatchExclude || len(cfg.Repos) != 2 {
			t.Fatalf("conflict merge mismatch: %+v", m.cfgForm.Repos)
		}
		row := repoRow{Name: "org/app", Owner: "org", Index: 0, Mode: m.cfgForm.Repos[0].EffectiveWatchMode()}
		m.SetExpanded("repo-advanced:org/app:model", true)
		rv := ui.NewTester(func(c *ui.Context) {
			if next := m.repoEditor(c, pal(c), row); next != nil {
				next()
			}
		}, 980, 900)
		pending := strings.Join(rv.Texts(), " | ")
		if !strings.Contains(pending, m.Text("repoResolvedPending")) || !strings.Contains(pending, fmt.Sprintf(m.Text("repoSourceLabel"), 1)) || !strings.Contains(pending, "model-b") {
			t.Fatalf("pending result or field sources missing: %q", pending)
		}

		local := store.Config{Repos: []store.RepoConfig{
			{Name: "D:/legacy/app", Model: "old", WatchMode: store.RepoWatchInclude},
			{Name: "d:/legacy/app", Model: "new", WatchMode: store.RepoWatchExclude},
		}}
		lm := NewModel(&fakeClient{status: api.Status{Language: "en"}})
		lm.cfgForm = newConfigForm(local)
		lv := ui.NewTester(func(c *ui.Context) { lm.conflictEditor(c, pal(c), "D:/legacy/app", []int{0, 1}) }, 960, 700)
		if !lv.HasText(lm.Text("repoConflictLocalPath")) {
			t.Fatalf("local path conflict lacked impact explanation: %q", lv.Texts())
		}
		lm.resolveRepoConflict([]int{0, 1}, repoChoices{Name: 1, Mode: 1, Model: 1, Effort: 1})
		if got := lm.cfgForm.Repos[0].Name; got != "D:/legacy/app" {
			t.Fatalf("local path was silently guessed as %q", got)
		}
		lrow := repoRow{Name: "D:/legacy/app", Index: 0, Mode: lm.cfgForm.Repos[0].EffectiveWatchMode()}
		ruleView := ui.NewTester(func(c *ui.Context) { lm.repoEditor(c, pal(c), lrow) }, 960, 900)
		if !ruleView.HasText(lm.Text("repoLocalPathNotice")) {
			t.Fatalf("local path rule lacked impact explanation: %q", ruleView.Texts())
		}
	})

	t.Run("expand cancel keeps draft exclusions and permissions", func(t *testing.T) {
		base := store.DefaultConfig()
		base.Watch.AutoPost = true
		base.Watch.Who = "all"
		base.Watch.Owners = []string{"klarkxy"}
		base.Repos = []store.RepoConfig{{Name: "klarkxy/margo", WatchMode: store.RepoWatchInclude}}
		for _, tc := range []struct {
			who  string
			want bool
		}{{"mine", false}, {"requested", false}, {"all", false}} {
			next := base
			next.Watch.Who = tc.who
			if got := watchMayExpand(base, next); got != tc.want {
				t.Fatalf("narrowing who all -> %s expand=%v, want %v", tc.who, got, tc.want)
			}
		}
		for _, pair := range [][2]string{{"mine", "requested"}, {"requested", "mine"}, {"mine", "all"}, {"requested", "all"}} {
			prev := base
			prev.Watch.Who = pair[0]
			next := prev
			next.Watch.Who = pair[1]
			if !watchMayExpand(prev, next) {
				t.Fatalf("changing who %s -> %s must stay conservative", pair[0], pair[1])
			}
		}
		narrowedRoles := base
		narrowedRoles.Watch.Authors = []string{"OWNER"}
		if watchMayExpand(base, narrowedRoles) {
			t.Fatal("removing allowed roles is not an expansion")
		}

		inv := discoveryF58(false)
		for i, r := range inv.Repos {
			if r.Name == "klarkxy/margo" {
				r.Scan, r.ReadPulls = "blocked", "no_access"
				inv.Repos[i] = r
			}
		}
		m, f := discoveryT10Fixture(t, base, inv)
		f.preview = api.WatchPreview{Added: []string{"new-org/app"}, UnknownOwners: []string{"new-org"}, RequiresConfirmation: true}
		m.cfgForm.WatchOwners = "klarkxy,new-org"
		m.stageConfigEdit()
		m.saveForm()
		waitPhaseB(t, func() bool { return m.autoPostState().done })
		if f.saveCalls != 0 {
			t.Fatal("expansion bypassed confirmation")
		}
		v := ui.NewTester(m.View, 480, 750)
		texts := strings.Join(v.Texts(), " | ")
		for _, want := range []string{"@reviewer[bot]", fmt.Sprintf(m.Text("discoveryPublishIdentity"), "@reviewer[bot]"), m.Text("discoveryScopeImpact"), m.Text("discoveryAdded"), m.Text("discoveryUnknownOwners"), "new-org"} {
			if !strings.Contains(texts, want) {
				t.Fatalf("confirmation missing %q: %q", want, texts)
			}
		}
		if err := v.Click(m.Text("cancel")); err != nil {
			t.Fatal(err)
		}
		v.Frame()
		if m.confirmAutoPost != nil || f.saveCalls != 0 || !m.cfgDirty || m.cfgForm.WatchOwners != "klarkxy,new-org" {
			t.Fatalf("cancel lost draft or saved: confirm=%v saves=%d dirty=%v owners=%q", m.confirmAutoPost != nil, f.saveCalls, m.cfgDirty, m.cfgForm.WatchOwners)
		}
		if !v.HasText(m.Text("discoveryExcluded") + " 36") {
			t.Fatal(v.Texts())
		}
		m.SetExpanded("inventory:klarkxy/margo", true)
		v.Frame()
		if !v.HasText(m.Text("overviewReadDenied")) {
			t.Fatalf("cancel altered exclusion categories or permission distinction: %q", v.Texts())
		}
	})

	t.Run("remove dialog keeps draft and explains impact", func(t *testing.T) {
		cfg := store.DefaultConfig()
		cfg.Watch.Owners = []string{"klarkxy"}
		cfg.Repos = []store.RepoConfig{{Name: "klarkxy/margo", WatchMode: store.RepoWatchInclude, Model: "m1", Effort: "high"}}
		m, f := discoveryT10Fixture(t, cfg, discoveryF58(false))
		before := store.CloneRepos(m.cfgForm.Repos)
		repo := store.CloneRepoConfig(m.cfgForm.Repos[0])
		m.removeRepo = &repo
		v := ui.NewTester(m.configConfirmDialog, 480, 750)
		texts := strings.Join(v.Texts(), " | ")
		if !strings.Contains(texts, m.Text("discoveryKeep")) || !strings.Contains(texts, m.Text("discoveryRemoveStaged")) || !strings.Contains(texts, m.Text("repoRemovalInherit")) {
			t.Fatalf("remove dialog missing retention impact: %q", texts)
		}
		if err := v.Click(m.Text("cancel")); err != nil {
			t.Fatal(err)
		}
		v.Frame()
		if m.removeRepo != nil || !slices.EqualFunc(m.cfgForm.Repos, before, store.EqualRepoConfig) || f.saveCalls != 0 {
			t.Fatalf("cancel changed repository draft or saved: %+v saves=%d", m.cfgForm.Repos, f.saveCalls)
		}
	})

	t.Run("verification pending hides retry", func(t *testing.T) {
		v := errorPRView("o/r", 7, "failed")
		v.Last.ErrorClass = policy.ErrClassUnverified
		v.VerificationPending = true
		v.Eligible = false
		f := &fakeClient{prs: []engine.PRView{v}, attempts: []engine.AttemptView{*v.Last}}
		m := NewModel(f)
		if _, err := m.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		m.SetWBMode(wbModePRs)
		page := ui.NewTester(m.View, 1180, 760)
		if !page.HasText(m.Text("reason_verification_pending")) || !page.HasText(m.Text("errClass_pr_unverified")) {
			t.Fatalf("verification pending explanation missing: %q", page.Texts())
		}
		for _, key := range []string{"retry", "retryAll", "manualTrigger", "rerun"} {
			if _, ok := page.AccessByRole(ui.RoleButton, m.Text(key)); ok {
				t.Fatalf("verification pending offered unsafe retry action %q", key)
			}
		}
	})
}
