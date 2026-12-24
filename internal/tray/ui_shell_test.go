package tray

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func shellFixture(t *testing.T) (*Model, *fakeClient) {
	t.Helper()
	cfg := store.DefaultConfig()
	cfg.Model = "magpie/model-a"
	cfg.Providers = []store.ProviderConfig{{Name: "magpie", Protocol: llm.ProtocolOpenAIResponses, BaseURL: "http://127.0.0.1:3425/v1"}}
	cfg.Watch.AutoPost = false
	cfg.Repos = []store.RepoConfig{{Name: "klarkxy/margo", WatchMode: store.RepoWatchInclude, AutoPost: boolPtr(true)}}
	status := api.Status{Language: "zh", Version: "v2.0.0", APIVersion: api.APIVersion, FormatVersion: state.FormatVersion}
	status.Watch.Hour, status.Watch.HourLimit = 7, 20
	status.Watch.Day, status.Watch.DayLimit = 32, 100
	f := &fakeClient{
		status: status, cfg: cfg, hasCfg: true,
		providerStatuses: []api.ProviderStatus{{Name: "magpie", Protocol: llm.ProtocolOpenAIResponses, BaseURL: cfg.Providers[0].BaseURL, KeySource: "magpie"}},
		providerModels:   map[string][]llm.ProviderModel{"magpie": {{ID: "model-a", ContextWindow: 131072}}},
	}
	m := NewModel(f)
	m.SetWindowVisible(true)
	m.StartService = func() {}
	m.WindowControls = &WindowControls{Minimize: func() {}, ToggleMaximize: func() {}, Close: func() {}, IsMaximized: func() bool { return false }}
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	m.syncConfigFormUI()
	return m, f
}

func shellRoleTabCount(t *testing.T, view *ui.Tester, name string) int {
	t.Helper()
	count := 0
	for _, info := range view.AccessAll() {
		if info.Role == ui.RoleTab && info.Name == name {
			count++
		}
	}
	return count
}

func shellFocusByTab(t *testing.T, view *ui.Tester, name string) bool {
	t.Helper()
	for i := 0; i < 80; i++ {
		if view.Focused(name) {
			return true
		}
		view.Key(0, ui.KeyTab)
		view.Frame()
	}
	return view.Focused(name)
}

func shellVisible(t *testing.T, view *ui.Tester, label string, width, height int) {
	t.Helper()
	r, ok := view.Find(label)
	if !ok || r.W <= 0 || r.H <= 0 || r.X < 0 || r.Y < 0 || r.X+r.W > float32(width) || r.Y+r.H > float32(height) {
		t.Fatalf("%q not visible within %dx%d: %+v (found %t); texts=%q", label, width, height, r, ok, view.Texts())
	}
}

func TestUIShellSingleNavigation(t *testing.T) {
	m, _ := shellFixture(t)
	view := ui.NewTester(m.View, 1180, 760)
	view.Frame()

	topLabels := []string{m.Text("navWorkbench"), m.Text("navRepos"), m.Text("subModel"), m.Text("navTelemetry"), m.Text("navConfig")}
	settingsLabels := []string{m.Text("subReview"), m.Text("subPolling"), m.Text("subPublish"), m.Text("subUI")}
	modelLabels := []string{m.Text("defaultModelSec"), m.Text("cfgProvSec"), m.Text("poolQuickPick")}

	if err := view.Click(m.Text("navConfig")); err != nil {
		t.Fatalf("open settings: %v", err)
	}
	view.Frame()
	if m.destination() != navSettings {
		t.Fatalf("settings destination = %d", m.destination())
	}

	for _, width := range []int{779, 780, 959, 960, 960, 959, 780, 779} {
		view.SetSize(width, 760)
		view.Frame()
		for _, label := range append(append([]string{}, topLabels...), settingsLabels...) {
			if got := shellRoleTabCount(t, view, label); got != 1 {
				t.Fatalf("width %d: tab %q appears %d times, want 1; texts=%q", width, label, got, view.Texts())
			}
		}
		for _, label := range topLabels {
			shellVisible(t, view, label, width, 760)
		}
		for _, key := range []string{"pause", "minimizeWindow", "maximizeWindow", "hideWindow"} {
			shellVisible(t, view, m.Text(key), width, 760)
		}
		wantBarHeight := float32(52)
		if width < compactWidth {
			wantBarHeight = 38
		}
		topTab, topOK := view.AccessByRole(ui.RoleTab, m.Text("navWorkbench"))
		if !topOK || topTab.Bounds.H < wantBarHeight-0.5 || topTab.Bounds.H > wantBarHeight+0.5 {
			t.Fatalf("width %d: top bar tab height = %v, want %v (bounds=%+v found=%t)", width, topTab.Bounds.H, wantBarHeight, topTab.Bounds, topOK)
		}
		for _, info := range view.AccessAll() {
			if info.Role == ui.RoleTab && containsString(append(append([]string{}, topLabels...), settingsLabels...), info.Name) && !info.Focusable {
				t.Fatalf("width %d: tab %q is not focusable", width, info.Name)
			}
		}
		// 960 is the wide directory; 959 keeps the wrapping row of tabs.
		review, ok := view.AccessByRole(ui.RoleTab, m.Text("subReview"))
		polling, pok := view.AccessByRole(ui.RoleTab, m.Text("subPolling"))
		if width >= 960 {
			if !ok || !pok || review.Bounds.X != polling.Bounds.X || polling.Bounds.Y <= review.Bounds.Y {
				t.Fatalf("width %d: settings directory did not stack vertically: review=%+v polling=%+v", width, review, polling)
			}
		} else if !ok || !pok || review.Bounds.Y != polling.Bounds.Y || review.Bounds.X >= polling.Bounds.X {
			t.Fatalf("width %d: compact settings tabs did not stay in a wrapping row: review=%+v polling=%+v", width, review, polling)
		}
	}

	// At 1180 the directory keeps its vertical shape and the focused tab across
	// preview and non-preview subpages; Down moves selection with the focus.
	view.SetSize(1180, 760)
	view.Frame()
	review, ok := view.AccessByRole(ui.RoleTab, m.Text("subReview"))
	polling, pok := view.AccessByRole(ui.RoleTab, m.Text("subPolling"))
	if !ok || !pok || review.Bounds.X != polling.Bounds.X || polling.Bounds.Y <= review.Bounds.Y {
		t.Fatalf("1180 settings directory did not stack vertically: review=%+v polling=%+v", review, polling)
	}
	if !shellFocusByTab(t, view, m.Text("subReview")) {
		t.Fatalf("Tab never focused the review settings tab: %q", view.Texts())
	}
	view.Key(0, ui.KeyDown)
	view.Frame()
	if m.ConfigSubPage() != ConfigSubPolling || !view.Focused(m.Text("subPolling")) {
		t.Fatalf("Down did not move to scheduling with focus: sub=%d focused=%v", m.ConfigSubPage(), view.Focused(m.Text("subPolling")))
	}
	view.Key(0, ui.KeyDown)
	view.Frame()
	if m.ConfigSubPage() != ConfigSubPublish || !view.Focused(m.Text("subPublish")) {
		t.Fatalf("Down did not move from preview to publish with focus: sub=%d focused=%v", m.ConfigSubPage(), view.Focused(m.Text("subPublish")))
	}
	reviewAfter, ok := view.AccessByRole(ui.RoleTab, m.Text("subReview"))
	if !ok || reviewAfter.Bounds.X != review.Bounds.X || reviewAfter.Bounds.Y != review.Bounds.Y {
		t.Fatalf("settings directory jumped after switching subpage: before=%+v after=%+v", review.Bounds, reviewAfter.Bounds)
	}
	// Tab leaves the directory as one stop instead of walking every tab.
	view.Key(0, ui.KeyTab)
	view.Frame()
	for _, label := range settingsLabels {
		if view.Focused(label) {
			t.Fatalf("Tab walked inside the settings tab list to %q", label)
		}
	}

	// Between 1080 and 1163 the preview stays inline and the directory keeps
	// the same vertical shape on both preview and publish subpages.
	view.SetSize(1100, 760)
	if err := view.Click(m.Text("subReview")); err != nil {
		t.Fatalf("open review settings at 1100: %v", err)
	}
	view.Frame()
	if view.HasText(m.Text("prApplied")) {
		t.Fatalf("1100 preview opened beside the rail without room for the editor: %q", view.Texts())
	}
	reviewMid, ok := view.AccessByRole(ui.RoleTab, m.Text("subReview"))
	pollingMid, pok := view.AccessByRole(ui.RoleTab, m.Text("subPolling"))
	if !ok || !pok || reviewMid.Bounds.X != pollingMid.Bounds.X || pollingMid.Bounds.Y <= reviewMid.Bounds.Y {
		t.Fatalf("1100 preview settings did not keep the vertical directory: review=%+v polling=%+v", reviewMid, pollingMid)
	}
	if err := view.Click(m.Text("subPublish")); err != nil {
		t.Fatalf("open publish settings at 1100: %v", err)
	}
	view.Frame()
	reviewMidAfter, ok := view.AccessByRole(ui.RoleTab, m.Text("subReview"))
	if !ok || reviewMidAfter.Bounds.X != reviewMid.Bounds.X || reviewMidAfter.Bounds.Y != reviewMid.Bounds.Y {
		t.Fatalf("1100 directory jumped from preview to publish: before=%+v after=%+v", reviewMid.Bounds, reviewMidAfter.Bounds)
	}

	// Keyboard focus reaches the primary tabs and arrows switch destinations.
	view.SetSize(780, 760)
	view.Click(m.Text("navWorkbench"))
	view.Frame()
	if !shellFocusByTab(t, view, m.Text("navWorkbench")) {
		t.Fatalf("Tab never focused the reviews tab: %q", view.Texts())
	}
	view.Key(0, ui.KeyRight)
	view.Frame()
	if m.destination() != navRuns || !view.Focused(m.Text("navRuns")) {
		t.Fatalf("arrow key did not move to runs: destination=%d focused=%v", m.destination(), view.Focused(m.Text("navRuns")))
	}
	view.Key(0, ui.KeyRight)
	view.Frame()
	if m.destination() != navRepositories || !view.Focused(m.Text("navRepos")) {
		t.Fatalf("arrow key did not move to repositories: destination=%d focused=%v", m.destination(), view.Focused(m.Text("navRepos")))
	}

	// At 960 the vertical directory keeps the same arrow-key navigation.
	view.SetSize(960, 760)
	if err := view.Click(m.Text("navConfig")); err != nil {
		t.Fatalf("return to settings: %v", err)
	}
	view.Frame()
	if !shellFocusByTab(t, view, m.Text("subPublish")) {
		t.Fatalf("Tab never focused publish in the vertical directory: %q", view.Texts())
	}
	view.Key(0, ui.KeyDown)
	view.Frame()
	if m.ConfigSubPage() != ConfigSubUI || !view.Focused(m.Text("subUI")) {
		t.Fatalf("Down at 960 did not select general settings: sub=%d focused=%v", m.ConfigSubPage(), view.Focused(m.Text("subUI")))
	}
	view.Key(0, ui.KeyUp)
	view.Frame()
	if m.ConfigSubPage() != ConfigSubPublish || !view.Focused(m.Text("subPublish")) {
		t.Fatalf("Up at 960 did not return to publish: sub=%d focused=%v", m.ConfigSubPage(), view.Focused(m.Text("subPublish")))
	}

	// Model directory is rendered from the same navigation definition.
	view.Click(m.Text("subModel"))
	view.Frame()
	for _, label := range append(append([]string{}, topLabels...), modelLabels...) {
		if got := shellRoleTabCount(t, view, label); got != 1 {
			t.Fatalf("model destination: tab %q appears %d times, want 1; texts=%q", label, got, view.Texts())
		}
	}
	if err := view.Click(m.Text("poolQuickPick")); err != nil {
		t.Fatalf("open model pools: %v", err)
	}
	view.Frame()
	if m.modelTab != modelsPools {
		t.Fatalf("model pools tab did not select: %d", m.modelTab)
	}

	// Page changes keep subpages and search scope. Opening models never writes
	// ConfigSubModel into the settings memory.
	m.navigate(navReviews)
	m.SetWBMode(wbModePRs)
	m.searchQuery, m.filterTab = "fix", 1
	m.navigate(navRepositories)
	m.repoTab, m.repoQuery = reposRoutes, "margo"
	m.SetExpanded("inventory:klarkxy/margo", true)
	m.navigate(navTelemetry)
	m.telemetryTab = telemetryResources
	m.selectSettingsSub(ConfigSubPolling)
	m.navigate(navModels)
	if m.modelTab != modelsPools || m.lastSettingsSub != ConfigSubPolling || m.lastSettingsSub == ConfigSubModel {
		t.Fatalf("opening models changed settings memory: modelTab=%d settingsMemory=%d", m.modelTab, m.lastSettingsSub)
	}
	m.navigate(navSettings)
	if m.ConfigSubPage() != ConfigSubPolling {
		t.Fatalf("settings memory lost after models: configSub=%d", m.ConfigSubPage())
	}
	m.navigate(navTelemetry)
	if m.telemetryTab != telemetryResources {
		t.Fatalf("usage subpage lost: %d", m.telemetryTab)
	}
	m.navigate(navRepositories)
	if m.repoTab != reposRoutes || m.repoQuery != "margo" || !m.expanded["inventory:klarkxy/margo"] {
		t.Fatalf("repository search scope lost: tab=%d query=%q expanded=%v", m.repoTab, m.repoQuery, m.expanded)
	}
	m.navigate(navReviews)
	if m.WBMode() != wbModePRs || m.searchQuery != "fix" || m.filterTab != 1 {
		t.Fatalf("review search scope lost: mode=%d query=%q filter=%d", m.WBMode(), m.searchQuery, m.filterTab)
	}
	m.jumpToConfigNotice(store.ConfigNotice{Field: "repos[2]", Code: store.NoticeLegacyPathOnlyRepo})
	if m.destination() != navRepositories || m.repoTab != reposList {
		t.Fatalf("legacy notice landed on destination=%d repoTab=%d", m.destination(), m.repoTab)
	}
	m.openRepoList("o/historical")
	if !m.repoShortcutQuery || m.repoQuery != "o/historical" {
		t.Fatalf("shortcut fixture did not set a temporary query: shortcut=%v query=%q", m.repoShortcutQuery, m.repoQuery)
	}
	m.jumpToConfigNotice(store.ConfigNotice{Field: "routes[0].repos[1]", Code: store.NoticeRoutePathPattern, Value: "D:/workspace/app"})
	if m.destination() != navRepositories || m.repoTab != reposRoutes || m.repoQuery != "" || m.repoShortcutQuery {
		t.Fatalf("route notice kept the shortcut query: destination=%d tab=%d query=%q shortcut=%v", m.destination(), m.repoTab, m.repoQuery, m.repoShortcutQuery)
	}
	m.navigate(navReviews)
	m.navigate(navRepositories)
	if m.repoQuery != "" || m.repoShortcutQuery {
		t.Fatalf("route notice shortcut filter came back: query=%q shortcut=%v", m.repoQuery, m.repoShortcutQuery)
	}

	// Explicit shortcuts override ordinary memory and keep the chosen tab.
	m.JumpToModelSettings()
	if m.lastSettingsSub != ConfigSubPolling {
		t.Fatalf("JumpToModelSettings changed settings memory to %d", m.lastSettingsSub)
	}
	m.JumpToLimits()
	if m.ActivePage() != PageConfig || m.ConfigSubPage() != ConfigSubPolling {
		t.Fatalf("JumpToLimits landed on page=%d sub=%d", m.ActivePage(), m.ConfigSubPage())
	}
	m.navigate(navModels)
	m.navigate(navSettings)
	if m.ConfigSubPage() != ConfigSubPolling {
		t.Fatalf("limits shortcut did not override settings memory: %d", m.ConfigSubPage())
	}
	m.JumpToPublishSettings()
	if m.ConfigSubPage() != ConfigSubPublish || m.lastSettingsSub != ConfigSubPublish {
		t.Fatalf("JumpToPublishSettings landed on sub=%d memory=%d", m.ConfigSubPage(), m.lastSettingsSub)
	}
	m.navigate(navReviews)
	m.searchQuery, m.filterTab = "fix", 2
	m.navigate(navRuns)
	m.JumpToPR("klarkxy/margo", 7)
	if m.ActivePage() != PageRuns || m.runsTab != runsQueue || m.queueFilter != queueFilterAll {
		t.Fatalf("JumpToPR did not open Runs PR detail: page=%d tab=%d filter=%d", m.ActivePage(), m.runsTab, m.queueFilter)
	}
}

func TestUIShellStatusWarningsAndServiceActions(t *testing.T) {
	t.Run("status destinations and repo auto-post truth", func(t *testing.T) {
		m, _ := shellFixture(t)
		view := ui.NewTester(m.View, 1180, 760)
		view.Frame()
		if !view.HasText(m.Text("topAutoPostOn")) || view.HasText(m.Text("topAutoPostOff")) {
			t.Fatalf("repository auto-post override not shown in status bar: %q", view.Texts())
		}
		hour := fmt.Sprintf("%s %d/%d", m.Text("statusQuotaHour"), 7, 20)
		if err := view.Click(hour); err != nil {
			t.Fatalf("quota status is not clickable: %v", err)
		}
		view.Frame()
		if m.ActivePage() != PageConfig || m.ConfigSubPage() != ConfigSubPolling {
			t.Fatalf("quota status landed on page=%d sub=%d", m.ActivePage(), m.ConfigSubPage())
		}
		if err := view.Click(m.Text("topAutoPostOn")); err != nil {
			t.Fatalf("auto-post status is not clickable: %v", err)
		}
		view.Frame()
		if m.ActivePage() != PageConfig || m.ConfigSubPage() != ConfigSubPublish {
			t.Fatalf("auto-post status landed on page=%d sub=%d", m.ActivePage(), m.ConfigSubPage())
		}
		if !view.HasText(m.Text("cfgStopAutoPost")) {
			t.Fatalf("publish settings does not expose stop auto-post: %q", view.Texts())
		}
	})

	t.Run("paused offline and starting states", func(t *testing.T) {
		_, f := shellFixture(t)
		f.mu.Lock()
		f.status.Paused = true
		f.mu.Unlock()
		m2 := NewModel(f)
		m2.SetWindowVisible(true)
		if _, err := m2.Refresh(context.Background()); err != nil {
			t.Fatal(err)
		}
		view := ui.NewTester(m2.View, 960, 700)
		view.Frame()
		if !view.HasText(m2.Text("resume")) || view.HasText(m2.Text("pause")) || !view.HasText(m2.Text("paused")) {
			t.Fatalf("paused state not distinct: %q", view.Texts())
		}

		var starts atomic.Int32
		m2.StartService = func() { starts.Add(1) }
		f.mu.Lock()
		f.statusErr = errors.New("service unreachable")
		f.mu.Unlock()
		_, _ = m2.Refresh(context.Background())
		view = ui.NewTester(m2.View, 960, 700)
		view.Frame()
		startLabel := m2.Text("startService")
		if err := view.Click(startLabel); err != nil {
			t.Fatalf("offline start entry not reachable: %v", err)
		}
		deadline := time.Now().Add(time.Second)
		for starts.Load() == 0 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if starts.Load() != 1 {
			t.Fatalf("offline start entry invoked %d times", starts.Load())
		}

		m3 := NewModel(&fakeClient{status: api.Status{Language: "zh"}})
		var retries atomic.Int32
		m3.StartService = func() { retries.Add(1) }
		m3.BeginServiceStart()
		starting := ui.NewTester(m3.View, 480, 400)
		starting.Frame()
		if _, ok := starting.AccessByRole(ui.RoleButton, m3.Text("startService")); ok {
			t.Fatal("starting service still exposes a repeated start button")
		}
		m3.FinishServiceStart(errors.New("start failed"), true)
		failed := ui.NewTester(m3.View, 480, 400)
		failed.Frame()
		if err := failed.Click(m3.Text("startService")); err != nil {
			t.Fatalf("failed start has no retry entry: %v", err)
		}
		deadline = time.Now().Add(time.Second)
		for retries.Load() == 0 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if retries.Load() != 1 {
			t.Fatalf("retry entry invoked %d times", retries.Load())
		}
	})

	t.Run("warnings fold blocking first and notices jump", func(t *testing.T) {
		m, f := shellFixture(t)
		f.effective = api.EffectiveConfig{Notices: []store.ConfigNotice{
			{Field: "repos[2]", Code: store.NoticeLegacyPathOnlyRepo, Value: "D:/legacy/app"},
			{Field: "routes[0].repos[1]", Code: store.NoticeRoutePathPattern, Value: "D:/workspace/app"},
		}}
		f.status.Version = "0.1.0"
		f.attemptsErr = errors.New("jobs unavailable")
		if _, err := m.Refresh(context.Background()); err != nil {
			t.Fatal(err)
		}
		view := ui.NewTester(m.View, 960, 760)
		view.Frame()
		versionWarning := m.serviceVersionWarning(f.status)
		_, _, _, _, _, online, refresh := m.refreshSnapshot()
		panelWarnings := m.refreshWarningMessages(online, refresh)
		if len(panelWarnings) == 0 {
			t.Fatal("fixture did not record the panel warning")
		}
		panelWarning := panelWarnings[0]
		routeNotice := fmt.Sprintf(m.Text("noticeRoutePathPattern"), "routes[0].repos[1]", "D:/workspace/app")
		legacyNotice := fmt.Sprintf(m.Text("noticeLegacyPathOnlyRepo"), "repos[2]", "D:/legacy/app")
		if versionWarning == "" {
			t.Fatal("fixture did not produce a version warning")
		}
		if !view.HasText(versionWarning) || view.HasText(panelWarning) || view.HasText(routeNotice) || view.HasText(legacyNotice) {
			t.Fatalf("warnings were not folded behind the blocking one: %q", view.Texts())
		}
		more := fmt.Sprintf(m.Text("warningsMore"), 3)
		if err := view.Click(more); err != nil {
			t.Fatalf("warning count toggle is not reachable: %v", err)
		}
		view.Frame()
		for _, want := range []string{versionWarning, panelWarning, routeNotice, legacyNotice} {
			if !view.HasText(want) {
				t.Fatalf("expanded warnings missing %q: %q", want, view.Texts())
			}
		}
		if err := view.Click(routeNotice); err != nil {
			t.Fatalf("route notice is not actionable: %v", err)
		}
		view.Frame()
		if m.ActivePage() != PageRepos || m.repoTab != reposRoutes {
			t.Fatalf("route notice landed on page=%d tab=%d", m.ActivePage(), m.repoTab)
		}
		m.navigate(navReviews)
		view.Frame()
		// On the repository page notices belong to that page; elsewhere they
		// remain actionable from the shell banner.
		if !view.HasText(legacyNotice) {
			if err := view.Click(more); err == nil {
				view.Frame()
			}
		}
		if !view.HasText(legacyNotice) {
			t.Fatalf("legacy notice not reachable from workbench: %q", view.Texts())
		}
		if err := view.Click(legacyNotice); err != nil {
			t.Fatalf("legacy notice is not actionable: %v", err)
		}
		view.Frame()
		if m.ActivePage() != PageRepos || m.repoTab != reposList {
			t.Fatalf("legacy notice landed on page=%d tab=%d", m.ActivePage(), m.repoTab)
		}

		// Offline keeps the original filtering: panel and version warnings fold
		// away while the service state takes over.
		f.mu.Lock()
		f.statusErr = errors.New("service unreachable")
		f.mu.Unlock()
		_, _ = m.Refresh(context.Background())
		view.Frame()
		if view.HasText(versionWarning) || view.HasText(panelWarning) {
			t.Fatalf("offline duplicate warnings still shown: %q", view.Texts())
		}
	})

	t.Run("narrow status details stay reachable", func(t *testing.T) {
		m, f := shellFixture(t)
		now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.Local)
		f.status.Health = &api.DaemonHealth{Readiness: api.DaemonReady, DiscoveryPaused: true, LastSuccessfulPollAt: &now}
		if _, err := m.Refresh(context.Background()); err != nil {
			t.Fatal(err)
		}
		m.navigate(navRuns)
		labels := m.discoveryHealthLabels(f.status.Health)
		view := ui.NewTester(m.View, 480, 750)
		view.Frame()
		for _, label := range labels {
			if view.HasText(label) {
				t.Fatalf("narrow status bar did not fold low priority %q: %q", label, view.Texts())
			}
		}
		details := fmt.Sprintf(m.Text("statusHealthDetails"), len(labels))
		info, ok := view.AccessByRole(ui.RoleDisclosure, details)
		if !ok || info.Expanded || !strings.Contains(info.Description, labels[0]) {
			t.Fatalf("health details disclosure missing tooltip or state: %+v (found %t)", info, ok)
		}
		if err := view.Click(details); err != nil {
			t.Fatalf("health details disclosure not clickable: %v", err)
		}
		view.Frame()
		for _, label := range labels {
			if !view.HasText(label) {
				t.Fatalf("expanded health details missing %q: %q", label, view.Texts())
			}
		}
	})
}
