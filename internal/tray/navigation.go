package tray

import (
	"fmt"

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
	telemetryProbes
)

func (m *Model) destination() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch m.activePage {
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
		if m.wbMode == wbModeJobs {
			return navRuns
		}
		return navReviews
	}
}

func (m *Model) navigate(dest int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch dest {
	case navReviews:
		m.activePage = PageWorkbench
		if m.wbMode == wbModeJobs {
			m.wbMode = m.lastReviewMode
		}
	case navRuns:
		m.activePage = PageWorkbench
		if m.wbMode != wbModeJobs {
			m.lastReviewMode = m.wbMode
		}
		m.wbMode = wbModeJobs
		m.notification = m.notification.prOnly()
		m.setManualReviewOpen(false)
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
		m.secondaryTabs(c, "repo-sections", &m.repoTab, []string{m.Text("repoListTab"), m.Text("cfgWho"), m.Text("routesTab")})
	case navModels:
		m.secondaryTabs(c, "model-sections", &m.modelTab, []string{m.Text("cfgProvSec"), m.Text("poolQuickPick")})
	case navTelemetry:
		prev := m.telemetryTab
		m.secondaryTabs(c, "metrics-sections", &m.telemetryTab, []string{m.Text("usageTab"), m.Text("uLocalResources"), m.Text("ovDoctorHealth")})
		if prev != m.telemetryTab && m.telemetryTab == telemetryProbes {
			m.doctorOpen = true
		}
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
	pal := dohnaPal(c)
	width, _ := c.Size()
	inset := float32(18)
	if width < 700 || key == "review-sections" || key == "inbox-sections" {
		inset = 6
	}
	tabs := ui.TabsBase(c.Key(key), selected, len(labels))
	tabs.List.FillWidth().Wrap().AlignItems(ui.Center).PaddingX(inset).Gap(5).
		Background(pal.CanvasDim).BorderWidth(0, 0, 1, 0).BorderColor(pal.Border).Shrink(0).Children(func() {
		for i, label := range labels {
			tab := tabs.Tab(i).Padding(9, 11).AlignItems(ui.Center).Cursor(ui.CursorPointer)
			fg := pal.Muted
			if i == *selected {
				fg = pal.link()
				tab.Background(pal.link().Alpha(0.08)).Draw(func(p *ui.Painter, r ui.Rect) {
					bar := slantPath(ui.Rect{X: r.X + 3, Y: r.Y + r.H - 3, W: r.W - 6, H: 3}, 1.5)
					p.FillPath(&bar, pal.link())
				})
			} else if tab.Hovered() {
				fg = pal.Text
				tab.Background(pal.SurfaceHover)
			}
			tab.Children(func() { ui.Text(c, label).Bold().FontSize(12.5).NoWrap().TextColor(fg) })
		}
	})
}

func (m *Model) reviewSections(c *ui.Context, item PRItem) bool {
	if len(item.Attempts) == 0 || !item.HasDraft {
		m.historyDraft = ""
		return false
	}
	selected := 0
	if m.historyDraft == item.Summary.ID && item.Summary.ID != "" {
		selected = 1
	}
	m.secondaryTabs(c, "review-sections", &selected, []string{m.Text("resultsTab"), fmt.Sprintf("%s · %d", m.Text("historyTab"), len(item.Attempts))})
	if selected == 1 {
		m.historyDraft = item.Summary.ID
		m.attemptList(c, item)
		return true
	}
	m.historyDraft = ""
	return false
}
