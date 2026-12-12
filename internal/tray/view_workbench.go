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

func (m *Model) workbenchTabs(c *ui.Context, count int) {
	mode := m.WBMode()
	next := mode
	m.secondaryTabs(c, "inbox-sections", &next, []string{
		fmt.Sprintf(m.Text("wbModeInbox"), count),
		m.Text("wbModePRs"),
	})
	if next != mode {
		m.returnToList()
		m.SetWBMode(next)
	}
}

func (m *Model) workbench(c *ui.Context, attempts []engine.AttemptView, prs []engine.PRView, groups []RepoGroup, drafts []store.DraftSummary, access []gh.RepoAccess) {
	width, _ := c.Size()
	if m.notificationView() != nil || m.WBMode() == wbModeJobs {
		m.setManualReviewOpen(false)
	}
	if m.enqueueAdvOpen {
		m.manualReview(c)
		return
	}
	attention := attentionItems(groups, access)
	if m.WBMode() == wbModeJobs {
		ui.Column(c).Grow(1).MinHeight(0).Padding(16, 20).Gap(14).Children(func() {
			m.jobsQueue(c, attempts, prs, groups, resolvedDrafts(drafts))
		})
		return
	}
	if width < compactWidth {
		ui.Column(c).Grow(1).MinHeight(0).Children(func() {
			if !m.compactDetail && m.notificationView() == nil {
				m.sidebar(c, attempts, prs, groups, attention)
				return
			}
			if dohnaButtonSmall(c, m.Text("backToList"), variantSecondary).AlignSelf(ui.Start).Margin(8, 12, 0, 12).Clicked() {
				m.returnToList()
			}
			filtered := m.filteredGroups(groups)
			if m.WBMode() == wbModeInbox {
				filtered = inboxGroups(attention)
			}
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
		filtered = m.sidebar(c, attempts, prs, groups, attention)
	}, func() {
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
	pal := dohnaPal(c)
	width, _ := c.Size()
	ui.Row(c).FillWidth().AlignItems(ui.Center).Padding(22).Gap(18).
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawChamferSurface(p, r, 16, pal.Surface, pal.Border, dohnaMagenta, accentTop, 3, false, true, pal.StripeA)
		}).Children(func() {
		ui.Column(c).Grow(1).Basis(0).MinWidth(0).Gap(14).Children(func() {
			dohnaStickerShadow(c, "MARGO", dohnaYellow, dohnaInk, dohnaMagenta, -2).AlignSelf(ui.Start)
			ui.Text(c, m.Text(msg)).FontSize(23).Bold().TextColor(pal.Text)
			switch msg {
			case "empty":
				ui.Text(c, m.Text("emptyHint")).FontSize(13).TextColor(pal.Muted)
				m.setupLinks(c)
			case "noMatches":
				ui.Text(c, m.Text("noMatchesHint")).FontSize(13).TextColor(pal.Muted)
				if dohnaButton(c, m.Text("clearFilters"), variantCyan).AlignSelf(ui.Start).Clicked() {
					m.searchQuery, m.filterTab = "", 0
				}
			case "attnAccess":
				if dohnaButton(c, m.Text("navRepos"), variantCyan).AlignSelf(ui.Start).Clicked() {
					m.openRepoList("")
				}
			case "inboxEmpty":
				if dohnaButton(c, m.Text("wbModePRs"), variantCyan).AlignSelf(ui.Start).Clicked() {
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
		if dohnaButtonSmall(c, m.Text("navRepos"), variantSecondary).Clicked() {
			m.openRepoList("")
		}
		if dohnaButtonSmall(c, m.Text("subModel"), variantSecondary).Clicked() {
			m.JumpToModelSettings()
		}
	})
}

func (m *Model) manualReview(c *ui.Context) {
	pal := dohnaPal(c)
	cfg, _ := m.ConfigAndMetrics()
	repos := cfg.Config.Repos
	before := m.manualEnqueueForm()
	busy := m.manualEnqueueBusy()
	if !busy {
		valid := false
		for _, r := range repos {
			if r.Name == m.selectedEnqRepo {
				valid = true
				break
			}
		}
		if !valid {
			m.selectedEnqRepo = ""
			if len(repos) == 1 {
				m.selectedEnqRepo = repos[0].Name
			}
		}
	}
	ui.Scroll(c).Grow(1).Key("manual-review").Children(func() {
		ui.Column(c).FillWidth().MaxWidth(820).AlignSelf(ui.Center).Padding(20).Gap(16).Children(func() {
			dohnaSectionHeader(c, "PR", m.Text("qEnqueueTitle"), true)
			ui.Column(c).FillWidth().Padding(20).Gap(14).Draw(func(p *ui.Painter, r ui.Rect) {
				drawChamferSurface(p, r, 12, pal.Surface, pal.Border, dohnaYellow, accentTop, 3, false, true, pal.StripeB)
			}).Children(func() {
				ui.Text(c, m.Text("refHint")).FontSize(13).Bold().TextColor(pal.Text)
				input := ui.TextInputBase(c, &m.enqueuePR).
					AutoFocus().ReadOnly(busy).FillWidth().Padding(12).
					Placeholder(m.Text("qPRPlaceholder")).Background(pal.InputBg).
					Border(1, pal.BorderStrong).FontSize(15).TextColor(pal.Text)
				// Consume typing and option edits before applying a completed request.
				_ = input.Changed()
				raw := strings.TrimSpace(m.enqueuePR)
				if len(repos) > 0 && (raw == "" || isPositiveDigits(strings.TrimPrefix(raw, "#"))) {
					ui.Row(c).Wrap().Gap(8).Children(func() {
						for _, r := range repos {
							if r.Name == "" {
								continue
							}
							v := variantSecondary
							if r.Name == m.selectedEnqRepo {
								v = variantCyan
							}
							if dohnaButtonSmall(c, r.Name, v).Disabled(busy).Clicked() {
								m.selectedEnqRepo = r.Name
							}
						}
					})
				}
				ui.Box(c).FillWidth().Height(1).Background(pal.Border)
				ui.Text(c, m.Text("reviewMode")).FontSize(12).Bold().TextColor(pal.Muted)
				dohnaSegmented(c, &m.enqueueModeIdx, []string{m.Text("modeSmart"), m.Text("modeDeep"), m.Text("modeFast")}, "wb-enq-mode")
				ui.Text(c, m.Text("cfgIntensity")).FontSize(12).Bold().TextColor(pal.Muted)
				dohnaSegmented(c, &m.enqueueIntensityIdx, m.intensityChoiceLabels(), "wb-enq-intensity")
				if m.manualEnqueueForm() != before {
					m.manualEnqueueEdited()
				}
				// The reply and Cancel can arrive in one frame. Let the close
				// event end the session before settling the waiting result.
				feedback := ui.Column(c).FillWidth()
				ui.Row(c).FillWidth().Wrap().Gap(12).AlignItems(ui.Center).Children(func() {
					if dohnaButton(c, m.Text("cancel"), variantSecondary).Clicked() || c.Shortcut(0, ui.KeyEscape) {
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
							ui.Text(c, firstLine(enqueueErr.Error())).FontSize(13).TextColor(dohnaCoral)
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
								ui.Text(c, fmt.Sprintf(m.Text(label), target)).Bold().TextColor(pal.link())
								if earlierAccepted && !repeatAllowed && !busy &&
									dohnaButtonSmall(c, m.Text("reviewAgain"), variantSecondary).Clicked() {
									m.enqueueRepeatAllowed = true
									m.enqueueFormError = nil
									armedNow = true
								}
								if dohnaButtonSmall(c, m.Text("wbModeJobs"), variantCyan).Clicked() {
									m.queueFilter = 0
									m.SetWBMode(wbModeJobs)
									m.setManualReviewOpen(false)
								}
							})
						case enqueueErr != nil:
							// The error already describes the current input.
						case raw != "" && err != nil:
							ui.Text(c, m.Text("refInvalid")).FontSize(12.5).TextColor(dohnaCoral)
						case raw != "":
							ui.Text(c, ref).FontSize(13).Bold().TextColor(pal.link())
						}
					})
					ui.Spacer(c)
					if busy {
						ui.Spinner(c).Size(14, 14).TextColor(pal.link())
					}
					canSubmit := m.enqueueAdvOpen && err == nil && !busy && (!earlierAccepted || m.enqueueRepeatAllowed)
					submit := dohnaButton(c, m.Text("qEnqueueBtn"), variantPrimary).Disabled(!canSubmit)
					if canSubmit && !armedNow && (submit.Clicked() || input.Submitted()) {
						if action := m.prepareManualEnqueue(); action != nil {
							m.Run(action)
						}
					}
				})
			})
			m.setupLinks(c)
		})
	})
}
