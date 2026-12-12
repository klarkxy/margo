package tray

import (
	"fmt"
	"slices"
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
	if _, existingKey, exists := store.LookupPool(m.cfgForm.Pools, name); exists {
		name = existingKey
	}
	m.cfgForm.Pools[name] = store.PoolConfig{
		Strategy: strategy,
		Models:   members,
	}
	m.cfgForm.NewPoolName = ""
	m.cfgForm.NewPoolStrategy = store.PoolStrategyFailover
	m.cfgForm.NewPoolMember = ""
	m.cfgForm.NewPoolMembers = nil
	m.poolAddOpen = false
	m.stageConfigEdit()
	return true
}

func (m *Model) configModelPoolsSection(c *ui.Context, pal dohnaPalette) {
	poolNames := sortedPoolNames(m.cfgForm.Pools)
	currentDefault := strings.TrimSpace(m.cfgForm.Model)

	ui.Column(c).FillWidth().Padding(14, 16, 14, 16).Gap(10).Draw(func(p *ui.Painter, r ui.Rect) {
		drawChamferSurface(p, r, 12, pal.Surface, pal.Border, dohnaCyan, accentTop, 2.5, false, false, ui.Transparent)
	}).Children(func() {
		ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Wrap().Children(func() {
			ui.Text(c, m.Text("poolsSectionTitle")).FontSize(12.5).Bold().TextColor(pal.Text)
			ui.Spacer(c)
			btnVariant := variantSecondary
			if m.poolAddOpen {
				btnVariant = variantCyan
			}
			if dohnaButtonSmall(c, "+ "+m.Text("poolAddToggle"), btnVariant).Clicked() {
				m.poolAddOpen = !m.poolAddOpen
				if m.cfgForm.NewPoolStrategy == "" {
					m.cfgForm.NewPoolStrategy = store.PoolStrategyFailover
				}
			}
		})
		ui.Text(c, m.Text("poolsSectionHint")).FontSize(10.5).TextColor(pal.Muted).MaxLines(3)

		if store.IsPoolSyntax(currentDefault) {
			if name, ok := store.ParsePoolRef(currentDefault); ok {
				if pool, exactKey, found := store.LookupPool(m.cfgForm.Pools, name); found {
					banner := fmt.Sprintf(m.Text("poolActiveDefaultBanner"), "@"+exactKey, strings.Join(pool.Models, " -> "))
					ui.Text(c, banner).FontSize(11).Bold().TextColor(dohnaLime).MaxLines(2)
				}
			}
		}

		if len(poolNames) == 0 && !m.poolAddOpen {
			ui.Text(c, m.Text("poolsEmpty")).FontSize(11).TextColor(pal.Muted).MaxLines(2)
		}

		var deleteKey string
		for _, name := range poolNames {
			name := name
			pool := m.cfgForm.Pools[name]
			ref := "@" + name
			isDefault := strings.EqualFold(currentDefault, ref)
			accent := pal.Border
			if isDefault {
				accent = dohnaLime
			}
			ui.Column(c).FillWidth().Padding(10, 12, 10, 12).Gap(8).Draw(func(p *ui.Painter, r ui.Rect) {
				drawChamferSurface(p, r, 8, pal.CanvasDim, pal.Border, accent, accentLeft, 3, false, false, ui.Transparent)
			}).Children(func() {
				ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Wrap().Children(func() {
					dohnaCodePill(c, ref)
					if isDefault {
						ui.Text(c, m.Text("providerDefaultTag")).FontSize(10).Bold().TextColor(dohnaLime)
					}
					stratIdx := 0
					if pool.EffectiveStrategy() == store.PoolStrategyRoundRobin {
						stratIdx = 1
					}
					prevStrat := stratIdx
					dohnaSegmented(c, &stratIdx, []string{m.Text("poolStrategyFailover"), m.Text("poolStrategyRoundRobin")}, "pool-strat:"+name)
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
					if !isDefault && dohnaButtonSmall(c, m.Text("poolSetDefaultBtn"), variantSecondary).Clicked() {
						m.cfgForm.Model = ref
						m.stageConfigEdit()
					}
					if dohnaButtonSmall(c, m.Text("cfgDelete"), variantDanger).Clicked() {
						deleteKey = name
					}
				})

				moveFrom, moveTo := -1, -1
				removeMember := -1
				for idx, member := range pool.Models {
					idx, member := idx, member
					ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
						ui.Text(c, fmt.Sprintf("%d.", idx+1)).FontSize(11).Bold().TextColor(pal.Muted)
						ui.Text(c, member).FontSize(11.5).TextColor(pal.Text).Grow(1).MaxLines(1).Ellipsis("...")
						if idx > 0 && dohnaButtonStyled(c, m.Text("poolMoveUp"), variantSecondary, 7, 2, 10).Clicked() {
							moveFrom, moveTo = idx, idx-1
						}
						if idx+1 < len(pool.Models) && dohnaButtonStyled(c, m.Text("poolMoveDown"), variantSecondary, 7, 2, 10).Clicked() {
							moveFrom, moveTo = idx, idx+1
						}
						if len(pool.Models) > 1 && dohnaButtonStyled(c, m.Text("cfgDelete"), variantDanger, 7, 2, 10).Clicked() {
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
					if dohnaButtonStyled(c, "+ "+m.Text("poolAddMemberBtn"), variantSecondary, 8, 2.5, 10.5).Clicked() {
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
			ui.Column(c).FillWidth().Padding(10, 12, 10, 12).Gap(8).Background(pal.CanvasDim).Children(func() {
				ui.Row(c).FillWidth().Gap(8).AlignItems(ui.End).Wrap().Children(func() {
					if dohnaField(c, m.Text("poolNameLabel"), &m.cfgForm.NewPoolName, "daily").Changed() {
						m.cfgEditRev++
					}
					stratIdx := 0
					if m.cfgForm.NewPoolStrategy == store.PoolStrategyRoundRobin {
						stratIdx = 1
					}
					prevStrat := stratIdx
					ui.Column(c).Gap(4).Children(func() {
						ui.Text(c, m.Text("poolStrategyLabel")).FontSize(11).Bold().TextColor(pal.Muted)
						dohnaSegmented(c, &stratIdx, []string{m.Text("poolStrategyFailover"), m.Text("poolStrategyRoundRobin")}, "pool-strat-new")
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

				ui.Text(c, m.Text("poolMembersLabel")).FontSize(11).Bold().TextColor(pal.Muted)
				rmDraft := -1
				for idx, member := range m.cfgForm.NewPoolMembers {
					idx, member := idx, member
					ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
						ui.Text(c, fmt.Sprintf("%d. %s", idx+1, member)).FontSize(11.5).TextColor(pal.Text).Grow(1)
						if dohnaButtonStyled(c, m.Text("cfgDelete"), variantDanger, 7, 2, 10).Clicked() {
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
					if dohnaButtonSmall(c, m.Text("cancel"), variantSecondary).Clicked() {
						m.poolAddOpen = false
						m.cfgForm.NewPoolName = ""
						m.cfgForm.NewPoolMember = ""
						m.cfgForm.NewPoolMembers = nil
					}
					if dohnaButtonSmall(c, "+ "+m.Text("poolCreateBtn"), variantPrimary).Clicked() {
						m.saveNewPoolDraft()
					}
				})
			})
		}
	})
}

func (m *Model) configPeopleSection(c *ui.Context, pal dohnaPalette) {
	ui.Text(c, m.Text("cfgPeopleSec")).FontSize(11.5).Bold().TextColor(pal.Muted)
	rmP := -1
	for i, p := range m.cfgForm.People {
		i, p := i, p
		pickerKey := "person-edit:" + p.Login
		ui.Column(c).FillWidth().Gap(4).Children(func() {
			ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Wrap().Children(func() {
				dohnaCodePill(c, "@"+p.Login)
				ui.Text(c, p.Model).FontSize(11.5).Bold().TextColor(pal.Text).Grow(1).MaxLines(1).Ellipsis("...")
				if dohnaButtonStyled(c, m.Text("modelChange"), variantSecondary, 8, 2.5, 10.5).Clicked() {
					m.modelPickerOpen[pickerKey] = !m.modelPickerOpen[pickerKey]
				}
				if dohnaButtonSmall(c, m.Text("cfgDelete"), variantDanger).Clicked() {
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
	ui.Row(c).FillWidth().Gap(6).Wrap().Children(func() {
		if dohnaField(c, "", &m.cfgForm.NewPersonLogin, "@login").Changed() {
			m.cfgEditRev++
		}
		m.modelPicker(c, "person-new", orDefault(m.cfgForm.NewPersonModel, m.cfgForm.Model), true, func(next string) {
			m.cfgForm.NewPersonModel = next
		})
		if dohnaButtonSmall(c, "+ "+m.Text("cfgAddPerson"), variantMagenta).Clicked() && strings.TrimSpace(m.cfgForm.NewPersonLogin) != "" {
			pModel := strings.TrimSpace(m.cfgForm.NewPersonModel)
			if pModel == "" {
				pModel = strings.TrimSpace(m.cfgForm.Model)
			}
			m.cfgForm.People = append(m.cfgForm.People, store.PersonConfig{
				Login: strings.TrimPrefix(strings.TrimSpace(m.cfgForm.NewPersonLogin), "@"),
				Model: pModel,
			})
			m.cfgForm.NewPersonLogin = ""
			m.cfgForm.NewPersonModel = ""
			m.stageConfigEdit()
		}
	})
}

func (m *Model) effortChoiceLabels() []string {
	return []string{m.Text("effortFollowDefault"), "low", "medium", "high"}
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

func (m *Model) configRoutesSection(c *ui.Context, pal dohnaPalette) {
	ui.Column(c).
		FillWidth().
		Padding(14, 16, 14, 16).
		Gap(10).
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawChamferSurface(p, r, 10, pal.Surface, pal.Border, dohnaCyan, accentTop, 2.5, false, false, ui.Transparent)
		}).
		Children(func() {
			ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Wrap().Children(func() {
				ui.Text(c, m.Text("routesSectionTitle")).FontSize(12).Bold().TextColor(pal.Text)
				ui.Spacer(c)
				addVariant := variantSecondary
				if m.routeAddOpen {
					addVariant = variantCyan
				}
				if dohnaButtonSmall(c, "+ "+m.Text("routeAddToggle"), addVariant).Clicked() {
					m.routeAddOpen = !m.routeAddOpen
				}
			})
			ui.Text(c, m.Text("routesSectionHint")).FontSize(10.5).TextColor(pal.Muted).MaxLines(3)

			if len(m.cfgForm.Routes) == 0 && !m.routeAddOpen {
				ui.Text(c, m.Text("routesEmpty")).FontSize(11).TextColor(pal.Muted)
			}

			moveFrom, moveTo := -1, -1
			removeIdx := -1
			for i := range m.cfgForm.Routes {
				idx := i
				route := &m.cfgForm.Routes[idx]
				editKey := fmt.Sprintf("route-edit:%d", idx)
				editing := m.routeEditing[editKey]

				ui.Column(c).FillWidth().Padding(10, 12, 10, 12).Gap(7).Background(pal.CanvasDim).Children(func() {
					title := strings.TrimSpace(route.Name)
					if title == "" {
						title = fmt.Sprintf("routes[%d]", idx)
					}
					ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Wrap().Children(func() {
						dohnaCodePill(c, fmt.Sprintf("#%d %s", idx+1, title))
						ui.Spacer(c)
						if idx > 0 && dohnaButtonStyled(c, m.Text("poolMoveUp"), variantSecondary, 7, 2, 10).Clicked() {
							moveFrom, moveTo = idx, idx-1
						}
						if idx+1 < len(m.cfgForm.Routes) && dohnaButtonStyled(c, m.Text("poolMoveDown"), variantSecondary, 7, 2, 10).Clicked() {
							moveFrom, moveTo = idx, idx+1
						}
						editLabel := m.Text("routeEditBtn")
						if editing {
							editLabel = m.Text("routeDoneBtn")
						}
						if dohnaButtonStyled(c, editLabel, variantSecondary, 8, 2.5, 10.5).Clicked() {
							if m.routeEditing == nil {
								m.routeEditing = map[string]bool{}
							}
							if editing {
								delete(m.routeEditing, editKey)
								m.stageConfigEdit()
							} else {
								m.routeEditing[editKey] = true
							}
						}
						if dohnaButtonStyled(c, m.Text("cfgDelete"), variantDanger, 8, 2.5, 10.5).Clicked() {
							removeIdx = idx
						}
					})

					reposSummary := strings.Join(route.Repos, ", ")
					if reposSummary == "" {
						reposSummary = m.Text("routeAllRepos")
					}
					authorsSummary := strings.Join(route.Authors, ", ")
					if authorsSummary == "" {
						authorsSummary = m.Text("routeAllAuthors")
					}
					var overrides []string
					if route.Model != "" {
						overrides = append(overrides, "model="+route.Model)
					}
					if route.Intensity != "" {
						overrides = append(overrides, "intensity="+route.Intensity)
					}
					if route.Effort != "" {
						overrides = append(overrides, "effort="+route.Effort)
					}
					summaryLine := fmt.Sprintf("repos: %s | authors: %s", reposSummary, authorsSummary)
					if len(overrides) > 0 {
						summaryLine += " -> " + strings.Join(overrides, ", ")
					}
					ui.Text(c, summaryLine).FontSize(11).TextColor(pal.Text).MaxLines(3)

					if editing {
						reposCSV := strings.Join(route.Repos, ", ")
						authorsCSV := strings.Join(route.Authors, ", ")
						if dohnaField(c, m.Text("routeNameLabel"), &route.Name, "feicraft-ext").Changed() {
							m.cfgEditRev++
						}
						if dohnaField(c, m.Text("routeReposLabel"), &reposCSV, "Fei-Craft/*, !Fei-Craft/legacy-*").Changed() {
							route.Repos = splitCSV(reposCSV)
							m.cfgEditRev++
						}
						if dohnaField(c, m.Text("routeAuthorsLabel"), &authorsCSV, "CONTRIBUTOR, @*bot*").Changed() {
							route.Authors = splitCSV(authorsCSV)
							m.cfgEditRev++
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
				ui.Column(c).FillWidth().Padding(10, 12, 10, 12).Gap(8).Background(pal.CanvasDim).Children(func() {
					if dohnaField(c, m.Text("routeNameLabel"), &m.cfgForm.NewRouteName, "feicraft-ext").Changed() {
						m.cfgEditRev++
					}
					if dohnaField(c, m.Text("routeReposLabel"), &m.cfgForm.NewRouteRepos, "Fei-Craft/*, !Fei-Craft/legacy-*").Changed() {
						m.cfgEditRev++
					}
					if dohnaField(c, m.Text("routeAuthorsLabel"), &m.cfgForm.NewRouteAuthors, "CONTRIBUTOR, @*bot*").Changed() {
						m.cfgEditRev++
					}
					m.routeRoleQuickChips(c, &m.cfgForm.NewRouteAuthors, func(next string) {
						m.cfgForm.NewRouteAuthors = next
						m.cfgEditRev++
					})
					m.routeOverridesEditor(c, pal, "route-new", &m.cfgForm.NewRouteModel, &m.cfgForm.NewRouteIntensity, &m.cfgForm.NewRouteEffort, false)
					ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
						ui.Spacer(c)
						if dohnaButtonSmall(c, m.Text("cancel"), variantSecondary).Clicked() {
							m.routeAddOpen = false
							m.cfgForm.NewRouteName = ""
							m.cfgForm.NewRouteRepos = ""
							m.cfgForm.NewRouteAuthors = ""
							m.cfgForm.NewRouteModel = ""
							m.cfgForm.NewRouteIntensity = ""
							m.cfgForm.NewRouteEffort = ""
						}
						if dohnaButtonSmall(c, "+ "+m.Text("routeCreateBtn"), variantPrimary).Clicked() {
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
			variant := variantSecondary
			if active {
				variant = variantCyan
			}
			if dohnaButtonStyled(c, lbl, variant, 7, 2, 10).Clicked() {
				next := toggleCSVRole(*authorsCSV, role)
				*authorsCSV = next
				onChange(next)
			}
		}
	})
}

func (m *Model) routeOverridesEditor(c *ui.Context, pal dohnaPalette, keyPrefix string, modelVal, intensityVal, effortVal *string, stagesChanges bool) {
	ui.Column(c).FillWidth().Gap(6).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Wrap().Gap(6).Children(func() {
			ui.Text(c, m.Text("routeModelLabel")).FontSize(11).Bold().TextColor(pal.Muted)
			current := strings.TrimSpace(*modelVal)
			if dohnaButtonStyled(c, m.Text("followDefault"), map[bool]dohnaVariant{true: variantCyan, false: variantSecondary}[current == ""], 8, 2.5, 10.5).Clicked() && current != "" {
				*modelVal = ""
				if stagesChanges {
					m.stageConfigEdit()
				}
			}
			pickerKey := keyPrefix + ":model"
			if dohnaButtonStyled(c, m.Text("modelChange"), variantSecondary, 8, 2.5, 10.5).Clicked() {
				m.modelPickerOpen[pickerKey] = !m.modelPickerOpen[pickerKey]
			}
			if current != "" {
				ui.Text(c, current).FontSize(10.5).Bold().TextColor(pal.Text)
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
			ui.Text(c, m.Text("routeIntensityLabel")).FontSize(11).Bold().TextColor(pal.Muted)
			dohnaSegmented(c, &intIdx, m.intensityChoiceLabels(), keyPrefix+":intensity")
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
			ui.Text(c, m.Text("routeEffortLabel")).FontSize(11).Bold().TextColor(pal.Muted)
			dohnaSegmented(c, &effIdx, m.effortChoiceLabels(), keyPrefix+":effort")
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

func (m *Model) configPerModelProtocolSection(c *ui.Context, pal dohnaPalette, providerName, modelID string) {
	modelID = strings.TrimSpace(modelID)
	if providerName == "" || modelID == "" {
		return
	}
	fullSelection := llm.FormatModelSelection(providerName, modelID)
	currentOverride := m.getModelProtocolOverride(fullSelection, modelID)
	protoIdx := indexOfStr(modelProtocolChoices, currentOverride)
	prevProto := protoIdx
	ui.Column(c).FillWidth().Gap(4).Children(func() {
		ui.Text(c, fmt.Sprintf(m.Text("modelProtocolOverride"), modelID)).FontSize(11).Bold().TextColor(pal.Muted)
		dohnaSegmented(c, &protoIdx, []string{m.Text("protocolInheritProvider"), "openai-responses", "openai-chat", "anthropic"}, "model-proto-override:"+fullSelection)
	})
	if protoIdx != prevProto {
		m.setModelProtocolOverride(fullSelection, modelID, modelProtocolChoices[protoIdx])
	}
}
