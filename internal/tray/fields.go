package tray

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	cuiChoice "github.com/ELY-Open-Source/CrychicUI/choice"
	"github.com/ELY-Open-Source/CrychicUI/layout"
	"github.com/ELY-Open-Source/CrychicUI/overlay"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

func (a *App) dialogButtons(open *bool, label string, enabled func() bool, danger bool, onConfirm func()) {
	ui.Row().Style(fillW, s.Justify(s.End), s.Align(s.Center), s.Gap(sp2), s.Margin(sp2, 0, 0, 0)).Children(func() {
		ghostButton(a.T("common.cancel"), func() {
			a.models.pickerCommit = nil
			a.models.pickerBlocked = false
			*open = false
			a.bump()
		})
		doConfirm := func() {
			if !a.commitActiveModelPicker() {
				return
			}
			*open = false
			if onConfirm != nil {
				onConfirm()
			}
			a.bump()
		}
		var b ui.Element
		if danger {
			b = dangerConfirmButton(label, doConfirm)
		} else {
			b = primaryButton(label, doConfirm)
		}
		b.Disabled(func() bool {
			a.watch()
			return enabled != nil && !enabled()
		})
	})
}

// modal mounts a CrychicUI overlay.Modal (440 DIP) bound to *open.
func (a *App) modal(title string, open *bool, content func()) {
	openSig := bindSignal(a, open)
	overlay.Modal(title, openSig, overlay.ModalOptions{
		Close: a.T("common.close"),
		OnClose: func() {
			*open = false
			a.bump()
		},
	}, content)
}

// formDialog keeps the actions visible while longer forms scroll.
func (a *App) formDialog(title string, open *bool, body func(), accept string, valid func() bool, save func()) {
	openSig := bindSignal(a, open)
	ui.Watch(openSig.Get, func(v, prev bool) {
		if !v && prev && *open {
			*open = false
			a.bump()
		}
	})
	size := ui.Current().Size()
	ui.Dialog(openSig, func(panel ui.Element) {
		panel.Style(
			s.MaxWidth(660),
			s.Width(func() s.Length { return s.Px(min(650, max(360, size.Get().Width-50))) }),
		)
		ui.Column().Style(fillW, s.Gap(sp2)).Children(func() {
			ui.Text(title).Style(s.FontSize(fsSection), s.FontWeight(s.Bold), s.TextColor(s.Palette.Text))
			layout.ScrollArea(func() {
				ui.Column().Style(fillW, s.Gap(sp1), s.Padding(0, sp2, sp2, 0)).Children(body)
			}).Style(
				fillW,
				s.MaxHeight(func() s.Length { return s.Px(min(580, max(200, size.Get().Height-156))) }),
			)
			a.dialogButtons(open, accept, valid, false, func() { a.changeSetting(save) })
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

// selectChoice renders a CrychicUI choice.Dropdown mapped between *value and
// localized labels.
func selectChoice(a *App, label string, value *string, choices []choice) ui.Element {
	labels := make([]string, len(choices))
	for i, item := range choices {
		labels[i] = item.label
	}
	labelFor := func(v string) string {
		for _, item := range choices {
			if item.value == v {
				return item.label
			}
		}
		if len(labels) > 0 {
			return labels[0]
		}
		return ""
	}
	selSig := bindValue(a, func() string { return labelFor(*value) })
	return cuiChoice.Dropdown(label, labels, selSig).Style(grow1, s.MaxWidth(320)).OnChange(func() {
		if i := slices.Index(labels, selSig.Peek()); i >= 0 {
			a.changeSetting(func() { *value = choices[i].value })
		}
	})
}

func effortField(a *App, value *string, inherited string) {
	optChoice(a, a.T("field.effort"), "", value, a.choices("low", "medium", "high"), inherited)
}
func intensityField(a *App, v *string, inherit string) {
	optChoice(a, a.T("field.intensity"), "", v, a.choices("light", "medium", "heavy"), inherit)
}
func planField(a *App, v *string, inherit string) {
	optChoice(a, a.T("field.plan"), "", v, a.choices("survey", "groups"), inherit)
}
func languageField(a *App, v *string, inherit string) {
	optChoice(a, a.T("field.lang"), "", v, a.choices("zh", "en", "ja"), inherit)
}
func severityField(a *App, v *string, inherit string) {
	var options []choice
	for _, k := range []string{"critical", "error", "warning", "info"} {
		options = append(options, choice{k, a.T("severity." + k)})
	}
	options = append(options, choice{"none", a.T("field.summaryOnly")})
	optChoice(a, a.T("field.threshold"), "", v, options, inherit)
}

func (a *App) tokensField(key string, value *[]string, options []string) {
	label := a.T(key)
	sig := bindStrings(a, value)
	fieldRow(label, a.T("field.enter"), func() {
		ui.TokenField(sig, options).Label(label).Key(key).Style(grow1).OnChange(func() {
			a.changeSetting(func() { *value = slices.Clone(sig.Peek()) })
		})
	})
}

func (a *App) budgetField(key string, value *int64, inherited int64) {
	placeholder := a.T("service.unlimited")
	if inherited > 0 {
		placeholder = fmt.Sprint(inherited)
	}
	format := func() string {
		if *value > 0 {
			return fmt.Sprint(*value)
		}
		return ""
	}
	sig := bindValue(a, format)
	fieldRow(a.T("field.tokens"), "", func() {
		input := ui.TextInput(sig).Placeholder(a.Tf("common.defaultV", placeholder))
		input.Key(key).Label(a.T("field.tokens")).Style(grow1, s.MaxWidth(260))
		a.settingInput(input, sig, format, func() {
			txt := strings.TrimSpace(sig.Peek())
			if txt == "" {
				*value = 0
				a.bump()
			} else if n, err := strconv.ParseInt(txt, 10, 64); err == nil && n >= 0 {
				*value = n
				a.bump()
			} else {
				sig.Set(format())
			}
		})
		resetMark(a, func() bool { a.watch(); return *value != 0 }, func() {
			*value = 0
			a.bump()
		})
	})
}

func (a *App) modelField(key, label string, value *string, inherit string) {
	fieldRow(label, "", func() {
		a.modelPicker(key, value, inherit)
		resetMark(a, func() bool { a.watch(); return *value != "" }, func() {
			*value = ""
			a.bump()
		})
	})
}

func textField(a *App, key, label string, value *string, placeholder string) {
	sig := bindSignal(a, value)
	fieldRow(label, "", func() {
		ui.TextInput(sig).Placeholder(placeholder).Key(key).Label(label).
			Style(grow1, s.MaxWidth(390)).OnChange(func() {
			*value = sig.Peek()
			a.bump()
		})
	})
}

func init() {
	register(map[string]msg{
		"field.effort":      {"思考深度", "Reasoning effort", "推論の深さ"},
		"field.intensity":   {"审查强度", "Review intensity", "レビュー強度"},
		"field.plan":        {"规划方式", "Planning", "計画方法"},
		"field.lang":        {"语言", "Language", "言語"},
		"field.summaryOnly": {"仅发布审查总结", "Summary only", "要約のみ投稿"},
		"field.threshold":   {"行内评论最低级别", "Minimum inline severity", "行内コメントの下限"},
		"field.tokens":      {"每日 Token 预算", "Daily token budget", "一日のトークン予算"},
		"field.enter":       {"输入一项后按回车确认", "Press Enter to add each item", "入力後 Enter で追加"},
		"field.timeout":     {"审查时限", "Review time limit", "レビュー制限時間"},

		"field.autoTime":      {"自动分配", "Automatic", "自動配分"},
		"field.noReviewLimit": {"无单独审查时限", "No separate review limit", "レビュー単独の制限なし"},
		"field.timeoutHelp":   {"可填 30m 等时长。后台审查默认使用准备后剩余时间的 80%。填 0s 可取消审查阶段的时限，任务总时限仍然有效。", "Enter a duration such as 30m. Background reviews default to 80% of the time left after preparation. Use 0s to remove the review limit. The job deadline still applies.", "30m などの時間を指定します。バックグラウンドでは準備後の残り時間の 80% をレビューに割り当てます。0s でレビュー単独の制限を解除してもジョブ全体の制限は残ります。"},

		"field.idle":     {"空闲超时", "Idle timeout", "アイドル時間"},
		"field.lines":    {"变更行数上限", "Changed line limit", "変更行数の上限"},
		"field.globs":    {"生成文件模式", "Generated file patterns", "生成ファイルのパターン"},
		"field.auto":     {"自动发布", "Auto-publish", "自動公開"},
		"field.duration": {"使用时长格式，例如 30s、10m 或 1h", "Use a duration such as 30s, 10m or 1h", "30s、10m、1h などの時間を入力"},
		"field.model":    {"审查模型", "Review model", "レビューモデル"},
	})
}

func init() {
	register(map[string]msg{
		"opt.low":      {"低", "Low", "低"},
		"opt.medium":   {"中", "Medium", "中"},
		"opt.high":     {"高", "High", "高"},
		"opt.light":    {"轻量", "Light", "軽量"},
		"opt.heavy":    {"深入", "Thorough", "詳細"},
		"opt.survey":   {"先调研", "Survey", "事前調査"},
		"opt.groups":   {"分组（兼容调研）", "Groups (survey alias)", "グループ（調査の旧名）"},
		"opt.zh":       {"简体中文", "简体中文", "简体中文"},
		"opt.en":       {"English", "English", "English"},
		"opt.ja":       {"日本語", "日本語", "日本語"},
		"opt.normal":   {"正常", "Normal", "通常"},
		"opt.local":    {"本地", "Local", "ローカル"},
		"opt.git-tree": {"git-tree", "git-tree", "git-tree"},
		"opt.layerfs":  {"layerfs", "layerfs", "layerfs"},
	})
}
