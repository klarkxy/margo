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
	dirty := m.cfgDirty

	showActionBar := ready && m.hasConfigSaveActions(dirty, savedMsg)
	pageTopPad := float32(16)
	if !showActionBar {
		pageTopPad = 4
	}
	ui.Scroll(c).Key(fmt.Sprintf("settings:%d:%d", m.ConfigSubPage(), m.modelTab)).Fill().Grow(1).Background(pal.Canvas).Children(func() {
		ui.Column(c).Key("page:settings").FillWidth().MaxWidth(960).Padding(pageTopPad, 24, 24, 24).Gap(16).Transition(uiPanelTransition).Children(func() {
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
							ui.Text(c, notice).FontSize(12).Bold().TextColor(pal.Danger).MaxLines(3)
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
		if !local || m.providerAddAdvanced || m.providerAddKey != "" {
			ui.Column(c).Key(fmt.Sprintf("provider-add-key:%d", m.providerKeyGeneration)).FillWidth().Children(func() {
				key := m.providerAddKey
				if uiField(c, m.Text("providerAPIKeyOptional"), &key, "sk-...").Password().Changed() {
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

func (m *Model) configModelProviderDetail(c *ui.Context, pal palette, selectedName string, statuses []api.ProviderStatus, defaultProvider, defaultModelID, selection string) {
	status, _ := m.providerStatus(selectedName)
	provIdx := m.providerIndexByName(selectedName)
	provCfg, _ := m.providerConfigFor(selectedName)
	isDefaultProvider := selectedName == defaultProvider
	if m.providerDetailTarget != provCfg {
		if m.providerDetailTarget.Name != selectedName {
			m.providerDetailAdvanced = false
		}
		m.clearProviderSecrets()
		m.providerDetailTarget = provCfg
	}
	builtin := isProviderTemplate(provCfg)

	ui.Column(c).FillWidth().Padding(14, 16, 14, 16).Gap(12).Draw(func(p *ui.Painter, r ui.Rect) {
		drawPanel(p, r, pal.Surface, pal.Border)
	}).Children(func() {
		// Provider Header
		deleted := false
		ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Wrap().Children(func() {
			uiCodeChip(c, selectedName)
			keyLine, keyColor, keyExtra := m.providerKeyStatusLines(status, pal)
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
			ui.Column(c).FillWidth().Padding(8, 10, 8, 10).Gap(6).Background(pal.SurfaceMuted).Radius(6).Children(func() {
				ui.Text(c, fmt.Sprintf(m.Text("invalidModelSelection"), selection, badProvider)).FontSize(12).Bold().TextColor(pal.Danger).MaxLines(3)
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
							if uiButtonSmall(c, fmt.Sprintf(m.Text("fixModelSelection"), fixed), btnPrimary).Clicked() {
								m.cfgForm.Model = fixed
								m.stageConfigEdit()
							}
						}
					})
				}
			})
		}

		// Step 1: Gateway & API Key
		ui.Column(c).FillWidth().Padding(10, 12, 10, 12).Gap(8).Background(pal.SurfaceMuted).Radius(6).Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Children(func() {
				ui.Text(c, m.Text("providerStepGateway")).FontSize(12).Bold().TextColor(pal.TextMuted)
				if builtin {
					ui.Spacer(c)
					if uiDisclosure(c, m.Text("advancedToggle"), m.providerDetailAdvanced).Clicked() {
						m.providerDetailAdvanced = !m.providerDetailAdvanced
					}
				}
			})
			if builtin && !m.providerDetailAdvanced {
				ui.Text(c, provCfg.BaseURL).FontSize(13).TextColor(pal.Text)
			} else if provIdx >= 0 {
				urlPlaceholder := "https://api.openai.com/v1"
				if selectedName == store.LocalMagpieProviderName {
					urlPlaceholder = orDefault(status.BaseURL, "http://127.0.0.1:3425")
				}
				p := &m.cfgForm.Providers[provIdx]
				urlFieldKey := "provider.url." + selectedName
				// Stored keys are scoped by provider name, not by URL. Never
				// silently reuse one at a new destination or delete it on edit.
				if !m.providerAddressEditable(selectedName) {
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
				baseURL := status.BaseURL
				if strings.TrimSpace(baseURL) == "" {
					baseURL = "http://127.0.0.1:3425/v1"
				}
				ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
					ui.Text(c, "Base URL").FontSize(12).Bold().TextColor(pal.TextMuted)
					ui.Text(c, baseURL).FontSize(12).TextColor(pal.Text)
				})
			}

			failure := m.providerKeyFailure(selectedName)
			if provIdx >= 0 && (status.KeySource != "magpie" || failure != "") {
				usable := status.KeySource == "keyring" || status.KeySource == "env"
				if !m.providerTargetApplied(m.cfgForm.Providers[provIdx]) {
					ui.Text(c, m.Text("providerApplyTarget")).FontSize(12).TextColor(pal.TextMuted)
				} else if usable && !m.providerKeyEditing[selectedName] && failure == "" {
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
						if usable && uiButtonSmall(c, m.Text("cancel"), btnSecondary).Clicked() {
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

		ui.Column(c).FillWidth().Padding(10, 12, 10, 12).Gap(8).Background(pal.SurfaceMuted).Radius(6).Children(func() {
			ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Text(c, m.Text("providerStepModel")).FontSize(12).Bold().TextColor(pal.TextMuted)
				ui.Spacer(c)
				if uiButtonSmall(c, m.Text("providerFetchModels"), btnSecondary).Clicked() {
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
				ui.Text(c, m.Text("modelLoading")).FontSize(12).TextColor(pal.TextMuted)
			}
			if !loading && modelsErr != nil {
				ui.Text(c, m.friendlyModelsError(modelsErr)).FontSize(12).TextColor(pal.Danger).MaxLines(2)
			}
			if len(options) > 0 {
				ui.Text(c, m.Text("manualModelInputHint")).FontSize(12).TextColor(pal.TextMuted)
			}
			manualKey := target + ":manual"
			manual := m.modelPickerText[manualKey]
			ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
				field := uiField(c, "", &manual, "model-id")
				if field.Changed() {
					m.modelPickerText[manualKey] = manual
				}
				btnVar := btnPrimary
				if len(options) > 0 {
					btnVar = btnSecondary
				}
				if uiButtonSmall(c, m.Text("providerSetDefaultModel"), btnVar).Clicked() && strings.TrimSpace(manual) != "" {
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
				ui.Text(c, info).FontSize(12).Bold().TextColor(pal.Success)
			}

		})

		// Step 3: Protocol Overrides
		activeModelForOverride := currentForProvider
		if activeModelForOverride == "" {
			activeModelForOverride = strings.TrimSpace(choice)
		}
		if activeModelForOverride == "" {
			activeModelForOverride = strings.TrimSpace(m.modelPickerText[target+":manual"])
		}
		override := m.getModelProtocolOverride(llm.FormatModelSelection(selectedName, activeModelForOverride), activeModelForOverride)
		var otherOverrides []string
		for selection, settings := range m.cfgForm.Models {
			id, ok := strings.CutPrefix(selection, selectedName+"/")
			if ok && id != activeModelForOverride && strings.TrimSpace(settings.Protocol) != "" {
				otherOverrides = append(otherOverrides, id+" · "+settings.Protocol)
			}
		}
		sort.Strings(otherOverrides)
		if !builtin || m.providerDetailAdvanced || override != "" || len(otherOverrides) > 0 {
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
		}

		// Step 4: Compact Connectivity Probe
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

func (m *Model) concurrencyOptions() [][2]string {
	options := [][2]string{{"1", m.Text("cfgOnePR")}}
	for _, value := range []string{"2", "3", "5", "8"} {
		options = append(options, [2]string{value, fmt.Sprintf(m.Text("cfgPRCount"), value)})
	}
	return options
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
	ui.Row(c).FillWidth().Gap(14).Wrap().Children(func() {
		if uiChoiceTileDesc(c, m.Text("cfgConcurrency"), &m.cfgForm.Concurrency, "2", m.Text("cfgConcurrencyDesc"), m.concurrencyOptions(), func() { m.configFieldError(c, "concurrency") }) {
			m.stagePresetEdit(&m.cfgForm.Concurrency, intToStr(m.cfgBase.Concurrency), "2")
		}
		if uiChoiceTileDesc(c, m.Text("cfgTimeout"), &m.cfgForm.Timeout, "", m.Text("cfgTimeoutDesc"), [][2]string{{"", m.Text("cfgTimeoutNone")}, {"10m", "10m"}, {"20m", "20m"}, {"45m", "45m"}}, func() { m.configFieldError(c, "timeout") }) {
			m.stagePresetEdit(&m.cfgForm.Timeout, m.cfgBase.Timeout, "")
		}
	})
	ui.Column(c).FillWidth().Padding(12, 16, 12, 16).Gap(10).Draw(func(p *ui.Painter, r ui.Rect) {
		drawPanel(p, r, pal.Surface, pal.Border)
	}).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Children(func() {
			if uiDisclosure(c, m.Text("advancedToggle"), m.advReviewOpen).Clicked() {
				m.advReviewOpen = !m.advReviewOpen
			}
			ui.Spacer(c)
		})
		if (m.advReviewOpen || m.hasConfigFieldError("idle_timeout")) && uiChoiceTileDesc(c, m.Text("qIdleTimeout"), &m.cfgForm.IdleTimeout, "2m", m.Text("qIdleTimeoutDesc"), [][2]string{{"1m", "1m"}, {"2m", "2m"}, {"5m", "5m"}}, func() { m.configFieldError(c, "idle_timeout") }) {
			m.stagePresetEdit(&m.cfgForm.IdleTimeout, m.cfgBase.IdleTimeout, "2m")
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
	pal := pal(c)
	intervalFallback, _ := m.EffectiveFallback("watch.interval", "2m")
	debounceFallback, _ := m.EffectiveFallback("watch.debounce", "5m")
	jobTimeoutFallback, jobTimeoutSource := m.EffectiveFallback("watch.job_timeout", "45m")
	hourFallback, _ := m.EffectiveFallback("watch.limits.per_hour", "3")
	dayFallback, _ := m.EffectiveFallback("watch.limits.per_day", "20")
	if effHourLimit > 0 {
		hourFallback = strconv.Itoa(effHourLimit)
	}
	if effDayLimit > 0 {
		dayFallback = strconv.Itoa(effDayLimit)
	}

	ui.Column(c).
		FillWidth().
		Padding(15, 18, 15, 18).
		Gap(8).
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawPanel(p, r, pal.Surface, pal.Border)
		}).
		Children(func() {
			waitForChecks := m.cfgForm.WatchWaitForChecks
			if uiSwitch(c, &waitForChecks, m.Text("cfgWaitForChecks")).Changed() {
				m.cfgForm.WatchWaitForChecks = waitForChecks
				m.stageConfigEdit()
			}
			ui.Text(c, m.Text("cfgWaitForChecksDesc")).FontSize(12).TextColor(pal.TextMuted)
		})

	ui.Row(c).FillWidth().Gap(14).Wrap().Children(func() {
		if uiChoiceTileDesc(c, m.Text("qInterval"), &m.cfgForm.WatchInterval, intervalFallback, m.Text("qIntervalDesc"), [][2]string{
			{"1m", "1m"},
			{"2m", "2m"},
			{"5m", "5m"},
			{"15m", "15m"},
		}, func() { m.configFieldError(c, "watch.interval") }) {
			m.stagePresetEdit(&m.cfgForm.WatchInterval, m.cfgBase.Watch.Interval, intervalFallback)
		}
		if uiChoiceTileDesc(c, m.Text("qDebounce"), &m.cfgForm.WatchDebounce, debounceFallback, m.Text("qDebounceDesc"), [][2]string{
			{"0s", "0s"},
			{"1m", "1m"},
			{"3m", "3m"},
			{"5m", "5m"},
		}, func() { m.configFieldError(c, "watch.debounce") }) {
			m.stagePresetEdit(&m.cfgForm.WatchDebounce, m.cfgBase.Watch.Debounce, debounceFallback)
		}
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
				if uiDisclosure(c, m.Text("advancedToggle"), m.advPollingOpen).Clicked() {
					m.advPollingOpen = !m.advPollingOpen
				}
				ui.Spacer(c)
			})
			if m.advPollingOpen || m.hasConfigFieldError("watch.job_timeout") {
				ui.Row(c).FillWidth().Gap(14).Wrap().Children(func() {
					if uiChoiceTile(c, m.Text("qJobTimeout"), &m.cfgForm.WatchTimeout, jobTimeoutFallback, m.choiceSourceLabel(jobTimeoutSource), [][2]string{
						{"30m", "30m"},
						{"45m", "45m"},
						{"90m", "90m"},
					}, func() { m.configFieldError(c, "watch.job_timeout") }) {
						m.stagePresetEdit(&m.cfgForm.WatchTimeout, m.cfgBase.Watch.JobTimeout, jobTimeoutFallback)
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
		}, "watch.limits.per_hour") {
			m.stagePresetEdit(&m.cfgForm.LimitPerHour, intToStr(m.cfgBase.Watch.Limits.PerHour), hourFallback)
		}
		if m.quotaPillCard(c, m.Text("quotaDay"), &m.cfgForm.LimitPerDay, dayFallback, usedDay, effDayLimit, [][2]string{
			{"20", "20"},
			{"50", "50"},
			{"100", "100"},
			{"300", "300"},
		}, "watch.limits.per_day") {
			m.stagePresetEdit(&m.cfgForm.LimitPerDay, intToStr(m.cfgBase.Watch.Limits.PerDay), dayFallback)
		}
	})

}

func (m *Model) configSubPublish(c *ui.Context, cfgSnap api.ConfigSnapshot) {
	pal := pal(c)
	activeUser := cfgSnap.ActiveGitHubUser
	if activeUser == "" {
		activeUser = m.Text("cfgGitHubDefault")
	}

	ui.Column(c).FillWidth().Gap(5).Children(func() {
		ui.Text(c, fmt.Sprintf(m.Text("cfgGitHubActive"), activeUser)).TextColor(pal.Text)
		if cfgSnap.RestartRequired {
			ui.Text(c, m.Text("cfgRestartNeeded")).Bold().TextColor(pal.Danger)
		}
	})

	ui.Column(c).
		FillWidth().
		Padding(15, 18, 15, 18).
		Gap(8).
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawPanel(p, r, pal.Surface, pal.Border)
		}).
		Children(func() {
			autoPost := m.cfgForm.WatchAutoPost
			if uiSwitch(c, &autoPost, m.Text("cfgAutoPost")).Changed() {
				if autoPost && !cfgSnap.Config.Watch.AutoPost {
					if action := m.prepareAutoPostConfirmation(); action != nil {
						m.Run(action)
					}
				} else {
					m.cfgForm.WatchAutoPost = autoPost
					m.stageConfigEdit()
				}
			}
			ui.Text(c, fmt.Sprintf(m.Text("cfgAutoPostDesc"), activeUser)).FontSize(12).TextColor(pal.TextMuted)
			if m.cfgForm.WatchAutoPost != cfgSnap.Config.Watch.AutoPost {
				ui.Text(c, m.Text("cfgAutoPostPendingOff")).FontSize(12).Bold().TextColor(pal.Danger).MaxLines(3)
			}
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

func (m *Model) quotaPillCard(c *ui.Context, label string, value *string, defaultStr string, used, effectiveLimit int, options [][2]string, field string) bool {
	pal := pal(c)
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
			drawPanel(p, r, pal.Surface, pal.Border)
		}).
		Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Children(func() {
				ui.Text(c, label).FontSize(12).Bold().TextColor(pal.TextMuted)
				ui.Spacer(c)
				ui.Text(c, fmt.Sprintf("%d / %d", used, limitNum)).FontSize(12).Bold().TextColor(pal.TextDim)
			})
			ui.Row(c).FillWidth().Wrap().Gap(2).Padding(2).Background(pal.SurfaceMuted).Border(1, pal.Border).Radius(7).Children(func() {
				for _, opt := range options {
					optVal, optLbl := opt[0], opt[1]
					selected := choiceValuesEqual(activeVal, optVal)
					choice := ui.ButtonBase(c).PaddingX(9).PaddingY(3.5).Cursor(ui.CursorPointer).Radius(5)
					fg := pal.TextMuted
					if selected {
						fg = pal.Text
						choice.Background(pal.Surface).Border(1, pal.BorderStrong)
					} else if choice.Hovered() {
						fg = pal.Text
					}
					choice.Children(func() {
						text := ui.Text(c, optLbl).FontSize(12.5).TextColor(fg).NoWrap()
						if selected {
							text.Bold()
						}
					})
					if choice.Clicked() && !selected {
						*value = optVal
						changed = true
					}
				}
				if !matched && activeVal != "" {
					uiChoiceCurrentSegment(c, activeVal)
				}
			})
			uiMeter(c, ratio, 180, 4).FillWidth()
			m.configFieldError(c, field)
		})
	return changed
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
				ui.Text(c, m.Text("cfgThemeMode")).FontSize(12).Bold().TextColor(pal.TextMuted)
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
				ui.Text(c, m.Text("cfgLanguage")).FontSize(12).Bold().TextColor(pal.TextMuted)
				prev := m.cfgForm.LangIdx
				uiSegmented(c, &m.cfgForm.LangIdx, []string{"简体中文", "日本語", "English"}, "cfg-lang")
				if m.cfgForm.LangIdx != prev {
					m.stageConfigEdit()
				}
			})
	})

	ui.Row(c).FillWidth().Gap(14).Wrap().Children(func() {
		if uiChoiceTile(c, m.Text("qKeepDays"), &m.cfgForm.LogsKeepDays, "14", "", [][2]string{
			{"7", "7d"},
			{"14", "14d"},
			{"30", "30d"},
			{"90", "90d"},
		}, func() { m.configFieldError(c, "logs.keep_days") }) {
			m.stagePresetEdit(&m.cfgForm.LogsKeepDays, intToStr(m.cfgBase.Logs.KeepDays), "14")
		}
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
			ui.Text(c, fmt.Sprintf(m.Text("unknownKeysWarn"), strings.Join(paths, ", "))).FontSize(12).TextColor(pal.Warning)
		})
	}
}
