package tray

import (
	"fmt"
	"strings"

	"github.com/egoist/mygo/ui"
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
	reposScope
	reposRoutes
)
const (
	modelsProviders = iota
	modelsPools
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
		if m.repoShortcutQuery {
			m.clearRepoQuery()
		}
		m.activePage = PageRepos
	case navModels:
		m.activePage = PageConfig
		if m.cfgSubPage != ConfigSubModel {
			m.lastSettingsSub = m.cfgSubPage
		}
		m.cfgSubPage = ConfigSubModel
	case navTelemetry:
		m.activePage = PageTelemetry
	case navSettings:
		m.activePage = PageConfig
		if m.cfgSubPage == ConfigSubModel {
			m.cfgSubPage = max(ConfigSubReview, m.lastSettingsSub)
		}
	}
}

func (m *Model) openRepoList(query string) {
	m.repoTab = reposList
	m.repoQuery = query
	if query != "" {
		m.inventoryFilter = inventoryAll
		m.SetExpanded("inventory:"+strings.ToLower(strings.TrimSpace(query)), true)
	}
	m.repoShortcutQuery = query != ""
	m.SetActivePage(PageRepos)
}

func (m *Model) clearRepoQuery() {
	m.repoQuery, m.repoShortcutQuery = "", false
}

// Keep page navigation outside scrollable content. Content has its own key
// per section so switching tabs cannot inherit another tab's scroll offset.
func (m *Model) sectionTabs(c *ui.Context) {
	switch m.destination() {
	case navRepositories:
		m.secondaryTabs(c, "repo-sections", &m.repoTab, []string{m.Text("repoListTab"), m.Text("repoDiscoveryTab"), m.Text("routesTab")})
	case navModels:
		m.secondaryTabs(c, "model-sections", &m.modelTab, []string{m.Text("cfgProvSec"), m.Text("poolQuickPick")})
	case navTelemetry:
		m.secondaryTabs(c, "metrics-sections", &m.telemetryTab, []string{m.Text("usageTab"), m.Text("uLocalResources")})
	case navSettings:
		sub := m.ConfigSubPage() - ConfigSubReview
		old := sub
		m.secondaryTabs(c, "setting-sections", &sub, []string{m.Text("subReview"), m.Text("subPolling"), m.Text("subPublish"), m.Text("subUI")})
		if old != sub {
			m.SetConfigSubPage(ConfigSubReview + sub)
		}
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
