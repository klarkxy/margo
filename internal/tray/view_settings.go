package tray

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/store"
)

func (m *Model) settingsPage(c *ui.Context) {
	pal := pal(c)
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

	sub := m.ConfigSubPage()
	preview := sub == ConfigSubReview || sub == ConfigSubPolling
	width, _ := c.Size()
	wide := preview && width >= settingsPreviewWideBreakpoint
	nav, hasNav := m.modelSettingsSectionNav()
	// The directory layout depends only on the window width, so switching
	// between settings subpages keeps the rail and its focused tab in place.
	// Width only decides whether an open preview sits beside the editor or
	// directly above it. The preview is always opt-in from the page header.
	verticalNav := hasNav && width >= subNavRailBreakpoint
	openPreview := ready && preview && m.prPreview.open
	sideBySide := openPreview && wide
	maxWidth := float32(960)
	if sideBySide {
		maxWidth = 1370
	}
	renderHeader := func() {
		if preview {
			m.settingsPreviewHeader(c, sub, ready, openPreview)
		}
	}
	body := func() {
		scroll := ui.Scroll(c).Key(fmt.Sprintf("settings:%d:%d", sub, m.modelTab)).Grow(1).MinHeight(0).Background(pal.Canvas)
		if verticalNav {
			scroll.FillWidth()
		} else {
			scroll.Fill()
		}
		scroll.Children(func() {
			pad := float32(24)
			if width < compactWidth {
				pad = 14
			}
			ui.Column(c).Key("page:settings").FillWidth().MaxWidth(maxWidth).Padding(16, pad, 24, pad).Gap(16).Transition(uiPanelTransition).Children(func() {

				if !ready || freshness.err != nil {
					m.renderConfigLoadState(c, freshness, path, ready)
				}
				if !ready {
					return
				}
				editor := func() {
					body := ui.Column(c).Key("settings:body").Gap(16).IgnoreInput(!canSave).AccessDisabled(!canSave)
					if sideBySide {
						body.Grow(1).MinWidth(0)
					} else {
						body.FillWidth()
					}
					body.Children(func() {
						switch sub {
						case ConfigSubReview:
							ui.Text(c, m.Text("settingsReviewIntro")).FontSize(layoutBodySize).TextColor(pal.TextMuted).FillWidth()
							m.configSubReview(c)
						case ConfigSubPolling:
							ui.Text(c, m.Text("settingsPollingIntro")).FontSize(layoutBodySize).TextColor(pal.TextMuted).FillWidth()
							m.configSubPolling(c, status.Watch.Hour, status.Watch.HourLimit, status.Watch.Day, status.Watch.DayLimit)
						case ConfigSubPublish:
							m.configSubPublish(c, cfgSnap)
						case ConfigSubUI:
							m.configSubUI(c, path, status, online, offlineLabel)
						default:
							switch m.modelTab {
							case modelsPools:
								m.ensureProviderStatuses()
								if notice := m.invalidModelSelectionNotice(); notice != "" {
									ui.Text(c, notice).FontSize(12).Bold().TextColor(pal.Danger).MaxLines(3)
								}
								m.configModelPoolsSection(c, pal)
							case modelsDefault:
								m.configModelDefaultOverview(c, pal)
							default:
								m.configSubModel(c)
							}
						}
					})
				}
				switch {
				case sideBySide:
					ui.Row(c).FillWidth().Gap(16).AlignItems(ui.Start).Children(func() {
						editor()
						ui.Column(c).Width(364).Shrink(0).Children(func() { m.prPreviewPanel(c) })
					})
				case openPreview:
					m.prPreviewPanel(c)
					editor()
				default:
					editor()
				}
			})
		})
	}
	if verticalNav {
		ui.Row(c).FillWidth().Grow(1).MinHeight(0).Children(func() {
			m.sectionNavVertical(c, nav)
			ui.Column(c).Key("settings:main").Grow(1).MinWidth(0).FillHeight().MinHeight(0).Children(func() {
				renderHeader()
				body()
				m.configActionBarSlot(c, ready, m.cfgDirty, canSave, savedMsg)
			})
		})
		return
	}
	if hasNav {
		m.sectionNavHorizontal(c, nav)
	}
	renderHeader()
	body()
	m.configActionBarSlot(c, ready, m.cfgDirty, canSave, savedMsg)
}

func watchAuthorsCustomized(authors string) bool {
	cur := normalizeCSVRoles(authors)
	def := normalizeCSVRoles(strings.Join(store.DefaultWatchAuthors(), ", "))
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

const defaultModelDisclosure = "model-default:choose"

func (m *Model) openDefaultModelChooser() {
	m.setModelSection(modelsDefault)
	m.SetExpanded(defaultModelDisclosure, true)
}

func (m *Model) configModelDefaultOverview(c *ui.Context, pal palette) {
	m.ensureProviderStatuses()
	statuses, statusErr := m.providerStateSnapshot()
	providers := m.orderedProviderNames()
	selection := strings.TrimSpace(m.cfgForm.Model)
	poolNames := sortedPoolNames(m.cfgForm.Pools)
	_, modelID, isPool := splitSelectionWithPools(m.cfgForm.Providers, m.cfgForm.Pools, statuses, m.cfgBase.AllowLocalMagpie, selection)
	ui.Column(c).FillWidth().Padding(14, 16, 14, 16).Gap(10).Draw(func(p *ui.Painter, r ui.Rect) {
		drawPanel(p, r, pal.Surface, pal.Border)
	}).Children(func() {
		ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Wrap().Children(func() {
			ui.Text(c, m.Text("defaultModelSec")).FontSize(13.5).Bold().TextColor(pal.Text)
			if m.cfgForm.Model != m.cfgBase.Model {
				uiBadge(c, m.Text("cfgPendingConfigTag"), toneWarning)
			}
		})
		if selection == "" {
			ui.Text(c, m.Text("modelDefaultUnset")).FontSize(12).TextColor(pal.TextMuted)
		} else {
			label := selection
			if name, ok := store.ParsePoolRef(selection); ok {
				if _, exact, found := store.LookupPool(m.cfgForm.Pools, name); found {
					label = "@" + exact
				}
			}
			ui.Text(c, label).FontSize(15).Bold().TextColor(pal.Text).MaxLines(2)
		}
		if statusErr != nil {
			ui.Text(c, m.friendlyStatusError(statusErr)).FontSize(12).TextColor(pal.Danger).MaxLines(3)
		}
		if len(providers) == 0 && len(poolNames) == 0 && !m.providerStatusReady() && statusErr == nil {
			ui.Text(c, m.Text("modelLoading")).FontSize(12).TextColor(pal.TextMuted)
			return
		}
		if len(providers) == 0 && len(poolNames) == 0 {
			ui.Text(c, m.Text("defaultModelEmptyGuide")).FontSize(12).TextColor(pal.TextMuted).MaxLines(3)
			if uiButtonSmall(c, m.Text("modelConnectAction"), btnPrimary).AlignSelf(ui.Start).Clicked() {
				m.setModelSection(modelsProviders)
			}
			if uiButtonSmall(c, m.Text("noticeRepairRoutes"), btnSecondary).AlignSelf(ui.Start).Clicked() {
				m.jumpToConfigField("routes")
			}
			return
		}
		open := m.IsExpanded(defaultModelDisclosure)
		if uiDisclosure(c, m.Text("modelChangeDefault"), open).Key(defaultModelDisclosure).AlignSelf(ui.Start).FocusRing(true).Clicked() {
			open = !open
			m.SetExpanded(defaultModelDisclosure, open)
			if !open {
				m.invalidateModelEditors()
			}
		}
		if !open && selection != "" && !validModelOrPoolSelectionLocal(m.cfgForm.Providers, m.cfgForm.Pools, statuses, m.cfgBase.AllowLocalMagpie, selection) {
			ui.Text(c, m.Text("modelDefaultInvalid")).FontSize(12).Bold().TextColor(pal.Danger)
		}
		if open {
			pick := func(next string) {
				m.cfgForm.Model = next
				m.stageConfigEdit()
				m.SetExpanded(defaultModelDisclosure, false)
				m.invalidateModelEditors()
			}
			m.renderInvalidModelSelection(c, pal, selection, statuses)
			if len(poolNames) > 0 {
				ui.Row(c).FillWidth().Gap(6).Wrap().AlignItems(ui.Center).Children(func() {
					ui.Text(c, m.Text("poolsSectionTitle")).FontSize(12).Bold().TextColor(pal.TextMuted)
					for _, name := range poolNames {
						ref := "@" + name
						if uiButtonChoice(c, ref, strings.EqualFold(selection, ref)).Key(ref).Clicked() {
							pick(ref)
						}
					}
				})
			}
			if len(providers) > 0 {
				m.modelSelectionEditor(c, pal, modelsDefaultEditorTarget, "", selection, true, pick)
			}
		}
		if !isPool && modelID != "" {
			key, _ := m.getModelConcurrencyInput(selection, modelID)
			diagnosticsKey := "default-model:diagnostics"
			diagnostics := m.IsExpanded(diagnosticsKey) || (key != "" && m.focusConfigKey == "models."+key+".max_concurrency")
			if uiDisclosure(c, m.Text("modelDiagnostics"), diagnostics).Key(diagnosticsKey).AlignSelf(ui.Start).FocusRing(true).Clicked() {
				diagnostics = !diagnostics
			}
			m.SetExpanded(diagnosticsKey, diagnostics)
			if diagnostics {
				m.configPerModelConcurrencySection(c, pal, selection, modelID)
			}
		}
		ui.Row(c).FillWidth().Gap(8).Wrap().Children(func() {
			if uiButtonSmall(c, m.Text("modelPoolManage"), btnSecondary).Clicked() {
				m.setModelSection(modelsPools)
			}
			if uiButtonSmall(c, m.Text("noticeRepairRoutes"), btnSecondary).Clicked() {
				m.jumpToConfigField("routes")
			}
		})
	})
}

func (m *Model) configSubModel(c *ui.Context) {
	pal := pal(c)
	m.ensureProviderStatuses()
	lastAdded, savedKeys := m.consumeProviderUIUpdates()
	if lastAdded != "" {
		m.selectedProvider = lastAdded
		m.closeProviderAdd()
	}
	for _, name := range savedKeys {
		delete(m.providerKeyInputs, name)
		delete(m.providerKeyEditing, name)
		m.providerKeyGeneration++
	}
	statuses, statusErr := m.providerStateSnapshot()
	// Keep magpie first when present so it acts as the default gateway.
	orderedProviders := m.orderedProviderNames()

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
		} else if selectedName == "" && !m.providerStatusReady() && statusErr == nil {
			ui.Text(c, m.Text("modelLoading")).FontSize(12).TextColor(pal.TextMuted)
		} else if selectedName == "" {
			m.configModelEmptyCard(c, pal)
		} else {
			m.configModelProviderDetail(c, pal, selectedName, activeDefaultProvider, defaultModelID, selection)
		}
		if err := m.ActionError(); err != nil {
			ui.Text(c, firstLine(err.Error())).FontSize(12).TextColor(pal.Danger).MaxLines(3)
		}
	}

	adding := m.providerAdding()
	ui.Column(c).FillWidth().Gap(14).IgnoreInput(adding).AccessDisabled(adding).Children(func() {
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
			if uiButtonSmall(c, m.Text(key), btnSecondary).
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

func (m *Model) configModelProviderSidebar(c *ui.Context, pal palette, orderedProviders []string, selectedName, defaultProvider string, statusErr error, compact bool) {
	sidebar := ui.Column(c).Key("provider-pane").Padding(12, 12, 12, 12).Gap(10).Draw(func(p *ui.Painter, r ui.Rect) {
		drawPanel(p, r, pal.Surface, pal.Border)
	})
	if compact {
		sidebar.FillWidth()
	} else {
		sidebar.Width(220)
	}
	sidebar.Children(func() {
		ui.Text(c, m.Text("cfgProvSec")).FontSize(12).Bold().TextColor(pal.TextMuted)
		if statusErr != nil {
			ui.Text(c, m.friendlyStatusError(statusErr)).FontSize(12).TextColor(pal.Danger).MaxLines(3)
		}
		if len(orderedProviders) == 0 {
			ui.Text(c, m.Text("modelNoProviders")).FontSize(12).TextColor(pal.TextMuted).MaxLines(2)
		}
		for _, name := range orderedProviders {
			name := name
			isSelected := !m.customProvOpen && name == selectedName
			isDefault := name == defaultProvider
			status, _ := m.providerStatus(name)
			provCfg, _ := m.providerConfigFor(name)
			dotColor := pal.TextMuted
			switch status.KeySource {
			case "keyring", "magpie":
				dotColor = pal.Success
			case "env":
				dotColor = pal.Info
			case "none":
				if status.APIKeyEnv != "" && !status.EnvSet {
					dotColor = pal.Danger
				}
			}
			row := ui.ButtonBase(c).Key(name).Role(ui.RoleButton).Label(name).FillWidth().Padding(8, 10, 8, 10).Cursor(ui.CursorPointer).FocusRing(true)
			row.Draw(func(p *ui.Painter, r ui.Rect) {
				drawListRow(p, r, pal, row.Hovered(), isSelected)
			}).Children(func() {
				ui.Column(c).Grow(1).Shrink(1).MinWidth(0).Gap(3).Children(func() {
					ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
						uiStatusDot(c, dotColor, false)
						ui.Text(c, name).FontSize(12).Bold().TextColor(pal.Text).
							Grow(1).Shrink(1).MinWidth(0).MaxLines(1).Ellipsis("...")
						if isDefault {
							uiBadge(c, m.Text("providerDefaultTag"), toneAccent)
						}
					})
					sub := m.providerProtocolLabel(provCfg.Protocol)
					if status.KeySource == "magpie" {
						sub = m.Text("providerKeyMagpie")
					}
					ui.Text(c, sub).FontSize(12).TextColor(pal.TextMuted).MaxLines(1).Ellipsis("...")
				})
			})
			if row.Clicked() {
				if m.customProvOpen || m.selectedProvider != name {
					m.closeProviderAdd()
				}
				m.selectedProvider = name
				m.ensureProviderModels(name, false)
			}
		}

		ui.Column(c).FillWidth().Gap(6).Padding(6, 0, 0, 0).Children(func() {
			ui.Text(c, m.Text("providerAddMainstream")).FontSize(12).Bold().TextColor(pal.TextMuted)
			ui.Row(c).FillWidth().Wrap().Gap(6).Children(func() {
				for i, tpl := range providerTemplates {
					tpl := tpl
					if tpl.Name == store.LocalMagpieProviderName && containsString(orderedProviders, store.LocalMagpieProviderName) {
						continue
					}
					if uiButtonChoice(c, "+ "+providerTemplateLabels[i], m.customProvOpen && m.providerAddTemplate == tpl.Name).Clicked() {
						m.toggleProviderTemplate(tpl)
					}
				}
				if uiButtonChoice(c, "+ "+m.Text("customProvider"), m.customProvOpen && m.providerAddTemplate == "").Clicked() {
					m.toggleProviderTemplate(store.ProviderConfig{})
				}
			})
		})
	})
}

func (m *Model) configModelEmptyCard(c *ui.Context, pal palette) {
	ui.Column(c).FillWidth().Padding(18, 20, 18, 20).Gap(10).Draw(func(p *ui.Painter, r ui.Rect) {
		drawPanel(p, r, pal.Surface, pal.Border)
	}).Children(func() {
		ui.Text(c, m.Text("defaultModelSec")).FontSize(13.5).Bold().TextColor(pal.Text)
		ui.Text(c, m.Text("providerEmptyGuide")).FontSize(12).TextColor(pal.TextMuted).MaxLines(3)
	})
}

func (m *Model) configModelAddForm(c *ui.Context, pal palette) {
	ui.Column(c).FillWidth().Padding(14, 16, 14, 16).Gap(10).Draw(func(p *ui.Painter, r ui.Rect) {
		drawPanel(p, r, pal.Surface, pal.Border)
	}).Children(func() {
		f := &m.cfgForm
		custom := m.providerAddTemplate == ""
		ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Wrap().Children(func() {
			ui.Text(c, m.Text("cfgAddProv")).FontSize(13.5).Bold().TextColor(pal.Text)
			if !custom {
				uiCodeChip(c, f.NewProvName)
			}
			ui.Spacer(c)
			if uiDisclosure(c, m.Text("advancedToggle"), m.providerAddAdvanced).Clicked() {
				m.providerAddAdvanced = !m.providerAddAdvanced
			}
		})
		if custom || m.providerAddAdvanced {
			if uiField(c, m.Text("providerName"), &f.NewProvName, "openai").Changed() {
				m.editProviderTarget()
			}
			m.renderProviderAddError(c, "provider.add.name")
			if uiField(c, "Base URL", &f.NewProvURL, "https://api.openai.com/v1").Changed() {
				// Environment credentials belong to the original endpoint only.
				f.NewProvKeyEnv = ""
				m.providerAddTemplate = ""
				m.editProviderTarget()
			}
			m.renderProviderAddError(c, "provider.add.url")
			protocols := []string{"", llm.ProtocolOpenAIResponses, llm.ProtocolOpenAIChat, llm.ProtocolAnthropic}
			idx := indexOfStr(protocols, f.NewProvProto)
			prev := idx
			ui.Text(c, m.Text("providerProtocol")).FontSize(12).Bold().TextColor(pal.TextMuted)
			uiSegmented(c, &idx, []string{m.Text("protocolAuto"), "openai-responses", "openai-chat", "anthropic"}, "provider-protocol-add")
			if idx != prev {
				f.NewProvProto = protocols[idx]
				m.editProviderTarget()
			}
		} else {
			ui.Text(c, f.NewProvURL).FontSize(13).TextColor(pal.Text)
			m.renderProviderAddError(c, "provider.add.name")
			m.renderProviderAddError(c, "provider.add.url")
		}
		if m.providerAddAdvanced && uiField(c, m.Text("providerKeyEnvName"), &f.NewProvKeyEnv, "OPENAI_API_KEY").Changed() {
			m.editProviderTarget()
		}
		// Only the daemon can report credential availability, after the provider is saved.
		local := useLocalMagpie(f.NewProvName, m.providerAddKey, f.NewProvKeyEnv)
		if local {
			ui.Text(c, m.Text("providerTryMagpie")).FontSize(12).TextColor(pal.TextMuted)
		} else if f.NewProvKeyEnv != "" {
			ui.Text(c, fmt.Sprintf(m.Text("providerTryEnv"), f.NewProvKeyEnv)).FontSize(12).TextColor(pal.TextMuted)
		}
		if !local && f.NewProvKeyEnv == "" {
			ui.Text(c, m.Text("providerSavedWithoutKeyHint")).FontSize(12).TextColor(pal.TextMuted).MaxLines(2)
		}
		if !local || m.providerAddAdvanced || m.providerAddKey != "" {
			ui.Column(c).Key(fmt.Sprintf("provider-add-key:%d", m.providerKeyGeneration)).FillWidth().Children(func() {
				key := m.providerAddKey
				if uiField(c, m.Text("providerAPIKey"), &key, "sk-...").Password().Changed() {
					m.providerAddKey = key
				}
			})
		}
		m.renderProviderAddError(c, "provider.add")
		if m.cfgDirty {
			ui.Text(c, m.Text("cfgProviderApplyFirst")).FontSize(12).TextColor(pal.TextMuted).MaxLines(2)
		}
		ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Spacer(c)
			if uiButtonSmall(c, m.Text("cancel"), btnSecondary).Clicked() {
				m.closeProviderAdd()
			}
			if uiButtonSmall(c, m.Text("cfgAddApplyProvider"), btnPrimary).Disabled(m.cfgDirty || m.configSaveInFlight() || m.providerAdding()).Clicked() {
				m.addProviderWithOptionalKey()
			}
		})
	})
}

func (m *Model) configModelProviderDetail(c *ui.Context, pal palette, selectedName string, defaultProvider, defaultModelID, selection string) {
	status, _ := m.providerStatus(selectedName)
	provIdx := m.providerIndexByName(selectedName)
	provCfg, _ := m.providerConfigFor(selectedName)
	isDefaultProvider := selectedName == defaultProvider
	if m.providerDetailTarget != provCfg {
		if m.providerDetailTarget.Name != selectedName {
			m.providerDetailAdvanced = false
			m.invalidateModelEditors()
		}
		m.clearProviderSecrets()
		m.providerDetailTarget = provCfg
	}
	urlFieldKey := "provider.url." + selectedName
	clearURLFocus := func() {
		if m.focusConfigKey == urlFieldKey {
			m.focusConfigKey = ""
		}
	}

	ui.Column(c).FillWidth().Padding(14, 16, 14, 16).Gap(12).Draw(func(p *ui.Painter, r ui.Rect) {
		drawPanel(p, r, pal.Surface, pal.Border)
	}).Children(func() {
		// Provider Header
		deleted := false
		ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Wrap().Children(func() {
			uiCodeChip(c, selectedName)
			keyLine, keyColor, _ := m.providerKeyStatusLines(status, pal)
			if status.KeySource == "none" && status.APIKeyEnv == "" {
				keyColor = pal.TextMuted
			}
			ui.Text(c, keyLine).FontSize(12).Bold().TextColor(keyColor)
			ui.Spacer(c)
			if provIdx >= 0 && uiButtonSmall(c, m.Text("cfgDelete"), btnDanger).Clicked() {
				m.removeProvider(provIdx)
				deleted = true
				return
			}
		})
		if deleted {
			return
		}

		// Step 1: Gateway & API Key. Ready connections stay folded to one
		// summary line; a missing credential, key failure or pending target
		// opens the editor automatically.
		failure := m.providerKeyFailure(selectedName)
		keyUsable := status.KeySource == "keyring" || status.KeySource == "env"
		statusReady := m.providerStatusReady()
		connectionReady := status.KeySource == "keyring" || status.KeySource == "env" || status.KeySource == "magpie"
		targetApplied := provIdx < 0 || m.providerTargetApplied(provCfg)
		connectionError := (statusReady && !connectionReady) || failure != "" || status.KeyStoreError != "" || !targetApplied ||
			m.providerKeyEditing[selectedName] || (status.KeySource == "none" && status.APIKeyEnv != "" && !status.EnvSet) ||
			m.hasConfigFieldError(urlFieldKey)
		connectionExpanded := connectionError || m.providerDetailAdvanced
		ui.Column(c).FillWidth().Padding(10, 12, 10, 12).Gap(8).Background(pal.SurfaceMuted).Radius(6).Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Children(func() {
				ui.Text(c, m.Text("providerStepGateway")).FontSize(12).Bold().TextColor(pal.TextMuted)
				ui.Spacer(c)
				// Errors own the expanded state; only a ready connection exposes
				// the collapse toggle, so clicking it can never wedge it open.
				if !connectionError && uiDisclosure(c, m.Text("advancedToggle"), connectionExpanded).Clicked() {
					m.providerDetailAdvanced = !m.providerDetailAdvanced
				}
			})
			if !connectionExpanded {
				clearURLFocus()
				baseURL := strings.TrimSpace(provCfg.BaseURL)
				if baseURL == "" {
					baseURL = strings.TrimSpace(status.BaseURL)
				}
				if baseURL != "" {
					ui.Text(c, baseURL).FontSize(13).TextColor(pal.Text).MaxLines(1).Ellipsis("...")
				}
				return
			}
			if provIdx >= 0 {
				urlPlaceholder := "https://api.openai.com/v1"
				if selectedName == store.LocalMagpieProviderName {
					urlPlaceholder = orDefault(status.BaseURL, "http://127.0.0.1:3425")
				}
				p := &m.cfgForm.Providers[provIdx]
				// Stored keys are scoped by provider name, not by URL. Never
				// silently reuse one at a new destination or delete it on edit.
				if !m.providerAddressEditable(selectedName) {
					clearURLFocus()
					ui.Text(c, p.BaseURL).FontSize(13).TextColor(pal.Text)
					if status.KeySource == "keyring" {
						ui.Text(c, m.Text("providerClearBeforeURL")).FontSize(12).TextColor(pal.TextMuted)
					}
				} else if m.cfgField(c, urlFieldKey, "Base URL", &p.BaseURL, urlPlaceholder, nil).Changed() {
					if p.APIKeyEnv != "" {
						p.APIKeyEnv = ""
						// Reverting just the URL does not restore the removed reference.
						if entry := m.cfgActiveFields[urlFieldKey]; entry != nil {
							entry.dirtyBefore = true
						}
					}
					m.clearProviderSecrets()
				}
				m.configFieldError(c, urlFieldKey)
				if m.cfgField(c, "provider.env."+selectedName, m.Text("providerKeyEnvName"), &p.APIKeyEnv, "OPENAI_API_KEY", nil).Changed() {
					m.clearProviderSecrets()
				}
			} else {
				clearURLFocus()
				baseURL := status.BaseURL
				if strings.TrimSpace(baseURL) == "" {
					baseURL = "http://127.0.0.1:3425/v1"
				}
				ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
					ui.Text(c, "Base URL").FontSize(12).Bold().TextColor(pal.TextMuted)
					ui.Text(c, baseURL).FontSize(12).TextColor(pal.Text)
				})
			}

			if provIdx >= 0 && (status.KeySource != "magpie" || failure != "") {
				if !targetApplied {
					ui.Text(c, m.Text("providerApplyTarget")).FontSize(12).TextColor(pal.TextMuted)
				} else if keyUsable && !m.providerKeyEditing[selectedName] && failure == "" {
					ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
						if status.KeySource == "keyring" {
							ui.Text(c, m.Text("providerAPIKey")).FontSize(12).Bold().TextColor(pal.TextMuted)
							ui.Text(c, "••••••••").FontSize(12).TextColor(pal.Success)
						}
						ui.Spacer(c)
						if uiButtonSmall(c, m.Text("providerChangeKey"), btnSecondary).Clicked() {
							m.providerKeyEditing[selectedName] = true
						}
						if status.KeySource == "keyring" && uiButtonSmall(c, m.Text("providerClearKey"), btnDanger).Clicked() {
							m.deleteProviderKey(selectedName)
						}
					})
				} else {
					keyValue := m.providerKeyInputs[selectedName]
					ui.Row(c).Key(fmt.Sprintf("provider-key:%d", m.providerKeyGeneration)).FillWidth().Gap(6).AlignItems(ui.End).Wrap().Children(func() {
						field := uiField(c, m.Text("providerAPIKey"), &keyValue, "sk-...").Password()
						if field.Changed() {
							m.providerKeyInputs[selectedName] = keyValue
						}
						if uiButtonSmall(c, m.Text("save"), btnPrimary).Disabled(strings.TrimSpace(keyValue) == "").Clicked() {
							m.saveProviderKey(selectedName, keyValue)
						}
						if keyUsable && uiButtonSmall(c, m.Text("cancel"), btnSecondary).Clicked() {
							m.clearProviderSecrets()
							m.recordProviderKeyFailure(selectedName, "")
						}
					})
					ui.Text(c, m.Text("cfgKeyAppliesImmediately")).FontSize(12).TextColor(pal.TextMuted)
				}
				if failure != "" {
					ui.Text(c, m.Text(failure)).FontSize(12).TextColor(pal.Danger).MaxLines(2)
				}
				if status.KeyStoreError != "" {
					ui.Text(c, status.KeyStoreError).FontSize(12).TextColor(pal.Danger).MaxLines(2)
				}
			}
		})

		if connectionReady && targetApplied && failure == "" && status.KeyStoreError == "" {
			ui.Text(c, m.Text("providerAwaitingTest")).FontSize(12).TextColor(pal.TextMuted)
		}
		action := "modelChangeDefault"
		if selection == "" {
			action = "providerChooseDefault"
		}
		ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Wrap().Children(func() {
			ui.Text(c, m.Text("defaultModelSec")).FontSize(12).Bold().TextColor(pal.TextMuted)
			ui.Text(c, orDefault(selection, m.Text("modelDefaultUnset"))).FontSize(13).TextColor(pal.Text).MaxLines(2)
			if uiButtonSmall(c, m.Text(action), btnSecondary).Clicked() {
				m.openDefaultModelChooser()
			}
		})

		// A diagnostic model is not a default selection. Keep the probe and
		// its settings attached to this provider and model ID.
		target := "provider-detail:" + selectedName
		diagnosticsKey := "model-diagnostics:" + selectedName
		diagnostics := m.IsExpanded(diagnosticsKey)
		editor := m.modelEditor(target)
		locateModel := strings.TrimSuffix(strings.TrimPrefix(m.focusConfigKey, "models."), ".max_concurrency")
		locatedID, locate := strings.CutPrefix(locateModel, selectedName+"/")
		locate = locate && locatedID != "" && strings.HasPrefix(m.focusConfigKey, "models.") && strings.HasSuffix(m.focusConfigKey, ".max_concurrency")
		syncKey := m.modelEditorSyncKey(selectedName, selection)
		if editor.synced != syncKey {
			editor.synced, editor.source, editor.text = syncKey, selectedName, ""
			if isDefaultProvider {
				editor.text = defaultModelID
			}
		}
		if locate {
			diagnostics = true
			editor.text = locatedID
			m.SetExpanded(diagnosticsKey, true)
		}
		if uiDisclosure(c, m.Text("providerTestDiagnostics"), diagnostics).Key(diagnosticsKey).AlignSelf(ui.Start).FocusRing(true).Clicked() {
			diagnostics = !diagnostics
			m.SetExpanded(diagnosticsKey, diagnostics)
		}
		if !diagnostics {
			return
		}
		ui.Row(c).FillWidth().Gap(8).AlignItems(ui.End).Wrap().Children(func() {
			uiField(c, m.Text("modelID"), &editor.text, "model-id")
			if uiButtonSmall(c, m.Text("providerFetchModels"), btnSecondary).Clicked() {
				m.ensureProviderModels(selectedName, true)
			}
		})
		m.ensureProviderModels(selectedName, false)
		models, modelsErr, loading := m.providerModelsSnapshot(selectedName)
		if loading {
			ui.Text(c, m.Text("modelLoading")).FontSize(12).TextColor(pal.TextMuted)
		} else if modelsErr != nil {
			ui.Text(c, m.friendlyModelsError(modelsErr)).FontSize(12).TextColor(pal.Danger).MaxLines(3)
		}
		if len(models) > 0 {
			ui.Row(c).FillWidth().Gap(6).Wrap().Children(func() {
				for _, id := range filterModelIDs(models, editor.text) {
					if uiButtonChoice(c, id, id == editor.text).Key(id).Clicked() {
						editor.text = id
					}
				}
			})
		}
		activeModelForOverride := strings.TrimSpace(editor.text)
		full := llm.FormatModelSelection(selectedName, activeModelForOverride)
		if activeModelForOverride != "" {
			for _, model := range models {
				if model.ID == activeModelForOverride && model.ContextWindow > 0 {
					ui.Text(c, fmt.Sprintf(m.Text("modelContextWindow"), model.ContextWindow)).FontSize(12).TextColor(pal.TextMuted)
					break
				}
			}
			m.configPerModelConcurrencySection(c, pal, full, activeModelForOverride)
		}
		override := m.getModelProtocolOverride(full, activeModelForOverride)
		var otherOverrides []string
		for selection, settings := range m.cfgForm.Models {
			id, ok := strings.CutPrefix(selection, selectedName+"/")
			if ok && id != activeModelForOverride && strings.TrimSpace(settings.Protocol) != "" {
				otherOverrides = append(otherOverrides, id+" · "+settings.Protocol)
			}
		}
		sort.Strings(otherOverrides)
		ui.Column(c).FillWidth().Padding(10, 12, 10, 12).Gap(8).Background(pal.SurfaceMuted).Radius(6).Children(func() {
			ui.Text(c, m.Text("providerStepProtocol")).FontSize(12).Bold().TextColor(pal.TextMuted)
			if provIdx >= 0 && status.KeySource != "magpie" {
				protocols := []string{"", llm.ProtocolOpenAIResponses, llm.ProtocolOpenAIChat, llm.ProtocolAnthropic}
				protoIdx := indexOfStr(protocols, m.cfgForm.Providers[provIdx].Protocol)
				prevProto := protoIdx
				ui.Column(c).FillWidth().Gap(4).Children(func() {
					uiSegmented(c, &protoIdx, []string{m.Text("protocolAuto"), "openai-responses", "openai-chat", "anthropic"}, "provider-protocol-edit-"+selectedName)
				})
				if protoIdx != prevProto {
					m.cfgForm.Providers[provIdx].Protocol = protocols[protoIdx]
					m.stageConfigEdit()
				}
			} else {
				ui.Text(c, m.Text("providerMagpieAutoProto")).FontSize(12).TextColor(pal.TextMuted)
			}
			if activeModelForOverride != "" && status.KeySource != "magpie" {
				m.configPerModelProtocolSection(c, pal, selectedName, activeModelForOverride)
			} else if override != "" {
				ui.Text(c, activeModelForOverride+" · "+override).FontSize(12).TextColor(pal.TextMuted)
			}
			for _, line := range otherOverrides {
				ui.Text(c, line).FontSize(12).TextColor(pal.TextMuted)
			}
		})
		if activeModelForOverride != "" {
			m.configModelProbeSection(c, pal, selectedName, orDefault(override, provCfg.Protocol), activeModelForOverride)
		}
	})
}

func (m *Model) configModelProbeSection(c *ui.Context, pal palette, providerName, configuredProtocol, modelID string) {
	results, selected, probeErr, running := m.probeSnapshot(providerName, modelID)
	if len(results) == 0 {
		_, metrics := m.ConfigAndMetrics()
		for _, result := range metrics.Doctor {
			if doctorMatchesModel(result, llm.FormatModelSelection(providerName, modelID)) {
				results = append(results, result)
			}
		}
	}
	probeLine, probeColor := m.Text("probeNone"), pal.TextMuted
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
		probeLine, probeColor = fmt.Sprintf(m.Text("probeFailed"), firstLine(probeErr.Error())), pal.Danger
	} else if len(results) > 0 && effectiveResult >= 0 {
		if pass {
			probeLine, probeColor = m.Text("probePassed"), pal.Success
		} else {
			failed := results[effectiveResult]
			msg := strings.TrimSpace(firstLine(failed.Error))
			if msg == "" {
				var checks []string
				if !failed.SystemOK {
					checks = append(checks, m.Text("probeSystem"))
				}
				if !failed.ToolsOK {
					checks = append(checks, m.Text("probeTools"))
				}
				if !failed.CacheOK {
					checks = append(checks, m.Text("probeCache"))
				}
				msg = strings.Join(checks, ", ")
			}
			probeLine, probeColor = fmt.Sprintf(m.Text("probeFailed"), msg), pal.Danger
		}
	}
	probeBtnVariant := btnSecondary
	if !pass && !running {
		probeBtnVariant = btnPrimary
	}
	probeKey := providerName + "\x00" + modelID
	extraDetails := len(results)
	if effectiveResult >= 0 {
		extraDetails--
	}

	ui.Column(c).FillWidth().Padding(10, 12, 10, 12).Gap(7).Background(pal.SurfaceMuted).Radius(6).Children(func() {
		ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Text(c, m.Text("providerStepProbe")).FontSize(12).Bold().TextColor(pal.TextMuted)
			ui.Text(c, probeLine).FontSize(12).Bold().TextColor(probeColor).Grow(1).MaxLines(2)
			if extraDetails > 0 {
				detailsLabel := fmt.Sprintf(m.Text("probeShowDetails"), extraDetails)
				if m.probeDetailsOpen[probeKey] {
					detailsLabel = m.Text("probeHideDetails")
				}
				if uiButtonSmall(c, detailsLabel, btnSecondary).Clicked() {
					m.probeDetailsOpen[probeKey] = !m.probeDetailsOpen[probeKey]
				}
			}
			if uiButtonSmall(c, m.Text("probe"), probeBtnVariant).Clicked() {
				m.probeModel(providerName, modelID)
			}
		})
		if len(results) > 0 && effectiveResult >= 0 {
			res := results[effectiveResult]
			ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Wrap().Children(func() {
				uiCodeChip(c, res.Protocol)
				doctorPill(c, m.Text("probeSystem"), res.SystemOK)
				doctorPill(c, m.Text("probeTools"), res.ToolsOK)
				doctorPill(c, m.Text("probeCache"), res.CacheOK)
				if res.Error != "" && !pass {
					ui.Text(c, firstLine(res.Error)).FontSize(12).TextColor(pal.Danger).MaxLines(1).Ellipsis("...")
				}
			})
		}
		if extraDetails > 0 && m.probeDetailsOpen[probeKey] {
			for i, res := range results {
				if i == effectiveResult {
					continue
				}
				ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Wrap().Children(func() {
					uiCodeChip(c, res.Protocol)
					doctorPill(c, m.Text("probeSystem"), res.SystemOK)
					doctorPill(c, m.Text("probeTools"), res.ToolsOK)
					doctorPill(c, m.Text("probeCache"), res.CacheOK)
					if res.Error != "" {
						ui.Text(c, firstLine(res.Error)).FontSize(12).TextColor(pal.Danger).MaxLines(1).Ellipsis("...")
					}
				})
			}
			ui.Text(c, m.Text("probeLegend")).FontSize(12).TextColor(pal.TextMuted)
		}
	})
}

func (m *Model) configSubReview(c *ui.Context) {
	pal := pal(c)
	card := func(title, desc string, body func()) {
		ui.Column(c).Grow(1).MinWidth(210).Padding(12, 14, 12, 14).Gap(8).Draw(func(p *ui.Painter, r ui.Rect) {
			drawPanel(p, r, pal.Surface, pal.Border)
		}).Children(func() {
			ui.Text(c, title).FontSize(12).Bold().TextColor(pal.TextMuted)
			ui.Text(c, desc).FontSize(12).TextColor(pal.TextMuted)
			body()
		})
	}

	ui.Row(c).FillWidth().Gap(14).Wrap().AlignItems(ui.Start).Children(func() {
		card(m.Text("cfgEffort"), m.Text("cfgEffortDesc"), func() {
			prev := m.cfgForm.EffortIdx
			uiSegmented(c, &m.cfgForm.EffortIdx, []string{m.Text("cfgEffortAuto"), m.Text("effortLow"), m.Text("effortMed"), m.Text("effortHigh")}, "cfg-effort")
			if m.cfgForm.EffortIdx != prev {
				m.stageConfigEdit()
			}
		})

		budgetWidth := float32(300)
		if w, _ := c.Size(); w >= 1080 {
			// Leave room for the localized no-limit placeholder beside the preview.
			budgetWidth = 416
		}
		ui.Column(c).Grow(1).MinWidth(budgetWidth).Gap(6).Children(func() {
			m.limitTile(c, numericLimit{field: "timeout", title: "cfgTimeout", original: m.cfgBase.Timeout, unit: durationUnits, description: m.Text("cfgTimeoutDesc"), defaultKey: "cfgTimeoutNone"}, &m.cfgForm.Timeout, nil)
			m.reviewJobLimit(c)
		})
	})
	ui.Column(c).FillWidth().Padding(12, 16, 12, 16).Gap(10).Draw(func(p *ui.Painter, r ui.Rect) {
		drawPanel(p, r, pal.Surface, pal.Border)
	}).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Wrap().Children(func() {
			if uiDisclosure(c, m.Text("cfgExecution"), m.executionOpen).Clicked() {
				m.executionOpen = !m.executionOpen
			}
			if !m.executionOpen {
				plan := m.planValueLabel(planValues[m.cfgForm.PlanIdx])
				limit := m.intensityValueLabel(intensityValues[m.cfgForm.IntensityIdx])
				ui.Text(c, plan+" · "+m.Text("cfgIntensity")+" "+limit).FontSize(12).TextColor(pal.TextMuted)
			}
		})
		if m.executionOpen {
			ui.Row(c).FillWidth().Gap(14).Wrap().AlignItems(ui.Start).Children(func() {
				card(m.Text("cfgIntensity"), m.Text("cfgIntensityDesc"), func() {
					prev := m.cfgForm.IntensityIdx
					uiSegmented(c, &m.cfgForm.IntensityIdx, []string{m.Text("intensityLight"), m.Text("intensityMedium"), m.Text("intensityHeavy")}, "cfg-intensity")
					if m.cfgForm.IntensityIdx != prev {
						m.stageConfigEdit()
					}
				})
				card(m.Text("cfgPlan"), m.Text("cfgPlanDesc"), func() {
					prev := m.cfgForm.PlanIdx
					uiSegmented(c, &m.cfgForm.PlanIdx, []string{m.Text("planSurvey"), m.Text("planGroups")}, "cfg-plan")
					if m.cfgForm.PlanIdx != prev {
						m.stageConfigEdit()
					}
				})
			})
		}
	})
	ui.Column(c).FillWidth().Padding(12, 16, 12, 16).Gap(10).Draw(func(p *ui.Painter, r ui.Rect) {
		drawPanel(p, r, pal.Surface, pal.Border)
	}).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Children(func() {
			if uiDisclosure(c, m.Text("cfgAdvancedLimits"), m.advReviewOpen).Clicked() {
				m.advReviewOpen = !m.advReviewOpen
			}
			ui.Spacer(c)
		})
		if m.advReviewOpen || m.hasConfigFieldError("idle_timeout") {
			m.limitTile(c, numericLimit{field: "idle_timeout", title: "qIdleTimeout", original: m.cfgBase.IdleTimeout, fallback: "2m", unit: durationUnits, description: m.Text("qIdleTimeoutDesc")}, &m.cfgForm.IdleTimeout, nil)
		}
		m.limitTile(c, numericLimit{field: "max_lines", title: "qMaxLines", original: intToStr(m.cfgBase.MaxLines), unit: m.Text("limitLinesUnit"), description: m.Text("qMaxLinesDesc"), defaultKey: "tokenUnlimited"}, &m.cfgForm.MaxLines, nil)
	})
}

func (m *Model) pollingWorkerLimitSummary() string {
	draft := m.cfgForm.reviewDraft(m.cfgBase)
	sel := strings.TrimSpace(draft.Model)
	if store.IsPoolSyntax(sel) {
		members, poolCfg, poolKey, err := store.ExpandModelCandidates(draft, sel)
		if err == nil && len(members) > 0 && poolCfg != nil {
			seen := make(map[string]bool, len(members))
			capped, minLim, maxLim := 0, 0, 0
			for _, member := range members {
				canon := store.CanonicalModelEndpoint(draft, member)
				if seen[canon] {
					continue
				}
				seen[canon] = true
				n := store.ModelConcurrency(draft, canon)
				if n <= 0 {
					continue
				}
				capped++
				if minLim == 0 || n < minLim {
					minLim = n
				}
				if n > maxLim {
					maxLim = n
				}
			}
			if capped == 0 {
				return fmt.Sprintf(m.Text("cfgWorkerLimitPoolUnlimited"), "@"+poolKey)
			}
			if capped < len(seen) {
				return fmt.Sprintf(m.Text("cfgWorkerLimitPoolPartial"), "@"+poolKey, capped, len(seen))
			}
			if minLim == maxLim {
				return fmt.Sprintf(m.Text("cfgWorkerLimitPoolSame"), "@"+poolKey, minLim)
			}
			return fmt.Sprintf(m.Text("cfgWorkerLimitPoolRange"), "@"+poolKey, minLim, maxLim)
		}
	}
	if n := store.ModelConcurrency(draft, sel); n > 0 {
		return fmt.Sprintf(m.Text("cfgWorkerLimitSummary"), n)
	}
	return m.Text("cfgWorkerLimitUnlimited")
}

func (m *Model) configSubPolling(c *ui.Context, usedHour, effHourLimit, usedDay, effDayLimit int) {
	colors := pal(c)
	defaults, _ := store.ResolveWatch(store.Config{})
	panel := func(body func()) {
		ui.Column(c).FillWidth().Padding(12, 16).Gap(8).
			Draw(func(p *ui.Painter, r ui.Rect) { drawPanel(p, r, colors.Surface, colors.Border) }).Children(body)
	}
	row := func(body func()) { ui.Row(c).FillWidth().Gap(14).Wrap().AlignItems(ui.Start).Children(body) }
	panel(func() {
		waitForChecks := m.cfgForm.WatchWaitForChecks
		if uiSwitch(c, &waitForChecks, m.Text("cfgWaitForChecks")).Changed() {
			m.cfgForm.WatchWaitForChecks = waitForChecks
			m.stageConfigEdit()
		}
		ui.Text(c, m.Text("cfgWaitForChecksDesc")).FontSize(12).TextColor(colors.TextMuted)
	})
	row(func() {
		m.limitTile(c, numericLimit{field: "concurrency", title: "cfgConcurrency", original: intToStr(m.cfgBase.Concurrency), fallback: strconv.Itoa(defaults.MaxJobs), unit: "PR", description: m.Text("cfgConcurrencyDesc")}, &m.cfgForm.Concurrency, nil)
		m.limitTile(c, numericLimit{field: "watch.debounce", title: "qDebounce", original: m.cfgBase.Watch.Debounce, fallback: "5m", unit: durationUnits, description: m.Text("qDebounceDesc"), specialKey: "limitImmediately", specialValue: "0s"}, &m.cfgForm.WatchDebounce, nil)
		m.limitTile(c, numericLimit{field: "watch.max_retries", title: "qMaxRetries", original: optIntPtrToStr(m.cfgBase.Watch.MaxRetries), fallback: strconv.Itoa(defaults.MaxRetries), unit: m.Text("limitRetriesUnit"), description: m.Text("qMaxRetriesDesc"), specialKey: "limitNoRetry", specialValue: "0"}, &m.cfgForm.WatchMaxRetries, nil)
	})
	ui.Text(c, m.Text("limitQuotaGroup")).FontSize(13).Bold().TextColor(colors.Text)
	quota := func(field, title string, value *string, original, defaultValue int, usage quotaUsage) {
		fallback := strconv.Itoa(defaultValue)
		m.limitTile(c, numericLimit{field: field, title: title, original: intToStr(original), fallback: fallback, unit: m.Text("limitStarts")}, value, func() {
			m.quotaFeedback(c, field, *value, fallback, original, usage)
		})
	}
	status, _, _, _, _, _, _ := m.refreshSnapshot()
	row(func() {
		quota("watch.limits.per_hour", "quotaHour", &m.cfgForm.LimitPerHour, m.cfgBase.Watch.Limits.PerHour, defaults.PerHour, quotaUsage{usedHour, effHourLimit})
		quota("watch.limits.per_day", "quotaDay", &m.cfgForm.LimitPerDay, m.cfgBase.Watch.Limits.PerDay, defaults.PerDay, quotaUsage{usedDay, effDayLimit})
		m.tokenLimitTile(c, tokenQuotaUsage{used: status.Watch.DayTokens, current: status.Watch.DayTokenLimit})
	})
	panel(func() {
		details := []string{"watch.interval", "watch.job_timeout", "worker_concurrency"}
		open := m.advPollingOpen
		for _, key := range details {
			open = open || m.hasConfigFieldError(key) || m.focusConfigKey == key
		}
		if uiDisclosure(c, m.Text("advancedToggle"), open).Clicked() {
			m.advPollingOpen = !open
			open = !open
		} else if open {
			m.advPollingOpen = true
		}
		if !open {
			return
		}
		row(func() {
			m.limitTile(c, numericLimit{field: "watch.interval", title: "qInterval", original: m.cfgBase.Watch.Interval, fallback: "2m", unit: durationUnits, description: m.Text("qIntervalDesc")}, &m.cfgForm.WatchInterval, nil)
			m.limitTile(c, numericLimit{field: "watch.job_timeout", title: "qJobTimeout", original: m.cfgBase.Watch.JobTimeout, fallback: "45m", unit: durationUnits}, &m.cfgForm.WatchTimeout, nil)
			m.limitTile(c, numericLimit{field: "worker_concurrency", title: "cfgWorkerConcurrency", original: intToStr(m.cfgBase.WorkerConcurrency), fallback: strconv.Itoa(store.DefaultWorkerConcurrency), unit: m.Text("cfgWorkerUnit"), description: m.Text("cfgWorkerConcurrencyDesc")}, &m.cfgForm.WorkerConcurrency, nil)
		})
		row(func() {
			ui.Text(c, m.pollingWorkerLimitSummary()).FontSize(12).Bold().TextColor(colors.TextMuted)
			if uiButtonSmall(c, m.Text("cfgEditModelConcurrency"), btnSecondary).Clicked() {
				m.JumpToModelConcurrency()
			}
		})
	})
}

func (m *Model) autoPostScopeLines(c *ui.Context, cfg store.Config) {
	colors := pal(c)
	var optIn, optOut []string
	for _, r := range cfg.Repos {
		name := strings.TrimSpace(r.Name)
		if !store.ValidRepoName(name) || r.AutoPost == nil {
			continue
		}
		if *r.AutoPost {
			optIn = append(optIn, name)
		} else {
			optOut = append(optOut, name)
		}
	}
	if cfg.Watch.AutoPost {
		ui.Text(c, m.Text("cfgAutoPostScopeGlobal")).FontSize(12).TextColor(colors.Text)
	} else if len(optIn) > 0 && !cfg.HasAnyRouteAutoPostEnabled() {
		ui.Text(c, fmt.Sprintf(m.Text("cfgAutoPostScopeRepoOn"), strings.Join(optIn, ", "))).FontSize(12).TextColor(colors.Text)
	} else if cfg.HasAnyRouteAutoPostEnabled() {
		ui.Text(c, m.Text("cfgAutoPostConfiguredRules")).FontSize(12).TextColor(colors.Text)
		if len(optIn) > 0 {
			ui.Text(c, fmt.Sprintf(m.Text("cfgAutoPostRepoOverridesOn"), strings.Join(optIn, ", "))).FontSize(12).TextColor(colors.TextMuted)
		}
	} else {
		ui.Text(c, m.Text("cfgAutoPostScopeOff")).FontSize(12).TextColor(colors.TextMuted)
	}
	if len(optOut) > 0 && cfg.AnyAutoPostEnabled() {
		ui.Text(c, fmt.Sprintf(m.Text("cfgAutoPostScopeOptOut"), strings.Join(optOut, ", "))).FontSize(12).TextColor(colors.TextMuted)
	}
	if len(cfg.Routes) > 0 && cfg.AnyAutoPostEnabled() {
		ui.Text(c, m.Text("cfgAutoPostRulePrecedence")).FontSize(12).TextColor(colors.TextMuted)
	}
}

func (m *Model) configSubPublish(c *ui.Context, cfgSnap api.ConfigSnapshot) {
	pal := pal(c)
	activeUser := cfgSnap.ActiveGitHubUser
	if activeUser == "" {
		activeUser = m.Text("cfgGitHubDefault")
	}

	ui.Column(c).
		FillWidth().
		Padding(15, 18, 15, 18).
		Gap(8).
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawPanel(p, r, pal.Surface, pal.Border)
		}).
		Children(func() {
			ui.Text(c, m.Text("cfgPublishSummaryTitle")).FontSize(12).Bold().TextColor(pal.TextMuted)
			ui.Text(c, fmt.Sprintf(m.Text("cfgPublishIdentity"), activeUser)).FontSize(13).Bold().TextColor(pal.Text)
			m.autoPostScopeLines(c, cfgSnap.Config)
			m.autoPostControls(c, cfgSnap.Config.Watch.AutoPost, cfgSnap.Config.AnyAutoPostEnabled())
			ui.Text(c, fmt.Sprintf(m.Text("cfgAutoPostDesc"), activeUser)).FontSize(12).TextColor(pal.TextMuted).MaxLines(3)
		})

	m.renderGitHubAccountPanel(c, cfgSnap)

	ui.Column(c).
		FillWidth().
		Padding(12, 16, 12, 16).
		Gap(8).
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawPanel(p, r, pal.Surface, pal.Border)
		}).
		Children(func() {
			ui.Text(c, m.Text("inlineMinSeverityLabel")).FontSize(12).Bold().TextColor(pal.TextMuted)
			ui.Row(c).FillWidth().AlignItems(ui.Center).Wrap().Gap(6).Children(func() {
				for idx, label := range m.inlineMinSeverityChoiceLabels() {
					selected := m.cfgForm.InlineMinSeverityIdx == idx
					if uiButtonChoice(c, label, selected).Clicked() && !selected {
						m.cfgForm.InlineMinSeverityIdx = idx
						m.stageConfigEdit()
					}
				}
			})
			ui.Text(c, m.Text("inlineMinSeverityDesc")).FontSize(12).TextColor(pal.TextMuted).MaxLines(3)
		})

	ui.Column(c).
		FillWidth().
		Padding(12, 16, 12, 16).
		Gap(10).
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawPanel(p, r, pal.Surface, pal.Border)
		}).
		Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Children(func() {
				ui.Text(c, m.Text("cfgLabelsSec")).FontSize(12).Bold().TextColor(pal.TextMuted)
				ui.Spacer(c)
				if uiDisclosure(c, m.Text("advancedToggle"), m.customLabelOpen).Clicked() {
					m.customLabelOpen = !m.customLabelOpen
				}
			})
			if m.customLabelOpen {
				ui.Row(c).FillWidth().Gap(10).Wrap().Children(func() {
					m.cfgField(c, "label.approved", m.Text("publishLabelApproved"), &m.cfgForm.LabelApproved, "margo:approved", nil)
					m.cfgField(c, "label.changes", m.Text("publishLabelChanges"), &m.cfgForm.LabelChanges, "margo:changes-requested", nil)
					m.cfgField(c, "label.decision", m.Text("publishLabelDecision"), &m.cfgForm.LabelDecision, "margo:needs-decision", nil)
					m.cfgField(c, "label.rereview", m.Text("publishLabelReReview"), &m.cfgForm.LabelReReview, "margo:re-review", nil)
					m.cfgField(c, "label.reviewer", m.Text("publishLabelReviewer"), &m.cfgForm.LabelReviewer, "margo", nil)
				})
			}
		})
}

func (m *Model) configSubUI(c *ui.Context, cfgPath string, status api.Status, online bool, offlineLabel string) {
	pal := pal(c)

	ui.Row(c).FillWidth().Gap(14).Wrap().AlignItems(ui.Start).Children(func() {
		ui.Column(c).
			Grow(1).
			MinWidth(220).
			Padding(12, 14, 12, 14).
			Gap(8).
			Draw(func(p *ui.Painter, r ui.Rect) {
				drawPanel(p, r, pal.Surface, pal.Border)
			}).
			Children(func() {
				ui.Row(c).FillWidth().AlignItems(ui.Center).Wrap().Gap(8).Children(func() {
					ui.Text(c, m.Text("cfgThemeMode")).FontSize(12).Bold().TextColor(pal.TextMuted)
					uiBadge(c, m.Text("cfgLocalPrefTag"), toneNeutral)
				})
				currentTheme := m.ThemeMode()
				themeMode := currentTheme
				uiSegmented(c, &themeMode, []string{
					m.Text("themeSystem"),
					m.Text("themeLight"),
					m.Text("themeDark"),
				}, "cfg-theme")
				if themeMode != currentTheme {
					m.SetThemeMode(themeMode)
				}
				ui.Text(c, m.Text("cfgThemeHint")).FontSize(12).TextColor(pal.TextDim).MaxLines(2)
			})

		ui.Column(c).
			Grow(1).
			MinWidth(220).
			Padding(12, 14, 12, 14).
			Gap(8).
			Draw(func(p *ui.Painter, r ui.Rect) {
				drawPanel(p, r, pal.Surface, pal.Border)
			}).
			Children(func() {
				ui.Row(c).FillWidth().AlignItems(ui.Center).Wrap().Gap(8).Children(func() {
					ui.Text(c, m.Text("cfgLanguage")).FontSize(12).Bold().TextColor(pal.TextMuted)
					uiBadge(c, m.Text("cfgPendingConfigTag"), toneNeutral)
				})
				prev := m.cfgForm.LangIdx
				uiSegmented(c, &m.cfgForm.LangIdx, []string{"简体中文", "日本語", "English"}, "cfg-lang")
				if m.cfgForm.LangIdx != prev {
					m.stageConfigEdit()
				}
				ui.Text(c, m.Text("cfgPendingConfigHint")).FontSize(12).TextColor(pal.TextDim).MaxLines(2)
			})
	})

	ui.Column(c).
		FillWidth().
		Padding(12, 16, 12, 16).
		Gap(8).
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawPanel(p, r, pal.Surface, pal.Border)
		}).
		Children(func() {
			notifications := m.NotificationsEnabled()
			if uiSwitch(c, &notifications, m.Text("cfgNotifications")).Changed() {
				m.SetNotificationsEnabled(notifications)
			}
			ui.Row(c).FillWidth().AlignItems(ui.Center).Wrap().Gap(8).Children(func() {
				uiBadge(c, m.Text("cfgLocalPrefTag"), toneNeutral)
			})
			ui.Text(c, m.Text("cfgNotificationsHint")).FontSize(12).TextColor(pal.TextDim).MaxLines(2)
		})

	if uiButtonSmall(c, m.Text("setupReopen"), btnSecondary).AlignSelf(ui.Start).Clicked() {
		m.openSetupGuide()
	}

	if keys := m.UnknownConfigKeys(); len(keys) > 0 {
		paths := make([]string, 0, len(keys))
		for _, key := range keys {
			if key.Suggestion != "" {
				paths = append(paths, fmt.Sprintf(m.Text("unknownKeysSuggest"), key.Path, key.Suggestion))
			} else {
				paths = append(paths, key.Path)
			}
		}
		ui.Row(c).FillWidth().Padding(4, 14, 4, 14).Children(func() {
			ui.Text(c, fmt.Sprintf(m.Text("unknownKeysWarn"), strings.Join(paths, ", "))).FontSize(12).TextColor(pal.Warning)
		})
	}

	const key = "diagnostics:settings"
	open := m.IsExpanded(key) || m.focusConfigKey == "logs.keep_days" || m.hasConfigFieldError("logs.keep_days")
	if uiDisclosure(c, m.Text("limitDiagnostics"), open).Clicked() {
		open = !open
	}
	m.SetExpanded(key, open)
	if !open {
		return
	}
	ui.Row(c).FillWidth().Gap(14).Wrap().Children(func() {
		m.limitTile(c, numericLimit{field: "logs.keep_days", title: "qKeepDays", original: intToStr(m.cfgBase.Logs.KeepDays), fallback: strconv.Itoa(store.DefaultLogKeepDays), unit: m.Text("limitDays")}, &m.cfgForm.LogsKeepDays, nil)
		if cfgPath != "" {
			ui.Column(c).
				Grow(1).
				MinWidth(240).
				Padding(12, 16, 12, 16).
				Gap(6).
				Draw(func(p *ui.Painter, r ui.Rect) {
					drawPanel(p, r, pal.Surface, pal.Border)
				}).
				Children(func() {
					ui.Text(c, m.Text("cfgPath")).FontSize(12).Bold().TextColor(pal.TextMuted)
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
			serviceColor = pal.TextMuted
		}
		ui.Column(c).
			Grow(1).
			MinWidth(240).
			Padding(12, 16, 12, 16).
			Gap(6).
			Draw(func(p *ui.Painter, r ui.Rect) {
				drawPanel(p, r, pal.Surface, pal.Border)
			}).
			Children(func() {
				ui.Text(c, m.Text("cfgServiceVersion")).FontSize(12).Bold().TextColor(pal.TextMuted)
				ui.Text(c, serviceText).FontSize(13).Bold().TextColor(serviceColor).MaxLines(2).Ellipsis("...")
			})

	})

}
