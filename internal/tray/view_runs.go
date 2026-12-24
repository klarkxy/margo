package tray

import (
	"fmt"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/store"
)

// runsPage is the first-level Runs destination: the global queue on the left,
// and either one run detail or the temporary manual review editor on the right.
func (m *Model) runsPage(c *ui.Context, status api.Status, attempts []engine.AttemptView, prs []engine.PRView, groups []RepoGroup, drafts []store.DraftSummary) {
	if b := m.batchSnapshot(); b.Open {
		m.batchView(c, b)
		return
	}
	if m.runsTab == runsLive && !m.enqueueAdvOpen && m.notificationView() == nil {
		m.liveRunsPage(c, status, prs, attempts)
		return
	}
	width, _ := c.Size()
	active := activeRunCount(attempts, prs)
	if m.notificationView() != nil {
		m.setManualReviewOpen(false)
	}
	if width < compactWidth {
		ui.Column(c).Grow(1).MinHeight(0).Children(func() {
			if m.enqueueAdvOpen {
				if uiButtonSmall(c, m.Text("backToList"), btnSecondary).AlignSelf(ui.Start).Margin(8, 12, 0, 12).Clicked() {
					m.returnToList()
				}
				m.manualReview(c)
				return
			}
			if !m.compactDetail {
				if m.notificationView() != nil {
					m.mu.Lock()
					m.notification = nil
					m.mu.Unlock()
				}
				m.runsSidebar(c, attempts, prs, groups, drafts, active)
				return
			}
			if uiButtonSmall(c, m.Text("backToList"), btnSecondary).AlignSelf(ui.Start).Margin(8, 12, 0, 12).Clicked() {
				m.returnToList()
			}
			m.runsDetail(c, attempts, prs, groups, drafts)
		})
		return
	}
	// Split gets the width that fits this frame. Only an actual divider move
	// changes the user's preferred width; resizing the window does not.
	shownWidth := m.workbenchSidebarWidth(width)
	splitWidth := shownWidth
	split := ui.Split(c, &splitWidth, func() {
		m.runsSidebar(c, attempts, prs, groups, drafts, active)
	}, func() {
		m.runsDetail(c, attempts, prs, groups, drafts)
	}).Grow(1)
	if split.Changed() {
		if next := clampWorkbenchSidebarWidth(splitWidth, width); next != shownWidth {
			m.sidebarWidth = next
		}
	}
}

func (m *Model) runsSidebar(c *ui.Context, attempts []engine.AttemptView, prs []engine.PRView, groups []RepoGroup, drafts []store.DraftSummary, active int) {
	pal := pal(c)
	pad := float32(20)
	if width, _ := c.Size(); width < compactWidth {
		pad = 14
	}
	ui.Column(c).Fill().BorderWidth(0, 1, 0, 0).BorderColor(pal.Border).Padding(12, pad).Gap(12).Children(func() {
		uiPageHeader(c, m.Text("navRuns"), fmt.Sprintf(m.Text("runsActiveCount"), active), func() {
			button := uiButtonStyled(c, m.Text("customLinkToggle"), btnPrimary, 7.5, 3.5, 12).Shrink(0).
				Disabled(m.suspendedInput != nil && m.manualEnqueueBusy())
			if button.Clicked() {
				m.setManualReviewOpen(true)
				c.Invalidate()
			}
		})
		m.jobsQueue(c, attempts, prs, groups, drafts)
		if m.queueFilter == queueFilterFailed {
			if uiButtonSmall(c, m.Text("batchRetry"), btnSecondary).AlignSelf(ui.Start).Clicked() {
				m.openBatch(false)
			}
		} else if b := m.batchSnapshot(); b.reopenable() {
			if uiButtonSmall(c, m.Text(b.reopenLabelKey()), btnSecondary).AlignSelf(ui.Start).Clicked() {
				m.showBatch(true)
				c.Invalidate()
			}
		}
	})
}

func (m *Model) runsOverviewTarget() *notificationDetail {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.notification != nil {
		return m.notification
	}
	return m.runsPRTarget
}

// runsDetail keeps the selected history snapshot even if it ages out. The
// current queue never substitutes an unrelated PR when filters hide a selection.
func (m *Model) runsDetail(c *ui.Context, attempts []engine.AttemptView, prs []engine.PRView, groups []RepoGroup, drafts []store.DraftSummary) {
	if m.enqueueAdvOpen {
		m.manualReview(c)
		return
	}
	if m.notificationView() != nil {
		m.detail(c, groups, nil)
		return
	}
	if m.selectedAttempt.ID == "" {
		repo, number := m.Selection()
		item, found := findPRItem(groups, repo, number)
		target := m.runsOverviewTarget()
		explicit := target != nil && target.repo == repo && target.number == number
		if found && (explicit || matchesQueueFilter(item.View, m.queueFilter)) {
			if item.View.Publishing || len(item.publishingDrafts) > 0 {
				ui.Text(c, m.Text("publishingDraft")).FontSize(13).Bold().TextColor(pal(c).Accent).Margin(12, 24, 0, 24)
			}
			m.detail(c, groups, []RepoGroup{{Repo: repo, Items: []PRItem{item}}})
			return
		}
		if explicit {
			ui.Column(c).Fill().Padding(20, 24).Gap(8).Children(func() {
				ui.Text(c, prRef(repo, number)).FontSize(15).Bold().TextColor(pal(c).Text)
				ui.Link(c, m.Text("openGitHub"), target.pullURL()).TextColor(pal(c).Accent)
			})
			return
		}
	} else if m.queueFilter == queueFilterHistory || selectedAttemptInCurrentQueue(m.selectedAttempt, prs, m.queueFilter) ||
		m.queueFilter == queueFilterAll && m.selectedAttempt.PR == "" {
		m.runsAttemptDetail(c, attempts, prs, groups, drafts)
		return
	}
	ui.Column(c).Fill().Padding(20, 24).Children(func() {
		ui.Text(c, m.Text("auditQueueSelectRun")).FontSize(13).TextColor(pal(c).TextMuted)
	})
}

func selectedAttemptInCurrentQueue(attempt engine.AttemptView, prs []engine.PRView, filter int) bool {
	pr, found := jobPR(attempt, prs)
	if !found || !matchesQueueFilter(pr, filter) {
		return false
	}
	latest := queueLatest(pr)
	return latest != nil && latest.ID == attempt.ID
}

func (m *Model) runsAttemptDetail(c *ui.Context, attempts []engine.AttemptView, prs []engine.PRView, groups []RepoGroup, drafts []store.DraftSummary) {
	for _, attempt := range attempts {
		if attempt.ID == m.selectedAttempt.ID {
			m.selectedAttempt = attempt
			break
		}
	}
	m.jobDetail(c, m.selectedAttempt, prs, groups, drafts)
}
