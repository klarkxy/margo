package tray

import (
	"fmt"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/store"
)

const modelsDefaultEditorTarget = "default-model"

type modelEditorState struct {
	synced string
	source string
	text   string
}

func (m *Model) modelEditor(target string) *modelEditorState {
	if m.modelEditors == nil {
		m.modelEditors = map[string]*modelEditorState{}
	}
	st := m.modelEditors[target]
	if st == nil {
		st = &modelEditorState{}
		m.modelEditors[target] = st
	}
	return st
}

func (m *Model) invalidateModelEditors() {
	m.mu.Lock()
	m.modelEditorGen++
	m.mu.Unlock()
}

// modelEditorSyncKey uses the reset generation rather than cfgFormGen:
// cfgFormGen also advances on healthy config reads, which must not wipe a
// source change that is waiting for its model list.
func (m *Model) modelEditorSyncKey(fixedSource, current string) string {
	m.mu.Lock()
	editorGen := m.modelEditorGen
	m.mu.Unlock()
	return fmt.Sprintf("%d\x00%s\x00%s", editorGen, fixedSource, current)
}

func (m *Model) setModelSection(tab int) {
	m.mu.Lock()
	if m.modelTab != tab {
		m.modelTab = tab
		m.modelEditorGen++
	}
	m.mu.Unlock()
}

func orderProviderNames(providers []string) []string {
	ordered := make([]string, 0, len(providers))
	for _, name := range providers {
		if name == store.LocalMagpieProviderName {
			ordered = append(ordered, name)
		}
	}
	for _, name := range providers {
		if name != store.LocalMagpieProviderName {
			ordered = append(ordered, name)
		}
	}
	return ordered
}

func (m *Model) orderedProviderNames() []string {
	return orderProviderNames(m.providerNames())
}

func filterModelIDs(models []llm.ProviderModel, query string) []string {
	q := strings.ToLower(strings.TrimSpace(query))
	seen := map[string]bool{}
	var starts, contains []string
	add := func(dst *[]string, id string) {
		if seen[id] {
			return
		}
		seen[id] = true
		*dst = append(*dst, id)
	}
	for _, model := range models {
		id := model.ID
		if id == "" {
			continue
		}
		if q == "" {
			add(&starts, id)
			continue
		}
		lower := strings.ToLower(id)
		switch {
		case strings.HasPrefix(lower, q):
			add(&starts, id)
		case strings.Contains(lower, q):
			add(&contains, id)
		}
	}
	return append(starts, contains...)
}

// modelSelectionEditor is the single model picker shared by the default-model
// page and provider management. The text input holds unconfirmed edits; only
// the explicit choose action (candidate click or confirm) calls chooseModel
// and touches cfgForm.
func (m *Model) modelSelectionEditor(c *ui.Context, pal palette, target, fixedSource, current string, showSource bool, apply func(string)) *modelEditorState {
	statuses, _ := m.providerStateSnapshot()
	providers := m.orderedProviderNames()
	currentProvider, currentModelID, isPool := splitSelectionWithPools(m.cfgForm.Providers, m.cfgForm.Pools, statuses, m.cfgBase.AllowLocalMagpie, current)
	committedSource := currentProvider
	committedText := currentModelID
	if isPool {
		committedText = ""
	}
	if fixedSource != "" {
		committedSource = fixedSource
		if isPool || currentProvider != fixedSource {
			committedText = ""
		}
	}
	syncKey := m.modelEditorSyncKey(fixedSource, current)
	st := m.modelEditor(target)
	if st.synced != syncKey {
		st.synced = syncKey
		st.source = committedSource
		st.text = committedText
	}
	if fixedSource != "" {
		st.source = fixedSource
	} else if !containsString(providers, st.source) {
		if containsString(providers, committedSource) {
			st.source = committedSource
		} else if len(providers) > 0 {
			st.source = providers[0]
		} else {
			st.source = ""
		}
		st.text = ""
	}

	if showSource && len(providers) > 0 {
		ui.Row(c).FillWidth().Gap(8).AlignItems(ui.End).Wrap().Children(func() {
			ui.Column(c).Grow(1).MinWidth(180).Gap(4).Children(func() {
				source := st.source
				sel := ui.Select(c, &source, providers).FillWidth().Label(m.Text("modelProvider"))
				if sel.Changed() && containsString(providers, source) && source != st.source {
					st.source = source
					st.text = ""
				}
			})
		})
	}
	if st.source != "" {
		m.ensureProviderModels(st.source, false)
	}
	models, modelsErr, loading := []llm.ProviderModel(nil), error(nil), false
	if st.source != "" {
		models, modelsErr, loading = m.providerModelsSnapshot(st.source)
	}
	allOptions := make([]string, 0, len(models))
	for _, model := range models {
		if model.ID != "" {
			allOptions = append(allOptions, model.ID)
		}
	}

	sourceCommittedText := ""
	if st.source == committedSource {
		sourceCommittedText = committedText
	}

	ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
		ui.Spacer(c)
		if st.source != "" && uiButtonSmall(c, m.Text("providerFetchModels"), btnSecondary).Clicked() {
			m.ensureProviderModels(st.source, true)
		}
	})

	confirm := ""
	var input ui.Element
	ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Wrap().Children(func() {
		input = uiField(c, "", &st.text, "model-id")
		input = input.Label(m.Text("modelID")).OnTextKey(func(k ui.TextKey) bool {
			if k.Key != ui.KeyEscape || k.Mods != 0 {
				return false
			}
			if fixedSource != "" {
				st.source = fixedSource
			} else if containsString(providers, committedSource) {
				st.source = committedSource
			} else if len(providers) > 0 {
				st.source = providers[0]
			}
			if st.source == committedSource {
				st.text = committedText
			} else {
				st.text = ""
			}
			k.SetText(st.text)
			return true
		})
		_ = input.Changed()
		if input.Submitted() && strings.TrimSpace(st.text) != "" {
			confirm = strings.TrimSpace(st.text)
		}
		btnVar := btnPrimary
		if len(allOptions) > 0 {
			btnVar = btnSecondary
		}
		if uiButtonSmall(c, m.Text("providerSetDefaultModel"), btnVar).Clicked() && strings.TrimSpace(st.text) != "" {
			confirm = strings.TrimSpace(st.text)
		}
	})
	if confirm != "" {
		m.chooseModel(target, st.source, confirm, apply)
		committedSource = st.source
		committedText = strings.TrimSpace(st.text)
		sourceCommittedText = committedText
	}

	trimmed := strings.TrimSpace(st.text)
	filtered := filterModelIDs(models, trimmed)
	ui.Text(c, m.Text("manualModelInputHint")).FontSize(12).TextColor(pal.TextMuted)
	if loading {
		ui.Text(c, m.Text("modelLoading")).FontSize(12).TextColor(pal.TextMuted)
	}
	if !loading && modelsErr != nil {
		ui.Text(c, m.friendlyModelsError(modelsErr)).FontSize(12).TextColor(pal.Danger).MaxLines(3)
	}
	if !loading && modelsErr == nil && len(filtered) == 0 {
		ui.Text(c, m.Text("modelNoMatches")).FontSize(12).TextColor(pal.TextMuted).MaxLines(2)
	}
	focused := input.Focused()
	showCandidates := len(filtered) > 0 && (focused || st.source != committedSource || sourceCommittedText == "" || trimmed != strings.TrimSpace(sourceCommittedText))
	if showCandidates {
		ui.Column(c).FillWidth().Gap(4).Children(func() {
			ui.Text(c, m.Text("modelCandidates")).FontSize(12).Bold().TextColor(pal.TextMuted)
			ui.Row(c).FillWidth().Wrap().Gap(6).Children(func() {
				for _, id := range filtered {
					id := id
					if uiButtonChoice(c, id, id == trimmed).Clicked() {
						m.chooseModel(target, st.source, id, apply)
						committedSource = st.source
						committedText = id
						sourceCommittedText = id
					}
				}
			})
		})
	}
	if sourceCommittedText != "" {
		for _, model := range models {
			if model.ID == sourceCommittedText && model.ContextWindow > 0 {
				ui.Text(c, fmt.Sprintf(m.Text("modelContextWindow"), model.ContextWindow)).FontSize(12).TextColor(pal.TextMuted)
				break
			}
		}
	}
	return st
}

func (m *Model) renderInvalidModelSelection(c *ui.Context, pal palette, selection string, statuses []api.ProviderStatus) {
	if selection == "" || validModelOrPoolSelectionLocal(m.cfgForm.Providers, m.cfgForm.Pools, statuses, m.cfgBase.AllowLocalMagpie, selection) {
		return
	}
	if store.IsPoolSyntax(selection) {
		badProvider := "(pool)"
		if name, ok := store.ParsePoolRef(selection); ok && strings.TrimSpace(name) != "" {
			badProvider = name
		}
		ui.Column(c).FillWidth().Padding(8, 10, 8, 10).Gap(6).Background(pal.SurfaceMuted).Radius(6).Children(func() {
			ui.Text(c, fmt.Sprintf(m.Text("invalidModelSelection"), selection, badProvider)).FontSize(12).Bold().TextColor(pal.Danger).MaxLines(3)
		})
		return
	}
	badProvider, _, err := llm.ParseModelSelection(selection)
	if err != nil || badProvider == "" {
		badProvider = "(invalid)"
	}
	ui.Column(c).FillWidth().Padding(8, 10, 8, 10).Gap(6).Background(pal.SurfaceMuted).Radius(6).Children(func() {
		ui.Text(c, fmt.Sprintf(m.Text("invalidModelSelection"), selection, badProvider)).FontSize(12).Bold().TextColor(pal.Danger).MaxLines(3)
		var fixCandidates []string
		for _, provider := range m.orderedProviderNames() {
			m.ensureProviderModels(provider, false)
			models, _, _ := m.providerModelsSnapshot(provider)
			for _, model := range models {
				if model.ID == selection {
					fixCandidates = append(fixCandidates, llm.FormatModelSelection(provider, selection))
				}
			}
		}
		if len(fixCandidates) == 0 {
			return
		}
		ui.Row(c).FillWidth().AlignItems(ui.Center).Wrap().Gap(8).Children(func() {
			for _, fixed := range fixCandidates {
				fixed := fixed
				if uiButtonSmall(c, fmt.Sprintf(m.Text("fixModelSelection"), fixed), btnPrimary).Clicked() {
					m.cfgForm.Model = fixed
					m.stageConfigEdit()
				}
			}
		})
	})
}

func (m *Model) configModelDefaultSection(c *ui.Context, pal palette) {
	m.ensureProviderStatuses()
	statuses, statusErr := m.providerStateSnapshot()
	providers := m.orderedProviderNames()
	selection := strings.TrimSpace(m.cfgForm.Model)
	m.renderInvalidModelSelection(c, pal, selection, statuses)

	ui.Column(c).FillWidth().Padding(14, 16, 14, 16).Gap(10).Draw(func(p *ui.Painter, r ui.Rect) {
		drawPanel(p, r, pal.Surface, pal.Border)
	}).Children(func() {
		ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Wrap().Children(func() {
			ui.Text(c, m.Text("defaultModelSec")).FontSize(13.5).Bold().TextColor(pal.Text)
			if uiButtonSmall(c, m.Text("noticeRepairRoutes"), btnSecondary).Clicked() {
				m.jumpToConfigField("routes")
			}
			if m.cfgForm.Model != m.cfgBase.Model {
				uiBadge(c, m.Text("cfgPendingConfigTag"), toneWarning)
			}
		})
		if len(providers) == 0 {
			if !m.providerStatusReady() && statusErr == nil {
				ui.Text(c, m.Text("modelLoading")).FontSize(12).TextColor(pal.TextMuted)
				return
			}
			if statusErr != nil {
				ui.Text(c, m.friendlyStatusError(statusErr)).FontSize(12).TextColor(pal.Danger).MaxLines(3)
			}
			ui.Text(c, m.Text("defaultModelEmptyGuide")).FontSize(12).TextColor(pal.TextMuted).MaxLines(3)
			if uiButtonSmall(c, m.Text("modelConnectAction"), btnPrimary).AlignSelf(ui.Start).Clicked() {
				m.setModelSection(modelsProviders)
			}
			return
		}
		if store.IsPoolSyntax(selection) {
			poolLabel := selection
			if name, ok := store.ParsePoolRef(selection); ok {
				poolLabel = "@" + name
				if _, exact, found := store.LookupPool(m.cfgForm.Pools, name); found {
					poolLabel = "@" + exact
				}
			}
			ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Wrap().Children(func() {
				ui.Text(c, m.Text("defaultModelPoolCurrent")).FontSize(12).Bold().TextColor(pal.TextMuted)
				uiCodeChip(c, poolLabel)
				ui.Spacer(c)
				if uiButtonSmall(c, m.Text("modelPoolManage"), btnSecondary).Clicked() {
					m.setModelSection(modelsPools)
				}
			})
		}
		editor := m.modelSelectionEditor(c, pal, modelsDefaultEditorTarget, "", selection, true, func(next string) {
			m.cfgForm.Model = next
			m.stageConfigEdit()
		})
		if selection != "" && !store.IsPoolSyntax(selection) {
			committedProvider, committedModelID, _ := splitSelectionWithPools(m.cfgForm.Providers, m.cfgForm.Pools, statuses, m.cfgBase.AllowLocalMagpie, selection)
			if editor == nil || editor.source == committedProvider {
				m.configPerModelConcurrencySection(c, pal, selection, committedModelID)
			}
		}
	})
}
