package tray

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/store"
)

const durationUnits = "s / m / h"

type quotaUsage struct {
	used, current int
}

type tokenQuotaUsage struct {
	used, current int64
}

func (f *configForm) clearEmptyLimit(field string) {
	delete(f.emptyLimits, field)
	// A legacy config can fail projection even when untouched, so undo
	// must also match the original editor state for the raw comparison.
	if len(f.emptyLimits) == 0 {
		f.emptyLimits = nil
	}
}

// A blank stored value inherits the default. A user clearing the editor is
// still typing; only the reset button (or a supported zero) opts into default.
func (m *Model) limitTile(c *ui.Context, field, title string, value *string, original, fallback, unit, description string, options [][2]string, usage *quotaUsage) {
	colors := pal(c)
	label := m.Text(title)
	presetDefault := fallback
	if field == "timeout" {
		presetDefault = "0s"
	}
	selected := presetDefault
	if m.cfgForm.emptyLimits[field] {
		selected = ""
	}
	reset := false
	changed := uiChoiceTile(c, label, value, selected, "", options, func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Wrap().Gap(8).Children(func() {
			placeholder := fmt.Sprintf(m.Text("limitDefault"), fallback)
			if m.cfgForm.emptyLimits[field] {
				placeholder = m.Text("limitRequired")
			}
			input := uiField(c, "", value, placeholder).Label(label)
			m.focusConfigEditor(field, input)
			if input.Changed() {
				if strings.TrimSpace(*value) == "" {
					if m.cfgForm.emptyLimits == nil {
						m.cfgForm.emptyLimits = make(map[string]bool)
					}
					m.cfgForm.emptyLimits[field] = true
				} else {
					m.cfgForm.clearEmptyLimit(field)
				}
				m.stageConfigEdit()
			}
			ui.Text(c, unit).FontSize(12).TextColor(colors.TextMuted)
			reset = uiButtonSmall(c, m.Text("limitReset"), btnSecondary).Disabled(*value == "" && !m.cfgForm.emptyLimits[field]).Clicked()
		})
		if description != "" {
			ui.Text(c, description).FontSize(12).TextColor(colors.TextDim)
		}
		if usage != nil {
			m.quotaFeedback(c, field, *value, fallback, *usage)
		} else if zeroUsesDefault(field, strings.TrimSpace(*value)) {
			ui.Text(c, fmt.Sprintf(m.Text("limitDefault"), fallback)).FontSize(12).TextColor(colors.TextMuted)
		}
		m.configFieldError(c, field)
	})
	if reset {
		*value = ""
		m.cfgForm.clearEmptyLimit(field)
		m.stageConfigEdit()
	} else if changed {
		// A preset round trip restores the original provenance. Typing
		// the same literal in the editor still creates an explicit override.
		m.cfgForm.clearEmptyLimit(field)
		m.stagePresetEdit(value, original, presetDefault)
	}
}

func zeroUsesDefault(field, raw string) bool {
	switch field {
	case "idle_timeout", "timeout":
		d, err := time.ParseDuration(raw)
		return err == nil && d == 0
	case "concurrency", "worker_concurrency", "logs.keep_days":
		n, err := strconv.Atoi(raw)
		return err == nil && n == 0
	}
	return false
}

func (m *Model) quotaFeedback(c *ui.Context, field, value, fallback string, usage quotaUsage) {
	colors := pal(c)
	active := intToStr(usage.current)
	if active == "" {
		active = "–"
	}
	ui.Text(c, fmt.Sprintf(m.Text("limitUsage"), usage.used, active)).FontSize(12).TextColor(colors.TextMuted)
	if usage.current > 0 {
		uiMeter(c, float32(usage.used)/float32(usage.current), 180, 4).FillWidth()
	}
	n, err := parseOptInt(value, field)
	if err != nil || m.cfgForm.emptyLimits[field] {
		return
	}
	if n == 0 {
		n, _ = strconv.Atoi(fallback)
	}
	if usage.current != n {
		ui.Text(c, fmt.Sprintf(m.Text("limitCandidate"), n)).FontSize(12).Bold().TextColor(colors.Text)
	}
	if usage.used >= n {
		ui.Text(c, m.Text("limitWait")).FontSize(12).TextColor(colors.Warning)
	}
}

func tokenBudgetEqual(a, b string) bool {
	na, erra := store.ParseTokenCount(a)
	nb, errb := store.ParseTokenCount(b)
	if erra != nil || errb != nil {
		return strings.TrimSpace(a) == strings.TrimSpace(b)
	}
	return na == nb
}

func (m *Model) tokenLimitTile(c *ui.Context, field, title string, value *string, original int64, description string, options [][2]string, usage tokenQuotaUsage) {
	colors := pal(c)
	label := m.Text(title)
	origStr := formatEditableTokenBudget(original)
	cur := strings.TrimSpace(*value)
	if cur == "" && !m.cfgForm.emptyLimits[field] {
		cur = "0"
	}
	reset := false
	presetChanged := false
	ui.Column(c).
		Grow(1).
		MinWidth(240).
		Padding(12, 14, 12, 14).
		Gap(8).
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawPanel(p, r, colors.Surface, colors.Border)
		}).
		Children(func() {
			ui.Text(c, label).FontSize(12).Bold().TextColor(colors.TextMuted)
			ui.Row(c).FillWidth().Wrap().Gap(4).Children(func() {
				for _, opt := range options {
					selected := !m.cfgForm.emptyLimits[field] && tokenBudgetEqual(cur, opt[0])
					if uiButtonChoice(c, opt[1], selected).Clicked() && !selected {
						if opt[0] == "0" {
							*value = ""
						} else {
							*value = opt[0]
						}
						presetChanged = true
					}
				}
			})
			ui.Row(c).FillWidth().AlignItems(ui.Center).Wrap().Gap(8).Children(func() {
				placeholder := fmt.Sprintf(m.Text("limitDefault"), m.Text("tokenUnlimited"))
				if m.cfgForm.emptyLimits[field] {
					placeholder = m.Text("limitRequired")
				}
				input := uiField(c, "", value, placeholder).Label(label)
				m.focusConfigEditor(field, input)
				if input.Changed() {
					if strings.TrimSpace(*value) == "" {
						if m.cfgForm.emptyLimits == nil {
							m.cfgForm.emptyLimits = make(map[string]bool)
						}
						m.cfgForm.emptyLimits[field] = true
					} else {
						m.cfgForm.clearEmptyLimit(field)
					}
					m.stageConfigEdit()
				}
				ui.Text(c, m.Text("limitTokensUnit")).FontSize(12).TextColor(colors.TextMuted)
				reset = uiButtonSmall(c, m.Text("limitReset"), btnSecondary).Disabled(*value == "" && !m.cfgForm.emptyLimits[field]).Clicked()
			})
			if description != "" {
				ui.Text(c, description).FontSize(12).TextColor(colors.TextDim)
			}
			m.tokenUsageFeedback(c, field, *value, usage)
			m.configFieldError(c, field)
		})
	if reset {
		*value = ""
		m.cfgForm.clearEmptyLimit(field)
		m.stageConfigEdit()
	} else if presetChanged {
		m.cfgForm.clearEmptyLimit(field)
		if tokenBudgetEqual(*value, origStr) {
			*value = origStr
		}
		m.stageConfigEdit()
	}
}

func (m *Model) tokenUsageFeedback(c *ui.Context, field, value string, usage tokenQuotaUsage) {
	colors := pal(c)
	active := m.Text("tokenUnlimited")
	if usage.current > 0 {
		active = store.FormatTokenCount(usage.current)
	}
	ui.Text(c, fmt.Sprintf(m.Text("tokenUsage"), store.FormatTokenCount(usage.used), active)).FontSize(12).TextColor(colors.TextMuted)
	if usage.current > 0 {
		uiMeter(c, float32(usage.used)/float32(usage.current), 180, 4).FillWidth()
	}
	n, err := parseOptTokenBudget(value, field)
	if err != nil || m.cfgForm.emptyLimits[field] {
		return
	}
	if usage.current != n {
		candidate := m.Text("tokenUnlimited")
		if n > 0 {
			candidate = store.FormatTokenCount(n)
		}
		ui.Text(c, fmt.Sprintf(m.Text("tokenCandidate"), candidate)).FontSize(12).Bold().TextColor(colors.Text)
	}
	if n > 0 && usage.used >= n {
		ui.Text(c, m.Text("tokenWait")).FontSize(12).TextColor(colors.Warning)
	}
}
