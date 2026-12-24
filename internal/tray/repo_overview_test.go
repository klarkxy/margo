package tray

import (
	"context"
	"errors"
	"fmt"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/store"
)

func overviewFixture(t *testing.T, lang, scenario string) (*Model, *fakeClient) {
	t.Helper()
	cfg := store.DefaultConfig()
	cfg.Watch.Owners = []string{"atlas", "orbit"}
	cfg.Watch.Who = "requested"
	cfg.Repos = []store.RepoConfig{{Name: "orbit/core", WatchMode: store.RepoWatchInclude, TokensPerDay: 500000}, {Name: "atlas/core", WatchMode: store.RepoWatchInclude, TokensPerDay: 12345}}
	inv := discoveryF58(false)
	at := inv.Owners[0].LastCompleteAt
	inv.Repos = nil
	inv.Summary = api.WatchSummary{Discovered: 2, InScope: 2, Success: 2}
	for i, name := range []string{"atlas/core", "orbit/core"} {
		n := []int{7, 323}[i]
		inv.Repos = append(inv.Repos, api.WatchRepo{Name: name, InScope: true, WatchMode: store.RepoWatchInclude, Sources: []string{"owner"}, ScopeReason: "owner", Scan: "success", ReadPulls: "available", WriteReview: "undetermined", OpenCount: &n, LastSuccessAt: at})
	}
	r := &inv.Repos[1]
	switch scenario {
	case "post-unknown", "post-denied", "post-paused":
		cfg.Repos[0].AutoPost = new(true)
		if scenario == "post-denied" {
			r.WriteReview = "no_access"
		}
		inv.Paused = scenario == "post-paused"
	case "invalid-roles":
		cfg.Watch.Authors = []string{"FUTURE_ROLE", "CONTRIBUTOR"}
		cfg.Watch.AutoPost = true
	case "migrated":
		cfg.Routes = []store.RouteConfig{{Name: "migrated", Authors: []string{"MANNEQUIN"}, Action: store.RouteActionReview}}
		cfg.Repos[0].SetWatchMode(store.RepoWatchInclude)
	case "zero":
		*r.OpenCount = 0
	case "old":
		r.Stale = true
		r.LastOpenCount, r.OpenCount = r.OpenCount, nil
		inv.Summary.Success--
	case "denied":
		r.Scan = "blocked"
		r.ReadPulls = "no_access"
		r.OpenCount = nil
		inv.Summary.Success--
		inv.Summary.Blocked++
	case "pending":
		r.Scan = "not_attempted"
		r.OpenCount = nil
		r.LastSuccessAt = nil
		inv.Summary.Success--
	case "paused":
		inv.Paused = true
	case "empty":
		cfg.Watch.Who = ""
		cfg.Watch.Authors = nil
		cfg.Routes = nil
	case "legacy":
		inv = nil
	}
	m, f := discoveryT10Fixture(t, cfg, inv)
	f.mu.Lock()
	f.status.Language = lang
	f.status.WatchedRepos = []string{"atlas/core", "orbit/core"}
	f.mu.Unlock()
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if scenario == "legacy" {
		m.ghAuth.loaded = true
		m.ghAuth.status.VerifiedLogin = "reviewer[bot]"
	}
	m.repoTab = reposList
	if scenario == "draft" {
		m.cfgForm.WatchAutoPost = true
		m.cfgForm.Repos[0].SetWatchMode(store.RepoWatchExclude)
		m.stageConfigEdit()
	}
	if scenario != "list" {
		m.SetExpanded("inventory:orbit/core", true)
	}
	return m, f
}

func TestRepoOverviewShots(t *testing.T) {
	dir := os.Getenv("MARGO_SHOTS")
	if dir == "" {
		t.Skip()
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	for _, lang := range []string{"zh", "en", "ja"} {
		for _, size := range [][2]int{{1164, 751}, {480, 750}} {
			for _, scenario := range []string{"list", "current", "zero", "old", "denied", "pending", "legacy", "paused", "empty", "draft", "post-unknown", "post-denied", "post-paused"} {
				m, _ := overviewFixture(t, lang, scenario)
				w, h := size[0], size[1]
				img := ui.Render(m.View, w, h, 1)
				file, err := os.Create(filepath.Join(dir, fmt.Sprintf("r02-%s-%s-%dx%d.png", lang, scenario, w, h)))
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

func TestRepoOverviewAndScanFacts(t *testing.T) {
	for _, lang := range []string{"zh", "en", "ja"} {
		for _, size := range [][2]int{{1164, 751}, {480, 750}} {
			w, h := size[0], size[1]
			t.Run(fmt.Sprintf("%s-%d", lang, w), func(t *testing.T) {
				m, f := overviewFixture(t, lang, "list")
				m.inventoryFilter = inventoryAll
				v := ui.NewTester(m.View, w, h)
				v.Frame()
				click := func(text string) {
					t.Helper()
					visibleLabel(t, v, text, float32(w), float32(h-28))
					if err := v.Click(text); err != nil {
						t.Fatal(err)
					}
					v.Frame()
					v.Frame()
				}
				clickTestFieldPlaceholder(t, v, m.Text("searchRepos"))
				v.Type("core")
				v.Frame()
				if w > 500 {
					click("atlas/core")
				}
				click("orbit/core")
				m.SetExpanded("repo-advanced:orbit/core:resources", true)
				f.mu.Lock()
				rows := f.inventory.Repos
				rows[0], rows[1] = rows[1], rows[0]
				f.mu.Unlock()
				if _, err := m.Refresh(t.Context()); err != nil {
					t.Fatal(err)
				}
				v.Frame()
				if _, ok := v.AccessByRole(ui.RoleTextField, "orbit/core · "+m.Text("quotaTokensDay")); !ok {
					t.Fatalf("wrong editor after sorting: %q", v.Texts())
				}
				text := strings.Join(v.Texts(), " ")
				if strings.Count(text, "323") != 1 || strings.Contains(text, "OWNER") || strings.Contains(text, "待审 323") || strings.Contains(text, "2026-12-13") {
					t.Fatalf("unexpected overview: %s", text)
				}
				click(m.Text("pickerEditScope"))
				if m.repoTab != reposRoutes {
					t.Fatal("missed rules tab")
				}
				click(m.Text("repoBackToList"))
				if w < 500 {
					click(m.Text("repoBackToList"))
					visibleLabel(t, v, "orbit/core", 480, 722)
				}
				if m.repoQuery != "core" || m.inventoryFilter != inventoryAll || m.cfgDirty || f.saveCalls != 0 {
					t.Fatal("navigation changed filters or configuration")
				}
			})
		}
	}
}

func TestNarrowRepoListRestoresPosition(t *testing.T) {
	m, _ := repoTaskFixture(t, "en")
	m.inventoryFilter, m.repoQuery = inventoryAll, "empty-"
	v := ui.NewTester(m.View, 480, 750)
	v.Frame()
	baselineSettle(t, m, v, nil)
	v.Scroll(230, 460, 0, 180)
	v.Frame()
	v.Frame()
	if m.repoScroll.Y <= 0 {
		t.Fatalf("list did not scroll: %v %v", m.repoScroll, v.Texts())
	}
	const name = "klarkxy/empty-09"
	before := visibleLabel(t, v, name, 480, 722)
	if err := v.Click(name); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	v.Frame()
	if err := v.Click(m.Text("repoBackToList")); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	v.Frame()
	if after := visibleLabel(t, v, name, 480, 722); after.Y != before.Y || m.repoQuery != "empty-" || m.inventoryFilter != inventoryAll {
		t.Fatalf("list moved from %v to %v", before, after)
	}
}

func TestRepoOverviewStates(t *testing.T) {
	for _, scenario := range []string{"current", "zero", "old", "denied", "pending", "legacy", "paused", "empty", "draft"} {
		t.Run(scenario, func(t *testing.T) {
			m, f := overviewFixture(t, "zh", scenario)
			v := ui.NewTester(m.View, 480, 750)
			v.Frame()
			text := strings.Join(v.Texts(), " ")
			want := func(label string) {
				t.Helper()
				if !strings.Contains(text, label) {
					t.Fatalf("missing %q: %s", label, text)
				}
			}
			count := "—"
			switch scenario {
			case "zero":
				count = "0"
			case "old":
				want("323")
				want("2026-12-13")
			case "denied":
				want(m.Text("overviewReadDenied"))
			case "pending":
				want(m.Text("discovery_not_attempted"))
			case "legacy":
				want(m.Text("discoveryLegacy"))
			default:
				count = "323"
			}
			want(m.Text("discoveryColOpen") + " " + count)
			switch scenario {
			case "paused":
				want(m.Text("discoveryPaused"))
			case "empty":
				want(m.Text("repoRuleCoverageNone"))
			case "draft":
				want(m.Text("discoveryCurrent"))
				want(m.Text("discoveryAfter"))
				want(m.Text("overviewLocal"))
				want(m.Text("overviewGitHub"))
				want(m.Text("overviewInactive"))
			case "current":
				if err := v.Click(m.Text("overviewDiagnostics")); err != nil {
					t.Fatal(err)
				}
				v.Frame()
				text = strings.Join(v.Texts(), " ")
				want(m.Text("repoAccess_available"))
				want(m.Text("repoAccess_undetermined"))
				want("2026-12-13")
			}
			if f.saveCalls != 0 {
				t.Fatal("overview saved configuration")
			}
		})
	}
}

func TestRepoOverviewRecovery(t *testing.T) {
	m, _ := discoveryT10Fixture(t, store.DefaultConfig(), discoveryF58(false))
	m.SetExpanded("inventory:klarkxy/margo", true)
	v := ui.NewTester(m.View, 1180, 760)
	v.Frame()
	saved := m.discoverySnapshot()
	m.mu.Lock()
	m.discovery = discoveryRead{err: errors.New("offline")}
	m.mu.Unlock()
	v.Frame()
	if v.HasText(m.Text("pickerEditScope")) {
		t.Fatal("stale editor")
	}
	m.mu.Lock()
	m.discovery = saved
	m.mu.Unlock()
	v.Frame()
	v.Frame()
	if !v.HasText(m.Text("pickerEditScope")) {
		t.Fatal("lost selection after refresh")
	}
}
func TestRepoOverviewDraftScope(t *testing.T) {
	for _, tc := range []struct {
		mode, owners, after string
		active, willWatch   bool
	}{
		{store.RepoWatchExclude, "atlas", store.RepoWatchExclude, false, false},
		{store.RepoWatchInclude, "atlas", store.RepoWatchExclude, true, false},
		{store.RepoWatchExclude, "atlas,orbit", store.RepoWatchInclude, false, true},
	} {
		m, _ := overviewFixture(t, "en", "current")
		m.inventoryFilter = inventoryAll
		m.cfgBase.Repos[0].SetWatchMode(tc.mode)
		m.cfgBase.Watch.AutoPost = true
		m.cfgForm.WatchAutoPost = true
		if !tc.active {
			m.cfgBase.Watch.Owners = []string{"atlas"}
		}
		m.cfgForm.WatchOwners = tc.owners
		m.cfgForm.Repos[0].SetWatchMode(tc.after)
		m.cfgDirty = true
		m.mu.Lock()
		r := &m.discovery.inventory.Repos[1]
		r.WatchMode = tc.mode
		r.InScope = tc.active
		m.discovery.inventory.ConfigRevision = m.cfgRevision
		m.mu.Unlock()
		v := ui.NewTester(m.View, 480, 750)
		v.Frame()
		text := strings.Join(v.Texts(), " ")
		want := m.Text("overviewGitHub")
		if !tc.willWatch {
			want = m.Text("overviewInactive") + " · " + want
		}
		if tc.active != tc.willWatch {
			want = m.Text("discoveryAfter") + " · " + want
		}
		if !strings.Contains(text, want) {
			t.Fatalf("%+v missing %q: %s", tc, want, text)
		}
	}
}

func TestRepoOverviewScopeReasons(t *testing.T) {
	for _, lang := range []string{"zh", "en", "ja"} {
		m, _ := overviewFixture(t, lang, "migrated")
		m.inventoryFilter = inventoryAll

		for _, reason := range []string{"pending_discovery", "config_conflict"} {
			m.mu.Lock()
			r := &m.discovery.inventory.Repos[1]
			r.InScope = false
			r.ScopeReason = reason
			r.WatchMode = ""
			m.mu.Unlock()
			v := ui.NewTester(m.View, 480, 750)
			v.Frame()
			text := strings.Join(v.Texts(), " ")
			want := m.Text("overviewUnknown")
			if reason == "config_conflict" {
				want = m.Text("overviewMode")
			}
			if !strings.Contains(text, want) {
				t.Fatalf("%s %s: %s", lang, reason, text)
			}
		}
	}
}

func TestRepoOverviewActiveRevision(t *testing.T) {
	m, _ := overviewFixture(t, "en", "current")
	m.mu.Lock()
	m.configSnap.ActiveRevision = "previous"
	m.mu.Unlock()
	for _, w := range []int{480, 1164} {
		v := ui.NewTester(m.View, w, 750)
		v.Frame()
		label := fmt.Sprintf(m.Text("repoActiveRevision"), "previous")
		visibleLabel(t, v, label, float32(w), 722)
		if exactTextCount(v.Texts(), label) != 1 || !v.HasText(m.Text("pickerEditScope")) {
			t.Fatalf("missing or repeated revision on %d: %q", w, v.Texts())
		}
	}
}

func TestRepoOverviewFilterRestoresSelection(t *testing.T) {
	m, _ := overviewFixture(t, "en", "current")
	m.SetExpanded("repo-advanced:orbit/core:resources", true)
	v := ui.NewTester(m.View, 1164, 751)
	v.Frame()
	for _, filter := range []bool{true, false} {
		if filter {
			m.inventoryFilter = inventoryExcluded
		} else {
			m.repoQuery = "atlas"
		}
		v.Frame()
		v.Frame()
		if v.HasText(m.Text("pickerEditScope")) {
			t.Fatal("hidden row still has an editor")
		}
		m.inventoryFilter, m.repoQuery = inventoryAll, ""
		v.Frame()
		v.Frame()
		if _, ok := v.AccessByRole(ui.RoleTextField, "orbit/core · "+m.Text("quotaTokensDay")); !ok {
			t.Fatal("lost selection when clearing filter")
		}
	}
}
func TestRepoOverviewWriteLimited(t *testing.T) {
	for _, access := range []string{"no_access", "pending_invitation"} {
		m, _ := overviewFixture(t, "en", "current")
		m.mu.Lock()
		m.discovery.inventory.Repos[1].WriteReview = access
		m.mu.Unlock()
		m.cfgForm.WatchAutoPost = true
		m.stageConfigEdit()
		v := ui.NewTester(m.View, 480, 750)
		v.Frame()
		text := strings.Join(v.Texts(), " ")
		prefix := m.Text("overviewInactive") + " · "
		if !strings.Contains(text, prefix+m.Text("overviewGitHub")) || strings.Contains(text, prefix+m.Text("overviewLocal")) {
			t.Fatalf("%s: %s", access, text)
		}
	}
}

func TestRepoOverviewBlockers(t *testing.T) {
	for _, scenario := range []string{"invalid-roles", "legacy", "paused", "outdated"} {
		t.Run(scenario, func(t *testing.T) {
			m, f := overviewFixture(t, "en", scenario)
			expected := "overviewInvalidRole"
			switch scenario {
			case "legacy":
				f.mu.Lock()
				f.status.Paused = true
				f.status.RepoAccess = []gh.RepoAccess{{Repo: "orbit/core", Reviewer: "reviewer[bot]", ReadPulls: gh.AccessNoAccess, Blocked: true}}
				f.mu.Unlock()
				if _, err := m.Refresh(t.Context()); err != nil {
					t.Fatal(err)
				}
				expected = "overviewReadDenied"
			case "paused":
				m.cfgForm.Repos = append(m.cfgForm.Repos, store.RepoConfig{Name: "new/project", WatchMode: store.RepoWatchInclude})
				m.openRepoList("new/project")
				expected = "discoveryPaused"
			case "outdated":
				m.mu.Lock()
				m.discovery.inventory.ConfigRevision = "previous"
				m.mu.Unlock()
				expected = "discoverySync"
			}
			if scenario != "invalid-roles" {
				m.cfgForm.WatchAutoPost = true
				m.stageConfigEdit()
			}
			v := ui.NewTester(m.View, 480, 750)
			v.Frame()
			text := strings.Join(v.Texts(), " ")
			if !strings.Contains(text, m.Text(expected)) || !strings.Contains(text, m.Text("overviewInactive")+" · "+m.Text("overviewGitHub")) || scenario == "legacy" && !v.HasText(m.Text("discoveryPaused")) {
				t.Fatal(text)
			}
			if scenario == "outdated" {
				visibleLabel(t, v, m.Text(expected), 480, 722)
			}
		})
	}
}

func TestRepoOverviewLegacyBlockedRecheck(t *testing.T) {
	for _, blocked := range []bool{false, true} {
		m, f := overviewFixture(t, "en", "legacy")
		f.mu.Lock()
		f.status.RepoAccess = []gh.RepoAccess{{Repo: "orbit/core", Reviewer: "reviewer[bot]", ReadPulls: gh.AccessUndetermined, WriteReview: gh.AccessUndetermined, Blocked: blocked}}
		f.mu.Unlock()
		if _, err := m.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		m.cfgForm.WatchAutoPost = true
		m.stageConfigEdit()
		v := ui.NewTester(m.View, 480, 750)
		v.Frame()
		text := strings.Join(v.Texts(), " ")
		if !strings.Contains(text, m.Text("overviewGitHub")) || strings.Contains(text, m.Text("overviewInactive")+" · "+m.Text("overviewGitHub")) != blocked || v.HasText(m.Text("overviewReadDenied")) {
			t.Fatalf("blocked=%t: %s", blocked, text)
		}
	}
}

func TestRepoPostPermissionIdentity(t *testing.T) {
	for _, scenario := range []string{"legacy", "denied"} {
		m, f := overviewFixture(t, "en", scenario)
		f.mu.Lock()
		f.status.RepoAccess = []gh.RepoAccess{{Repo: "orbit/core", Reviewer: "reviewer[bot]", ReadPulls: gh.AccessNoAccess, Blocked: true}}
		f.mu.Unlock()
		if _, err := m.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		v := ui.NewTester(m.View, 480, 750)
		v.Frame()
		if !v.HasText(m.Text("overviewReadDenied")) {
			t.Fatal(v.Texts())
		}
		m.mu.Lock()
		m.configSnap.ActiveGitHubUser = "other"
		m.ghAuth.status.VerifiedLogin = "other"
		m.mu.Unlock()
		v.Frame()
		if v.HasText(m.Text("overviewReadDenied")) || strings.Contains(strings.Join(v.Texts(), " "), m.Text("discovery_blocked")) {
			t.Fatal(v.Texts())
		}
	}
}

func TestRepoPendingIdentityKeepsIssues(t *testing.T) {
	m, _ := overviewFixture(t, "en", "denied")
	m.inventoryFilter = inventoryIssues
	rows := []api.WatchRepo{{Name: "orbit/core", ScopeReason: "config_conflict", Scan: "blocked", ReadPulls: "no_access", WriteReview: "no_access", AutoHoldReason: "access_blocked"}, {Name: "orbit/archive", ScopeReason: "archived"}, {Name: "orbit/fork", ScopeReason: "fork"}}
	rows[0].Sources = []string{"config", "blocked"}
	m.discovery.inventory.Repos = rows
	m.discovery.inventory.Summary = api.WatchSummary{InScope: 1, Blocked: 1}
	v := ui.NewTester(m.View, 1164, 751)
	v.Frame()
	if !v.HasText(m.Text("overviewReadDenied")) {
		t.Fatal(v.Texts())
	}
	m.configSnap.ActiveGitHubUser = "another"
	v.Frame()
	v.Frame()
	text := strings.Join(v.Texts(), " ")
	if strings.Contains(text, m.Text("discoveryAllBlocked")) || strings.Contains(text, m.Text("discovery_blocked")) || !m.IsExpanded("inventory:orbit/core") || !strings.Contains(text, m.Text("discovery_config_conflict")) || !v.HasText(m.Text("setupIdentityPending")) || v.HasText(m.Text("overviewReadDenied")) || v.HasText(m.Text("overviewWriteDenied")) {
		t.Fatal(text)
	}
	got := selectInventory(reposWithoutAccount(rows), inventoryIssues, "")
	if got.archived != 1 || got.forks != 1 || len(got.rows) != 1 || rows[0].Scan != "blocked" {
		t.Fatal(got)
	}
}
func TestRepoLegacyFirstVisit(t *testing.T) {
	m, f := overviewFixture(t, "en", "legacy")
	m.ghAuth = gitHubAuthUIState{}
	f.mu.Lock()
	f.status.RepoAccess = []gh.RepoAccess{{Repo: "orbit/core", Reviewer: "reviewer[bot]", ReadPulls: gh.AccessNoAccess, Blocked: true}}
	f.mu.Unlock()
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	v := ui.NewTester(m.View, 480, 750)
	waitPhaseB(t, func() bool { v.Frame(); return v.HasText(m.Text("overviewReadDenied")) })
}

func TestRepoIdentityDuringWebLogin(t *testing.T) {
	m, f := overviewFixture(t, "en", "current")
	c := &ghAuthFakeClient{fakeClient: f}
	m.client = c
	c.auth.VerifiedLogin = "interim"
	c.auth.WebLogin = gh.WebLoginSnapshot{SessionID: "one", State: gh.WebLoginAwaiting}
	m.ensureGitHubAuthStatus()
	waitPhaseB(t, func() bool { m.mu.Lock(); defer m.mu.Unlock(); return m.ghAuth.pollingWeb })
	m.mu.Lock()
	gen := m.ghAuth.gen
	m.mu.Unlock()
	v := ui.NewTester(m.View, 480, 750)
	v.Frame()
	v.Frame()
	m.mu.Lock()
	unchanged := m.ghAuth.gen == gen && m.ghAuth.pollingWeb
	m.mu.Unlock()
	if !unchanged {
		t.Fatal("repository view replaced the active login poll")
	}
	c.mu.Lock()
	c.auth.WebLogin.State = gh.WebLoginSucceeded
	c.auth.VerifiedLogin = "new-login"
	c.cfg.GitHub.User = "new-login"
	c.mu.Unlock()
	waitPhaseB(t, func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return !m.ghAuth.pollingWeb && m.ghAuth.gen == gen && m.ghAuth.status.VerifiedLogin == "new-login" && m.configSnap.ActiveGitHubUser == "new-login"
	})
}

func TestRepoLoginDiscoveryControls(t *testing.T) {
	for _, end := range []gh.WebLoginState{gh.WebLoginSucceeded, gh.WebLoginCanceled} {
		m, _ := overviewFixture(t, "en", "current")
		m.ghAuth = gitHubAuthUIState{loaded: true, importPanelOpen: true, pollingWeb: true}
		m.ghAuth.status.WebLogin.State = gh.WebLoginAwaiting
		v := ui.NewTester(func(c *ui.Context) { m.renderGitHubAccountPanel(c, api.ConfigSnapshot{}) }, 900, 1400)
		for _, pending := range []bool{true, false} {
			if !pending {
				m.ghAuth.status.WebLogin.State = end
				m.ghAuth.pollingWeb = false
			}
			v.Frame()
			if v.HasText(m.Text("ghAuthWaitToImport")) != pending {
				t.Fatal(v.Texts())
			}
			for _, key := range []string{"ghAuthImportDefault", "refresh"} {
				b, ok := v.AccessByRole(ui.RoleButton, m.Text(key))
				if !ok || b.Disabled != pending {
					t.Fatalf("%s pending=%t: %+v", key, pending, b)
				}
			}
		}
	}
}
func TestRepoExcludedPreferencePendingIdentity(t *testing.T) {
	m, _ := overviewFixture(t, "en", "denied")
	m.inventoryFilter = inventoryAll
	r := &m.discovery.inventory.Repos[1]
	r.InScope = false
	r.ScopeReason = "explicit_exclude"
	r.WatchMode = store.RepoWatchExclude
	m.cfgBase.Repos[0].SetWatchMode(store.RepoWatchExclude)
	m.cfgForm.Repos[0].SetWatchMode(store.RepoWatchExclude)
	v := ui.NewTester(m.View, 480, 750)
	v.Frame()
	if !v.HasText(m.Text("overviewReadDenied")) {
		t.Fatal(v.Texts())
	}
	m.configSnap.ActiveGitHubUser = "other"
	v.Frame()
	if !v.HasText(m.Text("repoPostRetained")) || !v.HasText(m.Text("setupIdentityPending")) || v.HasText(m.Text("overviewReadDenied")) {
		t.Fatal(v.Texts())
	}
}

func hasRecoveredReviewAccount(v *ui.Tester, m *Model, login string) bool {
	operations := fmt.Sprintf(m.Text("repoAccessOperations"), m.Text("repoAccess_available"), m.Text("repoAccess_undetermined"))
	for _, text := range v.Texts() {
		if strings.HasPrefix(text, "@"+login+" · ") && strings.Contains(text, operations) && strings.Contains(text, m.Text("repoPostUnknown")) {
			return true
		}
	}
	return false
}

func TestRepoRecoversTemporaryIdentityError(t *testing.T) {
	for _, timeout := range []bool{false, true} {
		t.Run(fmt.Sprintf("timeout=%t", timeout), func(t *testing.T) {
			m, f := overviewFixture(t, "en", "post-unknown")
			c := &ghAuthFakeClient{fakeClient: f, auth: api.GitHubAuthStatus{IdentityError: "temporarily unavailable"}}
			if timeout {
				c.auth = api.GitHubAuthStatus{VerifiedLogin: "previous"}
			}
			m.client = c
			m.ensureGitHubAuthStatus()
			waitPhaseB(t, func() bool {
				st, loaded, _, _, _, _, err := m.gitHubAuthSnapshot()
				return loaded && err == "" && (st.IdentityError != "" || st.VerifiedLogin == "previous")
			})
			if timeout {
				c.mu.Lock()
				c.authErr = context.DeadlineExceeded
				c.mu.Unlock()
			}
			v := ui.NewTester(m.View, 480, 750)
			v.Frame()
			waitPhaseB(t, func() bool {
				m.mu.Lock()
				defer m.mu.Unlock()
				return !m.ghAuth.loading && m.ghAuth.repoRefreshLogin == "reviewer[bot]"
			})
			m.mu.Lock()
			gen := m.ghAuth.gen
			m.mu.Unlock()
			for range 5 {
				v.Frame()
				if !v.HasText(m.Text("setupIdentityPending")) || strings.Contains(strings.Join(v.Texts(), " "), "@reviewer[bot]") {
					t.Fatal("permissions exposed during cooldown")
				}
			}
			m.mu.Lock()
			retried := m.ghAuth.gen != gen
			m.ghAuth.repoRetryAt = time.Now().Add(-time.Second)
			m.mu.Unlock()
			if retried {
				t.Fatal("redraw retried during cooldown")
			}
			c.mu.Lock()
			v.Frame()
			c.authErr = nil
			c.auth = api.GitHubAuthStatus{VerifiedLogin: "reviewer[bot]"}
			c.mu.Unlock()
			if !v.HasText(m.Text("setupIdentityPending")) || strings.Contains(strings.Join(v.Texts(), " "), "@reviewer[bot]") {
				t.Fatal(v.Texts())
			}
			waitPhaseB(t, func() bool {
				v.Frame()
				return hasRecoveredReviewAccount(v, m, "reviewer[bot]")
			})
			if m.ActivePage() != PageRepos || f.saveCalls != 0 {
				t.Fatal("recovery changed page or saved configuration")
			}
		})
	}
}

func TestRepoLegacyIdentityRetry(t *testing.T) {
	for _, kind := range []string{"timeout", "identity", "unsupported"} {
		t.Run(kind, func(t *testing.T) {
			m, f := overviewFixture(t, "en", "legacy")
			m.ghAuth = gitHubAuthUIState{}
			c := &ghAuthFakeClient{fakeClient: f}
			m.client = c
			switch kind {
			case "timeout":
				c.authErr = context.DeadlineExceeded
			case "identity":
				c.auth.IdentityError = "temporarily unavailable"
			case "unsupported":
				c.authErr = &api.Error{Status: 404}
			}
			c.status.RepoAccess = []gh.RepoAccess{{Repo: "orbit/core", Reviewer: "old", WriteReview: gh.AccessNoAccess}, {Repo: "orbit/core", Reviewer: "reviewer[bot]", ReadPulls: gh.AccessNoAccess, Blocked: true}}
			if _, err := m.Refresh(t.Context()); err != nil {
				t.Fatal(err)
			}
			v := ui.NewTester(m.View, 480, 750)
			v.Frame()
			waitPhaseB(t, func() bool { m.mu.Lock(); defer m.mu.Unlock(); return m.ghAuth.loaded && !m.ghAuth.loading })
			m.mu.Lock()
			gen := m.ghAuth.gen
			m.mu.Unlock()
			c.mu.Lock()
			c.authErr = nil
			c.auth = api.GitHubAuthStatus{VerifiedLogin: "reviewer[bot]"}
			c.mu.Unlock()
			for range 5 {
				v.Frame()
				if !v.HasText(m.Text("setupIdentityPending")) || v.HasText(m.Text("overviewReadDenied")) || v.HasText(m.Text("overviewWriteDenied")) {
					t.Fatal(v.Texts())
				}
			}
			m.mu.Lock()
			early := m.ghAuth.gen != gen
			m.ghAuth.repoRetryAt = time.Now().Add(-time.Second)
			m.mu.Unlock()
			if early {
				t.Fatal("retried before cooldown")
			}
			v.Frame()
			if kind == "unsupported" {
				m.mu.Lock()
				defer m.mu.Unlock()
				if m.ghAuth.gen != gen {
					t.Fatal("retried unsupported auth route")
				}
				return
			}
			waitPhaseB(t, func() bool { v.Frame(); return v.HasText(m.Text("overviewReadDenied")) })
			if v.HasText(m.Text("overviewWriteDenied")) || !v.HasText(m.Text("repoPostAccount")) || m.ActivePage() != PageRepos {
				t.Fatal(v.Texts())
			}
			m.mu.Lock()
			defer m.mu.Unlock()
			if m.ghAuth.gen != gen+1 {
				t.Fatal("expected exactly one retry")
			}
		})
	}
}

func TestRepoIdentityAfterExternalSetup(t *testing.T) {
	m, f := overviewFixture(t, "en", "post-unknown")
	c := &ghAuthFakeClient{fakeClient: f}
	m.client = c
	c.inventory.Login = ""
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.ensureGitHubAuthStatus()
	waitPhaseB(t, func() bool { _, loaded, _, _, _, _, _ := m.gitHubAuthSnapshot(); return loaded })
	v := ui.NewTester(m.View, 480, 750)
	v.Frame()
	if !v.HasText(m.Text("setupIdentityPending")) {
		t.Fatal(v.Texts())
	}
	c.mu.Lock()
	c.cfg.GitHub.User = "NewBot"
	c.inventory.Login = "newbot"
	c.mu.Unlock()
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	v.Frame()
	c.auth.VerifiedLogin = "newbot"
	c.mu.Unlock()
	if !v.HasText(m.Text("setupIdentityPending")) || strings.Contains(strings.Join(v.Texts(), " "), "@newbot") {
		t.Fatal(v.Texts())
	}
	waitPhaseB(t, func() bool {
		v.Frame()
		return hasRecoveredReviewAccount(v, m, "newbot")
	})
	if m.ActivePage() != PageRepos || f.saveCalls != 0 {
		t.Fatal("unexpected navigation or save")
	}
}
