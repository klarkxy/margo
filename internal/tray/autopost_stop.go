package tray

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/store"
)

func (m *Model) autoPostStopPendingLocked() bool {
	return m.stopAutoPostBusy || m.pendingCfg != nil && m.pendingCfg.disabledAutoPost
}

// The v2 config PUT is conditional on the exact saved revision. Never use
// repair mode, a different save's tip, or a draft as the source for a stop.
func (m *Model) stopAutoPostBlockerLocked(revision string) error {
	if err := m.configLoadErrorLocked(); err != nil {
		return err
	}
	if len(m.unknownConfigKeys) > 0 {
		return fmt.Errorf("%w: %s", store.ErrInvalidConfig, m.unknownConfigKeys[0].Path)
	}
	if len(m.configSnap.Issues) > 0 {
		issue := m.configSnap.Issues[0]
		return fmt.Errorf("%w: %s: %s", store.ErrInvalidConfig, issue.Field, issue.Message)
	}
	if m.configRepair || m.status.APIVersion < 2 || !m.configReady {
		return store.ErrInvalidConfig
	}
	if !m.configSnap.Config.AnyAutoPostEnabled() || revision == "" || revision != m.configSnap.Revision {
		return store.ErrConfigConflict
	}
	return nil
}

// Compare the expected v2 wire representation. The PUT handler trims repository
// names, and omitempty drops empty optional collections. In particular,
// watch.authors is not optional: [] and null select different policies.
func confirmsAutoPostStop(snap api.ConfigSnapshot, expected store.Config) bool {
	if snap.Revision == "" || snap.Config.AnyAutoPostEnabled() || len(snap.Issues) != 0 ||
		snap.ActiveRevision != "" && snap.ActiveRevision != snap.Revision {
		return false
	}
	expected.Repos = store.CloneRepos(expected.Repos)
	for i := range expected.Repos {
		expected.Repos[i].Name = strings.TrimSpace(expected.Repos[i].Name)
	}
	want, err := json.Marshal(expected)
	if err != nil {
		return false
	}
	got, err := json.Marshal(snap.Config)
	return err == nil && bytes.Equal(got, want)
}

func (m *Model) prepareStopAutoPost() func(context.Context) error {
	m.mu.Lock()
	if m.confirmAutoPost != nil || m.confirmReload || m.cfgReloads > 0 || m.configSaveInFlightLocked() {
		m.mu.Unlock()
		return nil
	}
	if err := m.stopAutoPostBlockerLocked(m.cfgRevision); err != nil {
		m.stopAutoPostErr = err
		m.mu.Unlock()
		return nil
	}
	if !m.cfgBase.AnyAutoPostEnabled() || m.cfgRecovery || m.pendingCfg != nil && m.pendingCfg.explicit {
		m.stopAutoPostErr = store.ErrConfigConflict
		m.mu.Unlock()
		return nil
	}
	m.mu.Unlock()
	next := m.cfgBase
	next.Repos = store.CloneRepos(m.cfgBase.Repos)
	next.Routes = store.CloneRoutes(m.cfgBase.Routes)
	next.DisableAllAutoPost()
	save := m.prepareConfigWrite(next, m.cfgRevision, configWrite{stopAutoPost: true})
	return func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		return save(ctx)
	}
}

func (m *Model) autoPostControls(c *ui.Context, globalOn, anyOn bool) {
	colors := pal(c)
	m.mu.Lock()
	err := m.stopAutoPostErr
	stopping := m.autoPostStopPendingLocked()
	legacy := m.status.APIVersion < 2
	reloading := m.cfgReloads > 0
	repair := m.configRepair || m.cfgRecovery
	issues, unknown := m.configSnap.Issues, m.unknownConfigKeys
	m.mu.Unlock()
	var apiErr *api.Error
	if errors.As(err, &apiErr) && (apiErr.Status == http.StatusNotFound || apiErr.Status == http.StatusMethodNotAllowed) {
		legacy = true
	}
	blocked := legacy || repair || len(issues) > 0 || len(unknown) > 0
	if anyOn && !blocked {
		ui.Row(c).FillWidth().Gap(8).Wrap().AlignItems(ui.Center).Children(func() {
			uiBadge(c, m.Text("topAutoPostOn"), toneWarning)
			ui.Spacer(c)
			label := m.Text("cfgStopAutoPost")
			if stopping {
				label = m.Text("cfgAutoPostSaving")
			}
			if uiButton(c, label, btnDanger).Disabled(m.configSaveInFlight() || reloading).Clicked() {
				if action := m.prepareStopAutoPost(); action != nil {
					m.Run(action)
				}
			}
		})
		ui.Text(c, m.Text("cfgStopAutoPostHint")).FontSize(12).TextColor(colors.TextMuted)
		if err != nil {
			ui.Text(c, fmt.Sprintf(m.Text("cfgStopAutoPostFailed"), firstLine(err.Error()))).FontSize(12).Bold().TextColor(colors.Danger)
			if uiButtonSmall(c, m.Text("cfgReload"), btnSecondary).AlignSelf(ui.Start).Disabled(m.configSaveInFlight() || reloading).Clicked() {
				if action := m.requestConfigReload(); action != nil {
					m.Run(action)
				}
			}
		}
		if globalOn {
			return
		}
	}
	// A typed stop cannot safely overwrite a broken or unknown configuration.
	// Keep a staged off switch so a repair need not save auto-post as enabled.
	value := globalOn
	if anyOn && blocked {
		value = m.cfgForm.anyAutoPostEnabled()
		hint := m.Text("cfgStopAutoPostLegacy")
		switch {
		case len(unknown) > 0:
			hint = fmt.Sprintf(m.Text("cfgStopAutoPostUnknown"), unknown[0].Path)
		case len(issues) > 0:
			hint = m.Text("cfgStopAutoPostRepair") + " " + issues[0].Field + ": " + firstLine(issues[0].Message)
		case repair:
			hint = m.Text("cfgStopAutoPostRepair")
		}
		ui.Text(c, hint).FontSize(12).TextColor(colors.TextMuted)
	}
	if uiSwitch(c, &value, m.Text("cfgAutoPost")).Changed() && !m.configSaveInFlight() {
		if value && !globalOn {
			if action := m.prepareAutoPostConfirmation(); action != nil {
				m.Run(action)
			}
		} else {
			if anyOn && blocked && !value {
				m.cfgForm.WatchAutoPost = false
				for i := range m.cfgForm.Repos {
					if m.cfgForm.Repos[i].AutoPost != nil && *m.cfgForm.Repos[i].AutoPost {
						m.cfgForm.Repos[i].AutoPost = nil
					}
				}
				for i := range m.cfgForm.Routes {
					if m.cfgForm.Routes[i].AutoPost != nil && *m.cfgForm.Routes[i].AutoPost {
						m.cfgForm.Routes[i].AutoPost = nil
					}
				}
			} else {
				m.cfgForm.WatchAutoPost = value
			}
			m.stageConfigEdit()
		}
	}
	if (globalOn && !m.cfgForm.WatchAutoPost) || (anyOn && blocked && !m.cfgForm.anyAutoPostEnabled()) {
		ui.Text(c, m.Text("cfgAutoPostPendingOff")).FontSize(12).Bold().TextColor(colors.Danger).MaxLines(3)
	}
}

func (f configForm) anyAutoPostEnabled() bool {
	if f.WatchAutoPost {
		return true
	}
	for _, r := range f.Repos {
		if r.AutoPost != nil && *r.AutoPost && store.ValidRepoName(r.Name) {
			return true
		}
	}
	for _, r := range f.Routes {
		if r.AutoPost != nil && *r.AutoPost {
			return true
		}
	}
	return false
}
