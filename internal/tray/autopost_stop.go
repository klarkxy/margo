package tray

import (
	"context"
	"errors"
	"fmt"
	"net/http"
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
func (m *Model) canStopAutoPostLocked(revision string) bool {
	return m.status.APIVersion >= 2 && m.configReady && !m.configRepair &&
		m.configLoadErrorLocked() == nil && len(m.configSnap.Issues) == 0 && m.configSnap.Config.Watch.AutoPost &&
		revision != "" && revision == m.configSnap.Revision && len(m.unknownConfigKeys) == 0
}

func (m *Model) prepareStopAutoPost() func(context.Context) error {
	unknownKeys := m.Text("unknownKeysWarn")
	m.mu.Lock()
	if m.confirmAutoPost != nil || m.confirmReload || m.cfgSaveInFlight > 0 || m.autoPostStopPendingLocked() {
		m.mu.Unlock()
		return nil
	}
	if !m.cfgBase.Watch.AutoPost || m.cfgRecovery || !m.canStopAutoPostLocked(m.cfgRevision) || m.pendingCfg != nil && m.pendingCfg.explicit {
		m.stopAutoPostErr = store.ErrConfigConflict
		if len(m.unknownConfigKeys) > 0 {
			m.stopAutoPostErr = fmt.Errorf(unknownKeys, m.unknownConfigKeys[0].Path)
		}
		m.mu.Unlock()
		return nil
	}
	m.mu.Unlock()
	next := m.cfgBase
	next.Watch.AutoPost = false
	save := m.prepareConfigWrite(next, m.cfgRevision, configWrite{stopAutoPost: true})
	return func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		return save(ctx)
	}
}

func (m *Model) autoPostControls(c *ui.Context, on bool) {
	colors := pal(c)
	m.mu.Lock()
	err := m.stopAutoPostErr
	stopping := m.autoPostStopPendingLocked()
	legacy := m.status.APIVersion < 2
	m.mu.Unlock()
	var apiErr *api.Error
	if errors.As(err, &apiErr) && (apiErr.Status == http.StatusNotFound || apiErr.Status == http.StatusMethodNotAllowed) {
		legacy = true
	}
	if on && !legacy {
		ui.Row(c).FillWidth().Gap(8).Wrap().AlignItems(ui.Center).Children(func() {
			uiBadge(c, m.Text("topAutoPostOn"), toneWarning)
			ui.Spacer(c)
			label := m.Text("cfgStopAutoPost")
			if stopping {
				label = m.Text("cfgAutoPostSaving")
			}
			if uiButton(c, label, btnDanger).Disabled(m.configSaveInFlight() || m.cfgRecovery).Clicked() {
				if action := m.prepareStopAutoPost(); action != nil {
					m.Run(action)
				}
			}
		})
		ui.Text(c, m.Text("cfgStopAutoPostHint")).FontSize(12).TextColor(colors.TextMuted)
		if err != nil {
			ui.Text(c, fmt.Sprintf(m.Text("cfgStopAutoPostFailed"), firstLine(err.Error()))).FontSize(12).Bold().TextColor(colors.Danger)
			if uiButtonSmall(c, m.Text("cfgReload"), btnSecondary).Disabled(m.configSaveInFlight()).Clicked() {
				if action := m.requestConfigReload(); action != nil {
					m.Run(action)
				}
			}
		}
		return
	}
	// Legacy daemons keep the original explicit Apply path. Enabling always
	// goes through the identity, inventory and revision confirmation.
	value := on
	if on && legacy {
		value = m.cfgForm.WatchAutoPost
		ui.Text(c, m.Text("cfgStopAutoPostLegacy")).FontSize(12).TextColor(colors.TextMuted)
	}
	if uiSwitch(c, &value, m.Text("cfgAutoPost")).Changed() && !m.configSaveInFlight() {
		if value && !on {
			if action := m.prepareAutoPostConfirmation(); action != nil {
				m.Run(action)
			}
		} else {
			m.cfgForm.WatchAutoPost = value
			m.stageConfigEdit()
		}
	}
	if on && !m.cfgForm.WatchAutoPost {
		ui.Text(c, m.Text("cfgAutoPostPendingOff")).FontSize(12).Bold().TextColor(colors.Danger).MaxLines(3)
	}
}
