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
	ui.Column(c).Fill().BorderWidth(0, 1, 0, 0).BorderColor(pal.Border).Padding(20, 24).Gap(10).Children(func() {
		uiPageHeader(c, m.Text("navRuns"), fmt.Sprintf(m.Text("runsActiveCount"), active), func() {
			button := uiButtonStyled(c, m.Text("customLinkToggle"), btnSecondary, 7.5, 3.5, 12).Shrink(0).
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

// runsDetail keeps a run snapshot even after it ages out of the newest-page
// snapshot, and falls back to the selected PR overview when no run is selected.
func (m *Model) runsDetail(c *ui.Context, attempts []engine.AttemptView, prs []engine.PRView, groups []RepoGroup, drafts []store.DraftSummary) {
	if m.enqueueAdvOpen {
		m.manualReview(c)
		return
	}
	if m.notificationView() != nil || m.selectedAttempt.ID == "" {
		m.detail(c, groups, groups)
		return
	}
	for _, attempt := range attempts {
		if attempt.ID == m.selectedAttempt.ID {
			m.selectedAttempt = attempt
			break
		}
	}
	m.jobDetail(c, m.selectedAttempt, prs, groups, drafts)
}
