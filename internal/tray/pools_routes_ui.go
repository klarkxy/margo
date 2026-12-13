package tray

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/store"
)

func validModelOrPoolSelectionLocal(providers []store.ProviderConfig, pools map[string]store.PoolConfig, statuses []api.ProviderStatus, allowLocalMagpie bool, selection string) bool {
	trimmed := strings.TrimSpace(selection)
	if trimmed == "" {
		return false
	}
	if store.IsPoolSyntax(trimmed) {
		name, ok := store.ParsePoolRef(trimmed)
		if !ok {
			return false
		}
		pool, _, found := store.LookupPool(pools, name)
		if !found || len(pool.Models) == 0 {
			return false
		}
		for _, member := range pool.Models {
			if store.IsPoolSyntax(member) || !validModelSelectionLocal(providers, statuses, allowLocalMagpie, member) {
				return false
			}
		}
		return true
	}
	return validModelSelectionLocal(providers, statuses, allowLocalMagpie, trimmed)
}

func splitSelectionWithPools(providers []store.ProviderConfig, pools map[string]store.PoolConfig, statuses []api.ProviderStatus, allowLocalMagpie bool, selection string) (provider, modelID string, isPool bool) {
	trimmed := strings.TrimSpace(selection)
	if store.IsPoolSyntax(trimmed) {
		if name, ok := store.ParsePoolRef(trimmed); ok {
			if pool, _, found := store.LookupPool(pools, name); found && len(pool.Models) > 0 {
				p, _ := splitSelectionDefault(providers, statuses, allowLocalMagpie, pool.Models[0])
				return p, "", true
			}
		}
		p, _ := splitSelectionDefault(providers, statuses, allowLocalMagpie, "")
		return p, "", true
	}
	p, id := splitSelectionDefault(providers, statuses, allowLocalMagpie, trimmed)
	return p, id, false
}

func sortedPoolNames(pools map[string]store.PoolConfig) []string {
	if len(pools) == 0 {
		return nil
	}
	names := make([]string, 0, len(pools))
	for name := range pools {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

func clonePoolsMap(src map[string]store.PoolConfig) map[string]store.PoolConfig {
	if len(src) == 0 {
		return nil
	}
	out := make(map[string]store.PoolConfig, len(src))
	for k, v := range src {
		v.Models = slices.Clone(v.Models)
		out[k] = v
	}
	return out
}

func cloneRoutesSlice(src []store.RouteConfig) []store.RouteConfig {
	if len(src) == 0 {
		return nil
	}
	out := make([]store.RouteConfig, len(src))
	for i, r := range src {
		r.Name = strings.TrimSpace(r.Name)
		r.Repos = slices.Clone(r.Repos)
		r.Authors = slices.Clone(r.Authors)
		r.Model = strings.TrimSpace(r.Model)
		r.Effort = strings.TrimSpace(r.Effort)
		r.Intensity = strings.TrimSpace(r.Intensity)
		r.Plan = strings.TrimSpace(r.Plan)
		r.Timeout = strings.TrimSpace(r.Timeout)
		out[i] = r
	}
	return out
}

func (m *Model) getModelProtocolOverride(fullSelection, bareModelID string) string {
	if len(m.cfgForm.Models) == 0 {
		return ""
	}
	settings, matchedKey := store.LookupModelSettings(m.cfgForm.Models, fullSelection, bareModelID)
	if matchedKey == "" {
		return ""
	}
	return strings.TrimSpace(settings.Protocol)
}

func (m *Model) setModelProtocolOverride(fullSelection, bareModelID, protocol string) {
	fullSelection = strings.TrimSpace(fullSelection)
	protocol = strings.TrimSpace(protocol)
	if fullSelection == "" {
		return
	}
	if m.cfgForm.Models == nil {
		m.cfgForm.Models = map[string]store.ModelSettings{}
	}
	key := fullSelection
	if _, ok := m.cfgForm.Models[fullSelection]; !ok && bareModelID != "" {
		if _, bareOK := m.cfgForm.Models[bareModelID]; bareOK {
			key = bareModelID
		}
	}
	ms := m.cfgForm.Models[key]
	ms.Protocol = protocol
	if ms == (store.ModelSettings{}) {
		delete(m.cfgForm.Models, key)
	} else {
		m.cfgForm.Models[key] = ms
	}
	m.stageConfigEdit()
}

func (m *Model) choosePool(target, poolRef string, apply func(string)) {
	poolRef = strings.TrimSpace(poolRef)
	if !store.IsPoolSyntax(poolRef) {
		return
	}
	apply(poolRef)
	delete(m.modelPickerOpen, target)
	m.modelPickerText[target+":current"] = poolRef
}

func (m *Model) poolReferenceUsed(poolRef string) bool {
	if strings.EqualFold(strings.TrimSpace(m.cfgForm.Model), poolRef) {
		return true
	}
	for _, r := range m.cfgForm.Repos {
		if strings.EqualFold(strings.TrimSpace(r.Model), poolRef) {
			return true
		}
	}
	for _, p := range m.cfgForm.People {
		if strings.EqualFold(strings.TrimSpace(p.Model), poolRef) {
			return true
		}
	}
	for _, r := range m.cfgForm.Routes {
		if strings.EqualFold(strings.TrimSpace(r.Model), poolRef) {
			return true
		}
	}
	return false
}

func (m *Model) saveNewPoolDraft() bool {
	name := strings.TrimPrefix(strings.TrimSpace(m.cfgForm.NewPoolName), "@")
	if !store.ValidPoolName(name) {
		_ = m.record(fmt.Errorf("invalid pool name %q", name))
		return false
	}
	members := make([]string, 0, len(m.cfgForm.NewPoolMembers)+1)
	for _, item := range m.cfgForm.NewPoolMembers {
		trimmed := strings.TrimSpace(item)
		if trimmed != "" && !slices.Contains(members, trimmed) {
			members = append(members, trimmed)
		}
	}
	if pending := strings.TrimSpace(m.cfgForm.NewPoolMember); pending != "" && !slices.Contains(members, pending) {
		members = append(members, pending)
	}
	if len(members) == 0 {
		_ = m.record(fmt.Errorf("model pool @%s requires at least one member model", name))
		return false
	}
	strategy := strings.TrimSpace(m.cfgForm.NewPoolStrategy)
	if strategy != store.PoolStrategyRoundRobin {
		strategy = store.PoolStrategyFailover
	}
	if m.cfgForm.Pools == nil {
		m.cfgForm.Pools = map[string]store.PoolConfig{}
	}
	var next store.PoolConfig
	if existing, existingKey, exists := store.LookupPool(m.cfgForm.Pools, name); exists {
		name = existingKey
		next = existing
	}
	next.Strategy = strategy
	next.Models = members
	m.cfgForm.Pools[name] = next
	m.cfgForm.NewPoolName = ""
	m.cfgForm.NewPoolStrategy = store.PoolStrategyFailover
	m.cfgForm.NewPoolMember = ""
	m.cfgForm.NewPoolMembers = nil
	m.poolAddOpen = false
	m.stageConfigEdit()
	return true
}

func (m *Model) configModelPoolsSection(c *ui.Context, pal palette) {
	poolNames := sortedPoolNames(m.cfgForm.Pools)
	currentDefault := strings.TrimSpace(m.cfgForm.Model)

	ui.Column(c).FillWidth().Padding(14, 16, 14, 16).Gap(10).Draw(func(p *ui.Painter, r ui.Rect) {
		drawPanel(p, r, pal.Surface, pal.Border)
	}).Children(func() {
		ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Wrap().Children(func() {
			ui.Text(c, m.Text("poolsSectionTitle")).FontSize(13.5).Bold().TextColor(pal.Text)
			ui.Spacer(c)
			if uiButtonSmall(c, "+ "+m.Text("poolAddToggle"), btnSecondary).Clicked() {
				m.poolAddOpen = !m.poolAddOpen
				if m.cfgForm.NewPoolStrategy == "" {
					m.cfgForm.NewPoolStrategy = store.PoolStrategyFailover
				}
			}
		})
		ui.Text(c, m.Text("poolsSectionHint")).FontSize(12).TextColor(pal.TextMuted).MaxLines(3)

		if store.IsPoolSyntax(currentDefault) {
			if name, ok := store.ParsePoolRef(currentDefault); ok {
				if pool, exactKey, found := store.LookupPool(m.cfgForm.Pools, name); found {
					banner := fmt.Sprintf(m.Text("poolActiveDefaultBanner"), "@"+exactKey, strings.Join(pool.Models, " · "))
					ui.Text(c, banner).FontSize(12).TextColor(pal.Success).MaxLines(2)
				}
			}
		}

		if len(poolNames) == 0 && !m.poolAddOpen {
			ui.Text(c, m.Text("poolsEmpty")).FontSize(12).TextColor(pal.TextMuted).MaxLines(2)
		}

		var deleteKey string
		for _, name := range poolNames {
			name := name
			pool := m.cfgForm.Pools[name]
			ref := "@" + name
			isDefault := strings.EqualFold(currentDefault, ref)
			ui.Column(c).FillWidth().Padding(10, 12, 10, 12).Gap(8).Draw(func(p *ui.Painter, r ui.Rect) {
				drawPanel(p, r, pal.SurfaceMuted, pal.Border)
			}).Children(func() {
				ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Wrap().Children(func() {
					uiCodeChip(c, ref)
					if isDefault {
						uiBadge(c, m.Text("providerDefaultTag"), toneSuccess)
					}
					stratIdx := 0
					if pool.EffectiveStrategy() == store.PoolStrategyRoundRobin {
						stratIdx = 1
					}
					prevStrat := stratIdx
					uiSegmented(c, &stratIdx, []string{m.Text("poolStrategyFailover"), m.Text("poolStrategyRoundRobin")}, "pool-strat:"+name)
					if stratIdx != prevStrat {
						if stratIdx == 1 {
							pool.Strategy = store.PoolStrategyRoundRobin
						} else {
							pool.Strategy = store.PoolStrategyFailover
						}
						m.cfgForm.Pools[name] = pool
						m.stageConfigEdit()
					}
					ui.Spacer(c)
					if !isDefault && uiButtonSmall(c, m.Text("poolSetDefaultBtn"), btnSecondary).Clicked() {
						m.cfgForm.Model = ref
						m.stageConfigEdit()
					}
					if uiButtonSmall(c, m.Text("cfgDelete"), btnDanger).Clicked() {
						deleteKey = name
					}
				})

				moveFrom, moveTo := -1, -1
				removeMember := -1
				for idx, member := range pool.Models {
					idx, member := idx, member
					ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
						ui.Text(c, fmt.Sprintf("%d.", idx+1)).FontSize(12).TextColor(pal.TextMuted)
						ui.Text(c, member).FontSize(12).TextColor(pal.Text).Grow(1).MaxLines(1).Ellipsis("...")
						if idx > 0 && uiButtonStyled(c, m.Text("poolMoveUp"), btnSecondary, 9, 3.5, 12.5).Clicked() {
							moveFrom, moveTo = idx, idx-1
						}
						if idx+1 < len(pool.Models) && uiButtonStyled(c, m.Text("poolMoveDown"), btnSecondary, 9, 3.5, 12.5).Clicked() {
							moveFrom, moveTo = idx, idx+1
						}
						if len(pool.Models) > 1 && uiButtonStyled(c, m.Text("cfgDelete"), btnDanger, 9, 3.5, 12.5).Clicked() {
							removeMember = idx
						}
					})
				}
				if moveFrom >= 0 && moveTo >= 0 {
					pool.Models[moveFrom], pool.Models[moveTo] = pool.Models[moveTo], pool.Models[moveFrom]
					m.cfgForm.Pools[name] = pool
					m.stageConfigEdit()
				} else if removeMember >= 0 && len(pool.Models) > 1 {
					pool.Models = append(pool.Models[:removeMember], pool.Models[removeMember+1:]...)
					m.cfgForm.Pools[name] = pool
					m.stageConfigEdit()
				}

				addMemberKey := "pool-member-add:" + name
				ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Wrap().Children(func() {
					if uiButtonStyled(c, "+ "+m.Text("poolAddMemberBtn"), btnSecondary, 9, 3.5, 12.5).Clicked() {
						m.modelPickerOpen[addMemberKey] = !m.modelPickerOpen[addMemberKey]
					}
					if m.modelPickerOpen[addMemberKey] {
						m.modelPickerWithoutPools(c, addMemberKey, "", true, func(next string) {
							if next != "" && !slices.Contains(pool.Models, next) {
								pool.Models = append(pool.Models, next)
								m.cfgForm.Pools[name] = pool
								m.stageConfigEdit()
							}
						})
					}
				})
			})
		}

		if deleteKey != "" {
			ref := "@" + deleteKey
			if m.poolReferenceUsed(ref) {
				_ = m.record(fmt.Errorf(m.Text("poolInUseErr"), ref))
			} else {
				delete(m.cfgForm.Pools, deleteKey)
				m.stageConfigEdit()
			}
		}

		if m.poolAddOpen {
			ui.Column(c).FillWidth().Padding(10, 12, 10, 12).Gap(8).Background(pal.SurfaceMuted).Radius(6).Children(func() {
				ui.Row(c).FillWidth().Gap(8).AlignItems(ui.End).Wrap().Children(func() {
					if uiField(c, m.Text("poolNameLabel"), &m.cfgForm.NewPoolName, "daily").Changed() {
						m.cfgEditRev++
					}
					stratIdx := 0
					if m.cfgForm.NewPoolStrategy == store.PoolStrategyRoundRobin {
						stratIdx = 1
					}
					prevStrat := stratIdx
					ui.Column(c).Gap(4).Children(func() {
						ui.Text(c, m.Text("poolStrategyLabel")).FontSize(12).Bold().TextColor(pal.TextMuted)
						uiSegmented(c, &stratIdx, []string{m.Text("poolStrategyFailover"), m.Text("poolStrategyRoundRobin")}, "pool-strat-new")
					})
					if stratIdx != prevStrat {
						if stratIdx == 1 {
							m.cfgForm.NewPoolStrategy = store.PoolStrategyRoundRobin
						} else {
							m.cfgForm.NewPoolStrategy = store.PoolStrategyFailover
						}
						m.cfgEditRev++
					}
				})

				ui.Text(c, m.Text("poolMembersLabel")).FontSize(12).Bold().TextColor(pal.TextMuted)
				rmDraft := -1
				for idx, member := range m.cfgForm.NewPoolMembers {
					idx, member := idx, member
					ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
						ui.Text(c, fmt.Sprintf("%d. %s", idx+1, member)).FontSize(12).TextColor(pal.Text).Grow(1)
						if uiButtonStyled(c, m.Text("cfgDelete"), btnDanger, 9, 3.5, 12.5).Clicked() {
							rmDraft = idx
						}
					})
				}
				if rmDraft >= 0 {
					m.cfgForm.NewPoolMembers = append(m.cfgForm.NewPoolMembers[:rmDraft], m.cfgForm.NewPoolMembers[rmDraft+1:]...)
				}

				m.modelPickerWithoutPools(c, "pool-new-member", m.cfgForm.NewPoolMember, true, func(next string) {
					if next != "" && !slices.Contains(m.cfgForm.NewPoolMembers, next) {
						m.cfgForm.NewPoolMembers = append(m.cfgForm.NewPoolMembers, next)
						m.cfgForm.NewPoolMember = ""
						m.cfgEditRev++
					}
				})

				ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
					ui.Spacer(c)
					if uiButtonSmall(c, m.Text("cancel"), btnSecondary).Clicked() {
						m.poolAddOpen = false
						m.cfgForm.NewPoolName = ""
						m.cfgForm.NewPoolMember = ""
						m.cfgForm.NewPoolMembers = nil
					}
					if uiButtonSmall(c, "+ "+m.Text("poolCreateBtn"), btnPrimary).Clicked() {
						m.saveNewPoolDraft()
					}
				})
			})
		}
	})
}

func (m *Model) configPeopleSection(c *ui.Context, pal palette) {
	ui.Text(c, m.Text("cfgPeopleSec")).FontSize(12).Bold().TextColor(pal.TextMuted)
	ui.Text(c, m.Text("legacyPeopleNote")).FontSize(12).TextColor(pal.TextMuted).MaxLines(2)
	rmP := -1
	for i, p := range m.cfgForm.People {
		i, p := i, p
		pickerKey := "person-edit:" + p.Login
		ui.Column(c).FillWidth().Gap(4).Children(func() {
			ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Wrap().Children(func() {
				uiCodeChip(c, "@"+p.Login)
				ui.Text(c, p.Model).FontSize(12).TextColor(pal.Text).Grow(1).MaxLines(1).Ellipsis("...")
				if uiButtonStyled(c, m.Text("modelChange"), btnSecondary, 9, 3.5, 12.5).Clicked() {
					m.modelPickerOpen[pickerKey] = !m.modelPickerOpen[pickerKey]
				}
				if uiButtonSmall(c, m.Text("cfgDelete"), btnDanger).Clicked() {
					rmP = i
				}
			})
			if m.modelPickerOpen[pickerKey] {
				m.modelPicker(c, pickerKey, p.Model, true, func(next string) {
					m.cfgForm.People[i].Model = next
					m.stageConfigEdit()
				})
			}
		})
	}
	if rmP >= 0 {
		m.cfgForm.People = append(m.cfgForm.People[:rmP], m.cfgForm.People[rmP+1:]...)
		m.stageConfigEdit()
	}
}

func (m *Model) effortChoiceLabels() []string {
	return []string{m.Text("effortFollowDefault"), m.Text("effortLow"), m.Text("effortMed"), m.Text("effortHigh")}
}

func (m *Model) saveNewRouteDraft() bool {
	repos := splitCSV(m.cfgForm.NewRouteRepos)
	authors := splitCSV(m.cfgForm.NewRouteAuthors)
	name := strings.TrimSpace(m.cfgForm.NewRouteName)
	model := strings.TrimSpace(m.cfgForm.NewRouteModel)
	intensity := strings.TrimSpace(m.cfgForm.NewRouteIntensity)
	effort := strings.TrimSpace(m.cfgForm.NewRouteEffort)
	if len(repos) == 0 && len(authors) == 0 && model == "" && intensity == "" && effort == "" {
		return false
	}
	route := store.RouteConfig{
		Name:      name,
		Repos:     repos,
		Authors:   authors,
		Model:     model,
		Intensity: intensity,
		Effort:    effort,
	}
	m.cfgForm.Routes = append(m.cfgForm.Routes, route)
	m.cfgForm.NewRouteName = ""
	m.cfgForm.NewRouteRepos = ""
	m.cfgForm.NewRouteAuthors = ""
	m.cfgForm.NewRouteModel = ""
	m.cfgForm.NewRouteIntensity = ""
	m.cfgForm.NewRouteEffort = ""
	m.routeAddOpen = false
	m.stageConfigEdit()
	return true
}

func (m *Model) effortValueLabel(value string) string {
	switch strings.TrimSpace(value) {
	case "low":
		return m.Text("effortLow")
	case "medium":
		return m.Text("effortMed")
	case "high":
		return m.Text("effortHigh")
	case "":
		return m.Text("effortFollowDefault")
	default:
		return value
	}
}

func (m *Model) intensityValueLabel(value string) string {
	switch strings.TrimSpace(value) {
	case store.IntensityLight:
		return m.Text("intensityLight")
	case store.IntensityMedium:
		return m.Text("intensityMedium")
	case store.IntensityHeavy:
		return m.Text("intensityHeavy")
	case "":
		return m.Text("intensityDefault")
	default:
		return value
	}
}

func (m *Model) planValueLabel(value string) string {
	switch strings.TrimSpace(value) {
	case "survey":
		return m.Text("planSurvey")
	case "groups":
		return m.Text("planGroups")
	default:
		return value
	}
}

func (m *Model) localizedAuthorToken(token string) string {
	token = strings.TrimSpace(token)
	if token == "" {
		return token
	}
	prefix := ""
	core := token
	if strings.HasPrefix(core, "!") {
		prefix = "!"
		core = strings.TrimPrefix(core, "!")
	}
	if label := m.roleLabel(core); label != core {
		return prefix + label
	}
	return token
}

func (m *Model) routeSummary(route store.RouteConfig) string {
	reposSummary := strings.Join(route.Repos, ", ")
	if reposSummary == "" {
		reposSummary = m.Text("routeAllRepos")
	}
	authors := make([]string, 0, len(route.Authors))
	for _, author := range route.Authors {
		authors = append(authors, m.localizedAuthorToken(author))
	}
	authorsSummary := strings.Join(authors, ", ")
	if authorsSummary == "" {
		authorsSummary = m.Text("routeAllAuthors")
	}
	summaryLine := fmt.Sprintf(m.Text("routeSummaryFormat"), m.Text("routeSummaryRepos"), reposSummary, m.Text("routeSummaryAuthors"), authorsSummary)
	var overrides []string
	if route.Model != "" {
		overrides = append(overrides, m.Text("runPreviewModel")+" "+route.Model)
	}
	if route.Intensity != "" {
		overrides = append(overrides, m.Text("runPreviewIntensity")+" "+m.intensityValueLabel(route.Intensity))
	}
	if route.Effort != "" {
		overrides = append(overrides, m.Text("runPreviewEffort")+" "+m.effortValueLabel(route.Effort))
	}
	if len(overrides) > 0 {
		summaryLine += " → " + strings.Join(overrides, " · ")
	}
	return summaryLine
}

func parseIndexedResolutionSource(source, prefix string) (index int, label string, ok bool) {
	if !strings.HasPrefix(source, prefix+"[") {
		return 0, "", false
	}
	rest := strings.TrimPrefix(source, prefix+"[")
	end := strings.Index(rest, "]")
	if end < 0 {
		return 0, "", false
	}
	idx, err := strconv.Atoi(rest[:end])
	if err != nil {
		return 0, "", false
	}
	rest = strings.TrimSpace(rest[end+1:])
	if strings.HasPrefix(rest, "(") && strings.HasSuffix(rest, ")") {
		label = strings.TrimSpace(rest[1 : len(rest)-1])
	}
	return idx, label, true
}

func parseQuotedResolutionSource(source, prefix string) (string, bool) {
	if !strings.HasPrefix(source, prefix+"[\"") || !strings.HasSuffix(source, "\"]") {
		return "", false
	}
	return strings.TrimSuffix(strings.TrimPrefix(source, prefix+"[\""), "\"]"), true
}

func (m *Model) localizedResolutionSource(source string) string {
	source = strings.TrimSpace(source)
	if source == "" {
		return ""
	}
	switch source {
	case "config":
		return m.Text("sourceGlobalDefault")
	case "default":
		return m.Text("sourceBuiltinDefault")
	case "flag":
		return m.Text("sourceManual")
	}
	if idx, label, ok := parseIndexedResolutionSource(source, "routes"); ok {
		if label != "" {
			return fmt.Sprintf(m.Text("sourceRoute"), label)
		}
		return fmt.Sprintf(m.Text("sourceRouteIndex"), idx+1)
	}
	if _, _, ok := parseIndexedResolutionSource(source, "repos"); ok {
		return m.Text("sourceRepoShort")
	}
	if _, _, ok := parseIndexedResolutionSource(source, "people"); ok {
		return m.Text("sourcePersonShort")
	}
	if name, ok := parseQuotedResolutionSource(source, "pools"); ok {
		return fmt.Sprintf(m.Text("sourcePool"), name)
	}
	if _, ok := parseQuotedResolutionSource(source, "models"); ok {
		return m.Text("sourceModelSettings")
	}
	return source
}

func (m *Model) runPreviewScope() store.RunScope {
	repoName := strings.TrimSpace(m.runPreviewRepo)
	author := strings.TrimPrefix(strings.TrimSpace(m.runPreviewAuthor), "@")
	scope := store.RunScope{
		RepoIndex:   -1,
		PersonIndex: -1,
		RepoName:    repoName,
		Author:      author,
	}
	for i := range m.cfgForm.Repos {
		if repoName != "" && strings.EqualFold(strings.TrimSpace(m.cfgForm.Repos[i].Name), repoName) {
			scope.Repo = &m.cfgForm.Repos[i]
			scope.RepoIndex = i
			break
		}
	}
	for i := range m.cfgForm.People {
		if author != "" && strings.EqualFold(strings.TrimSpace(m.cfgForm.People[i].Login), author) {
			scope.Person = &m.cfgForm.People[i]
			scope.PersonIndex = i
			break
		}
	}
	roles := append([]string{""}, knownRoles...)
	if m.runPreviewRoleIdx >= 0 && m.runPreviewRoleIdx < len(roles) {
		scope.AuthorAssociation = roles[m.runPreviewRoleIdx]
	}
	return scope
}

func (m *Model) resolveRunPreview() (store.ResolvedRun, error) {
	cfg, err := m.cfgForm.toConfig(m.cfgBase)
	if err != nil {
		return store.ResolvedRun{}, err
	}
	return store.ResolveRunFor(cfg, m.runPreviewScope())
}

func (m *Model) runPreviewPanel(c *ui.Context, pal palette) {
	ui.Column(c).FillWidth().Padding(14, 16, 14, 16).Gap(10).Draw(func(p *ui.Painter, r ui.Rect) {
		drawPanel(p, r, pal.Surface, pal.Border)
	}).Children(func() {
		ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Text(c, m.Text("runPreviewTitle")).FontSize(13.5).Bold().TextColor(pal.Text)
			ui.Spacer(c)
			if m.cfgDirty {
				ui.Text(c, m.Text("runPreviewDirty")).FontSize(12).Bold().TextColor(pal.Warning)
			}
		})
		ui.Row(c).FillWidth().Gap(8).Wrap().Children(func() {
			uiField(c, m.Text("runPreviewRepo"), &m.runPreviewRepo, "owner/repo")
			uiField(c, m.Text("runPreviewAuthor"), &m.runPreviewAuthor, "@login")
		})

		roles := append([]string{""}, knownRoles...)
		if m.runPreviewRoleIdx < 0 || m.runPreviewRoleIdx >= len(roles) {
			m.runPreviewRoleIdx = 0
		}
		roleLabels := make([]string, 0, len(roles))
		for _, role := range roles {
			if role == "" {
				roleLabels = append(roleLabels, m.Text("runPreviewUnspecified"))
			} else {
				roleLabels = append(roleLabels, m.roleLabel(role))
			}
		}
		ui.Column(c).FillWidth().Gap(5).Children(func() {
			ui.Text(c, m.Text("runPreviewRole")).FontSize(12).Bold().TextColor(pal.TextMuted)
			uiSegmented(c, &m.runPreviewRoleIdx, roleLabels, "run-preview-role")
		})

		resolved, err := m.resolveRunPreview()
		if err != nil {
			ui.Text(c, firstLine(err.Error())).FontSize(12).TextColor(pal.Danger).MaxLines(3)
			return
		}
		rows := []struct {
			label, value, source string
		}{
			{m.Text("runPreviewModel"), resolved.Model, resolved.ModelExplain},
			{m.Text("runPreviewEffort"), m.effortValueLabel(resolved.Effort), resolved.EffortSource},
			{m.Text("runPreviewIntensity"), m.intensityValueLabel(resolved.Intensity), resolved.IntensitySource},
			{m.Text("runPreviewPlan"), m.planValueLabel(resolved.Plan), resolved.PlanSource},
		}
		for _, row := range rows {
			row := row
			value := strings.TrimSpace(row.value)
			if value == "" {
				value = "—"
			}
			ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Text(c, row.label).FontSize(12).Bold().TextColor(pal.TextMuted).Width(104)
				ui.Text(c, value).FontSize(12).Bold().TextColor(pal.Text).Grow(1).MinWidth(0).MaxLines(1).Ellipsis("...")
				if source := m.localizedResolutionSource(row.source); source != "" {
					ui.Text(c, source).FontSize(12).TextColor(pal.TextDim).MaxWidthPercent(45).MaxLines(1).Ellipsis("...")
				}
			})
		}
	})
}

func (m *Model) configRoutesSection(c *ui.Context, pal palette) {
	ui.Column(c).
		FillWidth().
		Padding(14, 16, 14, 16).
		Gap(10).
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawPanel(p, r, pal.Surface, pal.Border)
		}).
		Children(func() {
			ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Wrap().Children(func() {
				ui.Text(c, m.Text("routesSectionTitle")).FontSize(13.5).Bold().TextColor(pal.Text)
				ui.Spacer(c)
				if uiButtonSmall(c, "+ "+m.Text("routeAddToggle"), btnSecondary).Clicked() {
					m.routeAddOpen = !m.routeAddOpen
				}
			})
			ui.Text(c, m.Text("routesSectionHint")).FontSize(12).TextColor(pal.TextMuted).MaxLines(3)

			if len(m.cfgForm.Routes) == 0 && !m.routeAddOpen {
				ui.Text(c, m.Text("routesEmpty")).FontSize(12).TextColor(pal.TextMuted)
			}

			moveFrom, moveTo := -1, -1
			removeIdx := -1
			for i := range m.cfgForm.Routes {
				idx := i
				route := &m.cfgForm.Routes[idx]
				editKey := fmt.Sprintf("route-edit:%d", idx)
				editing := m.routeEditing[editKey]

				ui.Column(c).FillWidth().Padding(10, 12, 10, 12).Gap(7).Background(pal.SurfaceMuted).Radius(6).Children(func() {
					title := strings.TrimSpace(route.Name)
					if title == "" {
						title = fmt.Sprintf("routes[%d]", idx)
					}
					ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Wrap().Children(func() {
						uiCodeChip(c, fmt.Sprintf("#%d %s", idx+1, title))
						ui.Spacer(c)
						if idx > 0 && uiButtonStyled(c, m.Text("poolMoveUp"), btnSecondary, 9, 3.5, 12.5).Clicked() {
							moveFrom, moveTo = idx, idx-1
						}
						if idx+1 < len(m.cfgForm.Routes) && uiButtonStyled(c, m.Text("poolMoveDown"), btnSecondary, 9, 3.5, 12.5).Clicked() {
							moveFrom, moveTo = idx, idx+1
						}
						editLabel := m.Text("routeEditBtn")
						if editing {
							editLabel = m.Text("routeDoneBtn")
						}
						if uiButtonStyled(c, editLabel, btnSecondary, 9, 3.5, 12.5).Clicked() {
							if m.routeEditing == nil {
								m.routeEditing = map[string]bool{}
							}
							if editing {
								delete(m.routeEditing, editKey)
							} else {
								m.routeEditing[editKey] = true
							}
						}
						if uiButtonStyled(c, m.Text("cfgDelete"), btnDanger, 9, 3.5, 12.5).Clicked() {
							removeIdx = idx
						}
					})

					ui.Text(c, m.routeSummary(*route)).FontSize(12).TextColor(pal.Text).MaxLines(3)

					if editing {
						reposCSV := strings.Join(route.Repos, ", ")
						authorsCSV := strings.Join(route.Authors, ", ")
						if uiField(c, m.Text("routeNameLabel"), &route.Name, "external-contributors").Changed() {
							m.stageConfigEdit()
						}
						if uiField(c, m.Text("routeReposLabel"), &reposCSV, "my-org/*, !my-org/legacy-*").Changed() {
							route.Repos = splitCSV(reposCSV)
							m.stageConfigEdit()
						}
						if uiField(c, m.Text("routeAuthorsLabel"), &authorsCSV, "CONTRIBUTOR, @*bot*").Changed() {
							route.Authors = splitCSV(authorsCSV)
							m.stageConfigEdit()
						}
						m.routeRoleQuickChips(c, &authorsCSV, func(next string) {
							route.Authors = splitCSV(next)
							m.stageConfigEdit()
						})
						m.routeOverridesEditor(c, pal, fmt.Sprintf("route:%d", idx), &route.Model, &route.Intensity, &route.Effort, true)
					}
				})
			}

			if moveFrom >= 0 && moveTo >= 0 {
				m.cfgForm.Routes[moveFrom], m.cfgForm.Routes[moveTo] = m.cfgForm.Routes[moveTo], m.cfgForm.Routes[moveFrom]
				clear(m.routeEditing)
				m.stageConfigEdit()
			} else if removeIdx >= 0 {
				m.cfgForm.Routes = append(m.cfgForm.Routes[:removeIdx], m.cfgForm.Routes[removeIdx+1:]...)
				clear(m.routeEditing)
				m.stageConfigEdit()
			}

			if m.routeAddOpen {
				ui.Column(c).FillWidth().Padding(10, 12, 10, 12).Gap(8).Background(pal.SurfaceMuted).Radius(6).Children(func() {
					if uiField(c, m.Text("routeNameLabel"), &m.cfgForm.NewRouteName, "external-contributors").Changed() {
						m.cfgEditRev++
					}
					if uiField(c, m.Text("routeReposLabel"), &m.cfgForm.NewRouteRepos, "my-org/*, !my-org/legacy-*").Changed() {
						m.cfgEditRev++
					}
					if uiField(c, m.Text("routeAuthorsLabel"), &m.cfgForm.NewRouteAuthors, "CONTRIBUTOR, @*bot*").Changed() {
						m.cfgEditRev++
					}
					m.routeRoleQuickChips(c, &m.cfgForm.NewRouteAuthors, func(next string) {
						m.cfgForm.NewRouteAuthors = next
						m.cfgEditRev++
					})
					m.routeOverridesEditor(c, pal, "route-new", &m.cfgForm.NewRouteModel, &m.cfgForm.NewRouteIntensity, &m.cfgForm.NewRouteEffort, false)
					ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
						ui.Spacer(c)
						if uiButtonSmall(c, m.Text("cancel"), btnSecondary).Clicked() {
							m.routeAddOpen = false
							m.cfgForm.NewRouteName = ""
							m.cfgForm.NewRouteRepos = ""
							m.cfgForm.NewRouteAuthors = ""
							m.cfgForm.NewRouteModel = ""
							m.cfgForm.NewRouteIntensity = ""
							m.cfgForm.NewRouteEffort = ""
						}
						if uiButtonSmall(c, "+ "+m.Text("routeCreateBtn"), btnPrimary).Clicked() {
							m.saveNewRouteDraft()
						}
					})
				})
			}
		})
}

func (m *Model) roleLabel(role string) string {
	switch role {
	case "OWNER":
		return m.Text("roleOwner")
	case "MEMBER":
		return m.Text("roleMember")
	case "COLLABORATOR":
		return m.Text("roleCollab")
	case "CONTRIBUTOR":
		return m.Text("roleContrib")
	case "FIRST_TIME_CONTRIBUTOR":
		return m.Text("roleFirstContrib")
	case "FIRST_TIMER":
		return m.Text("roleFirstTimer")
	case "NONE":
		return m.Text("roleNone")
	default:
		return role
	}
}

func (m *Model) routeRoleQuickChips(c *ui.Context, authorsCSV *string, onChange func(string)) {
	ui.Row(c).FillWidth().Wrap().Gap(5).Children(func() {
		for _, role := range knownRoles {
			role := role
			lbl := m.roleLabel(role)
			active := hasCSVRole(*authorsCSV, role)
			if uiButtonChoice(c, lbl, active).Clicked() {
				next := toggleCSVRole(*authorsCSV, role)
				*authorsCSV = next
				onChange(next)
			}
		}
	})
}

func (m *Model) routeOverridesEditor(c *ui.Context, pal palette, keyPrefix string, modelVal, intensityVal, effortVal *string, stagesChanges bool) {
	ui.Column(c).FillWidth().Gap(6).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Wrap().Gap(6).Children(func() {
			ui.Text(c, m.Text("routeModelLabel")).FontSize(12).Bold().TextColor(pal.TextMuted)
			current := strings.TrimSpace(*modelVal)
			if uiButtonChoice(c, m.Text("followDefault"), current == "").Clicked() && current != "" {
				*modelVal = ""
				if stagesChanges {
					m.stageConfigEdit()
				}
			}
			pickerKey := keyPrefix + ":model"
			if uiButtonStyled(c, m.Text("modelChange"), btnSecondary, 9, 3.5, 12.5).Clicked() {
				m.modelPickerOpen[pickerKey] = !m.modelPickerOpen[pickerKey]
			}
			if current != "" {
				ui.Text(c, current).FontSize(12).TextColor(pal.Text)
			}
		})
		pickerKey := keyPrefix + ":model"
		if m.modelPickerOpen[pickerKey] {
			m.modelPicker(c, pickerKey, *modelVal, true, func(next string) {
				*modelVal = next
				if stagesChanges {
					m.stageConfigEdit()
				}
			})
		}

		intIdx := indexOfStr(intensityChoices, *intensityVal)
		prevInt := intIdx
		ui.Column(c).FillWidth().Gap(4).Children(func() {
			ui.Text(c, m.Text("routeIntensityLabel")).FontSize(12).Bold().TextColor(pal.TextMuted)
			uiSegmented(c, &intIdx, m.intensityChoiceLabels(), keyPrefix+":intensity")
		})
		if intIdx != prevInt {
			*intensityVal = intensityChoice(intIdx)
			if stagesChanges {
				m.stageConfigEdit()
			}
		}

		effIdx := indexOfStr(effortValues, *effortVal)
		prevEff := effIdx
		ui.Column(c).FillWidth().Gap(4).Children(func() {
			ui.Text(c, m.Text("routeEffortLabel")).FontSize(12).Bold().TextColor(pal.TextMuted)
			uiSegmented(c, &effIdx, m.effortChoiceLabels(), keyPrefix+":effort")
		})
		if effIdx != prevEff {
			*effortVal = effortValues[max(0, min(effIdx, len(effortValues)-1))]
			if stagesChanges {
				m.stageConfigEdit()
			}
		}
	})
}

var modelProtocolChoices = []string{"", llm.ProtocolOpenAIResponses, llm.ProtocolOpenAIChat, llm.ProtocolAnthropic}

func (m *Model) configPerModelProtocolSection(c *ui.Context, pal palette, providerName, modelID string) {
	modelID = strings.TrimSpace(modelID)
	if providerName == "" || modelID == "" {
		return
	}
	fullSelection := llm.FormatModelSelection(providerName, modelID)
	currentOverride := m.getModelProtocolOverride(fullSelection, modelID)
	protoIdx := indexOfStr(modelProtocolChoices, currentOverride)
	prevProto := protoIdx
	ui.Column(c).FillWidth().Gap(4).Children(func() {
		ui.Text(c, fmt.Sprintf(m.Text("modelProtocolOverride"), modelID)).FontSize(12).Bold().TextColor(pal.TextMuted)
		uiSegmented(c, &protoIdx, []string{m.Text("protocolInheritProvider"), "openai-responses", "openai-chat", "anthropic"}, "model-proto-override:"+fullSelection)
	})
	if protoIdx != prevProto {
		m.setModelProtocolOverride(fullSelection, modelID, modelProtocolChoices[protoIdx])
	}
}
