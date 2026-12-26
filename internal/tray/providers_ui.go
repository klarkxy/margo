package tray

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/providerurl"
	"github.com/klarkxy/margo/internal/store"
)

func (m *Model) providerStatusReady() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.providerStatusLoaded && !m.providerStatusLoading
}

func providerConfigured(providers []store.ProviderConfig, name string) bool {
	for _, provider := range providers {
		if provider.Name == name {
			return true
		}
	}
	return false
}

func providerAvailable(providers []store.ProviderConfig, statuses []api.ProviderStatus, allowLocalMagpie bool, name string) bool {
	if providerConfigured(providers, name) {
		return true
	}
	if len(providers) == 0 && name == store.LocalMagpieProviderName {
		if allowLocalMagpie {
			return true
		}
		for _, status := range statuses {
			if status.Name == store.LocalMagpieProviderName && status.KeySource == "magpie" {
				return true
			}
		}
	}
	return false
}

func validModelSelectionLocal(providers []store.ProviderConfig, statuses []api.ProviderStatus, allowLocalMagpie bool, selection string) bool {
	provider, _, err := llm.ParseModelSelection(selection)
	if err != nil || provider == "" {
		return err == nil
	}
	return providerAvailable(providers, statuses, allowLocalMagpie, provider)
}

func splitSelectionDefault(providers []store.ProviderConfig, statuses []api.ProviderStatus, allowLocalMagpie bool, selection string) (string, string) {
	trimmed := strings.TrimSpace(selection)
	provider, modelID, err := llm.ParseModelSelection(trimmed)
	if err != nil {
		provider, modelID = "", trimmed
	}
	if provider != "" && !providerAvailable(providers, statuses, allowLocalMagpie, provider) {
		provider, modelID = "", trimmed
	}
	if provider == "" {
		if len(providers) > 0 {
			provider = providers[0].Name
		} else {
			for _, status := range statuses {
				if status.Name == store.LocalMagpieProviderName {
					provider = status.Name
					break
				}
			}
		}
	}
	return provider, modelID
}

func containsString(list []string, target string) bool {
	for _, item := range list {
		if item == target {
			return true
		}
	}
	return false
}

func (m *Model) providerStateSnapshot() ([]api.ProviderStatus, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]api.ProviderStatus(nil), m.providerStatuses...), m.providerStatusesErr
}

func (m *Model) ensureProviderStatuses() {
	m.loadProviderStatuses(false)
}

func (m *Model) refreshProviderStatuses() {
	m.loadProviderStatuses(true)
}

// This is a passive local read. Unlike Run, it must not clear action errors
// or trigger a refresh of the entire inbox every time a status is loaded.
func (m *Model) loadProviderStatuses(force bool) {
	m.mu.Lock()
	if !force && (m.providerStatusLoaded || m.providerStatusLoading) {
		m.mu.Unlock()
		return
	}
	m.providerStatusLoading = true
	m.providerStatusGen++
	gen := m.providerStatusGen
	m.mu.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), refreshTimeout)
		defer cancel()
		statuses, err := m.client.Providers(ctx)
		m.mu.Lock()
		if m.providerStatusGen != gen {
			m.mu.Unlock()
			return
		}
		m.providerStatusLoading = false
		m.providerStatusLoaded = true
		m.providerStatuses = statuses
		m.providerStatusesErr = err
		m.mu.Unlock()
		if m.Redraw != nil {
			m.Redraw()
		}
	}()
}

func (m *Model) consumeProviderUIUpdates() (string, []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	// If the save arrived after syncConfigFormUI in this frame, select the
	// provider next frame, when its row (and key retry, if needed) exists.
	var added string
	if m.providerAddLastName != "" && providerConfigured(m.cfgForm.Providers, m.providerAddLastName) {
		added = m.providerAddLastName
		m.providerAddLastName = ""
	}
	var savedKeys []string
	if len(m.providerKeySaved) > 0 {
		savedKeys = make([]string, 0, len(m.providerKeySaved))
		for name := range m.providerKeySaved {
			savedKeys = append(savedKeys, name)
		}
		clear(m.providerKeySaved)
	}
	return added, savedKeys
}

func (m *Model) clearProviderRuntimeCacheLocked(name string) {
	delete(m.providerModelCache, name)
	delete(m.providerModelErrs, name)
	delete(m.providerModelRequested, name)
	delete(m.providerModelLoading, name)
	if m.providerModelGen == nil {
		m.providerModelGen = map[string]uint64{}
	}
	m.providerModelGen[name]++
	prefix := name + "\x00"
	if m.modelProbeGen == nil {
		m.modelProbeGen = map[string]uint64{}
	}
	for key := range m.modelProbeResults {
		if strings.HasPrefix(key, prefix) {
			delete(m.modelProbeResults, key)
			delete(m.modelProbeSelected, key)
			delete(m.modelProbeErrs, key)
			delete(m.modelProbeRunning, key)
			m.modelProbeGen[key]++
		}
	}
	for key := range m.modelProbeRunning {
		if strings.HasPrefix(key, prefix) {
			delete(m.modelProbeRunning, key)
			delete(m.modelProbeErrs, key)
			m.modelProbeGen[key]++
		}
	}
	m.providerStatusLoaded = false
	m.providerStatusLoading = false
	m.providerStatusGen++
}

func (m *Model) providerStatus(name string) (api.ProviderStatus, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.providerStatusLocked(name)
}

func (m *Model) providerStatusLocked(name string) (api.ProviderStatus, bool) {
	for _, status := range m.providerStatuses {
		if status.Name == name {
			return status, true
		}
	}
	return api.ProviderStatus{}, false
}

func (m *Model) providerAddressEditable(name string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	status, ok := m.providerStatusLocked(name)
	return ok && m.providerStatusLoaded && !m.providerStatusLoading && m.providerStatusesErr == nil &&
		!m.providerKeySaving[name] && status.KeyStoreError == "" && status.KeySource != "keyring"
}

func (m *Model) providerNames() []string {
	names := make([]string, 0, len(m.cfgForm.Providers)+1)
	for _, provider := range m.cfgForm.Providers {
		names = append(names, provider.Name)
	}
	if len(names) == 0 {
		if status, ok := m.providerStatus(store.LocalMagpieProviderName); ok && status.KeySource == "magpie" {
			names = append(names, status.Name)
		}
	}
	return names
}

func uniqueProviderName(providers []store.ProviderConfig, base string) string {
	used := make(map[string]bool, len(providers))
	for _, p := range providers {
		used[strings.ToLower(p.Name)] = true
	}
	name := base
	for n := 2; used[strings.ToLower(name)]; n++ {
		name = fmt.Sprintf("%s-%d", base, n)
	}
	return name
}

func isProviderTemplate(p store.ProviderConfig) bool {
	for _, template := range providerTemplates {
		if template.Name == store.LocalMagpieProviderName && p.Name != template.Name {
			continue
		}
		template.Name = p.Name
		if p == template {
			return true
		}
	}
	return false
}

// Reset both the bound value and the widget identity (including undo state).
func (m *Model) clearProviderSecrets() {
	m.providerAddKey = ""
	clear(m.providerKeyEditing)
	clear(m.providerKeyInputs)
	m.providerKeyGeneration++
}

func (m *Model) closeProviderAdd() {
	m.clearProviderSecrets()
	m.resetProviderAddError()
	m.customProvOpen = false
	m.providerAddTemplate = ""
	m.providerAddAdvanced = false
	m.cfgForm.NewProvName, m.cfgForm.NewProvProto, m.cfgForm.NewProvURL, m.cfgForm.NewProvKeyEnv = "", "", "", ""
}

func (m *Model) toggleProviderTemplate(template store.ProviderConfig) {
	closeOnly := m.customProvOpen && m.providerAddTemplate == template.Name
	m.closeProviderAdd()
	if closeOnly {
		return
	}
	m.customProvOpen = true
	m.providerAddTemplate = template.Name
	if template.Name != "" {
		m.cfgForm.NewProvName = uniqueProviderName(m.cfgForm.Providers, template.Name)
		m.cfgForm.NewProvProto = template.Protocol
		m.cfgForm.NewProvURL = template.BaseURL
		m.cfgForm.NewProvKeyEnv = template.APIKeyEnv
	}
}

func (m *Model) editProviderTarget() {
	m.clearProviderSecrets()
	m.cfgEditRev++
	m.resetProviderAddError()
}

func (m *Model) providerTargetApplied(target store.ProviderConfig) bool {
	for _, saved := range m.cfgBase.Providers {
		if saved.Name == target.Name && saved.BaseURL == target.BaseURL {
			return true
		}
	}
	return false
}

func (m *Model) providerAdding() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.providerAddingName != "" || m.providerAddLastName != ""
}

func (m *Model) resetProviderAddError() uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.providerAddErr = nil
	m.providerAddAttempt++
	return m.providerAddAttempt
}

func (m *Model) recordProviderAddError(attempt uint64, field string, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if attempt == m.providerAddAttempt {
		m.providerAddErr = fieldConfigError(field, err)
	}
}

func (m *Model) renderProviderAddError(c *ui.Context, key string) {
	colors := pal(c)
	m.mu.Lock()
	err, _ := m.providerAddErr.(*configFieldError)
	m.mu.Unlock()
	if err != nil && err.field == key {
		ui.Text(c, err.Error()).FontSize(12).TextColor(colors.Danger).MaxLines(3)
	}
}

func useLocalMagpie(name, key, keyEnv string) bool {
	return strings.TrimSpace(name) == store.LocalMagpieProviderName &&
		strings.TrimSpace(key) == "" && strings.TrimSpace(keyEnv) == ""
}

func (m *Model) addProviderWithOptionalKey() {
	if m.cfgDirty || m.configSaveInFlight() || m.providerAdding() {
		return
	}
	attempt := m.resetProviderAddError()
	provider := store.ProviderConfig{
		Name:      strings.TrimSpace(m.cfgForm.NewProvName),
		Protocol:  strings.TrimSpace(m.cfgForm.NewProvProto),
		BaseURL:   strings.TrimSpace(m.cfgForm.NewProvURL),
		APIKeyEnv: strings.TrimSpace(m.cfgForm.NewProvKeyEnv),
	}
	if provider.Name == "" || strings.Contains(provider.Name, "/") {
		m.recordProviderAddError(attempt, "provider.add.name", errors.New(m.Text("cfgProviderNameInvalid")))
		return
	}
	for _, existing := range m.cfgForm.Providers {
		if strings.EqualFold(existing.Name, provider.Name) {
			m.recordProviderAddError(attempt, "provider.add.name", fmt.Errorf("provider %q already exists", provider.Name))
			return
		}
	}
	if _, err := providerurl.Validate(provider.BaseURL); err != nil {
		m.recordProviderAddError(attempt, "provider.add.url", err)
		return
	}
	key := strings.TrimSpace(m.providerAddKey)
	// Provider onboarding writes only this provider and its separately stored key.
	cfg := m.cfgBase
	cfg.Providers = append(append([]store.ProviderConfig(nil), cfg.Providers...), provider)
	if useLocalMagpie(provider.Name, key, provider.APIKeyEnv) {
		cfg.AllowLocalMagpie = true
	}
	save := m.prepareConfigSave(cfg, m.cfgRevision)
	m.mu.Lock()
	m.providerAddingName = provider.Name
	m.mu.Unlock()
	m.Run(func(ctx context.Context) error {
		defer func() {
			m.mu.Lock()
			m.providerAddingName = ""
			m.mu.Unlock()
		}()
		if err := save(ctx); err != nil {
			m.recordProviderAddError(attempt, "provider.add", err)
			return err
		}
		// A superseded save can return nil without writing. Do not send a key
		// for a different provider that happens to have the same name.
		snap, _ := m.ConfigAndMetrics()
		if !slices.Contains(snap.Config.Providers, provider) {
			m.recordProviderAddError(attempt, "provider.add", store.ErrConfigConflict)
			return store.ErrConfigConflict
		}
		m.recordProviderKeyFailure(provider.Name, "")
		if key != "" {
			if _, err := m.client.SetProviderKey(ctx, provider.Name, key); err != nil {
				m.recordProviderKeyFailure(provider.Name, "cfgKeySaveFailed")
			}
		}
		m.mu.Lock()
		m.clearProviderRuntimeCacheLocked(provider.Name)
		m.providerAddLastName = provider.Name
		m.mu.Unlock()
		m.refreshProviderStatuses()
		return nil
	})
}

func (m *Model) removeProvider(index int) {
	if index < 0 || index >= len(m.cfgForm.Providers) {
		return
	}
	name := m.cfgForm.Providers[index].Name
	m.cfgForm.Providers = append(m.cfgForm.Providers[:index], m.cfgForm.Providers[index+1:]...)
	delete(m.providerKeyInputs, name)
	delete(m.providerKeyEditing, name)
	m.recordProviderKeyFailure(name, "")
	delete(m.cfgActiveFields, "provider.url."+name)
	delete(m.cfgActiveFields, "provider.env."+name)
	m.stageConfigEdit()
}

// Invalidate only applied provider changes, not edits to the settings draft.
func changedProviderRuntime(before, after []store.ProviderConfig, invalidate func(string)) {
	old := make(map[string]store.ProviderConfig, len(before))
	for _, p := range before {
		old[p.Name] = p
	}
	for _, p := range after {
		if previous, found := old[p.Name]; !found || previous != p {
			invalidate(p.Name)
		}
		delete(old, p.Name)
	}
	for name := range old {
		invalidate(name)
	}
}

// Only display a scoped result here; never echo the key or the response body.
func (m *Model) recordProviderKeyFailure(name, message string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.providerKeyFailures == nil {
		m.providerKeyFailures = map[string]string{}
	}
	if message == "" {
		delete(m.providerKeyFailures, name)
	} else {
		m.providerKeyFailures[name] = message
	}
}

func (m *Model) providerKeyFailure(name string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.providerKeyFailures[name]
}

func (m *Model) saveProviderKey(name, key string) {
	key = strings.TrimSpace(key)
	if key == "" {
		return
	}
	m.mu.Lock()
	if m.providerKeySaving[name] {
		m.mu.Unlock()
		return
	}
	m.providerKeySaving[name] = true
	m.mu.Unlock()
	m.recordProviderKeyFailure(name, "")
	m.Run(func(ctx context.Context) error {
		defer func() {
			m.mu.Lock()
			delete(m.providerKeySaving, name)
			m.mu.Unlock()
		}()
		if _, err := m.client.SetProviderKey(ctx, name, key); err != nil {
			m.recordProviderKeyFailure(name, "cfgKeySaveFailed")
			return nil
		}
		m.mu.Lock()
		m.providerKeySaved[name] = true
		m.clearProviderRuntimeCacheLocked(name)
		m.mu.Unlock()
		m.refreshProviderStatuses()
		return nil
	})
}

func (m *Model) deleteProviderKey(name string) {
	m.recordProviderKeyFailure(name, "")
	m.Run(func(ctx context.Context) error {
		if _, err := m.client.DeleteProviderKey(ctx, name); err != nil {
			m.recordProviderKeyFailure(name, "cfgKeyDeleteFailed")
			return nil
		}
		m.mu.Lock()
		m.clearProviderRuntimeCacheLocked(name)
		m.mu.Unlock()
		m.refreshProviderStatuses()
		return nil
	})
}

func (m *Model) providerModelsSnapshot(name string) ([]llm.ProviderModel, error, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]llm.ProviderModel(nil), m.providerModelCache[name]...), m.providerModelErrs[name], m.providerModelLoading[name]
}

func (m *Model) ensureProviderModels(name string, refresh bool) {
	if strings.TrimSpace(name) == "" {
		return
	}
	m.mu.Lock()
	requested := m.providerModelRequested[name]
	if requested && !refresh {
		m.mu.Unlock()
		return
	}
	if m.providerModelGen == nil {
		m.providerModelGen = map[string]uint64{}
	}
	m.providerModelGen[name]++
	gen := m.providerModelGen[name]
	m.providerModelRequested[name] = true
	m.providerModelLoading[name] = true
	m.providerModelErrs[name] = nil
	connectionGen := m.connectionGen
	m.mu.Unlock()
	// Listing models is a read. The local API client already bounds this
	// request. Run would clear the last action error and poll the whole
	// workbench again for each provider displayed.
	go func() {
		models, err := m.client.ProviderModels(context.Background(), name, refresh)
		m.mu.Lock()
		if m.providerModelGen[name] != gen {
			m.mu.Unlock()
			return
		}
		delete(m.providerModelLoading, name)
		m.providerModelCache[name] = models
		m.providerModelErrs[name] = err
		if m.online && connectionGen != m.connectionGen && isServiceConnectionError(err) {
			// A request can span an entire disconnect and reconnect, even
			// if the tray was online at both ends.
			delete(m.providerModelRequested, name)
		}
		m.mu.Unlock()
		if m.Redraw != nil {
			m.Redraw()
		}
	}()
}

func (m *Model) probeModel(provider, modelID string) {
	provider, modelID = strings.TrimSpace(provider), strings.TrimSpace(modelID)
	if provider == "" || modelID == "" {
		return
	}
	key := provider + "\x00" + modelID
	m.mu.Lock()
	if m.modelProbeRunning[key] {
		m.mu.Unlock()
		return
	}
	if m.modelProbeGen == nil {
		m.modelProbeGen = map[string]uint64{}
	}
	m.modelProbeGen[key]++
	gen := m.modelProbeGen[key]
	m.modelProbeRunning[key] = true
	m.modelProbeErrs[key] = nil
	m.mu.Unlock()
	m.Run(func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, 2*time.Minute+10*time.Second)
		defer cancel()
		results, selected, err := m.client.ProbeProvider(ctx, provider, modelID)
		m.mu.Lock()
		if m.modelProbeGen[key] == gen {
			delete(m.modelProbeRunning, key)
			m.modelProbeResults[key] = results
			m.modelProbeSelected[key] = selected
			m.modelProbeErrs[key] = err
		}
		m.mu.Unlock()
		return err
	})
}

func (m *Model) probeSnapshot(provider, modelID string) ([]store.DoctorResult, string, error, bool) {
	key := provider + "\x00" + modelID
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]store.DoctorResult(nil), m.modelProbeResults[key]...), m.modelProbeSelected[key], m.modelProbeErrs[key], m.modelProbeRunning[key]
}

func (m *Model) providerProtocolLabel(protocol string) string {
	if strings.TrimSpace(protocol) == "" {
		return m.Text("protocolAuto")
	}
	return protocol
}

func (m *Model) providerKeyStatusLines(status api.ProviderStatus, colors palette) (string, ui.Color, string) {
	extra := status.KeyStoreError
	switch status.KeySource {
	case "keyring":
		return m.Text("providerKeyStored"), colors.Success, extra
	case "env":
		return fmt.Sprintf(m.Text("providerKeyEnv"), status.APIKeyEnv), colors.Info, extra
	case "magpie":
		return m.Text("providerKeyMagpie"), colors.Success, extra
	case "none":
		if status.APIKeyEnv != "" && !status.EnvSet {
			return fmt.Sprintf(m.Text("providerKeyEnvMissing"), status.APIKeyEnv), colors.Danger, extra
		}
	}
	return m.Text("providerKeyMissing"), colors.TextMuted, extra
}

func (m *Model) providerConfigFor(name string) (store.ProviderConfig, bool) {
	for _, provider := range m.cfgForm.Providers {
		if provider.Name == name {
			return provider, true
		}
	}
	return store.ProviderConfig{Name: store.LocalMagpieProviderName}, name == store.LocalMagpieProviderName
}

func (m *Model) chooseModel(target, provider, modelID string, apply func(string)) {
	provider, modelID = strings.TrimSpace(provider), strings.TrimSpace(modelID)
	if provider == "" || modelID == "" {
		return
	}
	selection := llm.FormatModelSelection(provider, modelID)
	apply(selection)
	delete(m.modelPickerOpen, target)
	delete(m.modelPickerText, target)
	delete(m.modelPickerText, target+":manual")
	m.modelPickerText[target+":provider"] = provider
	m.modelPickerText[target+":current"] = selection
	if st := m.modelEditors[target]; st != nil {
		st.source = provider
		st.text = modelID
	}
}

func (m *Model) modelPicker(c *ui.Context, target, current string, compact bool, apply func(string)) {
	m.modelPickerWithOptions(c, target, current, compact, true, apply)
}

func (m *Model) modelPickerWithoutPools(c *ui.Context, target, current string, compact bool, apply func(string)) {
	m.modelPickerWithOptions(c, target, current, compact, false, apply)
}

func (m *Model) modelPickerWithOptions(c *ui.Context, target, current string, compact, allowPools bool, apply func(string)) {
	pal := pal(c)
	m.ensureProviderStatuses()
	statuses, _ := m.providerStateSnapshot()
	providers := m.providerNames()
	poolNames := sortedPoolNames(m.cfgForm.Pools)
	if allowPools && len(poolNames) > 0 {
		ui.Row(c).FillWidth().Wrap().Gap(6).AlignItems(ui.Center).Children(func() {
			ui.Text(c, m.Text("poolQuickPick")).FontSize(12).Bold().TextColor(pal.TextMuted)
			for _, poolName := range poolNames {
				ref := "@" + poolName
				if uiButtonChoice(c, ref, strings.EqualFold(strings.TrimSpace(current), ref)).Clicked() {
					m.choosePool(target, ref, apply)
				}
			}
		})
	}
	provider, modelID, _ := splitSelectionWithPools(m.cfgForm.Providers, m.cfgForm.Pools, statuses, m.cfgBase.AllowLocalMagpie, current)
	if len(providers) == 0 {
		ui.Text(c, m.Text("modelNoProviders")).FontSize(12).TextColor(pal.Danger)
		return
	}
	providerStateKey := target + ":provider"
	currentStateKey := target + ":current"
	if prev, ok := m.modelPickerText[currentStateKey]; !ok || prev != current {
		m.modelPickerText[currentStateKey] = current
		m.modelPickerText[providerStateKey] = provider
		m.modelPickerText[target] = modelID
		m.modelPickerText[target+":manual"] = modelID
	}
	providerChoice := m.modelPickerText[providerStateKey]
	if providerChoice == "" || !containsString(providers, providerChoice) {
		providerChoice = provider
		m.modelPickerText[providerStateKey] = providerChoice
		if providerChoice == provider {
			m.modelPickerText[target] = modelID
		} else {
			m.modelPickerText[target] = ""
		}
	}
	if !compact {
		ui.Column(c).FillWidth().Gap(4).Children(func() {
			ui.Text(c, m.Text("modelProvider")).FontSize(12).Bold().TextColor(pal.TextMuted)
			sel := ui.Select(c, &providerChoice, providers).FillWidth()
			if sel.Changed() {
				m.modelPickerText[providerStateKey] = providerChoice
				m.modelPickerText[target] = ""
			}
		})
	}
	if providerChoice == "" || !containsString(providers, providerChoice) {
		providerChoice = provider
	}
	m.ensureProviderModels(providerChoice, false)
	models, modelsErr, loading := m.providerModelsSnapshot(providerChoice)
	options := make([]string, 0, len(models))
	for _, model := range models {
		options = append(options, model.ID)
	}
	choice, hasChoice := m.modelPickerText[target]
	if !hasChoice {
		if providerChoice == provider {
			choice = modelID
		}
		m.modelPickerText[target] = choice
	}
	ui.Column(c).FillWidth().Gap(5).Children(func() {
		ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
			if !compact || len(options) == 0 {
				ui.Text(c, m.Text("modelID")).FontSize(12).Bold().TextColor(pal.TextMuted)
			}
			ui.Spacer(c)
			if uiButtonSmall(c, m.Text("refresh"), btnSecondary).Clicked() {
				m.ensureProviderModels(providerChoice, true)
			}
		})
		if compact {
			ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
				sel := ui.Select(c, &providerChoice, providers).Width(130)
				if sel.Changed() {
					m.modelPickerText[providerStateKey] = providerChoice
					m.modelPickerText[target] = ""
					choice = ""
				}
				if len(options) > 0 {
					box := ui.Combobox(c, &choice, options).Grow(1).Label(m.Text("modelID"))
					m.modelPickerText[target] = choice
					if box.Changed() {
						m.chooseModel(target, providerChoice, choice, apply)
					}
				} else if loading {
					ui.Text(c, m.Text("modelLoading")).FontSize(12).TextColor(pal.TextMuted)
				}
			})
		} else if len(options) > 0 {
			box := ui.Combobox(c, &choice, options).Grow(1).Label(m.Text("modelID"))
			m.modelPickerText[target] = choice
			if box.Changed() {
				m.chooseModel(target, providerChoice, choice, apply)
			}
		} else if loading {
			ui.Text(c, m.Text("modelLoading")).FontSize(12).TextColor(pal.TextMuted)
		}
		if modelsErr != nil {
			ui.Text(c, m.friendlyModelsError(modelsErr)).FontSize(12).TextColor(pal.Danger).MaxLines(3)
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
			if uiButtonSmall(c, m.Text("useModel"), btnVar).Clicked() && strings.TrimSpace(manual) != "" {
				m.chooseModel(target, providerChoice, manual, apply)
			}
		})
		for _, model := range models {
			if model.ID == modelID && model.ContextWindow > 0 {
				ui.Text(c, fmt.Sprintf(m.Text("modelContextWindow"), model.ContextWindow)).FontSize(12).TextColor(pal.TextMuted)
				break
			}
		}
	})
}

func (m *Model) friendlyModelsError(err error) string {
	if err == nil {
		return ""
	}
	var apiErr *api.Error
	if errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound {
		return m.Text("providerStatusNotFound")
	}
	line := strings.TrimSpace(firstLine(err.Error()))
	lower := strings.ToLower(line)
	switch {
	case strings.Contains(lower, "404") || strings.Contains(lower, "not found"):
		return m.Text("modelsErrNotFound")
	case strings.Contains(lower, "unauthorized") || strings.Contains(lower, "401") ||
		strings.Contains(lower, "forbidden") || strings.Contains(lower, "403") ||
		strings.Contains(lower, "api key") || strings.Contains(lower, "missing key"):
		return m.Text("modelsErrAuth")
	case strings.Contains(lower, "connection refused") || strings.Contains(lower, "no such host") ||
		strings.Contains(lower, "timeout") || strings.Contains(lower, "dial tcp"):
		return m.Text("modelsErrConnect")
	default:
		return line
	}
}

func (m *Model) friendlyStatusError(err error) string {
	if err == nil {
		return ""
	}
	line := strings.TrimSpace(firstLine(err.Error()))
	lower := strings.ToLower(line)
	if lower == "not found" || strings.Contains(lower, "404") {
		return m.Text("providerStatusNotFound")
	}
	return line
}

func (m *Model) providerIndexByName(name string) int {
	for i, provider := range m.cfgForm.Providers {
		if provider.Name == name {
			return i
		}
	}
	return -1
}

func (m *Model) resolveSelectedProvider(providers []string, defaultProvider string) string {
	if len(providers) == 0 {
		m.selectedProvider = ""
		return ""
	}
	if m.selectedProvider != "" && containsString(providers, m.selectedProvider) {
		return m.selectedProvider
	}
	if defaultProvider != "" && containsString(providers, defaultProvider) {
		m.selectedProvider = defaultProvider
		return defaultProvider
	}
	if containsString(providers, store.LocalMagpieProviderName) {
		m.selectedProvider = store.LocalMagpieProviderName
		return store.LocalMagpieProviderName
	}
	m.selectedProvider = providers[0]
	return providers[0]
}
