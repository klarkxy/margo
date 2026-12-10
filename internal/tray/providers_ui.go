package tray

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/store"
)

func providerConfigured(providers []store.ProviderConfig, name string) bool {
	for _, provider := range providers {
		if provider.Name == name {
			return true
		}
	}
	return false
}

func validModelSelectionLocal(providers []store.ProviderConfig, selection string) bool {
	provider, _, err := llm.ParseModelSelection(selection)
	if err != nil || provider == "" {
		return err == nil
	}
	return providerConfigured(providers, provider)
}

func splitSelectionDefault(providers []store.ProviderConfig, statuses []api.ProviderStatus, selection string) (string, string) {
	provider, modelID, err := llm.ParseModelSelection(strings.TrimSpace(selection))
	if err != nil {
		provider, modelID = "", strings.TrimSpace(selection)
	}
	if provider != "" && !providerConfigured(providers, provider) {
		provider, modelID = "", strings.TrimSpace(selection)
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

func (m *Model) providerStateSnapshot() ([]api.ProviderStatus, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]api.ProviderStatus(nil), m.providerStatuses...), m.providerStatusesErr
}

func (m *Model) ensureProviderStatuses() {
	m.mu.Lock()
	loaded := m.providerStatusLoaded
	m.mu.Unlock()
	if !loaded {
		m.refreshProviderStatuses()
	}
}

func (m *Model) refreshProviderStatuses() {
	m.Run(func(ctx context.Context) error {
		statuses, err := m.client.Providers(ctx)
		m.mu.Lock()
		m.providerStatusLoaded = true
		m.providerStatuses = statuses
		m.providerStatusesErr = err
		m.mu.Unlock()
		return err
	})
}

func (m *Model) providerStatus(name string) (api.ProviderStatus, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, status := range m.providerStatuses {
		if status.Name == name {
			return status, true
		}
	}
	return api.ProviderStatus{}, false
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

func (m *Model) addProviderWithOptionalKey() {
	provider := store.ProviderConfig{
		Name:      strings.TrimSpace(m.cfgForm.NewProvName),
		Protocol:  strings.TrimSpace(m.cfgForm.NewProvProto),
		BaseURL:   strings.TrimSpace(m.cfgForm.NewProvURL),
		APIKeyEnv: strings.TrimSpace(m.cfgForm.NewProvKeyEnv),
	}
	if provider.Name == "" {
		return
	}
	for _, existing := range m.cfgForm.Providers {
		if strings.EqualFold(existing.Name, provider.Name) {
			_ = m.record(fmt.Errorf("provider %q already exists", provider.Name))
			return
		}
	}
	m.mu.Lock()
	key := m.providerAddKey
	m.mu.Unlock()
	cfg, err := m.cfgForm.toConfig(m.cfgBase)
	if err != nil {
		_ = m.record(err)
		return
	}
	cfg.Providers = append(cfg.Providers, provider)
	save := m.prepareConfigSave(cfg, m.cfgRevision)
	m.Run(func(ctx context.Context) error {
		err := save(ctx)
		if err != nil {
			return err
		}
		if strings.TrimSpace(key) != "" {
			if _, err := m.client.SetProviderKey(ctx, provider.Name, key); err != nil {
				return m.record(err)
			}
		}
		m.mu.Lock()
		m.providerStatusLoaded = false
		m.providerModelRequested = map[string]bool{}
		m.providerAddDone = true
		m.mu.Unlock()
		m.refreshProviderStatuses()
		return nil
	})
}

func (m *Model) saveProviderKey(name, key string) {
	key = strings.TrimSpace(key)
	if key == "" {
		return
	}
	m.Run(func(ctx context.Context) error {
		_, err := m.client.SetProviderKey(ctx, name, key)
		m.mu.Lock()
		delete(m.providerKeyInputs, name)
		delete(m.providerKeyEditing, name)
		m.providerStatusLoaded = false
		m.mu.Unlock()
		m.refreshProviderStatuses()
		return err
	})
}

func (m *Model) deleteProviderKey(name string) {
	m.Run(func(ctx context.Context) error {
		_, err := m.client.DeleteProviderKey(ctx, name)
		m.mu.Lock()
		m.providerStatusLoaded = false
		m.mu.Unlock()
		m.refreshProviderStatuses()
		return err
	})
}

func (m *Model) providerModelsSnapshot(name string) ([]llm.ProviderModel, error, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]llm.ProviderModel(nil), m.providerModelCache[name]...), m.providerModelErrs[name], m.providerModelRequested[name]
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
	m.providerModelRequested[name] = true
	m.providerModelErrs[name] = nil
	m.mu.Unlock()
	m.Run(func(ctx context.Context) error {
		models, err := m.client.ProviderModels(ctx, name, refresh)
		m.mu.Lock()
		m.providerModelCache[name] = models
		m.providerModelErrs[name] = err
		m.mu.Unlock()
		return err
	})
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
	m.modelProbeRunning[key] = true
	m.modelProbeErrs[key] = nil
	m.mu.Unlock()
	m.Run(func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, 2*time.Minute+10*time.Second)
		defer cancel()
		results, selected, err := m.client.ProbeProvider(ctx, provider, modelID)
		m.mu.Lock()
		delete(m.modelProbeRunning, key)
		m.modelProbeResults[key] = results
		m.modelProbeSelected[key] = selected
		m.modelProbeErrs[key] = err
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

func (m *Model) providerKeyStatusLines(status api.ProviderStatus) (string, ui.Color, string) {
	extra := status.KeyStoreError
	switch status.KeySource {
	case "keyring":
		return m.Text("providerKeyStored"), dohnaLime, extra
	case "env":
		return fmt.Sprintf(m.Text("providerKeyEnv"), status.APIKeyEnv), dohnaCyan, extra
	case "magpie":
		return m.Text("providerKeyMagpie"), dohnaLime, extra
	case "none":
		if status.APIKeyEnv != "" && !status.EnvSet {
			return fmt.Sprintf(m.Text("providerKeyEnvMissing"), status.APIKeyEnv), dohnaCoral, extra
		}
	}
	return m.Text("providerKeyMissing"), dohnaPal(nil).Muted, extra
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
	apply(llm.FormatModelSelection(provider, modelID))
	m.mu.Lock()
	delete(m.modelPickerOpen, target)
	delete(m.modelPickerText, target)
	m.mu.Unlock()
	m.autoSaveForm()
}

func (m *Model) modelPicker(c *ui.Context, target, current string, compact bool, apply func(string)) {
	pal := dohnaPal(c)
	m.ensureProviderStatuses()
	statuses, _ := m.providerStateSnapshot()
	providers := m.providerNames()
	provider, modelID := splitSelectionDefault(m.cfgForm.Providers, statuses, current)
	if len(providers) == 0 {
		ui.Text(c, m.Text("modelNoProviders")).FontSize(11.5).TextColor(dohnaCoral)
		return
	}
	providerStateKey := target + ":provider"
	providerChoice := m.modelPickerText[providerStateKey]
	if providerChoice == "" {
		providerChoice = provider
		m.modelPickerText[providerStateKey] = providerChoice
	}
	if !compact {
		ui.Column(c).FillWidth().Gap(4).Children(func() {
			ui.Text(c, m.Text("modelProvider")).FontSize(11.5).Bold().TextColor(pal.Muted)
			sel := ui.Select(c, &providerChoice, providers).FillWidth()
			if sel.Changed() {
				m.modelPickerText[providerStateKey] = providerChoice
				delete(m.modelPickerText, target)
			}
		})
	}
	if providerChoice == "" {
		providerChoice = provider
	}
	m.ensureProviderModels(providerChoice, false)
	models, modelsErr, requested := m.providerModelsSnapshot(providerChoice)
	options := make([]string, 0, len(models))
	for _, model := range models {
		options = append(options, model.ID)
	}
	choice := m.modelPickerText[target]
	if choice == "" {
		choice = modelID
		m.modelPickerText[target] = choice
	}
	ui.Column(c).FillWidth().Gap(5).Children(func() {
		ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
			ui.Text(c, m.Text("modelID")).FontSize(11.5).Bold().TextColor(pal.Muted)
			ui.Spacer(c)
			if dohnaButtonSmall(c, m.Text("refresh"), variantSecondary).Clicked() {
				m.ensureProviderModels(providerChoice, true)
			}
		})
		if len(options) > 0 {
			combo := func() {
				box := ui.Combobox(c, &choice, options).Grow(1).Label(m.Text("modelID"))
				m.modelPickerText[target] = choice
				if box.Changed() {
					m.chooseModel(target, providerChoice, choice, apply)
				}
			}
			if compact {
				ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
					sel := ui.Select(c, &providerChoice, providers).Width(130)
					if sel.Changed() {
						m.modelPickerText[providerStateKey] = providerChoice
						delete(m.modelPickerText, target)
					}
					combo()
				})
			} else {
				combo()
			}
		} else if !requested {
			ui.Text(c, m.Text("modelLoading")).FontSize(11.5).TextColor(pal.Muted)
		}
		if modelsErr != nil {
			ui.Text(c, firstLine(modelsErr.Error())).FontSize(11.5).TextColor(dohnaCoral).MaxLines(3)
			manualKey := target + ":manual"
			manual := m.modelPickerText[manualKey]
			ui.Row(c).FillWidth().Gap(6).AlignItems(ui.End).Children(func() {
				field := dohnaField(c, m.Text("modelID"), &manual, "model-id")
				if field.Changed() {
					m.modelPickerText[manualKey] = manual
				}
				if dohnaButtonSmall(c, m.Text("useModel"), variantPrimary).Clicked() && strings.TrimSpace(manual) != "" {
					m.chooseModel(target, providerChoice, manual, apply)
				}
			})
		}
		for _, model := range models {
			if model.ID == modelID && model.ContextWindow > 0 {
				ui.Text(c, fmt.Sprintf(m.Text("modelContextWindow"), model.ContextWindow)).FontSize(10.5).TextColor(pal.Muted)
				break
			}
		}
	})
}
