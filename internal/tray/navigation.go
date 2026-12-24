package tray

import (
	"fmt"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

// Top-level destinations project the existing data owners. Runs and reviews
// share a snapshot, and models and settings share a single editable config.
const (
	navReviews = iota
	navRuns
	navRepositories
	navModels
	navTelemetry
	navSettings
)

const (
	reposList = iota
	reposRoutes
)
const (
	modelsProviders = iota
	modelsPools
	modelsDefault
)

// modelSectionOrder maps the visual tab index to the model section constants.
// Provider and pool keep their original values; the default-model view is new.
var modelSectionOrder = [...]int{modelsDefault, modelsProviders, modelsPools}

func modelSectionIndex(tab int) int {
	for i, candidate := range modelSectionOrder {
		if candidate == tab {
			return i
		}
	}
	return 0
}

func modelSectionTab(index int) int {
	if index < 0 || index >= len(modelSectionOrder) {
		return modelsDefault
	}
	return modelSectionOrder[index]
}

const (
	runsQueue = iota
	runsLive
)

const (
	telemetryUsage = iota
	telemetryResources
)

func (m *Model) destination() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch m.activePage {
	case PageRuns:
		return navRuns
	case PageRepos:
		return navRepositories
	case PageTelemetry:
		return navTelemetry
	case PageConfig:
		if m.cfgSubPage == ConfigSubModel {
			return navModels
		}
		return navSettings
	default:
		return navReviews
	}
}

func (m *Model) navigate(dest int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.repoShortcutQuery {
		m.clearRepoQuery()
	}
	m.runsPRTarget = nil
	switch dest {
	case navReviews:
		m.activePage = PageWorkbench
	case navRuns:
		if m.notification != nil {
			m.notification = m.notification.prOnly()
		}
		m.activePage = PageRuns
		m.compactDetail = false
	case navRepositories:
		m.activePage = PageRepos
	case navModels:
		m.activePage = PageConfig
		if m.cfgSubPage != ConfigSubModel {
			m.lastSettingsSub = m.clampSettingsSubLocked(m.cfgSubPage)
		}
		m.cfgSubPage = ConfigSubModel
		m.modelEditorGen++
	case navTelemetry:
		m.activePage = PageTelemetry
	case navSettings:
		m.activePage = PageConfig
		if m.cfgSubPage == ConfigSubModel {
			m.cfgSubPage = m.clampSettingsSubLocked(m.lastSettingsSub)
		}
	}
}

// openRunsPR is an explicit destination, not a fallback to a queue row. The
// exact target stays usable while the accepted request enters the PR snapshot.
func (m *Model) openRunsPR(key state.PRKey) {
	m.setManualReviewOpen(false)
	m.navigate(navRuns)
	m.runsTab, m.queueFilter = runsQueue, queueFilterAll
	m.openRunsPRDetails(key.FullName(), key.Number)
}

func (m *Model) openRunsPRDetails(repo string, number int) {
	m.openReview(repo, number)
	m.mu.Lock()
	m.runsPRTarget = &notificationDetail{repo: strings.ToLower(repo), number: number}
	m.mu.Unlock()
}

// Settings tabs remember their own page even while the shared settings page
// shows the model directory. ConfigSubModel is a model destination, never a
// remembered settings subpage.
func (m *Model) clampSettingsSubLocked(sub int) int {
	return max(ConfigSubReview, min(ConfigSubUI, sub))
}

func (m *Model) selectSettingsSub(sub int) {
	m.mu.Lock()
	m.activePage = PageConfig
	m.cfgSubPage = max(ConfigSubModel, min(ConfigSubUI, sub))
	if m.cfgSubPage != ConfigSubModel {
		m.lastSettingsSub = m.cfgSubPage
	}
	m.mu.Unlock()
}

func (m *Model) jumpToConfigNotice(notice store.ConfigNotice) {
	if notice.Code == store.NoticeRoutePathPattern || strings.HasPrefix(strings.TrimSpace(notice.Field), "routes[") {
		m.mu.Lock()
		if m.repoShortcutQuery {
			m.clearRepoQuery()
		}
		if m.activePage != PageRepos {
			m.repoReturn, m.repoResume = nil, nil
		}
		m.activePage = PageRepos
		m.repoTab = reposRoutes
		m.mu.Unlock()
	} else {
		m.openRepoList("")
	}
	if m.Redraw != nil {
		m.Redraw()
	}
}

func (m *Model) openRepoList(query string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.repoTab = reposList
	if back := m.repoReturn; back != nil {
		m.routePreviewState = back.preview
		if query != "" && store.RepoKey(query) == store.RepoKey(back.name) && strings.HasPrefix(m.focusConfigKey, "repos") {
			m.activePage = PageRepos
			return
		}
	}
	m.repoReturn, m.repoResume, m.repoMissing = nil, nil, ""
	m.repoScroll.Y = 0
	m.selectRepoLocked(store.RepoKey(query))
	m.repoQuery = query
	if query != "" {
		m.inventoryFilter = inventoryAll
	}
	m.repoShortcutQuery = query != ""
	m.activePage = PageRepos
}

type routePreviewState struct {
	runPreviewRepo, runPreviewAuthor string
	runPreviewRoleIdx                int
	runPreviewReqIdx                 int
	runPreviewPosted                 bool
	previewOpen, previewDetails      bool
}

type repoReturnState struct {
	preview     routePreviewState
	name, query string
	filter      int
	shortcut    bool
	scrollY     float32
}

func (m *Model) openRepoSettings(name string, tab int) {
	if name != "" {
		m.repoReturn = &repoReturnState{
			preview: m.routePreviewState,
			name:    name, query: m.repoQuery, filter: m.inventoryFilter,
			shortcut: m.repoShortcutQuery, scrollY: m.repoDetailScroll.Y,
		}
	}
	if tab == reposRoutes && name != "" {
		m.routePreviewState = routePreviewState{runPreviewRepo: name, previewOpen: true}
	}
	m.repoTab = tab
	m.repoResume, m.repoMissing = nil, ""
}

func (m *Model) createRuleFromPR(repo, author, association string) {
	m.syncConfigFormUI()
	m.mu.Lock()
	m.activePage = PageRepos
	m.repoTab = reposRoutes
	m.mu.Unlock()
	m.routeAddOpen = true
	m.cfgForm.NewRouteRepos = strings.TrimSpace(repo)
	if assoc := strings.ToUpper(strings.TrimSpace(association)); assoc != "" && store.IsGitHubAuthorRole(assoc) {
		m.cfgForm.NewRouteAuthors = assoc
	} else if a := strings.TrimPrefix(strings.TrimSpace(author), "@"); a != "" {
		m.cfgForm.NewRouteAuthors = "@" + a
	} else {
		m.cfgForm.NewRouteAuthors = ""
	}
	m.cfgForm.NewRouteWho = nil
	m.cfgForm.NewRouteAction = store.RouteActionReview
	m.cfgForm.NewRouteAutoPost = nil
	m.cfgForm.NewRouteModel = ""
	m.cfgForm.NewRouteIntensity = ""
	m.cfgForm.NewRouteEffort = ""
	nameParts := []string{}
	if m.cfgForm.NewRouteRepos != "" {
		nameParts = append(nameParts, m.cfgForm.NewRouteRepos)
	}
	if m.cfgForm.NewRouteAuthors != "" {
		nameParts = append(nameParts, m.cfgForm.NewRouteAuthors)
	}
	m.cfgForm.NewRouteName = strings.Join(nameParts, " · ")
	m.cfgEditRev++
	if m.Redraw != nil {
		m.Redraw()
	}
}

func (m *Model) createReviewAllRuleForRepo(repo string) {
	m.syncConfigFormUI()
	repo = strings.TrimSpace(repo)
	m.justAddedRepo = ""
	m.mu.Lock()
	m.activePage = PageRepos
	m.repoTab = reposRoutes
	m.mu.Unlock()
	m.routeAddOpen = true
	m.cfgForm.NewRouteName = repo
	m.cfgForm.NewRouteRepos = repo
	m.cfgForm.NewRouteAuthors = ""
	m.cfgForm.NewRouteWho = nil
	m.cfgForm.NewRouteAction = store.RouteActionReview
	m.cfgForm.NewRouteAutoPost = nil
	m.cfgForm.NewRouteModel = ""
	m.cfgForm.NewRouteIntensity = ""
	m.cfgForm.NewRouteEffort = ""
	m.cfgEditRev++
	if m.Redraw != nil {
		m.Redraw()
	}
}

func (m *Model) clearRepoQuery() {
	m.repoQuery, m.repoShortcutQuery = "", false
}

// Shared navigation data for the model and settings directories. The wide
// settings container renders it as a left rail and the compact container as
// wrapping tabs; only one focusable set is rendered at a time.
type sectionNav struct {
	key      string
	labels   []string
	selected int
	set      func(int)
}

const (
	subNavRailBreakpoint = 960
	subNavRailWidth      = 216
	// A wide preview stays side by side only when the rail, page padding,
	// gap, 364px preview and 520px editor still fit in the window.
	settingsPreviewWideBreakpoint = subNavRailWidth + 48 + 16 + 364 + 520
)

func (m *Model) modelSettingsSectionNav() (sectionNav, bool) {
	switch m.destination() {
	case navModels:
		labels := make([]string, len(modelSectionOrder))
		for i, tab := range modelSectionOrder {
			switch tab {
			case modelsDefault:
				labels[i] = m.Text("defaultModelSec")
			case modelsPools:
				labels[i] = m.Text("poolQuickPick")
			default:
				labels[i] = m.Text("cfgProvSec")
			}
		}
		return sectionNav{
			key:      "model-sections",
			labels:   labels,
			selected: modelSectionIndex(m.modelTab),
			set: func(i int) {
				m.setModelSection(modelSectionTab(i))
			},
		}, true
	case navSettings:
		selected := m.ConfigSubPage() - ConfigSubReview
		return sectionNav{
			key:      "setting-sections",
			labels:   []string{m.Text("subReview"), m.Text("subPolling"), m.Text("subPublish"), m.Text("subUI")},
			selected: selected,
			set: func(i int) {
				m.selectSettingsSub(ConfigSubReview + i)
			},
		}, true
	}
	return sectionNav{}, false
}

// Keep page navigation outside scrollable content. Content has its own key
// per section so switching tabs cannot inherit another tab's scroll offset.
// Model and settings tabs live inside settingsPage so the same definition can
// switch between a left directory and wrapping tabs.
func (m *Model) sectionTabs(c *ui.Context) {
	switch m.destination() {
	case navRuns:
		prev := m.runsTab
		m.secondaryTabs(c, "runs-sections", &m.runsTab, []string{m.Text("runsTabQueue"), m.Text("runsTabLive")})
		if m.runsTab != prev {
			m.closeWorkerStream()
			if m.runsTab == runsLive {
				m.setManualReviewOpen(false)
				m.mu.Lock()
				m.notification = nil
				m.runsPRTarget = nil
				m.batch.Open = false
				m.mu.Unlock()
				m.refreshLiveAsync()
			}
		}
	case navRepositories:
		m.secondaryTabs(c, "repo-sections", &m.repoTab, []string{m.Text("repoListTab"), m.Text("routesTab")})
	case navTelemetry:
		m.secondaryTabs(c, "metrics-sections", &m.telemetryTab, []string{m.Text("usageTab"), m.Text("uLocalResources")})
	}
}

func (m *Model) sectionNavHorizontal(c *ui.Context, nav sectionNav) {
	selected := nav.selected
	m.secondaryTabs(c, nav.key, &selected, nav.labels)
	if selected != nav.selected {
		nav.set(selected)
	}
}

func (m *Model) sectionNavVertical(c *ui.Context, nav sectionNav) {
	colors := pal(c)
	selected := nav.selected
	tabs := ui.TabsBase(c.Key(nav.key), &selected, len(nav.labels))
	tabs.List.Column().
		FocusGroup(ui.Vertical).
		Width(subNavRailWidth).
		Shrink(0).
		FillHeight().
		Background(colors.Canvas).
		BorderWidth(0, 1, 0, 0).
		BorderColor(colors.Border).
		Padding(12, 12, 12, 12).
		Gap(2).
		Children(func() {
			for i, label := range nav.labels {
				active := i == selected
				tab := tabs.Tab(i).
					FillWidth().
					Padding(10, 10, 10, 10).
					Gap(6).
					AlignItems(ui.Center).
					Cursor(ui.CursorPointer).
					FocusRing(true)
				tab.Draw(func(p *ui.Painter, r ui.Rect) {
					switch {
					case active:
						p.Fill(r, colors.AccentSoft, 6)
						barH := float32(18)
						p.Fill(ui.Rect{X: r.X, Y: r.Y + (r.H-barH)/2, W: 2, H: barH}, colors.Accent, 1)
					case tab.Hovered():
						p.Fill(r, colors.SurfaceHover, 6)
					}
				})
				tab.Children(func() {
					text := ui.Text(c, label).FontSize(13).TextColor(colors.TextMuted).NoWrap()
					if active {
						text.Bold().TextColor(colors.Text)
					}
				})
			}
		})
	if selected != nav.selected {
		nav.set(selected)
	}
}

func (m *Model) secondaryTabs(c *ui.Context, key string, selected *int, labels []string) {
	colors := pal(c)
	width, _ := c.Size()
	inset := float32(20)
	if width < 700 || key == "review-sections" || key == "inbox-sections" {
		inset = 8
	}
	tabs := ui.TabsBase(c.Key(key), selected, len(labels))
	tabs.List.FillWidth().Wrap().AlignItems(ui.End).PaddingX(inset).Gap(8).
		Background(colors.Canvas).BorderWidth(0, 0, 1, 0).BorderColor(colors.Border).Shrink(0).Children(func() {
		for i, label := range labels {
			active := i == *selected
			tab := tabs.Tab(i).Padding(8, 10, 8, 10).AlignItems(ui.Center).Cursor(ui.CursorPointer)
			fg := colors.TextMuted
			if active {
				fg = colors.Text
				tab.Draw(func(p *ui.Painter, r ui.Rect) {
					p.Fill(ui.Rect{X: r.X, Y: r.Y + r.H - 2, W: r.W, H: 2}, colors.Accent, 0)
				})
			} else if tab.Hovered() {
				fg = colors.Text
			}
			tab.Children(func() {
				text := ui.Text(c, label).FontSize(13).NoWrap().TextColor(fg)
				if active {
					text.Bold()
				}
			})
		}
	})
}

func reviewFindingsCount(item PRItem) int {
	if item.HasFullDraft {
		return len(item.Draft.Findings)
	}
	total := 0
	for _, count := range item.Summary.FindingCounts {
		total += count
	}
	if total == 0 {
		total = item.Summary.PostableCount
	}
	return total
}

func (m *Model) reviewSections(c *ui.Context, item PRItem) bool {
	if !item.HasDraft {
		m.historyDraft = ""
		return false
	}
	selected := 0
	if m.historyDraft == item.Summary.ID && item.Summary.ID != "" {
		selected = 1
	}
	m.secondaryTabs(c, "review-sections", &selected, []string{
		fmt.Sprintf("%s %d", m.Text("resultsTab"), reviewFindingsCount(item)),
		fmt.Sprintf("%s %d", m.Text("historyTab"), len(item.Attempts)),
	})
	if selected == 1 {
		m.historyDraft = item.Summary.ID
		m.attemptList(c, item)
		return true
	}
	m.historyDraft = ""
	return false
}
