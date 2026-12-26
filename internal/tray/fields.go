package tray

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/egoist/mygo/ui"
)

func (a *App) dialogButtons(c *ui.Context, open *bool, label string, enabled, danger bool) bool {
	ok := false
	ui.Row(c).FillWidth().Justify(ui.End).AlignItems(ui.Center).Gap(sp2).Margin(sp2, 0, 0, 0).Children(func() {
		if ui.Button(c, a.T("common.cancel")).Clicked() {
			*open = false
		}
		var b ui.Element
		if danger {
			b = dangerButton(c, label)
		} else {
			b = ui.PrimaryButton(c, label)
		}
		if b.Disabled(!enabled).Clicked() {
			*open = false
			ok = true
		}
	})
	return ok
}

func (a *App) formDialog(c *ui.Context, title string, open *bool, body func(), accept string, valid func() bool, save func()) {
	ui.Modal(c, open, func() {
		w, h := c.Size()
		ui.Column(c).Width(min(610, w-90)).Gap(sp2).Children(func() {
			ui.Text(c, title).FontSize(fsSection).Bold()
			ui.Scroll(c).FillWidth().MaxHeight(min(540, h-190)).Children(func() {
				ui.Column(c).FillWidth().Gap(sp1).Padding(0, sp2, sp2, 0).Children(body)
			})
			if a.dialogButtons(c, open, accept, valid == nil || valid(), false) {
				save()
			}
		})
	})
}

func (a *App) choices(values ...string) []choice {
	out := make([]choice, 0, len(values))
	for _, v := range values {
		key := "opt." + v
		if _, ok := catalog[key]; ok {
			out = append(out, choice{v, a.T(key)})
		} else {
			out = append(out, choice{v, v})
		}
	}
	return out
}

func selectChoice(c *ui.Context, label string, value *string, choices []choice) bool {
	labels := make([]string, len(choices))
	selected := *value
	for i, item := range choices {
		labels[i] = item.label
		if item.value == *value {
			selected = item.label
		}
	}
	if ui.Select(c, &selected, labels).Grow(1).MaxWidth(320).Label(label).Changed() {
		if i := slices.Index(labels, selected); i >= 0 {
			*value = choices[i].value
			return true
		}
	}
	return false
}

func effortField(c *ui.Context, a *App, value *string, inherited string) {
	optChoice(c, a, a.T("field.effort"), "", value, a.choices("low", "medium", "high"), inherited)
}
func intensityField(c *ui.Context, a *App, v *string, inherit string) {
	optChoice(c, a, a.T("field.intensity"), "", v, a.choices("light", "medium", "heavy"), inherit)
}
func planField(c *ui.Context, a *App, v *string, inherit string) {
	optChoice(c, a, a.T("field.plan"), "", v, a.choices("survey", "groups"), inherit)
}
func languageField(c *ui.Context, a *App, v *string, inherit string) {
	optChoice(c, a, a.T("field.lang"), "", v, a.choices("zh", "en", "ja"), inherit)
}
func severityField(c *ui.Context, a *App, v *string, inherit string) {
	var options []choice
	for _, k := range []string{"critical", "error", "warning", "info"} {
		options = append(options, choice{k, a.T("severity." + k)})
	}
	optChoice(c, a, a.T("field.threshold"), "", v, options, inherit)
}

func (a *App) tokensField(c *ui.Context, key string, value *[]string, options []string) {
	label := a.T(key)
	fieldRow(c, label, a.T("field.enter"), func() {
		ui.TokenField(c.Key(key), value, options).Label(label).Grow(1)
	})
}
func (a *App) budgetField(c *ui.Context, key string, value *int64, inherited int64) {
	fieldRow(c, a.T("field.tokens"), "", func() {
		txt := ""
		if *value > 0 {
			txt = fmt.Sprint(*value)
		}
		placeholder := a.T("service.unlimited")
		if inherited > 0 {
			placeholder = fmt.Sprint(inherited)
		}
		if ui.TextInput(c.Key(key), &txt).Grow(1).MaxWidth(260).Label(a.T("field.tokens")).Placeholder(a.Tf("common.defaultV", placeholder)).Changed() {
			if strings.TrimSpace(txt) == "" {
				*value = 0
			} else if n, e := strconv.ParseInt(strings.TrimSpace(txt), 10, 64); e == nil && n >= 0 {
				*value = n
			}
		}
		resetMark(c, a, *value != 0, func() { *value = 0 })
	})
}

func (a *App) modelField(c *ui.Context, key, label string, value *string, inherit string) {
	fieldRow(c, label, "", func() {
		a.modelPicker(c, key, value, inherit)
		resetMark(c, a, *value != "", func() { *value = "" })
	})
}
func textField(c *ui.Context, key, label string, value *string, placeholder string) {
	fieldRow(c, label, "", func() { ui.TextInput(c.Key(key), value).Placeholder(placeholder).Label(label).Grow(1).MaxWidth(390) })
}

func init() {
	register(map[string]msg{
		"field.effort":    {"思考深度", "Reasoning effort", "推論の深さ"},
		"field.intensity": {"审查强度", "Review intensity", "レビュー強度"},
		"field.plan":      {"规划方式", "Planning", "計画方法"},
		"field.lang":      {"语言", "Language", "言語"},
		"field.threshold": {"行内评论最低级别", "Minimum inline severity", "行内コメントの下限"},
		"field.tokens":    {"每日 Token 预算", "Daily token budget", "一日のトークン予算"},
		"field.enter":     {"输入一项后按回车确认", "Press Enter to add each item", "入力後 Enter で追加"},
		"field.timeout":   {"审查时限", "Review time limit", "レビュー制限時間"},
		"field.idle":      {"空闲超时", "Idle timeout", "アイドル時間"},
		"field.lines":     {"变更行数上限", "Changed line limit", "変更行数の上限"},
		"field.globs":     {"生成文件模式", "Generated file patterns", "生成ファイルのパターン"},
		"field.auto":      {"自动发布", "Auto-publish", "自動公開"},
		"field.duration":  {"使用时长格式，例如 30s、10m 或 1h", "Use a duration such as 30s, 10m or 1h", "30s、10m、1h などの時間を入力"},
		"field.model":     {"审查模型", "Review model", "レビューモデル"},
	})
}

func init() {
	register(map[string]msg{
		"opt.low":    {"低", "Low", "低"},
		"opt.medium": {"中", "Medium", "中"},
		"opt.high":   {"高", "High", "高"},
		"opt.light":  {"轻量", "Light", "軽量"},
		"opt.heavy":  {"深入", "Thorough", "詳細"},
		"opt.survey": {"先调研", "Survey", "事前調査"},
		"opt.groups": {"分组（兼容调研）", "Groups (survey alias)", "グループ（調査の旧名）"},
		"opt.zh":     {"简体中文", "简体中文", "简体中文"},
		"opt.en":     {"English", "English", "English"},
		"opt.ja":     {"日本語", "日本語", "日本語"},
		"opt.normal": {"正常", "Normal", "通常"},
	})
}
