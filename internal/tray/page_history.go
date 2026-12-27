package tray

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/state"
)

const (
	historyAll = iota
	historyFailures
	historySucceeded
	historyStopped
)

func attemptFilter(outcome string) int {
	switch outcome {
	case state.OutcomeFailed, state.OutcomeTimedOut:
		return historyFailures
	case state.OutcomeSucceeded:
		return historySucceeded
	case state.OutcomeStopped, state.OutcomeSuperseded, state.OutcomeInterrupted:
		return historyStopped
	}
	return historyAll
}

func (h *historyPage) matches() []*engine.AttemptView {
	q := strings.ToLower(strings.TrimSpace(h.query))
	var out []*engine.AttemptView
	for i := range h.attempts {
		at := &h.attempts[i]
		if h.filter != historyAll && h.filter != attemptFilter(at.Outcome) {
			continue
		}
		if q != "" && !strings.Contains(strings.ToLower(at.PR+" "+at.Model+" "+at.ID+" "+at.Head+" "+string(at.ErrorClass)), q) {
			continue
		}
		out = append(out, at)
	}
	return out
}

func (a *App) historyView(c *ui.Context) {
	p := &a.prs.history
	a.ensureHistory()
	pageHeader(c, a.T("nav.history"), func() {
		muted(c, a.Tf("history.loaded", len(p.attempts)))
		if ui.Button(c, a.T("common.refresh")).Disabled(!a.snap.Online || a.isBusy("history")).Clicked() {
			a.loadHistory(false)
		}
	})
	ui.Row(c).FillWidth().Gap(sp3).Padding(0, sp4, sp3, sp4).AlignItems(ui.Center).Children(func() {
		ui.Segmented(c, &p.filter, a.T("pr.all"), a.T("history.failures"), a.T("history.succeeded"), a.T("history.stopped")).Label(a.T("history.status"))
		ui.SearchField(c, &p.query).Grow(1).Label(a.T("history.find")).Placeholder(a.T("history.find"))
	})
	rows := p.matches()
	w, _ := c.Size()
	ui.Row(c).Grow(1).FillWidth().BorderWidth(1, 0, 0, 0).BorderColor(pal(c).Divider).AlignItems(ui.Stretch).Children(func() {
		ui.Column(c).Width(min(400, (w-navWidth(c))*.42)).Shrink(0).BorderWidth(0, 1, 0, 0).BorderColor(pal(c).Divider).Children(func() {
			if len(rows) == 0 {
				p.selected = ""
				ui.Column(c).Grow(1).FillWidth().Children(func() {
					text := a.T("history.noMatches")
					if a.isBusy("history") {
						text = a.T("common.loading")
					}
					emptyState(c, text, "")
				})
			} else {
				i := max(0, slices.IndexFunc(rows, func(at *engine.AttemptView) bool { return at.ID == p.selected }))
				p.list.Selected = &p.index
				p.list.Key = func(i int) any { return rows[i].ID }
				p.list.Label = func(i int) string {
					return rows[i].PR + " " + a.outcomeLabel(rows[i]) + " " + fmtClock(rows[i].StartedAt)
				}
				if i != p.index || p.selected != rows[i].ID {
					p.list.Choose(i)
					p.list.ScrollIntoView(i)
				}
				ui.List(c.Key("history-runs"), &p.list, len(rows), func(j int) {
					at := rows[j]
					palette := pal(c)
					secondary := palette.Muted
					if j == p.index {
						secondary = palette.AccentText
					}
					ui.Column(c).FillWidth().Height(62).Gap(sp1).Padding(sp2, sp3).Children(func() {
						ui.Row(c).FillWidth().Gap(sp2).AlignItems(ui.Center).Children(func() {
							ui.Text(c, at.PR).SingleLine().TruncateMiddle().Grow(1).FontWeight(600).Tooltip(at.PR)
							muted(c, fmtClock(at.StartedAt)).SingleLine().Shrink(0).TextColor(secondary)
						})
						ui.Row(c).FillWidth().Gap(sp2).AlignItems(ui.Center).Children(func() {
							fg, _ := palette.tone(historyTone(at))
							if j == p.index {
								fg = palette.AccentText
							}
							ui.Text(c, a.outcomeLabel(at)).TextColor(fg).FontSize(fsSmall).Shrink(0).SingleLine()
							muted(c, at.Model).Grow(1).SingleLine().TruncateMiddle().TextColor(secondary).Tooltip(at.Model)
						})
					})
				}).FillWidth().Grow(1)
				if p.index >= 0 && p.index < len(rows) {
					p.selected = rows[p.index].ID
				}
			}
			a.historyFooter(c)
		})
		ui.Column(c).Grow(1).FillHeight().Children(func() {
			if len(rows) > 0 && p.index >= 0 && p.index < len(rows) {
				a.historyDetail(c, rows[p.index])
			} else {
				emptyState(c, a.T("history.select"), "")
			}
		})
	})
}

func historyTone(at *engine.AttemptView) tone {
	switch attemptFilter(at.Outcome) {
	case historyFailures:
		return toneDanger
	case historySucceeded:
		return toneSuccess
	case historyStopped:
		return toneNeutral
	}
	return toneInfo
}

func (a *App) outcomeLabel(at *engine.AttemptView) string {
	if at.Outcome == "" {
		return a.T("stage.running")
	}
	return a.stage(at.Outcome)
}

// Show the selected attempt's own diagnostic, even when a later run on the
// same PR succeeded. Review and publication controls belong to the PR page.
func (a *App) historyDetail(c *ui.Context, at *engine.AttemptView) {
	ui.Scroll(c.Key(at.ID)).Fill().Children(func() {
		ui.Column(c).FillWidth().Gap(sp2).Padding(sp4).Children(func() {
			ui.Text(c, at.PR).FontSize(fsTitle).FontWeight(600).FillWidth().Selectable()
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(sp2).Children(func() {
				chip(c, a.outcomeLabel(at), historyTone(at))
				muted(c, a.stage(string(at.Trigger)))
				if !at.FinishedAt.IsZero() && at.FinishedAt.After(at.StartedAt) && !at.StartedAt.IsZero() {
					muted(c, fmtDuration(at.FinishedAt.Sub(at.StartedAt)))
				}
			})
			if !at.StartedAt.IsZero() {
				kv(c, a.T("history.start"), at.StartedAt.Local().Format(time.DateTime))
			}
			if at.Head != "" {
				kv(c, a.T("history.commit"), shortHead(at.Head))
			}
			if at.Stage != "" {
				kv(c, a.T("history.stage"), a.stage(at.Stage))
			}
			if at.Model != "" {
				ui.Text(c, at.Model).FillWidth().Selectable()
			}
			if at.Usage != nil {
				kv(c, a.T("history.tokens"), fmtTokens(at.Usage.Total()))
				in := int64(at.Usage.CacheRead) + int64(at.Usage.UncachedInput) + int64(at.Usage.CacheWrite)
				if in > 0 {
					kv(c, a.T("history.hit"), fmt.Sprintf("%.1f%%", 100*float64(at.Usage.CacheRead)/float64(in)))
				}
			}
			muted(c, at.ID).Selectable().FillWidth()
			if at.Error != "" || at.ErrorClass != "" {
				if msg := a.failureText(at); msg != "" && msg != firstLine(at.Error) {
					ui.Text(c, msg).FillWidth().Selectable()
				}
				if at.Error != "" {
					ui.Text(c, at.Error).TextColor(pal(c).Danger).FillWidth().Selectable()
				}
			}
			if pub := at.Publish; pub != nil {
				kv(c, a.T("history.publication"), a.stage(pub.Status))
				if pub.Error != "" {
					ui.Text(c, pub.Error).FillWidth().Selectable().TextColor(pal(c).Danger)
				}
			}
			if a.OpenPath != nil && filepath.IsAbs(at.LogDir) {
				if ui.Button(c, a.T("pr.logs")).Clicked() {
					a.toastErr(a.OpenPath(at.LogDir))
				}
			}
			if key, err := state.ParsePRKey(at.PR); err == nil {
				if ui.Button(c, a.T("history.openPR")).Clicked() {
					a.openPR(key.FullName(), key.Number)
				}
			}
		})
	})
}

func init() {
	register(map[string]msg{
		"nav.history":         {"执行历史", "Runs", "実行履歴"},
		"history.loaded":      {"已加载 %d 次", "%d runs loaded", "%d 件を読み込み済み"},
		"history.failures":    {"失败", "Failed", "失敗"},
		"history.succeeded":   {"成功", "Succeeded", "成功"},
		"history.stopped":     {"已停止", "Stopped", "停止"},
		"history.find":        {"搜索 PR、模型、提交或错误类型", "PR, model, commit or error type", "PR・モデル・コミット・エラーで検索"},
		"history.status":      {"按结果筛选", "Filter by result", "結果で絞り込み"},
		"history.noMatches":   {"已加载的记录中没有匹配项", "No matching runs loaded", "読み込み済みの履歴に一致なし"},
		"history.select":      {"选择一次执行查看详情", "Select a run to see its details", "実行を選択して詳細を表示"},
		"history.start":       {"开始时间", "Started", "開始"},
		"history.commit":      {"提交", "Commit", "コミット"},
		"history.stage":       {"阶段", "Stage", "段階"},
		"history.hit":         {"输入缓存命中率", "Input cache hits", "入力キャッシュ命中率"},
		"history.tokens":      {"Token 用量", "Tokens", "トークン使用量"},
		"stage.batch_retry":   {"批量重试", "Batch retry", "一括再試行"},
		"history.publication": {"发布状态", "Publication", "公開状況"},
		"history.openPR":      {"查看 PR", "View PR", "PR を表示"},
		"history.failedRead":  {"加载历史失败。%s", "Could not read runs. %s", "履歴を取得できません。%s"},
		"stage.superseded":    {"已被替代", "Superseded", "置き換え済み"},
		"stage.interrupted":   {"已中断", "Interrupted", "中断"},
		"history.badCursor":   {"服务返回了无效或重复的执行记录", "The service returned invalid or repeated runs", "無効または重複した実行記録が返されました"},
	})
}
