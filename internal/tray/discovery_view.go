package tray

import (
	"fmt"
	"slices"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/store"
)

func (m *Model) inventoryList(c *ui.Context, pal palette, d discoveryRead, access []gh.RepoAccess) {
	inv := d.inventory
	progress := m.refreshProgress()
	ui.Row(c).FillWidth().Gap(8).Wrap().AlignItems(ui.Center).Children(func() {
		ui.Text(c, m.Text("cfgReposSec")).FontSize(14).Bold().TextColor(pal.Text)
		ui.Spacer(c)
		if uiButtonSmall(c, m.Text("manualAddToggle"), btnSecondary).Clicked() {
			m.manualRepoOpen = !m.manualRepoOpen
		}
		if uiButtonSmall(c, m.Text("discoveryRefresh"), btnPrimary).Clicked() {
			m.Run(m.rediscover)
		}
	})
	m.addRepository(c, pal)
	before := m.repoQuery
	m.searchBox(c, &m.repoQuery, "searchRepos")
	if before != m.repoQuery {
		m.repoShortcutQuery = false
	}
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
	filter := m.inventoryFilter
	s := selectInventory(inv.Repos, filter, m.repoQuery)
	if inv.State != "" && inv.State != "loading" && (len(inv.Repos) > 0 || inv.State == "complete") {
		sum := inv.Summary
		ui.Column(c).FillWidth().Gap(6).Children(func() {
			ui.Text(c, fmt.Sprintf(m.Text("discoverySummary"), len(inv.Repos), sum.InScope, sum.Success, s.issues)).FontSize(14).Bold().TextColor(pal.Text)
			if s.excluded > 0 {
				ui.Row(c).FillWidth().Wrap().Gap(8).AlignItems(ui.Center).Children(func() {
					ui.Text(c, fmt.Sprintf(m.Text("discoverySkipSummary"), s.excluded, s.forks, s.archived)).FontSize(12).TextColor(pal.TextMuted)
					if uiButtonSmall(c, m.Text("discoveryWhy"), btnSecondary).Clicked() {
						m.inventoryFilter = inventoryExcluded
					}
				})
			}
		})
	}
	ui.Row(c).FillWidth().Gap(6).Wrap().Children(func() {
		for i, key := range []string{"discoveryWatched", "discoveryKnown", "discoveryExcluded", "discoveryIssues"} {
			if uiButtonChoice(c, m.Text(key), m.inventoryFilter == i).Clicked() {
				m.inventoryFilter = i
			}
		}
	})
	// Join the editable rows by key. Drafts affect search and preview filters,
	// never the server's live coverage or exclusion totals.
	if m.inventoryFilter != filter {
		s = selectInventory(inv.Repos, m.inventoryFilter, m.repoQuery)
	}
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
	var action func()
	for _, row := range staged {
		ui.Text(c, m.Text("discovery_pending_discovery")+" · "+m.Text("discovery_not_attempted")).FontSize(12).TextColor(pal.TextMuted)
		if edit := m.repoEditor(c, pal, row); edit != nil {
			action = edit
		}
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
		ui.Column(c).Key(openKey).FillWidth().Padding(12, 16, 12, 16).Gap(6).Draw(func(p *ui.Painter, r ui.Rect) { drawPanel(p, r, pal.Surface, pal.Border) }).Children(func() {
			ui.Row(c).FillWidth().Gap(8).Wrap().AlignItems(ui.Center).Children(func() {
				if uiDisclosure(c, r.Name, expanded).Clicked() {
					m.SetExpanded(openKey, !expanded)
				}
				if !r.InScope && row.Mode == store.RepoWatchInherit && len(row.ConfigIndices) < 2 {
					ui.Spacer(c)
					if uiButtonSmall(c, m.Text("discoverySetAlways"), btnSecondary).Clicked() {
						m.applyRepoWatchMode(m.ensureRepoConfig(row), 1)
						m.SetExpanded(openKey, true)
					}
				}
			})
			color := pal.TextMuted
			if issueRepo(r) {
				color = pal.Danger
			}
			ui.Text(c, m.discoveryLabel(r.ScopeReason)+" · "+m.scanLabel(r)).FontSize(13).TextColor(color)
			if m.cfgDirty && inv.ConfigRevision == m.cfgRevision && row.Mode != r.WatchMode && r.WatchMode != "" && len(row.ConfigIndices) < 2 {
				ui.Row(c).FillWidth().Wrap().Gap(8).AlignItems(ui.Center).Children(func() {
					ui.Text(c, m.Text("discoveryCurrent")+": "+m.modeLabel(r.WatchMode)+"   ·   "+m.Text("discoveryAfter")+": "+m.modeLabel(row.Mode)).FontSize(12).TextColor(pal.Accent)
					if uiButtonSmall(c, m.Text("discoveryUndo"), btnSecondary).Clicked() {
						action = func() { m.undoMode(row, r.WatchMode) }
					}
				})
			}
			if !expanded {
				if row.Index >= 0 && row.Index < len(m.cfgForm.Repos) {
					if summary := m.repoOverrideSummary(m.cfgForm.Repos[row.Index]); summary != "" {
						ui.Text(c, summary).FontSize(12).TextColor(pal.TextDim).MaxLines(1).Ellipsis("...")
					}
				}
				return
			}
			m.inventoryDetails(c, pal, r)
			m.pickerScope(c, pal)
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

func (m *Model) inventoryDetails(c *ui.Context, pal palette, r api.WatchRepo) {
	line := func(text string) { ui.Text(c, text).FontSize(12).TextColor(pal.TextMuted) }
	tags := func(tokens []string) string {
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
	line(fmt.Sprintf(m.Text("discoveryFacts"), tags(r.Sources), tags(r.Flags), m.modeLabel(r.WatchMode)))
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

// Adding an existing rule focuses it; an unlisted owner candidate is
// deliberately pending rather than assumed to be in scope.
func (m *Model) newRepoEffect(name string) string {
	if len(store.RepoIndices(store.Config{Repos: m.cfgForm.Repos}, name)) > 0 {
		return m.Text("discoveryExisting")
	}
	switch m.cfgForm.NewRepoMode {
	case 1:
		return m.Text("discovery_explicit_include")
	case 2:
		return m.Text("discovery_explicit_exclude")
	}
	owner, _, _ := strings.Cut(name, "/")
	if !m.cfgForm.repoWatchConfig().HasOwner(owner) {
		return m.Text("discovery_owner_unconfigured")
	}
	d := m.discoverySnapshot()
	if d.err != nil || d.inventory.State == "failed" || d.inventory.ConfigRevision != "" && d.inventory.ConfigRevision != m.cfgRevision {
		return m.Text("discovery_pending_discovery")
	}
	for _, r := range d.inventory.Repos {
		if strings.EqualFold(name, r.Name) && r.WatchMode == store.RepoWatchInherit && slices.Contains(r.Sources, "owner") {
			return m.discoveryLabel(r.ScopeReason)
		}
	}
	return m.Text("discovery_pending_discovery")
}
