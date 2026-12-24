package tray

import (
	"fmt"
	"strconv"
	"strings"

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

// A named sentinel is separate from the default only when the config can
// represent both. Token budgets and max-lines store zero for unlimited, so
// those controls use Unlimited in place of Follow default.
type numericLimit struct {
	field, title                          string
	original, fallback, unit, description string
	defaultKey, specialKey, specialValue  string
}

func (m *Model) limitTile(c *ui.Context, spec numericLimit, value *string, feedback func()) {
	colors := pal(c)
	label := m.Text(spec.title)
	defaultKey := spec.defaultKey
	if defaultKey == "" {
		defaultKey = "limitFollowDefault"
	}
	pick := func(raw string) {
		m.SetExpanded("limit-custom:"+spec.field, false)
		*value = raw
		if spec.specialValue != "" && choiceValuesEqual(spec.specialValue, raw) && choiceValuesEqual(raw, spec.original) {
			*value = spec.original
		}
		m.setEmptyLimit(spec.field, false)
		m.stageConfigEdit()
	}
	ui.Column(c).Key("limit:"+spec.field).Grow(1).MinWidth(210).Padding(12, 14, 12, 14).Gap(8).
		Draw(func(p *ui.Painter, r ui.Rect) { drawPanel(p, r, colors.Surface, colors.Border) }).Children(func() {
		ui.Text(c, label).FontSize(12).Bold().TextColor(colors.TextMuted)
		editing := m.IsExpanded("limit-custom:" + spec.field)
		inherited := !editing && strings.TrimSpace(*value) == "" && !m.cfgForm.emptyLimits[spec.field]
		special := !editing && !inherited && spec.specialValue != "" && choiceValuesEqual(*value, spec.specialValue)
		if spec.field == "timeout" && !editing && choiceValuesEqual(*value, "0s") {
			inherited = true
		}
		custom := editing || (!inherited && !special)
		ui.Row(c).FillWidth().Wrap().Gap(4).Children(func() {
			button := func(key string, selected bool) ui.Element {
				text := m.Text(key)
				return uiButtonChoice(c, text, selected).Label(label + ": " + text)
			}
			defaultButton := button(defaultKey, inherited)
			if inherited {
				m.focusConfigEditor(spec.field, defaultButton)
			} else if defaultButton.Clicked() {
				pick("")
			}
			if spec.specialKey != "" {
				specialButton := button(spec.specialKey, special)
				if special {
					m.focusConfigEditor(spec.field, specialButton)
				} else if specialButton.Clicked() {
					pick(spec.specialValue)
				}
			}
			if button("limitCustomValue", custom).Clicked() && !custom {
				seed := spec.original
				if strings.TrimSpace(seed) == "" || (spec.specialValue != "" && choiceValuesEqual(seed, spec.specialValue)) {
					seed = spec.fallback
				}
				*value = seed
				m.SetExpanded("limit-custom:"+spec.field, true)
				m.focusConfigKey = spec.field
				if seed != "" {
					m.stageConfigEdit()
				}
			}
		})
		if custom {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Wrap().Gap(8).Children(func() {
				input := uiField(c, "", value, m.Text("limitRequired")).Label(label)
				m.focusConfigEditor(spec.field, input)
				if input.Changed() {
					m.SetExpanded("limit-custom:"+spec.field, true)
					m.setEmptyLimit(spec.field, strings.TrimSpace(*value) == "")
					m.stageConfigEdit()
				}
				ui.Text(c, spec.unit).FontSize(12).TextColor(colors.TextMuted)
			})
		} else if inherited && spec.fallback != "" {
			unit := spec.unit
			if unit == durationUnits {
				unit = ""
			}
			ui.Text(c, strings.TrimSpace(spec.fallback+" "+unit)).FontSize(12).TextColor(colors.TextMuted)
		} else if inherited && spec.specialKey != "" {
			ui.Text(c, m.Text(spec.specialKey)).FontSize(12).TextColor(colors.TextMuted)
		}
		if spec.description != "" {
			ui.Text(c, spec.description).FontSize(12).TextColor(colors.TextDim)
		}
		if feedback != nil {
			feedback()
		}
		m.configFieldError(c, spec.field)
	})
}

func (m *Model) setEmptyLimit(field string, empty bool) {
	if !empty {
		m.cfgForm.clearEmptyLimit(field)
		return
	}
	if m.cfgForm.emptyLimits == nil {
		m.cfgForm.emptyLimits = make(map[string]bool)
	}
	m.cfgForm.emptyLimits[field] = true
}

func (m *Model) quotaFeedback(c *ui.Context, field, value, fallback string, original int, usage quotaUsage) {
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
	defaultValue, _ := strconv.Atoi(fallback)
	if n == 0 {
		n = defaultValue
	}
	if original == 0 {
		original = defaultValue
	}
	if original != n && usage.current != n {
		ui.Text(c, fmt.Sprintf(m.Text("limitCandidate"), n)).FontSize(12).Bold().TextColor(colors.Text)
	}
	if n > 0 && usage.used >= n {
		ui.Text(c, m.Text("limitWait")).FontSize(12).TextColor(colors.Warning)
	}
}

func (m *Model) tokenLimitTile(c *ui.Context, usage tokenQuotaUsage) {
	const field = "watch.limits.tokens_per_day"
	value := &m.cfgForm.LimitTokensPerDay
	m.limitTile(c, numericLimit{field: field, title: "quotaTokensDay", original: formatEditableTokenBudget(m.cfgBase.Watch.Limits.TokensPerDay), unit: m.Text("limitTokensUnit"), description: m.Text("quotaTokensDayDesc"), defaultKey: "tokenUnlimited"}, value, func() {
		m.tokenUsageFeedback(c, field, *value, usage)
	})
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
	if m.cfgBase.Watch.Limits.TokensPerDay != n && usage.current != n {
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
