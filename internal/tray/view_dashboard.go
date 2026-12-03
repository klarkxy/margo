package tray

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/store"
)

func formatTokens(n int) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.2fM", float64(n)/1_000_000)
	case n >= 1_000:
		return fmt.Sprintf("%.1fK", float64(n)/1_000)
	default:
		return fmt.Sprint(n)
	}
}

func formatDurationSec(sec float64) string {
	if sec <= 0 {
		return "--"
	}
	if sec < 60 {
		return fmt.Sprintf("%.1fs", sec)
	}
	mins := int(sec) / 60
	rem := int(sec) % 60
	return fmt.Sprintf("%dm%02ds", mins, rem)
}

func formatPercent(ratio float64) string {
	return fmt.Sprintf("%.1f%%", ratio*100)
}

func (m *Model) navBar(c *ui.Context, jobs []store.Job, drafts []store.Draft) {
	pal := neoPal(c)
	pending := 0
	for _, d := range drafts {
		if d.Status == store.DraftOpen {
			pending++
		}
	}
	activeOrErr := 0
	for _, j := range jobs {
		if j.Status == store.JobStatusRunning || j.Status == store.JobStatusQueued || relevantError(j) {
			activeOrErr++
		}
	}

	items := []struct {
		label string
		badge int
		color ui.Color
	}{
		{m.Text("navOverview"), 0, neoYellow},
		{m.Text("navReviews"), pending, neoPink},
		{m.Text("navQueue"), activeOrErr, neoBlue},
		{m.Text("navSettings"), 0, neoMint},
		{m.Text("navUsage"), 0, neoYellow},
	}

	activePage := m.ActivePage()
	tabs := ui.TabsBase(c, &activePage, len(items))
	tabs.List.
		FillWidth().
		Background(pal.CanvasDim).
		BorderWidth(0, 0, 2, 0).
		BorderColor(pal.Border).
		PaddingX(16).
		PaddingY(7).
		Gap(8).
		AlignItems(ui.Center).
		Shrink(0).
		Children(func() {
			for i, it := range items {
				active := activePage == i
				tab := tabs.Tab(i).
					PaddingX(14).
					PaddingY(6).
					Radius(2).
					Gap(7).
					AlignItems(ui.Center).
					Cursor(ui.CursorPointer)
				fg := pal.Text
				if active {
					fg = neoInk
					tab.Background(neoYellow).
						Border(2, pal.Border).
						Shadow(3, 3, 0, 0, pal.Shadow).
						Transition(ui.ElementTransition{
							Match:     "main-nav-active",
							Colors:    true,
							Shadows:   true,
							Animation: &ui.Snappy,
						})
				} else if tab.Hovered() {
					tab.Background(pal.Surface).Border(2, pal.Border)
				} else {
					tab.Border(2, ui.Transparent)
				}
				tab.Children(func() {
					ui.Text(c, it.label).FontSize(12.5).Bold().TextColor(fg).NoWrap()
					if it.badge > 0 {
						ui.Box(c).
							PaddingX(6).
							PaddingY(1).
							Radius(2).
							Background(it.color).
							Border(1.5, neoInk).
							Children(func() {
								ui.Text(c, fmt.Sprint(it.badge)).
									FontSize(10.5).
									Bold().
									TextColor(neoInk).
									ContentTransition(ui.ContentTransition{Numeric: true})
							})
					}
				})
			}
		})
	if activePage != m.ActivePage() {
		m.SetActivePage(activePage)
	}
}

// --- PAGE 0: OVERVIEW ---

func (m *Model) overviewPage(c *ui.Context, status api.Status, jobs []store.Job, drafts []store.Draft, online bool) {
	pal := neoPal(c)
	cfgSnap, metrics := m.ConfigAndMetrics()
	ws, _ := store.ResolveWatch(cfgSnap.Config)

	var runningJobs []store.Job
	var queuedCount, errCount int
	for _, j := range jobs {
		switch {
		case j.Status == store.JobStatusRunning:
			runningJobs = append(runningJobs, j)
		case j.Status == store.JobStatusQueued:
			queuedCount++
		case relevantError(j):
			errCount++
		}
	}
	var openDrafts []store.Draft
	for _, d := range drafts {
		if d.Status == store.DraftOpen {
			openDrafts = append(openDrafts, d)
		}
	}

	ui.Scroll(c).Fill().Grow(1).Background(pal.Canvas).Children(func() {
		ui.Column(c).Key("page:overview").Padding(20).Gap(16).Transition(neoPanelTransition).Children(func() {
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
							ui.Text(c, m.Text("ovRuntime")).FontSize(13.5).Bold().TextColor(pal.Text)
							ui.Spacer(c)
							if cfgSnap.Config.Model != "" {
								neoHighlightPill(c, cfgSnap.Config.Model)
							}
							if cfgSnap.Config.Watch.AutoPost {
								neoSticker(c, "AUTO-POST ON", neoMint, neoInk, -1.5)
							}
						})
					ui.Row(c).FillWidth().Padding(16).Gap(12).AlignItems(ui.Center).Wrap().Children(func() {
						stateBg, stateFg, stateLbl := neoMint, neoInk, m.Text("online")
						if !online {
							stateBg, stateFg, stateLbl = neoCoral, neoPureWhite, m.Text("serviceOffline")
						} else if status.Paused {
							stateBg, stateFg, stateLbl = neoYellow, neoInk, m.Text("paused")
						}
						neoSticker(c, stateLbl, stateBg, stateFg, -2)
						if status.Version != "" {
							neoSticker(c, "VER "+status.Version, pal.CanvasDim, pal.Text, 1)
						}
						neoSticker(c, fmt.Sprintf("PLAN: %s", strings.ToUpper(orDefault(cfgSnap.Config.Plan, "survey"))), neoBlue, neoInk, -1)
						neoSticker(c, fmt.Sprintf("WHO: %s", strings.ToUpper(ws.Who)), neoPink, neoInk, 1.5)
						neoSticker(c, fmt.Sprintf("REPOS: %d", len(cfgSnap.Config.Repos)), pal.CanvasDim, pal.Text, -1)
						ui.Spacer(c)
						if neoButton(c, m.Text("navSettings"), variantWhite).Clicked() {
							m.SetActivePage(3)
						}
						if neoButton(c, m.Text("navReviews")+" ->", variantYellow).Clicked() {
							m.SetActivePage(1)
						}
					})
				})

			ui.Row(c).FillWidth().Gap(14).Wrap().Children(func() {
				neoKPICard(c,
					m.Text("ovActiveJobs"),
					fmt.Sprintf("%d / %d", len(runningJobs), queuedCount),
					fmt.Sprintf("%s: %d", m.Text("qMaxJobs"), ws.MaxJobs),
					neoBlue,
					func() { m.SetActivePage(2) },
				)
				neoKPICard(c,
					m.Text("ovPendingDraft"),
					fmt.Sprint(len(openDrafts)),
					m.Text("navReviews"),
					neoYellow,
					func() { m.SetActivePage(1) },
				)
				neoKPICard(c,
					m.Text("ovErrors"),
					fmt.Sprint(errCount),
					fmt.Sprintf("%s: %d", m.Text("qAllJobs"), metrics.TotalJobs),
					neoCoral,
					func() {
						m.queueFilter = 3
						m.SetActivePage(2)
					},
				)
				neoKPICard(c,
					m.Text("ovTotalTokens"),
					formatTokens(metrics.Usage.Total()),
					fmt.Sprintf("%s %s", m.Text("ovCacheHit"), formatPercent(metrics.CacheHitRate)),
					neoMint,
					func() { m.SetActivePage(4) },
				)
			})

			ui.Row(c).FillWidth().Gap(16).AlignItems(ui.Start).Children(func() {
				ui.Column(c).
					Grow(3).
					MinWidth(320).
					Background(pal.Surface).
					Border(2, pal.Border).
					Shadow(5, 5, 0, 0, pal.Shadow).
					Radius(2).
					Padding(16).
					Gap(10).
					Children(func() {
						neoSectionHeading(c, m.Text("ovActionFeed"), neoPink)
						if len(runningJobs) == 0 && len(openDrafts) == 0 {
							ui.Box(c).
								FillWidth().
								Padding(18).
								Radius(2).
								Background(pal.CanvasDim).
								Border(1.5, pal.Border).
								Center().
								Children(func() {
									ui.Text(c, m.Text("ovNoActivity")).FontSize(13).Bold().TextColor(pal.Muted)
								})
						}
						for _, job := range runningJobs {
							job := job
							ui.Row(c).
								FillWidth().
								Padding(10).
								Radius(2).
								Background(pal.CanvasDim).
								Border(2, pal.Border).
								Gap(8).
								AlignItems(ui.Center).
								Children(func() {
									ui.Spinner(c).Size(14, 14).TextColor(pal.Text)
									neoHighlightPill(c, fmt.Sprintf("%s#%d", job.Repo, job.Number))
									if job.Stage != "" {
										ui.Text(c, job.Stage).FontSize(12).Bold().TextColor(pal.Text)
									}
									ui.Spacer(c)
									if job.StartedAt != nil {
										ui.Text(c, formatDurationSec(time.Since(*job.StartedAt).Seconds())).FontSize(11.5).Bold().TextColor(pal.Muted)
									}
									if neoButtonSmall(c, m.Text("ovOpenReview"), variantBlue).Clicked() {
										m.JumpToPR(job.Repo, job.Number)
									}
								})
						}
						for _, d := range openDrafts {
							d := d
							repo := d.Owner + "/" + d.Repo
							draftBg := neoYellow.Alpha(0.22)
							if pal.Dark {
								draftBg = neoYellow.Alpha(0.14)
							}
							ui.Row(c).
								FillWidth().
								Padding(10).
								Radius(2).
								Background(draftBg).
								Border(2, pal.Border).
								Gap(8).
								AlignItems(ui.Center).
								Children(func() {
									neoHighlightPill(c, fmt.Sprintf("%s#%d", repo, d.Number))
									ui.Text(c, orDefault(d.Title, d.ID)).FontSize(12.5).Bold().TextColor(pal.Text).MaxLines(1).Ellipsis("...").Grow(1)
									ui.Text(c, fmt.Sprintf("%d", len(d.Findings))).FontSize(12).Bold().TextColor(pal.Text)
									if neoButtonSmall(c, m.Text("ovOpenReview"), variantYellow).Clicked() {
										m.JumpToPR(repo, d.Number)
									}
								})
						}
					})

				ui.Column(c).
					Grow(2).
					MinWidth(260).
					Background(pal.Surface).
					Border(2, pal.Border).
					Shadow(5, 5, 0, 0, pal.Shadow).
					Radius(2).
					Padding(16).
					Gap(10).
					Children(func() {
						neoSectionHeading(c, m.Text("ovDoctorHealth"), neoMint)
						if metrics.DoctorError != "" {
							ui.Box(c).
								FillWidth().
								Padding(12).
								Radius(2).
								Background(neoCoral).
								Border(1.5, pal.Border).
								Children(func() {
									ui.Text(c, firstLine(metrics.DoctorError)).FontSize(12).Bold().TextColor(neoPureWhite)
								})
						} else if len(metrics.Doctor) == 0 {
							ui.Box(c).
								FillWidth().
								Padding(14).
								Radius(2).
								Background(pal.CanvasDim).
								Border(1.5, pal.Border).
								Children(func() {
									ui.Text(c, m.Text("ovNoDoctor")).FontSize(12).Bold().TextColor(pal.Muted)
								})
						} else {
							for _, dr := range metrics.Doctor {
								ui.Column(c).
									FillWidth().
									Padding(10).
									Radius(2).
									Background(pal.CanvasDim).
									Border(1.5, pal.Border).
									Gap(6).
									Children(func() {
										ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
											ui.Text(c, dr.Model).FontSize(12.5).Bold().TextColor(pal.Text).Grow(1)
											ui.Text(c, dr.Provider).FontSize(11).Bold().TextColor(pal.Muted)
										})
										ui.Row(c).Gap(6).Wrap().Children(func() {
											doctorPill(c, "SYS", dr.SystemOK)
											doctorPill(c, "TOOLS", dr.ToolsOK)
											doctorPill(c, "CACHE", dr.CacheOK)
										})
									})
							}
						}
					})
			})
		})
	})
}

func doctorPill(c *ui.Context, label string, ok bool) {
	bg, fg := neoMint, neoInk
	if !ok {
		bg, fg = neoCoral, neoPureWhite
	}
	ui.Box(c).
		PaddingX(6).
		PaddingY(2).
		Radius(2).
		Background(bg).
		Border(1.5, neoInk).
		Children(func() {
			ui.Text(c, label).FontSize(10).Bold().TextColor(fg).NoWrap()
		})
}

// --- PAGE 2: QUEUE & HARD LIMITS ---

func (m *Model) queuePage(c *ui.Context, status api.Status, jobs []store.Job, allGroups []RepoGroup) {
	pal := neoPal(c)
	cfgSnap, _ := m.ConfigAndMetrics()
	ws, _ := store.ResolveWatch(cfgSnap.Config)

	reviewable := map[string]bool{}
	for _, g := range allGroups {
		for _, it := range g.Items {
			reviewable[strings.ToLower(it.Repo)+"#"+fmt.Sprint(it.Number)] = true
		}
	}

	running := 0
	for _, j := range jobs {
		if j.Status == store.JobStatusRunning {
			running++
		}
	}

	ui.Scroll(c).Fill().Grow(1).Background(pal.Canvas).Children(func() {
		ui.Column(c).Key("page:queue").Padding(20).Gap(16).Transition(neoPanelTransition).Children(func() {
			ui.Column(c).
				FillWidth().
				Background(pal.Surface).
				Border(2.5, pal.Border).
				Shadow(5, 5, 0, 0, pal.Shadow).
				Radius(2).
				Padding(16).
				Gap(12).
				Children(func() {
					neoSectionHeading(c, m.Text("qEnqueueTitle"), neoYellow)
					ui.Row(c).FillWidth().Gap(10).AlignItems(ui.End).Wrap().Children(func() {
						neoField(c, "PR", &m.enqueuePR, m.Text("qPRPlaceholder"))
						neoField(c, m.Text("qModelOpt"), &m.enqueueModel, cfgSnap.Config.Model)
						neoField(c, m.Text("qEffortOpt"), &m.enqueueEffort, "low / medium / high")
					})
					ui.Row(c).FillWidth().Gap(12).AlignItems(ui.Center).Children(func() {
						neoSwitch(c, &m.enqueueFull, m.Text("qFullReview"))
						ui.Spacer(c)
						if neoButtonStyled(c, m.Text("qEnqueueBtn"), variantYellow, 18, 8, 13).Clicked() && strings.TrimSpace(m.enqueuePR) != "" {
							pr := m.enqueuePR
							model := m.enqueueModel
							effort := m.enqueueEffort
							full := m.enqueueFull
							m.enqueuePR = ""
							m.Run(func(ctx context.Context) error {
								return m.EnqueueCustom(ctx, pr, model, effort, full)
							})
						}
					})
				})

			ui.Column(c).
				FillWidth().
				Background(pal.Surface).
				Border(2, pal.Border).
				Shadow(5, 5, 0, 0, pal.Shadow).
				Radius(2).
				Padding(16).
				Gap(12).
				Children(func() {
					neoSectionHeading(c, m.Text("qHardLimits"), neoPink)
					ui.Row(c).FillWidth().Gap(12).Wrap().Children(func() {
						m.limitMeterCard(c, m.Text("quotaHour"), status.Watch.Hour, status.Watch.HourLimit, neoYellow)
						m.limitMeterCard(c, m.Text("quotaDay"), status.Watch.Day, status.Watch.DayLimit, neoPink)
						m.limitMeterCard(c, m.Text("qMaxJobs"), running, ws.MaxJobs, neoBlue)
					})
					ui.Row(c).FillWidth().Gap(10).Wrap().Children(func() {
						limitChip(c, m.Text("qInterval"), ws.Interval.String())
						limitChip(c, m.Text("qDebounce"), ws.Debounce.String())
						limitChip(c, m.Text("qJobTimeout"), ws.JobTimeout.String())
						limitChip(c, m.Text("qIdleTimeout"), orDefault(cfgSnap.Config.IdleTimeout, "2m"))
						limitChip(c, m.Text("qKeepDays"), fmt.Sprintf("%dd", ws.KeepDays))
						limitChip(c, m.Text("cfgConcurrency"), fmt.Sprint(max(1, cfgSnap.Config.Concurrency)))
					})
				})

			ui.Column(c).
				FillWidth().
				Background(pal.Surface).
				Border(2, pal.Border).
				Shadow(5, 5, 0, 0, pal.Shadow).
				Radius(2).
				Padding(16).
				Gap(12).
				Children(func() {
					ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(10).Wrap().Children(func() {
						neoSectionHeading(c, m.Text("jobs"), neoBlue)
						ui.Spacer(c)
						neoSegmented(c, &m.queueFilter, []string{
							m.Text("qAllJobs"),
							m.Text("running"),
							m.Text("queued"),
							m.Text("error"),
							m.Text("qDone"),
						}, "queue-filter-pill")
					})

					shown := 0
					for _, job := range jobs {
						if !matchesQueueFilter(job, m.queueFilter) {
							continue
						}
						shown++
						canInspect := reviewable[strings.ToLower(job.Repo)+"#"+fmt.Sprint(job.Number)]
						m.queueJobCard(c, job, canInspect)
					}
					if shown == 0 {
						ui.Box(c).
							FillWidth().
							Padding(18).
							Radius(2).
							Background(pal.CanvasDim).
							Border(1.5, pal.Border).
							Center().
							Children(func() {
								ui.Text(c, m.Text("qNoJobs")).FontSize(13).Bold().TextColor(pal.Muted)
							})
					}
				})
		})
	})
}

func matchesQueueFilter(job store.Job, filter int) bool {
	switch filter {
	case 1:
		return job.Status == store.JobStatusRunning
	case 2:
		return job.Status == store.JobStatusQueued
	case 3:
		return relevantError(job)
	case 4:
		return job.Status == store.JobStatusDone
	default:
		return true
	}
}

func (m *Model) limitMeterCard(c *ui.Context, label string, used, limit int, accent ui.Color) {
	pal := neoPal(c)
	hi := float64(limit)
	if hi <= 0 {
		hi = 1
	}
	ui.Column(c).
		Grow(1).
		MinWidth(200).
		Padding(12).
		Radius(2).
		Background(pal.CanvasDim).
		Border(2, pal.Border).
		Shadow(3, 3, 0, 0, pal.Shadow).
		Gap(8).
		Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Children(func() {
				ui.Text(c, label).FontSize(12).Bold().TextColor(pal.Text)
				ui.Spacer(c)
				ui.Text(c, fmt.Sprintf("%d / %d", used, limit)).
					FontSize(14).
					Bold().
					TextColor(pal.Text).
					ContentTransition(ui.ContentTransition{Numeric: true})
			})
			ui.Meter(c, float64(used), 0, hi, &ui.MeterLevels{
				Warning:       hi * 0.75,
				Critical:      hi * 0.92,
				NormalColor:   accent,
				WarningColor:  neoYellow,
				CriticalColor: neoCoral,
			}).FillWidth().Height(12).Border(2, pal.Border).Radius(1).Background(pal.Surface)
		})
}

func limitChip(c *ui.Context, k, v string) {
	pal := neoPal(c)
	ui.Row(c).
		PaddingX(10).
		PaddingY(5).
		Radius(2).
		Background(pal.CanvasDim).
		Border(1.5, pal.Border).
		Gap(6).
		AlignItems(ui.Center).
		Children(func() {
			ui.Text(c, k).FontSize(11).Bold().TextColor(pal.Muted).NoWrap()
			ui.Text(c, v).FontSize(12).Bold().TextColor(pal.Text).NoWrap()
		})
}

func (m *Model) queueJobCard(c *ui.Context, job store.Job, canInspect bool) {
	pal := neoPal(c)
	statusBg, statusFg := pal.CanvasDim, pal.Text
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

	var durText string
	if job.StartedAt != nil {
		if job.FinishedAt != nil && job.FinishedAt.After(*job.StartedAt) {
			durText = formatDurationSec(job.FinishedAt.Sub(*job.StartedAt).Seconds())
		} else if job.Status == store.JobStatusRunning {
			durText = formatDurationSec(time.Since(*job.StartedAt).Seconds())
		}
	}

	ui.Column(c).
		Key(fmt.Sprintf("qjob:%d", job.ID)).
		FillWidth().
		Padding(12).
		Radius(2).
		Background(pal.CanvasDim).
		Border(2, pal.Border).
		Shadow(3, 3, 0, 0, pal.Shadow).
		Gap(6).
		Children(func() {
			ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Wrap().Children(func() {
				ui.Box(c).PaddingX(6).PaddingY(2).Radius(2).Background(pal.TagBg).Children(func() {
					ui.Text(c, fmt.Sprintf("#%d", job.ID)).FontSize(11).Bold().TextColor(pal.TagText).NoWrap()
				})
				ui.Row(c).PaddingX(7).PaddingY(2).Radius(2).Background(statusBg).Border(1.5, neoInk).Gap(4).AlignItems(ui.Center).Children(func() {
					if job.Status == store.JobStatusRunning {
						ui.Spinner(c).Size(11, 11).TextColor(statusFg)
					}
					ui.Text(c, strings.ToUpper(job.Status)).FontSize(10.5).Bold().TextColor(statusFg).NoWrap()
				})
				neoHighlightPill(c, fmt.Sprintf("%s#%d", job.Repo, job.Number))
				ui.Text(c, strings.ToUpper(job.Kind)).FontSize(11).Bold().TextColor(pal.Muted).NoWrap()
				if job.Stage != "" {
					ui.Box(c).PaddingX(6).PaddingY(2).Radius(2).Background(pal.Surface).Border(1.5, pal.Border).Children(func() {
						ui.Text(c, job.Stage).FontSize(11).Bold().TextColor(pal.Text).NoWrap()
					})
				}
				if job.Model != "" {
					ui.Text(c, job.Model).FontSize(11.5).Bold().TextColor(pal.Text).NoWrap()
				}
				if durText != "" {
					ui.Text(c, durText).FontSize(11.5).Bold().TextColor(pal.Muted).NoWrap()
				}
				ui.Spacer(c)
				if canInspect {
					if neoButtonSmall(c, m.Text("qInspectPR"), variantWhite).Clicked() {
						m.JumpToPR(job.Repo, job.Number)
					}
				}
				if job.Status == store.JobStatusError {
					if neoButtonSmall(c, m.Text("retry"), variantYellow).Clicked() {
						id := job.ID
						m.Run(func(ctx context.Context) error { return m.RetryJob(ctx, id) })
					}
					if neoButtonSmall(c, m.Text("discard"), variantCoral).Clicked() {
						id := job.ID
						m.Run(func(ctx context.Context) error { return m.DiscardJob(ctx, id) })
					}
				}
			})
			if job.Error != "" {
				ui.Box(c).FillWidth().PaddingX(10).PaddingY(6).Radius(2).Background(neoCoral).Border(1.5, pal.Border).Children(func() {
					ui.Text(c, firstLine(job.Error)).FontSize(12).Bold().TextColor(neoPureWhite)
				})
			}
		})
}

// --- PAGE 3: CONFIGURATION CENTER ---

func (m *Model) settingsPage(c *ui.Context) {
	pal := neoPal(c)
	cfgSnap, _ := m.ConfigAndMetrics()
	ready, savedKey := m.syncConfigFormUI()
	savedMsg := ""
	if savedKey != "" {
		savedMsg = m.Text(savedKey)
	}
	dirty := m.cfgDirty

	markDirty := func() {
		m.cfgDirty = true
		m.clearSavedKey()
	}

	ui.Scroll(c).Fill().Grow(1).Background(pal.Canvas).Children(func() {
		ui.Column(c).Key("page:settings").Padding(20).Gap(16).Transition(neoPanelTransition).Children(func() {
			if !ready {
				ui.Column(c).
					FillWidth().
					Padding(28).
					Radius(2).
					Background(pal.Surface).
					Border(2.5, pal.Border).
					Shadow(5, 5, 0, 0, pal.Shadow).
					Center().
					Gap(12).
					Children(func() {
						ui.Spinner(c).Size(20, 20).TextColor(pal.Text)
						ui.Text(c, m.Text("cfgLoading")).FontSize(14).Bold().TextColor(pal.Text)
						if neoButton(c, m.Text("cfgReload"), variantYellow).Clicked() {
							m.Run(m.ReloadConfig)
						}
					})
				return
			}

			ui.Row(c).
				FillWidth().
				Padding(14).
				Radius(2).
				Background(pal.Surface).
				Border(2.5, pal.Border).
				Shadow(5, 5, 0, 0, pal.Shadow).
				AlignItems(ui.Center).
				Gap(10).
				Wrap().
				Children(func() {
					neoWindowDots(c)
					ui.Text(c, m.Text("cfgTitle")).FontSize(16).Bold().TextColor(pal.Text)
					if cfgSnap.Path != "" {
						neoHighlightPill(c, cfgSnap.Path)
					}
					if dirty {
						neoSticker(c, m.Text("cfgUnsaved"), neoPink, neoInk, -1.5)
					}
					ui.Spacer(c)
					if neoButton(c, m.Text("cfgReload"), variantWhite).Clicked() {
						m.Run(m.ReloadConfig)
					}
					if neoButtonStyled(c, m.Text("cfgSave"), variantYellow, 18, 8, 13.5).Clicked() {
						cfg, err := m.cfgForm.toConfig(m.cfgBase)
						if err != nil {
							_ = m.record(err)
						} else {
							m.Run(func(ctx context.Context) error { return m.SaveConfig(ctx, cfg) })
						}
					}
				})

			if savedMsg != "" {
				ui.Box(c).
					FillWidth().
					PaddingX(14).
					PaddingY(9).
					Radius(2).
					Background(neoMint).
					Border(2, pal.Border).
					Shadow(3, 3, 0, 0, pal.Shadow).
					Children(func() {
						ui.Text(c, savedMsg).FontSize(12.5).Bold().TextColor(neoInk)
					})
			}

			// 1. Core Model, Language, Appearance & Strategy
			ui.Column(c).
				FillWidth().
				Padding(16).
				Radius(2).
				Background(pal.Surface).
				Border(2, pal.Border).
				Shadow(5, 5, 0, 0, pal.Shadow).
				Gap(12).
				Children(func() {
					neoSectionHeading(c, m.Text("cfgCoreSection"), neoYellow)
					ui.Row(c).FillWidth().Gap(12).Wrap().Children(func() {
						if neoField(c, m.Text("cfgModel"), &m.cfgForm.Model, "e.g. claude-sonnet-4-5").Changed() {
							markDirty()
						}
						if neoField(c, m.Text("cfgConcurrency"), &m.cfgForm.Concurrency, "3").Changed() {
							markDirty()
						}
						if neoField(c, m.Text("qIdleTimeout"), &m.cfgForm.IdleTimeout, "2m").Changed() {
							markDirty()
						}
						if neoField(c, m.Text("cfgTimeout"), &m.cfgForm.Timeout, "20m").Changed() {
							markDirty()
						}
					})
					ui.Row(c).FillWidth().Gap(18).Wrap().AlignItems(ui.End).Children(func() {
						ui.Column(c).Gap(4).Children(func() {
							ui.Text(c, m.Text("cfgThemeMode")).FontSize(11.5).Bold().TextColor(pal.Text)
							neoSegmented(c, &m.themeMode, []string{
								m.Text("themeSystem"),
								m.Text("themeLight"),
								m.Text("themeDark"),
							}, "cfg-theme")
						})
						ui.Column(c).Gap(4).Children(func() {
							ui.Text(c, m.Text("cfgLanguage")).FontSize(11.5).Bold().TextColor(pal.Text)
							prev := m.cfgForm.LangIdx
							neoSegmented(c, &m.cfgForm.LangIdx, []string{"中文 (zh)", "日本語 (ja)", "English (en)"}, "cfg-lang")
							if m.cfgForm.LangIdx != prev {
								markDirty()
							}
						})
						ui.Column(c).Gap(4).Children(func() {
							ui.Text(c, m.Text("cfgEffort")).FontSize(11.5).Bold().TextColor(pal.Text)
							prev := m.cfgForm.EffortIdx
							neoSegmented(c, &m.cfgForm.EffortIdx, []string{m.Text("cfgEffortAuto"), "low", "medium", "high"}, "cfg-effort")
							if m.cfgForm.EffortIdx != prev {
								markDirty()
							}
						})
						ui.Column(c).Gap(4).Children(func() {
							ui.Text(c, m.Text("cfgPlan")).FontSize(11.5).Bold().TextColor(pal.Text)
							prev := m.cfgForm.PlanIdx
							neoSegmented(c, &m.cfgForm.PlanIdx, []string{"survey", "groups"}, "cfg-plan")
							if m.cfgForm.PlanIdx != prev {
								markDirty()
							}
						})
					})
				})

			// 2. Watch Polling & Limits
			ui.Column(c).
				FillWidth().
				Padding(16).
				Radius(2).
				Background(pal.Surface).
				Border(2, pal.Border).
				Shadow(5, 5, 0, 0, pal.Shadow).
				Gap(12).
				Children(func() {
					neoSectionHeading(c, m.Text("cfgWatchSec"), neoPink)
					ui.Row(c).FillWidth().Gap(16).AlignItems(ui.Center).Wrap().Children(func() {
						if neoSwitch(c, &m.cfgForm.WatchAutoPost, m.Text("cfgAutoPost")).Changed() {
							markDirty()
						}
						ui.Spacer(c)
						ui.Column(c).Gap(4).Children(func() {
							ui.Text(c, m.Text("cfgWho")).FontSize(11.5).Bold().TextColor(pal.Text)
							prev := m.cfgForm.WatchWhoIdx
							neoSegmented(c, &m.cfgForm.WatchWhoIdx, []string{"mine", "requested", "all"}, "cfg-who")
							if m.cfgForm.WatchWhoIdx != prev {
								markDirty()
							}
						})
					})
					ui.Row(c).FillWidth().Gap(12).Wrap().Children(func() {
						if neoField(c, m.Text("qInterval"), &m.cfgForm.WatchInterval, "2m").Changed() {
							markDirty()
						}
						if neoField(c, m.Text("qDebounce"), &m.cfgForm.WatchDebounce, "3m").Changed() {
							markDirty()
						}
						if neoField(c, m.Text("qMaxJobs"), &m.cfgForm.WatchMaxJobs, "1").Changed() {
							markDirty()
						}
						if neoField(c, m.Text("qJobTimeout"), &m.cfgForm.WatchTimeout, "45m").Changed() {
							markDirty()
						}
					})
					ui.Row(c).FillWidth().Gap(12).Wrap().Children(func() {
						if neoField(c, m.Text("quotaHour"), &m.cfgForm.LimitPerHour, "3").Changed() {
							markDirty()
						}
						if neoField(c, m.Text("quotaDay"), &m.cfgForm.LimitPerDay, "20").Changed() {
							markDirty()
						}
						if neoField(c, m.Text("qKeepDays"), &m.cfgForm.LogsKeepDays, "14").Changed() {
							markDirty()
						}
						if neoField(c, m.Text("cfgAuthors"), &m.cfgForm.WatchAuthors, "OWNER, MEMBER, COLLABORATOR").Changed() {
							markDirty()
						}
					})
				})

			// 3. GitHub Labels
			ui.Column(c).
				FillWidth().
				Padding(16).
				Radius(2).
				Background(pal.Surface).
				Border(2, pal.Border).
				Shadow(5, 5, 0, 0, pal.Shadow).
				Gap(12).
				Children(func() {
					neoSectionHeading(c, m.Text("cfgLabelsSec"), neoBlue)
					ui.Row(c).FillWidth().Gap(10).Wrap().Children(func() {
						if neoField(c, "Approved", &m.cfgForm.LabelApproved, "margo:approved").Changed() {
							markDirty()
						}
						if neoField(c, "Changes Requested", &m.cfgForm.LabelChanges, "margo:changes-requested").Changed() {
							markDirty()
						}
						if neoField(c, "Needs Decision", &m.cfgForm.LabelDecision, "margo:needs-decision").Changed() {
							markDirty()
						}
						if neoField(c, "Re-Review", &m.cfgForm.LabelReReview, "margo:re-review").Changed() {
							markDirty()
						}
						if neoField(c, "Reviewer", &m.cfgForm.LabelReviewer, "margo").Changed() {
							markDirty()
						}
					})
				})

			// 4. Watched Repositories
			ui.Column(c).
				FillWidth().
				Padding(16).
				Radius(2).
				Background(pal.Surface).
				Border(2, pal.Border).
				Shadow(5, 5, 0, 0, pal.Shadow).
				Gap(10).
				Children(func() {
					neoSectionHeading(c, m.Text("cfgReposSec"), neoMint)
					removeIdx := -1
					for i := range m.cfgForm.Repos {
						repo := &m.cfgForm.Repos[i]
						ui.Row(c).
							FillWidth().
							Padding(10).
							Radius(2).
							Background(pal.CanvasDim).
							Border(1.5, pal.Border).
							Gap(10).
							AlignItems(ui.Center).
							Children(func() {
								neoHighlightPill(c, orDefault(repo.Name, repo.Path))
								if repo.Path != "" && repo.Name != "" {
									ui.Text(c, repo.Path).FontSize(11.5).TextColor(pal.Muted).MaxLines(1).Ellipsis("...").Grow(1)
								} else {
									ui.Spacer(c)
								}
								if repo.Model != "" {
									ui.Text(c, repo.Model).FontSize(11.5).Bold().TextColor(pal.Text)
								}
								if neoSwitch(c, &repo.Watch, m.Text("cfgWatchToggle")).Changed() {
									markDirty()
								}
								if neoButtonSmall(c, m.Text("cfgDelete"), variantCoral).Clicked() {
									removeIdx = i
								}
							})
					}
					if removeIdx >= 0 {
						m.cfgForm.Repos = append(m.cfgForm.Repos[:removeIdx], m.cfgForm.Repos[removeIdx+1:]...)
						markDirty()
					}
					ui.Row(c).FillWidth().Gap(10).AlignItems(ui.End).Wrap().Children(func() {
						neoField(c, m.Text("cfgRepoName"), &m.cfgForm.NewRepoName, "owner/repo")
						neoField(c, m.Text("cfgRepoPath"), &m.cfgForm.NewRepoPath, "C:/code/repo")
						if neoButton(c, "+ "+m.Text("cfgAddRepo"), variantYellow).Clicked() {
							rName := strings.TrimSpace(m.cfgForm.NewRepoName)
							rPath := strings.TrimSpace(m.cfgForm.NewRepoPath)
							owner, repoPart, ok := strings.Cut(rName, "/")
							if ok && owner != "" && repoPart != "" && !strings.Contains(repoPart, "/") && rPath != "" {
								m.cfgForm.Repos = append(m.cfgForm.Repos, store.RepoConfig{
									Name:  rName,
									Path:  rPath,
									Watch: m.cfgForm.NewRepoWatch,
								})
								m.cfgForm.NewRepoName = ""
								m.cfgForm.NewRepoPath = ""
								markDirty()
							} else {
								_ = m.record(fmt.Errorf("repo requires owner/repo and local path"))
							}
						}
					})
				})

			// 5. Providers & People side by side
			ui.Row(c).FillWidth().Gap(16).AlignItems(ui.Start).Wrap().Children(func() {
				ui.Column(c).
					Grow(1).
					MinWidth(340).
					Padding(16).
					Radius(2).
					Background(pal.Surface).
					Border(2, pal.Border).
					Shadow(5, 5, 0, 0, pal.Shadow).
					Gap(10).
					Children(func() {
						neoSectionHeading(c, m.Text("cfgProvSec"), neoYellow)
						rm := -1
						for i, p := range m.cfgForm.Providers {
							ui.Row(c).FillWidth().Padding(8).Radius(2).Background(pal.CanvasDim).Border(1.5, pal.Border).Gap(8).AlignItems(ui.Center).Children(func() {
								neoHighlightPill(c, p.Name)
								ui.Text(c, p.Protocol).FontSize(11.5).Bold().TextColor(pal.Text)
								ui.Text(c, p.BaseURL).FontSize(11).TextColor(pal.Muted).MaxLines(1).Ellipsis("...").Grow(1)
								if neoButtonSmall(c, m.Text("cfgDelete"), variantCoral).Clicked() {
									rm = i
								}
							})
						}
						if rm >= 0 {
							m.cfgForm.Providers = append(m.cfgForm.Providers[:rm], m.cfgForm.Providers[rm+1:]...)
							markDirty()
						}
						ui.Row(c).FillWidth().Gap(8).Wrap().Children(func() {
							neoField(c, "Name", &m.cfgForm.NewProvName, "openai")
							neoField(c, "Protocol", &m.cfgForm.NewProvProto, "openai-responses")
						})
						ui.Row(c).FillWidth().Gap(8).AlignItems(ui.End).Wrap().Children(func() {
							neoField(c, "Base URL", &m.cfgForm.NewProvURL, "https://api.openai.com/v1")
							neoField(c, "API Key Env", &m.cfgForm.NewProvKeyEnv, "OPENAI_API_KEY")
							if neoButton(c, "+ "+m.Text("cfgAddProv"), variantYellow).Clicked() && strings.TrimSpace(m.cfgForm.NewProvName) != "" {
								m.cfgForm.Providers = append(m.cfgForm.Providers, store.ProviderConfig{
									Name:      strings.TrimSpace(m.cfgForm.NewProvName),
									Protocol:  strings.TrimSpace(m.cfgForm.NewProvProto),
									BaseURL:   strings.TrimSpace(m.cfgForm.NewProvURL),
									APIKeyEnv: strings.TrimSpace(m.cfgForm.NewProvKeyEnv),
								})
								m.cfgForm.NewProvName = ""
								m.cfgForm.NewProvURL = ""
								m.cfgForm.NewProvKeyEnv = ""
								markDirty()
							}
						})
					})

				ui.Column(c).
					Grow(1).
					MinWidth(300).
					Padding(16).
					Radius(2).
					Background(pal.Surface).
					Border(2, pal.Border).
					Shadow(5, 5, 0, 0, pal.Shadow).
					Gap(10).
					Children(func() {
						neoSectionHeading(c, m.Text("cfgPeopleSec"), neoPink)
						rm := -1
						for i, p := range m.cfgForm.People {
							ui.Row(c).FillWidth().Padding(8).Radius(2).Background(pal.CanvasDim).Border(1.5, pal.Border).Gap(8).AlignItems(ui.Center).Children(func() {
								neoHighlightPill(c, "@"+p.Login)
								ui.Text(c, p.Model).FontSize(11.5).Bold().TextColor(pal.Text).Grow(1)
								if neoButtonSmall(c, m.Text("cfgDelete"), variantCoral).Clicked() {
									rm = i
								}
							})
						}
						if rm >= 0 {
							m.cfgForm.People = append(m.cfgForm.People[:rm], m.cfgForm.People[rm+1:]...)
							markDirty()
						}
						ui.Row(c).FillWidth().Gap(8).AlignItems(ui.End).Wrap().Children(func() {
							neoField(c, "GitHub Login", &m.cfgForm.NewPersonLogin, "octocat")
							neoField(c, m.Text("cfgModel"), &m.cfgForm.NewPersonModel, "claude-opus")
							if neoButton(c, "+ "+m.Text("cfgAddPerson"), variantPink).Clicked() && strings.TrimSpace(m.cfgForm.NewPersonLogin) != "" {
								m.cfgForm.People = append(m.cfgForm.People, store.PersonConfig{
									Login: strings.TrimSpace(m.cfgForm.NewPersonLogin),
									Model: strings.TrimSpace(m.cfgForm.NewPersonModel),
								})
								m.cfgForm.NewPersonLogin = ""
								m.cfgForm.NewPersonModel = ""
								markDirty()
							}
						})
					})
			})
		})
	})
}

// --- PAGE 4: USAGE, SPEED & CONSUMPTION ---

func (m *Model) usagePage(c *ui.Context) {
	pal := neoPal(c)
	_, metrics := m.ConfigAndMetrics()
	totalTok := metrics.Usage.Total()
	successRate := 0.0
	if doneAndErr := metrics.DoneJobs + metrics.ErrorJobs; doneAndErr > 0 {
		successRate = float64(metrics.DoneJobs) / float64(doneAndErr)
	}
	speedText := "--"
	if metrics.AvgTokSec > 0 {
		speedText = fmt.Sprintf("%.1f tok/s", metrics.AvgTokSec)
	}

	ui.Scroll(c).Fill().Grow(1).Background(pal.Canvas).Children(func() {
		ui.Column(c).Key("page:usage").Padding(20).Gap(16).Transition(neoPanelTransition).Children(func() {
			ui.Row(c).FillWidth().Gap(14).Wrap().Children(func() {
				neoKPICard(c,
					m.Text("uTotalTokens"),
					formatTokens(totalTok),
					fmt.Sprintf("IN %s / OUT %s", formatTokens(metrics.Usage.UncachedInput+metrics.Usage.CacheRead+metrics.Usage.CacheWrite), formatTokens(metrics.Usage.Output)),
					neoYellow,
					nil,
				)
				neoKPICard(c,
					m.Text("uCacheRate"),
					formatPercent(metrics.CacheHitRate),
					fmt.Sprintf("%s %s", m.Text("uCacheRead"), formatTokens(metrics.Usage.CacheRead)),
					neoMint,
					nil,
				)
				neoKPICard(c,
					m.Text("uAvgSpeed"),
					speedText,
					fmt.Sprintf("%s %s", m.Text("uAvgDur"), formatDurationSec(metrics.AvgDurationSec)),
					neoBlue,
					nil,
				)
				neoKPICard(c,
					m.Text("uSuccessRate"),
					formatPercent(successRate),
					fmt.Sprintf("%d OK / %d ERR", metrics.DoneJobs, metrics.ErrorJobs),
					neoPink,
					nil,
				)
			})

			if metrics.TotalJobs == 0 {
				ui.Box(c).
					FillWidth().
					Padding(28).
					Radius(2).
					Background(pal.Surface).
					Border(2.5, pal.Border).
					Shadow(5, 5, 0, 0, pal.Shadow).
					Center().
					Children(func() {
						ui.Text(c, m.Text("uNoMetrics")).FontSize(14).Bold().TextColor(pal.Muted)
					})
				return
			}

			ui.Column(c).
				FillWidth().
				Padding(16).
				Radius(2).
				Background(pal.Surface).
				Border(2, pal.Border).
				Shadow(5, 5, 0, 0, pal.Shadow).
				Gap(12).
				Children(func() {
					neoSectionHeading(c, m.Text("uComposition"), neoYellow)
					nonReasonOut := metrics.Usage.Output - metrics.Usage.Reasoning
					if nonReasonOut < 0 {
						nonReasonOut = 0
					}
					segs := []neoSegment{
						{m.Text("uCacheRead"), float64(metrics.Usage.CacheRead), neoMint},
						{m.Text("uCacheWrite"), float64(metrics.Usage.CacheWrite), neoPink},
						{m.Text("uUncachedIn"), float64(metrics.Usage.UncachedInput), neoYellow},
						{m.Text("uOutput"), float64(nonReasonOut), neoBlue},
						{m.Text("uReasoning"), float64(metrics.Usage.Reasoning), neoCoral},
					}
					neoStackedBar(c, segs)
					ui.Row(c).FillWidth().Gap(14).Wrap().Children(func() {
						for _, s := range segs {
							ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
								ui.Box(c).Size(12, 12).Background(s.Color).Border(1.5, pal.Border).Shrink(0)
								ui.Text(c, s.Label).FontSize(11.5).Bold().TextColor(pal.Muted)
								ui.Text(c, formatTokens(int(s.Value))).FontSize(12).Bold().TextColor(pal.Text)
							})
						}
					})
				})

			if len(metrics.Recent) > 0 {
				var tokBars, durBars []neoBarItem
				for i := len(metrics.Recent) - 1; i >= 0; i-- {
					rm := metrics.Recent[i]
					lbl := fmt.Sprintf("#%d", rm.JobID)
					tokColor := neoYellow
					if rm.Status == store.JobStatusError {
						tokColor = neoCoral
					}
					tokBars = append(tokBars, neoBarItem{
						Key:     fmt.Sprintf("tok:%d", rm.JobID),
						Label:   lbl,
						Value:   float64(rm.Usage.Total()),
						Tooltip: fmt.Sprintf("%s#%d (%s)\nTokens: %s | Cache: %s", rm.Repo, rm.Number, rm.Model, formatTokens(rm.Usage.Total()), formatPercent(rm.CacheHitRate)),
						Color:   tokColor,
					})
					durBars = append(durBars, neoBarItem{
						Key:     fmt.Sprintf("dur:%d", rm.JobID),
						Label:   lbl,
						Value:   rm.DurationSec,
						Tooltip: fmt.Sprintf("%s#%d\nDuration: %s | Speed: %.1f tok/s", rm.Repo, rm.Number, formatDurationSec(rm.DurationSec), rm.OutputTokSec),
						Color:   neoBlue,
					})
				}

				ui.Row(c).FillWidth().Gap(16).Wrap().Children(func() {
					ui.Column(c).
						Grow(1).
						MinWidth(320).
						Padding(16).
						Radius(2).
						Background(pal.Surface).
						Border(2, pal.Border).
						Shadow(5, 5, 0, 0, pal.Shadow).
						Gap(10).
						Children(func() {
							neoSectionHeading(c, m.Text("uRecentTokens"), neoYellow)
							neoBarChart(c, tokBars, 0, 170)
						})
					ui.Column(c).
						Grow(1).
						MinWidth(320).
						Padding(16).
						Radius(2).
						Background(pal.Surface).
						Border(2, pal.Border).
						Shadow(5, 5, 0, 0, pal.Shadow).
						Gap(10).
						Children(func() {
							neoSectionHeading(c, m.Text("uRecentSpeed"), neoBlue)
							neoBarChart(c, durBars, 0, 170)
						})
				})
			}

			ui.Row(c).FillWidth().Gap(16).AlignItems(ui.Start).Wrap().Children(func() {
				ui.Column(c).
					Grow(1).
					MinWidth(320).
					Padding(16).
					Radius(2).
					Background(pal.Surface).
					Border(2, pal.Border).
					Shadow(5, 5, 0, 0, pal.Shadow).
					Gap(10).
					Children(func() {
						neoSectionHeading(c, m.Text("uByModel"), neoPink)
						for _, mm := range metrics.ByModel {
							ui.Row(c).
								FillWidth().
								Padding(10).
								Radius(2).
								Background(pal.CanvasDim).
								Border(1.5, pal.Border).
								Gap(8).
								AlignItems(ui.Center).
								Children(func() {
									neoHighlightPill(c, mm.Model)
									ui.Text(c, fmt.Sprintf("%d %s", mm.Runs, m.Text("uRuns"))).FontSize(11.5).Bold().TextColor(pal.Muted)
									ui.Spacer(c)
									ui.Text(c, formatTokens(mm.Usage.Total())).FontSize(12.5).Bold().TextColor(pal.Text)
									ui.Box(c).PaddingX(6).PaddingY(2).Radius(2).Background(neoMint).Border(1.5, neoInk).Children(func() {
										ui.Text(c, formatPercent(mm.CacheHitRate)).FontSize(10.5).Bold().TextColor(neoInk)
									})
									ui.Text(c, formatDurationSec(mm.AvgDuration)).FontSize(11.5).Bold().TextColor(pal.Muted)
								})
						}
					})

				ui.Column(c).
					Grow(1).
					MinWidth(320).
					Padding(16).
					Radius(2).
					Background(pal.Surface).
					Border(2, pal.Border).
					Shadow(5, 5, 0, 0, pal.Shadow).
					Gap(10).
					Children(func() {
						neoSectionHeading(c, m.Text("uByRepo"), neoMint)
						for _, rm := range metrics.ByRepo {
							ui.Row(c).
								FillWidth().
								Padding(10).
								Radius(2).
								Background(pal.CanvasDim).
								Border(1.5, pal.Border).
								Gap(8).
								AlignItems(ui.Center).
								Children(func() {
									neoHighlightPill(c, rm.Repo)
									ui.Text(c, fmt.Sprintf("%d %s", rm.Runs, m.Text("uRuns"))).FontSize(11.5).Bold().TextColor(pal.Muted)
									ui.Spacer(c)
									ui.Text(c, formatTokens(rm.Usage.Total())).FontSize(12.5).Bold().TextColor(pal.Text)
									ui.Text(c, formatDurationSec(rm.AvgDuration)).FontSize(11.5).Bold().TextColor(pal.Muted)
								})
						}
					})
			})
		})
	})
}

func orDefault(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}
