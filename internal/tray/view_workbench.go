package tray

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/docs/assets"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/gh"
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
	m.compactDetail, m.enqueueAdvOpen = false, false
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
	if m.notificationView() != nil {
		m.enqueueAdvOpen = false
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
	m.sidebarWidth = min(m.sidebarWidth, width-460)
	var filtered []RepoGroup
	ui.Split(c, &m.sidebarWidth, func() {
		filtered = m.sidebar(c, attempts, prs, groups, attention)
	}, func() {
		m.detail(c, groups, filtered)
	}).Grow(1)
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
					m.SetWBMode(wbModePRs)
				}
			}
		})
		if width >= 930 && width-m.sidebarWidth > 615 {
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

type reviewResult struct {
	ref string
	err error
}

// Only the view goroutine owns the form. A result can arrive after leaving
// the page, so report it in place without navigating away from another PR.
func (m *Model) submitReview(ref string) {
	if m.enqueueResult != nil {
		return
	}
	result := make(chan reviewResult, 1)
	m.enqueueResult = result
	m.enqueueError, m.enqueueSuccess = "", ""
	effort, full := m.enqueueModeParams()
	intensity := intensityChoice(m.enqueueIntensityIdx)
	m.Run(func(ctx context.Context) error {
		err := m.EnqueueCustom(ctx, ref, "", effort, intensity, full)
		result <- reviewResult{ref: ref, err: err}
		return err
	})
}

func (m *Model) manualReview(c *ui.Context) {
	pal := dohnaPal(c)
	cfg, _ := m.ConfigAndMetrics()
	repos := cfg.Config.Repos
	if m.enqueueResult == nil {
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
	select {
	case result := <-m.enqueueResult:
		m.enqueueResult = nil
		if result.err != nil {
			m.enqueueError = firstLine(result.err.Error())
		} else {
			m.enqueueSuccess = result.ref
			m.enqueuePR = ""
		}
	default:
	}
	busy := m.enqueueResult != nil
	ui.Scroll(c).Grow(1).Key("manual-review").Children(func() {
		ui.Column(c).FillWidth().MaxWidth(820).AlignSelf(ui.Center).Padding(20).Gap(16).Children(func() {
			dohnaSectionHeader(c, "PR", m.Text("qEnqueueTitle"), true)
			ui.Column(c).FillWidth().Padding(20).Gap(14).Draw(func(p *ui.Painter, r ui.Rect) {
				drawChamferSurface(p, r, 12, pal.Surface, pal.Border, dohnaYellow, accentTop, 3, false, true, pal.StripeB)
			}).Children(func() {
				old := m.enqueuePR
				ui.Text(c, m.Text("refHint")).FontSize(13).Bold().TextColor(pal.Text)
				input := ui.TextInputBase(c, &m.enqueuePR).
					AutoFocus().ReadOnly(busy).FillWidth().Padding(12).
					Placeholder(m.Text("qPRPlaceholder")).Background(pal.InputBg).
					Border(1, pal.BorderStrong).FontSize(15).TextColor(pal.Text)
				if old != m.enqueuePR {
					m.enqueueError, m.enqueueSuccess = "", ""
				}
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
								m.enqueueError = ""
							}
						}
					})
				}
				ref := normalizePRRef(raw, m.selectedEnqRepo)
				_, _, _, err := gh.ParseRef(ref)
				switch {
				case m.enqueueError != "":
					ui.Text(c, m.enqueueError).FontSize(13).TextColor(dohnaCoral)
				case m.enqueueSuccess != "":
					ui.Row(c).Wrap().Gap(12).AlignItems(ui.Center).Children(func() {
						ui.Text(c, fmt.Sprintf(m.Text("reviewRequested"), m.enqueueSuccess)).Bold().TextColor(pal.link())
						if dohnaButtonSmall(c, m.Text("wbModeJobs"), variantCyan).Clicked() {
							m.queueFilter = 0
							m.SetWBMode(wbModeJobs)
							m.enqueueAdvOpen = false
						}
					})
				case raw != "" && err != nil:
					ui.Text(c, m.Text("refInvalid")).FontSize(12.5).TextColor(dohnaCoral)
				case raw != "":
					ui.Text(c, ref).FontSize(13).Bold().TextColor(pal.link())
				}
				ui.Box(c).FillWidth().Height(1).Background(pal.Border)
				ui.Text(c, m.Text("reviewMode")).FontSize(12).Bold().TextColor(pal.Muted)
				dohnaSegmented(c, &m.enqueueModeIdx, []string{m.Text("modeSmart"), m.Text("modeDeep"), m.Text("modeFast")}, "wb-enq-mode")
				ui.Text(c, m.Text("cfgIntensity")).FontSize(12).Bold().TextColor(pal.Muted)
				dohnaSegmented(c, &m.enqueueIntensityIdx, m.intensityChoiceLabels(), "wb-enq-intensity")
				ui.Row(c).FillWidth().Wrap().Gap(12).AlignItems(ui.Center).Children(func() {
					if dohnaButton(c, m.Text("cancel"), variantSecondary).Clicked() || c.Shortcut(0, ui.KeyEscape) {
						m.enqueueAdvOpen = false
					}
					ui.Spacer(c)
					if busy {
						ui.Spinner(c).Size(14, 14).TextColor(pal.link())
					}
					submit := dohnaButton(c, m.Text("qEnqueueBtn"), variantPrimary).Disabled(err != nil || busy)
					if !busy && err == nil && (submit.Clicked() || input.Submitted()) {
						m.submitReview(ref)
					}
				})
			})
			m.setupLinks(c)
		})
	})
}
