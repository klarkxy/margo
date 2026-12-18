package tray

import (
	"fmt"
	"strings"
	"sync"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/docs/assets"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

const compactWidth = 780

// Inbox order is by attention kind. Repository access alerts navigate to
// settings and must never select an unrelated pull request.
func inboxGroups(attention []Attention) []RepoGroup {
	var out []RepoGroup
	for _, a := range attention {
		if a.Kind == AttentionAccess {
			continue
		}
		if len(out) == 0 || out[len(out)-1].Repo != a.Repo {
			out = append(out, RepoGroup{Repo: a.Repo})
		}
		g := &out[len(out)-1]
		g.Items = append(g.Items, a.Item)
	}
	return out
}

func (m *Model) listSelection(groups []RepoGroup) (string, int) {
	if target := m.notificationView(); target != nil {
		return target.repo, target.number
	}
	item, _ := selectedItem(m, groups)
	return item.Repo, item.Number
}

// Opening a row replaces the manual editor in the detail pane, except the
// editor that row itself opened.
func (m *Model) openReview(repo string, number int) {
	m.selectedAttempt = engine.AttemptView{}
	if m.suspendedInput == nil || !strings.EqualFold(m.enqueuePR, prRef(repo, number)) {
		m.setManualReviewOpen(false)
	}
	m.Select(repo, number)
	m.compactDetail = true
}

func (m *Model) returnToList() {
	m.compactDetail = false
	m.setManualReviewOpen(false)
	m.mu.Lock()
	m.notification = nil
	m.mu.Unlock()
}

func activeRunCount(attempts []engine.AttemptView, prs []engine.PRView) int {
	count := 0
	for _, attempt := range attempts {
		if attemptRunning(attempt) {
			count++
		}
	}
	for _, view := range prs {
		if prQueuedOrRetrying(view) {
			count++
		}
	}
	return count
}

func (m *Model) workbenchTabs(c *ui.Context, count, activeCount int) {
	mode := m.WBMode()
	next := mode
	runsLabel := m.Text("wbModeJobs")
	if activeCount > 0 {
		runsLabel = fmt.Sprintf("%s %d", runsLabel, activeCount)
	}
	width, _ := c.Size()
	gap, buttonPadX := float32(6), float32(7.5)
	if width < 340 {
		// Tighten spacing before letting the manual entry wrap to its own row.
		gap, buttonPadX = 2.5, 5.5
	}
	ui.Row(c).FillWidth().Wrap().Gap(gap).AlignItems(ui.Center).Children(func() {
		uiSegmentedCompact(c, &next, []string{
			fmt.Sprintf(m.Text("wbModeInbox"), count),
			m.Text("wbModePRs"),
			runsLabel,
		}, "inbox-sections")
		ui.Spacer(c)
		if uiButtonStyled(c, m.Text("customLinkToggle"), btnSecondary, buttonPadX, 3.5, 12).Shrink(0).
			Disabled(m.suspendedInput != nil && m.manualEnqueueBusy()).Clicked() {
			m.setManualReviewOpen(true)
		}
	})
	if next != mode {
		m.compactDetail = false
		m.setManualReviewOpen(false)
		m.SetWBMode(next)
	}
}

func (m *Model) detailGroupsForMode(mode int, groups, filtered []RepoGroup, attention []Attention) []RepoGroup {
	switch mode {
	case wbModeInbox:
		return inboxGroups(attention)
	case wbModeJobs:
		return groups
	default:
		return filtered
	}
}

// The attempts snapshot holds only the newest runs. A selected run that ages
// out of it keeps showing its last known state.
func (m *Model) workbenchDetail(c *ui.Context, attempts []engine.AttemptView, prs []engine.PRView, groups, filtered []RepoGroup, drafts []store.DraftSummary) {
	if m.notificationView() != nil || m.WBMode() != wbModeJobs || m.selectedAttempt.ID == "" {
		m.detail(c, groups, filtered)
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

func (m *Model) workbench(c *ui.Context, attempts []engine.AttemptView, prs []engine.PRView, groups []RepoGroup, drafts []store.DraftSummary, access []gh.RepoAccess) {
	width, _ := c.Size()
	if m.notificationView() != nil {
		m.setManualReviewOpen(false)
	}
	attention := attentionItems(groups, access)
	guide := m.setupGuide()
	if m.workbenchGuideSurface(guide, attention, groups, width < compactWidth) {
		m.setupGuideSurface(c, guide)
		return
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
			if !m.compactDetail && m.notificationView() == nil {
				if m.WBMode() == wbModeInbox && len(attention) == 0 && guide == nil {
					msg, state := m.emptyReviewMessage(groups)
					mode := m.WBMode()
					ui.Column(c).FillWidth().Padding(20, 24).Gap(10).Children(func() {
						m.workbenchTabs(c, len(attention), activeRunCount(attempts, prs))
						if m.WBMode() != mode {
							return
						}
						ui.Scroll(c).Grow(1).MinHeight(0).Key("empty-review").Children(func() {
							ui.Column(c).FillWidth().Children(func() {
								m.emptyReview(c, msg, state)
							})
						})
					})
					return
				}
				m.sidebar(c, attempts, prs, groups, attention, drafts, guide)
				return
			}
			if uiButtonSmall(c, m.Text("backToList"), btnSecondary).AlignSelf(ui.Start).Margin(8, 12, 0, 12).Clicked() {
				m.returnToList()
			}
			filtered := m.detailGroupsForMode(m.WBMode(), groups, m.filteredGroups(groups), attention)
			m.workbenchDetail(c, attempts, prs, groups, filtered, drafts)
		})
		return
	}
	// Split gets the width that fits this frame. Only an actual divider move
	// changes the user's preferred width; resizing the window does not.
	shownWidth := m.workbenchSidebarWidth(width)
	splitWidth := shownWidth
	var filtered []RepoGroup
	split := ui.Split(c, &splitWidth, func() {
		filtered = m.sidebar(c, attempts, prs, groups, attention, drafts, guide)
	}, func() {
		if m.enqueueAdvOpen {
			m.manualReview(c)
			return
		}
		m.workbenchDetail(c, attempts, prs, groups, filtered, drafts)
	}).Grow(1)
	if split.Changed() {
		if next := clampWorkbenchSidebarWidth(splitWidth, width); next != shownWidth {
			m.sidebarWidth = next
		}
	}
}

func (m *Model) workbenchSidebarWidth(width float32) float32 {
	return clampWorkbenchSidebarWidth(m.sidebarWidth, width)
}

func clampWorkbenchSidebarWidth(preferred, width float32) float32 {
	return min(max(240, preferred), width-460)
}

var margoArtwork = sync.OnceValue(func() ui.ImageSource {
	img, _ := ui.DecodeImage(assets.Margo)
	return img
})

type emptyReviewState struct {
	accessRepo   string
	offlineLabel string
}

// emptyReviewMessage distinguishes a temporarily offline service, no pull
// requests, a cleared inbox, blocked repository access and an empty filter.
// With no selected item the review pane never pretends a pull request is open.
func (m *Model) emptyReviewMessage(allGroups []RepoGroup) (string, emptyReviewState) {
	msg := "empty"
	var state emptyReviewState
	status, _, _, _, lastErr, online, refresh := m.refreshSnapshot()
	if len(allGroups) == 0 && !online {
		state.offlineLabel = refresh.offlineLabel(lastErr)
		return "offline", state
	}
	if m.WBMode() == wbModeInbox {
		if len(allGroups) > 0 {
			msg = "inboxEmpty"
		}
		for _, access := range status.RepoAccess {
			if repoAccessActionable(access) {
				state.accessRepo = access.Repo
				return "attnAccess", state
			}
		}
		return msg, state
	}
	if len(allGroups) > 0 {
		msg = "noMatches"
	}
	return msg, state
}

func (m *Model) emptyReview(c *ui.Context, msg string, state emptyReviewState) {
	pal := pal(c)
	width, _ := c.Size()
	title := m.Text(msg)
	if msg == "offline" {
		title = m.Text("serviceOffline")
		if state.offlineLabel != "" {
			title = m.Text(state.offlineLabel)
		}
	}
	ui.Row(c).FillWidth().AlignItems(ui.Center).Padding(22).Gap(18).
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawPanel(p, r, pal.Surface, pal.Border)
		}).Children(func() {
		ui.Column(c).Grow(1).Basis(0).MinWidth(0).Gap(14).Children(func() {
			ui.Text(c, title).FontSize(15).Bold().TextColor(pal.Text)
			switch msg {
			case "empty":
				ui.Text(c, m.Text("emptyHint")).FontSize(13).TextColor(pal.TextMuted)
				ui.Row(c).Wrap().Gap(10).AlignItems(ui.Center).Children(func() {
					if uiButton(c, m.Text("customLinkToggle"), btnPrimary).Clicked() {
						m.setManualReviewOpen(true)
					}
					m.setupLinks(c)
					m.setupReopenLink(c)
				})
			case "noMatches":
				ui.Text(c, m.Text("noMatchesHint")).FontSize(13).TextColor(pal.TextMuted)
				if uiButton(c, m.Text("clearFilters"), btnSecondary).AlignSelf(ui.Start).Clicked() {
					m.searchQuery, m.filterTab = "", 0
				}
			case "attnAccess":
				if state.accessRepo != "" {
					ui.Text(c, state.accessRepo).FontSize(13).Bold().TextColor(pal.Text)
				}
				ui.Text(c, m.Text("accessBlockedHint")).FontSize(13).TextColor(pal.TextMuted)
				if uiButton(c, m.Text("openRepoAction"), btnSecondary).AlignSelf(ui.Start).Clicked() {
					m.openRepoList(state.accessRepo)
				}
			case "inboxEmpty":
				ui.Text(c, m.Text("inboxEmptyHint")).FontSize(13).TextColor(pal.TextMuted)
				ui.Row(c).Wrap().Gap(10).AlignItems(ui.Center).Children(func() {
					if uiButton(c, m.Text("wbModePRs"), btnPrimary).Clicked() {
						m.searchQuery, m.filterTab = "", 0
						m.returnToList()
						m.SetWBMode(wbModePRs)
					}
					m.setupReopenLink(c)
				})
			case "offline":
				ui.Text(c, m.Text("offlineHint")).FontSize(13).TextColor(pal.TextMuted)
				if state.offlineLabel != "serviceStarting" && m.StartService != nil {
					if uiButton(c, m.Text("startService"), btnPrimary).AlignSelf(ui.Start).Clicked() {
						go m.StartService()
					}
				}
			}
		})
		if width >= 930 && width-m.workbenchSidebarWidth(width) > 615 {
			if img := margoArtwork(); img != nil {
				ui.Image(c, img).Size(202, 187).Shrink(0)
			}
		}
	})
}

func (m *Model) setupLinks(c *ui.Context) {
	if uiButtonSmall(c, m.Text("navRepos"), btnSecondary).Clicked() {
		m.openRepoList("")
	}
	if uiButtonSmall(c, m.Text("subModel"), btnSecondary).Clicked() {
		m.JumpToModelSettings()
	}
}

func (m *Model) setupReopenLink(c *ui.Context) {
	if uiButtonSmall(c, m.Text("setupReopen"), btnSecondary).Clicked() {
		m.openSetupGuide()
	}
}

func (m *Model) manualReview(c *ui.Context) {
	pal := pal(c)
	cfg, _ := m.ConfigAndMetrics()
	before := m.manualEnqueueForm()
	busy := m.manualEnqueueBusy()
	ui.Scroll(c).Grow(1).Key("manual-review").Children(func() {
		ui.Column(c).FillWidth().MaxWidth(820).AlignSelf(ui.Center).Padding(20).Gap(16).Children(func() {
			uiSectionHeader(c, m.Text("qEnqueueTitle"), "")
			ui.Text(c, m.Text("qManualDraft")).FontSize(12).TextColor(pal.TextMuted)
			ui.Column(c).FillWidth().Padding(18).Gap(10).Draw(func(p *ui.Painter, r ui.Rect) {
				drawPanel(p, r, pal.Surface, pal.Border)
			}).Children(func() {
				submitted := false
				if m.suspendedInput == nil {
					ui.Text(c, m.Text("refHint")).FontSize(13).Bold().TextColor(pal.Text)
					input := ui.TextInputBase(c, &m.enqueuePR).
						AutoFocus().ReadOnly(busy).FillWidth().Padding(12).
						Placeholder(m.Text("qPRPlaceholder")).Background(pal.SurfaceMuted).Radius(6).
						Border(1, pal.BorderStrong).FontSize(13).TextColor(pal.Text)
					// Consume typing and option edits before applying a completed request.
					_ = input.Changed()
					submitted = input.Submitted()
				} else if m.enqueuePR != "" {
					ui.Text(c, m.enqueuePR).FontSize(15).Bold().TextColor(pal.Accent)
				}
				raw := strings.TrimSpace(m.enqueuePR)
				repos, discovery := m.manualRepoChoices(cfg.Config, raw, busy)
				if discovery.err != nil || discovery.inventory.State != "" && discovery.inventory.State != "complete" && len(discovery.inventory.Repos) == 0 {
					color := pal.TextMuted
					if discovery.err != nil && !missingWatchRoute(discovery.err) {
						color = pal.Danger
					}
					ui.Text(c, m.discoveryState(discovery)).FontSize(12).TextColor(color)
					if !missingWatchRoute(discovery.err) {
						ui.Text(c, m.Text("discoveryShortcuts")).FontSize(12).TextColor(pal.TextMuted)
					}
				}
				if len(repos) > 0 {
					if len(repos) > 8 || m.manualRepoQuery != "" {
						m.searchBox(c, &m.manualRepoQuery, "searchRepos")
					}
					ui.Row(c).Wrap().Gap(8).Children(func() {
						for _, r := range repos {
							if r.Name != m.selectedEnqRepo && !strings.Contains(store.RepoKey(r.Name), store.RepoKey(m.manualRepoQuery)) {
								continue
							}
							if uiButtonChoice(c, m.manualChoiceLabel(r), r.Name == m.selectedEnqRepo).Disabled(busy).Clicked() {
								m.selectedEnqRepo, m.autoRepo, m.requireRepoChoice = r.Name, false, false
							}
						}
					})
				}
				if m.suspendedInput == nil || m.enqueuePR != "" {
					m.manualOverridePanel(c, raw, busy)
				}
				if m.manualEnqueueForm() != before {
					m.manualEnqueueEdited()
				}
				// The reply and Cancel can arrive in one frame. Close on press:
				// applying the receipt can rebuild this pane before the release is read,
				// and closing still ends the session before settling the waiting result.
				feedback := ui.Column(c).FillWidth()
				ui.Row(c).FillWidth().Wrap().Gap(12).AlignItems(ui.Center).Children(func() {
					if uiButton(c, m.Text("cancel"), btnSecondary).Pressed() || c.Shortcut(0, ui.KeyEscape) {
						m.setManualReviewOpen(false)
					}
					busy, enqueueErr := m.applyManualEnqueueResult()
					raw = strings.TrimSpace(m.enqueuePR)
					ref := normalizePRRef(strings.TrimSpace(m.enqueuePR), m.selectedEnqRepo)
					owner, repo, number, err := gh.ParseRef(ref)
					key := state.NewPRKey(owner, repo, number)
					earlierAccepted := err == nil && m.manualAlreadyAccepted(key)
					repeatAllowed := m.enqueueRepeatAllowed
					armedNow := false
					feedback.Hidden(!m.enqueueAdvOpen || (raw == "" && enqueueErr == nil && m.enqueueSuccess == "")).Children(func() {
						if enqueueErr != nil {
							ui.Text(c, firstLine(enqueueErr.Error())).FontSize(13).TextColor(pal.Danger)
						}
						switch {
						case m.enqueueSuccess != "" || earlierAccepted:
							label, target := "reviewRequested", m.enqueueSuccess
							if earlierAccepted {
								label, target = "reviewAlreadyRequested", key.String()
								if repeatAllowed {
									label = "reviewAgainReady"
								}
							}
							ui.Row(c).Wrap().Gap(12).AlignItems(ui.Center).Children(func() {
								ui.Text(c, fmt.Sprintf(m.Text(label), target)).Bold().TextColor(pal.Accent)
								if earlierAccepted && !repeatAllowed && !busy &&
									uiButtonSmall(c, m.Text("reviewAgain"), btnSecondary).Clicked() {
									m.enqueueRepeatAllowed = true
									m.enqueueFormError = nil
									armedNow = true
								}
								if uiButtonSmall(c, m.Text("wbModeJobs"), btnSecondary).Clicked() {
									m.queueFilter = 0
									m.SetWBMode(wbModeJobs)
									m.setManualReviewOpen(false)
								}
							})
						case enqueueErr != nil:
							// The error already describes the current input.
						case len(repos) > 1 && m.selectedEnqRepo == "":
							ui.Text(c, m.Text("manualPickRepo")).FontSize(13).TextColor(pal.TextMuted)
						case raw != "" && err != nil:
							ui.Text(c, m.Text("refInvalid")).FontSize(13).TextColor(pal.Danger)
						case raw != "" && m.suspendedInput == nil:
							ui.Text(c, ref).FontSize(13).Bold().TextColor(pal.Accent)
						}
					})
					ui.Spacer(c)
					if busy {
						ui.Spinner(c).Size(14, 14).TextColor(pal.Accent)
					}
					if m.suspendedInput != nil && m.enqueueSuccess != "" {
						return
					}
					canSubmit := m.enqueueAdvOpen && err == nil && !busy && (!earlierAccepted || m.enqueueRepeatAllowed)
					submit := uiButton(c, m.Text("qEnqueueBtn"), btnPrimary).Disabled(!canSubmit)
					if canSubmit && !armedNow && (submit.Clicked() || submitted) {
						if action := m.prepareManualEnqueue(); action != nil {
							m.Run(action)
						}
					}
				})
			})
		})
	})
}

func (m *Model) manualOverridePanel(c *ui.Context, raw string, busy bool) {
	pal := pal(c)
	ui.Box(c).FillWidth().Height(1).Background(pal.Border)
	ui.Row(c).FillWidth().Wrap().AlignItems(ui.Center).Gap(10).Children(func() {
		if uiButtonChoice(c, m.Text("manualAdjust"), m.enqueueOverridesOpen).Disabled(busy).Clicked() {
			m.enqueueOverridesOpen = !m.enqueueOverridesOpen
		}
		if m.manualEnqueueForm().params() != (state.ReviewParams{}) && uiButtonSmall(c, m.Text("manualReset"), btnQuiet).Disabled(busy).Clicked() {
			m.enqueueEffortIdx, m.enqueueIntensityIdx, m.enqueueFull = 0, 0, false
		}
	})
	if m.enqueueOverridesOpen {
		ui.Column(c).FillWidth().Gap(6).IgnoreInput(busy).AccessDisabled(busy).Children(func() {
			ui.Text(c, m.Text("runPreviewEffort")).FontSize(12).Bold().TextColor(pal.TextMuted)
			uiSegmented(c, &m.enqueueEffortIdx, m.effortChoiceLabels(), "wb-enq-effort")
			ui.Text(c, m.Text("cfgIntensity")).FontSize(12).Bold().TextColor(pal.TextMuted)
			uiSegmented(c, &m.enqueueIntensityIdx, m.intensityChoiceLabels(), "wb-enq-intensity")
			ui.Checkbox(c, &m.enqueueFull, m.Text("fullReviewCheckbox"))
			ui.Text(c, m.Text("manualFullHint")).FontSize(12).TextColor(pal.TextMuted)
		})
	}
	ui.Text(c, m.manualSummary(raw)).FillWidth().FontSize(13).TextColor(pal.Text)
}
