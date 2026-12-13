package tray

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func TestWorkbenchTabsKeepManualReviewOnHeaderRow(t *testing.T) {
	m := &Model{status: api.Status{Language: "zh"}}
	view := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Padding(20, 24).Children(func() {
			m.workbenchTabs(c, 3, 2)
		})
	}, 380, 90)
	firstTab := fmt.Sprintf(m.Text("wbModeInbox"), 3)
	var tab *ui.AccessInfo
	for _, access := range view.AccessAll() {
		if access.Name == firstTab {
			copy := access
			tab = &copy
			break
		}
	}
	if tab == nil {
		t.Fatalf("first workbench tab missing: %q", view.Texts())
	}
	button, ok := view.AccessByRole(ui.RoleButton, m.Text("customLinkToggle"))
	if !ok {
		t.Fatalf("manual review button missing: %q", view.Texts())
	}
	tabCenter, buttonCenter := tab.Bounds.Y+tab.Bounds.H/2, button.Bounds.Y+button.Bounds.H/2
	if diff := tabCenter - buttonCenter; diff < -1 || diff > 1 {
		t.Fatalf("manual review button wrapped below the segmented control: tab=%+v button=%+v", tab.Bounds, button.Bounds)
	}
}

func TestRunRecordRowsUseThreeLineLayout(t *testing.T) {
	m := &Model{status: api.Status{Language: "en"}}
	m.SetWindowVisible(true)
	start := time.Date(2030, 1, 2, 3, 4, 5, 0, time.Local)
	attempt := testAttempt("run-layout", "o/r", 7, state.OutcomeFailed)
	attempt.StartedAt = start
	attempt.FinishedAt = start.Add(90 * time.Second)
	attempt.Error = "raw failure"
	const title = "compact row title"
	view := ui.NewTester(func(c *ui.Context) {
		m.queueAttempt(c, attempt, title, true, true, false)
	}, 332, 180)

	statusText := attemptStatusText(m, attempt)
	statusRect, ok := view.Find(statusText)
	if !ok {
		t.Fatalf("status badge missing: %q", view.Texts())
	}
	repoRect, ok := view.Find("o/r#7")
	if !ok {
		t.Fatalf("repo ref missing: %q", view.Texts())
	}
	titleRect, ok := view.Find(title)
	if !ok {
		t.Fatalf("title line missing: %q", view.Texts())
	}
	meta := start.Local().Format("01-02 15:04") + " · 1m30s"
	metaRect, ok := view.Find(meta)
	if !ok {
		t.Fatalf("joined meta line %q missing: %q", meta, view.Texts())
	}
	rawRect, ok := view.Find("raw failure")
	if !ok {
		t.Fatalf("raw error line missing: %q", view.Texts())
	}
	if titleRect.Y <= statusRect.Y || metaRect.Y <= titleRect.Y || rawRect.Y <= metaRect.Y {
		t.Fatalf("run record lines out of order: status=%+v title=%+v meta=%+v raw=%+v", statusRect, titleRect, metaRect, rawRect)
	}
	retry, ok := view.AccessByRole(ui.RoleButton, m.Text("retry"))
	if !ok {
		t.Fatalf("retry action missing: %q", view.Texts())
	}
	statusCenter, retryCenter := statusRect.Y+statusRect.H/2, retry.Bounds.Y+retry.Bounds.H/2
	if diff := statusCenter - retryCenter; diff < -2 || diff > 2 {
		t.Fatalf("retry action is not on the status line: status=%+v retry=%+v", statusRect, retry.Bounds)
	}
	repoCenter := repoRect.Y + repoRect.H/2
	if diff := statusCenter - repoCenter; diff < -2 || diff > 2 {
		t.Fatalf("repo ref is not on the status line: status=%+v repo=%+v", statusRect, repoRect)
	}

	running := testRunningAttempt("run-layout-running", "o/r", 7)
	running.StartedAt = start
	running.Stage = "review"
	runningView := ui.NewTester(func(c *ui.Context) {
		m.queueAttempt(c, running, title, true, false, false)
	}, 332, 140)
	if !runningView.HasText(" · review") {
		t.Fatalf("running meta does not end with the stage: %q", runningView.Texts())
	}
}

func TestPrefsLoadSaveRoundTripAndDefaultSystem(t *testing.T) {
	path := filepath.Join(t.TempDir(), "margo", "tray.json")
	prefs, err := LoadPrefs(path)
	if err != nil {
		t.Fatalf("missing prefs load: %v", err)
	}
	if prefs.Theme != "system" {
		t.Fatalf("missing prefs theme = %q, want system", prefs.Theme)
	}
	if err := SavePrefs(path, Prefs{Theme: "dark"}); err != nil {
		t.Fatalf("save dark prefs: %v", err)
	}
	prefs, err = LoadPrefs(path)
	if err != nil || prefs.Theme != "dark" {
		t.Fatalf("round-trip prefs = %+v, err=%v; want dark", prefs, err)
	}
	if err := SavePrefs(path, Prefs{Theme: "light"}); err != nil {
		t.Fatalf("save light prefs: %v", err)
	}
	prefs, err = LoadPrefs(path)
	if err != nil || prefs.Theme != "light" {
		t.Fatalf("second round-trip prefs = %+v, err=%v; want light", prefs, err)
	}
	for _, tc := range []struct {
		theme string
		mode  int
	}{
		{"system", 0}, {"light", 1}, {"dark", 2}, {"unknown", 0}, {"", 0},
	} {
		if got := (Prefs{Theme: tc.theme}).ThemeMode(); got != tc.mode {
			t.Errorf("ThemeMode(%q) = %d, want %d", tc.theme, got, tc.mode)
		}
	}
	for _, tc := range []struct {
		mode  int
		theme string
	}{
		{-1, "system"}, {0, "system"}, {1, "light"}, {2, "dark"}, {99, "system"},
	} {
		if got := PrefsForThemeMode(tc.mode).Theme; got != tc.theme {
			t.Errorf("PrefsForThemeMode(%d) = %q, want %q", tc.mode, got, tc.theme)
		}
	}
}

func TestSetThemeModeClampsAndNotifies(t *testing.T) {
	m := &Model{}
	var calls []int
	m.OnThemeChange = func(mode int) { calls = append(calls, mode) }
	m.SetThemeMode(2)
	m.SetThemeMode(2)
	m.SetThemeMode(-1)
	m.SetThemeMode(99)
	if got := m.ThemeMode(); got != 2 {
		t.Fatalf("clamped theme mode = %d, want 2", got)
	}
	if len(calls) != 3 || calls[0] != 2 || calls[1] != 0 || calls[2] != 2 {
		t.Fatalf("theme change calls = %v, want [2 0 2] without duplicates", calls)
	}
}

func TestAdvancedReviewAndPollingDisclosuresAreIndependent(t *testing.T) {
	m := &Model{status: api.Status{Language: "en"}, cfgForm: newConfigForm(store.DefaultConfig())}
	review := ui.NewTester(func(c *ui.Context) { m.configSubReview(c) }, 900, 600)
	if err := review.Click(m.Text("cfgAdvancedLimits")); err != nil {
		t.Fatalf("open review advanced controls: %v", err)
	}
	if !m.advReviewOpen || m.advPollingOpen {
		t.Fatalf("review disclosure changed review=%v polling=%v", m.advReviewOpen, m.advPollingOpen)
	}

	polling := ui.NewTester(func(c *ui.Context) { m.configSubPolling(c, 0, 0, 0, 0) }, 900, 800)
	if err := polling.Click(m.Text("advancedToggle")); err != nil {
		t.Fatalf("open polling advanced controls: %v", err)
	}
	if !m.advReviewOpen || !m.advPollingOpen {
		t.Fatalf("polling disclosure did not stay independent: review=%v polling=%v", m.advReviewOpen, m.advPollingOpen)
	}
	if err := review.Click(m.Text("cfgAdvancedLimits")); err != nil {
		t.Fatalf("close review advanced controls: %v", err)
	}
	if m.advReviewOpen || !m.advPollingOpen {
		t.Fatalf("closing review disclosure affected polling: review=%v polling=%v", m.advReviewOpen, m.advPollingOpen)
	}
}

func TestRerunIntensityResetsWhenSwitchingPR(t *testing.T) {
	m := &Model{}
	first := PRItem{Repo: "o/r", Number: 1}
	second := PRItem{Repo: "o/r", Number: 2}
	m.resetRerunIntensityFor(first)
	m.rerunIntensityIdx = 2
	m.resetRerunIntensityFor(first)
	if m.rerunIntensityIdx != 2 {
		t.Fatalf("same PR reset rerun intensity to %d", m.rerunIntensityIdx)
	}
	m.resetRerunIntensityFor(second)
	if m.rerunIntensityIdx != 0 {
		t.Fatalf("switching PR left rerun intensity at %d", m.rerunIntensityIdx)
	}
}

func TestDetailSwitchingPRResetsRerunIntensityWithoutRerunRow(t *testing.T) {
	first := testPRView("o/r", 1)
	second := testPRView("o/r", 2)
	m := &Model{status: api.Status{Language: "en"}}
	groups := m.groupsFor(nil, []engine.PRView{first, second}, nil)
	m.Select("o/r", 1)
	view := ui.NewTester(func(c *ui.Context) { m.detail(c, groups, groups) }, 800, 700)
	view.Frame()
	if m.rerunIntensityPR != "o/r#1" {
		t.Fatalf("first detail did not bind rerun intensity to o/r#1: %q", m.rerunIntensityPR)
	}
	m.rerunIntensityIdx = 2
	m.Select("o/r", 2)
	view.Frame()
	if m.rerunIntensityPR != "o/r#2" || m.rerunIntensityIdx != 0 {
		t.Fatalf("second detail left rerun intensity key=%q index=%d", m.rerunIntensityPR, m.rerunIntensityIdx)
	}
}

func TestLocalizedModelSourceTable(t *testing.T) {
	m := &Model{status: api.Status{Language: "zh"}}
	for _, tc := range []struct {
		source, want string
	}{
		{"config", "全局默认"},
		{"flag", "手动指定"},
		{"config (fast)", "全局默认 (fast)"},
		{"flag (@fast)", "手动指定 (@fast)"},
		{"route botfix", "路由规则 botfix"},
		{"routes[2] (botfix)", "路由规则 routes[2] (botfix)"},
		{"repo owner/app", "仓库设置 owner/app"},
		{"person alice", "人员设置 alice"},
		{"repo owner/app (fast)", "仓库设置 owner/app (fast)"},
		{"repo owner/app (@fast)", "仓库设置 owner/app (@fast)"},
		{"routes[2] (botfix) (@fast)", "路由规则 routes[2] (botfix) (@fast)"},
		{"something custom", "something custom"},
	} {
		if got := m.localizedModelSource(tc.source); got != tc.want {
			t.Errorf("localizedModelSource(%q) = %q, want %q", tc.source, got, tc.want)
		}
	}
}

func TestLocalizedResolutionSourceTable(t *testing.T) {
	m := &Model{status: api.Status{Language: "zh"}}
	for _, tc := range []struct {
		source, want string
	}{
		{"config", "全局默认"},
		{"default", "内置默认"},
		{"flag", "手动指定"},
		{"routes[0] (heavy-route)", "路由规则 heavy-route"},
		{"routes[2]", "路由规则 #3"},
		{"repos[1] (owner/app)", "仓库设置"},
		{"people[0] (alice)", "人员设置"},
		{"pools[\"daily\"]", "模型池 @daily"},
		{"models[\"magpie/model\"]", "模型设置"},
		{"something custom", "something custom"},
	} {
		if got := m.localizedResolutionSource(tc.source); got != tc.want {
			t.Errorf("localizedResolutionSource(%q) = %q, want %q", tc.source, got, tc.want)
		}
	}
}

func TestRunPreviewRouteOverridesRepoModelWithLocalizedSource(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Language = "zh"
	cfg.Model = "p/global"
	cfg.Providers = []store.ProviderConfig{{Name: "p", BaseURL: "https://p.example/v1"}}
	cfg.Repos = []store.RepoConfig{{Name: "Owner/App", Model: "p/repo"}}
	cfg.Routes = []store.RouteConfig{{
		Name:      "heavy-route",
		Repos:     []string{"owner/app"},
		Authors:   []string{"CONTRIBUTOR"},
		Model:     "p/route",
		Effort:    "high",
		Intensity: store.IntensityHeavy,
	}}
	m := &Model{status: api.Status{Language: "zh"}}
	m.cfgBase = cfg
	m.cfgForm = newConfigForm(cfg)
	m.runPreviewRepo = "owner/app"
	m.runPreviewAuthor = "alice"
	m.runPreviewRoleIdx = 0
	for i, role := range knownRoles {
		if role == "CONTRIBUTOR" {
			m.runPreviewRoleIdx = i + 1
		}
	}
	resolved, err := m.resolveRunPreview()
	if err != nil {
		t.Fatalf("resolve preview: %v", err)
	}
	if resolved.Model.Value != "p/route" {
		t.Fatalf("preview model = %q, want route model over repo model", resolved.Model.Value)
	}
	wantSource := fmt.Sprintf(m.Text("sourceRoute"), "heavy-route")
	if got := m.localizedResolutionSource(resolved.Model.Source); got != wantSource {
		t.Fatalf("preview model source = %q, want %q", got, wantSource)
	}
	view := ui.NewTester(func(c *ui.Context) { m.runPreviewPanel(c, lightPalette) }, 900, 520)
	if !view.HasText("p/route") || !view.HasText(wantSource) {
		t.Fatalf("preview panel missing route model/source: %q", view.Texts())
	}
}

func TestManualEnqueueUsesExactEffortValuesAndFullFlag(t *testing.T) {
	if len(effortValues) != 4 || effortValues[0] != "" || effortValues[1] != "low" || effortValues[2] != "medium" || effortValues[3] != "high" {
		t.Fatalf("effort values = %#v, want empty/low/medium/high", effortValues)
	}
	client := &fakeClient{}
	m := NewModel(client)
	m.enqueueAdvOpen = true
	m.enqueuePR = "o/r#7"
	m.enqueueEffortIdx = 2
	m.enqueueFull = true
	m.enqueueIntensityIdx = 3
	action := m.prepareManualEnqueue()
	if action == nil {
		t.Fatal("manual enqueue action missing")
	}
	if err := action(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(client.reviewRequests) != 1 {
		t.Fatalf("review requests = %d, want 1", len(client.reviewRequests))
	}
	params := client.reviewRequests[0].params
	if params.Effort != "medium" || !params.Full || params.Intensity != store.IntensityHeavy {
		t.Fatalf("manual enqueue params = %+v, want medium effort, full, heavy intensity", params)
	}

	m = NewModel(client)
	m.enqueueAdvOpen = true
	m.enqueuePR = "o/r#8"
	action = m.prepareManualEnqueue()
	if action == nil {
		t.Fatal("default manual enqueue action missing")
	}
	if err := action(t.Context()); err != nil {
		t.Fatal(err)
	}
	params = client.reviewRequests[1].params
	if params.Effort != "" || params.Full || params.Intensity != "" {
		t.Fatalf("default manual enqueue params = %+v, want empty effort/intensity and no full flag", params)
	}
}

func TestOpenLogButtonUsesOpenPathAndRecordsFailure(t *testing.T) {
	m := &Model{status: api.Status{Language: "en"}}
	attempt := testAttempt("run-log", "o/r", 7, state.OutcomeSucceeded)
	attempt.LogDir = `D:/logs/run-log`
	wantErr := errors.New("open failed")
	var opened string
	m.OpenPath = func(path string) error {
		opened = path
		return wantErr
	}
	view := ui.NewTester(func(c *ui.Context) { m.attemptRow(c, attempt, true, false) }, 640, 120)
	if err := view.Click(m.Text("openLog")); err != nil {
		t.Fatalf("click open log: %v", err)
	}
	if opened != attempt.LogDir {
		t.Fatalf("OpenPath path = %q, want %q", opened, attempt.LogDir)
	}
	if !errors.Is(m.ActionError(), wantErr) {
		t.Fatalf("OpenPath error not recorded: %v", m.ActionError())
	}

	withoutLog := testAttempt("run-no-log", "o/r", 7, state.OutcomeSucceeded)
	hidden := ui.NewTester(func(c *ui.Context) { m.attemptRow(c, withoutLog, true, false) }, 640, 120)
	if hidden.HasText(m.Text("openLog")) {
		t.Fatal("open log rendered without a log directory")
	}
	withLogNoOpener := testAttempt("run-no-opener", "o/r", 7, state.OutcomeSucceeded)
	withLogNoOpener.LogDir = `D:/logs/run-no-opener`
	m.OpenPath = nil
	hidden = ui.NewTester(func(c *ui.Context) { m.attemptRow(c, withLogNoOpener, true, false) }, 640, 120)
	if hidden.HasText(m.Text("openLog")) {
		t.Fatal("open log rendered without an OpenPath hook")
	}
}

func TestRunsActiveFilterIncludesQueuedPRs(t *testing.T) {
	queued := testPRView("o/r", 8)
	queued.Action = policy.ActionRun
	queued.Request = &state.Request{Via: "tray"}
	if !matchesQueueFilter(queueEntry{pr: &queued}, queueFilterActive, nil) {
		t.Fatal("active run-records filter does not include a queued PR")
	}
	if matchesQueueFilter(queueEntry{pr: &queued}, queueFilterDone, nil) {
		t.Fatal("queued PR matched the done filter")
	}
}

func TestActiveRunCountIncludesRunningAttemptsAndQueuedPRs(t *testing.T) {
	running := testRunningAttempt("running", "o/r", 7)
	done := testAttempt("done", "o/r", 8, state.OutcomeSucceeded)
	queued := testPRView("o/r", 9)
	queued.Action = policy.ActionRun
	queued.Request = &state.Request{Via: "tray"}
	retrying := testPRView("o/r", 10)
	retrying.Reason = policy.ReasonRetryBackoff
	retrying.Request = &state.Request{Via: "tray"}
	open := testPRView("o/r", 11)
	if got := activeRunCount([]engine.AttemptView{running, done}, []engine.PRView{queued, retrying, open}); got != 3 {
		t.Fatalf("active run count = %d, want running + queued/retrying count 3", got)
	}
	if got := activeRunCount([]engine.AttemptView{done}, []engine.PRView{open}); got != 0 {
		t.Fatalf("inactive run count = %d, want 0", got)
	}
}

func TestMissingPathApplyBarNamesRepoAndOpensFilteredList(t *testing.T) {
	m := &Model{status: api.Status{Language: "en"}}
	m.cfgForm.Repos = []store.RepoConfig{{Name: "acme/app", WatchMode: store.RepoWatchInclude}}
	m.cfgDirty = true
	view := ui.NewTester(func(c *ui.Context) {
		m.renderConfigSaveActions(c, true, true, "")
	}, 760, 120)
	want := fmt.Sprintf(m.Text("cfgRepoPathBlocker"), "acme/app")
	if !view.HasText(want) {
		t.Fatalf("apply bar does not name the missing-path repo %q: %q", want, view.Texts())
	}
	if err := view.Click(m.Text("cfgGoFillRepo")); err != nil {
		t.Fatalf("click go-fill repo: %v", err)
	}
	if m.ActivePage() != PageRepos || m.repoTab != reposList || m.repoQuery != "acme/app" {
		t.Fatalf("go-fill opened page=%d tab=%d query=%q", m.ActivePage(), m.repoTab, m.repoQuery)
	}
}

func TestRepositoryListSearchClearUpdatesHeaderCount(t *testing.T) {
	m := &Model{status: api.Status{Language: "zh"}, repoQuery: "alpha"}
	rows := []repoRow{
		{Name: "klarkxy/alpha", Watched: true, Status: repoRowWatchedAlways},
		{Name: "klarkxy/beta", Watched: true, Status: repoRowWatchedAlways},
	}
	view := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Padding(20, 24).Children(func() {
			m.repositoryList(c, pal(c), rows)
		})
	}, 960, 600)
	if !view.HasText(fmt.Sprintf(m.Text("repoListCount"), 1, 1)) {
		t.Fatalf("expected filtered count 1/1 before clear, texts=%v", view.Texts())
	}
	if err := view.Click(m.Text("clearFilters")); err != nil {
		t.Fatalf("click clearFilters: %v", err)
	}
	if !view.HasText(fmt.Sprintf(m.Text("repoListCount"), 2, 2)) {
		t.Fatalf("expected header count 2/2 immediately after clear click, texts=%v", view.Texts())
	}
}

func TestSaveNewPoolDraftPreservesExistingFieldsAndLocalizedRouteSummary(t *testing.T) {
	m := &Model{status: api.Status{Language: "en"}}
	m.cfgForm.Pools = map[string]store.PoolConfig{
		"daily": {
			Strategy:    store.PoolStrategyFailover,
			Models:      []string{"p1/old"},
			Effort:      "high",
			IdleTimeout: "3m",
		},
	}
	m.cfgForm.NewPoolName = "daily"
	m.cfgForm.NewPoolStrategy = store.PoolStrategyRoundRobin
	m.cfgForm.NewPoolMembers = []string{"p1/new-a", "p2/new-b"}
	if !m.saveNewPoolDraft() {
		t.Fatal("saveNewPoolDraft returned false")
	}
	gotPool := m.cfgForm.Pools["daily"]
	if gotPool.Effort != "high" || gotPool.IdleTimeout != "3m" || gotPool.Strategy != store.PoolStrategyRoundRobin {
		t.Fatalf("existing PoolConfig fields were not preserved: %+v", gotPool)
	}

	route := store.RouteConfig{Repos: []string{"org/*"}, Authors: []string{"MEMBER"}}
	if gotEN := m.routeSummary(route); !strings.Contains(gotEN, "Repos: org/* · Authors: ") {
		t.Fatalf("en routeSummary should use ASCII colon+space, got %q", gotEN)
	}
	m.mu.Lock()
	m.status.Language = "ja"
	m.mu.Unlock()
	if gotJA := m.routeSummary(route); !strings.Contains(gotJA, "リポジトリ: org/* · 作者: ") {
		t.Fatalf("ja routeSummary should use ASCII colon+space, got %q", gotJA)
	}
	m.mu.Lock()
	m.status.Language = "zh"
	m.mu.Unlock()
	if gotZH := m.routeSummary(route); !strings.Contains(gotZH, "仓库：org/* · 作者：") {
		t.Fatalf("zh routeSummary should use full-width colon, got %q", gotZH)
	}
}
