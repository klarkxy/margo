package tray

import (
	"fmt"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/store"
)

func TestCompactEmptyInboxAllPRsReturnsToList(t *testing.T) {
	pr := testPRView("o/r", 7)
	m := NewModel(&fakeClient{prs: []engine.PRView{pr}})
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	// The last attention item has cleared while its compact detail is open.
	m.openReview("o/r", 7)
	v := ui.NewTester(m.View, 650, 640)
	if !v.HasText(m.Text("inboxEmpty")) || !v.HasText(m.Text("backToList")) {
		t.Fatal("did not render the empty inbox detail")
	}
	if err := v.Click(m.Text("wbModePRs")); err != nil {
		t.Fatal(err)
	}
	if m.WBMode() != wbModePRs || m.compactDetail || !v.HasText(pr.Title) || v.HasText(m.Text("backToList")) {
		t.Fatalf("All PRs should reveal the list rather than a different detail")
	}
}

func TestJumpToPRDismissesManualReviewWithoutDroppingInput(t *testing.T) {
	first, target := testPRView("o/r", 5), testPRView("elsewhere/target", 7)
	m := NewModel(&fakeClient{prs: []engine.PRView{first, target}})
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	const input = "another/repo#89"
	m.SetActivePage(PageRuns)
	m.enqueueAdvOpen, m.enqueuePR = true, input
	v := ui.NewTester(m.View, 650, 640)
	if !v.HasText(m.Text("qEnqueueBtn")) {
		t.Fatal("manual review panel not open")
	}
	m.JumpToPR("elsewhere/target", 7)
	v.Frame()
	visibleLabel(t, v, target.Title, 650, 640)
	if !v.HasText(m.Text("backToList")) || v.HasText(m.Text("qEnqueueBtn")) || m.enqueuePR != input {
		t.Fatal("PR jump did not dismiss the manual review panel and preserve its draft")
	}
}

func TestNarrowFindingKeepsLongPathAndActionWithinCard(t *testing.T) {
	const width, height = 390, 240
	m := NewModel(&fakeClient{})
	f := finding.Finding{ID: "long-path", Kind: finding.KindBug, Severity: "medium", Title: "Example finding",
		Path: strings.Repeat("long-directory-name/", 18) + "example.go", StartLine: 45, EndLine: 50}
	v := ui.NewTester(func(c *ui.Context) { m.findingCard(c, "", f, true, true) }, width, height)
	path := visibleLabel(t, v, fmt.Sprintf("%s:%d-%d", f.Path, f.StartLine, f.EndLine), width, height)
	action := visibleLabel(t, v, m.Text("publish"), width, height)
	if path.X < 16 || action.X+action.W > width-16+0.5 || path.X+path.W > action.X+0.5 || action.Y >= path.Y+path.H {
		t.Fatalf("long path must truncate inside the header without moving the action: path=%+v action=%+v", path, action)
	}
}

func TestModelPoolControlsOnlyRenderOnPoolsTab(t *testing.T) {
	m, _ := phaseBFixture(t, store.DefaultConfig())
	m.navigate(navModels)
	v := ui.NewTester(m.View, 900, 650)
	label := "+ " + m.Text("poolAddToggle")
	if v.HasText(label) {
		t.Fatal("provider tab should not render the pool controls")
	}
	m.modelTab = modelsPools
	v.Frame()
	var count int
	for _, text := range v.Texts() {
		if text == label {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("pool add control appeared %d times, want one", count)
	}
}

func TestCompactAttentionRowsOpenIntendedPR(t *testing.T) {
	for _, kind := range []string{"draft", "failure"} {
		t.Run(kind, func(t *testing.T) {
			earlier := errorPRView("a/r", 3, "failed-earlier")
			target := errorPRView("o/r", 7, "failed-target")
			f := &fakeClient{prs: []engine.PRView{earlier, target}}
			if kind == "draft" {
				d := draft("compact-attention")
				d.HeadSHA = target.Head
				f.drafts = []store.Draft{d}
				f.attempts = []engine.AttemptView{*target.Last}
			} else {
				f.prs[0].Last.ErrorClass = policy.ErrClassProviderRejected
			}
			m := NewModel(f)
			if _, err := m.Refresh(t.Context()); err != nil {
				t.Fatal(err)
			}
			m.Select("a/r", 3)
			if kind == "draft" {
				m.historyDraft = f.drafts[0].ID
			}
			v := ui.NewTester(m.View, 620, 760)
			if err := v.Click(target.Title); err != nil {
				t.Fatal(err)
			}
			if repo, n := m.Selection(); repo != "o/r" || n != 7 || !m.compactDetail || !v.HasText(m.Text("backToList")) {
				t.Fatalf("attention row selected %s#%d without showing its compact details: %q", repo, n, v.Texts())
			}
			if kind == "draft" && m.historyDraft != "" {
				t.Fatal("draft row left the detail on History")
			}
		})
	}
}

func TestAttentionAccessActionOpensFilteredRepositories(t *testing.T) {
	const repo = "blocked/r"
	cfg := store.DefaultConfig()
	cfg.Repos = []store.RepoConfig{{Name: repo}, {Name: "quiet/r"}}
	m := NewModel(&fakeClient{
		cfg: cfg, hasCfg: true,
		status: api.Status{RepoAccess: []gh.RepoAccess{{Repo: repo, ReadPulls: gh.AccessNoAccess, Blocked: true}}},
	})
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.repoTab = reposRoutes
	v := ui.NewTester(m.View, 650, 720)
	if err := v.Click(repo); err != nil {
		t.Fatal(err)
	}
	if m.ActivePage() != PageRepos || m.repoTab != reposList || m.repoQuery != repo ||
		!v.HasText(repo) || v.HasText("quiet/r") {
		t.Fatalf("action did not open its filtered repository list: %q", v.Texts())
	}
}

func TestRepoScopeEditsStayDraftAcrossTabsUntilApply(t *testing.T) {
	cfg := store.DefaultConfig()
	m, f := phaseBFixture(t, cfg)
	m.navigate(navRepositories)
	m.repoTab = reposRoutes
	v := ui.NewTester(m.View, 1180, 760)
	if err := v.Click("+ " + m.Text("ruleAddToggleNew")); err != nil {
		t.Fatal(err)
	}
	m.cfgForm.NewRouteName = "requested-rule"
	m.cfgForm.NewRouteWho = []string{store.RouteWhoRequested}
	m.cfgForm.NewRouteAction = store.RouteActionReview
	if !m.saveNewRouteDraft() {
		t.Fatal("saveNewRouteDraft returned false")
	}
	v.Frame()
	if err := v.Click(m.Text("repoListTab")); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	calls, persistedRoutes := f.saveCalls, len(f.cfg.Routes)
	f.mu.Unlock()
	if m.repoTab != reposList || !m.cfgDirty || calls != 0 || persistedRoutes != 1 {
		t.Fatalf("moving to Repositories must keep the rule edit staged: dirty=%t calls=%d routes=%d", m.cfgDirty, calls, persistedRoutes)
	}
	clickConfigApply(t, m, v)
	waitPhaseB(t, func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.saveCalls == 1 && len(f.cfg.Routes) == 2
	})
}

func TestWorkbenchSidebarRestoresDraggedWidthAfterResize(t *testing.T) {
	m := NewModel(&fakeClient{})
	v := ui.NewTester(m.View, 1400, 760)
	splitter := func() ui.AccessInfo {
		t.Helper()
		for _, item := range v.AccessAll() {
			if item.Role == ui.RoleSplitter {
				return item
			}
		}
		t.Fatal("missing workbench splitter")
		return ui.AccessInfo{}
	}
	assertSplit := func(want float32) {
		t.Helper()
		got := splitter().Bounds.X
		if got < want-1 || got > want+1 {
			t.Fatalf("splitter x=%v, want %v", got, want)
		}
	}
	drag := func(dx float32) {
		t.Helper()
		bounds := splitter().Bounds
		x, y := bounds.X+bounds.W/2, bounds.Y+bounds.H/2
		v.Press(x, y)
		v.Move(x+dx, y)
		v.Release(x+dx, y)
	}
	assertSplit(380)
	drag(220)
	assertSplit(600)
	v.SetSize(900, 760)
	assertSplit(440)
	drag(40) // An ineffective drag against the limit must not replace 600.
	v.SetSize(650, 760)
	v.SetSize(1400, 760)
	assertSplit(600)
	v.SetSize(900, 760)
	drag(-40) // An actual resize in the narrow wide layout becomes the new preference.
	assertSplit(400)
	v.SetSize(1400, 760)
	assertSplit(400)
}

func TestRepositoryListBadgeCountsOnlyMatchingRows(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Watch.Owners = []string{"team", "other"}
	cfg.Repos = []store.RepoConfig{
		{Name: "team/alpha"}, {Name: "team/beta", WatchMode: store.RepoWatchExclude},
		{Name: "other/one"}, {Name: "other/two"}, {Name: "other/three", WatchMode: store.RepoWatchExclude},
	}
	m, _ := phaseBFixture(t, cfg)
	m.status.WatchedRepos = []string{"team/alpha", "other/one", "other/two"}
	m.navigate(navRepositories)
	v := ui.NewTester(m.View, 1180, 1000)
	count := func(total, watched int) string { return fmt.Sprintf(m.Text("repoListCount"), total, watched) }
	if !v.HasText(count(5, 3)) {
		t.Fatalf("missing initial badge: %q", v.Texts())
	}
	clickTestFieldPlaceholder(t, v, m.Text("searchRepos"))
	v.Type("team/")
	if !v.HasText(count(2, 1)) || v.HasText(count(5, 3)) || v.HasText("other/one") {
		t.Fatalf("filtered badge does not match the displayed cards: %q", v.Texts())
	}
	v.Type("none")
	if !v.HasText(count(0, 0)) || !v.HasText(m.Text("noMatches")) {
		t.Fatalf("empty filter did not show zero matching repositories: %q", v.Texts())
	}
	if err := v.Click(m.Text("clearFilters")); err != nil {
		t.Fatal(err)
	}
	if !v.HasText(count(5, 3)) {
		t.Fatalf("clearing filter did not restore totals: %q", v.Texts())
	}
}
