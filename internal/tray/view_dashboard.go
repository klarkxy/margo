package tray

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/perf"
	"github.com/klarkxy/margo/internal/state"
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

func (m *Model) navBar(c *ui.Context, groups []RepoGroup, access []gh.RepoAccess) {
	pal := dohnaPal(c)
	wbBadge := len(attentionItems(groups, access))

	items := []struct {
		label string
		badge int
	}{
		{m.Text("navWorkbench"), wbBadge},
		{m.Text("wbModeJobs"), 0},
		{m.Text("navRepos"), 0},
		{m.Text("subModel"), 0},
		{m.Text("navTelemetry"), 0},
		{m.Text("navConfig"), 0},
	}

	original := m.destination()
	activePage := original
	tabs := ui.TabsBase(c, &activePage, len(items))
	width, _ := c.Size()
	padding, gap := float32(16), float32(10)
	if width < 960 {
		padding, gap = 8, 6
	}
	tabs.List.Wrap().
		FillWidth().
		Background(pal.Canvas).
		BorderWidth(0, 0, 1, 0).
		BorderColor(pal.Border).
		PaddingX(padding).
		PaddingY(9).
		Gap(gap).
		AlignItems(ui.Center).
		Shrink(0).
		Children(func() {
			for i, it := range items {
				active := activePage == i
				tab := tabs.Tab(i).
					PaddingX(padding).
					PaddingY(7).
					Gap(7).
					AlignItems(ui.Center).
					Cursor(ui.CursorPointer)
				hovered := tab.Hovered()

				bg := pal.CanvasDim
				fg := pal.Muted
				bCol := pal.Border
				shadowCol := ui.Transparent
				var sx, sy float32
				if active {
					bg = dohnaMagenta
					fg = dohnaPureWhite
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
			if activePage == navReviews && !m.enqueueAdvOpen {
				ui.Spacer(c)
				if dohnaButton(c, m.Text("customLinkToggle"), variantCyan).Clicked() {
					m.mu.Lock()
					m.notification = nil
					m.mu.Unlock()
					m.setManualReviewOpen(true)
				}
			}
		})
	if activePage != original {
		m.navigate(activePage)
	}
}

type queueEntry struct {
	pr      *engine.PRView
	attempt *engine.AttemptView
}

func queueEntries(attempts []engine.AttemptView, prs []engine.PRView) []queueEntry {
	out := make([]queueEntry, 0, len(attempts)+len(prs))
	for i := range prs {
		if prQueuedOrRetrying(prs[i]) {
			out = append(out, queueEntry{pr: &prs[i]})
		}
	}
	for i := range attempts {
		out = append(out, queueEntry{attempt: &attempts[i]})
	}
	return out
}

func matchesQueueFilter(entry queueEntry, filter int, resolved map[string]bool) bool {
	if entry.pr != nil {
		return filter == 0 || filter == 2
	}
	if entry.attempt == nil {
		return false
	}
	attempt := *entry.attempt
	switch filter {
	case 1:
		return attemptRunning(attempt)
	case 2:
		return false
	case 3:
		return attemptError(attempt) || (publishFailed(attempt) && !resolved[attempt.DraftID])
	case 4:
		return attemptDone(attempt)
	default:
		return true
	}
}

func (m *Model) queuePRCard(c *ui.Context, view engine.PRView, canInspect bool) {
	pal := dohnaPal(c)
	accent := dohnaMagenta
	statusBg, statusFg := dohnaMagenta, dohnaPureWhite
	key := view.Key.String()
	var detail string
	if prRetrying(view) && !view.At.IsZero() {
		detail = fmt.Sprintf(m.Text("qNotBefore"), view.At.Local().Format(time.DateTime))
	}

	ui.Column(c).
		Key("qpr:"+key).
		FillWidth().
		Padding(10, 12, 10, 12).
		Gap(6).
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawChamferSurface(p, r, 8, pal.Surface, pal.Border, accent, accentLeft, 3.5, false, false, ui.Transparent)
		}).
		Children(func() {
			ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Wrap().Children(func() {
				dohnaSticker(c, m.Text("queued"), statusBg, statusFg, 0)
				dohnaCodePill(c, key)
				if view.Title != "" {
					ui.Text(c, view.Title).FontSize(11.5).Bold().TextColor(pal.Text).Shrink(1).MinWidth(0).MaxLines(1).Ellipsis("...")
				}
				ui.Spacer(c)
				if canInspect {
					if dohnaButtonSmall(c, m.Text("qInspectPR"), variantSecondary).Clicked() {
						m.JumpToPR(view.Key.FullName(), view.Key.Number)
					}
				}
				if prCanCancel(view) {
					if dohnaButtonSmall(c, m.Text("cancel"), variantDanger).Clicked() {
						m.Run(func(ctx context.Context) error { return m.Cancel(ctx, view.Key.FullName(), view.Key.Number) })
					}
				}
			})
			if detail != "" {
				ui.Text(c, detail).FontSize(11.5).TextColor(pal.Muted)
			}
		})
}

func (m *Model) queueAttemptCard(c *ui.Context, attempt engine.AttemptView, canInspect, canRetry bool) {
	m.queueAttempt(c, attempt, "", canInspect, canRetry)
}

func (m *Model) queueAttempt(c *ui.Context, attempt engine.AttemptView, title string, canInspect, canRetry bool) {
	pal := dohnaPal(c)
	now := time.Now()
	detail := queueAttemptDetail(m, attempt, now, true, false)
	accent, statusBg, statusFg := attemptColors(pal, attempt)
	repo, number := attemptPRParts(attempt)

	var durText string
	if !attempt.StartedAt.IsZero() {
		if attempt.FinishedAt.After(attempt.StartedAt) {
			durText = formatDurationSec(attempt.FinishedAt.Sub(attempt.StartedAt).Seconds())
		} else if attemptRunning(attempt) {
			durText = formatDurationSec(now.Sub(attempt.StartedAt).Seconds())
		}
	}

	ui.Column(c).
		Key("qattempt:"+attempt.ID).
		FillWidth().
		Padding(10, 12, 10, 12).
		Gap(6).
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawChamferSurface(p, r, 8, pal.Surface, pal.Border, accent, accentLeft, 3.5, false, false, ui.Transparent)
		}).
		Children(func() {
			ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Wrap().Children(func() {
				dohnaSticker(c, attemptStatusText(m, attempt), statusBg, statusFg, 0).Tooltip(attempt.ID)
				if repo != "" {
					dohnaCodePill(c, fmt.Sprintf("%s#%d", repo, number))
				}
				if title != "" {
					ui.Text(c, title).FontSize(13).Bold().TextColor(pal.Text).Shrink(1).MinWidth(0).MaxLines(1).Ellipsis("...")
				}
				ui.Spacer(c)
				if !attempt.StartedAt.IsZero() {
					ui.Text(c, attempt.StartedAt.Local().Format("01-02 15:04")).FontSize(11.5).TextColor(pal.Muted)
				}
				if durText != "" {
					ui.Text(c, durText).FontSize(11).Bold().TextColor(pal.Dim).NoWrap()
				}
				if canInspect && repo != "" {
					if dohnaButtonSmall(c, m.Text("qInspectPR"), variantSecondary).Clicked() {
						m.JumpToPR(repo, number)
					}
				}
				if repo != "" && attemptRunning(attempt) {
					if dohnaButtonSmall(c, m.Text("cancel"), variantDanger).Clicked() {
						m.Run(func(ctx context.Context) error { return m.Cancel(ctx, repo, number) })
					}
				}
				if repo != "" && canRetry {
					if dohnaButtonSmall(c, m.Text("retry"), variantPrimary).Clicked() {
						m.runRetry(repo, number, attempt.ID)
					}
					if dohnaButtonSmall(c, m.Text("rerunCurrentConfig"), variantSecondary).Clicked() {
						m.Run(func(ctx context.Context) error { return m.Enqueue(ctx, repo, number, "") })
					}
				}
			})
			if detail != "" {
				ui.Text(c, detail).FontSize(11.5).TextColor(pal.Muted)
			}
			if attemptError(attempt) {
				ex := explainAttemptError(attempt)
				ui.Text(c, m.Text(ex.key)).FontSize(11.5).Bold().TextColor(dohnaCoral).MaxLines(2).Ellipsis("...")
				if attempt.Error != "" {
					ui.Text(c, firstLine(attempt.Error)).FontSize(10.5).TextColor(pal.Muted).MaxLines(1).Ellipsis("...")
				}
			}
			m.attemptPublication(c, attempt)
		})
}

func (m *Model) cfgField(c *ui.Context, key, label string, value *string, placeholder string, commit func()) ui.Element {
	if commit == nil {
		commit = func() {}
	}
	if m.cfgActiveFields == nil {
		m.cfgActiveFields = map[string]*cfgFieldEdit{}
	}
	field := dohnaField(c, label, value, placeholder).OnSubmit(func() {
		if entry := m.cfgActiveFields[key]; entry != nil {
			entry.start = *value
			entry.dirtyBefore = true
		}
		commit()
	})
	changed := field.Changed()
	focused := field.Focused()
	entry := m.cfgActiveFields[key]
	if focused {
		if entry == nil {
			entry = &cfgFieldEdit{key: key, start: *value, dirtyBefore: m.cfgDirty}
			m.cfgActiveFields[key] = entry
		}
		entry.value = value
		entry.commit = commit
		entry.seen = true
	}
	if changed {
		m.markConfigEdited()
		if entry != nil {
			entry.lastEditRev = m.cfgEditRev
		}
	}
	if !focused && entry != nil {
		delete(m.cfgActiveFields, key)
		m.finishCfgFieldEdit(entry, *value)
	}
	return field
}

func (m *Model) hasConfigSaveActions(dirty bool, savedMsg string) bool {
	return m.configSaveInFlight() || dirty || savedMsg != "" || m.canRepairConfigForm()
}

func (m *Model) configActionBarSlot(c *ui.Context, ready, dirty, canSave bool, savedMsg string) {
	if ready && m.hasConfigSaveActions(dirty, savedMsg) {
		dohnaPageBar(c, nil, func() {
			m.renderConfigSaveActions(c, dirty, canSave, savedMsg)
		})
		return
	}
	ui.Row(c).FillWidth().Height(0).Shrink(0)
}

func (m *Model) hasConfigFieldError(key string) bool {
	var err *configFieldError
	return errors.As(m.configApplyError(), &err) && err.field == key
}

func (m *Model) configFieldError(c *ui.Context, key string) {
	var err *configFieldError
	if errors.As(m.configApplyError(), &err) && err.field == key {
		ui.Text(c, err.Error()).FontSize(11).TextColor(dohnaCoral).MaxLines(3)
	}
}

func (m *Model) renderConfigSaveActions(c *ui.Context, dirty, canSave bool, savedMsg string) {
	saving := m.configSaveInFlight()
	repair := m.canRepairConfigForm()
	incompleteRepo := m.hasMissingWatchedRepoPath()
	err := m.configApplyError()
	switch {
	case saving:
		dohnaSticker(c, m.Text("cfgApplying"), dohnaMagenta, dohnaPureWhite, -1.5)
	case err != nil:
		dohnaSticker(c, fmt.Sprintf(m.Text("cfgApplyFailed"), firstLine(err.Error())), dohnaMagenta, dohnaPureWhite, -1.5)
	case dirty && incompleteRepo:
		dohnaSticker(c, fmt.Sprintf(m.Text("cfgUnsaved"), m.Text("cfgRepoPathNeeded")), dohnaMagenta, dohnaPureWhite, -1.5)
	case dirty:
		dohnaSticker(c, m.Text("cfgPendingChanges"), dohnaMagenta, dohnaPureWhite, -1.5)
	case savedMsg != "":
		dohnaSticker(c, savedMsg, dohnaLime, dohnaInk, -1.5)
	}
	if repair || dirty {
		label := m.Text("cfgApplyChanges")
		if repair {
			label = m.Text("cfgSaveRepair")
		}
		if dohnaButton(c, label, variantPrimary).Disabled(!canSave || saving || incompleteRepo).Clicked() {
			m.saveForm()
		}
	}

	if dirty {
		discardBtn := dohnaButton(c, m.Text("cfgDiscardReload"), variantSecondary)
		if discardBtn.Pressed() {
			m.cfgDiscardPressed = true
		}
		if discardBtn.Disabled(saving).Clicked() {
			if action := m.requestConfigReload(); action != nil {
				m.Run(action)
			}
		}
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

func discoveredUnwatchedRepos(configured []store.RepoConfig, prs []engine.PRView) []string {
	existing := map[string]bool{}
	for _, r := range configured {
		if r.Name != "" {
			existing[strings.ToLower(strings.TrimSpace(r.Name))] = true
		}
	}
	seen := map[string]bool{}
	var out []string
	for _, view := range prs {
		repo := view.Key.FullName()
		k := strings.ToLower(strings.TrimSpace(repo))
		if k != "" && k != "/" && !existing[k] && !seen[k] {
			seen[k] = true
			out = append(out, repo)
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
	return heading
}

func repoAccessActionable(status gh.RepoAccess) bool {
	noAccessOrPending := func(access gh.AccessState) bool {
		return access == gh.AccessNoAccess || access == gh.AccessPending
	}
	return status.Blocked || noAccessOrPending(status.ReadPulls) || noAccessOrPending(status.WriteReview)
}

func (m *Model) repoAccessPanel(c *ui.Context, statuses []gh.RepoAccess) {
	var actionable []gh.RepoAccess
	for _, status := range statuses {
		if repoAccessActionable(status) {
			actionable = append(actionable, status)
		}
	}
	if len(actionable) == 0 {
		return
	}
	pal := dohnaPal(c)
	ui.Column(c).FillWidth().Gap(8).Children(func() {
		ui.Text(c, m.Text("repoAccessTitle")).Bold().TextColor(pal.Text)
		for _, status := range actionable {
			ui.Column(c).Key("repo-access:"+status.Repo).FillWidth().Padding(10, 12, 10, 12).Gap(4).Background(pal.Surface).Children(func() {
				ui.Text(c, repoAccessHeading(status)).Bold().TextColor(pal.Text).Tooltip(status.CheckedAt.Local().Format(time.DateTime))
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
		savedMsg = m.Text("cfgApplied")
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

	showActionBar := ready && m.hasConfigSaveActions(dirty, savedMsg)
	pageGap := float32(16)
	pageTopPad := float32(16)
	if !showActionBar {
		pageTopPad = 4
	}
	ui.Scroll(c).Key(fmt.Sprintf("repos:%d", m.repoTab)).Fill().Grow(1).Background(pal.Canvas).Children(func() {
		ui.Column(c).Key("page:repos").Padding(pageTopPad, 24, 28, 24).Gap(pageGap).Transition(dohnaPanelTransition).Children(func() {
			m.configActionBarSlot(c, ready, dirty, canSave, savedMsg)

			if m.repoTab == reposList {
				m.repoAccessPanel(c, status.RepoAccess)
			}
			if !ready || freshness.err != nil {
				m.renderConfigLoadState(c, freshness, path, ready)
			}
			if !ready {
				return
			}

			ui.Column(c).Key("repos:body").FillWidth().Gap(16).IgnoreInput(!canSave).AccessDisabled(!canSave).Children(func() {
				switch m.repoTab {
				case reposScope:
					m.repoWatchScope(c, pal, roleLabelMap)
				case reposRoutes:
					m.configRoutesSection(c, pal)
				default:
					m.addRepository(c, pal)
					m.repositoryList(c, pal, effectiveRepoRows(m.cfgForm, pulls))
				}
			})
		})
	})
}

func (m *Model) addRepository(c *ui.Context, pal dohnaPalette) {
	ui.Column(c).
		FillWidth().
		Padding(14, 16, 14, 16).
		Gap(10).
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawChamferSurface(p, r, 12, pal.Surface, pal.Border, dohnaYellow, accentTop, 3, false, true, pal.StripeB)
		}).
		Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Children(func() {
				ui.Text(c, m.Text("manualAddToggle")).FontSize(12).Bold().TextColor(pal.Muted)
				ui.Spacer(c)
				toggleLabel := "+"
				mv := variantSecondary
				if m.manualRepoOpen {
					toggleLabel = "-"
					mv = variantCyan
				}
				if dohnaButtonStyled(c, toggleLabel, mv, 8, 2.5, 10.5).Clicked() {
					m.manualRepoOpen = !m.manualRepoOpen
				}
			})
			if m.manualRepoOpen {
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
								m.clearRepoQuery()
								m.stageConfigEdit()
							} else {
								_ = m.record(fmt.Errorf("watched repo requires owner/repo and local path"))
							}
						}
					})
				})
			}
		})

}

func (m *Model) repoWatchScope(c *ui.Context, pal dohnaPalette, roleLabelMap map[string]string) {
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
					m.stageConfigEdit()
				}
			})

			ui.Box(c).FillWidth().Height(1).Background(pal.Border)

			ui.Column(c).FillWidth().Gap(5).Children(func() {
				m.cfgField(c, "watch.owners", m.Text("cfgOwners"), &m.cfgForm.WatchOwners, "org-or-user", nil)
				ui.Text(c, m.Text("cfgOwnersHint")).FontSize(10.5).TextColor(pal.Muted).MaxLines(3)
			})

			ui.Box(c).FillWidth().Height(1).Background(pal.Border)

			showAdvRules := m.advRepoRulesOpen || len(m.cfgForm.People) > 0 || watchAuthorsCustomized(m.cfgForm.WatchAuthors)
			ui.Column(c).FillWidth().Gap(4).Children(func() {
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
				ui.Text(c, m.Text("advRulesHint")).FontSize(10.5).TextColor(pal.Muted).MaxLines(2)
			})

			if showAdvRules {
				ui.Column(c).FillWidth().Gap(10).Children(func() {
					ui.Column(c).FillWidth().Gap(7).Children(func() {
						ui.Text(c, m.Text("cfgAuthors")).FontSize(11.5).Bold().TextColor(pal.Muted)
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
									m.stageConfigEdit()
								}
							}
						})
					})
					ui.Box(c).FillWidth().Height(1).Background(pal.Border)
					m.configPeopleSection(c, pal)
				})
			}
		})

}

func (m *Model) repositoryList(c *ui.Context, pal dohnaPalette, rows []repoRow) {
	empty := len(rows) == 0 && m.repoQuery == ""
	if !empty {
		before := m.repoQuery
		m.searchBox(c, &m.repoQuery, "searchRepos")
		if before != m.repoQuery {
			m.repoShortcutQuery = false
		}
		rows = filterRepoRows(rows, m.repoQuery)
	}
	watchedCount := 0
	for _, row := range rows {
		if row.Watched {
			watchedCount++
		}
	}
	dohnaSectionHeader(c, fmt.Sprintf(m.Text("repoListCount"), len(rows), watchedCount), m.Text("cfgReposSec"), true)
	if empty {
		m.sidebarEmpty(c, m.Text("emptyRepos"))
		return
	}
	if len(rows) == 0 {
		m.sidebarEmpty(c, m.Text("noMatches"))
		if m.repoQuery != "" && dohnaButtonSmall(c, m.Text("clearFilters"), variantCyan).Clicked() {
			m.clearRepoQuery()
		}
		return
	}
	removeIdx := -1
	for _, row := range rows {
		row := row
		repoKey := strings.ToLower(strings.TrimSpace(row.Name))
		leftBar := pal.Dim
		switch {
		case row.Status == repoRowExcluded:
			leftBar = dohnaCoral
		case row.Watched:
			leftBar = dohnaLime
		}
		statusKey := "repoStatusNotMatched"
		switch row.Status {
		case repoRowWatchedAlways:
			statusKey = "repoStatusAlways"
		case repoRowWatchedByOwner:
			statusKey = "repoStatusOwner"
		case repoRowExcluded:
			statusKey = "repoStatusExcluded"
		}
		statusText := m.Text(statusKey)
		if row.Status == repoRowWatchedByOwner {
			statusText = fmt.Sprintf(statusText, row.Owner)
		}

		var repo *store.RepoConfig
		if row.Index >= 0 && row.Index < len(m.cfgForm.Repos) {
			repo = &m.cfgForm.Repos[row.Index]
		}
		ui.Column(c).Key("repo-card:"+repoKey).
			FillWidth().Padding(14, 16, 14, 16).Gap(10).
			Draw(func(p *ui.Painter, r ui.Rect) {
				drawChamferSurface(p, r, 12, pal.Surface, pal.Border, leftBar, accentLeft, 4, false, false, ui.Transparent)
			}).
			Children(func() {
				ui.Row(c).FillWidth().Gap(10).AlignItems(ui.Center).Wrap().Children(func() {
					ui.Column(c).Grow(1).Gap(2).Children(func() {
						ui.Text(c, row.Name).FontSize(17).Bold().TextColor(pal.Text)
						ui.Text(c, statusText).FontSize(11).TextColor(pal.Muted)
						if repo != nil && repo.Path != "" {
							ui.Text(c, repo.Path).FontSize(11.5).TextColor(pal.Muted)
						}
					})
					modeIdx := 0
					switch row.Mode {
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
					}, "repo-watch-mode:"+row.Name)
					if modeIdx != prevModeIdx {
						repo = m.ensureRepoConfig(row)
						m.applyRepoWatchMode(repo, modeIdx)
					}
					if row.Index >= 0 && dohnaButtonSmall(c, m.Text("repoRemoveSettings"), variantDanger).Clicked() {
						delete(m.editingRepoPaths, repoKey)
						delete(m.cfgActiveFields, "repo.path."+repoKey)
						removeIdx = row.Index
					}
				})

				if repo != nil && repo.EffectiveWatchMode() == store.RepoWatchInclude && (strings.TrimSpace(repo.Path) == "" || m.editingRepoPaths[repoKey]) {
					repoName := row.Name
					ui.Row(c).FillWidth().Gap(8).AlignItems(ui.End).Children(func() {
						pathField := m.cfgField(c, "repo.path."+repoKey, "", &repo.Path, m.Text("cfgRepoPath"), func() {
							m.finishRepoPathEditByName(repoName)
						})
						if pathField.Changed() {
							if m.editingRepoPaths == nil {
								m.editingRepoPaths = map[string]bool{}
							}
							m.editingRepoPaths[repoKey] = true
						}
					})
					if m.cfgForm.repoNeedsPath(*repo) {
						ui.Text(c, m.Text("cfgRepoPathNeeded")).FontSize(11).TextColor(dohnaCoral).MaxLines(2)
					}
				}

				ui.Row(c).FillWidth().AlignItems(ui.Center).Wrap().Gap(6).Children(func() {
					ui.Text(c, m.Text("repoModelLabel")).FontSize(11.5).Bold().TextColor(pal.Muted)
					currentModel := ""
					if repo != nil {
						currentModel = strings.TrimSpace(repo.Model)
					}
					if dohnaButtonStyled(c, m.Text("followDefault"), map[bool]dohnaVariant{true: variantCyan, false: variantSecondary}[currentModel == ""], 9, 3, 11).Clicked() && repo != nil && currentModel != "" {
						repo.Model = ""
						m.stageConfigEdit()
					}
					label := currentModel
					pickerKey := "repo:" + row.Name
					if dohnaButtonStyled(c, m.Text("modelChange"), variantSecondary, 9, 3, 11).Clicked() {
						m.modelPickerOpen[pickerKey] = !m.modelPickerOpen[pickerKey]
					}
					if label != "" {
						ui.Text(c, label).FontSize(10.5).TextColor(pal.Muted).MaxLines(1).Ellipsis("...")
					}
					if m.modelPickerOpen[pickerKey] {
						m.modelPicker(c, pickerKey, currentModel, true, func(next string) {
							target := m.ensureRepoConfig(row)
							if row.Index < 0 {
								target.SetWatchMode(store.RepoWatchInherit)
							}
							target.Model = next
							m.stageConfigEdit()
						})
					}
				})
			})
	}
	if removeIdx >= 0 {
		m.cfgForm.Repos = append(m.cfgForm.Repos[:removeIdx], m.cfgForm.Repos[removeIdx+1:]...)
		m.stageConfigEdit()
	}
}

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
	return "", false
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
	inTok := metrics.Usage.UncachedInput + metrics.Usage.CacheRead + metrics.Usage.CacheWrite
	inOut := fmt.Sprintf("%s %s · %s %s", m.Text("uIn"), formatTokens(inTok), m.Text("uOut"), formatTokens(metrics.Usage.Output))
	if metrics.UsageJobs == 0 {
		if metrics.MissingUsageJobs > 0 {
			return "--", fmt.Sprintf(m.Text("uUsageMissOnly"), metrics.MissingUsageJobs)
		}
		if hasLegacyUsage(metrics.Usage) {
			return formatTokens(metrics.Usage.Total()), inOut
		}
		return "--", m.Text("uNoUsage")
	}
	return formatTokens(metrics.Usage.Total()), inOut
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
	sub := fmt.Sprintf("%d/%d", metrics.DoneJobs, finished)
	if metrics.ErrorJobs > 0 {
		sub += " · " + fmt.Sprintf("%s %d", m.Text("uFailed"), metrics.ErrorJobs)
	}
	return val, sub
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

type perfBucket struct {
	start       time.Time
	sysPeak     float64
	margoPeak   float64
	workers     int
	workerLimit int
	jobs        int
	samples     int
}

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

func perfSysCPUAvg(p state.Perf) float64 {
	if p.Samples == 0 {
		return 0
	}
	return p.SysCPUSum / float64(p.Samples)
}

func perfSubprocCPUSec(p state.Perf) float64 { return float64(p.SubprocCPUMs) / 1000 }

func perfToolSec(p state.Perf) float64 { return float64(p.ToolMs) / 1000 }

func attemptPerfTooltipLine(p state.Perf) string {
	line := fmt.Sprintf("CPU: subproc %.1fs (%d, peak %d) · tools %.1fs (%d)",
		perfSubprocCPUSec(p), p.Subprocs, p.PeakSubprocs, perfToolSec(p), p.ToolCalls)
	if p.Samples > 0 {
		line += fmt.Sprintf(" · sys avg %.0f%% peak %.0f%% · margo peak %.0f%%", perfSysCPUAvg(p), p.SysCPUPeak, p.MargoCPUPeak)
	}
	return line
}

func attemptPerfTooltip(p state.Perf) string {
	tip := fmt.Sprintf("Subprocess CPU: %.1fs (%d started, peak %d)\nTool time: %.1fs (%d calls)",
		perfSubprocCPUSec(p), p.Subprocs, p.PeakSubprocs, perfToolSec(p), p.ToolCalls)
	if p.Samples > 0 {
		tip += fmt.Sprintf("\nSystem CPU: avg %.0f%%, peak %.0f%% · margo peak %.0f%%", perfSysCPUAvg(p), p.SysCPUPeak, p.MargoCPUPeak)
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
					local := b.start.Local()
					if local.Minute()%15 == 0 {
						label = local.Format("15:04")
					}
					tooltip := fmt.Sprintf("%s · %s %s · margo %s · %s %d/%d · %s %d",
						local.Format("15:04"),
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

func doctorProbeFailed(dr store.DoctorResult) bool {
	return !dr.SystemOK || !dr.ToolsOK || !dr.CacheOK || strings.TrimSpace(dr.Error) != ""
}

func (m *Model) telemetryDoctorPanel(c *ui.Context, pal dohnaPalette, metrics api.Metrics) {
	failed := 0
	for _, dr := range metrics.Doctor {
		if doctorProbeFailed(dr) {
			failed++
		}
	}
	hasErr := failed > 0 || strings.TrimSpace(metrics.DoctorError) != ""
	accent, summaryColor := dohnaLime, pal.Muted
	if hasErr {
		accent, summaryColor = dohnaCoral, dohnaCoral
	}
	summary := fmt.Sprintf(m.Text("ovDoctorCount"), len(metrics.Doctor))
	if failed > 0 {
		summary = fmt.Sprintf(m.Text("ovDoctorSummary"), len(metrics.Doctor), failed)
	}

	ui.Column(c).
		FillWidth().
		Padding(14, 18, 14, 18).
		Gap(10).
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawChamferSurface(p, r, 14, pal.Surface, pal.Border, accent, accentTop, 3.5, false, true, pal.StripeA)
		}).
		Children(func() {
			if len(metrics.Doctor) == 0 {
				ui.Text(c, m.Text("ovDoctorHealth")).FontSize(14).Bold().TextColor(pal.Text)
				if strings.TrimSpace(metrics.DoctorError) != "" {
					ui.Text(c, firstLine(llm.SanitizeErrorText(metrics.DoctorError))).FontSize(12).Bold().TextColor(dohnaCoral)
				} else {
					ui.Text(c, m.Text("ovNoDoctor")).FontSize(12.5).Bold().TextColor(pal.Dim)
				}
				return
			}

			cp := ui.CollapsibleBase(c, &m.doctorOpen)
			cp.Trigger.
				FillWidth().
				AlignItems(ui.Center).
				Gap(8).
				PaddingX(8).
				PaddingY(4).
				Background(pal.InputBg).
				Border(1, pal.Border).
				Cursor(ui.CursorPointer).
				Children(func() {
					dohnaChevron(c, 90*cp.Progress())
					ui.Text(c, m.Text("ovDoctorHealth")).FontSize(14).Bold().TextColor(pal.Text)
					ui.Spacer(c)
					ui.Text(c, summary).FontSize(11.5).Bold().TextColor(summaryColor)
				})

			if strings.TrimSpace(metrics.DoctorError) != "" {
				ui.Text(c, firstLine(llm.SanitizeErrorText(metrics.DoctorError))).FontSize(12).Bold().TextColor(dohnaCoral)
			}

			cp.Panel(func() {
				ui.Row(c).FillWidth().Wrap().Gap(8).Padding(8, 0, 0, 0).Children(func() {
					for _, dr := range metrics.Doctor {
						proto, checkedAt, errSummary := m.doctorRowMeta(dr)
						card := ui.Column(c).
							Grow(1).
							MinWidth(260).
							Padding(10).
							Background(pal.CanvasDim).
							Border(1, pal.Border).
							Gap(6)
						if !dr.CheckedAt.IsZero() {
							card.Tooltip(checkedAt)
						}
						card.Children(func() {
							ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
								ui.Text(c, dr.Model).FontSize(12.5).Bold().TextColor(pal.Text).Grow(1).MinWidth(0).MaxLines(1).Ellipsis("...")
								ui.Text(c, dr.Provider).FontSize(10.5).Bold().TextColor(pal.Muted)
							})
							ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Wrap().Children(func() {
								dohnaCodePill(c, proto)
								doctorPill(c, "SYS", dr.SystemOK)
								doctorPill(c, "TOOLS", dr.ToolsOK)
								doctorPill(c, "CACHE", dr.CacheOK)
							})
							if errSummary != "" {
								ui.Text(c, errSummary).FontSize(11).TextColor(dohnaCoral).MaxLines(2).Ellipsis("...")
							}
						})
					}
				})
			})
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

	ui.Scroll(c).Key(fmt.Sprintf("telemetry:%d", m.telemetryTab)).Fill().Grow(1).Background(pal.Canvas).Children(func() {
		ui.Column(c).Key("page:telemetry").Padding(20, 24, 28, 24).Gap(18).Transition(dohnaPanelTransition).Children(func() {
			if freshLine != "" || usageGapLine != "" {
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
						if freshLine != "" {
							ui.Text(c, freshLine).FontSize(11.5).Bold().TextColor(bannerColor).MaxLines(2).Ellipsis("...")
						}
						if usageGapLine != "" {
							ui.Text(c, usageGapLine).FontSize(11).Bold().TextColor(dohnaYellow).MaxLines(2).Ellipsis("...")
						}
					})
			}

			switch m.telemetryTab {
			case telemetryResources:
				m.telemetryLocalResources(c, pal)
				return
			case telemetryProbes:
				m.telemetryDoctorPanel(c, pal, metrics)
				if dohnaButtonSmall(c, m.Text("subModel"), variantCyan).AlignSelf(ui.Start).Clicked() {
					m.JumpToModelSettings()
				}
				return
			}

			ui.Row(c).FillWidth().Gap(14).Wrap().Children(func() {
				dohnaKPICard(c, m.Text("uTotalTokens"), tokVal, tokSub, dohnaMagenta, nil)
				dohnaKPICard(c, m.Text("uCacheRate"), cacheVal, cacheSub, dohnaCyan, nil)
				dohnaKPICard(c, m.Text("uAvgSpeed"), speedVal, speedSub, dohnaYellow, nil)
				dohnaKPICard(c, m.Text("uSuccessRate"), successVal, successSub, dohnaLime, nil)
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
			} else {
				if len(metrics.Recent) > 0 {
					var tokBars, durBars, cpuBars []dohnaBarItem
					for i := len(metrics.Recent) - 1; i >= 0; i-- {
						rm := metrics.Recent[i]
						tokColor := dohnaMagenta
						if rm.Status == "error" {
							tokColor = dohnaCoral
						}
						hasRunUsage := rm.HasUsage || hasLegacyUsage(rm.Usage) || rm.OutputTokSec > 0
						tokTooltip := fmt.Sprintf("%s#%d (%s)\nTokens: -- (%s)", rm.Repo, rm.Number, rm.Model, m.Text("uUsageMiss"))
						if hasRunUsage {
							tokTooltip = fmt.Sprintf("%s#%d (%s)\nTokens: %s | Cache: %s", rm.Repo, rm.Number, rm.Model, formatTokens(rm.Usage.Total()), formatPercent(rm.CacheHitRate))
						}
						if rm.Perf != nil {
							tokTooltip += fmt.Sprintf("\n%s", attemptPerfTooltipLine(*rm.Perf))
						}
						tokBars = append(tokBars, dohnaBarItem{Key: fmt.Sprintf("tok:%s", rm.AttemptID), Value: float64(rm.Usage.Total()), Tooltip: tokTooltip, Color: tokColor})
						cpuTooltip := fmt.Sprintf("%s#%d\n%s", rm.Repo, rm.Number, m.Text("uPerfMiss"))
						var cpuVal float64
						if rm.Perf != nil {
							cpuVal = perfSubprocCPUSec(*rm.Perf)
							cpuTooltip = fmt.Sprintf("%s#%d\n%s", rm.Repo, rm.Number, attemptPerfTooltip(*rm.Perf))
						}
						cpuBars = append(cpuBars, dohnaBarItem{Key: fmt.Sprintf("cpu:%s", rm.AttemptID), Value: cpuVal, Tooltip: cpuTooltip, Color: dohnaYellow})
						durTooltip := fmt.Sprintf("%s#%d\nDuration: %s | E2E: --", rm.Repo, rm.Number, formatDurationSec(rm.DurationSec))
						if hasRunUsage && rm.OutputTokSec > 0 {
							durTooltip = fmt.Sprintf("%s#%d\nDuration: %s | E2E: %.1f tok/s", rm.Repo, rm.Number, formatDurationSec(rm.DurationSec), rm.OutputTokSec)
						}
						durBars = append(durBars, dohnaBarItem{Key: fmt.Sprintf("dur:%s", rm.AttemptID), Value: rm.DurationSec, Tooltip: durTooltip, Color: dohnaCyan})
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
								ui.Row(c).FillWidth().Wrap().Padding(8).Background(pal.CanvasDim).Gap(8).AlignItems(ui.Center).Children(func() {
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
								ui.Row(c).FillWidth().Wrap().Padding(8).Background(pal.CanvasDim).Gap(8).AlignItems(ui.Center).Children(func() {
									if dohnaButtonSmall(c, rm.Repo, variantSecondary).Tooltip(m.Text("navRepos")).Clicked() {
										m.openRepoList(rm.Repo)
									}
									ui.Text(c, fmt.Sprintf("%d %s", rm.Runs, m.Text("uRuns"))).FontSize(11).Bold().TextColor(pal.Dim)
									ui.Spacer(c)
									ui.Text(c, telemetryRepoUsage(rm)).FontSize(12).Bold().TextColor(pal.Text)
									ui.Text(c, formatDurationSec(rm.AvgDuration)).FontSize(11).Bold().TextColor(pal.Muted)
								})
							}
						})
				})
			}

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

func (m *Model) settingsPage(c *ui.Context) {
	pal := dohnaPal(c)
	status, _, _, _, lastErr, online, refresh := m.refreshSnapshot()
	offlineLabel := ""
	if !online {
		offlineLabel = refresh.offlineLabel(lastErr)
	}
	cfgSnap, _ := m.ConfigAndMetrics()
	ready, savedKey := m.syncConfigFormUI()
	freshness, path := m.configLoadState()
	canSave := ready && (freshness.err == nil || m.canRepairConfigForm())
	savedMsg := ""
	if savedKey != "" {
		savedMsg = m.Text("cfgApplied")
	}
	dirty := m.cfgDirty

	showActionBar := ready && m.hasConfigSaveActions(dirty, savedMsg)
	pageTopPad := float32(16)
	if !showActionBar {
		pageTopPad = 4
	}
	ui.Scroll(c).Key(fmt.Sprintf("settings:%d:%d", m.ConfigSubPage(), m.modelTab)).Fill().Grow(1).Background(pal.Canvas).Children(func() {
		ui.Column(c).Key("page:settings").Padding(pageTopPad, 24, 28, 24).Gap(16).Transition(dohnaPanelTransition).Children(func() {
			m.configActionBarSlot(c, ready, dirty, canSave, savedMsg)

			if !ready || freshness.err != nil {
				m.renderConfigLoadState(c, freshness, path, ready)
			}
			if !ready {
				return
			}
			ui.Column(c).Key("settings:body").FillWidth().Gap(16).IgnoreInput(!canSave).AccessDisabled(!canSave).Children(func() {
				switch m.ConfigSubPage() {
				case ConfigSubReview:
					m.configSubReview(c)
				case ConfigSubPolling:
					m.configSubPolling(c, status.Watch.Hour, status.Watch.HourLimit, status.Watch.Day, status.Watch.DayLimit)
				case ConfigSubPublish:
					m.configSubPublish(c, cfgSnap)
				case ConfigSubUI:
					m.configSubUI(c, path, status, online, offlineLabel)
				default:
					if m.modelTab == modelsPools {
						m.ensureProviderStatuses()
						if notice := m.invalidModelSelectionNotice(); notice != "" {
							ui.Text(c, notice).FontSize(11.5).Bold().TextColor(dohnaCoral).MaxLines(3)
						}
						m.configModelPoolsSection(c, pal)
					} else {
						m.configSubModel(c)
					}
				}
			})
		})
	})
}

func watchAuthorsCustomized(authors string) bool {
	cur := normalizeCSVRoles(authors)
	def := normalizeCSVRoles(newConfigForm(store.DefaultConfig()).WatchAuthors)
	return cur != def
}

func normalizeCSVRoles(csv string) string {
	seen := map[string]bool{}
	var out []string
	for _, part := range strings.Split(csv, ",") {
		role := strings.ToUpper(strings.TrimSpace(part))
		if role != "" && !seen[role] {
			seen[role] = true
			out = append(out, role)
		}
	}
	sort.Strings(out)
	return strings.Join(out, ",")
}

var providerTemplates = [...]store.ProviderConfig{
	{Name: "magpie", Protocol: "", BaseURL: "http://127.0.0.1:3425/v1"},
	{Name: "openai", Protocol: llm.ProtocolOpenAIResponses, BaseURL: "https://api.openai.com/v1", APIKeyEnv: "OPENAI_API_KEY"},
	{Name: "anthropic", Protocol: llm.ProtocolAnthropic, BaseURL: "https://api.anthropic.com", APIKeyEnv: "ANTHROPIC_API_KEY"},
	{Name: "deepseek", Protocol: llm.ProtocolOpenAIChat, BaseURL: "https://api.deepseek.com/v1", APIKeyEnv: "DEEPSEEK_API_KEY"},
	{Name: "gemini", Protocol: llm.ProtocolOpenAIChat, BaseURL: "https://generativelanguage.googleapis.com/v1beta/openai", APIKeyEnv: "GEMINI_API_KEY"},
}

var providerTemplateLabels = [...]string{"Magpie", "OpenAI", "Anthropic", "DeepSeek", "Gemini"}

// At this logical window width the provider rail and editor can sit side by side.
const modelProviderRailBreakpoint = 960

func (m *Model) configSubModel(c *ui.Context) {
	pal := dohnaPal(c)
	m.ensureProviderStatuses()
	addDone, savedKeys := m.consumeProviderUIUpdates()
	if addDone {
		m.mu.Lock()
		lastAdded := m.providerAddLastName
		m.providerAddLastName = ""
		m.mu.Unlock()
		if lastAdded != "" {
			m.selectedProvider = lastAdded
		}
		m.providerAddKey = ""
		m.customProvOpen = false
		m.cfgForm.NewProvName, m.cfgForm.NewProvProto, m.cfgForm.NewProvURL, m.cfgForm.NewProvKeyEnv = "", "", "", ""
	}
	for _, name := range savedKeys {
		delete(m.providerKeyInputs, name)
		delete(m.providerKeyEditing, name)
	}
	statuses, statusErr := m.providerStateSnapshot()
	providers := m.providerNames()
	// Keep magpie first when present so it acts as the default gateway.
	orderedProviders := make([]string, 0, len(providers))
	for _, name := range providers {
		if name == store.LocalMagpieProviderName {
			orderedProviders = append(orderedProviders, name)
		}
	}
	for _, name := range providers {
		if name != store.LocalMagpieProviderName {
			orderedProviders = append(orderedProviders, name)
		}
	}

	selection := strings.TrimSpace(m.cfgForm.Model)
	selectionValid := selection != "" && validModelOrPoolSelectionLocal(m.cfgForm.Providers, m.cfgForm.Pools, statuses, m.cfgBase.AllowLocalMagpie, selection)
	defaultProvider, defaultModelID, isPoolSelection := splitSelectionWithPools(m.cfgForm.Providers, m.cfgForm.Pools, statuses, m.cfgBase.AllowLocalMagpie, selection)
	activeDefaultProvider := ""
	if selectionValid && !isPoolSelection {
		activeDefaultProvider = defaultProvider
	}
	selectedName := m.resolveSelectedProvider(orderedProviders, defaultProvider)

	width, _ := c.Size()
	compact := width < modelProviderRailBreakpoint
	renderProviders := func() {
		m.configModelProviderSidebar(c, pal, orderedProviders, selectedName, activeDefaultProvider, statusErr, compact)
	}
	renderDetail := func() {
		if m.customProvOpen {
			m.configModelAddForm(c, pal)
		} else if selectedName == "" {
			m.configModelEmptyCard(c, pal)
		} else {
			m.configModelProviderDetail(c, pal, selectedName, statuses, activeDefaultProvider, defaultModelID, selection)
		}
		if err := m.ActionError(); err != nil {
			ui.Text(c, firstLine(err.Error())).FontSize(11).TextColor(dohnaCoral).MaxLines(3)
		}
	}

	ui.Column(c).FillWidth().Gap(14).Children(func() {
		switch {
		case compact && len(orderedProviders) == 0:
			// Keep the add-provider actions discoverable for a fresh configuration.
			renderProviders()
			ui.Column(c).Key("provider-detail").FillWidth().Gap(12).Children(renderDetail)
		case compact:
			key := "cfgProvShow"
			if m.providerPaneExpanded {
				key = "cfgProvHide"
			}
			// One focus target survives the label change. The expanded provider
			// list comes next in keyboard order, followed by the editor.
			if dohnaButtonSmall(c, m.Text(key), variantSecondary).
				Key("provider-pane-toggle").Role(ui.RoleDisclosure).Label(m.Text(key)).
				Expanded(m.providerPaneExpanded).FocusRing(true).Clicked() {
				m.providerPaneExpanded = !m.providerPaneExpanded
			}
			if m.providerPaneExpanded {
				renderProviders()
			}
			ui.Column(c).Key("provider-detail").FillWidth().Gap(12).Children(renderDetail)
		default:
			ui.Row(c).FillWidth().Gap(14).AlignItems(ui.Start).Children(func() {
				renderProviders()
				ui.Column(c).Grow(1).MinWidth(320).Gap(12).Children(renderDetail)
			})
		}
	})
}

func (m *Model) configModelProviderSidebar(c *ui.Context, pal dohnaPalette, orderedProviders []string, selectedName, defaultProvider string, statusErr error, compact bool) {
	sidebar := ui.Column(c).Key("provider-pane").Padding(12, 12, 12, 12).Gap(10).Draw(func(p *ui.Painter, r ui.Rect) {
		drawChamferSurface(p, r, 12, pal.Surface, pal.Border, dohnaYellow, accentTop, 2.5, false, false, ui.Transparent)
	})
	if compact {
		sidebar.FillWidth()
	} else {
		sidebar.Width(220)
	}
	sidebar.Children(func() {
		ui.Text(c, m.Text("cfgProvSec")).FontSize(12).Bold().TextColor(pal.Muted)
		if statusErr != nil {
			ui.Text(c, m.friendlyStatusError(statusErr)).FontSize(10.5).TextColor(dohnaCoral).MaxLines(3)
		}
		if len(orderedProviders) == 0 {
			ui.Text(c, m.Text("modelNoProviders")).FontSize(11).TextColor(pal.Muted).MaxLines(2)
		}
		for _, name := range orderedProviders {
			name := name
			isSelected := !m.customProvOpen && name == selectedName
			isDefault := name == defaultProvider
			status, _ := m.providerStatus(name)
			provCfg, _ := m.providerConfigFor(name)
			dotColor := pal.Muted
			switch status.KeySource {
			case "keyring", "magpie":
				dotColor = dohnaLime
			case "env":
				dotColor = dohnaCyan
			case "none":
				if status.APIKeyEnv != "" && !status.EnvSet {
					dotColor = dohnaCoral
				}
			}
			accent := pal.Border
			accentW := float32(1)
			bg := pal.CanvasDim
			if isSelected {
				accent = dohnaCyan
				accentW = 3.5
				bg = pal.SurfaceHover
			}
			if ui.ButtonBase(c).Key(name).Role(ui.RoleButton).Label(name).FillWidth().Padding(8, 10, 8, 10).Cursor(ui.CursorPointer).FocusRing(true).Draw(func(p *ui.Painter, r ui.Rect) {
				drawChamferSurface(p, r, 8, bg, pal.Border, accent, accentLeft, accentW, false, false, ui.Transparent)
			}).Children(func() {
				ui.Column(c).Grow(1).Shrink(1).MinWidth(0).Gap(3).Children(func() {
					ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
						ui.Text(c, "●").FontSize(9).TextColor(dotColor)
						ui.Text(c, name).FontSize(12).Bold().TextColor(pal.Text).
							Grow(1).Shrink(1).MinWidth(0).MaxLines(1).Ellipsis("...")
						if isDefault {
							ui.Row(c).Shrink(0).Padding(1, 5, 1, 5).Draw(func(p *ui.Painter, r ui.Rect) {
								drawChamferSurface(p, r, 4, dohnaMagenta, dohnaMagenta, ui.Transparent, accentLeft, 0, false, false, ui.Transparent)
							}).Children(func() {
								ui.Text(c, m.Text("providerDefaultTag")).FontSize(9.5).Bold().NoWrap().TextColor(ui.RGB(255, 255, 255))
							})
						}
					})
					sub := m.providerProtocolLabel(provCfg.Protocol)
					if status.KeySource == "magpie" {
						sub = m.Text("providerKeyMagpie")
					}
					ui.Text(c, sub).FontSize(10).TextColor(pal.Muted).MaxLines(1).Ellipsis("...")
				})
			}).Clicked() {
				m.selectedProvider = name
				m.customProvOpen = false
				m.resetProviderAddError()
				m.ensureProviderModels(name, false)
			}
		}

		ui.Column(c).FillWidth().Gap(6).Padding(6, 0, 0, 0).Children(func() {
			ui.Text(c, m.Text("providerAddMainstream")).FontSize(11).Bold().TextColor(pal.Muted)
			activeTemplate := ""
			if m.customProvOpen {
				for _, tpl := range providerTemplates {
					if m.cfgForm.NewProvName == tpl.Name && m.cfgForm.NewProvURL == tpl.BaseURL {
						activeTemplate = tpl.Name
						break
					}
				}
				if activeTemplate == "" {
					activeTemplate = "custom"
				}
			}
			ui.Row(c).FillWidth().Wrap().Gap(6).Children(func() {
				for i, tpl := range providerTemplates {
					tpl := tpl
					if tpl.Name == store.LocalMagpieProviderName && containsString(orderedProviders, store.LocalMagpieProviderName) {
						continue
					}
					tplVariant := variantSecondary
					if activeTemplate == tpl.Name {
						tplVariant = variantCyan
					}
					if dohnaButtonStyled(c, "+ "+providerTemplateLabels[i], tplVariant, 7, 2.5, 10.5).Clicked() {
						m.resetProviderAddError()
						if m.customProvOpen && activeTemplate == tpl.Name {
							m.customProvOpen = false
						} else {
							m.customProvOpen = true
							m.cfgForm.NewProvName, m.cfgForm.NewProvProto, m.cfgForm.NewProvURL, m.cfgForm.NewProvKeyEnv = tpl.Name, tpl.Protocol, tpl.BaseURL, tpl.APIKeyEnv
						}
					}
				}
				customVariant := variantSecondary
				if activeTemplate == "custom" {
					customVariant = variantCyan
				}
				if dohnaButtonStyled(c, "+ "+m.Text("customProvider"), customVariant, 7, 2.5, 10.5).Clicked() {
					m.resetProviderAddError()
					if m.customProvOpen && activeTemplate == "custom" {
						m.customProvOpen = false
					} else {
						m.customProvOpen = true
						m.cfgForm.NewProvName, m.cfgForm.NewProvProto, m.cfgForm.NewProvURL, m.cfgForm.NewProvKeyEnv = "", "", "", ""
					}
				}
			})
		})
	})
}

func (m *Model) configModelEmptyCard(c *ui.Context, pal dohnaPalette) {
	ui.Column(c).FillWidth().Padding(18, 20, 18, 20).Gap(10).Draw(func(p *ui.Painter, r ui.Rect) {
		drawChamferSurface(p, r, 12, pal.Surface, pal.Border, dohnaMagenta, accentLeft, 4, false, false, ui.Transparent)
	}).Children(func() {
		ui.Text(c, m.Text("defaultModelSec")).FontSize(13).Bold().TextColor(pal.Text)
		ui.Text(c, m.Text("providerEmptyGuide")).FontSize(11.5).TextColor(pal.Muted).MaxLines(3)
	})
}

func (m *Model) configModelAddForm(c *ui.Context, pal dohnaPalette) {
	ui.Column(c).FillWidth().Padding(14, 16, 14, 16).Gap(10).Draw(func(p *ui.Painter, r ui.Rect) {
		drawChamferSurface(p, r, 12, pal.Surface, pal.Border, dohnaCyan, accentTop, 2.5, false, false, ui.Transparent)
	}).Children(func() {
		ui.Text(c, m.Text("cfgAddProv")).FontSize(12.5).Bold().TextColor(pal.Text)
		ui.Row(c).FillWidth().Gap(8).Wrap().Children(func() {
			ui.Column(c).Grow(1).Gap(3).Children(func() {
				if dohnaField(c, m.Text("providerName"), &m.cfgForm.NewProvName, "openai").Changed() {
					m.cfgEditRev++
					m.resetProviderAddError()
				}
				m.renderProviderAddError(c, "provider.add.name")
			})
			ui.Column(c).Grow(1).Gap(3).Children(func() {
				if dohnaField(c, "Base URL", &m.cfgForm.NewProvURL, "https://api.openai.com/v1").Changed() {
					m.cfgEditRev++
					m.resetProviderAddError()
				}
				m.renderProviderAddError(c, "provider.add.url")
			})
		})
		addKey := m.providerAddKey
		keyField := dohnaField(c, m.Text("providerAPIKeyOptional"), &addKey, "sk-...").Password()
		if keyField.Changed() {
			m.providerAddKey = addKey
		}
		protocols := []string{"", llm.ProtocolOpenAIResponses, llm.ProtocolOpenAIChat, llm.ProtocolAnthropic}
		protoIdx := indexOfStr(protocols, m.cfgForm.NewProvProto)
		prevProto := protoIdx
		ui.Column(c).FillWidth().Gap(4).Children(func() {
			ui.Text(c, m.Text("providerProtocol")).FontSize(11.5).Bold().TextColor(pal.Muted)
			dohnaSegmented(c, &protoIdx, []string{m.Text("protocolAuto"), "openai-responses", "openai-chat", "anthropic"}, "provider-protocol-add")
		})
		if protoIdx != prevProto {
			m.cfgForm.NewProvProto = protocols[protoIdx]
			m.cfgEditRev++
			m.resetProviderAddError()
		}
		ui.Row(c).FillWidth().AlignItems(ui.Center).Children(func() {
			ui.Text(c, m.Text("advancedToggle")).FontSize(11).Bold().TextColor(pal.Muted)
			ui.Spacer(c)
			if dohnaButtonStyled(c, m.Text("customToggle"), variantSecondary, 8, 2.5, 10.5).Clicked() {
				m.providerAddAdvanced = !m.providerAddAdvanced
			}
		})
		if m.providerAddAdvanced && dohnaField(c, m.Text("providerKeyEnvName"), &m.cfgForm.NewProvKeyEnv, "OPENAI_API_KEY").Changed() {
			m.cfgEditRev++
			m.resetProviderAddError()
		}
		m.renderProviderAddError(c, "provider.add")
		if m.cfgDirty {
			ui.Text(c, m.Text("cfgProviderApplyFirst")).FontSize(10.5).TextColor(pal.Muted).MaxLines(2)
		}
		ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Spacer(c)
			if dohnaButtonSmall(c, m.Text("cancel"), variantSecondary).Clicked() {
				m.customProvOpen = false
				m.resetProviderAddError()
				m.providerAddKey = ""
				m.cfgForm.NewProvName, m.cfgForm.NewProvProto, m.cfgForm.NewProvURL, m.cfgForm.NewProvKeyEnv = "", "", "", ""
			}
			if dohnaButtonSmall(c, m.Text("cfgAddApplyProvider"), variantPrimary).Disabled(m.cfgDirty || m.configSaveInFlight()).Clicked() {
				m.addProviderWithOptionalKey()
			}
		})
	})
}

func (m *Model) configModelProviderDetail(c *ui.Context, pal dohnaPalette, selectedName string, statuses []api.ProviderStatus, defaultProvider, defaultModelID, selection string) {
	status, _ := m.providerStatus(selectedName)
	provIdx := m.providerIndexByName(selectedName)
	provCfg, _ := m.providerConfigFor(selectedName)
	isDefaultProvider := selectedName == defaultProvider

	ui.Column(c).FillWidth().Padding(14, 16, 14, 16).Gap(12).Draw(func(p *ui.Painter, r ui.Rect) {
		drawChamferSurface(p, r, 12, pal.Surface, pal.Border, dohnaMagenta, accentLeft, 4, false, false, ui.Transparent)
	}).Children(func() {
		// Provider Header
		deleted := false
		ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Wrap().Children(func() {
			dohnaCodePill(c, selectedName)
			keyLine, keyColor, keyExtra := m.providerKeyStatusLines(status)
			if status.KeySource == "none" && status.APIKeyEnv == "" {
				keyColor = pal.Muted
			}
			ui.Text(c, keyLine).FontSize(11).Bold().TextColor(keyColor)
			ui.Spacer(c)
			if provIdx >= 0 && dohnaButtonSmall(c, m.Text("cfgDelete"), variantDanger).Clicked() {
				m.removeProvider(provIdx)
				deleted = true
				return
			}
			_ = keyExtra
		})
		if deleted {
			return
		}

		// Invalid legacy model notice (if current default model points to an unconfigured provider)
		if selection != "" && !validModelOrPoolSelectionLocal(m.cfgForm.Providers, m.cfgForm.Pools, statuses, m.cfgBase.AllowLocalMagpie, selection) {
			badProvider, _, err := llm.ParseModelSelection(selection)
			if err != nil || badProvider == "" {
				badProvider = "(invalid)"
			}
			ui.Column(c).FillWidth().Padding(8, 10, 8, 10).Gap(6).Background(pal.CanvasDim).Children(func() {
				ui.Text(c, fmt.Sprintf(m.Text("invalidModelSelection"), selection, badProvider)).FontSize(11.5).Bold().TextColor(dohnaCoral).MaxLines(3)
				var fixCandidates []string
				for _, provider := range m.cfgForm.Providers {
					m.ensureProviderModels(provider.Name, false)
					models, _, _ := m.providerModelsSnapshot(provider.Name)
					for _, model := range models {
						if model.ID == selection {
							fixCandidates = append(fixCandidates, llm.FormatModelSelection(provider.Name, selection))
						}
					}
				}
				if len(fixCandidates) > 0 {
					ui.Row(c).FillWidth().AlignItems(ui.Center).Wrap().Gap(8).Children(func() {
						for _, fixed := range fixCandidates {
							fixed := fixed
							if dohnaButtonSmall(c, fmt.Sprintf(m.Text("fixModelSelection"), fixed), variantPrimary).Clicked() {
								m.cfgForm.Model = fixed
								m.stageConfigEdit()
							}
						}
					})
				}
			})
		}

		// Step 1: Gateway & API Key
		ui.Column(c).FillWidth().Padding(10, 12, 10, 12).Gap(8).Background(pal.CanvasDim).Children(func() {
			ui.Text(c, m.Text("providerStepGateway")).FontSize(11.5).Bold().TextColor(dohnaYellow)
			if provIdx >= 0 {
				urlPlaceholder := "https://api.openai.com/v1"
				if selectedName == store.LocalMagpieProviderName {
					urlPlaceholder = orDefault(status.BaseURL, "http://127.0.0.1:3425")
				}
				urlFieldKey := "provider.url." + selectedName
				m.cfgField(c, urlFieldKey, "Base URL", &m.cfgForm.Providers[provIdx].BaseURL, urlPlaceholder, nil)
				m.configFieldError(c, urlFieldKey)
			} else {
				baseURL := status.BaseURL
				if strings.TrimSpace(baseURL) == "" {
					baseURL = "http://127.0.0.1:3425/v1"
				}
				ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
					ui.Text(c, "Base URL").FontSize(11).Bold().TextColor(pal.Muted)
					ui.Text(c, baseURL).FontSize(11.5).TextColor(pal.Text)
				})
			}

			if status.KeySource != "magpie" {
				ui.Text(c, m.Text("cfgKeyAppliesImmediately")).FontSize(10.5).TextColor(pal.Muted)
				if status.KeySource == "keyring" && !m.providerKeyEditing[selectedName] {
					ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
						ui.Text(c, m.Text("providerAPIKey")).FontSize(11.5).Bold().TextColor(pal.Muted)
						ui.Text(c, "••••••••").FontSize(11.5).TextColor(dohnaLime)
						ui.Spacer(c)
						if dohnaButtonSmall(c, m.Text("providerChangeKey"), variantSecondary).Clicked() {
							m.providerKeyEditing[selectedName] = true
						}
						if dohnaButtonSmall(c, m.Text("providerClearKey"), variantDanger).Clicked() {
							m.deleteProviderKey(selectedName)
						}
					})
				} else {
					keyValue := m.providerKeyInputs[selectedName]
					ui.Row(c).FillWidth().Gap(6).AlignItems(ui.End).Children(func() {
						field := dohnaField(c, m.Text("providerAPIKey"), &keyValue, "sk-...").Password()
						if field.Changed() {
							m.providerKeyInputs[selectedName] = keyValue
						}
						if dohnaButtonSmall(c, m.Text("save"), variantPrimary).Clicked() {
							m.saveProviderKey(selectedName, keyValue)
						}
						if status.KeySource == "keyring" && dohnaButtonSmall(c, m.Text("cancel"), variantSecondary).Clicked() {
							delete(m.providerKeyEditing, selectedName)
							delete(m.providerKeyInputs, selectedName)
						}
					})
				}
				if failure := m.providerKeyFailure(selectedName); failure != "" {
					ui.Text(c, m.Text(failure)).FontSize(10.5).TextColor(dohnaCoral).MaxLines(2)
				}
				if status.KeyStoreError != "" {
					ui.Text(c, status.KeyStoreError).FontSize(10.5).TextColor(dohnaCoral).MaxLines(2)
				}
			}
		})

		// Step 2: Fetch Models, Choose Model & Protocol
		m.ensureProviderModels(selectedName, false)
		models, modelsErr, loading := m.providerModelsSnapshot(selectedName)
		options := make([]string, 0, len(models))
		for _, model := range models {
			options = append(options, model.ID)
		}
		target := "provider-detail:" + selectedName
		currentForProvider := ""
		currentSelectionForProvider := ""
		if isDefaultProvider {
			currentForProvider = defaultModelID
			if currentForProvider != "" {
				currentSelectionForProvider = llm.FormatModelSelection(selectedName, currentForProvider)
			}
		}
		if prev, ok := m.modelPickerText[target+":current"]; !ok || prev != currentSelectionForProvider {
			m.modelPickerText[target+":current"] = currentSelectionForProvider
			m.modelPickerText[target] = currentForProvider
			m.modelPickerText[target+":manual"] = currentForProvider
		}
		choice := m.modelPickerText[target]
		applyDefault := func(next string) {
			m.cfgForm.Model = next
			m.stageConfigEdit()
		}

		ui.Column(c).FillWidth().Padding(10, 12, 10, 12).Gap(8).Background(pal.CanvasDim).Children(func() {
			ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Text(c, m.Text("providerStepModel")).FontSize(11.5).Bold().TextColor(dohnaCyan)
				ui.Spacer(c)
				if dohnaButtonSmall(c, m.Text("providerFetchModels"), variantSecondary).Clicked() {
					m.ensureProviderModels(selectedName, true)
				}
			})

			if len(options) > 0 {
				box := ui.Combobox(c, &choice, options).FillWidth().Label(m.Text("modelID"))
				m.modelPickerText[target] = choice
				if box.Changed() && strings.TrimSpace(choice) != "" {
					m.chooseModel(target, selectedName, choice, applyDefault)
				}
			} else if loading {
				ui.Text(c, m.Text("modelLoading")).FontSize(11.5).TextColor(pal.Muted)
			}
			if !loading && modelsErr != nil {
				ui.Text(c, m.friendlyModelsError(modelsErr)).FontSize(11).TextColor(dohnaCoral).MaxLines(2)
			}
			if len(options) > 0 {
				ui.Text(c, m.Text("manualModelInputHint")).FontSize(10.5).TextColor(pal.Muted)
			}
			manualKey := target + ":manual"
			manual := m.modelPickerText[manualKey]
			ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
				field := dohnaField(c, "", &manual, "model-id")
				if field.Changed() {
					m.modelPickerText[manualKey] = manual
				}
				btnVar := variantPrimary
				if len(options) > 0 {
					btnVar = variantSecondary
				}
				if dohnaButtonSmall(c, m.Text("providerSetDefaultModel"), btnVar).Clicked() && strings.TrimSpace(manual) != "" {
					m.chooseModel(target, selectedName, manual, applyDefault)
				}
			})

			if isDefaultProvider && defaultModelID != "" {
				label := "providerActiveModel"
				if m.cfgForm.Model != m.cfgBase.Model {
					label = "cfgPendingDefault"
				}
				info := fmt.Sprintf(m.Text(label), selectedName+" / "+defaultModelID)
				for _, model := range models {
					if model.ID == defaultModelID && model.ContextWindow > 0 {
						info += " · " + fmt.Sprintf(m.Text("modelContextWindow"), model.ContextWindow)
						break
					}
				}
				ui.Text(c, info).FontSize(10.5).Bold().TextColor(dohnaLime)
			}

			// Protocol selection right alongside model selection
			if provIdx >= 0 && status.KeySource != "magpie" {
				protocols := []string{"", llm.ProtocolOpenAIResponses, llm.ProtocolOpenAIChat, llm.ProtocolAnthropic}
				protoIdx := indexOfStr(protocols, m.cfgForm.Providers[provIdx].Protocol)
				prevProto := protoIdx
				ui.Column(c).FillWidth().Gap(4).Children(func() {
					ui.Text(c, m.Text("providerProtocol")).FontSize(11).Bold().TextColor(pal.Muted)
					dohnaSegmented(c, &protoIdx, []string{m.Text("protocolAuto"), "openai-responses", "openai-chat", "anthropic"}, "provider-protocol-edit-"+selectedName)
				})
				if protoIdx != prevProto {
					m.cfgForm.Providers[provIdx].Protocol = protocols[protoIdx]
					m.stageConfigEdit()
				}
			} else {
				ui.Text(c, m.Text("providerMagpieAutoProto")).FontSize(10.5).TextColor(pal.Muted)
			}
			activeModelForOverride := currentForProvider
			if activeModelForOverride == "" {
				activeModelForOverride = strings.TrimSpace(choice)
			}
			if activeModelForOverride == "" {
				activeModelForOverride = strings.TrimSpace(m.modelPickerText[target+":manual"])
			}
			if activeModelForOverride != "" && status.KeySource != "magpie" {
				m.configPerModelProtocolSection(c, pal, selectedName, activeModelForOverride)
			}
		})

		// Step 3: Compact Connectivity Probe
		probeModelID := currentForProvider
		if probeModelID == "" {
			probeModelID = strings.TrimSpace(choice)
		}
		if probeModelID == "" {
			probeModelID = strings.TrimSpace(m.modelPickerText[target+":manual"])
		}
		if probeModelID != "" {
			effectiveProto := provCfg.Protocol
			if override := m.getModelProtocolOverride(llm.FormatModelSelection(selectedName, probeModelID), probeModelID); override != "" {
				effectiveProto = override
			}
			m.configModelProbeSection(c, pal, selectedName, effectiveProto, probeModelID)
		}
	})
}

func (m *Model) configModelProbeSection(c *ui.Context, pal dohnaPalette, providerName, configuredProtocol, modelID string) {
	results, selected, probeErr, running := m.probeSnapshot(providerName, modelID)
	if len(results) == 0 {
		_, metrics := m.ConfigAndMetrics()
		for _, result := range metrics.Doctor {
			if doctorMatchesModel(result, llm.FormatModelSelection(providerName, modelID)) {
				results = append(results, result)
			}
		}
	}
	probeLine, probeColor := m.Text("probeNone"), pal.Muted
	effectiveProtocol := configuredProtocol
	if effectiveProtocol == "" {
		effectiveProtocol = selected
	}
	effectiveResult := -1
	for i, result := range results {
		if result.Protocol == effectiveProtocol {
			effectiveResult = i
			break
		}
	}
	pass := false
	if len(results) > 0 {
		if effectiveResult >= 0 {
			pass = !doctorProbeFailed(results[effectiveResult])
		} else if selected == "" && configuredProtocol == "" {
			for i, result := range results {
				if !doctorProbeFailed(result) {
					pass = true
					effectiveResult = i
					break
				}
			}
		}
	}
	if effectiveResult < 0 && configuredProtocol == "" && len(results) > 0 {
		effectiveResult = 0
	}
	if running {
		probeLine = m.Text("probeRunning")
	} else if probeErr != nil {
		probeLine, probeColor = fmt.Sprintf(m.Text("probeFailed"), firstLine(probeErr.Error())), dohnaCoral
	} else if len(results) > 0 && effectiveResult >= 0 {
		if pass {
			probeLine, probeColor = m.Text("probePassed"), dohnaLime
		} else {
			failed := results[effectiveResult]
			msg := strings.TrimSpace(firstLine(failed.Error))
			if msg == "" {
				var checks []string
				if !failed.SystemOK {
					checks = append(checks, "SYS")
				}
				if !failed.ToolsOK {
					checks = append(checks, "TOOLS")
				}
				if !failed.CacheOK {
					checks = append(checks, "CACHE")
				}
				msg = strings.Join(checks, ", ")
			}
			probeLine, probeColor = fmt.Sprintf(m.Text("probeFailed"), msg), dohnaCoral
		}
	}
	probeBtnVariant := variantSecondary
	if !pass && !running {
		probeBtnVariant = variantPrimary
	}
	probeKey := providerName + "\x00" + modelID
	extraDetails := len(results)
	if effectiveResult >= 0 {
		extraDetails--
	}

	ui.Column(c).FillWidth().Padding(10, 12, 10, 12).Gap(7).Background(pal.CanvasDim).Children(func() {
		ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Text(c, m.Text("providerStepProbe")).FontSize(11.5).Bold().TextColor(pal.Muted)
			ui.Text(c, probeLine).FontSize(11.5).Bold().TextColor(probeColor).Grow(1).MaxLines(2)
			if extraDetails > 0 {
				detailsLabel := fmt.Sprintf(m.Text("probeShowDetails"), extraDetails)
				if m.probeDetailsOpen[probeKey] {
					detailsLabel = m.Text("probeHideDetails")
				}
				if dohnaButtonSmall(c, detailsLabel, variantSecondary).Clicked() {
					m.probeDetailsOpen[probeKey] = !m.probeDetailsOpen[probeKey]
				}
			}
			if dohnaButtonSmall(c, m.Text("probe"), probeBtnVariant).Clicked() {
				m.probeModel(providerName, modelID)
			}
		})
		if len(results) > 0 && effectiveResult >= 0 {
			res := results[effectiveResult]
			ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Wrap().Children(func() {
				dohnaCodePill(c, res.Protocol)
				doctorPill(c, "SYS", res.SystemOK)
				doctorPill(c, "TOOLS", res.ToolsOK)
				doctorPill(c, "CACHE", res.CacheOK)
				if res.Error != "" && !pass {
					ui.Text(c, firstLine(res.Error)).FontSize(10.5).TextColor(dohnaCoral).MaxLines(1).Ellipsis("...")
				}
			})
		}
		if extraDetails > 0 && m.probeDetailsOpen[probeKey] {
			for i, res := range results {
				if i == effectiveResult {
					continue
				}
				ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Wrap().Children(func() {
					dohnaCodePill(c, res.Protocol)
					doctorPill(c, "SYS", res.SystemOK)
					doctorPill(c, "TOOLS", res.ToolsOK)
					doctorPill(c, "CACHE", res.CacheOK)
					if res.Error != "" {
						ui.Text(c, firstLine(res.Error)).FontSize(10.5).TextColor(dohnaCoral).MaxLines(1).Ellipsis("...")
					}
				})
			}
			ui.Text(c, m.Text("probeLegend")).FontSize(10.5).TextColor(pal.Muted)
		}
	})
}

func (m *Model) configSubReview(c *ui.Context) {
	pal := dohnaPal(c)
	card := func(title, desc string, body func()) {
		ui.Column(c).Grow(1).MinWidth(210).Padding(12, 14, 12, 14).Gap(8).Draw(func(p *ui.Painter, r ui.Rect) {
			drawChamferSurface(p, r, 10, pal.Surface, pal.Border, pal.BorderStrong, accentTop, 2, false, false, ui.Transparent)
		}).Children(func() {
			ui.Text(c, title).FontSize(12).Bold().TextColor(pal.Muted)
			ui.Text(c, desc).FontSize(10.5).TextColor(pal.Muted)
			body()
		})
	}
	ui.Row(c).FillWidth().Gap(14).Wrap().AlignItems(ui.Start).Children(func() {
		card(m.Text("cfgEffort"), m.Text("cfgEffortDesc"), func() {
			prev := m.cfgForm.EffortIdx
			dohnaSegmented(c, &m.cfgForm.EffortIdx, []string{m.Text("cfgEffortAuto"), m.Text("effortLow"), m.Text("effortMed"), m.Text("effortHigh")}, "cfg-effort")
			if m.cfgForm.EffortIdx != prev {
				m.stageConfigEdit()
			}
		})
		card(m.Text("cfgIntensity"), m.Text("cfgIntensityDesc"), func() {
			prev := m.cfgForm.IntensityIdx
			dohnaSegmented(c, &m.cfgForm.IntensityIdx, []string{m.Text("intensityLight"), m.Text("intensityMedium"), m.Text("intensityHeavy")}, "cfg-intensity")
			if m.cfgForm.IntensityIdx != prev {
				m.stageConfigEdit()
			}
		})
		card(m.Text("cfgPlan"), m.Text("cfgPlanDesc"), func() {
			prev := m.cfgForm.PlanIdx
			dohnaSegmented(c, &m.cfgForm.PlanIdx, []string{m.Text("planSurvey"), m.Text("planGroups")}, "cfg-plan")
			if m.cfgForm.PlanIdx != prev {
				m.stageConfigEdit()
			}
		})
	})
	ui.Row(c).FillWidth().Gap(14).Wrap().Children(func() {
		if dohnaChoiceTile(c, m.Text("cfgConcurrency"), &m.cfgForm.Concurrency, "2", m.Text("cfgConcurrencyDesc"), [][2]string{{"1", "1x"}, {"2", "2x"}, {"3", "3x"}, {"5", "5x"}, {"8", "8x"}}, func() { m.configFieldError(c, "concurrency") }) {
			m.stageConfigEdit()
		}
		if dohnaChoiceTile(c, m.Text("cfgTimeout"), &m.cfgForm.Timeout, "", "", [][2]string{{"", m.Text("cfgTimeoutNone")}, {"10m", "10m"}, {"20m", "20m"}, {"45m", "45m"}}, func() { m.configFieldError(c, "timeout") }) {
			m.stageConfigEdit()
		}
	})
	ui.Column(c).FillWidth().Padding(12, 16, 12, 16).Gap(10).Draw(func(p *ui.Painter, r ui.Rect) {
		drawChamferSurface(p, r, 10, pal.Surface, pal.Border, pal.BorderStrong, accentTop, 2, false, false, ui.Transparent)
	}).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Children(func() {
			ui.Text(c, m.Text("advancedToggle")).FontSize(12).Bold().TextColor(pal.Muted)
			ui.Spacer(c)
			if dohnaButtonStyled(c, m.Text("customToggle"), variantSecondary, 8, 2.5, 10.5).Clicked() {
				m.advTimeoutsOpen = !m.advTimeoutsOpen
			}
		})
		if (m.advTimeoutsOpen || m.hasConfigFieldError("idle_timeout")) && dohnaChoiceTile(c, m.Text("qIdleTimeout"), &m.cfgForm.IdleTimeout, "2m", "", [][2]string{{"1m", "1m"}, {"2m", "2m"}, {"5m", "5m"}}, func() { m.configFieldError(c, "idle_timeout") }) {
			m.stageConfigEdit()
		}
	})
}

func (m *Model) choiceSourceLabel(source string) string {
	switch source {
	case "", "default", "config":
		return ""
	case "inherited from concurrency":
		return m.Text("cfgSourceInheritedConcurrency")
	default:
		return source
	}
}

func (m *Model) configSubPolling(c *ui.Context, usedHour, effHourLimit, usedDay, effDayLimit int) {
	pal := dohnaPal(c)
	intervalFallback, intervalSource := m.EffectiveFallback("watch.interval", "2m")
	debounceFallback, debounceSource := m.EffectiveFallback("watch.debounce", "5m")
	jobTimeoutFallback, jobTimeoutSource := m.EffectiveFallback("watch.job_timeout", "45m")
	hourFallback, _ := m.EffectiveFallback("watch.limits.per_hour", "3")
	dayFallback, _ := m.EffectiveFallback("watch.limits.per_day", "20")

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
			waitForChecks := m.cfgForm.WatchWaitForChecks
			if dohnaSwitch(c, &waitForChecks, m.Text("cfgWaitForChecks")).Changed() {
				m.cfgForm.WatchWaitForChecks = waitForChecks
				m.stageConfigEdit()
			}
			ui.Spacer(c)
		})

	ui.Row(c).FillWidth().Gap(14).Wrap().Children(func() {
		if dohnaChoiceTile(c, m.Text("qInterval"), &m.cfgForm.WatchInterval, intervalFallback, m.choiceSourceLabel(intervalSource), [][2]string{
			{"1m", "1m"},
			{"2m", "2m"},
			{"5m", "5m"},
			{"15m", "15m"},
		}, func() { m.configFieldError(c, "watch.interval") }) {
			m.stageConfigEdit()
		}
		if dohnaChoiceTile(c, m.Text("qDebounce"), &m.cfgForm.WatchDebounce, debounceFallback, m.choiceSourceLabel(debounceSource), [][2]string{
			{"0s", "0s"},
			{"1m", "1m"},
			{"3m", "3m"},
			{"5m", "5m"},
		}, func() { m.configFieldError(c, "watch.debounce") }) {
			m.stageConfigEdit()
		}
	})

	ui.Column(c).
		FillWidth().
		Padding(12, 16, 12, 16).
		Gap(10).
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawChamferSurface(p, r, 10, pal.Surface, pal.Border, pal.BorderStrong, accentTop, 2, false, false, ui.Transparent)
		}).
		Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Children(func() {
				ui.Text(c, m.Text("advancedToggle")).FontSize(12).Bold().TextColor(pal.Muted)
				ui.Spacer(c)
				av := variantSecondary
				if m.advTimeoutsOpen {
					av = variantCyan
				}
				if dohnaButtonStyled(c, m.Text("customToggle"), av, 8, 2.5, 10.5).Clicked() {
					m.advTimeoutsOpen = !m.advTimeoutsOpen
				}
			})
			if m.advTimeoutsOpen || m.hasConfigFieldError("watch.job_timeout") {
				ui.Row(c).FillWidth().Gap(14).Wrap().Children(func() {
					if dohnaChoiceTile(c, m.Text("qJobTimeout"), &m.cfgForm.WatchTimeout, jobTimeoutFallback, m.choiceSourceLabel(jobTimeoutSource), [][2]string{
						{"30m", "30m"},
						{"45m", "45m"},
						{"90m", "90m"},
					}, func() { m.configFieldError(c, "watch.job_timeout") }) {
						m.stageConfigEdit()
					}
				})
			}
		})

	ui.Row(c).FillWidth().Gap(14).Wrap().Children(func() {
		if m.quotaPillCard(c, m.Text("quotaHour"), &m.cfgForm.LimitPerHour, hourFallback, usedHour, effHourLimit, [][2]string{
			{"3", "3"},
			{"5", "5"},
			{"10", "10"},
			{"30", "30"},
		}, dohnaYellow, dohnaMagenta, "watch.limits.per_hour") {
			m.stageConfigEdit()
		}
		if m.quotaPillCard(c, m.Text("quotaDay"), &m.cfgForm.LimitPerDay, dayFallback, usedDay, effDayLimit, [][2]string{
			{"20", "20"},
			{"50", "50"},
			{"100", "100"},
			{"300", "300"},
		}, dohnaCyan, dohnaLime, "watch.limits.per_day") {
			m.stageConfigEdit()
		}
	})

}

func (m *Model) configSubPublish(c *ui.Context, cfgSnap api.ConfigSnapshot) {
	pal := dohnaPal(c)
	activeUser := cfgSnap.ActiveGitHubUser
	if activeUser == "" {
		activeUser = m.Text("cfgGitHubDefault")
	}

	ui.Column(c).FillWidth().Gap(5).Children(func() {
		ui.Text(c, fmt.Sprintf(m.Text("cfgGitHubActive"), activeUser)).TextColor(pal.Text)
		if cfgSnap.RestartRequired {
			ui.Text(c, m.Text("cfgRestartNeeded")).Bold().TextColor(dohnaCoral)
		}
	})

	ui.Column(c).
		FillWidth().
		Padding(15, 18, 15, 18).
		Gap(8).
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawChamferSurface(p, r, 14, pal.Surface, pal.Border, dohnaLime, accentLeft, 4.5, false, true, pal.StripeA)
		}).
		Children(func() {
			autoPost := m.cfgForm.WatchAutoPost
			if dohnaSwitch(c, &autoPost, m.Text("cfgAutoPost")).Changed() {
				if autoPost && !cfgSnap.Config.Watch.AutoPost {
					if action := m.prepareAutoPostConfirmation(); action != nil {
						m.Run(action)
					}
				} else {
					m.cfgForm.WatchAutoPost = autoPost
					m.stageConfigEdit()
				}
			}
			ui.Text(c, fmt.Sprintf(m.Text("cfgAutoPostDesc"), activeUser)).FontSize(11.5).TextColor(pal.Muted).MaxLines(3)
			if m.cfgForm.WatchAutoPost != cfgSnap.Config.Watch.AutoPost {
				ui.Text(c, m.Text("cfgAutoPostPendingOff")).FontSize(11).Bold().TextColor(dohnaCoral).MaxLines(3)
			}
		})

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
					m.cfgField(c, "label.approved", "Approved", &m.cfgForm.LabelApproved, "margo:approved", nil)
					m.cfgField(c, "label.changes", "Changes", &m.cfgForm.LabelChanges, "margo:changes-requested", nil)
					m.cfgField(c, "label.decision", "Decision", &m.cfgForm.LabelDecision, "margo:needs-decision", nil)
					m.cfgField(c, "label.rereview", "Re-Review", &m.cfgForm.LabelReReview, "margo:re-review", nil)
					m.cfgField(c, "label.reviewer", "Reviewer", &m.cfgForm.LabelReviewer, "margo", nil)
				})
			}
		})
}

func (m *Model) quotaPillCard(c *ui.Context, label string, value *string, defaultStr string, used, effectiveLimit int, options [][2]string, accent, barB ui.Color, field string) bool {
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
		if choiceValuesEqual(activeVal, opt[0]) {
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
					selected := choiceValuesEqual(activeVal, optVal)
					v := variantSecondary
					if selected {
						v = variantMagenta
					}
					if dohnaButtonSmall(c, optLbl, v).Clicked() && !selected {
						*value = optVal
						changed = true
					}
				}
				if !matched && activeVal != "" {
					dohnaButtonSmall(c, activeVal, variantMagenta)
				}
			})
			dohnaSlantMeter(c, ratio, 180, 6, accent, barB).FillWidth()
			m.configFieldError(c, field)
		})
	return changed
}

func (m *Model) configSubUI(c *ui.Context, cfgPath string, status api.Status, online bool, offlineLabel string) {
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
					m.stageConfigEdit()
				}
			})
	})

	ui.Row(c).FillWidth().Gap(14).Wrap().Children(func() {
		if dohnaChoiceTile(c, m.Text("qKeepDays"), &m.cfgForm.LogsKeepDays, "14", "", [][2]string{
			{"7", "7d"},
			{"14", "14d"},
			{"30", "30d"},
			{"90", "90d"},
		}, func() { m.configFieldError(c, "logs.keep_days") }) {
			m.stageConfigEdit()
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
		serviceText := m.serviceBuildLabel(status)
		serviceColor := pal.Text
		if !online {
			if offlineLabel == "" {
				offlineLabel = "serviceOffline"
			}
			serviceText = m.Text(offlineLabel)
			serviceColor = pal.Muted
		}
		ui.Column(c).
			Grow(1).
			MinWidth(240).
			Padding(12, 16, 12, 16).
			Gap(6).
			Draw(func(p *ui.Painter, r ui.Rect) {
				drawChamferSurface(p, r, 10, pal.Surface, pal.Border, dohnaCyan, accentLeft, 3.5, false, false, ui.Transparent)
			}).
			Children(func() {
				ui.Text(c, m.Text("cfgServiceVersion")).FontSize(12).Bold().TextColor(pal.Muted)
				ui.Text(c, serviceText).FontSize(13).Bold().TextColor(serviceColor).MaxLines(2).Ellipsis("...")
			})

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
}
