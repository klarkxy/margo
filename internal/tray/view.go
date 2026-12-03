package tray

import (
	"context"
	"fmt"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/store"
)

func badgeText(m *Model, badge Badge) string {
	switch badge {
	case BadgeRunning:
		return m.Text("running")
	case BadgeQueued:
		return m.Text("queued")
	case BadgePending:
		return m.Text("pending")
	case BadgeError:
		return m.Text("error")
	case BadgeManual:
		return m.Text("manual")
	}
	return ""
}

func selectedItem(m *Model, groups []RepoGroup) (PRItem, bool) {
	repo, number := m.Selection()
	for _, group := range groups {
		for _, item := range group.Items {
			if item.Repo == repo && item.Number == number {
				return item, true
			}
		}
	}
	for _, group := range groups {
		if len(group.Items) > 0 {
			return group.Items[0], false
		}
	}
	return PRItem{}, false
}

func (m *Model) filteredGroups(groups []RepoGroup) []RepoGroup {
	query := strings.ToLower(strings.TrimSpace(m.searchQuery))
	tab := m.filterTab
	if query == "" && tab == 0 {
		return groups
	}
	var out []RepoGroup
	for _, group := range groups {
		var items []PRItem
		for _, item := range group.Items {
			if !matchesTab(item, tab) {
				continue
			}
			if query != "" && !matchesQuery(item, query) {
				continue
			}
			items = append(items, item)
		}
		if len(items) > 0 {
			out = append(out, RepoGroup{Repo: group.Repo, Items: items})
		}
	}
	return out
}

func matchesTab(item PRItem, tab int) bool {
	switch tab {
	case 1:
		return item.HasDraft
	case 2:
		for _, j := range item.Jobs {
			if j.Status == store.JobStatusRunning || j.Status == store.JobStatusQueued {
				return true
			}
		}
		return false
	case 3:
		for _, j := range item.Jobs {
			if relevantError(j) {
				return true
			}
		}
		return false
	default:
		return true
	}
}

func matchesQuery(item PRItem, q string) bool {
	if strings.Contains(strings.ToLower(item.Repo), q) {
		return true
	}
	if strings.Contains(strings.ToLower(item.Title), q) {
		return true
	}
	if strings.Contains(strings.ToLower(item.Author), q) {
		return true
	}
	fullRef := strings.ToLower(fmt.Sprintf("%s#%d", item.Repo, item.Number))
	if strings.Contains(fullRef, q) {
		return true
	}
	numStr := fmt.Sprintf("#%d", item.Number)
	return strings.Contains(numStr, q) || strings.Contains(fmt.Sprint(item.Number), q)
}

func (m *Model) View(c *ui.Context) {
	status, jobs, _, drafts, lastErr, online := m.Snapshot()
	allGroups := m.Groups()
	if m.sidebarWidth <= 0 {
		m.sidebarWidth = 340
	} else if m.sidebarWidth < 240 {
		m.sidebarWidth = 240
	}

	// Follow OS appearance by default; allow explicit Light/Dark override in Settings.
	dark := c.Theme() != nil && c.Theme().Dark
	switch m.themeMode {
	case 1:
		dark = false
	case 2:
		dark = true
	}
	pal := paletteFor(dark)

	ui.Themed(c, neoTheme(dark)).Fill().Background(pal.Canvas).Children(func() {
		ui.Column(c).Fill().Children(func() {
			m.topBar(c, status, online)
			m.tickerBar(c, status, jobs, drafts, online, lastErr)
			m.navBar(c, jobs, drafts)
			switch m.ActivePage() {
			case 0:
				m.overviewPage(c, status, jobs, drafts, online)
			case 2:
				m.queuePage(c, status, jobs, allGroups)
			case 3:
				m.settingsPage(c)
			case 4:
				m.usagePage(c)
			default:
				var filtered []RepoGroup
				ui.Split(c, &m.sidebarWidth, func() {
					filtered = m.sidebar(c, allGroups)
				}, func() {
					m.detail(c, filtered)
				}).Grow(1)
			}
			m.publishDialog(c)
		})
	})
}

func (m *Model) topBar(c *ui.Context, status api.Status, online bool) {
	pal := neoPal(c)
	ui.Row(c).
		Background(pal.HeaderBg).
		BorderWidth(0, 0, 2.5, 0).
		BorderColor(pal.HeaderBorder).
		PaddingX(16).
		PaddingY(10).
		Gap(10).
		AlignItems(ui.Center).
		Shrink(0).
		Children(func() {
			ui.Box(c).
				Size(34, 34).
				Radius(2).
				Background(neoPink).
				Border(2, pal.Border).
				Shadow(3, 3, 0, 0, pal.Shadow).
				Center().
				Shrink(0).
				Children(func() {
					ui.Text(c, "M").FontSize(18).Bold().TextColor(neoInk)
				})

			wordmarkBg := pal.Surface
			wordmarkFg := pal.Text
			if pal.Dark {
				wordmarkBg = neoYellow
				wordmarkFg = neoInk
			}
			ui.Row(c).
				PaddingX(12).
				PaddingY(5).
				Radius(2).
				Background(wordmarkBg).
				Border(2, pal.Border).
				Shadow(3, 3, 0, 0, pal.Shadow).
				Gap(8).
				AlignItems(ui.Center).
				Shrink(0).
				Children(func() {
					ui.Text(c, "MARGO").FontSize(16).Bold().LetterSpacing(1.2).TextColor(wordmarkFg).NoWrap()
					if online && status.Version != "" {
						ui.Box(c).
							PaddingX(5).
							PaddingY(1).
							Radius(2).
							Background(pal.TagBg).
							Children(func() {
								ui.Text(c, status.Version).FontSize(10.5).Bold().TextColor(pal.TagText).NoWrap()
							})
					}
				})

			if !online {
				neoSticker(c, m.Text("serviceOffline"), neoCoral, neoPureWhite, -2)
				if m.StartService != nil && neoButton(c, m.Text("startService"), variantPink).Clicked() {
					go m.StartService()
				}
			} else {
				m.quotaBadge(c, status)
			}

			ui.Spacer(c)

			if status.Jobs[store.JobStatusError] > 0 {
				if neoButton(c, m.Text("retryAll"), variantCoral).Clicked() {
					m.Run(m.RetryAll)
				}
			}

			pauseLabel := m.Text("pause")
			pauseVariant := variantWhite
			if status.Paused {
				pauseLabel = m.Text("resume")
				pauseVariant = variantPink
			}
			if neoButton(c, pauseLabel, pauseVariant).Clicked() {
				m.Run(func(ctx context.Context) error {
					if status.Paused {
						return m.Resume(ctx)
					}
					return m.Pause(ctx)
				})
			}

			if m.Quit != nil && neoButton(c, m.Text("quitTray"), variantWhite).Clicked() {
				m.Quit()
			}
		})
}

func (m *Model) quotaBadge(c *ui.Context, status api.Status) {
	pal := neoPal(c)
	ui.Row(c).
		PaddingX(10).
		PaddingY(5).
		Radius(2).
		Background(pal.Surface).
		Border(2, pal.Border).
		Shadow(3, 3, 0, 0, pal.Shadow).
		Gap(10).
		AlignItems(ui.Center).
		Shrink(0).
		Children(func() {
			m.quotaMeter(c, m.Text("quotaHour"), status.Watch.Hour, status.Watch.HourLimit)
			ui.Box(c).Size(2, 16).Background(pal.Border).Shrink(0)
			m.quotaMeter(c, m.Text("quotaDay"), status.Watch.Day, status.Watch.DayLimit)
		})
}

func (m *Model) quotaMeter(c *ui.Context, label string, used, limit int) {
	pal := neoPal(c)
	hi := float64(limit)
	if hi <= 0 {
		hi = 1
	}
	ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
		ui.Text(c, label).FontSize(11).Bold().TextColor(pal.Muted).NoWrap()
		ui.Text(c, fmt.Sprintf("%d/%d", used, limit)).
			FontSize(12).
			Bold().
			TextColor(pal.Text).
			NoWrap().
			ContentTransition(ui.ContentTransition{Numeric: true})
		ui.Meter(c, float64(used), 0, hi, &ui.MeterLevels{
			Warning:       hi * 0.75,
			Critical:      hi * 0.92,
			NormalColor:   neoMint,
			WarningColor:  neoYellow,
			CriticalColor: neoCoral,
		}).Width(44).Height(8).Border(1.5, pal.Border).Radius(1).Background(pal.CanvasDim)
	})
}

func (m *Model) tickerBar(c *ui.Context, status api.Status, jobs []store.Job, drafts []store.Draft, online bool, lastErr error) {
	pal := neoPal(c)
	var running, queued, pending, errCount int
	for _, job := range jobs {
		switch {
		case job.Status == store.JobStatusRunning:
			running++
		case job.Status == store.JobStatusQueued:
			queued++
		case relevantError(job):
			errCount++
		}
	}
	for _, d := range drafts {
		if d.Status == store.DraftOpen {
			pending++
		}
	}

	dotColor := neoMint
	statusText := m.Text("online")
	pulse := online && !status.Paused
	if !online {
		dotColor = neoCoral
		statusText = m.Text("serviceOffline")
		pulse = false
	} else if status.Paused {
		dotColor = neoYellow
		statusText = m.Text("paused")
	} else if running > 0 {
		dotColor = neoBlue
	}

	ui.Row(c).
		Background(pal.TickerBg).
		PaddingX(16).
		PaddingY(6).
		Gap(10).
		AlignItems(ui.Center).
		Shrink(0).
		Children(func() {
			neoStatusDot(c, dotColor, pulse)
			ui.Text(c, statusText).FontSize(11.5).Bold().LetterSpacing(0.8).TextColor(pal.TickerText).NoWrap()

			neoStarIcon(c, 11, pal.TickerText)
			m.tickerMetric(c, m.Text("running"), running, neoBlue)

			neoStarIcon(c, 11, pal.TickerText)
			m.tickerMetric(c, m.Text("queued"), queued, neoPink)

			neoStarIcon(c, 11, pal.TickerText)
			m.tickerMetric(c, m.Text("pending"), pending, neoYellow)

			neoStarIcon(c, 11, pal.TickerText)
			m.tickerMetric(c, m.Text("error"), errCount, neoCoral)

			ui.Spacer(c)

			errMsg := ""
			if err := m.ActionError(); err != nil {
				errMsg = firstLine(err.Error())
			} else if lastErr != nil {
				errMsg = firstLine(lastErr.Error())
			}
			if errMsg != "" {
				ui.Row(c).
					PaddingX(8).
					PaddingY(2).
					Radius(2).
					Background(neoCoral).
					Border(1.5, neoPureWhite).
					Shrink(1).
					Children(func() {
						ui.Text(c, errMsg).FontSize(11).Bold().TextColor(neoPureWhite).MaxLines(1).Ellipsis("...")
					})
			}
		})
}

func (m *Model) tickerMetric(c *ui.Context, label string, count int, highlight ui.Color) {
	numColor := neoPureWhite
	if count > 0 {
		numColor = highlight
	}
	ui.Row(c).Gap(5).AlignItems(ui.Center).Shrink(0).Children(func() {
		ui.Text(c, label).FontSize(11).Bold().LetterSpacing(0.5).TextColor(neoYellow).NoWrap()
		ui.Text(c, fmt.Sprint(count)).
			FontSize(11.5).
			Bold().
			TextColor(numColor).
			NoWrap().
			ContentTransition(ui.ContentTransition{Numeric: true})
	})
}

func (m *Model) sidebar(c *ui.Context, allGroups []RepoGroup) []RepoGroup {
	pal := neoPal(c)
	totalPRs := 0
	for _, g := range allGroups {
		totalPRs += len(g.Items)
	}
	var filtered []RepoGroup

	ui.Column(c).
		Fill().
		Background(pal.Canvas).
		BorderWidth(0, 2, 0, 0).
		BorderColor(pal.Border).
		Padding(14).
		Gap(10).
		Children(func() {
			ui.Row(c).AlignItems(ui.Center).Gap(8).Shrink(0).Children(func() {
				neoSectionHeading(c, m.Text("pull requests"), neoPink)
				ui.Spacer(c)
				ui.Box(c).
					PaddingX(7).
					PaddingY(2).
					Radius(2).
					Background(pal.TagBg).
					Border(1.5, pal.Border).
					Children(func() {
						ui.Text(c, fmt.Sprint(totalPRs)).
							FontSize(11.5).
							Bold().
							TextColor(pal.TagText).
							ContentTransition(ui.ContentTransition{Numeric: true})
					})
			})

			m.searchBox(c)
			m.filterTabs(c)

			filtered = m.filteredGroups(allGroups)
			selRepo, selNum := m.Selection()

			if len(allGroups) == 0 {
				m.sidebarEmpty(c, m.Text("empty"))
				return
			}
			if len(filtered) == 0 {
				m.sidebarEmpty(c, m.Text("noMatches"))
				return
			}

			ui.Scroll(c).Grow(1).Children(func() {
				ui.Column(c).Gap(10).Padding(0, 6, 8, 0).Children(func() {
					for _, group := range filtered {
						ui.Row(c).Gap(6).AlignItems(ui.Center).Padding(2, 0, 0, 0).Children(func() {
							ui.Box(c).Size(8, 8).Background(pal.Border).Shrink(0)
							ui.Text(c, group.Repo).FontSize(12).Bold().LetterSpacing(0.4).TextColor(pal.Text)
						})
						for _, item := range group.Items {
							item := item
							selected := item.Repo == selRepo && item.Number == selNum
							m.sidebarItemCard(c, item, selected)
						}
					}
				})
			})
		})
	return filtered
}

func (m *Model) searchBox(c *ui.Context) {
	pal := neoPal(c)
	ui.Row(c).
		FillWidth().
		PaddingX(10).
		PaddingY(6).
		Radius(2).
		Background(pal.Surface).
		Border(2, pal.Border).
		Shadow(3, 3, 0, 0, pal.Shadow).
		AlignItems(ui.Center).
		Gap(6).
		Shrink(0).
		Children(func() {
			ui.Text(c, "/").FontSize(13).Bold().TextColor(pal.Muted).Shrink(0)
			ui.TextInputBase(c, &m.searchQuery).
				Grow(1).
				Placeholder(m.Text("searchPR")).
				FontSize(12.5).
				TextColor(pal.Text)
			if m.searchQuery != "" {
				clearBtn := ui.ButtonBase(c).
					PaddingX(5).
					PaddingY(1).
					Radius(2).
					Background(pal.CanvasDim).
					Border(1.5, pal.Border).
					Cursor(ui.CursorPointer).
					Children(func() {
						ui.Text(c, "X").FontSize(10).Bold().TextColor(pal.Text)
					})
				if clearBtn.Clicked() {
					m.searchQuery = ""
				}
			}
		})
}

func (m *Model) filterTabs(c *ui.Context) {
	pal := neoPal(c)
	labels := []string{
		m.Text("filterAll"),
		m.Text("filterPending"),
		m.Text("filterActive"),
		m.Text("filterError"),
	}
	tabs := ui.TabsBase(c, &m.filterTab, len(labels))
	tabs.List.
		FillWidth().
		Gap(4).
		Padding(3).
		Radius(2).
		Background(pal.Surface).
		Border(2, pal.Border).
		Shadow(3, 3, 0, 0, pal.Shadow).
		Children(func() {
			for i, lbl := range labels {
				active := m.filterTab == i
				tab := tabs.Tab(i).
					Grow(1).
					Center().
					PaddingY(5).
					PaddingX(4).
					Radius(2).
					Cursor(ui.CursorPointer)
				fg := pal.Text
				if active {
					fg = neoInk
					tab.Background(neoYellow).
						Border(1.5, pal.Border).
						Transition(ui.ElementTransition{
							Match:     "sidebar-filter-active",
							Colors:    true,
							Animation: &ui.Snappy,
						})
				} else if tab.Hovered() {
					tab.Background(pal.SurfaceHover)
				}
				tab.Children(func() {
					ui.Text(c, lbl).FontSize(11.5).Bold().TextColor(fg).NoWrap()
				})
			}
		})
}

func (m *Model) sidebarEmpty(c *ui.Context, msg string) {
	pal := neoPal(c)
	ui.Column(c).
		FillWidth().
		Padding(18).
		Radius(2).
		Background(pal.Surface).
		Border(2, pal.Border).
		Shadow(4, 4, 0, 0, pal.Shadow).
		Center().
		Gap(6).
		Children(func() {
			neoSticker(c, "EMPTY", pal.CanvasDim, pal.Text, -2)
			ui.Text(c, msg).FontSize(13).Bold().TextColor(pal.Muted)
		})
}

func (m *Model) sidebarItemCard(c *ui.Context, item PRItem, selected bool) {
	pal := neoPal(c)
	key := fmt.Sprintf("pr:%s#%d", item.Repo, item.Number)
	label := item.Title
	if label == "" {
		label = fmt.Sprintf("%s#%d", item.Repo, item.Number)
	}

	row := ui.ButtonBase(c).
		Key(key).
		FillWidth().
		PaddingX(10).
		PaddingY(9).
		Radius(2).
		Border(2, pal.Border).
		Cursor(ui.CursorPointer).
		Transition(neoCardTransition)

	hovered := row.Hovered()
	pressed := row.Pressed()

	bg := pal.Surface
	titleFg := pal.Text
	var dx, dy float32
	var sx, sy float32 = 3.5, 3.5
	if selected {
		bg = neoYellow
		titleFg = neoInk
		sx, sy = 4.5, 4.5
		dx, dy = -1, -1
	} else if hovered {
		bg = pal.SurfaceHover
		sx, sy = 4.5, 4.5
		dx, dy = -1, -1
	}
	if pressed {
		dx, dy = 2, 2
		sx, sy = 1, 1
	}

	row.Background(bg).
		Shadow(sx, sy, 0, 0, pal.Shadow).
		AnimatePose(ui.Pose{X: dx, Y: dy}, ui.Snappy).
		Children(func() {
			ui.Column(c).FillWidth().Gap(5).Children(func() {
				ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
					ui.Box(c).
						PaddingX(5).
						PaddingY(1).
						Radius(2).
						Background(pal.TagBg).
						Shrink(0).
						Children(func() {
							ui.Text(c, fmt.Sprintf("#%d", item.Number)).FontSize(11).Bold().TextColor(pal.TagText).NoWrap()
						})
					ui.Spacer(c)
					if text := badgeText(m, item.Badge); text != "" {
						bBg, bFg := neoBadgeColors(pal, item.Badge)
						ui.Row(c).
							PaddingX(6).
							PaddingY(2).
							Radius(2).
							Background(bBg).
							Border(1.5, neoInk).
							Gap(4).
							AlignItems(ui.Center).
							Shrink(0).
							Children(func() {
								if item.Badge == BadgeRunning {
									ui.Spinner(c).Size(11, 11).TextColor(bFg)
								}
								ui.Text(c, text).FontSize(10.5).Bold().TextColor(bFg).NoWrap()
							})
					}
				})
				ui.Text(c, label).
					FontSize(13).
					Bold().
					TextColor(titleFg).
					MaxLines(2).
					Ellipsis("...")
			})
		})

	if row.Clicked() {
		m.Select(item.Repo, item.Number)
		if m.Redraw != nil {
			m.Redraw()
		}
	}
}

func (m *Model) detail(c *ui.Context, allGroups []RepoGroup) {
	pal := neoPal(c)
	item, exact := selectedItem(m, allGroups)
	if !exact && item.Repo != "" {
		m.Select(item.Repo, item.Number)
	}

	ui.Scroll(c).Fill().Background(pal.Canvas).Children(func() {
		ui.Column(c).Padding(20).Gap(16).Children(func() {
			if item.Repo == "" {
				m.detailEmptyHero(c)
				return
			}

			key := fmt.Sprintf("detail:%s#%d", item.Repo, item.Number)
			ui.Column(c).Key(key).Gap(16).Transition(neoPanelTransition).Children(func() {
				m.heroPRCard(c, item)
				m.jobList(c, item)
				if item.HasDraft {
					m.draftView(c, item)
				}
				m.warningsView(c, item.Repo, item.Number)
			})
		})
	})
}

func (m *Model) detailEmptyHero(c *ui.Context) {
	pal := neoPal(c)
	ui.Column(c).
		FillWidth().
		Background(pal.Surface).
		Border(2.5, pal.Border).
		Shadow(6, 6, 0, 0, pal.Shadow).
		Radius(2).
		Children(func() {
			ui.Row(c).
				FillWidth().
				PaddingX(14).
				PaddingY(10).
				Background(pal.CanvasDim).
				BorderWidth(0, 0, 2, 0).
				BorderColor(pal.Border).
				AlignItems(ui.Center).
				Children(func() {
					neoWindowDots(c)
					ui.Spacer(c)
					neoHighlightPill(c, "MARGO.LOCAL")
				})
			ui.Column(c).Padding(28).Gap(14).Children(func() {
				ui.Row(c).Gap(10).Children(func() {
					neoSticker(c, "READY", neoYellow, neoInk, -2.5)
					neoSticker(c, "AUTO REVIEW", neoPink, neoInk, 1.5)
					neoSticker(c, "MYGO NATIVE", neoBlue, neoInk, -1)
				})
				ui.Text(c, m.Text("empty")).FontSize(26).Bold().TextColor(pal.Text)
				ui.Box(c).
					PaddingX(12).
					PaddingY(6).
					Background(neoPink).
					Border(2, pal.Border).
					Shadow(4, 4, 0, 0, pal.Shadow).
					AlignSelf(ui.Start).
					Children(func() {
						ui.Text(c, m.Text("selectPR")).FontSize(14).Bold().TextColor(neoInk)
					})
			})
		})
}

func (m *Model) heroPRCard(c *ui.Context, item PRItem) {
	pal := neoPal(c)
	ui.Column(c).
		FillWidth().
		Background(pal.Surface).
		Border(2.5, pal.Border).
		Shadow(6, 6, 0, 0, pal.Shadow).
		Radius(2).
		Children(func() {
			ui.Row(c).
				FillWidth().
				PaddingX(14).
				PaddingY(10).
				Background(pal.CanvasDim).
				BorderWidth(0, 0, 2, 0).
				BorderColor(pal.Border).
				AlignItems(ui.Center).
				Gap(10).
				Children(func() {
					neoWindowDots(c)
					ui.Spacer(c)
					neoHighlightPill(c, fmt.Sprintf("%s#%d", strings.ToUpper(item.Repo), item.Number))
					if strings.HasPrefix(item.HTMLURL, "https://") || strings.HasPrefix(item.HTMLURL, "http://") {
						ui.Link(c, m.Text("openGitHub"), item.HTMLURL).
							PaddingX(8).
							PaddingY(3).
							Radius(2).
							Background(pal.Surface).
							Border(1.5, pal.Border).
							Shadow(2, 2, 0, 0, pal.Shadow).
							FontSize(11.5).
							Bold().
							TextColor(pal.Text)
					}
				})

			ui.Column(c).Padding(18).Gap(12).Children(func() {
				ui.Row(c).Wrap().Gap(10).AlignItems(ui.Center).Children(func() {
					if text := badgeText(m, item.Badge); text != "" {
						bBg, bFg := neoBadgeColors(pal, item.Badge)
						neoSticker(c, text, bBg, bFg, -2)
					}
					if item.Author != "" {
						neoSticker(c, m.Text("author")+": "+item.Author, pal.CanvasDim, pal.Text, 1.2)
					}
					if item.HasDraft && item.Draft.FullReason != "" {
						neoSticker(c, m.Text("fullReview"), neoPink, neoInk, -1)
					}
				})

				title := item.Title
				if title == "" {
					title = fmt.Sprintf("%s#%d", item.Repo, item.Number)
				}
				ui.Text(c, title).
					FontSize(22).
					Bold().
					TextColor(pal.Text).
					ContentTransition(ui.ContentTransition{Morph: true})

				if item.HasDraft && item.Draft.FullReason != "" {
					ui.Box(c).
						PaddingX(10).
						PaddingY(6).
						Background(pal.CanvasDim).
						Border(1.5, pal.Border).
						Children(func() {
							ui.Text(c, m.Text("fullReview")+": "+item.Draft.FullReason).FontSize(12.5).TextColor(pal.Text)
						})
				}

				if !item.HasDraft {
					ui.Row(c).Gap(10).Padding(4, 0, 0, 0).Children(func() {
						if item.Badge == BadgeManual {
							if neoButton(c, m.Text("manualTrigger"), variantYellow).Clicked() {
								m.Run(func(ctx context.Context) error { return m.Enqueue(ctx, item.Repo, item.Number) })
							}
						} else if neoButton(c, m.Text("rerun"), variantPink).Clicked() {
							m.Run(func(ctx context.Context) error { return m.Enqueue(ctx, item.Repo, item.Number) })
						}
					})
				}
			})
		})
}

func (m *Model) jobList(c *ui.Context, item PRItem) {
	if len(item.Jobs) == 0 {
		return
	}
	pal := neoPal(c)
	ui.Column(c).
		FillWidth().
		Background(pal.Surface).
		Border(2, pal.Border).
		Shadow(5, 5, 0, 0, pal.Shadow).
		Radius(2).
		Padding(16).
		Gap(10).
		Children(func() {
			neoSectionHeading(c, m.Text("jobs"), neoBlue)
			for _, job := range item.Jobs {
				job := job
				m.jobRow(c, job)
			}
		})
}

func (m *Model) jobRow(c *ui.Context, job store.Job) {
	pal := neoPal(c)
	statusBg := pal.CanvasDim
	statusFg := pal.Text
	switch job.Status {
	case store.JobStatusRunning:
		statusBg, statusFg = neoBlue, neoInk
	case store.JobStatusQueued:
		statusBg, statusFg = neoPink, neoInk
	case store.JobStatusDone:
		statusBg, statusFg = neoMint, neoInk
	case store.JobStatusError:
		statusBg, statusFg = neoCoral, neoPureWhite
	}

	ui.Column(c).
		Key(fmt.Sprintf("job:%d", job.ID)).
		FillWidth().
		Padding(10).
		Radius(2).
		Background(pal.CanvasDim).
		Border(2, pal.Border).
		Gap(6).
		Children(func() {
			ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Box(c).
					PaddingX(6).
					PaddingY(2).
					Radius(2).
					Background(pal.TagBg).
					Children(func() {
						ui.Text(c, fmt.Sprintf("#%d", job.ID)).FontSize(11).Bold().TextColor(pal.TagText).NoWrap()
					})

				ui.Row(c).
					PaddingX(7).
					PaddingY(2).
					Radius(2).
					Background(statusBg).
					Border(1.5, pal.Border).
					Gap(5).
					AlignItems(ui.Center).
					Children(func() {
						if job.Status == store.JobStatusRunning {
							ui.Spinner(c).Size(11, 11).TextColor(statusFg)
						}
						ui.Text(c, strings.ToUpper(job.Status)).FontSize(11).Bold().TextColor(statusFg).NoWrap()
					})

				if job.Kind != "" {
					ui.Text(c, job.Kind).FontSize(12.5).Bold().TextColor(pal.Text)
				}
				if job.Stage != "" {
					neoHighlightPill(c, job.Stage)
				}
				if job.StartedAt != nil {
					ui.Text(c, job.StartedAt.Format("15:04:05")).FontSize(11.5).TextColor(pal.Muted).NoWrap()
				}

				ui.Spacer(c)

				if job.Status == store.JobStatusError {
					if neoButtonSmall(c, m.Text("retry"), variantYellow).Clicked() {
						m.Run(func(ctx context.Context) error { return m.RetryJob(ctx, job.ID) })
					}
					if neoButtonSmall(c, m.Text("discard"), variantCoral).Clicked() {
						m.Run(func(ctx context.Context) error { return m.DiscardJob(ctx, job.ID) })
					}
				}
			})

			if job.Error != "" {
				ui.Box(c).
					FillWidth().
					PaddingX(10).
					PaddingY(6).
					Radius(2).
					Background(neoCoral).
					Border(1.5, pal.Border).
					Children(func() {
						ui.Text(c, firstLine(job.Error)).FontSize(12).Bold().TextColor(neoPureWhite)
					})
			}
		})
}

func (m *Model) draftView(c *ui.Context, item PRItem) {
	pal := neoPal(c)
	draft := item.Draft
	droppedSet := map[string]bool{}
	for _, id := range m.DropList(draft.ID) {
		droppedSet[id] = true
	}
	keptCount := 0
	for _, f := range draft.Findings {
		if !droppedSet[f.ID] {
			keptCount++
		}
	}

	ui.Column(c).FillWidth().Gap(12).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(10).Children(func() {
			neoSectionHeading(c, fmt.Sprintf("%s #%d", m.Text("pending"), item.Number), neoYellow)
			if len(draft.Findings) > 0 {
				ui.Box(c).
					PaddingX(8).
					PaddingY(3).
					Radius(2).
					Background(neoPink).
					Border(2, pal.Border).
					Shadow(2.5, 2.5, 0, 0, pal.Shadow).
					Children(func() {
						ui.Text(c, fmt.Sprintf(m.Text("keptCount"), keptCount, len(draft.Findings))).
							FontSize(11.5).
							Bold().
							TextColor(neoInk).
							ContentTransition(ui.ContentTransition{Numeric: true})
					})
			}
		})

		for _, f := range draft.Findings {
			f := f
			kept := !droppedSet[f.ID]
			m.findingCard(c, draft.ID, f, kept)
		}

		m.rechecksAndButtons(c, item)
	})
}

func findingKindColors(kind finding.Kind) (bg, fg ui.Color) {
	switch kind {
	case finding.KindBug, finding.KindSecurity:
		return neoCoral, neoPureWhite
	case finding.KindInvestigate:
		return neoBlue, neoInk
	default:
		return neoPink, neoInk
	}
}

func (m *Model) findingCard(c *ui.Context, draftID string, f finding.Finding, kept bool) {
	pal := neoPal(c)
	cardBg := pal.Surface
	sx, sy := float32(4.5), float32(4.5)
	if !kept {
		cardBg = pal.CanvasDim
		sx, sy = 2, 2
	}

	ui.Column(c).
		Key("finding:"+f.ID).
		FillWidth().
		Padding(14).
		Radius(2).
		Background(cardBg).
		Border(2, pal.Border).
		Shadow(sx, sy, 0, 0, pal.Shadow).
		Gap(8).
		Transition(neoShadowTransition).
		Children(func() {
			ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
				checked := kept
				if neoCheckbox(c, &checked, f.Title).Changed() {
					m.SetDropped(draftID, f.ID, !checked)
				}
				ui.Spacer(c)
				if !kept {
					neoSticker(c, m.Text("droppedTag"), pal.TagBg, pal.TagText, -2)
				}
				kBg, kFg := findingKindColors(f.Kind)
				neoSticker(c, strings.ToUpper(string(f.Kind)), kBg, kFg, 1.2)
				if f.Severity != "" {
					neoSticker(c, strings.ToUpper(string(f.Severity)), neoYellow, neoInk, -1)
				}
			})

			if f.Path != "" {
				loc := fmt.Sprintf("%s:%d-%d", f.Path, f.StartLine, f.EndLine)
				ui.Row(c).Children(func() {
					neoHighlightPill(c, loc)
				})
			}

			open := m.IsExpanded(f.ID)
			cp := ui.CollapsibleBase(c, &open)
			cp.Trigger.
				AlignSelf(ui.Start).
				AlignItems(ui.Center).
				Gap(6).
				PaddingX(8).
				PaddingY(4).
				Radius(2).
				Background(pal.CanvasDim).
				Border(1.5, pal.Border).
				Cursor(ui.CursorPointer).
				Children(func() {
					neoChevron(c, 90*cp.Progress())
					ui.Text(c, m.Text("details")).FontSize(12).Bold().TextColor(pal.Text)
				})

			cp.Panel(func() {
				ui.Column(c).
					FillWidth().
					Padding(12).
					Margin(6, 0, 0, 0).
					Radius(2).
					Background(pal.CanvasDim).
					Border(1.5, pal.Border).
					Gap(8).
					Children(func() {
						if f.Scenario != "" {
							m.findingDetailBlock(c, m.Text("scenario"), f.Scenario, neoYellow)
						}
						if len(f.Evidence) > 0 {
							ui.Column(c).FillWidth().Gap(5).Children(func() {
								ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
									ui.Box(c).Size(7, 12).Background(neoBlue).Border(1.5, pal.Border).Shrink(0)
									ui.Text(c, m.Text("evidence")).FontSize(11.5).Bold().TextColor(pal.Text)
								})
								for _, ev := range f.Evidence {
									ui.Row(c).Wrap().Gap(6).AlignItems(ui.Center).Children(func() {
										neoHighlightPill(c, fmt.Sprintf("%s:%d-%d", ev.Path, ev.StartLine, ev.EndLine))
										if ev.Note != "" {
											ui.Text(c, ev.Note).FontSize(12.5).TextColor(pal.Text)
										}
									})
								}
							})
						}
						if f.Example != "" {
							m.findingDetailBlock(c, m.Text("example"), f.Example, neoPink)
						}
						if f.Fix != "" {
							m.findingDetailBlock(c, m.Text("fixDirection"), f.Fix, neoMint)
						}
					})
			}).FillWidth()

			if open != m.IsExpanded(f.ID) {
				m.SetExpanded(f.ID, open)
			}
		})
}

func (m *Model) findingDetailBlock(c *ui.Context, heading, body string, accent ui.Color) {
	pal := neoPal(c)
	ui.Column(c).FillWidth().Gap(4).Children(func() {
		ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
			ui.Box(c).Size(7, 12).Background(accent).Border(1.5, pal.Border).Shrink(0)
			ui.Text(c, heading).FontSize(11.5).Bold().TextColor(pal.Text)
		})
		ui.Box(c).
			FillWidth().
			PaddingX(10).
			PaddingY(7).
			Radius(2).
			Background(pal.Surface).
			Border(1.5, pal.Border).
			Children(func() {
				ui.Text(c, body).FontSize(12.5).LineHeight(1.45).TextColor(pal.Text)
			})
	})
}

func (m *Model) rechecksAndButtons(c *ui.Context, item PRItem) {
	pal := neoPal(c)
	draft := item.Draft
	if len(draft.Rechecks) > 0 {
		ui.Column(c).
			FillWidth().
			Padding(14).
			Radius(2).
			Background(pal.Surface).
			Border(2, pal.Border).
			Shadow(4, 4, 0, 0, pal.Shadow).
			Gap(8).
			Children(func() {
				neoSectionHeading(c, m.Text("rechecks"), neoMint)
				for _, recheck := range draft.Rechecks {
					rcBg := neoMint
					if recheck.Status != finding.RecheckResolved {
						rcBg = neoYellow
					}
					ui.Row(c).
						FillWidth().
						PaddingX(10).
						PaddingY(6).
						Radius(2).
						Background(pal.CanvasDim).
						Border(1.5, pal.Border).
						Gap(8).
						AlignItems(ui.Center).
						Children(func() {
							ui.Box(c).
								PaddingX(6).
								PaddingY(2).
								Radius(2).
								Background(rcBg).
								Border(1.5, neoInk).
								Shrink(0).
								Children(func() {
									ui.Text(c, strings.ToUpper(string(recheck.Status))).FontSize(10.5).Bold().TextColor(neoInk).NoWrap()
								})
							ui.Text(c, strings.TrimSpace(recheck.Title+" "+recheck.Note)).FontSize(12.5).TextColor(pal.Text)
						})
				}
			})
	}

	ui.Row(c).FillWidth().Gap(12).Padding(4, 0, 0, 0).AlignItems(ui.Center).Children(func() {
		if neoButtonStyled(c, m.Text("publish")+" ->", variantYellow, 20, 10, 14).Clicked() {
			m.Run(func(ctx context.Context) error { return m.PreparePublish(ctx, draft.ID) })
		}
		if neoButtonStyled(c, m.Text("rerun"), variantPink, 16, 10, 13.5).Clicked() {
			m.Run(func(ctx context.Context) error { return m.Enqueue(ctx, item.Repo, item.Number) })
		}
		ui.Spacer(c)
		if neoButton(c, m.Text("discardDraft"), variantWhite).Clicked() {
			m.Run(func(ctx context.Context) error { return m.DiscardDraft(ctx, draft.ID) })
		}
	})
}

func (m *Model) warningsView(c *ui.Context, repo string, number int) {
	warnings := m.WarningsForPR(repo, number)
	if len(warnings) == 0 {
		return
	}
	pal := neoPal(c)
	ui.Column(c).
		FillWidth().
		Padding(14).
		Radius(2).
		Background(neoCoral).
		Border(2.5, pal.Border).
		Shadow(5, 5, 0, 0, pal.Shadow).
		Gap(6).
		Children(func() {
			ui.Text(c, m.Text("warnings")).FontSize(14).Bold().TextColor(neoPureWhite)
			for _, warning := range warnings {
				ui.Box(c).
					FillWidth().
					PaddingX(10).
					PaddingY(6).
					Radius(2).
					Background(pal.Surface).
					Border(1.5, pal.Border).
					Children(func() {
						ui.Text(c, warning).FontSize(12.5).Bold().TextColor(pal.Text)
					})
			}
		})
}

func (m *Model) publishDialog(c *ui.Context) {
	open, _, preview, _ := m.ConfirmState()
	if !open {
		return
	}
	pal := neoPal(c)
	ui.DialogBase(c, &open, func(backdrop, panel ui.Element) {
		backdrop.Background(neoInk.Alpha(0.62))
		panel.
			Width(820).
			Height(600).
			Background(pal.Canvas).
			Border(3, pal.Border).
			Shadow(8, 8, 0, 0, pal.Shadow).
			Radius(2).
			Transition(neoDialogTransition)

		ui.Column(c).Fill().Children(func() {
			ui.Row(c).
				FillWidth().
				PaddingX(16).
				PaddingY(12).
				Background(pal.HeaderBg).
				BorderWidth(0, 0, 2.5, 0).
				BorderColor(pal.HeaderBorder).
				AlignItems(ui.Center).
				Gap(10).
				Shrink(0).
				Children(func() {
					neoWindowDots(c)
					hdrFg := neoInk
					if pal.Dark {
						hdrFg = pal.Text
					}
					ui.Text(c, m.Text("confirmPublish")).FontSize(16).Bold().TextColor(hdrFg)
					ui.Spacer(c)
					neoSticker(c, "PREVIEW", neoPink, neoInk, 1.5)
				})

			ui.Column(c).Grow(1).Padding(16).Gap(12).Children(func() {
				ui.Text(c, m.Text("previewHint")).FontSize(12.5).Bold().TextColor(pal.Muted)

				ui.Scroll(c).
					Grow(1).
					Background(pal.Surface).
					Border(2, pal.Border).
					Shadow(4, 4, 0, 0, pal.Shadow).
					Radius(2).
					Children(func() {
						ui.Box(c).Padding(16).Children(func() {
							ui.Text(c, preview).FontSize(12.5).LineHeight(1.45).TextColor(pal.Text)
						})
					})

				if err := m.ActionError(); err != nil {
					ui.Box(c).
						FillWidth().
						PaddingX(12).
						PaddingY(8).
						Radius(2).
						Background(neoCoral).
						Border(2, pal.Border).
						Children(func() {
							ui.Text(c, firstLine(err.Error())).FontSize(12.5).Bold().TextColor(neoPureWhite)
						})
				}

				ui.Row(c).Gap(10).AlignItems(ui.Center).Shrink(0).Children(func() {
					ui.Spacer(c)
					if neoButton(c, m.Text("cancel"), variantWhite).Clicked() {
						m.CancelPublish()
					}
					if neoButtonStyled(c, m.Text("confirmPublish")+" ->", variantYellow, 18, 8, 13.5).Clicked() {
						m.Run(m.ConfirmPublish)
					}
				})
			})
		})
	})
	if !open {
		m.CancelPublish()
	}
}
