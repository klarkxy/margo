package tray

import (
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/docs/assets"
	"github.com/klarkxy/margo/internal/api"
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

func (m *Model) openReview(repo string, number int) {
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
	ui.Row(c).FillWidth().Wrap().Gap(6).AlignItems(ui.Center).Children(func() {
		uiSegmentedCompact(c, &next, []string{
			fmt.Sprintf(m.Text("wbModeInbox"), count),
			m.Text("wbModePRs"),
			runsLabel,
		}, "inbox-sections")
		ui.Spacer(c)
		if uiButtonStyled(c, m.Text("customLinkToggle"), btnSecondary, 7.5, 3.5, 12).Shrink(0).Clicked() {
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

func (m *Model) workbench(c *ui.Context, attempts []engine.AttemptView, prs []engine.PRView, groups []RepoGroup, drafts []store.DraftSummary, access []gh.RepoAccess) {
	width, _ := c.Size()
	if m.notificationView() != nil {
		m.setManualReviewOpen(false)
	}
	attention := attentionItems(groups, access)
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
				m.sidebar(c, attempts, prs, groups, attention, drafts)
				return
			}
			if uiButtonSmall(c, m.Text("backToList"), btnSecondary).AlignSelf(ui.Start).Margin(8, 12, 0, 12).Clicked() {
				m.returnToList()
			}
			filtered := m.detailGroupsForMode(m.WBMode(), groups, m.filteredGroups(groups), attention)
			m.detail(c, groups, filtered)
		})
		return
	}
	// Split gets the width that fits this frame. Only an actual divider move
	// changes the user's preferred width; resizing the window does not.
	shownWidth := m.workbenchSidebarWidth(width)
	splitWidth := shownWidth
	var filtered []RepoGroup
	split := ui.Split(c, &splitWidth, func() {
		filtered = m.sidebar(c, attempts, prs, groups, attention, drafts)
	}, func() {
		if m.enqueueAdvOpen {
			m.manualReview(c)
			return
		}
		m.detail(c, groups, filtered)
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

func (m *Model) emptyReview(c *ui.Context, msg string) {
	pal := pal(c)
	width, _ := c.Size()
	ui.Row(c).FillWidth().AlignItems(ui.Center).Padding(22).Gap(18).
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawPanel(p, r, pal.Surface, pal.Border)
		}).Children(func() {
		ui.Column(c).Grow(1).Basis(0).MinWidth(0).Gap(14).Children(func() {
			ui.Text(c, m.Text(msg)).FontSize(15).Bold().TextColor(pal.Text)
			switch msg {
			case "empty":
				ui.Text(c, m.Text("emptyHint")).FontSize(13).TextColor(pal.TextMuted)
				m.setupLinks(c)
			case "noMatches":
				ui.Text(c, m.Text("noMatchesHint")).FontSize(13).TextColor(pal.TextMuted)
				if uiButton(c, m.Text("clearFilters"), btnSecondary).AlignSelf(ui.Start).Clicked() {
					m.searchQuery, m.filterTab = "", 0
				}
			case "attnAccess":
				if uiButton(c, m.Text("navRepos"), btnSecondary).AlignSelf(ui.Start).Clicked() {
					m.openRepoList("")
				}
			case "inboxEmpty":
				if uiButton(c, m.Text("wbModePRs"), btnSecondary).AlignSelf(ui.Start).Clicked() {
					m.searchQuery, m.filterTab = "", 0
					m.returnToList()
					m.SetWBMode(wbModePRs)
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
	ui.Row(c).Wrap().Gap(10).Children(func() {
		if uiButtonSmall(c, m.Text("navRepos"), btnSecondary).Clicked() {
			m.openRepoList("")
		}
		if uiButtonSmall(c, m.Text("subModel"), btnSecondary).Clicked() {
			m.JumpToModelSettings()
		}
	})
}

func (m *Model) manualReview(c *ui.Context) {
	pal := pal(c)
	cfg, _ := m.ConfigAndMetrics()
	repos, discovery := m.manualChoices(cfg.Config)
	before := m.manualEnqueueForm()
	busy := m.manualEnqueueBusy()
	if !busy {
		login := discovery.inventory.Login
		changed := login != "" && m.manualRepoLogin != "" && !strings.EqualFold(login, m.manualRepoLogin)
		if login != "" {
			m.manualRepoLogin = login
		}
		if changed {
			m.selectedEnqRepo = ""
		}
		valid := false
		for _, r := range repos {
			if strings.EqualFold(r.Name, m.selectedEnqRepo) {
				valid = true
				m.selectedEnqRepo = r.Name
				break
			}
		}
		if !valid {
			// Keep the user's explicit draft reference during a transient read
			// failure. Never silently retarget a #number to another repository.
			if m.selectedEnqRepo != "" && !discoveryDenied(discovery.err) && (discovery.err != nil || discovery.inventory.State != "complete") {
				repos = append(slices.Clone(repos), api.WatchRepo{Name: m.selectedEnqRepo, Scan: "unknown"})
			} else {
				m.selectedEnqRepo = ""
				if !changed && len(repos) == 1 && (repos[0].InScope || repos[0].Scan == "legacy") && repos[0].Scan != "blocked" && repos[0].Scan != "unknown" && m.enqueuePR == "" {
					m.selectedEnqRepo = repos[0].Name
				}
			}
		}
	}
	ui.Scroll(c).Grow(1).Key("manual-review").Children(func() {
		ui.Column(c).FillWidth().MaxWidth(820).AlignSelf(ui.Center).Padding(20).Gap(16).Children(func() {
			uiSectionHeader(c, m.Text("qEnqueueTitle"), "")
			ui.Column(c).FillWidth().Padding(20).Gap(14).Draw(func(p *ui.Painter, r ui.Rect) {
				drawPanel(p, r, pal.Surface, pal.Border)
			}).Children(func() {
				ui.Text(c, m.Text("refHint")).FontSize(13).Bold().TextColor(pal.Text)
				input := ui.TextInputBase(c, &m.enqueuePR).
					AutoFocus().ReadOnly(busy).FillWidth().Padding(12).
					Placeholder(m.Text("qPRPlaceholder")).Background(pal.SurfaceMuted).Radius(6).
					Border(1, pal.BorderStrong).FontSize(13).TextColor(pal.Text)
				// Consume typing and option edits before applying a completed request.
				_ = input.Changed()
				raw := strings.TrimSpace(m.enqueuePR)
				if discovery.err != nil || discovery.inventory.State != "complete" && len(discovery.inventory.Repos) == 0 {
					color := pal.TextMuted
					if discovery.err != nil && !missingWatchRoute(discovery.err) {
						color = pal.Danger
					}
					ui.Text(c, m.discoveryState(discovery)).FontSize(12).TextColor(color)
					if !missingWatchRoute(discovery.err) {
						ui.Text(c, m.Text("discoveryShortcuts")).FontSize(12).TextColor(pal.TextMuted)
					}
				}
				if len(repos) > 0 && (raw == "" || isPositiveDigits(strings.TrimPrefix(raw, "#"))) {
					if len(repos) > 8 || m.manualRepoQuery != "" {
						m.searchBox(c, &m.manualRepoQuery, "searchRepos")
					}
					ui.Row(c).Wrap().Gap(8).Children(func() {
						for _, r := range repos {
							if r.Name != m.selectedEnqRepo && !strings.Contains(store.RepoKey(r.Name), store.RepoKey(m.manualRepoQuery)) {
								continue
							}
							if r.Name == "" {
								continue
							}
							if uiButtonChoice(c, m.manualChoiceLabel(r), r.Name == m.selectedEnqRepo).Disabled(busy).Clicked() {
								m.selectedEnqRepo = r.Name
							}
						}
					})
				}
				ui.Box(c).FillWidth().Height(1).Background(pal.Border)
				ui.Text(c, m.Text("cfgEffort")).FontSize(12).Bold().TextColor(pal.TextMuted)
				uiSegmented(c, &m.enqueueEffortIdx, m.effortChoiceLabels(), "wb-enq-effort")
				ui.Checkbox(c, &m.enqueueFull, m.Text("fullReviewCheckbox"))
				ui.Text(c, m.Text("cfgIntensity")).FontSize(12).Bold().TextColor(pal.TextMuted)
				uiSegmented(c, &m.enqueueIntensityIdx, m.intensityChoiceLabels(), "wb-enq-intensity")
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
					earlierAccepted := err == nil && key == m.enqueueEarlierAccepted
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
						case raw != "" && err != nil:
							ui.Text(c, m.Text("refInvalid")).FontSize(13).TextColor(pal.Danger)
						case raw != "":
							ui.Text(c, ref).FontSize(13).Bold().TextColor(pal.Accent)
						}
					})
					ui.Spacer(c)
					if busy {
						ui.Spinner(c).Size(14, 14).TextColor(pal.Accent)
					}
					canSubmit := m.enqueueAdvOpen && err == nil && !busy && (!earlierAccepted || m.enqueueRepeatAllowed)
					submit := uiButton(c, m.Text("qEnqueueBtn"), btnPrimary).Disabled(!canSubmit)
					if canSubmit && !armedNow && (submit.Clicked() || input.Submitted()) {
						if action := m.prepareManualEnqueue(); action != nil {
							m.Run(action)
						}
					}
				})
			})
		})
	})
}
