package tray

import (
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/store"
)

func inventoryPageFixture(t *testing.T, inv *api.WatchInventory, cfg store.Config, access []gh.RepoAccess) (*Model, *fakeClient) {
	t.Helper()
	auto := true
	cfg.Watch.Owners = []string{"klarkxy"}
	cfg.Repos = []store.RepoConfig{{Name: "klarkxy/margo", WatchMode: store.RepoWatchInclude, TokensPerDay: 500_000, AutoPost: &auto}}
	f := &fakeClient{
		status:    api.Status{Language: "zh", APIVersion: api.APIVersion, Version: "dev", RepoAccess: access},
		cfg:       cfg,
		hasCfg:    true,
		inventory: inv,
		effective: api.EffectiveConfig{Notices: []store.ConfigNotice{
			{Field: "repos[2]", Code: store.NoticeLegacyPathOnlyRepo, Value: "D:/legacy/app"},
			{Field: "routes[0].repos[1]", Code: store.NoticeRoutePathPattern, Value: "D:/workspace/app"},
		}},
	}
	m := NewModel(f)
	m.SetWindowVisible(true)
	m.SetActivePage(PageRepos)
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.syncConfigFormUI()
	return m, f
}

func inventoryRowButton(t *testing.T, v *ui.Tester, name string) ui.AccessInfo {
	t.Helper()
	for _, a := range v.AccessAll() {
		if a.Role == ui.RoleButton && (a.Name == name || strings.HasPrefix(a.Name, name+" ")) {
			return a
		}
	}
	t.Fatalf("missing row button for %q in %q", name, v.Texts())
	return ui.AccessInfo{}
}

func TestUIInventoryNineRows(t *testing.T) {
	const width, height = 1180, 760
	const statusBarTop = 728.0
	m, _ := inventoryPageFixture(t, discoveryF58(false), store.DefaultConfig(), nil)
	v := ui.NewTester(m.View, width, height)
	v.Frame()

	names := []string{
		"klarkxy/ds-dot", "klarkxy/dsh-plugins", "klarkxy/dsh-spaces",
		"klarkxy/empty-01", "klarkxy/empty-02", "klarkxy/empty-03",
		"klarkxy/empty-04", "klarkxy/empty-05", "klarkxy/empty-06",
	}
	counts := []int{1, 1, 1, 0, 0, 0, 0, 0, 0}
	header, ok := v.Find(m.Text("discoveryColOpen"))
	if !ok || header.W <= 0 {
		t.Fatalf("missing open PR header: %+v", header)
	}
	var firstRect ui.Rect
	for i, name := range names {
		r, ok := v.Find(name)
		if !ok || r.W <= 0 || r.H <= 0 || r.X < 0 || r.Y < 0 || r.X+r.W > width || r.Y+r.H > statusBarTop {
			t.Fatalf("row %d %q is not fully visible above the status bar: %+v", i, name, r)
		}
		rowBottom := r.Y + r.H/2 + inventoryRowMinHeight/2
		if rowBottom > statusBarTop {
			t.Fatalf("row %d %q ends below the status bar: bottom=%g", i, name, rowBottom)
		}
		if i == 0 {
			firstRect = r
			if r.Y > 340 {
				t.Fatalf("first data row starts too low: %+v", r)
			}
		}
		btn := inventoryRowButton(t, v, name)
		wantSuffix := fmt.Sprintf(" %d", counts[i])
		if !strings.HasSuffix(btn.Name, wantSuffix) || strings.Contains(btn.Name, "—") {
			t.Fatalf("row %q open PR column = %q, want suffix %q", name, btn.Name, wantSuffix)
		}
	}

	// The open PR column is aligned with its header and shows a confirmed zero.
	one, okOne := v.Find("1")
	zero, okZero := v.Find("0")
	if !okOne || !okZero {
		t.Fatalf("missing open PR labels: one=%v zero=%v", okOne, okZero)
	}
	if math.Abs(float64(one.X-header.X)) > 1 || math.Abs(float64(zero.X-header.X)) > 1 {
		t.Fatalf("open PR column not aligned: header=%+v one=%+v zero=%+v", header, one, zero)
	}
	if math.Abs(float64(one.Y-firstRect.Y)) > 1 {
		t.Fatalf("first open PR count is not on the first row: %+v vs %+v", one, firstRect)
	}
	fourth, _ := v.Find("klarkxy/empty-01")
	if math.Abs(float64(zero.Y-fourth.Y)) > 1 {
		t.Fatalf("first confirmed zero is not on its row: %+v vs %+v", zero, fourth)
	}

	// Search an excluded repository, jump to all known repositories, expand and edit it.
	clickTestFieldPlaceholder(t, v, m.Text("searchRepos"))
	v.Type("DeepSeek")
	v.Frame()
	if m.repoQuery != "DeepSeek" || !v.HasText(m.Text("noMatches")) || !v.HasText(m.Text("discoverySearchAll")) {
		t.Fatalf("watched filter should not match an excluded repository: %q", v.Texts())
	}
	if err := v.Click(m.Text("discoverySearchAll")); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if m.inventoryFilter != inventoryAll || !v.HasText("klarkxy/DeepSeek-Bot") {
		t.Fatalf("all-known filter did not find the excluded repository: %q", v.Texts())
	}
	if err := v.Click("klarkxy/DeepSeek-Bot"); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if err := v.Click(m.Text("repoWatchInclude")); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	deepIdx := -1
	for i, r := range m.cfgForm.Repos {
		if r.Name == "klarkxy/DeepSeek-Bot" {
			deepIdx = i
		}
	}
	if deepIdx < 0 || m.cfgForm.Repos[deepIdx].EffectiveWatchMode() != store.RepoWatchInclude {
		t.Fatalf("editing the filtered excluded row missed its identity: %+v", m.cfgForm.Repos)
	}

	// Clear the filter and edit an existing repository through its original index.
	if err := v.Click("X"); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if err := v.Click(fmt.Sprintf("%s %d", m.Text("discoveryWatched"), 22)); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	clickTestFieldPlaceholder(t, v, m.Text("searchRepos"))
	v.Type("margo")
	v.Frame()
	if err := v.Click("klarkxy/margo"); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if err := v.Click(m.Text("repoAdvancedModel")); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if err := v.Click(m.Text("effortHigh")); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if len(m.cfgForm.Repos) < 2 || m.cfgForm.Repos[0].Name != "klarkxy/margo" || m.cfgForm.Repos[0].Effort != "high" || m.cfgForm.Repos[deepIdx].Name != "klarkxy/DeepSeek-Bot" {
		t.Fatalf("filtered edit did not preserve the original repository identity: %+v", m.cfgForm.Repos)
	}
}

func TestUIInventoryDeniedNoZero(t *testing.T) {
	inv := discoveryF58(false)
	inv.Repos = []api.WatchRepo{{
		Name: "klarkxy/margo", InScope: true, WatchMode: "",
		Sources: []string{"owner"}, ScopeReason: "owner",
		Scan: "blocked", ReadPulls: "no_access", WriteReview: "no_access",
	}}
	inv.Summary = api.WatchSummary{Discovered: 1, InScope: 1, Blocked: 1}
	access := []gh.RepoAccess{{Repo: "klarkxy/margo", ReadPulls: gh.AccessNoAccess, WriteReview: gh.AccessNoAccess, Blocked: true}}
	m, _ := inventoryPageFixture(t, inv, store.DefaultConfig(), access)
	v := ui.NewTester(m.View, 1180, 760)
	v.Frame()
	if !v.HasText("klarkxy/margo") || !v.HasText(m.Text("discovery_blocked")) {
		t.Fatalf("denied repository did not show its blocked state: %q", v.Texts())
	}
	if r, ok := v.Find("0"); ok {
		t.Fatalf("denied repository rendered a zero open PR count: %+v", r)
	}
	header, _ := v.Find(m.Text("discoveryColOpen"))
	dash, ok := v.Find("—")
	if !ok || math.Abs(float64(dash.X-header.X)) > 1 {
		t.Fatalf("denied repository missing open PR placeholder in its column: header=%+v dash=%+v ok=%v", header, dash, ok)
	}
	if v.HasText(m.Text("repoAccessTitle")) {
		t.Fatalf("the repository row should not duplicate the access panel: %q", v.Texts())
	}
	if err := v.Click("klarkxy/margo"); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if !v.HasText(m.Text("repoAccessTitle")) || !v.HasText(m.Text("repoAccess_no_access")) {
		t.Fatalf("opening the blocked repository did not expose repair: %q", v.Texts())
	}
}

func TestUIInventoryNoticesAndEditorRoundTrip(t *testing.T) {
	m, _ := inventoryPageFixture(t, discoveryF58(false), store.DefaultConfig(), nil)
	v := ui.NewTester(m.View, 1180, 2200)
	v.Frame()

	folded := fmt.Sprintf(m.Text("legacyNoticesFold"), 2)
	legacy := fmt.Sprintf(m.Text("noticeLegacyPathOnlyRepo"), "repos[2]", "D:/legacy/app")
	route := fmt.Sprintf(m.Text("noticeRoutePathPattern"), "routes[0].repos[1]", "D:/workspace/app")
	if !v.HasText(folded) || v.HasText(legacy) || v.HasText(route) {
		t.Fatalf("legacy path notices were not folded: %q", v.Texts())
	}
	if err := v.Click(folded); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	for _, want := range []string{legacy, route, "repos[2]", "routes[0].repos[1]", m.Text("noticeRepairAdd"), m.Text("noticeRepairRoutes")} {
		if !v.HasText(want) {
			t.Fatalf("expanded notices missing %q: %q", want, v.Texts())
		}
	}
	if err := v.Click(m.Text("noticeRepairRoutes")); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if m.repoTab != reposRoutes {
		t.Fatalf("route repair path did not open the routes tab: %d", m.repoTab)
	}
	// The add form lives on the repository list, so repairing from another
	// tab must switch back before opening it.
	if err := v.Click(m.Text("noticeRepairAdd")); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if m.repoTab != reposList || !m.manualRepoOpen || !v.HasText(m.Text("pickerInput")) {
		t.Fatalf("notice repair add did not return to the list with the form open: tab=%d open=%v", m.repoTab, m.manualRepoOpen)
	}
	m.manualRepoOpen = false
	v.Frame()

	if err := v.Click("klarkxy/ds-dot"); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if !m.IsExpanded("inventory:klarkxy/ds-dot") {
		t.Fatal("clicking the row did not expand its facts and editor")
	}
	for _, key := range []string{"repoAdvancedModel", "repoAdvancedResources", "repoAdvancedInline"} {
		if err := v.Click(m.Text(key)); err != nil {
			t.Fatal(err)
		}
		v.Frame()
	}
	order := []string{"repoWatchMode", "repoAutoPostLabel", "repoModelLabel", "cfgIntensity", "cfgEffort", "cfgPlan", "cfgLanguage", "quotaTokensDay", "qMaxLines", "cfgTimeout", "qIdleTimeout", "inlineMinSeverityLabel"}
	var lastY float32 = -1
	for _, key := range order {
		r, ok := v.Find(m.Text(key))
		if !ok || r.W <= 0 || r.H <= 0 {
			t.Fatalf("expanded editor missing %q: %q", key, v.Texts())
		}
		if r.Y <= lastY {
			t.Fatalf("editor field %q out of order: y=%g after %g", key, r.Y, lastY)
		}
		lastY = r.Y
	}

	// Explicit exclude and include round-trip on the same repository.
	for _, step := range []struct {
		key  string
		mode string
	}{
		{"repoWatchExclude", store.RepoWatchExclude},
		{"repoWatchInclude", store.RepoWatchInclude},
	} {
		if err := v.Click(m.Text(step.key)); err != nil {
			t.Fatal(err)
		}
		v.Frame()
		found := false
		for _, r := range m.cfgForm.Repos {
			if r.Name == "klarkxy/ds-dot" {
				found = true
				if r.EffectiveWatchMode() != step.mode {
					t.Fatalf("%s: mode = %q, want %q", step.key, r.EffectiveWatchMode(), step.mode)
				}
			}
		}
		if !found {
			t.Fatalf("%s: lost the repository entry", step.key)
		}
	}

	// Removing an override explains the effective source after removal.
	if err := v.Click(m.Text("repoRemoveSettings")); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if m.repoAction == nil || !v.HasText(fmt.Sprintf(m.Text("watchVia"), "klarkxy")) {
		t.Fatalf("remove dialog did not explain the restored account source: %q", v.Texts())
	}
	if err := v.Click(m.Text("cancel")); err != nil {
		t.Fatal(err)
	}
	v.Frame()

	// Draft-only preview rows are labelled apart from the server counts.
	m.cfgForm.Repos = append(m.cfgForm.Repos, store.RepoConfig{Name: "klarkxy/preview-only", WatchMode: store.RepoWatchInclude})
	m.stageConfigEdit()
	v.Frame()
	if !v.HasText(fmt.Sprintf(m.Text("discoveryPreviewRows"), 1)) || !v.HasText("klarkxy/preview-only") ||
		!v.HasText(m.Text("discoveryKnown")+" 58") {
		t.Fatalf("preview row was not labelled apart from server totals: %q", v.Texts())
	}
}
