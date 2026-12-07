package tray

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/perf"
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

func orDefault(v, fallback string) string {
	if strings.TrimSpace(v) == "" {
		return fallback
	}
	return v
}

func shortModelName(model string) string {
	m := strings.TrimSpace(model)
	if m == "" {
		return "auto"
	}
	if idx := strings.LastIndex(m, "/"); idx >= 0 && idx+1 < len(m) {
		return m[idx+1:]
	}
	return m
}

// --- 4-STAGE DOHNA MAIN NAVIGATION ---

func (m *Model) navBar(c *ui.Context, jobs []store.Job, drafts []store.DraftSummary) {
	pal := dohnaPal(c)
	cfgSnap, _ := m.ConfigAndMetrics()

	wbBadge := 0
	publishing := m.publishingDraftIDs(jobs, drafts)
	for _, d := range drafts {
		if actionableDraft(d, publishing) {
			wbBadge++
		}
	}
	resolved := resolvedDrafts(drafts)
	for _, j := range jobs {
		if j.Status == store.JobStatusRunning || j.Status == store.JobStatusQueued || relevantError(j, resolved) {
			wbBadge++
		}
	}

	watchedRepos := 0
	for _, r := range cfgSnap.Config.Repos {
		if r.EffectivelyWatched(cfgSnap.Config.Watch) {
			watchedRepos++
		}
	}

	items := []struct {
		idx   string
		label string
		badge int
	}{
		{"01", m.Text("navWorkbench"), wbBadge},
		{"02", m.Text("navRepos"), watchedRepos},
		{"03", m.Text("navTelemetry"), 0},
		{"04", m.Text("navConfig"), 0},
	}

	activePage := m.ActivePage()
	tabs := ui.TabsBase(c, &activePage, len(items))
	tabs.List.
		FillWidth().
		Background(pal.Canvas).
		BorderWidth(0, 0, 1, 0).
		BorderColor(pal.Border).
		PaddingX(18).
		PaddingY(9).
		Gap(10).
		AlignItems(ui.Center).
		Shrink(0).
		Children(func() {
			for i, it := range items {
				active := activePage == i
				tab := tabs.Tab(i).
					PaddingX(16).
					PaddingY(7).
					Gap(7).
					AlignItems(ui.Center).
					Cursor(ui.CursorPointer)
				hovered := tab.Hovered()

				bg := pal.CanvasDim
				fg := pal.Muted
				idxCol := dohnaCyan
				bCol := pal.Border
				shadowCol := ui.Transparent
				var sx, sy float32
				if active {
					bg = dohnaMagenta
					fg = dohnaPureWhite
					idxCol = dohnaYellow
					bCol = dohnaMagenta
					shadowCol = dohnaYellow
					sx, sy = 4, 4
					tab.Transition(ui.ElementTransition{
						Match:     "main-nav-active",
						Colors:    true,
						Shadows:   true,
						Animation: &ui.Snappy,
					})
				} else if hovered {
					bg = pal.SurfaceHover
					fg = pal.Text
					bCol = dohnaMagenta
				}

				tab.Draw(func(p *ui.Painter, r ui.Rect) {
					drawSlantBox(p, r, 6, bg, bCol, 1, shadowCol, sx, sy)
				}).Children(func() {
					ui.Text(c, it.idx).FontSize(11).Bold().TextColor(idxCol).NoWrap()
					ui.Text(c, it.label).FontSize(13).Bold().TextColor(fg).NoWrap()
					if it.badge > 0 {
						bBg := pal.InputBg
						bFg := pal.Text
						if active {
							bBg = dohnaYellow
							bFg = dohnaInk
						}
						ui.Box(c).
							PaddingX(6).
							PaddingY(1).
							Draw(func(p *ui.Painter, r ui.Rect) {
								drawSlantBox(p, r, 3, bBg, ui.Transparent, 0, ui.Transparent, 0, 0)
							}).
							Children(func() {
								ui.Text(c, fmt.Sprint(it.badge)).
									FontSize(10.5).
									Bold().
									TextColor(bFg).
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

func matchesQueueFilter(job store.Job, filter int, resolved map[string]bool) bool {
	switch filter {
	case 1:
		return job.Status == store.JobStatusRunning
	case 2:
		return job.Status == store.JobStatusQueued
	case 3:
		return relevantError(job, resolved)
	case 4:
		return job.Status == store.JobStatusDone
	default:
		return true
	}
}

func (m *Model) queueJobDetail(job store.Job, now time.Time) (text string, executionUnknown bool) {
	if job.Status == store.JobStatusQueued {
		text = fmt.Sprintf(m.Text("qJobAttempts"), job.Attempts)
		if notBefore := job.QueuedNotBefore(); notBefore != nil {
			text += " · " + fmt.Sprintf(m.Text("qNotBefore"), notBefore.Local().Format(time.DateTime))
		}
		return text, false
	}
	if job.DirectExecutionUnknown(now) {
		if job.HeartbeatAt == nil {
			return m.Text("qHeartbeatNone"), true
		}
		return m.Text("qHeartbeatOld"), true
	}
	return "", false
}

func (m *Model) queueJobCard(c *ui.Context, job store.Job, canInspect bool) {
	pal := dohnaPal(c)
	now := time.Now()
	detail, executionUnknown := m.queueJobDetail(job, now)
	accent := pal.BorderStrong
	statusBg, statusFg := pal.InputBg, pal.Text
	switch job.Status {
	case store.JobStatusRunning:
		accent, statusBg, statusFg = dohnaCyan, dohnaCyan, dohnaInk
	case store.JobStatusQueued:
		accent, statusBg, statusFg = dohnaMagenta, dohnaMagenta, dohnaPureWhite
	case store.JobStatusDone:
		accent, statusBg, statusFg = dohnaLime, dohnaLime, dohnaInk
	case store.JobStatusError:
		accent, statusBg, statusFg = dohnaCoral, dohnaCoral, dohnaPureWhite
	}

	var durText string
	if job.StartedAt != nil {
		if job.FinishedAt != nil && job.FinishedAt.After(*job.StartedAt) {
			durText = formatDurationSec(job.FinishedAt.Sub(*job.StartedAt).Seconds())
		} else if job.Status == store.JobStatusRunning && !executionUnknown {
			durText = formatDurationSec(now.Sub(*job.StartedAt).Seconds())
		}
	}

	ui.Column(c).
		Key(fmt.Sprintf("qjob:%d", job.ID)).
		FillWidth().
		Padding(10, 12, 10, 12).
		Gap(6).
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawChamferSurface(p, r, 8, pal.Surface, pal.Border, accent, accentLeft, 3.5, false, false, ui.Transparent)
		}).
		Children(func() {
			ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Wrap().Children(func() {
				ui.Text(c, fmt.Sprintf("#%d", job.ID)).FontSize(11).Bold().TextColor(pal.Muted).NoWrap()
				dohnaSticker(c, strings.ToUpper(job.Status), statusBg, statusFg, 0)
				dohnaCodePill(c, fmt.Sprintf("%s#%d", job.Repo, job.Number))
				if durText != "" {
					ui.Text(c, durText).FontSize(11).Bold().TextColor(pal.Dim).NoWrap()
				}
				ui.Spacer(c)
				if canInspect {
					if dohnaButtonSmall(c, m.Text("qInspectPR"), variantSecondary).Clicked() {
						m.JumpToPR(job.Repo, job.Number)
					}
				}
				if job.Status == store.JobStatusError {
					if dohnaButtonSmall(c, m.Text("retry"), variantPrimary).Clicked() {
						id := job.ID
						m.Run(func(ctx context.Context) error { return m.RetryJob(ctx, id) })
					}
					if dohnaButtonSmall(c, m.Text("discard"), variantDanger).Clicked() {
						id := job.ID
						m.Run(func(ctx context.Context) error { return m.DiscardJob(ctx, id) })
					}
				}
			})
			if detail != "" {
				ui.Text(c, detail).FontSize(11.5).TextColor(pal.Muted)
			}
			if job.Error != "" {
				ui.Text(c, firstLine(job.Error)).FontSize(11.5).Bold().TextColor(dohnaCoral)
			}
			m.jobPublication(c, job)
		})
}

func (m *Model) renderConfigSaveActions(c *ui.Context, dirty, canSave bool, savedMsg string) {
	reloadLabel := m.Text("cfgReload")
	if dirty {
		reloadLabel = m.Text("cfgDiscardReload")
		dohnaSticker(c, m.Text("cfgUnsaved"), dohnaMagenta, dohnaPureWhite, -1.5)
	} else if canSave && savedMsg != "" {
		dohnaSticker(c, savedMsg, dohnaLime, dohnaInk, -1.5)
	}
	if dohnaButton(c, reloadLabel, variantSecondary).Clicked() {
		if action := m.requestConfigReload(); action != nil {
			m.Run(action)
		}
	}
	if canSave && dohnaButtonStyled(c, m.Text("cfgSave"), variantPrimary, 18, 8.5, 13).Clicked() {
		m.saveForm()
	}
}

func (m *Model) renderConfigLoadState(c *ui.Context, freshness panelFreshness, path string, ready bool) {
	warning := m.panelWarning("navConfig", freshness)
	if ready && freshness.err != nil && freshness.lastSuccess.IsZero() {
		warning = fmt.Sprintf(m.Text("cfgReadFailed"), firstLine(freshness.err.Error()))
	}
	pal := dohnaPal(c)
	ui.Column(c).
		FillWidth().
		Padding(28).
		Center().
		Gap(12).
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawChamferSurface(p, r, 14, pal.Surface, pal.Border, dohnaCyan, accentTop, 3, false, false, ui.Transparent)
		}).
		Children(func() {
			if warning != "" {
				ui.Text(c, warning).FontSize(13.5).Bold().TextColor(pal.Text).MaxLines(3).Ellipsis("...")
				if path != "" {
					ui.Text(c, m.Text("cfgPath")+": "+path).FontSize(12).TextColor(pal.Muted)
				}
			} else {
				if m.WindowVisible() {
					ui.Spinner(c).Size(20, 20).TextColor(dohnaCyan)
				}
				ui.Text(c, m.Text("cfgLoading")).FontSize(13.5).Bold().TextColor(pal.Text)
			}
			if !ready && dohnaButton(c, m.Text("cfgReload"), variantPrimary).Clicked() {
				if action := m.requestConfigReload(); action != nil {
					m.Run(action)
				}
			}
		})
}

// --- STAGE 02: WATCHED REPOSITORIES & AUTHOR RULES ---

func (m *Model) discoveredUnwatchedRepos(pulls []store.Pull) []string {
	existing := map[string]bool{}
	for _, r := range m.cfgForm.Repos {
		if r.Name != "" {
			existing[strings.ToLower(strings.TrimSpace(r.Name))] = true
		}
	}
	seen := map[string]bool{}
	var out []string
	for _, p := range pulls {
		k := strings.ToLower(strings.TrimSpace(p.Repo))
		if k != "" && !existing[k] && !seen[k] {
			seen[k] = true
			out = append(out, p.Repo)
		}
	}
	sort.Strings(out)
	return out
}

func (m *Model) repoAccessText(status gh.RepoAccess) string {
	text := fmt.Sprintf(m.Text("repoAccessOperations"), m.Text("repoAccess_"+string(status.ReadPulls)), m.Text("repoAccess_"+string(status.WriteReview)))
	if status.Blocked {
		text += " · " + m.Text("repoAccessPaused")
	}
	return text
}

func repoAccessHeading(status gh.RepoAccess) string {
	heading := status.Repo
	if status.Reviewer != "" {
		heading += " · " + status.Reviewer
	}
	return heading + " · " + status.CheckedAt.Local().Format(time.DateTime)
}

func (m *Model) repoAccessPanel(c *ui.Context, statuses []gh.RepoAccess) {
	if len(statuses) == 0 {
		return
	}
	pal := dohnaPal(c)
	ui.Column(c).FillWidth().Gap(8).Children(func() {
		ui.Text(c, m.Text("repoAccessTitle")).Bold().TextColor(pal.Text)
		for _, status := range statuses {
			ui.Column(c).Key("repo-access:"+status.Repo).FillWidth().Padding(10, 12, 10, 12).Gap(4).Background(pal.Surface).Children(func() {
				ui.Text(c, repoAccessHeading(status)).Bold().TextColor(pal.Text)
				ui.Text(c, m.repoAccessText(status)).TextColor(pal.Text)
				ui.Row(c).Gap(12).Wrap().Children(func() {
					ui.Link(c, m.Text("repoAccessSettings"), status.SettingsURL)
					if status.InviteURL != "" {
						ui.Link(c, m.Text("repoAccessInvite"), status.InviteURL)
					}
				})
			})
		}
	})
}

func (m *Model) reposPage(c *ui.Context) {
	pal := dohnaPal(c)
	status, _, pulls, _, _, _ := m.Snapshot()
	ready, savedKey := m.syncConfigFormUI()
	freshness, path := m.configLoadState()
	canSave := ready && (freshness.err == nil || m.canRepairConfigForm())
	savedMsg := ""
	if savedKey != "" {
		savedMsg = m.Text("autoSaved")
	}
	dirty := m.cfgDirty

	roleLabelMap := map[string]string{
		"OWNER":                  m.Text("roleOwner"),
		"MEMBER":                 m.Text("roleMember"),
		"COLLABORATOR":           m.Text("roleCollab"),
		"CONTRIBUTOR":            m.Text("roleContrib"),
		"FIRST_TIME_CONTRIBUTOR": m.Text("roleFirstContrib"),
		"FIRST_TIMER":            m.Text("roleFirstTimer"),
		"NONE":                   m.Text("roleNone"),
	}

	ui.Scroll(c).Fill().Grow(1).Background(pal.Canvas).Children(func() {
		ui.Column(c).Key("page:repos").Padding(20, 24, 28, 24).Gap(20).Transition(dohnaPanelTransition).Children(func() {
			dohnaPageHero(c, "02 // "+m.Text("navRepos"), m.Text("cfgReposTitle"), "REPOS", func() {
				if ready {
					m.renderConfigSaveActions(c, dirty, canSave, savedMsg)
				}
			})

			m.repoAccessPanel(c, status.RepoAccess)
			if !ready || freshness.err != nil {
				m.renderConfigLoadState(c, freshness, path, ready)
			}
			if !ready {
				return
			}

			discovered := m.discoveredUnwatchedRepos(pulls)
			grokModel := store.GrokPresetModel(m.cfgForm.Providers)

			ui.Row(c).FillWidth().Gap(24).AlignItems(ui.Start).Wrap().IgnoreInput(!canSave).AccessDisabled(!canSave).Children(func() {
				// Left Control Rail: 1-Click Discovered Repos + Scope & Role Chips
				ui.Column(c).Width(340).MinWidth(280).Gap(16).Children(func() {
					ui.Column(c).
						FillWidth().
						Padding(14, 16, 14, 16).
						Gap(10).
						Draw(func(p *ui.Painter, r ui.Rect) {
							drawChamferSurface(p, r, 12, pal.Surface, pal.Border, dohnaYellow, accentTop, 3, false, true, pal.StripeB)
						}).
						Children(func() {
							ui.Row(c).FillWidth().AlignItems(ui.Center).Children(func() {
								ui.Text(c, m.Text("discoverTitle")).FontSize(12).Bold().TextColor(pal.Muted)
								ui.Spacer(c)
								mv := variantSecondary
								if m.manualRepoOpen {
									mv = variantCyan
								}
								if dohnaButtonStyled(c, m.Text("manualAddToggle"), mv, 8, 2.5, 10.5).Clicked() {
									m.manualRepoOpen = !m.manualRepoOpen
								}
							})

							for _, dRepo := range discovered {
								dRepo := dRepo
								ui.Row(c).
									FillWidth().
									Padding(8, 10, 8, 10).
									Background(pal.CanvasDim).
									Border(1, pal.Border).
									AlignItems(ui.Center).
									Gap(8).
									Children(func() {
										ui.Text(c, dRepo).FontSize(12.5).Bold().TextColor(pal.Text).Grow(1)
										if dohnaButtonSmall(c, m.Text("watchNowBtn"), variantPrimary).Clicked() {
											repo := store.RepoConfig{Name: dRepo}
											repo.SetWatchMode(store.RepoWatchInclude)
											m.cfgForm.Repos = append(m.cfgForm.Repos, repo)
											if m.cfgForm.repoNeedsPath(repo) {
												if m.editingRepoPaths == nil {
													m.editingRepoPaths = map[string]bool{}
												}
												m.editingRepoPaths[strings.ToLower(strings.TrimSpace(dRepo))] = true
												m.markConfigEdited()
											} else {
												m.autoSaveForm()
											}
										}
									})
							}

							if len(discovered) == 0 || m.manualRepoOpen {
								ui.Column(c).FillWidth().Gap(8).Padding(4, 0, 0, 0).Children(func() {
									if dohnaField(c, "", &m.cfgForm.NewRepoName, "owner/repo").Changed() {
										m.cfgEditRev++
									}
									if dohnaField(c, "", &m.cfgForm.NewRepoPath, m.Text("cfgRepoPath")).Changed() {
										m.cfgEditRev++
									}
									ui.Row(c).FillWidth().AlignItems(ui.Center).Children(func() {
										if dohnaSwitch(c, &m.cfgForm.NewRepoWatch, m.Text("watchActive")).Changed() {
											m.cfgEditRev++
										}
										ui.Spacer(c)
										if dohnaButtonSmall(c, "+ "+m.Text("cfgAddRepo"), variantPrimary).Clicked() {
											rName := strings.TrimSpace(m.cfgForm.NewRepoName)
											rPath := strings.TrimSpace(m.cfgForm.NewRepoPath)
											owner, repoPart, ok := strings.Cut(rName, "/")
											repo := store.RepoConfig{Name: rName, Path: rPath}
											if m.cfgForm.NewRepoWatch {
												repo.SetWatchMode(store.RepoWatchInclude)
											}
											if ok && owner != "" && repoPart != "" && !strings.Contains(repoPart, "/") && !m.cfgForm.repoNeedsPath(repo) {
												m.cfgForm.Repos = append(m.cfgForm.Repos, repo)
												m.cfgForm.NewRepoName = ""
												m.cfgForm.NewRepoPath = ""
												m.autoSaveForm()
											} else {
												_ = m.record(fmt.Errorf("watched repo requires owner/repo and local path"))
											}
										}
									})
								})
							}
						})

					// Unified PR Scope + Localized Author Role Chips
					ui.Column(c).
						FillWidth().
						Padding(14, 16, 14, 16).
						Gap(12).
						Draw(func(p *ui.Painter, r ui.Rect) {
							drawChamferSurface(p, r, 10, pal.Surface, pal.Border, dohnaMagenta, accentTop, 2.5, false, false, ui.Transparent)
						}).
						Children(func() {
							ui.Column(c).FillWidth().Gap(7).Children(func() {
								ui.Text(c, m.Text("cfgWho")).FontSize(12).Bold().TextColor(pal.Muted)
								prevWho := m.cfgForm.WatchWhoIdx
								dohnaSegmented(c, &m.cfgForm.WatchWhoIdx, []string{
									m.Text("whoMine"),
									m.Text("whoReq"),
									m.Text("whoAll"),
								}, "repos-who-seg")
								if m.cfgForm.WatchWhoIdx != prevWho {
									m.autoSaveForm()
								}
								ui.Text(c, m.Text("watchScopeHint")).FontSize(11).TextColor(pal.Muted)
							})

							ui.Box(c).FillWidth().Height(1).Background(pal.Border)

							ui.Column(c).FillWidth().Gap(7).Children(func() {
								ui.Text(c, m.Text("cfgAuthors")).FontSize(12).Bold().TextColor(pal.Muted)
								ui.Row(c).FillWidth().Wrap().Gap(6).Children(func() {
									for _, role := range allDisplayRoles(m.cfgForm.WatchAuthors) {
										role := role
										lbl := roleLabelMap[role]
										if lbl == "" {
											lbl = role
										}
										active := hasCSVRole(m.cfgForm.WatchAuthors, role)
										variant := variantSecondary
										if active {
											variant = variantCyan
										}
										if dohnaButtonSmall(c, lbl, variant).Clicked() {
											m.cfgForm.WatchAuthors = toggleCSVRole(m.cfgForm.WatchAuthors, role)
											m.autoSaveForm()
										}
									}
								})
							})

							ui.Box(c).FillWidth().Height(1).Background(pal.Border)

							showAdvRules := m.advRepoRulesOpen || strings.TrimSpace(m.cfgForm.WatchOwners) != "" || len(m.cfgForm.People) > 0
							ui.Row(c).FillWidth().AlignItems(ui.Center).Children(func() {
								ui.Text(c, m.Text("advRulesToggle")).FontSize(11.5).Bold().TextColor(pal.Muted)
								ui.Spacer(c)
								av := variantSecondary
								if showAdvRules {
									av = variantCyan
								}
								if dohnaButtonStyled(c, m.Text("customToggle"), av, 8, 2.5, 10.5).Clicked() {
									m.advRepoRulesOpen = !m.advRepoRulesOpen
								}
							})

							if showAdvRules {
								if dohnaField(c, m.Text("cfgOwners"), &m.cfgForm.WatchOwners, "org-or-user").Changed() {
									m.markConfigEdited()
								}
								ui.Column(c).FillWidth().Gap(6).Children(func() {
									ui.Text(c, m.Text("cfgPeopleSec")).FontSize(11.5).Bold().TextColor(pal.Muted)
									rmP := -1
									for i, p := range m.cfgForm.People {
										ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
											dohnaCodePill(c, "@"+p.Login)
											ui.Text(c, p.Model).FontSize(11.5).Bold().TextColor(pal.Text).Grow(1)
											if dohnaButtonSmall(c, m.Text("cfgDelete"), variantDanger).Clicked() {
												rmP = i
											}
										})
									}
									if rmP >= 0 {
										m.cfgForm.People = append(m.cfgForm.People[:rmP], m.cfgForm.People[rmP+1:]...)
										m.autoSaveForm()
									}
									ui.Row(c).FillWidth().Gap(6).Wrap().Children(func() {
										if dohnaField(c, "", &m.cfgForm.NewPersonLogin, "@login").Changed() {
											m.cfgEditRev++
										}
										if dohnaField(c, "", &m.cfgForm.NewPersonModel, orDefault(m.cfgForm.Model, grokModel)).Changed() {
											m.cfgEditRev++
										}
										if dohnaButtonSmall(c, "+ "+m.Text("cfgAddPerson"), variantMagenta).Clicked() && strings.TrimSpace(m.cfgForm.NewPersonLogin) != "" {
											pModel := strings.TrimSpace(m.cfgForm.NewPersonModel)
											if pModel == "" {
												pModel = orDefault(m.cfgForm.Model, grokModel)
											}
											m.cfgForm.People = append(m.cfgForm.People, store.PersonConfig{
												Login: strings.TrimPrefix(strings.TrimSpace(m.cfgForm.NewPersonLogin), "@"),
												Model: pModel,
											})
											m.cfgForm.NewPersonLogin = ""
											m.cfgForm.NewPersonModel = ""
											m.autoSaveForm()
										}
									})
								})
							}
						})
				})

				// Right Stream: Watched Repository Cards with 1-Click Model Pills
				repoModels := [][2]string{
					{"", m.Text("followDefault")},
					{grokModel, "Grok 4.7"},
					{"claude-sonnet-4", "Sonnet 4"},
					{"gemini-2.5-pro", "Gemini 2.5"},
				}

				ui.Column(c).Grow(1).MinWidth(340).Gap(12).Children(func() {
					dohnaSectionHeader(c, fmt.Sprintf("%02d", len(m.cfgForm.Repos)), m.Text("cfgReposSec"), true)

					if len(m.cfgForm.Repos) == 0 {
						m.sidebarEmpty(c, m.Text("emptyRepos"))
						return
					}

					watchCfg := m.cfgForm.repoWatchConfig()
					removeIdx := -1
					for i := range m.cfgForm.Repos {
						repo := &m.cfgForm.Repos[i]
						repoKey := strings.ToLower(strings.TrimSpace(repo.Name))
						mode := repo.EffectiveWatchMode()
						owner, _, hasOwnerSep := strings.Cut(strings.TrimSpace(repo.Name), "/")
						matchesOwner := hasOwnerSep && watchCfg.HasOwner(owner)
						effectivelyWatched := repo.EffectivelyWatched(watchCfg)
						leftBar := pal.Dim
						switch {
						case mode == store.RepoWatchExclude:
							leftBar = dohnaCoral
						case effectivelyWatched:
							leftBar = dohnaLime
						}
						var sourceText string
						switch mode {
						case store.RepoWatchInclude:
							sourceText = m.Text("repoSourceInclude")
						case store.RepoWatchExclude:
							if matchesOwner {
								sourceText = m.Text("repoSourceExcludeOwner")
							} else {
								sourceText = m.Text("repoSourceExclude")
							}
						default:
							if matchesOwner {
								sourceText = fmt.Sprintf(m.Text("repoSourceInheritOwner"), owner)
							} else {
								sourceText = m.Text("repoSourceInheritOff")
							}
						}
						ui.Column(c).
							FillWidth().
							Padding(14, 16, 14, 16).
							Gap(10).
							Draw(func(p *ui.Painter, r ui.Rect) {
								drawChamferSurface(p, r, 12, pal.Surface, pal.Border, leftBar, accentLeft, 4, false, false, ui.Transparent)
							}).
							Children(func() {
								ui.Row(c).FillWidth().Gap(10).AlignItems(ui.Center).Wrap().Children(func() {
									ui.Column(c).Grow(1).Gap(2).Children(func() {
										ui.Text(c, orDefault(repo.Name, repo.Path)).FontSize(17).Bold().TextColor(pal.Text)
										ui.Text(c, sourceText).FontSize(11).TextColor(pal.Muted)
										if repo.Path != "" {
											ui.Text(c, repo.Path).FontSize(11.5).TextColor(pal.Muted)
										}
									})
									modeIdx := 0
									switch mode {
									case store.RepoWatchInclude:
										modeIdx = 1
									case store.RepoWatchExclude:
										modeIdx = 2
									}
									prevModeIdx := modeIdx
									dohnaSegmented(c, &modeIdx, []string{
										m.Text("repoWatchInherit"),
										m.Text("repoWatchInclude"),
										m.Text("repoWatchExclude"),
									}, fmt.Sprintf("repo-watch-mode-%d", i))
									if modeIdx != prevModeIdx {
										switch modeIdx {
										case 1:
											repo.SetWatchMode(store.RepoWatchInclude)
											if !m.cfgForm.repoNeedsPath(*repo) && !m.editingRepoPaths[repoKey] {
												m.autoSaveForm()
											} else {
												if m.editingRepoPaths == nil {
													m.editingRepoPaths = map[string]bool{}
												}
												m.editingRepoPaths[repoKey] = true
												m.markConfigEdited()
											}
										case 2:
											repo.SetWatchMode(store.RepoWatchExclude)
											delete(m.editingRepoPaths, repoKey)
											m.autoSaveForm()
										default:
											repo.SetWatchMode(store.RepoWatchInherit)
											delete(m.editingRepoPaths, repoKey)
											m.autoSaveForm()
										}
									}
									if dohnaButtonSmall(c, m.Text("cfgDelete"), variantDanger).Clicked() {
										delete(m.editingRepoPaths, repoKey)
										removeIdx = i
									}
								})

								if repo.EffectiveWatchMode() == store.RepoWatchInclude && (strings.TrimSpace(repo.Path) == "" || m.editingRepoPaths[repoKey]) {
									ui.Row(c).FillWidth().Gap(8).AlignItems(ui.End).Children(func() {
										if dohnaField(c, "", &repo.Path, m.Text("cfgRepoPath")).Changed() {
											if m.editingRepoPaths == nil {
												m.editingRepoPaths = map[string]bool{}
											}
											m.editingRepoPaths[repoKey] = true
											m.markConfigEdited()
										}
										if canSave && dohnaButtonSmall(c, m.Text("cfgSave"), variantPrimary).Clicked() {
											m.saveRepoPath(*repo)
										}
									})
								}

								ui.Row(c).FillWidth().AlignItems(ui.Center).Wrap().Gap(6).Children(func() {
									ui.Text(c, m.Text("repoModelLabel")).FontSize(11.5).Bold().TextColor(pal.Muted)
									for _, mc := range repoModels {
										mVal, mLbl := mc[0], mc[1]
										v := variantSecondary
										if strings.TrimSpace(repo.Model) == mVal {
											v = variantCyan
										}
										if dohnaButtonStyled(c, mLbl, v, 9, 3, 11).Clicked() && repo.Model != mVal {
											repo.Model = mVal
											m.autoSaveForm()
										}
									}
								})
							})
					}
					if removeIdx >= 0 {
						m.cfgForm.Repos = append(m.cfgForm.Repos[:removeIdx], m.cfgForm.Repos[removeIdx+1:]...)
						m.autoSaveForm()
					}
				})
			})
		})
	})
}

// --- STAGE 03: TELEMETRY & DOCTOR HEALTH ---

func hasLegacyUsage(u llm.Usage) bool {
	return u.Total() > 0 || u.Reasoning > 0
}

func (m *Model) telemetryFreshnessLine(freshness panelFreshness) (string, bool) {
	if freshness.err != nil {
		return m.panelWarning("navTelemetry", freshness), true
	}
	if freshness.lastSuccess.IsZero() {
		return m.Text("uLoadingMetrics"), false
	}
	return m.Text("uScopeService") + " · " + fmt.Sprintf(m.Text("uRefreshedAt"), freshness.lastSuccess.Local().Format("2006-01-02 15:04:05")), false
}

func (m *Model) telemetryUsageGapLine(metrics api.Metrics) string {
	if metrics.MissingUsageJobs <= 0 {
		return ""
	}
	return fmt.Sprintf(m.Text("uUsageGap"), metrics.FinishedUsageJobs, metrics.FinishedUsageJobs+metrics.MissingUsageJobs, metrics.MissingUsageJobs)
}

func (m *Model) telemetryPendingSub(freshness panelFreshness) (string, bool) {
	if !freshness.lastSuccess.IsZero() {
		return "", false
	}
	if freshness.err != nil {
		return "--", true
	}
	return m.Text("uLoadingMetrics"), true
}

func (m *Model) telemetryTokensKPI(metrics api.Metrics, freshness panelFreshness) (string, string) {
	if sub, pending := m.telemetryPendingSub(freshness); pending {
		return "--", sub
	}
	if metrics.UsageJobs == 0 {
		if metrics.MissingUsageJobs > 0 {
			return "--", fmt.Sprintf(m.Text("uUsageMissOnly"), metrics.MissingUsageJobs)
		}
		if hasLegacyUsage(metrics.Usage) {
			inTok := metrics.Usage.UncachedInput + metrics.Usage.CacheRead + metrics.Usage.CacheWrite
			return formatTokens(metrics.Usage.Total()), fmt.Sprintf("IN %s / OUT %s", formatTokens(inTok), formatTokens(metrics.Usage.Output))
		}
		return "--", m.Text("uNoUsage")
	}
	totalTok := metrics.Usage.Total()
	inTok := metrics.Usage.UncachedInput + metrics.Usage.CacheRead + metrics.Usage.CacheWrite
	base := fmt.Sprintf("IN %s / OUT %s", formatTokens(inTok), formatTokens(metrics.Usage.Output))
	if metrics.MissingUsageJobs > 0 {
		cov := fmt.Sprintf(m.Text("uUsageCovGap"), metrics.FinishedUsageJobs, metrics.FinishedUsageJobs+metrics.MissingUsageJobs, metrics.MissingUsageJobs)
		return formatTokens(totalTok), base + " · " + cov
	}
	return formatTokens(totalTok), base + " · " + fmt.Sprintf(m.Text("uUsageCov"), metrics.UsageJobs)
}

func (m *Model) telemetryCacheKPI(metrics api.Metrics, freshness panelFreshness) (string, string) {
	if sub, pending := m.telemetryPendingSub(freshness); pending {
		return "--", sub
	}
	if metrics.UsageJobs == 0 && !(metrics.MissingUsageJobs == 0 && hasLegacyUsage(metrics.Usage)) {
		return "--", m.Text("uNoUsage")
	}
	return formatPercent(metrics.CacheHitRate), formatTokens(metrics.Usage.CacheRead)
}

func telemetryModelUsage(mm api.ModelMetrics) (tokens, cache string) {
	if mm.UsageRuns == 0 && !hasLegacyUsage(mm.Usage) {
		return "--", "--"
	}
	return formatTokens(mm.Usage.Total()), formatPercent(mm.CacheHitRate)
}

func telemetryRepoUsage(rm api.RepoMetrics) string {
	if rm.UsageRuns == 0 && !hasLegacyUsage(rm.Usage) {
		return "--"
	}
	return formatTokens(rm.Usage.Total())
}

func (m *Model) telemetrySpeedKPI(metrics api.Metrics, freshness panelFreshness) (string, string) {
	if sub, pending := m.telemetryPendingSub(freshness); pending {
		return "--", sub
	}
	val := "--"
	if metrics.AvgTokSec > 0 {
		val = fmt.Sprintf("%.1f tok/s", metrics.AvgTokSec)
	}
	return val, fmt.Sprintf("%s %s", m.Text("uAvgDur"), formatDurationSec(metrics.AvgDurationSec))
}

func (m *Model) telemetrySuccessKPI(metrics api.Metrics, freshness panelFreshness) (string, string) {
	if sub, pending := m.telemetryPendingSub(freshness); pending {
		return "--", sub
	}
	finished := metrics.DoneJobs + metrics.ErrorJobs
	val := "--"
	if finished > 0 {
		rate := metrics.SuccessRate
		if rate == 0 && metrics.DoneJobs > 0 {
			rate = float64(metrics.DoneJobs) / float64(finished)
		}
		val = formatPercent(rate)
	}
	parts := []string{
		fmt.Sprintf("%d/%d", metrics.DoneJobs, finished),
		fmt.Sprintf("ERR %d", metrics.ErrorJobs),
	}
	if metrics.RunningJobs > 0 {
		parts = append(parts, fmt.Sprintf("RUN %d", metrics.RunningJobs))
	}
	if metrics.QueuedJobs > 0 {
		parts = append(parts, fmt.Sprintf("Q %d", metrics.QueuedJobs))
	}
	if metrics.CanceledJobs > 0 {
		parts = append(parts, fmt.Sprintf("CXL %d", metrics.CanceledJobs))
	}
	if metrics.DiscardedJobs > 0 {
		parts = append(parts, fmt.Sprintf("DISC %d", metrics.DiscardedJobs))
	}
	return val, strings.Join(parts, " · ")
}

func (m *Model) doctorRowMeta(dr store.DoctorResult) (proto, checkedAt, errSummary string) {
	proto = orDefault(dr.Protocol, "--")
	if dr.CheckedAt.IsZero() {
		checkedAt = m.Text("ovDoctorNoTime")
	} else {
		checkedAt = fmt.Sprintf(m.Text("ovDoctorAt"), dr.CheckedAt.Local().Format("2006-01-02 15:04:05"))
	}
	if strings.TrimSpace(dr.Error) != "" {
		errSummary = firstLine(llm.SanitizeErrorText(dr.Error))
	}
	return proto, checkedAt, errSummary
}

// perfBucket is one width-sized bin of the local resource timeline. sysPeak
// is -1 when no sample in the bucket reported a supported system CPU value.
type perfBucket struct {
	start       time.Time
	sysPeak     float64
	margoPeak   float64
	workers     int
	workerLimit int
	jobs        int
	samples     int
}

// bucketPerfTimeline bins samples oldest-first into bucketCount buckets of
// width ending at end, keeping the peak CPU of each bucket. worker/job
// gauges come from the newest sample in the bucket.
func bucketPerfTimeline(samples []perf.Sample, end time.Time, bucketCount int, width time.Duration) []perfBucket {
	out := make([]perfBucket, bucketCount)
	if bucketCount < 1 || width <= 0 {
		return out[:0]
	}
	start0 := end.Add(-time.Duration(bucketCount) * width)
	for i := range out {
		out[i].start = start0.Add(time.Duration(i) * width)
		out[i].sysPeak = -1
	}
	for _, s := range samples {
		idx := int(s.At.Sub(start0) / width)
		if idx < 0 || idx >= bucketCount {
			continue
		}
		b := &out[idx]
		b.samples++
		if s.SystemCPU >= 0 && (b.sysPeak < 0 || s.SystemCPU > b.sysPeak) {
			b.sysPeak = s.SystemCPU
		}
		if s.MargoCPU > b.margoPeak {
			b.margoPeak = s.MargoCPU
		}
		b.workers = s.Workers
		b.workerLimit = s.WorkerLimit
		b.jobs = s.RunningJobs
	}
	return out
}

// jobPerfTooltipLine is the one-line local-CPU summary appended to the
// token tooltip of a recent run.
func jobPerfTooltipLine(p store.JobPerf) string {
	line := fmt.Sprintf("CPU: subproc %.1fs (%d, peak %d) · tools %.1fs (%d)",
		p.SubprocCPUSec(), p.Subprocs, p.PeakSubprocs, p.ToolSec(), p.ToolCalls)
	if p.Samples > 0 {
		line += fmt.Sprintf(" · sys avg %.0f%% peak %.0f%% · margo peak %.0f%%", p.SysCPUAvg(), p.SysCPUPeak, p.MargoCPUPeak)
	}
	return line
}

// jobPerfTooltip is the multi-line local-CPU breakdown of one recent run.
func jobPerfTooltip(p store.JobPerf) string {
	tip := fmt.Sprintf("Subprocess CPU: %.1fs (%d started, peak %d)\nTool time: %.1fs (%d calls)",
		p.SubprocCPUSec(), p.Subprocs, p.PeakSubprocs, p.ToolSec(), p.ToolCalls)
	if p.Samples > 0 {
		tip += fmt.Sprintf("\nSystem CPU: avg %.0f%%, peak %.0f%% · margo peak %.0f%%", p.SysCPUAvg(), p.SysCPUPeak, p.MargoCPUPeak)
	}
	return tip
}

func perfPercentText(v float64) string {
	if v < 0 {
		return "--"
	}
	return fmt.Sprintf("%.0f%%", v)
}

func perfMBText(mb float64) string {
	if mb <= 0 {
		return "--"
	}
	return fmt.Sprintf("%.0f MB", mb)
}

// telemetryLocalResources renders the LOCAL RESOURCES panel: live KPI chips
// plus the last-hour system and margo CPU peak timelines.
func (m *Model) telemetryLocalResources(c *ui.Context, pal dohnaPalette) {
	snap, freshness := m.perfSnapshot()
	loaded := !freshness.lastSuccess.IsZero()

	startedHour := 0
	for _, s := range snap.Timeline {
		startedHour += s.SubprocsStarted
	}
	priority := snap.Priority
	if priority == "" {
		priority = "--"
	}
	workersVal := fmt.Sprintf("%d/%d", snap.Live.Workers, snap.Live.WorkerLimit)
	if !loaded {
		workersVal = "--"
	}
	subVal := fmt.Sprintf("%d / %d", snap.Live.SubprocsActive, startedHour)
	if !loaded {
		subVal = "--"
	}

	ui.Column(c).
		FillWidth().
		Padding(14, 18, 14, 18).
		Gap(10).
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawChamferSurface(p, r, 12, pal.Surface, pal.Border, dohnaCyan, accentLeft, 3.5, false, false, ui.Transparent)
		}).
		Children(func() {
			ui.Text(c, m.Text("uLocalResources")).FontSize(12).Bold().LetterSpacing(0.4).TextColor(pal.Muted)
			ui.Row(c).FillWidth().Gap(14).Wrap().Children(func() {
				dohnaKPICard(c, m.Text("uSysCPU"), perfPercentText(snap.Live.SystemCPU), "", dohnaCyan, nil)
				dohnaKPICard(c, m.Text("uMargoCPU"), perfPercentText(snap.Live.MargoCPU), "", dohnaMagenta, nil)
				dohnaKPICard(c, m.Text("uMemory"), perfMBText(snap.Live.MemoryMB), "", dohnaYellow, nil)
				dohnaKPICard(c, m.Text("uSubprocs"), subVal, m.Text("uSubprocsSub"), dohnaLime, nil)
				dohnaKPICard(c, m.Text("uWorkerSlots"), workersVal, m.Text("uWorkerSlotsSub"), dohnaCyan, nil)
				dohnaKPICard(c, m.Text("uPriority"), priority, "", dohnaCoral, nil)
			})

			if len(snap.Timeline) > 0 {
				end := snap.Timeline[len(snap.Timeline)-1].At.Add(5 * time.Second)
				buckets := bucketPerfTimeline(snap.Timeline, end, 60, time.Minute)
				var sysBars, margoBars []dohnaBarItem
				for i, b := range buckets {
					label := ""
					if b.start.Minute()%15 == 0 {
						label = b.start.Local().Format("15:04")
					}
					tooltip := fmt.Sprintf("%s · %s %s · margo %s · %s %d/%d · %s %d",
						b.start.Local().Format("15:04"),
						m.Text("uSysCPU"), perfPercentText(b.sysPeak),
						perfPercentText(b.margoPeak),
						m.Text("uWorkerSlots"), b.workers, b.workerLimit,
						m.Text("uJobs"), b.jobs)
					sysVal := b.sysPeak
					if sysVal < 0 {
						sysVal = 0
					}
					sysBars = append(sysBars, dohnaBarItem{
						Key:     fmt.Sprintf("sys:%d", i),
						Label:   label,
						Value:   sysVal,
						Tooltip: tooltip,
						Color:   dohnaCyan,
					})
					margoBars = append(margoBars, dohnaBarItem{
						Key:     fmt.Sprintf("margo:%d", i),
						Label:   label,
						Value:   b.margoPeak,
						Tooltip: tooltip,
						Color:   dohnaMagenta,
					})
				}
				ui.Row(c).FillWidth().Gap(14).Wrap().Children(func() {
					ui.Column(c).Grow(1).MinWidth(260).Gap(8).Children(func() {
						ui.Text(c, m.Text("uSystemCPUHour")).FontSize(12).Bold().TextColor(pal.Muted)
						dohnaBarChart(c, sysBars, 0, 150)
					})
					ui.Column(c).Grow(1).MinWidth(260).Gap(8).Children(func() {
						ui.Text(c, m.Text("uMargoCPUHour")).FontSize(12).Bold().TextColor(pal.Muted)
						dohnaBarChart(c, margoBars, 0, 150)
					})
				})
			}
		})
}

func (m *Model) telemetryPage(c *ui.Context) {
	pal := dohnaPal(c)
	metrics, freshness := m.metricsSnapshot()
	loaded := !freshness.lastSuccess.IsZero()
	freshLine, stale := m.telemetryFreshnessLine(freshness)
	usageGapLine := m.telemetryUsageGapLine(metrics)
	tokVal, tokSub := m.telemetryTokensKPI(metrics, freshness)
	cacheVal, cacheSub := m.telemetryCacheKPI(metrics, freshness)
	speedVal, speedSub := m.telemetrySpeedKPI(metrics, freshness)
	successVal, successSub := m.telemetrySuccessKPI(metrics, freshness)
	totalTok := metrics.Usage.Total()

	ui.Scroll(c).Fill().Grow(1).Background(pal.Canvas).Children(func() {
		ui.Column(c).Key("page:telemetry").Padding(20, 24, 28, 24).Gap(18).Transition(dohnaPanelTransition).Children(func() {
			dohnaPageHero(c, "03 // "+m.Text("navTelemetry"), m.Text("cfgTeleTitle"), "METRICS", nil)

			bannerAccent := dohnaCyan
			bannerColor := pal.Muted
			if stale {
				bannerAccent = dohnaCoral
				bannerColor = dohnaCoral
			}
			ui.Column(c).
				FillWidth().
				Padding(10, 14, 10, 14).
				Gap(4).
				Draw(func(p *ui.Painter, r ui.Rect) {
					drawChamferSurface(p, r, 10, pal.Surface, pal.Border, bannerAccent, accentLeft, 3, false, false, ui.Transparent)
				}).
				Children(func() {
					ui.Text(c, freshLine).FontSize(11.5).Bold().TextColor(bannerColor).MaxLines(2).Ellipsis("...")
					if usageGapLine != "" {
						ui.Text(c, usageGapLine).FontSize(11).Bold().TextColor(dohnaYellow).MaxLines(2).Ellipsis("...")
					}
				})

			ui.Row(c).FillWidth().Gap(14).Wrap().Children(func() {
				dohnaKPICard(c,
					m.Text("uTotalTokens"),
					tokVal,
					tokSub,
					dohnaMagenta,
					nil,
				)
				dohnaKPICard(c,
					m.Text("uCacheRate"),
					cacheVal,
					cacheSub,
					dohnaCyan,
					nil,
				)
				dohnaKPICard(c,
					m.Text("uAvgSpeed"),
					speedVal,
					speedSub,
					dohnaYellow,
					nil,
				)
				dohnaKPICard(c,
					m.Text("uSuccessRate"),
					successVal,
					successSub,
					dohnaLime,
					nil,
				)
			})

			if totalTok > 0 {
				ui.Column(c).
					FillWidth().
					Padding(14, 18, 14, 18).
					Gap(10).
					Draw(func(p *ui.Painter, r ui.Rect) {
						drawChamferSurface(p, r, 12, pal.Surface, pal.Border, dohnaYellow, accentLeft, 3.5, false, false, ui.Transparent)
					}).
					Children(func() {
						ui.Text(c, m.Text("uComposition")).FontSize(12).Bold().LetterSpacing(0.4).TextColor(pal.Muted)
						reasonShown := max(0, min(metrics.Usage.Reasoning, metrics.Usage.Output))
						nonReasonOut := metrics.Usage.Output - reasonShown
						segs := []dohnaSegment{
							{m.Text("uCacheRead"), float64(metrics.Usage.CacheRead), dohnaCyan},
							{m.Text("uCacheWrite"), float64(metrics.Usage.CacheWrite), dohnaMagenta},
							{m.Text("uUncachedIn"), float64(metrics.Usage.UncachedInput), dohnaYellow},
							{m.Text("uOutput"), float64(nonReasonOut), dohnaLime},
							{m.Text("uReasoning"), float64(reasonShown), dohnaCoral},
						}
						dohnaStackedBar(c, segs)
						ui.Row(c).FillWidth().Gap(16).Wrap().Children(func() {
							for _, s := range segs {
								ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
									ui.Box(c).Size(10, 8).Background(s.Color).Shrink(0)
									ui.Text(c, s.Label).FontSize(11).Bold().TextColor(pal.Muted)
									ui.Text(c, formatTokens(int(s.Value))).FontSize(11.5).Bold().TextColor(pal.Text)
								})
							}
						})
					})
			}

			m.telemetryLocalResources(c, pal)

			ui.Row(c).FillWidth().Gap(20).AlignItems(ui.Start).Wrap().Children(func() {
				ui.Column(c).
					Width(310).
					MinWidth(260).
					Padding(16, 18, 18, 18).
					Gap(10).
					Draw(func(p *ui.Painter, r ui.Rect) {
						drawChamferSurface(p, r, 16, pal.Surface, pal.Border, dohnaLime, accentTop, 4, true, true, pal.StripeA)
					}).
					Children(func() {
						ui.Text(c, "DOCTOR // PROBE HISTORY").FontSize(10.5).Bold().LetterSpacing(0.8).TextColor(dohnaCyan)
						ui.Text(c, m.Text("ovDoctorHealth")).FontSize(17).Bold().TextColor(pal.Text)
						ui.Text(c, m.Text("ovDoctorHint")).FontSize(11).TextColor(pal.Dim)

						if metrics.DoctorError != "" {
							ui.Text(c, firstLine(llm.SanitizeErrorText(metrics.DoctorError))).FontSize(12).Bold().TextColor(dohnaCoral)
						} else if len(metrics.Doctor) == 0 {
							ui.Text(c, m.Text("ovNoDoctor")).FontSize(12.5).Bold().TextColor(pal.Dim)
						} else {
							for _, dr := range metrics.Doctor {
								proto, checkedAt, errSummary := m.doctorRowMeta(dr)
								ui.Column(c).
									FillWidth().
									Padding(10).
									Background(pal.CanvasDim).
									Border(1, pal.Border).
									Gap(6).
									Children(func() {
										ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
											ui.Text(c, dr.Model).FontSize(12.5).Bold().TextColor(pal.Text).Grow(1)
											ui.Text(c, dr.Provider).FontSize(10.5).Bold().TextColor(pal.Muted)
										})
										ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Wrap().Children(func() {
											dohnaCodePill(c, proto)
											ui.Text(c, checkedAt).FontSize(10.5).TextColor(pal.Dim)
										})
										ui.Row(c).Gap(6).Wrap().Children(func() {
											doctorPill(c, "SYS", dr.SystemOK)
											doctorPill(c, "TOOLS", dr.ToolsOK)
											doctorPill(c, "CACHE", dr.CacheOK)
										})
										if errSummary != "" {
											ui.Text(c, errSummary).FontSize(11).TextColor(dohnaCoral).MaxLines(2).Ellipsis("...")
										}
									})
							}
						}
					})

				ui.Column(c).Grow(1).MinWidth(340).Gap(16).Children(func() {
					if metrics.TotalJobs == 0 {
						emptyMsg := m.Text("uNoMetrics")
						if !loaded {
							if freshness.err != nil {
								emptyMsg = m.panelWarning("navTelemetry", freshness)
							} else {
								emptyMsg = m.Text("uLoadingMetrics")
							}
						}
						m.sidebarEmpty(c, emptyMsg)
						return
					}

					if len(metrics.Recent) > 0 {
						var tokBars, durBars, cpuBars []dohnaBarItem
						for i := len(metrics.Recent) - 1; i >= 0; i-- {
							rm := metrics.Recent[i]
							lbl := fmt.Sprintf("#%d", rm.JobID)
							tokColor := dohnaMagenta
							if rm.Status == store.JobStatusError {
								tokColor = dohnaCoral
							}
							hasRunUsage := rm.HasUsage || hasLegacyUsage(rm.Usage) || rm.OutputTokSec > 0
							tokTooltip := fmt.Sprintf("%s#%d (%s)\nTokens: -- (%s)", rm.Repo, rm.Number, rm.Model, m.Text("uUsageMiss"))
							if hasRunUsage {
								tokTooltip = fmt.Sprintf("%s#%d (%s)\nTokens: %s | Cache: %s", rm.Repo, rm.Number, rm.Model, formatTokens(rm.Usage.Total()), formatPercent(rm.CacheHitRate))
							}
							if rm.Perf != nil {
								tokTooltip += fmt.Sprintf("\n%s", jobPerfTooltipLine(*rm.Perf))
							}
							tokBars = append(tokBars, dohnaBarItem{
								Key:     fmt.Sprintf("tok:%d", rm.JobID),
								Label:   lbl,
								Value:   float64(rm.Usage.Total()),
								Tooltip: tokTooltip,
								Color:   tokColor,
							})
							cpuTooltip := fmt.Sprintf("%s#%d\n%s", rm.Repo, rm.Number, m.Text("uPerfMiss"))
							var cpuVal float64
							if rm.Perf != nil {
								cpuVal = rm.Perf.SubprocCPUSec()
								cpuTooltip = fmt.Sprintf("%s#%d\n%s", rm.Repo, rm.Number, jobPerfTooltip(*rm.Perf))
							}
							cpuBars = append(cpuBars, dohnaBarItem{
								Key:     fmt.Sprintf("cpu:%d", rm.JobID),
								Label:   lbl,
								Value:   cpuVal,
								Tooltip: cpuTooltip,
								Color:   dohnaYellow,
							})
							durTooltip := fmt.Sprintf("%s#%d\nDuration: %s | E2E: --", rm.Repo, rm.Number, formatDurationSec(rm.DurationSec))
							if hasRunUsage && rm.OutputTokSec > 0 {
								durTooltip = fmt.Sprintf("%s#%d\nDuration: %s | E2E: %.1f tok/s", rm.Repo, rm.Number, formatDurationSec(rm.DurationSec), rm.OutputTokSec)
							}
							durBars = append(durBars, dohnaBarItem{
								Key:     fmt.Sprintf("dur:%d", rm.JobID),
								Label:   lbl,
								Value:   rm.DurationSec,
								Tooltip: durTooltip,
								Color:   dohnaCyan,
							})
						}

						ui.Row(c).FillWidth().Gap(14).Wrap().Children(func() {
							ui.Column(c).Grow(1).MinWidth(260).Gap(8).Children(func() {
								ui.Text(c, m.Text("uRecentTokens")).FontSize(12).Bold().TextColor(pal.Muted)
								dohnaBarChart(c, tokBars, 0, 150)
							})
							ui.Column(c).Grow(1).MinWidth(260).Gap(8).Children(func() {
								ui.Text(c, m.Text("uRecentSpeed")).FontSize(12).Bold().TextColor(pal.Muted)
								dohnaBarChart(c, durBars, 0, 150)
							})
							ui.Column(c).Grow(1).MinWidth(260).Gap(8).Children(func() {
								ui.Text(c, m.Text("uRecentCPU")).FontSize(12).Bold().TextColor(pal.Muted)
								dohnaBarChart(c, cpuBars, 0, 150)
							})
						})
					}

					ui.Row(c).FillWidth().Gap(14).AlignItems(ui.Start).Wrap().Children(func() {
						ui.Column(c).
							Grow(1).
							MinWidth(260).
							Padding(14).
							Gap(8).
							Draw(func(p *ui.Painter, r ui.Rect) {
								drawChamferSurface(p, r, 10, pal.Surface, pal.Border, dohnaMagenta, accentTop, 2.5, false, false, ui.Transparent)
							}).
							Children(func() {
								ui.Text(c, m.Text("uByModel")).FontSize(12).Bold().TextColor(pal.Muted)
								for _, mm := range metrics.ByModel {
									tokText, cacheText := telemetryModelUsage(mm)
									ui.Row(c).FillWidth().Padding(8).Background(pal.CanvasDim).Gap(8).AlignItems(ui.Center).Children(func() {
										dohnaCodePill(c, mm.Model)
										ui.Text(c, fmt.Sprintf("%d %s", mm.Runs, m.Text("uRuns"))).FontSize(11).Bold().TextColor(pal.Dim)
										ui.Spacer(c)
										ui.Text(c, tokText).FontSize(12).Bold().TextColor(pal.Text)
										dohnaSticker(c, cacheText, dohnaLime, dohnaInk, 0)
									})
								}
							})

						ui.Column(c).
							Grow(1).
							MinWidth(260).
							Padding(14).
							Gap(8).
							Draw(func(p *ui.Painter, r ui.Rect) {
								drawChamferSurface(p, r, 10, pal.Surface, pal.Border, dohnaCyan, accentTop, 2.5, false, false, ui.Transparent)
							}).
							Children(func() {
								ui.Text(c, m.Text("uByRepo")).FontSize(12).Bold().TextColor(pal.Muted)
								for _, rm := range metrics.ByRepo {
									ui.Row(c).FillWidth().Padding(8).Background(pal.CanvasDim).Gap(8).AlignItems(ui.Center).Children(func() {
										dohnaCodePill(c, rm.Repo)
										ui.Text(c, fmt.Sprintf("%d %s", rm.Runs, m.Text("uRuns"))).FontSize(11).Bold().TextColor(pal.Dim)
										ui.Spacer(c)
										ui.Text(c, telemetryRepoUsage(rm)).FontSize(12).Bold().TextColor(pal.Text)
										ui.Text(c, formatDurationSec(rm.AvgDuration)).FontSize(11).Bold().TextColor(pal.Muted)
									})
								}
							})
					})
				})
			})
		})
	})
}

func doctorPill(c *ui.Context, label string, ok bool) {
	bg, fg := dohnaLime, dohnaInk
	if !ok {
		bg, fg = dohnaCoral, dohnaPureWhite
	}
	dohnaSticker(c, label, bg, fg, 0)
}

// --- STAGE 04: SYSTEM CONFIG (1-Click Presets + Pill Selectors + Auto-Save) ---

func (m *Model) settingsPage(c *ui.Context) {
	pal := dohnaPal(c)
	status, _, _, _, _, _ := m.Snapshot()
	cfgSnap, _ := m.ConfigAndMetrics()
	ready, savedKey := m.syncConfigFormUI()
	freshness, path := m.configLoadState()
	canSave := ready && (freshness.err == nil || m.canRepairConfigForm())
	savedMsg := ""
	if savedKey != "" {
		savedMsg = m.Text("autoSaved")
	}
	dirty := m.cfgDirty

	ui.Scroll(c).Fill().Grow(1).Background(pal.Canvas).Children(func() {
		ui.Column(c).Key("page:settings").Padding(20, 24, 28, 24).Gap(20).Transition(dohnaPanelTransition).Children(func() {
			dohnaPageHero(c, "04 // "+m.Text("navConfig"), m.Text("cfgTitle"), "CONFIG", func() {
				if ready {
					m.renderConfigSaveActions(c, dirty, canSave, savedMsg)
				}
			})

			if !ready || freshness.err != nil {
				m.renderConfigLoadState(c, freshness, path, ready)
			}
			if !ready {
				return
			}
			activeUser := cfgSnap.ActiveGitHubUser
			if activeUser == "" {
				activeUser = m.Text("cfgGitHubDefault")
			}
			ui.Text(c, fmt.Sprintf(m.Text("cfgGitHubActive"), activeUser)).TextColor(pal.Text)
			if cfgSnap.RestartRequired {
				ui.Text(c, m.Text("cfgRestartNeeded")).Bold().TextColor(dohnaCoral)
			}

			ui.Row(c).FillWidth().Gap(28).AlignItems(ui.Start).Wrap().Children(func() {
				m.configLeftRail(c, path)

				ui.Column(c).Grow(1).MinWidth(380).Gap(16).IgnoreInput(!canSave).AccessDisabled(!canSave).Children(func() {
					switch m.ConfigSubPage() {
					case ConfigSubPolling:
						m.configSubPolling(c, status.Watch.Hour, status.Watch.HourLimit, status.Watch.Day, status.Watch.DayLimit)
					case ConfigSubUI:
						m.configSubUI(c, path)
					default:
						m.configSubModel(c)
					}
				})
			})
		})
	})
}

func (m *Model) configLeftRail(c *ui.Context, cfgPath string) {
	pal := dohnaPal(c)
	subLabels := []struct {
		num   string
		title string
	}{
		{"01", m.Text("subModel")},
		{"02", m.Text("subPolling")},
		{"03", m.Text("subUI")},
	}

	activeSub := m.ConfigSubPage()
	ui.Column(c).Width(268).MinWidth(240).Gap(16).Children(func() {
		ui.Column(c).FillWidth().Gap(7).Children(func() {
			for i, item := range subLabels {
				idx := i
				active := activeSub == idx
				btn := ui.ButtonBase(c).
					FillWidth().
					Padding(10, 14, 10, 14).
					Gap(10).
					AlignItems(ui.Center).
					Cursor(ui.CursorPointer)
				hovered := btn.Hovered()
				bg := pal.CanvasDim
				fg := pal.Muted
				numCol := dohnaCyan
				bCol := pal.Border
				shadowCol := ui.Transparent
				var sx, sy float32
				if active {
					bg = dohnaMagenta
					fg = dohnaPureWhite
					numCol = dohnaYellow
					bCol = dohnaMagenta
					shadowCol = dohnaYellow
					sx, sy = 3.5, 3.5
				} else if hovered {
					bg = pal.SurfaceHover
					fg = pal.Text
					bCol = dohnaMagenta
				}
				btn.Draw(func(p *ui.Painter, r ui.Rect) {
					drawSlantBox(p, r, 5, bg, bCol, 1, shadowCol, sx, sy)
				}).Children(func() {
					ui.Text(c, item.num).FontSize(11.5).Bold().TextColor(numCol).NoWrap()
					ui.Text(c, item.title).FontSize(13).Bold().TextColor(fg).NoWrap()
				})
				if btn.Clicked() {
					m.SetConfigSubPage(idx)
				}
			}
		})

		effortLabels := []string{m.Text("cfgEffortAuto"), m.Text("effortLow"), m.Text("effortMed"), m.Text("effortHigh")}
		planLabels := []string{m.Text("planSurvey"), m.Text("planGroups")}
		whoLabels := []string{m.Text("whoMine"), m.Text("whoReq"), m.Text("whoAll")}

		effortLabel := effortLabels[max(0, min(m.cfgForm.EffortIdx, len(effortLabels)-1))]
		planLabel := planLabels[max(0, min(m.cfgForm.PlanIdx, len(planLabels)-1))]
		whoLabel := whoLabels[max(0, min(m.cfgForm.WatchWhoIdx, len(whoLabels)-1))]
		concVal := orDefault(m.cfgForm.Concurrency, "2")

		ui.Column(c).
			FillWidth().
			Padding(16, 16, 18, 16).
			Gap(12).
			Draw(func(p *ui.Painter, r ui.Rect) {
				drawChamferSurface(p, r, 16, pal.Surface, pal.Border, dohnaMagenta, accentTop, 4, true, true, pal.StripeA)
			}).
			Children(func() {
				ui.Column(c).FillWidth().Gap(4).Padding(4, 0, 0, 0).Children(func() {
					ui.Text(c, "MARGO // LIVE").FontSize(10).Bold().LetterSpacing(1).TextColor(dohnaCyan)
					ui.Text(c, shortModelName(m.cfgForm.Model)).FontSize(22).Bold().TextColor(pal.Text).MaxLines(1).Ellipsis("...")
				})

				ui.Row(c).Wrap().Gap(6).Children(func() {
					dohnaSticker(c, effortLabel, dohnaMagenta, dohnaPureWhite, 0)
					dohnaSticker(c, planLabel, dohnaCyan, dohnaInk, 0)
					if m.cfgForm.WatchAutoPost {
						dohnaSticker(c, "AUTO ON", dohnaLime, dohnaInk, 0)
					} else {
						dohnaSticker(c, "MANUAL", pal.InputBg, pal.Muted, 0)
					}
				})

				ui.Box(c).FillWidth().Height(1).Background(pal.Border)

				ui.Row(c).FillWidth().Gap(12).Children(func() {
					ui.Column(c).Grow(1).Gap(2).Children(func() {
						ui.Text(c, m.Text("cfgConcurrency")).FontSize(10.5).Bold().TextColor(pal.Dim).MaxLines(1).Ellipsis("")
						ui.Text(c, concVal+"x").FontSize(17).Bold().TextColor(pal.Text)
					})
					ui.Column(c).Grow(1).Gap(2).Children(func() {
						ui.Text(c, m.Text("qInterval")).FontSize(10.5).Bold().TextColor(pal.Dim).MaxLines(1).Ellipsis("")
						ui.Text(c, orDefault(m.cfgForm.WatchInterval, "2m")).FontSize(17).Bold().TextColor(pal.Text)
					})
				})

				ui.Row(c).FillWidth().Gap(12).Children(func() {
					ui.Column(c).Grow(1).Gap(2).Children(func() {
						ui.Text(c, m.Text("cfgWho")).FontSize(10.5).Bold().TextColor(pal.Dim).MaxLines(1).Ellipsis("")
						ui.Text(c, whoLabel).FontSize(16).Bold().TextColor(pal.Text)
					})
					ui.Column(c).Grow(1).Gap(2).Children(func() {
						ui.Text(c, m.Text("qKeepDays")).FontSize(10.5).Bold().TextColor(pal.Dim).MaxLines(1).Ellipsis("")
						ui.Text(c, orDefault(m.cfgForm.LogsKeepDays, "14")+"d").FontSize(17).Bold().TextColor(pal.Text)
					})
				})

				if cfgPath != "" {
					ui.Column(c).
						FillWidth().
						Padding(8, 10, 8, 10).
						Background(pal.InputBg).
						BorderWidth(0, 0, 0, 3).
						BorderColor(dohnaYellow).
						Gap(2).
						Children(func() {
							ui.Text(c, "CONFIG.JSON").FontSize(9.5).Bold().LetterSpacing(0.8).TextColor(dohnaYellow)
							ui.Text(c, cfgPath).FontSize(10.5).TextColor(pal.Muted).MaxLines(1).Ellipsis("...")
						})
				}
			})
	})
}

var providerTemplates = [...]store.ProviderConfig{
	{Name: "openai", Protocol: llm.ProtocolOpenAIResponses, BaseURL: "https://api.openai.com/v1", APIKeyEnv: "OPENAI_API_KEY"},
	{Name: "anthropic", Protocol: llm.ProtocolAnthropic, BaseURL: "https://api.anthropic.com", APIKeyEnv: "ANTHROPIC_API_KEY"},
	{Name: "deepseek", Protocol: llm.ProtocolOpenAIChat, BaseURL: "https://api.deepseek.com/v1", APIKeyEnv: "DEEPSEEK_API_KEY"},
}

func (m *Model) configSubModel(c *ui.Context) {
	pal := dohnaPal(c)
	grokModel := store.GrokPresetModel(m.cfgForm.Providers)

	// 1. One-Click Scenario Preset Cards
	presets := []struct {
		id      string
		title   string
		desc    string
		model   string
		eff     int
		plan    int
		conc    string
		timeout string
	}{
		{"fast", m.Text("presetFast"), m.Text("presetFastDesc"), grokModel, 1, 0, "2", "10m"},
		{"balanced", m.Text("presetBal"), m.Text("presetBalDesc"), grokModel, 3, 0, "2", "20m"},
		{"strict", m.Text("presetStrict"), m.Text("presetStrictDesc"), "claude-sonnet-4", 3, 0, "3", "45m"},
	}

	ui.Column(c).FillWidth().Gap(8).Children(func() {
		ui.Text(c, m.Text("presetSec")).FontSize(12).Bold().TextColor(pal.Muted)
		ui.Row(c).FillWidth().Gap(12).Wrap().Children(func() {
			for _, pr := range presets {
				pr := pr
				active := strings.TrimSpace(m.cfgForm.Model) == pr.model &&
					m.cfgForm.EffortIdx == pr.eff &&
					m.cfgForm.PlanIdx == pr.plan &&
					orDefault(m.cfgForm.Concurrency, "2") == pr.conc &&
					strings.TrimSpace(m.cfgForm.Timeout) == pr.timeout
				topCol := pal.BorderStrong
				bCol := pal.Border
				if active {
					topCol = dohnaYellow
					bCol = dohnaMagenta
				}
				card := ui.ButtonBase(c).
					Grow(1).
					MinWidth(185).
					Padding(12, 14, 12, 14).
					Cursor(ui.CursorPointer)
				card.Draw(func(p *ui.Painter, r ui.Rect) {
					drawChamferSurface(p, r, 10, pal.Surface, bCol, topCol, accentTop, 3, false, active, pal.StripeB)
				}).Children(func() {
					ui.Column(c).FillWidth().Gap(4).Children(func() {
						ui.Text(c, pr.title).FontSize(14).Bold().TextColor(pal.Text)
						ui.Text(c, pr.desc).FontSize(11.5).TextColor(pal.Muted)
					})
				})
				if card.Clicked() && !active {
					m.cfgForm.applyScenario(pr.id)
					m.autoSaveForm()
				}
			}
		})
	})

	// 2. Click-to-Select Primary Model Cards + Collapsible Custom Input
	modelOptions := [][2]string{
		{grokModel, "Grok 4.7"},
		{"claude-sonnet-4", "Claude Sonnet 4"},
		{"gemini-2.5-pro", "Gemini 2.5 Pro"},
		{"deepseek-v3", "DeepSeek V3"},
	}

	ui.Column(c).
		FillWidth().
		Padding(14, 16, 14, 16).
		Gap(10).
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawChamferSurface(p, r, 12, pal.Surface, pal.Border, dohnaMagenta, accentLeft, 4, false, false, ui.Transparent)
		}).
		Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Children(func() {
				ui.Text(c, m.Text("cfgModel")).FontSize(12).Bold().TextColor(pal.Muted)
				ui.Spacer(c)
				cv := variantSecondary
				if m.customModelOpen {
					cv = variantCyan
				}
				if dohnaButtonStyled(c, m.Text("customToggle"), cv, 8, 2.5, 10.5).Clicked() {
					m.customModelOpen = !m.customModelOpen
				}
			})

			ui.Row(c).FillWidth().Wrap().Gap(8).Children(func() {
				curModel := m.cfgForm.Model
				for _, mo := range modelOptions {
					mID, mLbl := mo[0], mo[1]
					v := variantSecondary
					if curModel == mID {
						v = variantCyan
					}
					if dohnaButton(c, mLbl, v).Clicked() && m.cfgForm.Model != mID {
						m.cfgForm.Model = mID
						m.autoSaveForm()
					}
				}
			})

			if m.customModelOpen {
				if dohnaField(c, "", &m.cfgForm.Model, "provider/model").Changed() {
					m.markConfigEdited()
				}
			}
		})

	// 3. Effort & Planning Mode Segmented Selectors
	ui.Row(c).FillWidth().Gap(14).Wrap().AlignItems(ui.Start).Children(func() {
		ui.Column(c).
			Grow(1).
			MinWidth(210).
			Padding(12, 14, 12, 14).
			Gap(8).
			Draw(func(p *ui.Painter, r ui.Rect) {
				drawChamferSurface(p, r, 10, pal.Surface, pal.Border, pal.BorderStrong, accentTop, 2, false, false, ui.Transparent)
			}).
			Children(func() {
				ui.Text(c, m.Text("cfgEffort")).FontSize(12).Bold().TextColor(pal.Muted)
				prev := m.cfgForm.EffortIdx
				dohnaSegmented(c, &m.cfgForm.EffortIdx, []string{
					m.Text("cfgEffortAuto"),
					m.Text("effortLow"),
					m.Text("effortMed"),
					m.Text("effortHigh"),
				}, "cfg-effort")
				if m.cfgForm.EffortIdx != prev {
					m.autoSaveForm()
				}
			})

		ui.Column(c).
			Grow(1).
			MinWidth(210).
			Padding(12, 14, 12, 14).
			Gap(8).
			Draw(func(p *ui.Painter, r ui.Rect) {
				drawChamferSurface(p, r, 10, pal.Surface, pal.Border, pal.BorderStrong, accentTop, 2, false, false, ui.Transparent)
			}).
			Children(func() {
				ui.Text(c, m.Text("cfgPlan")).FontSize(12).Bold().TextColor(pal.Muted)
				prev := m.cfgForm.PlanIdx
				dohnaSegmented(c, &m.cfgForm.PlanIdx, []string{
					m.Text("planSurvey"),
					m.Text("planGroups"),
				}, "cfg-plan")
				if m.cfgForm.PlanIdx != prev {
					m.autoSaveForm()
				}
			})

		ui.Column(c).
			Grow(1).
			MinWidth(210).
			Padding(12, 14, 12, 14).
			Gap(8).
			Draw(func(p *ui.Painter, r ui.Rect) {
				drawChamferSurface(p, r, 10, pal.Surface, pal.Border, pal.BorderStrong, accentTop, 2, false, false, ui.Transparent)
			}).
			Children(func() {
				ui.Text(c, m.Text("cfgIntensity")).FontSize(12).Bold().TextColor(pal.Muted)
				prev := m.cfgForm.IntensityIdx
				dohnaSegmented(c, &m.cfgForm.IntensityIdx, []string{
					m.Text("intensityLight"),
					m.Text("intensityMedium"),
					m.Text("intensityHeavy"),
				}, "cfg-intensity")
				if m.cfgForm.IntensityIdx != prev {
					m.autoSaveForm()
				}
			})
	})

	// 4. Concurrency & Total Timeout Pill Tiles
	ui.Row(c).FillWidth().Gap(14).Wrap().Children(func() {
		if dohnaChoiceTile(c, m.Text("cfgConcurrency"), &m.cfgForm.Concurrency, "2", [][2]string{
			{"1", "1x"},
			{"2", "2x"},
			{"3", "3x"},
			{"5", "5x"},
			{"8", "8x"},
		}) {
			m.autoSaveForm()
		}
		if dohnaChoiceTile(c, m.Text("qIdleTimeout"), &m.cfgForm.IdleTimeout, "2m", [][2]string{
			{"1m", "1m"},
			{"2m", "2m"},
			{"5m", "5m"},
		}) {
			m.autoSaveForm()
		}
		if dohnaChoiceTile(c, m.Text("cfgTimeout"), &m.cfgForm.Timeout, "", [][2]string{
			{"", m.Text("cfgTimeoutNone")},
			{"10m", "10m"},
			{"20m", "20m"},
			{"45m", "45m"},
		}) {
			m.autoSaveForm()
		}
	})

	// 5. 1-Click Provider Templates + Collapsible Custom Provider
	ui.Column(c).
		FillWidth().
		Padding(14, 16, 14, 16).
		Gap(10).
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawChamferSurface(p, r, 12, pal.Surface, pal.Border, dohnaYellow, accentTop, 2.5, false, false, ui.Transparent)
		}).
		Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Wrap().Gap(6).Children(func() {
				ui.Text(c, m.Text("cfgProvSec")).FontSize(12).Bold().TextColor(pal.Muted)
				ui.Spacer(c)
				for _, tpl := range providerTemplates {
					tpl := tpl
					if dohnaButtonStyled(c, "+ "+tpl.Name, variantSecondary, 8, 2.5, 10.5).Clicked() {
						exists := false
						for _, p := range m.cfgForm.Providers {
							if strings.EqualFold(p.Name, tpl.Name) {
								exists = true
								break
							}
						}
						if !exists {
							m.cfgForm.Providers = append(m.cfgForm.Providers, tpl)
							m.autoSaveForm()
						}
					}
				}
				pv := variantSecondary
				if m.customProvOpen {
					pv = variantCyan
				}
				if dohnaButtonStyled(c, m.Text("customToggle"), pv, 8, 2.5, 10.5).Clicked() {
					m.customProvOpen = !m.customProvOpen
				}
			})

			rm := -1
			for i, p := range m.cfgForm.Providers {
				ui.Row(c).FillWidth().Padding(8).Background(pal.CanvasDim).Gap(8).AlignItems(ui.Center).Children(func() {
					dohnaCodePill(c, p.Name)
					ui.Text(c, p.Protocol).FontSize(11.5).Bold().TextColor(dohnaCyan)
					ui.Text(c, p.BaseURL).FontSize(11.5).TextColor(pal.Muted).MaxLines(1).Ellipsis("...").Grow(1)
					if dohnaButtonSmall(c, m.Text("cfgDelete"), variantDanger).Clicked() {
						rm = i
					}
				})
			}
			if rm >= 0 {
				m.cfgForm.Providers = append(m.cfgForm.Providers[:rm], m.cfgForm.Providers[rm+1:]...)
				m.autoSaveForm()
			}

			if m.customProvOpen {
				ui.Row(c).FillWidth().Gap(8).Wrap().Children(func() {
					if dohnaField(c, "Name", &m.cfgForm.NewProvName, "openai").Changed() {
						m.cfgEditRev++
					}
					if dohnaField(c, "Protocol", &m.cfgForm.NewProvProto, "openai-responses").Changed() {
						m.cfgEditRev++
					}
					if dohnaField(c, "Base URL", &m.cfgForm.NewProvURL, "https://api.openai.com/v1").Changed() {
						m.cfgEditRev++
					}
					if dohnaField(c, "API Key Env", &m.cfgForm.NewProvKeyEnv, "OPENAI_API_KEY").Changed() {
						m.cfgEditRev++
					}
				})
				ui.Row(c).FillWidth().Children(func() {
					ui.Spacer(c)
					if dohnaButtonSmall(c, "+ "+m.Text("cfgAddProv"), variantPrimary).Clicked() && strings.TrimSpace(m.cfgForm.NewProvName) != "" {
						m.cfgForm.Providers = append(m.cfgForm.Providers, store.ProviderConfig{
							Name:      strings.TrimSpace(m.cfgForm.NewProvName),
							Protocol:  strings.TrimSpace(m.cfgForm.NewProvProto),
							BaseURL:   strings.TrimSpace(m.cfgForm.NewProvURL),
							APIKeyEnv: strings.TrimSpace(m.cfgForm.NewProvKeyEnv),
						})
						m.cfgForm.NewProvName = ""
						m.cfgForm.NewProvURL = ""
						m.cfgForm.NewProvKeyEnv = ""
						m.autoSaveForm()
					}
				})
			}
		})
}

func (m *Model) configSubPolling(c *ui.Context, usedHour, effHourLimit, usedDay, effDayLimit int) {
	pal := dohnaPal(c)

	ui.Row(c).
		FillWidth().
		Padding(15, 18, 15, 18).
		Gap(18).
		AlignItems(ui.Center).
		Wrap().
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawChamferSurface(p, r, 14, pal.Surface, pal.Border, dohnaLime, accentLeft, 4.5, false, true, pal.StripeA)
		}).
		Children(func() {
			autoPost := m.cfgForm.WatchAutoPost
			if dohnaSwitch(c, &autoPost, m.Text("cfgAutoPost")).Changed() {
				if autoPost {
					if action := m.prepareAutoPostConfirmation(); action != nil {
						m.Run(action)
					}
				} else {
					m.cfgForm.WatchAutoPost = false
					m.autoSaveForm()
				}
			}
			waitForChecks := m.cfgForm.WatchWaitForChecks
			if dohnaSwitch(c, &waitForChecks, m.Text("cfgWaitForChecks")).Changed() {
				m.cfgForm.WatchWaitForChecks = waitForChecks
				m.autoSaveForm()
			}
			ui.Spacer(c)
			ui.Text(c, m.Text("cfgWhoLinkHint")).FontSize(11.5).TextColor(pal.Muted)
		})

	ui.Row(c).FillWidth().Gap(14).Wrap().Children(func() {
		if dohnaChoiceTile(c, m.Text("qInterval"), &m.cfgForm.WatchInterval, m.EffectiveFallback("watch.interval", "2m"), [][2]string{
			{"1m", "1m"},
			{"2m", "2m"},
			{"5m", "5m"},
			{"15m", "15m"},
		}) {
			m.autoSaveForm()
		}
		if dohnaChoiceTile(c, m.Text("qDebounce"), &m.cfgForm.WatchDebounce, m.EffectiveFallback("watch.debounce", "3m"), [][2]string{
			{"0s", "0s"},
			{"1m", "1m"},
			{"3m", "3m"},
			{"5m", "5m"},
		}) {
			m.autoSaveForm()
		}
	})

	ui.Row(c).FillWidth().Gap(14).Wrap().Children(func() {
		if dohnaChoiceTile(c, m.Text("qMaxJobs"), &m.cfgForm.WatchMaxJobs, m.EffectiveFallback("watch.max_jobs", "1"), [][2]string{
			{"1", "1"},
			{"2", "2"},
			{"4", "4"},
			{"8", "8"},
		}) {
			m.autoSaveForm()
		}
		if dohnaChoiceTile(c, m.Text("qJobTimeout"), &m.cfgForm.WatchTimeout, m.EffectiveFallback("watch.job_timeout", "45m"), [][2]string{
			{"30m", "30m"},
			{"45m", "45m"},
			{"90m", "90m"},
		}) {
			m.autoSaveForm()
		}
	})

	ui.Row(c).FillWidth().Gap(14).Wrap().Children(func() {
		if m.quotaPillCard(c, m.Text("quotaHour"), &m.cfgForm.LimitPerHour, m.EffectiveFallback("watch.limits.per_hour", "3"), usedHour, effHourLimit, [][2]string{
			{"3", "3"},
			{"5", "5"},
			{"10", "10"},
			{"30", "30"},
		}, dohnaYellow, dohnaMagenta) {
			m.autoSaveForm()
		}
		if m.quotaPillCard(c, m.Text("quotaDay"), &m.cfgForm.LimitPerDay, m.EffectiveFallback("watch.limits.per_day", "20"), usedDay, effDayLimit, [][2]string{
			{"20", "20"},
			{"50", "50"},
			{"100", "100"},
			{"300", "300"},
		}, dohnaCyan, dohnaLime) {
			m.autoSaveForm()
		}
	})

	if keys := m.UnknownConfigKeys(); len(keys) > 0 {
		paths := make([]string, 0, len(keys))
		for _, key := range keys {
			if key.Suggestion != "" {
				paths = append(paths, key.Path+" (did you mean "+key.Suggestion+"?)")
			} else {
				paths = append(paths, key.Path)
			}
		}
		ui.Row(c).FillWidth().Padding(4, 14, 4, 14).Children(func() {
			ui.Text(c, fmt.Sprintf(m.Text("unknownKeysWarn"), strings.Join(paths, ", "))).FontSize(12).TextColor(dohnaYellow)
		})
	}

	// Collapsible Custom GitHub Labels
	ui.Column(c).
		FillWidth().
		Padding(12, 16, 12, 16).
		Gap(10).
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawChamferSurface(p, r, 10, pal.Surface, pal.Border, dohnaCyan, accentTop, 2, false, false, ui.Transparent)
		}).
		Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Children(func() {
				ui.Text(c, m.Text("cfgLabelsSec")).FontSize(12).Bold().TextColor(pal.Muted)
				ui.Spacer(c)
				lv := variantSecondary
				if m.customLabelOpen {
					lv = variantCyan
				}
				if dohnaButtonStyled(c, m.Text("customToggle"), lv, 8, 2.5, 10.5).Clicked() {
					m.customLabelOpen = !m.customLabelOpen
				}
			})
			if m.customLabelOpen {
				ui.Row(c).FillWidth().Gap(10).Wrap().Children(func() {
					if dohnaField(c, "Approved", &m.cfgForm.LabelApproved, "margo:approved").Changed() {
						m.markConfigEdited()
					}
					if dohnaField(c, "Changes", &m.cfgForm.LabelChanges, "margo:changes-requested").Changed() {
						m.markConfigEdited()
					}
					if dohnaField(c, "Decision", &m.cfgForm.LabelDecision, "margo:needs-decision").Changed() {
						m.markConfigEdited()
					}
					if dohnaField(c, "Re-Review", &m.cfgForm.LabelReReview, "margo:re-review").Changed() {
						m.markConfigEdited()
					}
					if dohnaField(c, "Reviewer", &m.cfgForm.LabelReviewer, "margo").Changed() {
						m.markConfigEdited()
					}
				})
			}
		})
}

func (m *Model) quotaPillCard(c *ui.Context, label string, value *string, defaultStr string, used, effectiveLimit int, options [][2]string, accent, barB ui.Color) bool {
	pal := dohnaPal(c)
	trimmed := strings.TrimSpace(*value)
	limitNum, _ := strconv.Atoi(trimmed)
	if limitNum <= 0 {
		if effectiveLimit > 0 {
			limitNum = effectiveLimit
		} else {
			limitNum, _ = strconv.Atoi(defaultStr)
		}
	}
	activeVal := trimmed
	if activeVal == "" {
		activeVal = fmt.Sprint(limitNum)
	}
	ratio := float32(0)
	if limitNum > 0 {
		ratio = float32(used) / float32(limitNum)
	}
	matched := false
	for _, opt := range options {
		if activeVal == opt[0] {
			matched = true
			break
		}
	}
	changed := false
	ui.Column(c).
		Grow(1).
		MinWidth(220).
		Padding(14, 16, 14, 16).
		Gap(8).
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawChamferSurface(p, r, 10, pal.Surface, pal.Border, accent, accentLeft, 3.5, false, false, ui.Transparent)
		}).
		Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Children(func() {
				ui.Text(c, label).FontSize(12).Bold().TextColor(pal.Muted)
				ui.Spacer(c)
				ui.Text(c, fmt.Sprintf("%d / %d", used, limitNum)).FontSize(11.5).Bold().TextColor(pal.Dim)
			})
			ui.Row(c).FillWidth().Wrap().Gap(6).Children(func() {
				for _, opt := range options {
					optVal, optLbl := opt[0], opt[1]
					v := variantSecondary
					if activeVal == optVal {
						v = variantMagenta
					}
					if dohnaButtonSmall(c, optLbl, v).Clicked() && *value != optVal {
						*value = optVal
						changed = true
					}
				}
				if !matched && activeVal != "" {
					dohnaButtonSmall(c, activeVal, variantMagenta)
				}
			})
			dohnaSlantMeter(c, ratio, 180, 6, accent, barB).FillWidth()
		})
	return changed
}

func (m *Model) configSubUI(c *ui.Context, cfgPath string) {
	pal := dohnaPal(c)

	ui.Row(c).FillWidth().Gap(14).Wrap().AlignItems(ui.Start).Children(func() {
		ui.Column(c).
			Grow(1).
			MinWidth(220).
			Padding(12, 14, 12, 14).
			Gap(8).
			Draw(func(p *ui.Painter, r ui.Rect) {
				drawChamferSurface(p, r, 10, pal.Surface, pal.Border, pal.BorderStrong, accentTop, 2, false, false, ui.Transparent)
			}).
			Children(func() {
				ui.Text(c, m.Text("cfgThemeMode")).FontSize(12).Bold().TextColor(pal.Muted)
				dohnaSegmented(c, &m.themeMode, []string{
					m.Text("themeSystem"),
					m.Text("themeLight"),
					m.Text("themeDark"),
				}, "cfg-theme")
			})

		ui.Column(c).
			Grow(1).
			MinWidth(220).
			Padding(12, 14, 12, 14).
			Gap(8).
			Draw(func(p *ui.Painter, r ui.Rect) {
				drawChamferSurface(p, r, 10, pal.Surface, pal.Border, pal.BorderStrong, accentTop, 2, false, false, ui.Transparent)
			}).
			Children(func() {
				ui.Text(c, m.Text("cfgLanguage")).FontSize(12).Bold().TextColor(pal.Muted)
				prev := m.cfgForm.LangIdx
				dohnaSegmented(c, &m.cfgForm.LangIdx, []string{"简体中文", "日本語", "English"}, "cfg-lang")
				if m.cfgForm.LangIdx != prev {
					m.autoSaveForm()
				}
			})
	})

	ui.Row(c).FillWidth().Gap(14).Wrap().Children(func() {
		if dohnaChoiceTile(c, m.Text("qKeepDays"), &m.cfgForm.LogsKeepDays, "14", [][2]string{
			{"7", "7d"},
			{"14", "14d"},
			{"30", "30d"},
			{"90", "90d"},
		}) {
			m.autoSaveForm()
		}
		if cfgPath != "" {
			ui.Column(c).
				Grow(1).
				MinWidth(240).
				Padding(12, 16, 12, 16).
				Gap(6).
				Draw(func(p *ui.Painter, r ui.Rect) {
					drawChamferSurface(p, r, 10, pal.Surface, pal.Border, dohnaYellow, accentLeft, 3.5, false, false, ui.Transparent)
				}).
				Children(func() {
					ui.Text(c, m.Text("cfgPath")).FontSize(12).Bold().TextColor(pal.Muted)
					ui.Text(c, cfgPath).FontSize(13).Bold().TextColor(pal.Text).MaxLines(2).Ellipsis("...")
				})
		}
	})
}
