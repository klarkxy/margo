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
	if src == nil {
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
	return store.CloneRoutes(src)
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

// poolReferences lists every draft slot that currently points at poolRef so
// deletion can explain the dependency instead of only refusing it.
func (m *Model) poolReferences(poolRef string) []string {
	poolRef = strings.TrimSpace(poolRef)
	if poolRef == "" {
		return nil
	}
	var refs []string
	if strings.EqualFold(strings.TrimSpace(m.cfgForm.Model), poolRef) {
		refs = append(refs, m.Text("poolRefDefault"))
	}
	for _, r := range m.cfgForm.Repos {
		if strings.EqualFold(strings.TrimSpace(r.Model), poolRef) {
			name := strings.TrimSpace(r.Name)
			if name == "" {
				name = "?"
			}
			refs = append(refs, fmt.Sprintf(m.Text("poolRefRepo"), name))
		}
	}
	for _, p := range m.cfgForm.People {
		if strings.EqualFold(strings.TrimSpace(p.Model), poolRef) {
			refs = append(refs, fmt.Sprintf(m.Text("poolRefPerson"), p.Login))
		}
	}
	for i, r := range m.cfgForm.Routes {
		if !strings.EqualFold(strings.TrimSpace(r.Model), poolRef) {
			continue
		}
		label := strings.TrimSpace(r.Name)
		if label == "" {
			label = fmt.Sprintf("#%d", i+1)
		}
		refs = append(refs, fmt.Sprintf(m.Text("poolRefRoute"), label))
	}
	return refs
}

func (m *Model) poolReferenceUsed(poolRef string) bool {
	return len(m.poolReferences(poolRef)) > 0
}

func (m *Model) poolStrategyLabel(pool store.PoolConfig) string {
	if pool.EffectiveStrategy() == store.PoolStrategyRoundRobin {
		return m.Text("poolStrategyRoundRobin")
	}
	return m.Text("poolStrategyFailover")
}

func (m *Model) poolDuplicateMember(members []string, member string) bool {
	canonCfg := store.Config{Providers: m.cfgForm.Providers, AllowLocalMagpie: m.cfgBase.AllowLocalMagpie}
	canon := store.CanonicalModelEndpoint(canonCfg, member)
	for _, existing := range members {
		if existing == member || store.CanonicalModelEndpoint(canonCfg, existing) == canon {
			return true
		}
	}
	return false
}

func (m *Model) saveNewPoolDraft() bool {
	name := strings.TrimPrefix(strings.TrimSpace(m.cfgForm.NewPoolName), "@")
	if !store.ValidPoolName(name) {
		_ = m.record(fmt.Errorf(m.Text("poolInvalidNameErr"), name))
		return false
	}
	var members []string
	appendMember := func(raw string) bool {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return true
		}
		if slices.Contains(members, trimmed) {
			return true
		}
		if m.poolDuplicateMember(members, trimmed) {
			_ = m.record(fmt.Errorf(m.Text("poolDuplicateMemberErr"), trimmed, "@"+name))
			return false
		}
		members = append(members, trimmed)
		return true
	}
	for _, item := range m.cfgForm.NewPoolMembers {
		if !appendMember(item) {
			return false
		}
	}
	if pending := strings.TrimSpace(m.cfgForm.NewPoolMember); pending != "" {
		if !appendMember(pending) {
			return false
		}
	}
	if len(members) == 0 {
		_ = m.record(fmt.Errorf(m.Text("poolEmptyErr"), name))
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
	next.Overflow = m.cfgForm.NewPoolOverflow
	next.Models = members
	m.cfgForm.Pools[name] = next
	m.cfgForm.NewPoolName = ""
	m.cfgForm.NewPoolStrategy = store.PoolStrategyFailover
	m.cfgForm.NewPoolOverflow = false
	m.cfgForm.NewPoolMember = ""
	m.cfgForm.NewPoolMembers = nil
	m.poolAddOpen = false
	m.SetExpanded("pool:"+name, true)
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
			expandKey := "pool:" + name
			advancedKey := "pool-advanced:" + name
			expanded := m.IsExpanded(expandKey)
			ui.Column(c).Key(ref).FillWidth().Padding(10, 12, 10, 12).Gap(8).Draw(func(p *ui.Painter, r ui.Rect) {
				drawPanel(p, r, pal.SurfaceMuted, pal.Border)
			}).Children(func() {
				ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Wrap().Children(func() {
					uiCodeChip(c, ref)
					if isDefault {
						uiBadge(c, m.Text("providerDefaultTag"), toneSuccess)
					}
					uiBadge(c, m.poolStrategyLabel(pool), toneNeutral)
					if uiDisclosure(c, fmt.Sprintf(m.Text("poolMembersCount"), len(pool.Models)), expanded).Key(expandKey).FocusRing(true).Clicked() {
						expanded = !expanded
						m.SetExpanded(expandKey, expanded)
					}
				})
				if !expanded {
					ui.Text(c, strings.Join(pool.Models, " → ")).FontSize(12).TextColor(pal.TextMuted).MaxLines(2).Ellipsis("...")
					return
				}
				strategyHint := "poolFailoverSummary"
				if pool.EffectiveStrategy() == store.PoolStrategyRoundRobin {
					strategyHint = "poolRoundRobinSummary"
				}
				ui.Text(c, m.Text(strategyHint)).FontSize(12).TextColor(pal.TextMuted).MaxLines(2)
				advanced := m.IsExpanded(advancedKey) || strings.HasPrefix(m.focusConfigKey, "pool:"+name+":models.")
				if uiDisclosure(c, m.Text("poolAdvanced"), advanced).Key(advancedKey).Label(m.Text("poolAdvanced") + " " + ref).AlignSelf(ui.Start).FocusRing(true).Clicked() {
					advanced = !advanced
				}
				m.SetExpanded(advancedKey, advanced)
				if advanced {
					ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Wrap().Children(func() {
						refs := m.poolReferences(ref)
						if len(refs) > 0 {
							uiBadge(c, fmt.Sprintf(m.Text("poolRefCount"), len(refs)), toneInfo)
							ui.Text(c, strings.Join(refs, m.Text("poolRefSeparator"))).FontSize(12).TextColor(pal.TextMuted).MaxLines(2)
						} else {
							uiBadge(c, m.Text("poolUnused"), toneNeutral)
						}
						if uiButtonSmall(c, m.Text("cfgDelete"), btnDanger).Label(fmt.Sprintf("%s %s", m.Text("cfgDelete"), ref)).Clicked() {
							deleteKey = name
						}
					})
				}

				stratIdx := 0
				if pool.EffectiveStrategy() == store.PoolStrategyRoundRobin {
					stratIdx = 1
				}
				prevStrat := stratIdx
				ui.Column(c).Gap(4).Children(func() {
					ui.Text(c, m.Text("poolStrategyLabel")).FontSize(12).Bold().TextColor(pal.TextMuted)
					uiSegmented(c, &stratIdx, []string{m.Text("poolStrategyFailover"), m.Text("poolStrategyRoundRobin")}, "pool-strat:"+name)
				})
				if stratIdx != prevStrat {
					if stratIdx == 1 {
						pool.Strategy = store.PoolStrategyRoundRobin
					} else {
						pool.Strategy = store.PoolStrategyFailover
					}
					m.cfgForm.Pools[name] = pool
					m.stageConfigEdit()
				}

				if advanced {
					overflow := pool.Overflow
					if uiSwitch(c, &overflow, m.Text("poolOverflowLabel")).Changed() {
						pool.Overflow = overflow
						m.cfgForm.Pools[name] = pool
						m.stageConfigEdit()
					}
					ui.Text(c, m.Text("poolOverflowHint")).FontSize(12).TextColor(pal.TextMuted).MaxLines(3)
				}

				moveFrom, moveTo := -1, -1
				removeMember := -1
				for idx, member := range pool.Models {
					idx, member := idx, member
					ui.Column(c).FillWidth().Gap(4).Children(func() {
						ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Wrap().Children(func() {
							ui.Text(c, fmt.Sprintf("%d.", idx+1)).FontSize(12).TextColor(pal.TextMuted)
							ui.Text(c, member).FontSize(12).TextColor(pal.Text).Grow(1).MinWidth(120).MaxLines(1).Ellipsis("...")
							if advanced {
								m.configInlineModelConcurrency(c, pal, name, member, "")
							}
							if idx > 0 && uiButtonStyled(c, m.Text("poolMoveUp"), btnSecondary, 9, 3.5, 12.5).Label(fmt.Sprintf("%s %s", m.Text("poolMoveUp"), member)).Clicked() {
								moveFrom, moveTo = idx, idx-1
							}
							if idx+1 < len(pool.Models) && uiButtonStyled(c, m.Text("poolMoveDown"), btnSecondary, 9, 3.5, 12.5).Label(fmt.Sprintf("%s %s", m.Text("poolMoveDown"), member)).Clicked() {
								moveFrom, moveTo = idx, idx+1
							}
							if len(pool.Models) > 1 && uiButtonStyled(c, m.Text("cfgDelete"), btnDanger, 9, 3.5, 12.5).Label(fmt.Sprintf("%s %s", m.Text("cfgDelete"), member)).Clicked() {
								removeMember = idx
							}
						})
						m.configModelConcurrencyError(c, pal, member, "")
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
							if next == "" {
								return
							}
							if m.poolDuplicateMember(pool.Models, next) {
								_ = m.record(fmt.Errorf(m.Text("poolDuplicateMemberErr"), next, ref))
								return
							}
							pool.Models = append(pool.Models, next)
							m.cfgForm.Pools[name] = pool
							m.stageConfigEdit()
						})
					}
				})
			})
		}

		if deleteKey != "" {
			ref := "@" + deleteKey
			if refs := m.poolReferences(ref); len(refs) > 0 {
				_ = m.record(fmt.Errorf(m.Text("poolInUseDepsErr"), ref, strings.Join(refs, m.Text("poolRefSeparator"))))
			} else {
				delete(m.cfgForm.Pools, deleteKey)
				m.SetExpanded("pool:"+deleteKey, false)
				m.SetExpanded("pool-advanced:"+deleteKey, false)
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

				advanced := m.IsExpanded("pool-new:advanced")
				if uiDisclosure(c, m.Text("poolAdvanced"), advanced).Key("pool-new:advanced").Label(m.Text("poolAdvanced") + " · " + m.Text("poolAddToggle")).Clicked() {
					advanced = !advanced
					m.SetExpanded("pool-new:advanced", advanced)
				}
				if advanced {
					newOverflow := m.cfgForm.NewPoolOverflow
					if uiSwitch(c, &newOverflow, m.Text("poolOverflowLabel")).Changed() {
						m.cfgForm.NewPoolOverflow = newOverflow
						m.cfgEditRev++
					}
					ui.Text(c, m.Text("poolOverflowHint")).FontSize(12).TextColor(pal.TextMuted).MaxLines(3)
				}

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
						m.cfgForm.NewPoolOverflow = false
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
	route := m.cfgForm.newRouteDraft()
	if !routeHasOverrides(route) {
		return false
	}
	m.cfgForm.Routes = append(m.cfgForm.Routes, route)
	m.cfgForm.routeOriginalNames = append(m.cfgForm.routeOriginalNames, route.Name)
	m.cfgForm.NewRouteName = ""
	m.cfgForm.NewRouteRepos = ""
	m.cfgForm.NewRouteAuthors = ""
	m.cfgForm.NewRouteWho = nil
	m.cfgForm.NewRouteAction = store.RouteActionReview
	m.cfgForm.NewRouteAutoPost = nil
	m.cfgForm.NewRouteModel = ""
	m.cfgForm.NewRouteIntensity = ""
	m.cfgForm.NewRouteEffort = ""
	m.routeAddOpen = false
	delete(m.routeEditing, "route-new:advanced")
	delete(m.routeEditing, "route-new:inspect")
	delete(m.routeEditing, "route-new:model-opts")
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
	var parts []string
	if route.Action != "" {
		parts = append(parts, m.ruleActionLabel(route.Action))
	}
	if len(route.Who) > 0 {
		whoLabels := make([]string, 0, len(route.Who))
		for _, w := range route.Who {
			whoLabels = append(whoLabels, m.ruleWhoTokenLabel(w))
		}
		parts = append(parts, m.Text("ruleWhoLabel")+"："+strings.Join(whoLabels, ", "))
	}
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
	if len(parts) > 0 {
		summaryLine = strings.Join(parts, " · ") + " · " + summaryLine
	}
	var overrides []string
	if route.AutoPost != nil {
		if *route.AutoPost {
			overrides = append(overrides, m.Text("ruleAutoPostOn"))
		} else {
			overrides = append(overrides, m.Text("ruleAutoPostOff"))
		}
	}
	if route.Model != "" {
		overrides = append(overrides, m.Text("runPreviewModel")+" "+route.Model)
	}
	if route.Intensity != "" {
		overrides = append(overrides, m.Text("cfgIntensity")+" "+m.intensityValueLabel(route.Intensity))
	}
	if route.Effort != "" {
		overrides = append(overrides, m.Text("runPreviewEffort")+" "+m.effortValueLabel(route.Effort))
	}
	if route.Plan != "" {
		overrides = append(overrides, m.Text("runPreviewPlan")+" "+m.planValueLabel(route.Plan))
	}
	if route.Timeout != "" {
		overrides = append(overrides, m.Text("previewBudget")+" "+route.Timeout)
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

func (m *Model) resolveRunPreview() (runPreview, error) {
	cfg, err := m.cfgForm.toConfig(m.cfgBase)
	if err != nil {
		return runPreview{}, err
	}
	return m.resolveRoutePreview(cfg)
}

func (m *Model) previewRoutes(routes []store.RouteConfig) []store.RouteConfig {
	if m.routeAddOpen {
		if r := m.cfgForm.newRouteDraft(); routeHasOverrides(r) {
			return append(slices.Clip(routes), r)
		}
	}
	return routes
}

func (m *Model) resolveRoutePreview(cfg store.Config) (runPreview, error) {
	cfg.Routes = m.previewRoutes(cfg.Routes)
	if err := store.ValidateModelTransition(m.cfgBase, cfg); err != nil {
		return runPreview{}, fieldConfigError("model", err)
	}
	return resolveRunPreview(cfg, m.sampleScope())
}

func (m *Model) sampleScope() store.RunScope {
	me := strings.TrimSpace(m.discoverySnapshot().inventory.Login)
	if me == "" {
		m.mu.Lock()
		me = strings.TrimSpace(m.configSnap.ActiveGitHubUser)
		m.mu.Unlock()
	}
	if me == "" {
		me = strings.TrimSpace(m.cfgBase.GitHub.User)
	}
	scope := store.RunScope{
		RepoName:       m.runPreviewRepo,
		Author:         m.runPreviewAuthor,
		Me:             me,
		HasPostedDraft: m.runPreviewPosted,
	}
	if i := m.runPreviewRoleIdx - 1; i >= 0 && i < len(knownRoles) {
		scope.AuthorAssociation = knownRoles[i]
	}
	switch m.runPreviewReqIdx {
	case 1:
		scope.ReviewersKnown = true
		if me != "" {
			scope.RequestedReviewers = []string{me}
		}
	case 2:
		scope.ReviewersKnown = true
	}
	return scope
}

type previewRow struct {
	label, value, source string
	unknown, exception   bool
}

func (m *Model) runPreviewRows(p runPreview) []previewRow {
	row := func(key string, f previewField, value string) previewRow {
		if f.Unknown != "" {
			return previewRow{label: m.Text(key), value: m.Text(f.Unknown), unknown: true}
		}
		return previewRow{
			label: m.Text(key), value: value, source: m.localizedResolutionSource(f.Source),
			exception: strings.HasPrefix(f.Source, "routes[") || strings.HasPrefix(f.Source, "people["),
		}
	}
	groups := m.Text("previewUncapped")
	if n := store.IntensityMaxGroups(p.Intensity.Value); n > 0 {
		groups = strconv.Itoa(n)
	}
	budget := p.Timeout.Value
	if budget == "0s" {
		budget = m.Text("cfgTimeoutNone")
	}
	model := p.Model.Value
	if store.IsPoolSyntax(model) {
		model = fmt.Sprintf(m.Text("previewPool"), model)
	}
	return []previewRow{
		row("runPreviewModel", p.Model, model),
		row("runPreviewEffort", p.Effort, m.effortValueLabel(p.Effort.Value)),
		row("runPreviewPlan", p.Plan, m.planValueLabel(p.Plan.Value)),
		row("previewGroups", p.Intensity, groups),
		row("runPreviewLanguage", p.Language, p.Language.Value),
		row("previewBudget", p.Timeout, budget),
		row("previewIdle", p.IdleTimeout, p.IdleTimeout.Value),
		row("previewJob", p.JobTimeout, p.JobTimeout.Value),
	}
}

func (m *Model) previewUsesRequested() bool {
	if m.runPreviewReqIdx != 0 || m.runPreviewPosted {
		return true
	}
	for _, r := range m.previewRoutes(m.cfgForm.Routes) {
		for _, w := range r.Who {
			if strings.TrimPrefix(strings.TrimSpace(w), "!") == store.RouteWhoRequested {
				return true
			}
		}
	}
	return false
}

func (m *Model) runPreviewInputs(c *ui.Context, pal palette, roleKey string) {
	ui.Row(c).FillWidth().Gap(8).Wrap().Children(func() {
		uiField(c, m.Text("runPreviewRepo"), &m.runPreviewRepo, "owner/repo")
		author := uiField(c, m.Text("runPreviewAuthor"), &m.runPreviewAuthor, "@login")
		m.focusConfigEditor("repo-preview-author", author)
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
		uiSegmented(c, &m.runPreviewRoleIdx, roleLabels, roleKey)
	})
	if m.previewUsesRequested() {
		if m.runPreviewReqIdx < 0 || m.runPreviewReqIdx > 2 {
			m.runPreviewReqIdx = 0
		}
		ui.Column(c).FillWidth().Gap(5).Children(func() {
			ui.Text(c, m.Text("runPreviewRequested")).FontSize(12).Bold().TextColor(pal.TextMuted)
			ui.Row(c).FillWidth().Gap(6).Wrap().AlignItems(ui.Center).Children(func() {
				uiSegmented(c, &m.runPreviewReqIdx, []string{
					m.Text("runPreviewUnspecified"),
					m.Text("runPreviewRequestedYes"),
					m.Text("runPreviewRequestedNo"),
				}, roleKey+":req")
				if uiButtonChoice(c, m.Text("runPreviewPostedDraft"), m.runPreviewPosted).Clicked() {
					m.runPreviewPosted = !m.runPreviewPosted
				}
			})
		})
	}

}

func (m *Model) routeMatches() string {
	cfg := store.Config{Routes: m.previewRoutes(m.cfgForm.Routes)}
	s := previewScope(cfg, m.sampleScope())
	matches := store.MatchRoutes(cfg, store.RouteContext{
		RepoName:           s.RepoName,
		Author:             s.Author,
		AuthorAssociation:  s.AuthorAssociation,
		Me:                 s.Me,
		ReviewersKnown:     s.ReviewersKnown,
		RequestedReviewers: s.RequestedReviewers,
		HasPostedDraft:     s.HasPostedDraft,
	})
	var confirmed, pending []string
	matched := make([]bool, len(cfg.Routes))
	for _, match := range matches {
		matched[match.Index] = true
	}
	for i, r := range cfg.Routes {
		number := fmt.Sprintf("#%d", i+1)
		if uncertainRoute(r, s) != "" {
			pending = append(pending, number)
		} else if matched[i] {
			confirmed = append(confirmed, number)
		}
	}
	var parts []string
	if len(confirmed) > 0 {
		parts = append(parts, fmt.Sprintf(m.Text("routeMatched"), strings.Join(confirmed, ", ")))
	}
	if len(pending) > 0 {
		parts = append(parts, fmt.Sprintf(m.Text("routeUncertain"), strings.Join(pending, ", ")))
	}
	if len(parts) == 0 {
		return m.Text("routeNoMatch")
	}
	return strings.Join(parts, " · ")
}

func (m *Model) runPreviewPanel(c *ui.Context, pal palette) {
	ui.Column(c).FillWidth().Padding(14, 16, 14, 16).Gap(10).Draw(func(p *ui.Painter, r ui.Rect) {
		drawPanel(p, r, pal.Surface, pal.Border)
	}).Children(func() {
		ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
			if uiDisclosure(c, m.Text("routeTry"), true).Clicked() {
				m.previewOpen = false
			}
			ui.Spacer(c)
			if m.cfgDirty {
				ui.Text(c, m.Text("runPreviewDirty")).FontSize(12).Bold().TextColor(pal.Warning)
			}
		})
		ui.Text(c, m.Text("routeTryHint")).FontSize(12).TextColor(pal.TextMuted)
		m.runPreviewInputs(c, pal, "run-preview-role")
		if m.routeAddOpen && routeHasOverrides(m.cfgForm.newRouteDraft()) {
			ui.Text(c, m.Text("routePendingPreview")).FontSize(12).TextColor(pal.Warning)
		}
		resolved, err := m.resolveRunPreview()
		if err != nil {
			m.routeMoveControls(c, pal)
			ui.Text(c, firstLine(err.Error())).FontSize(12).TextColor(pal.Danger).MaxLines(3)
			return
		}
		ui.Text(c, m.routeMatches()).FontSize(12.5).Bold().TextColor(pal.Accent)
		if cfg, cerr := m.cfgForm.toConfig(m.cfgBase); cerr == nil {
			cfg.Routes = m.previewRoutes(cfg.Routes)
			s := previewScope(cfg, m.sampleScope())
			ctx := store.RouteContext{
				RepoName:           s.RepoName,
				Author:             s.Author,
				AuthorAssociation:  s.AuthorAssociation,
				Me:                 s.Me,
				ReviewersKnown:     s.ReviewersKnown,
				RequestedReviewers: s.RequestedReviewers,
				HasPostedDraft:     s.HasPostedDraft,
			}
			routes := store.EffectiveRoutes(cfg)
			decisionUnknown := ""
			for _, r := range routes {
				if r.Action == "" {
					continue
				}
				if reason := uncertainRoute(r, s); reason != "" {
					decisionUnknown = reason
					break
				}
				if store.MatchRouteConditions(r, ctx) {
					break
				}
			}
			eval := store.EvaluateReviewRules(routes, ctx)
			decisionText := m.Text("prNoRuleMatched")
			switch {
			case decisionUnknown != "":
				decisionText = m.Text(decisionUnknown)
			case eval.State == store.RuleEvalIdentityUnknown:
				decisionText = m.Text("previewIdentity")
			case eval.State == store.RuleEvalReviewersUnknown:
				decisionText = m.Text("previewRequested")
			case eval.State == store.RuleEvalMatched:
				name := strings.TrimSpace(eval.Route.Name)
				if name == "" {
					name = fmt.Sprintf("routes[%d]", eval.Index)
				}
				decisionText = fmt.Sprintf("#%d %s · %s", eval.Index+1, name, m.ruleActionLabel(eval.Action))
			}
			apOn, apSrc := cfg.EffectiveAutoPostFor(ctx)
			apVal := m.Text("ruleAutoPostOff")
			if apOn {
				apVal = m.Text("ruleAutoPostOn")
			}
			apSourceLabel := m.autoPostSourceLabel(apSrc)
			if decisionUnknown != "" || eval.State == store.RuleEvalIdentityUnknown || eval.State == store.RuleEvalReviewersUnknown {
				if slices.ContainsFunc(routes, func(r store.RouteConfig) bool { return r.AutoPost != nil }) {
					apVal = m.Text("prUncertain")
					apSourceLabel = ""
				}
			}
			ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Text(c, m.Text("ruleDecisionCol")).FontSize(12).Bold().TextColor(pal.TextMuted).Width(106)
				ui.Text(c, decisionText).FontSize(12).Bold().TextColor(pal.Text).Grow(1).MinWidth(0)
			})
			ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Text(c, m.Text("ruleAutoPostCol")).FontSize(12).Bold().TextColor(pal.TextMuted).Width(106)
				ui.Text(c, apVal).FontSize(12).Bold().TextColor(pal.Text).Grow(1).MinWidth(0)
				if apSourceLabel != "" {
					ui.Text(c, apSourceLabel).FontSize(12).TextColor(pal.TextDim).MaxWidthPercent(38)
				}
			})
		}
		m.routeMoveControls(c, pal)
		m.routeComparison(c, pal, resolved)
		for _, row := range m.runPreviewRows(resolved) {
			if !m.previewDetails && !row.exception && !row.unknown {
				continue
			}
			ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Text(c, row.label).FontSize(12).Bold().TextColor(pal.TextMuted).Width(106)
				ui.Text(c, row.value).FontSize(12).Bold().TextColor(pal.Text).Grow(1).MinWidth(0)
				if row.source != "" {
					ui.Text(c, row.source).FontSize(12).TextColor(pal.TextDim).MaxWidthPercent(38)
				}
			})
		}
		if uiDisclosure(c, m.Text("routeAllResults"), m.previewDetails).Clicked() {
			m.previewDetails = !m.previewDetails
		}
	})
}

// routeRepoNotice mirrors store.LegacyConfigNotices for a draft route. Rule
// notices are derived from the current rows so moving or deleting a rule can
// never attach a snapshot index to a different rule.
func routeRepoNotice(pattern string) (code, value string, ok bool) {
	trimmed := strings.TrimSpace(pattern)
	trimmed = strings.TrimPrefix(trimmed, "!")
	if trimmed == "" || trimmed == "*" || strings.ContainsAny(trimmed, "*?") || store.ValidRepoName(trimmed) {
		return "", "", false
	}
	if store.LooksLikeLocalPath(trimmed) {
		return store.NoticeRoutePathPattern, pattern, true
	}
	return store.NoticeInvalidRepoPattern, pattern, true
}

func (m *Model) routeNotices(c *ui.Context, pal palette, idx int, route store.RouteConfig) {
	for j, pattern := range route.Repos {
		code, value, ok := routeRepoNotice(pattern)
		if !ok {
			continue
		}
		field := fmt.Sprintf("routes[%d].repos[%d]", idx, j)
		var text string
		switch code {
		case store.NoticeRoutePathPattern:
			text = fmt.Sprintf(m.Text("noticeRoutePathPattern"), field, value)
		case store.NoticeInvalidRepoPattern:
			text = fmt.Sprintf(m.Text("noticeInvalidRepoPattern"), field, value)
		default:
			continue
		}
		ui.Text(c, text).FontSize(12).Bold().TextColor(pal.Warning).MaxLines(3)
	}
}

func (m *Model) routeInspectOpen(c *ui.Context, key, label string) bool {
	if m.routeEditing == nil {
		m.routeEditing = map[string]bool{}
	}
	openKey := key + ":inspect"
	open := m.routeEditing[openKey]
	if uiButtonChoice(c, label, open).Clicked() {
		open = !open
		m.routeEditing[openKey] = open
	}
	return open
}

// Samples come from the current inventory and observed authors. Selecting one
// only fills the preview scope; drafts and watch lists stay untouched.
func (m *Model) routeInspectSamples(c *ui.Context, pal palette, choices routeChoices) {
	ui.Text(c, m.Text("routeInspectSample")).FontSize(12).Bold().TextColor(pal.TextMuted).MaxLines(2)
	if len(choices.repos) == 0 && len(choices.authors) == 0 {
		ui.Text(c, m.Text("routeInspectNoSamples")).FontSize(12).TextColor(pal.TextMuted).MaxLines(3)
	}
	ui.Row(c).FillWidth().Gap(5).AlignItems(ui.Center).Wrap().Children(func() {
		ui.Text(c, m.Text("routeSampleRepos")).FontSize(12).TextColor(pal.TextMuted)
		if uiButtonChoice(c, m.Text("routeSampleNone"), strings.TrimSpace(m.runPreviewRepo) == "").Clicked() {
			m.runPreviewRepo = ""
		}
		for _, repo := range choices.repos {
			repo := repo
			if uiButtonChoice(c, repo, strings.EqualFold(strings.TrimSpace(m.runPreviewRepo), repo)).Clicked() {
				m.runPreviewRepo = repo
			}
		}
	})
	ui.Row(c).FillWidth().Gap(5).AlignItems(ui.Center).Wrap().Children(func() {
		ui.Text(c, m.Text("routeSampleAuthors")).FontSize(12).TextColor(pal.TextMuted)
		cur := strings.TrimPrefix(strings.TrimSpace(m.runPreviewAuthor), "@")
		if uiButtonChoice(c, m.Text("routeSampleNone"), cur == "").Clicked() {
			m.runPreviewAuthor = ""
		}
		for _, author := range choices.authors {
			author := author
			login := strings.TrimPrefix(author, "@")
			if uiButtonChoice(c, author, cur != "" && strings.EqualFold(cur, login)).Clicked() {
				m.runPreviewAuthor = login
			}
		}
	})
	if m.runPreviewRoleIdx < 0 || m.runPreviewRoleIdx > len(knownRoles) {
		m.runPreviewRoleIdx = 0
	}
	ui.Row(c).FillWidth().Gap(5).AlignItems(ui.Center).Wrap().Children(func() {
		ui.Text(c, m.Text("routeSampleRoles")).FontSize(12).TextColor(pal.TextMuted)
		if uiButtonChoice(c, m.Text("routeSampleNone"), m.runPreviewRoleIdx == 0).Clicked() {
			m.runPreviewRoleIdx = 0
		}
		for i, role := range knownRoles {
			idx := i + 1
			if uiButtonChoice(c, m.roleLabel(role), m.runPreviewRoleIdx == idx).Clicked() {
				m.runPreviewRoleIdx = idx
			}
		}
	})
	if m.previewUsesRequested() {
		if m.runPreviewReqIdx < 0 || m.runPreviewReqIdx > 2 {
			m.runPreviewReqIdx = 0
		}
		ui.Row(c).FillWidth().Gap(5).AlignItems(ui.Center).Wrap().Children(func() {
			ui.Text(c, m.Text("runPreviewRequested")).FontSize(12).TextColor(pal.TextMuted)
			reqLabels := []string{m.Text("runPreviewUnspecified"), m.Text("runPreviewRequestedYes"), m.Text("runPreviewRequestedNo")}
			for idx, label := range reqLabels {
				idx := idx
				if uiButtonChoice(c, label, m.runPreviewReqIdx == idx).Clicked() {
					m.runPreviewReqIdx = idx
				}
			}
			if uiButtonChoice(c, m.Text("runPreviewPostedDraft"), m.runPreviewPosted).Clicked() {
				m.runPreviewPosted = !m.runPreviewPosted
			}
		})
	}
}

// routeInspectPanel shows the shared sample and the resolver's per-field
// result with its source. Invalid drafts show the error instead of old rows.
func (m *Model) routeInspectPanel(c *ui.Context, pal palette, choices routeChoices) {
	m.routeInspectSamples(c, pal, choices)
	if m.routeAddOpen && routeHasOverrides(m.cfgForm.newRouteDraft()) {
		ui.Text(c, m.Text("routePendingPreview")).FontSize(12).TextColor(pal.Warning)
	}
	resolved, err := m.resolveRunPreview()
	if err != nil {
		ui.Text(c, fmt.Sprintf(m.Text("routeInspectInvalid"), firstLine(err.Error()))).FontSize(12).TextColor(pal.Danger).MaxLines(3)
		return
	}
	ui.Row(c).FillWidth().Gap(8).Children(func() {
		ui.Text(c, m.Text("routeFieldColumn")).FontSize(12).Bold().TextColor(pal.TextDim).Width(96)
		ui.Text(c, m.Text("routeResultColumn")).FontSize(12).Bold().TextColor(pal.TextDim).Grow(1)
		ui.Text(c, m.Text("routeSourceColumn")).FontSize(12).Bold().TextColor(pal.TextDim).MaxWidthPercent(38)
	})
	for _, row := range m.runPreviewRows(resolved) {
		ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Text(c, row.label).FontSize(12).Bold().TextColor(pal.TextMuted).Width(96).MaxLines(2)
			ui.Text(c, row.value).FontSize(12).Bold().TextColor(pal.Text).Grow(1).MinWidth(0).MaxLines(2).Ellipsis("...")
			if row.source != "" {
				ui.Text(c, row.source).FontSize(12).TextColor(pal.TextDim).MaxWidthPercent(38).MaxLines(2).Ellipsis("...")
			}
		})
	}
}

func (m *Model) configRoutesSection(c *ui.Context, pal palette) {
	m.ensureRulePreview(m.routeAddOpen)
	ruleHits, ruleUnknown, unmatchedOpen, unknownOpen, hasHits, previewErr := m.ruleLiveHitCounts()

	ui.Column(c).
		FillWidth().
		Padding(14, 16, 14, 16).
		Gap(10).
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawPanel(p, r, pal.Surface, pal.Border)
		}).
		Children(func() {
			ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Wrap().Children(func() {
				ui.Text(c, m.Text("rulesSectionTitleNew")).FontSize(13.5).Bold().TextColor(pal.Text)
				ui.Spacer(c)
				if !m.previewOpen && uiButtonSmall(c, m.Text("routeTry"), btnSecondary).Clicked() {
					m.previewOpen = true
					m.previewDetails = false
				}
				if uiButtonSmall(c, "+ "+m.Text("ruleAddToggleNew"), btnPrimary).Clicked() {
					m.routeAddOpen = !m.routeAddOpen
					if !m.routeAddOpen {
						delete(m.routeEditing, "route-new:advanced")
						delete(m.routeEditing, "route-new:inspect")
						delete(m.routeEditing, "route-new:model-opts")
					}
					m.cfgEditRev++
				}
			})
			ui.Text(c, m.Text("rulesSectionHintNew")).FontSize(12).TextColor(pal.TextMuted)

			if len(m.cfgForm.Routes) == 0 && !m.routeAddOpen {
				ui.Text(c, m.Text("rulesEmptyNew")).FontSize(12).TextColor(pal.Warning)
			}

			var choices routeChoices
			if m.routeAddOpen || len(m.routeEditing) > 0 {
				choices = m.routeChoices()
			}
			moveFrom, moveTo := -1, -1
			removeIdx := -1
			for i := range m.cfgForm.Routes {
				idx := i
				route := &m.cfgForm.Routes[idx]
				editKey := fmt.Sprintf("route-edit:%d", idx)
				editing := m.routeEditing[editKey]
				modelOptsKey := editKey + ":model-opts"
				hasModelOpts := route.Model != "" || route.Effort != "" || route.Intensity != "" || route.Plan != "" || route.Timeout != ""
				modelOptsOpen, modelOptsSet := m.routeEditing[modelOptsKey]
				if !modelOptsSet {
					modelOptsOpen = hasModelOpts
				}

				ui.Column(c).Key(fmt.Sprintf("rule-card:%d", idx)).FillWidth().Padding(10, 12, 10, 12).Gap(7).Background(pal.SurfaceMuted).Radius(6).Children(func() {
					title := strings.TrimSpace(route.Name)
					if title == "" {
						title = fmt.Sprintf("routes[%d]", idx)
					}
					ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Wrap().Children(func() {
						ui.Text(c, fmt.Sprintf("#%d %s", idx+1, title)).FontSize(13).Bold().TextColor(pal.Text).MaxWidthPercent(100).MaxLines(2).Ellipsis("...")
						uiBadge(c, m.ruleActionLabel(route.Action), m.ruleActionTone(route.Action))
						if route.AutoPost != nil {
							if *route.AutoPost {
								uiBadge(c, m.Text("ruleAutoPostOn"), toneWarning)
							} else {
								uiBadge(c, m.Text("ruleAutoPostOff"), toneNeutral)
							}
						}
						if hasHits && idx < len(ruleHits) {
							hitTone := toneNeutral
							hitLabel := fmt.Sprintf(m.Text("ruleHitsOpenPRs"), ruleHits[idx])
							if idx < len(ruleUnknown) && ruleUnknown[idx] > 0 {
								hitTone = toneWarning
								hitLabel = fmt.Sprintf(m.Text("ruleHitsOpenPRsPending"), ruleHits[idx], ruleUnknown[idx])
							} else if ruleHits[idx] > 0 {
								hitTone = toneInfo
							}
							uiBadge(c, hitLabel, hitTone)
						}
						ui.Spacer(c)
						if idx > 0 && uiButtonStyled(c, m.Text("poolMoveUp"), btnSecondary, 9, 3.5, 12.5).Label(fmt.Sprintf("%s #%d", m.Text("poolMoveUp"), idx+1)).Clicked() {
							moveFrom, moveTo = idx, idx-1
						}
						if idx+1 < len(m.cfgForm.Routes) && uiButtonStyled(c, m.Text("poolMoveDown"), btnSecondary, 9, 3.5, 12.5).Label(fmt.Sprintf("%s #%d", m.Text("poolMoveDown"), idx+1)).Clicked() {
							moveFrom, moveTo = idx, idx+1
						}
						editLabel := m.Text("routeEditBtn")
						if editing {
							editLabel = m.Text("routeDoneBtn")
						}
						if uiButtonStyled(c, editLabel, btnSecondary, 9, 3.5, 12.5).Label(fmt.Sprintf("%s #%d", editLabel, idx+1)).Clicked() {
							if m.routeEditing == nil {
								m.routeEditing = map[string]bool{}
							}
							if editing {
								editing = false
								delete(m.routeEditing, editKey)
								delete(m.routeEditing, editKey+":advanced")
								delete(m.routeEditing, editKey+":inspect")
								delete(m.routeEditing, modelOptsKey)
							} else {
								m.routeEditing[editKey] = true
							}
						}
						if uiButtonStyled(c, m.Text("cfgDelete"), btnDanger, 9, 3.5, 12.5).Label(fmt.Sprintf("%s #%d", m.Text("cfgDelete"), idx+1)).Clicked() {
							removeIdx = idx
						}
					})

					if !editing {
						m.renderRuleConditionChips(c, pal, *route, idx)
					}
					m.routeWarning(c, pal, *route)
					m.routeNotices(c, pal, idx, *route)
					if editing {
						if uiField(c, m.Text("routeNameLabel"), &route.Name, "external-contributors").Changed() {
							m.stageConfigEdit()
						}
						m.ruleActionAndAutoPostEditor(c, pal, fmt.Sprintf("route:%d", idx), &route.Action, &route.AutoPost, true)
						ui.Text(c, m.Text("routeEditMatchSection")).FontSize(12).Bold().TextColor(pal.TextMuted)
						m.ruleWhoEditor(c, pal, &route.Who, true)
						m.routeConditions(c, editKey, route, false, choices)
						m.ruleRoleChipsEditor(c, pal, &route.Authors, false)
						if uiDisclosure(c, m.Text("ruleModelOptions"), modelOptsOpen).Clicked() {
							if m.routeEditing == nil {
								m.routeEditing = map[string]bool{}
							}
							m.routeEditing[modelOptsKey] = !modelOptsOpen
						}
						if modelOptsOpen {
							m.routeOverridesEditor(c, pal, fmt.Sprintf("route:%d", idx), &route.Model, &route.Intensity, &route.Effort, true)
							if route.Plan != "" || route.Timeout != "" {
								ui.Row(c).FillWidth().Wrap().Gap(6).AlignItems(ui.Center).Children(func() {
									if route.Plan != "" {
										uiBadge(c, m.Text("runPreviewPlan")+": "+m.planValueLabel(route.Plan), toneNeutral)
									}
									if route.Timeout != "" {
										uiBadge(c, m.Text("cfgTimeout")+": "+route.Timeout, toneNeutral)
									}
								})
							}
						}
						ui.Text(c, m.Text("routeEditImpactSection")).FontSize(12).Bold().TextColor(pal.TextMuted)
						if m.routeInspectOpen(c, editKey, fmt.Sprintf("%s #%d", m.Text("routeInspectToggle"), idx+1)) {
							m.routeInspectPanel(c, pal, choices)
						}
					}
				})
			}

			if moveFrom >= 0 && moveTo >= 0 {
				m.moveRoute(moveFrom, moveTo)
			} else if removeIdx >= 0 {
				m.cfgForm.Routes = slices.Delete(m.cfgForm.Routes, removeIdx, removeIdx+1)
				m.cfgForm.routeOriginalNames = slices.Delete(m.cfgForm.routeOriginalNames, removeIdx, removeIdx+1)
				m.clearIndexedRouteEditors()
				m.stageConfigEdit()
			}

			if m.routeAddOpen {
				ui.Column(c).Key("rule-card:new").FillWidth().Padding(10, 12, 10, 12).Gap(8).Background(pal.SurfaceMuted).Radius(6).Children(func() {
					r := m.cfgForm.newRouteDraft()
					if uiField(c, m.Text("routeNameLabel"), &m.cfgForm.NewRouteName, r.Name).Changed() {
						m.cfgEditRev++
					}
					m.ruleActionAndAutoPostEditor(c, pal, "route-new", &m.cfgForm.NewRouteAction, &m.cfgForm.NewRouteAutoPost, false)
					ui.Text(c, m.Text("routeEditMatchSection")).FontSize(12).Bold().TextColor(pal.TextMuted)
					m.ruleWhoEditor(c, pal, &m.cfgForm.NewRouteWho, false)
					m.routeConditions(c, "route-new", &r, true, choices)
					m.ruleRoleChipsEditor(c, pal, &r.Authors, true)
					r = m.cfgForm.newRouteDraft()
					m.routeWarning(c, pal, r)
					newHasModelOpts := m.cfgForm.NewRouteModel != "" || m.cfgForm.NewRouteIntensity != "" || m.cfgForm.NewRouteEffort != ""
					newModelOptsOpen, newModelOptsSet := m.routeEditing["route-new:model-opts"]
					if !newModelOptsSet {
						newModelOptsOpen = newHasModelOpts
					}
					if uiDisclosure(c, m.Text("ruleModelOptions"), newModelOptsOpen).Clicked() {
						if m.routeEditing == nil {
							m.routeEditing = map[string]bool{}
						}
						m.routeEditing["route-new:model-opts"] = !newModelOptsOpen
					}
					if newModelOptsOpen {
						m.routeOverridesEditor(c, pal, "route-new", &m.cfgForm.NewRouteModel, &m.cfgForm.NewRouteIntensity, &m.cfgForm.NewRouteEffort, false)
					}
					if hasHits && len(ruleHits) > len(m.cfgForm.Routes) {
						draftIdx := len(m.cfgForm.Routes)
						draftTone := toneInfo
						draftLabel := fmt.Sprintf(m.Text("ruleHitsOpenPRs"), ruleHits[draftIdx])
						if draftIdx < len(ruleUnknown) && ruleUnknown[draftIdx] > 0 {
							draftTone = toneWarning
							draftLabel = fmt.Sprintf(m.Text("ruleHitsOpenPRsPending"), ruleHits[draftIdx], ruleUnknown[draftIdx])
						} else if ruleHits[draftIdx] == 0 {
							draftTone = toneNeutral
						}
						uiBadge(c, draftLabel, draftTone)
					}
					ui.Text(c, m.Text("routeEditImpactSection")).FontSize(12).Bold().TextColor(pal.TextMuted)
					if m.routeInspectOpen(c, "route-new", m.Text("routeInspectToggle")) {
						m.routeInspectPanel(c, pal, choices)
					}
					ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
						ui.Spacer(c)
						if uiButtonSmall(c, m.Text("cancel"), btnSecondary).Clicked() {
							m.routeAddOpen = false
							delete(m.routeEditing, "route-new:advanced")
							delete(m.routeEditing, "route-new:inspect")
							delete(m.routeEditing, "route-new:model-opts")
							m.cfgForm.NewRouteName = ""
							m.cfgForm.NewRouteRepos = ""
							m.cfgForm.NewRouteAuthors = ""
							m.cfgForm.NewRouteWho = nil
							m.cfgForm.NewRouteAction = store.RouteActionReview
							m.cfgForm.NewRouteAutoPost = nil
							m.cfgForm.NewRouteModel = ""
							m.cfgForm.NewRouteIntensity = ""
							m.cfgForm.NewRouteEffort = ""
							m.cfgEditRev++
						}
						if uiButtonSmall(c, "+ "+m.Text("ruleCreateBtnNew"), btnPrimary).Disabled(!routeHasOverrides(r)).Clicked() {
							m.saveNewRouteDraft()
						}
					})
				})
			}

			if hasHits && unmatchedOpen > 0 {
				ui.Text(c, fmt.Sprintf(m.Text("ruleUnmatchedOpenPRs"), unmatchedOpen)).FontSize(12).TextColor(pal.TextMuted)
			}
			if hasHits && unknownOpen > 0 {
				ui.Text(c, fmt.Sprintf(m.Text("ruleUnknownOpenPRs"), unknownOpen)).FontSize(12).TextColor(pal.Warning)
			}
			if !hasHits && previewErr != nil {
				ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Wrap().Children(func() {
					ui.Text(c, m.Text("rulePreviewError")).FontSize(12).TextColor(pal.Warning)
					if uiButtonSmall(c, m.Text("rulePreviewRetry"), btnSecondary).Clicked() {
						m.retryRulePreview(m.routeAddOpen)
					}
				})
			}
		})
}

func (m *Model) roleLabel(role string) string {
	switch strings.ToUpper(strings.TrimSpace(role)) {
	case "MANNEQUIN":
		return m.Text("roleMannequin")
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

func (m *Model) routeOverridesEditor(c *ui.Context, pal palette, keyPrefix string, modelVal, intensityVal, effortVal *string, stagesChanges bool) {
	changed := func() {
		if stagesChanges {
			m.stageConfigEdit()
		} else {
			m.cfgEditRev++
		}
	}
	ui.Column(c).FillWidth().Gap(6).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Wrap().Gap(6).Children(func() {
			ui.Text(c, m.Text("routeModelLabel")).FontSize(12).Bold().TextColor(pal.TextMuted)
			current := strings.TrimSpace(*modelVal)
			if uiButtonChoice(c, m.Text("routeInherit"), current == "").Clicked() && current != "" {
				*modelVal = ""
				changed()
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
				changed()
			})
		}

		intIdx := indexOfStr(intensityChoices, *intensityVal)
		prevInt := intIdx
		ui.Column(c).FillWidth().Gap(4).Children(func() {
			ui.Text(c, m.Text("cfgIntensity")).FontSize(12).Bold().TextColor(pal.TextMuted)
			uiSegmented(c, &intIdx, m.intensityChoiceLabels(), keyPrefix+":intensity")
		})
		if intIdx != prevInt {
			*intensityVal = intensityChoice(intIdx)
			changed()
		}

		effIdx := indexOfStr(effortValues, *effortVal)
		prevEff := effIdx
		ui.Column(c).FillWidth().Gap(4).Children(func() {
			ui.Text(c, m.Text("routeEffortLabel")).FontSize(12).Bold().TextColor(pal.TextMuted)
			uiSegmented(c, &effIdx, m.effortChoiceLabels(), keyPrefix+":effort")
		})
		if effIdx != prevEff {
			*effortVal = effortValues[max(0, min(effIdx, len(effortValues)-1))]
			changed()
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

func poolMemberConcurrencyFocusKey(poolName, modelKey string) string {
	return "pool:" + poolName + ":models." + modelKey + ".max_concurrency"
}

func (m *Model) modelConcurrencyCandidates(fullSelection, bareModelID string) []string {
	fullSelection = strings.TrimSpace(fullSelection)
	bareModelID = strings.TrimSpace(bareModelID)
	if fullSelection == "" || store.IsPoolSyntax(fullSelection) {
		return nil
	}
	canonCfg := store.Config{Providers: m.cfgForm.Providers, AllowLocalMagpie: m.cfgBase.AllowLocalMagpie}
	canon := store.CanonicalModelEndpoint(canonCfg, fullSelection)
	if bareModelID == "" {
		if trimmed, ok := strings.CutPrefix(fullSelection, "//"); ok {
			bareModelID = trimmed
		} else if canon != "" {
			if prefix, rest, ok := strings.Cut(canon, "/"); ok && prefix != "" && rest != "" {
				if prefix == store.LocalMagpieProviderName && len(m.cfgForm.Providers) == 0 {
					bareModelID = rest
				} else {
					for _, p := range m.cfgForm.Providers {
						if p.Name == prefix {
							bareModelID = rest
							break
						}
					}
				}
			}
		}
	}
	var out []string
	add := func(k string) {
		k = strings.TrimSpace(k)
		if k == "" || strings.HasPrefix(k, "//") || slices.Contains(out, k) {
			return
		}
		out = append(out, k)
	}
	// Match runtime WorkerPool limitFor (ModelConcurrency on canonical bucket):
	// never write max_concurrency to a // selection key that limitFor ignores.
	add(canon)
	if !strings.HasPrefix(fullSelection, "//") {
		add(fullSelection)
	}
	add(bareModelID)
	return out
}

func (m *Model) getModelConcurrencyInput(fullSelection, bareModelID string) (key, raw string) {
	candidates := m.modelConcurrencyCandidates(fullSelection, bareModelID)
	if len(candidates) == 0 {
		return "", ""
	}
	for _, cand := range candidates {
		if v, ok := m.cfgForm.ModelConcurrencyInputs[cand]; ok {
			return cand, v
		}
	}
	for _, cand := range candidates {
		if ms, ok := m.cfgForm.Models[cand]; ok && ms.MaxConcurrency > 0 {
			return cand, strconv.Itoa(ms.MaxConcurrency)
		}
	}
	for _, cand := range candidates {
		if _, ok := m.cfgForm.Models[cand]; ok {
			return cand, ""
		}
	}
	return candidates[0], ""
}

func (m *Model) setModelConcurrencyInput(fullSelection, bareModelID, raw string) {
	candidates := m.modelConcurrencyCandidates(fullSelection, bareModelID)
	if len(candidates) == 0 {
		return
	}
	key, _ := m.getModelConcurrencyInput(fullSelection, bareModelID)
	if key == "" {
		key = candidates[0]
	}
	fieldKey := "models." + key + ".max_concurrency"
	n, parseErr := parseOptInt(raw, fieldKey)
	if parseErr == nil {
		if n == 0 && strings.TrimSpace(raw) == "" && m.cfgBase.Models[key].MaxConcurrency == 0 {
			delete(m.cfgForm.ModelConcurrencyInputs, key)
			if len(m.cfgForm.ModelConcurrencyInputs) == 0 {
				m.cfgForm.ModelConcurrencyInputs = nil
			}
		} else {
			if m.cfgForm.ModelConcurrencyInputs == nil {
				m.cfgForm.ModelConcurrencyInputs = map[string]string{}
			}
			m.cfgForm.ModelConcurrencyInputs[key] = raw
		}
		if m.cfgForm.Models == nil && n > 0 {
			m.cfgForm.Models = map[string]store.ModelSettings{}
		}
		ms := m.cfgForm.Models[key]
		ms.MaxConcurrency = n
		if ms == (store.ModelSettings{}) {
			delete(m.cfgForm.Models, key)
		} else {
			m.cfgForm.Models[key] = ms
		}
		if n == 0 {
			// Clear any redundant sibling key (e.g. bare alongside canon) so
			// restoring unlimited (0) actually removes the runtime override.
			for _, sibling := range candidates {
				if sibling == key {
					continue
				}
				delete(m.cfgForm.ModelConcurrencyInputs, sibling)
				if sib, ok := m.cfgForm.Models[sibling]; ok && sib.MaxConcurrency > 0 {
					sib.MaxConcurrency = 0
					if sib == (store.ModelSettings{}) {
						delete(m.cfgForm.Models, sibling)
					} else {
						m.cfgForm.Models[sibling] = sib
					}
				}
			}
			if len(m.cfgForm.ModelConcurrencyInputs) == 0 {
				m.cfgForm.ModelConcurrencyInputs = nil
			}
		}
		if len(m.cfgForm.Models) == 0 {
			m.cfgForm.Models = nil
		}
	} else {
		if m.cfgForm.ModelConcurrencyInputs == nil {
			m.cfgForm.ModelConcurrencyInputs = map[string]string{}
		}
		m.cfgForm.ModelConcurrencyInputs[key] = raw
	}
	m.stageConfigEdit()
}

func uiCompactInput(c *ui.Context, value *string, placeholder string, width float32) ui.Element {
	colors := pal(c)
	var input ui.Element
	ui.Row(c).
		Width(width).
		PaddingX(8).
		PaddingY(4).
		AlignItems(ui.Center).
		Background(colors.Surface).
		Border(1, colors.BorderStrong).
		Radius(6).
		Children(func() {
			input = ui.TextInputBase(c, value).
				Grow(1).
				Placeholder(placeholder).
				FontSize(12).
				TextColor(colors.Text)
		})
	return input
}

func (m *Model) configInlineModelConcurrency(c *ui.Context, pal palette, poolName, fullSelection, bareModelID string) {
	key, raw := m.getModelConcurrencyInput(fullSelection, bareModelID)
	if key == "" {
		return
	}
	focusKey := poolMemberConcurrencyFocusKey(poolName, key)
	edit := raw
	ui.Row(c).Gap(4).AlignItems(ui.Center).Children(func() {
		ui.Text(c, m.Text("modelConcurrencyShort")).FontSize(12).TextColor(pal.TextMuted)
		input := uiCompactInput(c, &edit, m.Text("modelConcurrencyUnlimitedShort"), 56).
			Label(fmt.Sprintf(m.Text("modelConcurrencyFor"), fullSelection))
		m.focusConfigEditor(focusKey, input)
		if input.Changed() {
			m.setModelConcurrencyInput(fullSelection, bareModelID, edit)
		}
	})
}

func (m *Model) configModelConcurrencyError(c *ui.Context, pal palette, fullSelection, bareModelID string) {
	key, raw := m.getModelConcurrencyInput(fullSelection, bareModelID)
	if key == "" {
		return
	}
	fieldKey := "models." + key + ".max_concurrency"
	if _, err := parseOptInt(raw, fieldKey); err != nil {
		ui.Text(c, err.Error()).FontSize(12).TextColor(pal.Danger).MaxLines(3)
		return
	}
	m.configFieldError(c, fieldKey)
}

func (m *Model) configPerModelConcurrencySection(c *ui.Context, pal palette, fullSelection, bareModelID string) {
	fullSelection = strings.TrimSpace(fullSelection)
	if fullSelection == "" || store.IsPoolSyntax(fullSelection) {
		return
	}
	key, raw := m.getModelConcurrencyInput(fullSelection, bareModelID)
	if key == "" {
		return
	}
	fieldKey := "models." + key + ".max_concurrency"
	displayModel := strings.TrimSpace(bareModelID)
	if displayModel == "" {
		displayModel = fullSelection
	}
	parsed, parseErr := parseOptInt(raw, fieldKey)
	presets := [][2]string{
		{"", m.Text("modelConcurrencyUnlimited")},
		{"2", "2"},
		{"4", "4"},
		{"8", "8"},
		{"16", "16"},
	}
	ui.Column(c).FillWidth().Padding(10, 12, 10, 12).Gap(6).Background(pal.SurfaceMuted).Radius(6).Children(func() {
		ui.Text(c, fmt.Sprintf(m.Text("modelConcurrencyTitle"), displayModel)).FontSize(12).Bold().TextColor(pal.TextMuted).MaxLines(2)
		ui.Row(c).FillWidth().Wrap().Gap(4).Children(func() {
			for _, opt := range presets {
				opt := opt
				selected := false
				if parseErr == nil {
					if opt[0] == "" {
						selected = parsed == 0
					} else {
						want, _ := strconv.Atoi(opt[0])
						selected = parsed == want
					}
				}
				if uiButtonChoice(c, opt[1], selected).Clicked() && !selected {
					m.setModelConcurrencyInput(fullSelection, bareModelID, opt[0])
				}
			}
		})
		ui.Row(c).FillWidth().AlignItems(ui.Center).Wrap().Gap(6).Children(func() {
			edit := raw
			placeholder := m.Text("modelConcurrencyUnlimited")
			input := uiCompactInput(c, &edit, placeholder, 110).
				Label(fmt.Sprintf(m.Text("modelConcurrencyFor"), fullSelection))
			m.focusConfigEditor(fieldKey, input)
			if input.Changed() {
				m.setModelConcurrencyInput(fullSelection, bareModelID, edit)
			}
			ui.Text(c, m.Text("modelConcurrencyUnit")).FontSize(12).TextColor(pal.TextMuted)
		})
		ui.Text(c, m.Text("modelConcurrencyDesc")).FontSize(12).TextColor(pal.TextMuted).MaxLines(3)
		if parseErr != nil {
			ui.Text(c, parseErr.Error()).FontSize(12).TextColor(pal.Danger).MaxLines(3)
		} else {
			m.configFieldError(c, fieldKey)
		}
	})
}
