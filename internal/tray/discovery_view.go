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

func (m *Model) inventoryRowShell(c *ui.Context, pal palette, name string, cells func()) {
	openKey := "inventory:" + store.RepoKey(name)
	expanded := m.IsExpanded(openKey)
	ui.Column(c).Key(openKey).FillWidth().Children(func() {
		line := ui.Row(c).FillWidth().PaddingX(14).Gap(inventoryCellGap).AlignItems(ui.Center).MinHeight(inventoryRowMinHeight)
		line.Draw(func(p *ui.Painter, r ui.Rect) {
			bg := pal.Surface
			if expanded {
				bg = pal.AccentSoft
			} else if line.Hovered() {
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
	})
}

func (m *Model) inventoryRowStatus(r api.WatchRepo) (label string, issue bool) {
	label = m.Text("discoveryWatched")
	if !r.InScope {
		label = m.Text("discoveryExcluded")
	}
	switch {
	case r.ScopeReason == "config_conflict":
		return m.Text("discovery_config_conflict"), true
	case repoHasPendingInvite(r):
		return m.Text("repoAccess_pending_invitation"), true
	case scanDenied(r):
		return m.Text("discovery_blocked"), true
	case r.WriteReview == "no_access":
		return m.Text("overviewWriteDenied"), true
	case r.ScopeReason == "pending_discovery":
		return m.Text("overviewUnknown"), false
	case r.InScope && r.Scan != "success":
		return m.discoveryLabel(orDefault(r.Scan, "not_attempted")), issueRepo(r)
	case r.InScope && r.Stale:
		return m.Text("discovery_stale"), true
	case issueRepo(r):
		return label + " · " + m.Text("discoveryIssues"), true
	default:
		return label, false
	}
}

func (m *Model) inventoryRowCells(c *ui.Context, pal palette, r api.WatchRepo, row repoRow, singleLine bool) {
	status, issue := m.inventoryRowStatus(r)
	statusColor := pal.TextMuted
	if issue {
		statusColor = pal.Danger
	}
	open := m.openPRCountLabel(r)
	if m.repoSelection == store.RepoKey(r.Name) {
		open = "—" // The selected row's count is shown in its detail pane.
	}
	name := func() {
		ui.Text(c, r.Name).FontSize(13).Bold().TextColor(pal.Text).MaxLines(1).Ellipsis("...")
		if row.Index >= 0 && row.Index < len(m.cfgForm.Repos) {
			if summary := m.repoOverrideSummary(m.cfgForm.Repos[row.Index]); summary != "" {
				ui.Text(c, summary).FontSize(11.5).TextColor(pal.TextDim).MaxLines(1).Ellipsis("...")
			}
		}
	}
	if !singleLine {
		ui.Column(c).FillWidth().Gap(2).Children(func() {
			name()
			ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Text(c, status).FontSize(12).TextColor(statusColor).Grow(1).MinWidth(0).MaxLines(2).Ellipsis("...")
				if open != "—" {
					ui.Text(c, m.Text("discoveryColOpen")+" "+open).FontSize(12).TextColor(pal.TextMuted).Shrink(0).NoWrap()
				}
			})
		})
		return
	}
	ui.Row(c).FillWidth().Gap(inventoryCellGap).AlignItems(ui.Center).Children(func() {
		ui.Column(c).Grow(1).MinWidth(0).Children(name)
		ui.Text(c, status).FontSize(12).TextColor(statusColor).Width(inventoryScanWidth).Shrink(0).MaxLines(2).Ellipsis("...").Tooltip(status)
		openColor := pal.TextMuted
		if open != "—" {
			openColor = pal.Text
		}
		ui.Text(c, open).FontSize(13).Bold().TextColor(openColor).Width(inventoryOpenWidth).Shrink(0).MaxLines(1).Tooltip(m.Text("discoveryColOpen"))
	})
}

func (m *Model) stagedRowCells(c *ui.Context, pal palette, row repoRow, singleLine bool) {
	status := m.Text("inventoryNotInSnapshot") + " → " + m.modeLabel(row.Mode)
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
		ui.Column(c).Width(inventoryScanWidth).Shrink(0).Gap(1).Children(func() {
			ui.Text(c, status).FontSize(12).TextColor(pal.TextMuted).MaxLines(2).Ellipsis("...")
		})
		ui.Text(c, "—").FontSize(13).TextColor(pal.TextMuted).Width(inventoryOpenWidth).Shrink(0)
	})
}

func (m *Model) inventoryTableHeader(c *ui.Context, pal palette) {
	ui.Row(c).FillWidth().Padding(4, 14, 4, 14).Gap(inventoryCellGap).AlignItems(ui.Center).Children(func() {
		ui.Row(c).Grow(1).MinWidth(0).Gap(inventoryCellGap).AlignItems(ui.Center).Children(func() {
			ui.Text(c, m.Text("discoveryColRepo")).FontSize(11.5).Bold().TextColor(pal.TextDim).Grow(1).Shrink(1).MinWidth(0).NoWrap()
			ui.Text(c, m.Text("inventoryStatus")).FontSize(11.5).Bold().TextColor(pal.TextDim).Width(inventoryScanWidth).Shrink(0).NoWrap()
			ui.Text(c, m.Text("discoveryColOpen")).FontSize(11.5).Bold().TextColor(pal.TextDim).Width(inventoryOpenWidth).Shrink(0).NoWrap()
		})
		ui.Box(c).Width(inventoryExpandWidth).Shrink(0)
	})
}

func accessMatchesInventoryRepo(access gh.RepoAccess, repo api.WatchRepo) bool {
	key := store.RepoKey(repo.Name)
	return key != "" && (key == store.RepoKey(access.Repo) || key == store.RepoKey(access.RenamedTo))
}

func (m *Model) inventoryList(c *ui.Context, pal palette, d discoveryRead, access []gh.RepoAccess, split bool) {
	inv := d.inventory
	progress := m.refreshProgress()
	width, _ := c.Size()
	singleLine := !split && width >= inventoryCompactWidth
	totals := selectInventory(inv.Repos, inventoryAll, "")
	watchedCount := len(inv.Repos) - totals.excluded
	showStats := d.err == nil && inv.State != "" && inv.State != "loading" && (len(inv.Repos) > 0 || inv.State == "complete")

	ui.Column(c).FillWidth().Gap(8).Children(func() {
		var shownAccess map[string]bool
		if !split {
			// Inventory rows already surface their access state and open the repair view.
			// Keep the legacy panel only for access records with no inventory row.
			var unmatched []gh.RepoAccess
			for _, st := range access {
				if d.err == nil && slices.ContainsFunc(inv.Repos, func(r api.WatchRepo) bool {
					return accessMatchesInventoryRepo(st, r) && repoAccessActionable(st) &&
						len(selectInventory([]api.WatchRepo{r}, m.inventoryFilter, m.repoQuery).rows) > 0
				}) {
					continue
				}
				unmatched = append(unmatched, st)
				if repoAccessActionable(st) {
					if shownAccess == nil {
						shownAccess = map[string]bool{}
					}
					shownAccess[store.RepoKey(st.Repo)] = true
				}
			}
			m.repoAccessPanel(c, unmatched)
		}

		search := func() {
			before := m.repoQuery
			m.searchBox(c, &m.repoQuery, "searchRepos")
			if before != m.repoQuery {
				m.repoShortcutQuery = false
			}
		}
		refresh := func() {
			if uiButtonSmall(c, m.Text("discoveryRefresh"), btnSecondary).Clicked() {
				m.Run(m.rediscover)
			}
		}
		add := func() {
			if uiButtonSmall(c, m.Text("manualAddToggle"), btnPrimary).Clicked() {
				m.manualRepoOpen = !m.manualRepoOpen
			}
		}
		if singleLine {
			ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Text(c, m.Text("cfgReposSec")).FontSize(14).Bold().TextColor(pal.Text).NoWrap()
				ui.Row(c).Grow(1).MinWidth(160).Children(search)
				add()
				refresh()
			})
		} else {
			ui.Column(c).FillWidth().Gap(6).Children(func() {
				ui.Text(c, m.Text("cfgReposSec")).FontSize(14).Bold().TextColor(pal.Text)
				ui.Row(c).FillWidth().Children(search)
				ui.Row(c).FillWidth().Gap(8).Wrap().AlignItems(ui.Center).Children(func() {
					add()
					refresh()
				})
			})
		}
		m.addRepositoryWith(c, pal, d, shownAccess)

		if d.err != nil || inv.State != "complete" || len(inv.Repos) == 0 || inv.Paused || inv.Summary.Blocked > 0 && inv.Summary.InScope == inv.Summary.Blocked {
			color := pal.TextMuted
			if d.err != nil || inv.State == "failed" || inv.State == "partial" || inv.Summary.Blocked > 0 {
				color = pal.Danger
			}
			ui.Text(c, m.discoveryState(d)).FontSize(13).Bold().TextColor(color)
		}
		if d.err == nil && progress.RefreshID != "" && (progress.State != "complete" || inv.Paused) {
			key := orDefault(progress.State, "queued")
			if key == "complete" && progress.Mode == "discovery_only" && inv.Paused {
				key = "paused_complete"
			}
			ui.Text(c, m.Text("discoveryRefresh")+" · "+m.discoveryLabel(key)).FontSize(12).TextColor(pal.TextMuted)
		}
		if d.err != nil {
			m.repoListRows(c, pal, filterRepoRows(repoRows(m.cfgForm, nil), m.repoQuery))
			return
		}
		if d.updating && inv.State != "loading" {
			ui.Text(c, m.Text("discoveryUpdating")).FontSize(12).TextColor(pal.TextMuted)
		}
		if inv.ConfigRevision != "" && inv.ConfigRevision != m.cfgRevision {
			ui.Text(c, m.Text("discoverySync")).FontSize(13).TextColor(pal.Accent)
		}
		if d.err == nil && inv.LastFullCoverageAt != nil {
			ui.Text(c, fmt.Sprintf(m.Text("inventoryLastCoverage"), watchTime(inv.LastFullCoverageAt))).FontSize(12).TextColor(pal.TextMuted)
		}
		if showStats {
			counts := []int{watchedCount, len(inv.Repos), totals.excluded, totals.issues}
			ui.Row(c).FillWidth().Wrap().Gap(6).AlignItems(ui.Center).Children(func() {
				for i, key := range []string{"discoveryWatched", "discoveryKnown", "discoveryExcluded", "discoveryIssues"} {
					label := fmt.Sprintf("%s %d", m.Text(key), counts[i])
					if uiButtonChoice(c, label, m.inventoryFilter == i).Clicked() {
						m.inventoryFilter = i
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
		savedMode := func(name string) string {
			if repo := store.FindRepo(m.cfgBase, name); repo != nil {
				return repo.EffectiveWatchMode()
			}
			return ""
		}
		liveModeChange := func(r api.WatchRepo) bool {
			row := editors[store.RepoKey(r.Name)]
			return m.cfgDirty && m.cfgRevision != "" && inv.ConfigRevision == m.cfgRevision &&
				len(row.ConfigIndices) < 2 && store.ValidRepoName(r.Name) && r.ScopeReason != "config_conflict" && row.Mode != savedMode(r.Name)
		}
		pending := 0
		for _, r := range s.rows {
			if liveModeChange(r) {
				pending++
			}
		}
		ui.Column(c).FillWidth().Gap(0).Children(func() {
			if len(staged) > 0 {
				ui.Text(c, fmt.Sprintf(m.Text("discoveryPreviewRows"), len(staged))).FontSize(12).Bold().TextColor(pal.Accent).Padding(4, 0, 2, 14)
			}
			for _, row := range staged {
				m.inventoryRowShell(c, pal, row.Name, func() {
					m.stagedRowCells(c, pal, row, singleLine)
				})
			}
			if pending > 0 {
				ui.Text(c, m.Text("inventoryPendingMode")).FontSize(12).Bold().TextColor(pal.Accent).Padding(4, 0, 2, 14)
			}
			for _, r := range s.rows {
				if !liveModeChange(r) {
					continue
				}
				m.inventoryRowShell(c, pal, r.Name, func() {
					ui.Column(c).FillWidth().Gap(2).Children(func() {
						ui.Text(c, r.Name).FontSize(13).Bold().TextColor(pal.Text)
						ui.Text(c, m.modeLabel(savedMode(r.Name))+" → "+m.modeLabel(editors[store.RepoKey(r.Name)].Mode)).FontSize(12).TextColor(pal.Accent)
					})
				})
			}
			if singleLine && len(s.rows) > pending {
				m.inventoryTableHeader(c, pal)
			}
			for _, r := range s.rows {
				if liveModeChange(r) {
					continue
				}
				m.inventoryRowShell(c, pal, r.Name, func() {
					m.inventoryRowCells(c, pal, r, editors[store.RepoKey(r.Name)], singleLine)
				})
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
	case "":
		return m.Text("repoOwnerDiscoveredMode")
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
	if len(repo.GeneratedGlobs) > 0 {
		parts = append(parts, fmt.Sprintf("%s (%d)", m.Text("repoGeneratedGlobsLabel"), len(repo.GeneratedGlobs)))
	}
	return strings.Join(parts, " · ")
}

func (m *Model) undoMode(row repoRow, mode string) {
	if mode == "" {
		if len(store.RepoIndices(m.cfgBase, row.Name)) == 0 && row.Index >= 0 && row.Index < len(m.cfgForm.Repos) && !m.cfgForm.Repos[row.Index].HasReviewOverrides() {
			m.deleteRepoRule(row.Index)
		} else if row.Index >= 0 && row.Index < len(m.cfgForm.Repos) {
			m.cfgForm.Repos[row.Index].SetWatchMode("")
		}
		m.stageConfigEdit()
		return
	}
	repo := m.ensureRepoConfig(row)
	repo.SetWatchMode(mode)
	m.stageConfigEdit()
}

func (m *Model) inventoryTags(tokens []string) string {
	labels := make([]string, 0, len(tokens))
	for _, token := range tokens {
		if token == "fork" {
			labels = append(labels, "Fork")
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
	line(m.scanProgress(r, m.discoverySnapshot()))
	if r.ErrorCode != nil {
		ui.Text(c, m.discoveryReadError(*r.ErrorCode)).FontSize(12).TextColor(pal.Danger)
	}
}

func (m *Model) moveRepoGroups(oldKey, newKey string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, group := range []string{"model", "resources", "inline"} {
		id := "repo-advanced:" + oldKey + ":" + group
		open := m.expanded[id]
		delete(m.expanded, id)
		if newKey != "" && open {
			m.expanded["repo-advanced:"+newKey+":"+group] = true
		}
	}
}

func (m *Model) deleteRepoRule(idx int) {
	key := store.RepoKey(m.cfgForm.Repos[idx].Name)
	m.moveRepoGroups(key, "")
	delete(m.repoChoices, key)
	m.clearRepoOverrides(key)
	m.cfgForm.Repos = slices.Delete(m.cfgForm.Repos, idx, idx+1)
}

func (m *Model) clearRepoOverrides(key string) {
	delete(m.cfgForm.RepoTokenInputs, key)
	delete(m.cfgForm.RepoMaxLinesInputs, key)
	delete(m.repoResolutions, key)
}

type repoActionKind uint8

const (
	repoReset repoActionKind = iota + 1
	repoRemove
	repoActionStale
)

type pendingRepoAction struct {
	kind          repoActionKind
	repo          store.RepoConfig
	tokens, lines string
}

func (f configForm) canResetRepo(repo store.RepoConfig) bool {
	repo.AutoPost = nil
	key := store.RepoKey(repo.Name)
	return repo.HasReviewOverrides() || f.RepoTokenInputs[key] != "" || f.RepoMaxLinesInputs[key] != ""
}

func (m *Model) openRepoAction(kind repoActionKind, repo store.RepoConfig) {
	key := store.RepoKey(repo.Name)
	m.repoAction = &pendingRepoAction{
		kind: kind, repo: store.CloneRepoConfig(repo),
		tokens: m.cfgForm.RepoTokenInputs[key], lines: m.cfgForm.RepoMaxLinesInputs[key],
	}
}

func (m *Model) applyRepoAction(a *pendingRepoAction) bool {
	f := &m.cfgForm
	r := a.repo
	key := store.RepoKey(r.Name)
	ids := store.RepoIndices(store.Config{Repos: f.Repos}, key)
	if len(ids) != 1 || !store.EqualRepoConfig(f.Repos[ids[0]], r) || f.RepoTokenInputs[key] != a.tokens || f.RepoMaxLinesInputs[key] != a.lines {
		return false
	}
	switch a.kind {
	case repoReset:
		f.Repos[ids[0]] = store.RepoConfig{Name: r.Name, Watch: r.Watch, WatchMode: r.WatchMode, AutoPost: r.AutoPost}
		m.clearRepoOverrides(key)
	case repoRemove:
		m.deleteRepoRule(ids[0])
	default:
		return false
	}
	m.stageConfigEdit()
	return true
}

func (m *Model) repoActionDialog(c *ui.Context) {
	a := m.repoAction
	repo := a.repo
	pal := pal(c)
	open := true
	ui.DialogBase(c, &open, func(backdrop, panel ui.Element) {
		applyDialogChrome(backdrop, panel, pal)
		width, _ := c.Size()
		panel.Width(min(465, max(1, width-32)))
		ui.Column(c).FillWidth().Gap(10).Padding(16).Children(func() {
			if a.kind == repoActionStale {
				ui.Text(c, repo.Name).Bold().TextColor(pal.Text)
				ui.Text(c, m.Text("repoActionChanged")).FillWidth().TextColor(pal.Warning)
				if uiButton(c, m.Text("repoActionDismiss"), btnSecondary).Clicked() {
					open = false
				}
				return
			}
			title, confirm, style := "discoveryRemove", "cfgDelete", btnDangerSolid
			if a.kind == repoReset {
				title, confirm, style = "repoResetSettings", "repoResetConfirm", btnSecondary
			}
			ui.Text(c, m.Text(title)+" "+repo.Name).Bold().TextColor(pal.Text)
			post := func(on bool) string {
				if on {
					return m.Text("repoAutoPostSummaryOn")
				}
				return m.Text("repoAutoPostSummaryOff")
			}
			if a.kind == repoReset {
				choice := m.Text("followDefault") + " · " + post(m.cfgForm.WatchAutoPost)
				if repo.AutoPost != nil {
					choice = post(*repo.AutoPost)
				}
				ui.Text(c, fmt.Sprintf(m.Text("repoResetKeep"), m.modeLabel(repo.EffectiveWatchMode()), choice)).TextColor(pal.Accent)
				ui.Text(c, m.Text("repoResetSource")).FontSize(12).TextColor(pal.TextMuted)
			} else {
				ui.Text(c, m.Text("discoveryLose")).TextColor(pal.Danger)
				reason := m.inheritedRepoReason(strings.TrimSpace(repo.Name))
				impact := m.repoWatchImpact(repo.Name, "", reason)
				if reason == "pending_discovery" {
					impact = m.Text("repoRemovalInherit")
				}
				ui.Text(c, impact).FontSize(12).TextColor(pal.TextMuted)
				ui.Text(c, fmt.Sprintf(m.Text("repoRemovalPost"), post(m.cfgForm.WatchAutoPost))).FontSize(12).TextColor(pal.TextMuted)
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
			if a.tokens != "" {
				items = append(items, [2]string{"quotaTokensDay", a.tokens})
			} else if repo.TokensPerDay > 0 {
				items = append(items, [2]string{"quotaTokensDay", formatEditableTokenBudget(repo.TokensPerDay)})
			}
			if a.lines != "" {
				items = append(items, [2]string{"qMaxLines", a.lines})
			} else if repo.MaxLines > 0 {
				items = append(items, [2]string{"qMaxLines", intToStr(repo.MaxLines)})
			}
			if repo.InlineMinSeverity != "" {
				items = append(items, [2]string{"inlineMinSeverityLabel", m.inlineMinSeverityLabel(repo.InlineMinSeverity)})
			}
			if len(repo.GeneratedGlobs) > 0 {
				items = append(items, [2]string{"repoGeneratedGlobsLabel", strings.Join(repo.GeneratedGlobs, ", ")})
			}
			if a.kind == repoRemove && repo.AutoPost != nil {
				val := m.Text("cfgOff")
				if *repo.AutoPost {
					val = m.Text("cfgOn")
				}
				items = append(items, [2]string{"repoAutoPostLabel", val})
			}
			for _, item := range items {
				if item[1] != "" {
					ui.Text(c, m.Text(item[0])+": "+item[1]).TextColor(pal.Text)
				}
			}
			ui.Row(c).FillWidth().Gap(8).Children(func() {
				ui.Spacer(c)
				if uiButton(c, m.Text("cancel"), btnSecondary).Clicked() {
					open = false
				}
				if uiButton(c, m.Text(confirm), style).Clicked() && open {
					if m.applyRepoAction(a) {
						open = false
					} else {
						a.kind = repoActionStale
						c.Invalidate()
					}
				}
			})
		})
	})
	if !open {
		m.repoAction = nil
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
