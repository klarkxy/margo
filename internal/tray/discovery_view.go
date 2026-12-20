package tray

import (
	"fmt"
	"slices"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

const (
	inventoryFullWidth    = 960
	inventoryCompactWidth = 780
	inventorySourceWidth  = 180
	inventoryScanWidth    = 176
	inventoryOpenWidth    = 120
	inventoryExpandWidth  = 32
	inventoryRowMinHeight = 43
	inventoryCellGap      = 8
)

func (m *Model) inventoryDisclosure(c *ui.Context, pal palette, name string, open bool) ui.Element {
	btn := ui.ButtonBase(c).
		Width(inventoryExpandWidth).
		Height(28).
		Center().
		Role(ui.RoleDisclosure).
		Label(m.Text("discoveryExpand") + " " + name).
		Expanded(open).
		Cursor(ui.CursorPointer).
		Radius(5)
	if btn.Hovered() {
		btn.Background(pal.SurfaceHover)
	}
	btn.Children(func() {
		deg := float32(0)
		if open {
			deg = 90
		}
		uiChevron(c, deg)
	})
	return btn
}

// One row is a clickable summary line and, when expanded, its facts and
// editor. The line grows past the base height when an error needs more lines.
func (m *Model) inventoryRowShell(c *ui.Context, pal palette, openKey, name string, expanded, singleLine bool, cells, details func()) {
	ui.Column(c).Key(openKey).FillWidth().Children(func() {
		line := ui.Row(c).FillWidth().PaddingX(14).Gap(inventoryCellGap).AlignItems(ui.Center).MinHeight(inventoryRowMinHeight)
		line.Draw(func(p *ui.Painter, r ui.Rect) {
			bg := pal.Surface
			if line.Hovered() {
				bg = pal.SurfaceHover
			}
			p.Fill(r, bg, 0)
			p.Fill(ui.Rect{X: r.X, Y: r.Y + r.H - 1, W: r.W, H: 1}, pal.Border, 0)
		})
		line.Children(func() {
			main := ui.ButtonBase(c).Grow(1).MinWidth(0).Cursor(ui.CursorPointer)
			main.Children(cells)
			if main.Clicked() {
				m.SetExpanded(openKey, !expanded)
			}
			if m.inventoryDisclosure(c, pal, name, expanded).Clicked() {
				m.SetExpanded(openKey, !expanded)
			}
		})
		if expanded && details != nil {
			ui.Column(c).FillWidth().Padding(4, 14, 12, 14).Gap(6).Children(details)
		}
	})
}

func (m *Model) rowOverrideSummary(row repoRow) string {
	if row.Index >= 0 && row.Index < len(m.cfgForm.Repos) {
		return m.repoOverrideSummary(m.cfgForm.Repos[row.Index])
	}
	return ""
}

func (m *Model) inventoryRowCells(c *ui.Context, pal palette, r api.WatchRepo, row repoRow, full, singleLine bool) {
	if !singleLine {
		ui.Column(c).FillWidth().Gap(2).Children(func() {
			ui.Text(c, r.Name).FontSize(13).Bold().TextColor(pal.Text).Grow(1).Shrink(1).MinWidth(0).MaxLines(1).Ellipsis("...")
			ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
				color := pal.TextMuted
				if issueRepo(r) {
					color = pal.Danger
				}
				status := m.scanStatusLabel(r)
				ui.Text(c, status).FontSize(12).TextColor(color).Grow(1).Shrink(1).MinWidth(0).MaxLines(2).Ellipsis("...")
				ui.Text(c, m.Text("discoveryColOpen")+" "+m.openPRCountLabel(r)).FontSize(12).TextColor(pal.TextMuted).Shrink(0).NoWrap()
			})
			if summary := m.rowOverrideSummary(row); summary != "" {
				ui.Text(c, summary).FontSize(11.5).TextColor(pal.TextDim).MaxLines(1).Ellipsis("...")
			}
			if issueRepo(r) && r.ErrorCode != nil {
				ui.Text(c, m.discoveryReadError(*r.ErrorCode)).FontSize(11.5).TextColor(pal.Danger)
			}
		})
		return
	}
	ui.Row(c).FillWidth().Gap(inventoryCellGap).AlignItems(ui.Center).Children(func() {
		ui.Column(c).Grow(1).Shrink(1).MinWidth(0).Gap(1).Children(func() {
			ui.Text(c, r.Name).FontSize(13).Bold().TextColor(pal.Text).MaxLines(1).Ellipsis("...")
			if summary := m.rowOverrideSummary(row); summary != "" {
				ui.Text(c, summary).FontSize(11.5).TextColor(pal.TextDim).MaxLines(1).Ellipsis("...")
			}
		})
		if full {
			source := m.inventorySourceLabel(r)
			ui.Text(c, source).FontSize(12).TextColor(pal.TextMuted).Width(inventorySourceWidth).Shrink(0).MaxLines(1).Ellipsis("...").Tooltip(source)
		}
		statusColor := pal.TextMuted
		if issueRepo(r) {
			statusColor = pal.Danger
		}
		status := m.scanStatusLabel(r)
		ui.Column(c).Width(inventoryScanWidth).Shrink(0).Gap(1).Children(func() {
			ui.Text(c, status).FontSize(12).TextColor(statusColor).MaxLines(2).Ellipsis("...").Tooltip(status)
			if issueRepo(r) && r.ErrorCode != nil {
				ui.Text(c, m.discoveryReadError(*r.ErrorCode)).FontSize(11.5).TextColor(pal.Danger)
			}
		})
		open := m.openPRCountLabel(r)
		openColor := pal.TextMuted
		if open != "—" {
			openColor = pal.Text
		}
		ui.Text(c, open).FontSize(13).Bold().TextColor(openColor).Width(inventoryOpenWidth).Shrink(0).MaxLines(1).Tooltip(m.Text("discoveryColOpen"))
	})
}

func (m *Model) stagedRowCells(c *ui.Context, pal palette, row repoRow, full, singleLine bool) {
	status := m.Text("discovery_pending_discovery") + " · " + m.Text("discovery_not_attempted")
	if !singleLine {
		ui.Column(c).FillWidth().Gap(2).Children(func() {
			ui.Text(c, row.Name).FontSize(13).Bold().TextColor(pal.Text).Grow(1).Shrink(1).MinWidth(0).MaxLines(1).Ellipsis("...")
			ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Text(c, status).FontSize(12).TextColor(pal.TextMuted).Grow(1).Shrink(1).MinWidth(0).MaxLines(2).Ellipsis("...")
				ui.Text(c, m.Text("discoveryColOpen")+" —").FontSize(12).TextColor(pal.TextMuted).Shrink(0).NoWrap()
			})
			ui.Text(c, m.Text("repoPreview")).FontSize(11.5).TextColor(pal.TextDim).MaxLines(1).Ellipsis("...")
		})
		return
	}
	ui.Row(c).FillWidth().Gap(inventoryCellGap).AlignItems(ui.Center).Children(func() {
		ui.Column(c).Grow(1).Shrink(1).MinWidth(0).Gap(1).Children(func() {
			ui.Text(c, row.Name).FontSize(13).Bold().TextColor(pal.Text).MaxLines(1).Ellipsis("...")
			ui.Text(c, m.Text("repoPreview")).FontSize(11.5).TextColor(pal.TextDim).MaxLines(1).Ellipsis("...")
		})
		if full {
			ui.Text(c, "—").FontSize(12).TextColor(pal.TextMuted).Width(inventorySourceWidth).Shrink(0)
		}
		ui.Column(c).Width(inventoryScanWidth).Shrink(0).Gap(1).Children(func() {
			ui.Text(c, status).FontSize(12).TextColor(pal.TextMuted).MaxLines(2).Ellipsis("...")
		})
		ui.Text(c, "—").FontSize(13).TextColor(pal.TextMuted).Width(inventoryOpenWidth).Shrink(0)
	})
}

func (m *Model) inventoryTableHeader(c *ui.Context, pal palette, full bool) {
	ui.Row(c).FillWidth().Padding(4, 14, 4, 14).Gap(inventoryCellGap).AlignItems(ui.Center).Children(func() {
		ui.Row(c).Grow(1).MinWidth(0).Gap(inventoryCellGap).AlignItems(ui.Center).Children(func() {
			ui.Text(c, m.Text("discoveryColRepo")).FontSize(11.5).Bold().TextColor(pal.TextDim).Grow(1).Shrink(1).MinWidth(0).NoWrap()
			if full {
				ui.Text(c, m.Text("discoveryColSource")).FontSize(11.5).Bold().TextColor(pal.TextDim).Width(inventorySourceWidth).Shrink(0).NoWrap()
			}
			ui.Text(c, m.Text("discoveryColScan")).FontSize(11.5).Bold().TextColor(pal.TextDim).Width(inventoryScanWidth).Shrink(0).NoWrap()
			ui.Text(c, m.Text("discoveryColOpen")).FontSize(11.5).Bold().TextColor(pal.TextDim).Width(inventoryOpenWidth).Shrink(0).NoWrap()
		})
		ui.Box(c).Width(inventoryExpandWidth).Shrink(0)
	})
}

func (m *Model) inventoryList(c *ui.Context, pal palette, d discoveryRead, access []gh.RepoAccess) {
	inv := d.inventory
	progress := m.refreshProgress()
	width, _ := c.Size()
	fullColumns := width >= inventoryFullWidth
	singleLine := width >= inventoryCompactWidth
	sum := inv.Summary
	totals := selectInventory(inv.Repos, inventoryAll, "")
	watchedCount := selectInventory(inv.Repos, inventoryWatched, "").filtered
	showStats := d.err == nil && inv.State != "" && inv.State != "loading" && (len(inv.Repos) > 0 || inv.State == "complete")

	ui.Column(c).FillWidth().Gap(8).Children(func() {
		m.repoAccessPanel(c, access)

		search := func() {
			before := m.repoQuery
			m.searchBox(c, &m.repoQuery, "searchRepos")
			if before != m.repoQuery {
				m.repoShortcutQuery = false
			}
		}
		refresh := func() {
			if uiButtonSmall(c, m.Text("discoveryRefresh"), btnPrimary).Clicked() {
				m.Run(m.rediscover)
			}
		}
		add := func() {
			if uiButtonSmall(c, m.Text("manualAddToggle"), btnSecondary).Clicked() {
				m.manualRepoOpen = !m.manualRepoOpen
			}
		}
		stats := ""
		if showStats {
			stats = fmt.Sprintf(m.Text("discoverySummary"), len(inv.Repos), sum.InScope, sum.Success, totals.issues)
		}
		if singleLine {
			ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Text(c, m.Text("cfgReposSec")).FontSize(14).Bold().TextColor(pal.Text).NoWrap()
				if stats != "" {
					ui.Text(c, stats).FontSize(12.5).TextColor(pal.TextMuted).MaxLines(1).Ellipsis("...")
				}
				ui.Row(c).Grow(1).MinWidth(160).Children(search)
				refresh()
				add()
			})
		} else {
			ui.Column(c).FillWidth().Gap(6).Children(func() {
				ui.Column(c).FillWidth().Gap(2).Children(func() {
					ui.Text(c, m.Text("cfgReposSec")).FontSize(14).Bold().TextColor(pal.Text)
					if stats != "" {
						ui.Text(c, stats).FontSize(12).TextColor(pal.TextMuted)
					}
				})
				ui.Row(c).FillWidth().Children(search)
				ui.Row(c).FillWidth().Gap(8).Wrap().AlignItems(ui.Center).Children(func() {
					refresh()
					add()
				})
			})
		}
		m.addRepository(c, pal)

		if d.err != nil || inv.State != "complete" || len(inv.Repos) == 0 || inv.Paused || inv.Summary.Blocked > 0 && inv.Summary.InScope == inv.Summary.Blocked {
			color := pal.TextMuted
			if d.err != nil || inv.State == "failed" || inv.State == "partial" || inv.Summary.Blocked > 0 {
				color = pal.Danger
			}
			ui.Text(c, m.discoveryState(d)).FontSize(13).Bold().TextColor(color)
		}
		if d.err == nil && progress.RefreshID != "" {
			key := orDefault(progress.State, "queued")
			if key == "complete" && progress.Mode == "discovery_only" && inv.Paused {
				key = "paused_complete"
			}
			ui.Text(c, m.Text("discoveryRefresh")+" · "+m.discoveryLabel(key)).FontSize(12).TextColor(pal.TextMuted)
		}
		if d.err != nil {
			// Retain the draft editor on read failures, never stale server inventory.
			for _, row := range filterRepoRows(repoRows(m.cfgForm, nil), m.repoQuery) {
				if edit := m.repoEditor(c, pal, row); edit != nil {
					edit()
					break
				}
			}
			return
		}
		if d.updating && inv.State != "loading" {
			ui.Text(c, m.Text("discoveryUpdating")).FontSize(12).TextColor(pal.TextMuted)
		}
		if inv.ConfigRevision != "" && inv.ConfigRevision != m.cfgRevision {
			ui.Text(c, m.Text("discoverySync")).FontSize(13).TextColor(pal.Accent)
		}
		if showStats {
			counts := []int{watchedCount, len(inv.Repos), totals.excluded, totals.issues}
			ui.Row(c).FillWidth().Wrap().Gap(6).AlignItems(ui.Center).Children(func() {
				for i, key := range []string{"discoveryWatched", "discoveryKnown", "discoveryExcluded", "discoveryIssues"} {
					if uiButtonChoice(c, fmt.Sprintf("%s %d", m.Text(key), counts[i]), m.inventoryFilter == i).Clicked() {
						m.inventoryFilter = i
					}
				}
				if totals.excluded > 0 {
					ui.Text(c, fmt.Sprintf(m.Text("discoverySkipSummary"), totals.excluded, totals.forks, totals.archived)).FontSize(12).TextColor(pal.TextMuted)
					if uiButtonSmall(c, m.Text("discoveryWhy"), btnSecondary).Clicked() {
						m.inventoryFilter = inventoryExcluded
					}
				}
			})
		}
		filter := m.inventoryFilter
		s := selectInventory(inv.Repos, filter, m.repoQuery)
		// Join the editable rows by key. Drafts affect search and preview filters,
		// never the server's live coverage or exclusion totals.
		known := map[string]bool{}
		names := make([]string, 0, len(inv.Repos))
		for _, r := range inv.Repos {
			names = append(names, r.Name)
			known[store.RepoKey(r.Name)] = true
		}
		editors := map[string]repoRow{}
		var staged []repoRow
		for _, row := range repoRows(m.cfgForm, names) {
			key := store.RepoKey(row.Name)
			editors[key] = row
			if known[key] || !stagedMatches(row, m.inventoryFilter) {
				continue
			}
			s.filtered++
			if strings.Contains(key, store.RepoKey(m.repoQuery)) {
				staged = append(staged, row)
			}
		}
		matches := len(s.rows) + len(staged)
		if strings.TrimSpace(m.repoQuery) != "" {
			ui.Text(c, fmt.Sprintf(m.Text("discoveryMatches"), matches, s.filtered)).FontSize(12).TextColor(pal.TextMuted)
		}
		if matches == 0 && len(editors) > 0 {
			ui.Row(c).Wrap().Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Text(c, m.Text("noMatches")).FontSize(13).TextColor(pal.TextMuted)
				if m.inventoryFilter != inventoryAll && uiButtonSmall(c, m.Text("discoverySearchAll"), btnSecondary).Clicked() {
					m.inventoryFilter = inventoryAll
				}
				if uiButtonSmall(c, m.Text("clearFilters"), btnSecondary).Clicked() {
					m.clearRepoQuery()
				}
			})
		}
		ui.Column(c).FillWidth().Gap(0).Children(func() {
			if len(staged) > 0 {
				ui.Text(c, fmt.Sprintf(m.Text("discoveryPreviewRows"), len(staged))).FontSize(12).TextColor(pal.TextMuted).Padding(4, 0, 2, 14)
			}
			if singleLine && matches > 0 {
				m.inventoryTableHeader(c, pal, fullColumns)
			}
			var action func()
			for _, row := range staged {
				key := store.RepoKey(row.Name)
				openKey := "inventory:" + key
				if strings.HasPrefix(m.focusConfigKey, "repos."+key+".") {
					m.SetExpanded(openKey, true)
				}
				expanded := m.IsExpanded(openKey) || len(row.ConfigIndices) > 1
				row := row
				m.inventoryRowShell(c, pal, openKey, row.Name, expanded, singleLine, func() {
					m.stagedRowCells(c, pal, row, fullColumns, singleLine)
				}, func() {
					if edit := m.repoEditor(c, pal, row); edit != nil {
						action = edit
					}
				})
			}
			accessByKey := map[string]gh.RepoAccess{}
			for _, a := range access {
				accessByKey[store.RepoKey(a.Repo)] = a
			}
			for _, r := range s.rows {
				key := store.RepoKey(r.Name)
				row := editors[key]
				row.Inventory = true
				openKey := "inventory:" + key
				// Keep the editor mounted after cfgField consumes the one-shot focus request.
				if strings.HasPrefix(m.focusConfigKey, "repos."+key+".") {
					m.SetExpanded(openKey, true)
				}
				expanded := m.IsExpanded(openKey) || len(row.ConfigIndices) > 1
				r := r
				m.inventoryRowShell(c, pal, openKey, r.Name, expanded, singleLine, func() {
					m.inventoryRowCells(c, pal, r, row, fullColumns, singleLine)
				}, func() {
					if !r.InScope && row.Mode == store.RepoWatchInherit && len(row.ConfigIndices) < 2 {
						ui.Row(c).FillWidth().Children(func() {
							if uiButtonSmall(c, m.Text("discoverySetAlways"), btnSecondary).Clicked() {
								m.applyRepoWatchMode(m.ensureRepoConfig(row), 1)
								m.SetExpanded(openKey, true)
							}
						})
					}
					if m.cfgDirty && inv.ConfigRevision == m.cfgRevision && row.Mode != r.WatchMode && r.WatchMode != "" && len(row.ConfigIndices) < 2 {
						ui.Row(c).FillWidth().Wrap().Gap(8).AlignItems(ui.Center).Children(func() {
							ui.Text(c, m.Text("discoveryCurrent")+": "+m.modeLabel(r.WatchMode)+"   ·   "+m.Text("discoveryAfter")+": "+m.modeLabel(row.Mode)).FontSize(12).TextColor(pal.Accent)
							if uiButtonSmall(c, m.Text("discoveryUndo"), btnSecondary).Clicked() {
								action = func() { m.undoMode(row, r.WatchMode) }
							}
						})
					}
					m.inventoryDetails(c, pal, r)
					if a, ok := accessByKey[key]; ok {
						m.repoAccessPanel(c, []gh.RepoAccess{a})
					}
					if edit := m.repoEditor(c, pal, row); edit != nil {
						action = edit
					}
				})
			}
			if action != nil {
				action()
			}
		})
	})
}

func stagedMatches(row repoRow, filter int) bool {
	if filter == inventoryAll {
		return true
	}
	if len(row.ConfigIndices) > 1 || !store.ValidRepoName(row.Name) {
		return filter == inventoryIssues
	}
	// An inherited rule has no known scope until discovery confirms it.
	return filter == inventoryWatched && row.Mode == store.RepoWatchInclude ||
		filter == inventoryExcluded && row.Mode == store.RepoWatchExclude
}

func (m *Model) modeLabel(mode string) string {
	switch mode {
	case store.RepoWatchInclude:
		return m.Text("repoWatchInclude")
	case store.RepoWatchExclude:
		return m.Text("repoWatchExclude")
	case store.RepoWatchInherit:
		return m.Text("repoWatchInherit")
	default:
		return m.Text("discovery_config_conflict")
	}
}

func (m *Model) repoOverrideSummary(repo store.RepoConfig) string {
	if !repo.HasReviewOverrides() {
		return ""
	}
	var parts []string
	if repo.Model != "" {
		parts = append(parts, repo.Model)
	}
	if repo.Effort != "" {
		parts = append(parts, m.effortValueLabel(repo.Effort))
	}
	if repo.Intensity != "" {
		parts = append(parts, m.intensityValueLabel(repo.Intensity))
	}
	if repo.Plan != "" {
		parts = append(parts, m.planValueLabel(repo.Plan))
	}
	if repo.Language != "" {
		parts = append(parts, repo.Language)
	}
	if repo.Timeout != "" {
		parts = append(parts, repo.Timeout)
	}
	if repo.IdleTimeout != "" {
		parts = append(parts, repo.IdleTimeout)
	}
	if repo.TokensPerDay > 0 {
		parts = append(parts, store.FormatTokenCount(repo.TokensPerDay)+"/d")
	}
	if repo.MaxLines > 0 {
		parts = append(parts, m.Text("qMaxLines")+" "+intToStr(repo.MaxLines))
	}
	if repo.InlineMinSeverity != "" {
		parts = append(parts, m.Text("inlineMinSeverityLabel")+" "+m.inlineMinSeverityLabel(repo.InlineMinSeverity))
	}
	if repo.AutoPost != nil {
		if *repo.AutoPost {
			parts = append(parts, m.Text("repoAutoPostSummaryOn"))
		} else {
			parts = append(parts, m.Text("repoAutoPostSummaryOff"))
		}
	}
	return strings.Join(parts, " · ")
}

func (m *Model) undoMode(row repoRow, mode string) {
	repo := m.ensureRepoConfig(row)
	repo.SetWatchMode(mode)
	if mode == store.RepoWatchInherit && store.FindRepo(m.cfgBase, row.Name) == nil && !repo.HasReviewOverrides() && row.Index >= 0 {
		m.deleteRepoRule(row.Index)
	}
	m.stageConfigEdit()
}

func (m *Model) inventoryTags(tokens []string) string {
	labels := make([]string, 0, len(tokens))
	for _, token := range tokens {
		if token == "fork" {
			labels = append(labels, "Fork")
			continue
		}
		if token == "owner" {
			labels = append(labels, m.Text("cfgOwners"))
			continue
		}
		labels = append(labels, m.discoveryLabel(token))
	}
	return orDefault(strings.Join(labels, ", "), "—")
}

func (m *Model) inventorySourceLabel(r api.WatchRepo) string {
	return m.inventoryTags(r.Sources)
}

func (m *Model) inventoryDetails(c *ui.Context, pal palette, r api.WatchRepo) {
	line := func(text string) { ui.Text(c, text).FontSize(12).TextColor(pal.TextMuted) }
	line(fmt.Sprintf(m.Text("discoveryFacts"), m.inventoryTags(r.Sources), m.inventoryTags(r.Flags), m.modeLabel(r.WatchMode)))
	if !r.InScope && r.ScopeReason != "" {
		line(m.discoveryLabel(r.ScopeReason))
	}
	line(fmt.Sprintf(m.Text("repoAccessOperations"), m.Text("repoAccess_"+orDefault(r.ReadPulls, "undetermined")), m.Text("repoAccess_"+orDefault(r.WriteReview, "undetermined"))))
	line(fmt.Sprintf(m.Text("discoveryTimes"), watchTime(r.LastSuccessAt), watchTime(r.NextRetryAt)))
	if r.ErrorCode != nil {
		ui.Text(c, m.discoveryReadError(*r.ErrorCode)).FontSize(12).TextColor(pal.Danger)
	}
	if r.AutoHoldReason != "" {
		ui.Text(c, m.Text("discoveryHeld")+": "+m.discoveryLabel(r.AutoHoldReason)).FontSize(12).TextColor(pal.Danger)
	}
}

func (m *Model) ownerPanel(c *ui.Context, pal palette, d discoveryRead) {
	if d.err != nil {
		ui.Text(c, m.discoveryState(d)).TextColor(pal.Danger)
		return
	}
	inv := d.inventory
	user := m.Text("serviceUnknownVersion")
	if inv.Login != "" {
		user = "@" + inv.Login
	}
	ui.Column(c).FillWidth().Gap(6).Children(func() {
		ui.Text(c, fmt.Sprintf(m.Text("cfgGitHubActive"), user)).FontSize(14).Bold().TextColor(pal.Text)
		ui.Text(c, m.discoveryState(d)).FontSize(12).TextColor(pal.TextMuted)
		if m.cfgForm.WatchWhoIdx == 0 && strings.HasSuffix(strings.ToLower(inv.Login), "[bot]") {
			ui.Text(c, m.Text("discoveryBot")).TextColor(pal.Danger)
		}
		for _, o := range inv.Owners {
			ui.Text(c, fmt.Sprintf(m.Text("discoveryOwner"), o.Name, m.discoveryLabel(o.State), watchTime(o.LastCompleteAt))).FontSize(13).TextColor(pal.Text)
			if o.Persistence == "failed" {
				ui.Text(c, m.Text("discovery_persistence_failed")).TextColor(pal.Danger)
			}
			for _, code := range o.Errors {
				ui.Text(c, m.discoveryReadError(code)).FontSize(12).TextColor(pal.Danger)
			}
		}
	})
}

func (m *Model) deleteRepoRule(idx int) {
	key := store.RepoKey(m.cfgForm.Repos[idx].Name)
	delete(m.repoMoreOpen, key)
	delete(m.cfgForm.RepoTokenInputs, key)
	delete(m.cfgForm.RepoMaxLinesInputs, key)
	delete(m.repoResolutions, key)
	m.cfgForm.Repos = slices.Delete(m.cfgForm.Repos, idx, idx+1)
	m.repoChoices = nil
}

func (m *Model) removeDialog(c *ui.Context) {
	repo := *m.removeRepo
	pal := pal(c)
	open := true
	ui.DialogBase(c, &open, func(backdrop, panel ui.Element) {
		applyDialogChrome(backdrop, panel, pal)
		width, _ := c.Size()
		panel.Width(min(465, max(1, width-32)))
		ui.Column(c).FillWidth().Gap(10).Padding(16).Children(func() {
			ui.Text(c, m.Text("discoveryRemove")+" "+repo.Name).Bold().TextColor(pal.Text)
			ui.Text(c, m.Text("discoveryLose")).TextColor(pal.Danger)
			if owner, _, ok := strings.Cut(strings.TrimSpace(repo.Name), "/"); ok && m.cfgForm.repoWatchConfig().HasOwner(owner) {
				ui.Text(c, m.Text("repoRemovalInherit")).FontSize(12).TextColor(pal.TextMuted)
			} else {
				ui.Text(c, m.Text("repoRemovalOutside")).FontSize(12).TextColor(pal.TextMuted)
			}
			ui.Text(c, m.Text("discoveryKeep")).FontSize(12).TextColor(pal.TextMuted)
			ui.Text(c, m.Text("discoveryRemoveStaged")).FontSize(12).TextColor(pal.TextMuted)
			items := [][2]string{{"subModel", repo.Model}, {"cfgEffort", repo.Effort}}
			if repo.Intensity != "" {
				items = append(items, [2]string{"cfgIntensity", m.intensityValueLabel(repo.Intensity)})
			}
			if repo.Plan != "" {
				items = append(items, [2]string{"cfgPlan", m.planValueLabel(repo.Plan)})
			}
			if repo.Language != "" {
				items = append(items, [2]string{"cfgLanguage", repo.Language})
			}
			if repo.Timeout != "" {
				items = append(items, [2]string{"cfgTimeout", repo.Timeout})
			}
			if repo.IdleTimeout != "" {
				items = append(items, [2]string{"qIdleTimeout", repo.IdleTimeout})
			}
			if repo.TokensPerDay > 0 {
				items = append(items, [2]string{"quotaTokensDay", formatEditableTokenBudget(repo.TokensPerDay)})
			}
			if repo.MaxLines > 0 {
				items = append(items, [2]string{"qMaxLines", intToStr(repo.MaxLines)})
			}
			if repo.InlineMinSeverity != "" {
				items = append(items, [2]string{"inlineMinSeverityLabel", m.inlineMinSeverityLabel(repo.InlineMinSeverity)})
			}
			if repo.AutoPost != nil {
				val := m.Text("cfgOff")
				if *repo.AutoPost {
					val = m.Text("cfgOn")
				}
				items = append(items, [2]string{"repoAutoPostLabel", val})
			}
			for _, item := range items {
				ui.Text(c, m.Text(item[0])+": "+orDefault(item[1], "—")).TextColor(pal.Text)
			}
			ui.Row(c).FillWidth().Gap(8).Children(func() {
				ui.Spacer(c)
				if uiButton(c, m.Text("cancel"), btnSecondary).Clicked() {
					open = false
				}
				if uiButton(c, m.Text("cfgDelete"), btnDangerSolid).Clicked() && open {
					idx := slices.IndexFunc(m.cfgForm.Repos, func(r store.RepoConfig) bool { return store.EqualRepoConfig(r, repo) })
					if idx >= 0 {
						m.deleteRepoRule(idx)
						m.stageConfigEdit()
					}
					open = false
				}
			})
		})
	})
	if !open {
		m.removeRepo = nil
	}
}

func (m *Model) discoverySetup(online bool, snap api.ConfigSnapshot, rows []repoRow) setupStep {
	step := setupStep{Key: "setupRepo", Go: suggestRepos}
	if len(snap.Issues) > 0 || len(store.ConfigIssues(snap.Config)) > 0 {
		step.Detail = m.Text("discoverySetupInvalid")
		return step
	}
	owners := len(snap.Config.Watch.Owners) > 0
	explicit := slices.ContainsFunc(snap.Config.Repos, func(r store.RepoConfig) bool { return r.EffectiveWatchMode() == store.RepoWatchInclude })
	watched := slices.ContainsFunc(rows, func(r repoRow) bool { return r.Watched })
	d := m.discoverySnapshot()
	inv := d.inventory
	switch {
	case !owners && !explicit && !watched:
		step.Detail = m.Text("setupRepo")
	case !online:
		step.Detail = m.Text("serviceOffline")
	case missingWatchRoute(d.err):
		step.Done = watched || explicit || owners
	case d.err != nil:
		step.Detail = m.Text("discoverySetupFailed")
	case inv.State == "" && !owners && (explicit || watched):
		step.Done = true
	case inv.State == "" || inv.State == "loading" || snap.Revision != "" && inv.ConfigRevision != snap.Revision:
		step.Detail = m.Text("discoverySetupPending")
	case inv.State == "failed" || inv.Summary.InScope > 0 && inv.Summary.InScope == inv.Summary.Blocked:
		step.Detail = m.Text("discoverySetupFailed")
	case inv.State == "complete":
		step.Done = true
		step.Detail = fmt.Sprintf(m.Text("discoverySetupOK"), len(inv.Repos))
	case inv.Paused:
		step.Detail = m.Text("discoveryPaused")
	default:
		step.Detail = m.Text("discoverySetupPartial")
	}
	return step
}

// Only the owner source on this repository proves listing.
func listingFacts(row api.WatchRepo) watch.RepoFacts {
	return watch.RepoFacts{Listed: slices.Contains(row.Sources, "owner"), Fork: slices.Contains(row.Flags, "fork"),
		Disabled: slices.Contains(row.Flags, "disabled"), Archived: slices.Contains(row.Flags, "archived")}
}

// Resolve inheritance even for explicit rules so switching back is predictable.
func (m *Model) inheritedRepoReason(name string) string {
	d := m.discoverySnapshot()
	inv := d.inventory
	var facts watch.RepoFacts
	if d.err == nil && !d.updating && (inv.State == "complete" || inv.State == "partial") && inv.ConfigRevision != "" && inv.ConfigRevision == m.cfgRevision {
		owner, _, _ := strings.Cut(name, "/")
		complete := false
		for _, source := range inv.Owners {
			if strings.EqualFold(source.Name, owner) {
				complete = source.State == "complete"
				break
			}
		}
		for _, row := range inv.Repos {
			if !strings.EqualFold(row.Name, name) {
				continue
			}
			if row.Stale {
				complete = false
				break
			}
			facts = listingFacts(row)
			facts.History = slices.Contains(row.Sources, "open_work") || row.ScopeReason == "not_listed"
			facts.Invitation = slices.Contains(row.Sources, "invitation")
			if row.ScopeReason == "retained_blocked" {
				facts.Blocked, facts.PreviouslyInScope = true, true
			}
			break
		}
		facts.Authoritative = complete
	}
	return watch.ResolveRepoScope(store.Config{Watch: m.cfgForm.repoWatchConfig()}, name, facts).ScopeReason
}

func (m *Model) repoWatchImpact(name, mode, reason string) string {
	owner, _, _ := strings.Cut(name, "/")
	switch mode {
	case store.RepoWatchInclude:
		text := m.Text("watchPoll")
		if reason == "owner_unconfigured" {
			text += "\n" + fmt.Sprintf(m.Text("watchStop"), owner)
		}
		return text
	case store.RepoWatchExclude:
		return m.Text("watchKeep")
	}
	switch reason {
	case "owner":
		return fmt.Sprintf(m.Text("watchVia"), owner)
	case "owner_unconfigured":
		return fmt.Sprintf(m.Text("watchOutside"), owner)
	case "fork", "archived", "disabled", "not_listed", "invitation_only":
		return fmt.Sprintf(m.Text("watchSkipped"), m.discoveryLabel(reason))
	case "retained_blocked", "config_conflict":
		return m.discoveryLabel(reason)
	default:
		return m.Text("watchPending")
	}
}
