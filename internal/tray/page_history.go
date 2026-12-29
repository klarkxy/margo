package tray

import (
	"fmt"
	"github.com/ELY-Open-Source/CrychicUI/navigation"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ELY-Open-Source/CrychicUI/input"
	"github.com/ELY-Open-Source/CrychicUI/layout"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/assistant"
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
	for _, at := range h.attempts {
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

func (a *App) historyView() {
	p := &a.prs.history
	size := ui.Current().Size()

	ui.Watch(func() *Snapshot {
		a.watch()
		return a.snap
	}, func(_, _ *Snapshot) {
		a.ensureHistory()
	})

	filterLabels := []string{a.T("pr.all"), a.T("history.failures"), a.T("history.succeeded"), a.T("history.stopped")}
	filterSig := bindValue(a, func() string {
		return filterLabels[clampFilter(p.filter, len(filterLabels))]
	})
	querySig := bindSignal(a, &p.query)

	rowsMemo := ui.NewMemoFunc(func() []*engine.AttemptView {
		a.watch()
		return p.matches()
	}, nil)

	selSig := ui.NewSignal(p.selected)
	var listEl *ui.ListElement[*engine.AttemptView, string]

	ui.Watch(func() uint64 { return a.watch() }, func(_, _ uint64) {
		rows := rowsMemo.Peek()
		if len(rows) == 0 {
			changed := p.selected != "" || p.index != 0
			p.selected = ""
			p.index = 0
			if selSig.Peek() != "" {
				selSig.Set("")
			}
			if changed {
				a.bump()
			}
			return
		}
		i := slices.IndexFunc(rows, func(at *engine.AttemptView) bool { return at.ID == p.selected })
		if i < 0 {
			i = 0
		}
		wantID := rows[i].ID
		changed := p.index != i || p.selected != wantID
		p.index = i
		p.selected = wantID
		if selSig.Peek() != wantID {
			selSig.Set(wantID)
			if listEl != nil {
				listEl.ScrollTo(i, s.Center)
			}
		}
		if changed {
			a.bump()
		}
	})

	ui.Watch(selSig.Get, func(id, prev string) {
		if id == prev || id == p.selected {
			return
		}
		rows := rowsMemo.Peek()
		if i := slices.IndexFunc(rows, func(at *engine.AttemptView) bool { return at.ID == id }); i >= 0 {
			p.index = i
			p.selected = id
			a.bump()
		}
	})

	pageHeader(a.T("nav.history"), func() {
		muted(func() string {
			a.watch()
			return a.Tf("history.loaded", len(p.attempts))
		})
		actionButton(a.T("common.refresh"), func() {
			a.loadHistory(false)
		}).Disabled(func() bool {
			a.watch()
			return !a.canLoadHistory()
		})
	})

	ui.Row().Style(fillW, s.Gap(sp3), s.Padding(0, sp4, sp3, sp4), s.Align(s.Center)).Children(func() {
		navigation.UnderlineTabs(a.T("history.status"), filterLabels, filterSig).OnChange(func() {
			if idx := slices.Index(filterLabels, filterSig.Peek()); idx >= 0 {
				p.filter = idx
				a.bump()
			}
		})
		input.SearchInput(querySig, input.SearchInputOptions{Placeholder: a.T("history.find")}).
			Style(grow1).OnChange(func() {
			p.query = querySig.Peek()
			a.bump()
		})
	})

	ui.Row().Style(growV, fillW, s.BorderWidth(1, 0, 0, 0), s.BorderColor(colDivider), s.Align(s.Stretch)).Children(func() {
		ui.Column().Style(
			s.Width(func() s.Length {
				w := size.Get().Width
				return s.Px(min(400, max(200, (w-navWidth(w))*0.42)))
			}),
			s.NoShrink(true),
			s.BorderWidth(0, 1, 0, 0),
			s.BorderColor(colDivider),
		).Children(func() {
			ui.Show(func() bool { return len(rowsMemo.Get()) == 0 }, func() {
				ui.Column().Style(growV, fillW).Children(func() {
					ui.Show(func() bool {
						a.watch()
						return a.isBusy("history")
					}, func() {
						emptyState(a.T("common.loading"), "")
					}, func() {
						emptyState(a.T("history.noMatches"), "")
					})
				})
			}, func() {
				selectionPanel().Children(func() {
					listEl = ui.List(rowsMemo, func(at *engine.AttemptView) string { return at.ID }, func(initial *engine.AttemptView, r ui.ListRow) {
						id := initial.ID
						current := func() *engine.AttemptView {
							for _, item := range rowsMemo.Get() {
								if item.ID == id {
									return item
								}
							}
							return initial
						}
						listRow(r.Selected, 66).Children(func() {
							ui.Row().Style(fillW, s.Gap(sp2), s.Align(s.Center)).Children(func() {
								ui.Text(initial.PR).TruncateMiddle().Tooltip(initial.PR).
									Style(s.SingleLine(true), grow1, s.FontWeight(s.Semibold), s.TextColor(s.Palette.Text))
								muted(fmtClock(initial.StartedAt)).Style(s.SingleLine(true), s.NoShrink(true))
							})
							ui.Row().Style(fillW, s.Gap(sp2), s.Align(s.Center)).Children(func() {
								chipDyn(func() string {
									a.watch()
									return a.outcomeLabel(current())
								}, func() tone {
									a.watch()
									return historyTone(current())
								}).Style(s.NoShrink(true))
								muted(func() string {
									a.watch()
									return current().Model
								}).TruncateMiddle().Tooltip(func() string {
									a.watch()
									return current().Model
								}).Style(grow1, s.SingleLine(true))
							})
						})
					}).RowHeight(66).Select(selSig).RowLabel(func(at *engine.AttemptView) string {
						return at.PR + " " + a.outcomeLabel(at) + " " + fmtClock(at.StartedAt)
					}).Style(fillW, growV)
					listEl.Key("history-runs")
				})
			})
			a.historyFooter()
		})

		ui.Column().Style(grow1, fillH).Children(func() {
			ui.DynamicOn(func() string {
				a.watch()
				rows := rowsMemo.Get()
				if len(rows) > 0 && p.index >= 0 && p.index < len(rows) {
					return fmt.Sprintf("%s|%d", rows[p.index].ID, p.revision)
				}
				return ""
			}, func(key string) {
				if key == "" {
					emptyState(a.T("history.select"), "")
					return
				}
				rows := rowsMemo.Peek()
				if len(rows) > 0 && p.index >= 0 && p.index < len(rows) {
					a.historyDetail(rows[p.index])
					return
				}
				emptyState(a.T("history.select"), "")
			})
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
func (a *App) historyDetail(at *engine.AttemptView) {
	attempt := at
	layout.ScrollArea(func() {
		ui.Column().Style(fillW, s.Gap(sp2), s.Padding(sp4)).Children(func() {
			ui.Text(attempt.PR).Style(s.FontSize(fsTitle), s.FontWeight(s.Semibold), fillW, s.TextColor(s.Palette.Text)).Selectable()
			ui.Row().Style(fillW, s.Align(s.Center), s.Gap(sp2)).Children(func() {
				chip(a.outcomeLabel(attempt), historyTone(attempt))
				muted(a.stage(string(attempt.Trigger)))
				if !attempt.FinishedAt.IsZero() && attempt.FinishedAt.After(attempt.StartedAt) && !attempt.StartedAt.IsZero() {
					muted(fmtDuration(attempt.FinishedAt.Sub(attempt.StartedAt)))
				}
			})
			detailGroup(func() {
				if !attempt.StartedAt.IsZero() {
					kv(a.T("history.start"), attempt.StartedAt.Local().Format(time.DateTime))
				}
				if attempt.Head != "" {
					kv(a.T("history.commit"), shortHead(attempt.Head))
				}
				if attempt.Stage != "" {
					kv(a.T("history.stage"), a.stage(attempt.Stage))
				}
				if attempt.Model != "" {
					kv(a.T("history.model"), attempt.Model)
				}
				if attempt.Usage != nil {
					kv(a.T("history.tokens"), fmtTokens(attempt.Usage.Total()))
					in := int64(attempt.Usage.CacheRead) + int64(attempt.Usage.UncachedInput) + int64(attempt.Usage.CacheWrite)
					if in > 0 {
						kv(a.T("history.hit"), fmt.Sprintf("%.1f%%", 100*float64(attempt.Usage.CacheRead)/float64(in)))
					}
				}
				muted(attempt.ID).Style(fillW).Selectable()
			})
			if attempt.Error != "" || attempt.ErrorClass != "" {
				if msg := a.failureText(attempt); msg != "" && msg != firstLine(attempt.Error) {
					ui.Text(msg).Style(fillW).Selectable()
				}
				if attempt.Error != "" {
					ui.Text(attempt.Error).Style(s.TextColor(colDangerInk), fillW).Selectable()
				}
			}
			if pub := attempt.Publish; pub != nil {
				kv(a.T("history.publication"), a.stage(pub.Status))
				if pub.Error != "" {
					ui.Text(pub.Error).Style(fillW, s.TextColor(colDangerInk)).Selectable()
				}
			}
			ui.Row().Style(fillW, s.Wrap(true), s.Gap(sp2)).Children(func() {
				if a.OpenPath != nil && filepath.IsAbs(attempt.LogDir) {
					logDir := attempt.LogDir
					actionButton(a.T("pr.logs"), func() {
						a.toastErr(a.OpenPath(logDir))
					})
				}
				if key, err := state.ParsePRKey(attempt.PR); err == nil {
					repo, num := key.FullName(), key.Number
					actionButton(a.T("history.openPR"), func() {
						a.openPR(repo, num)
					})
					a.askButton(a.T("repo.askAssistant"), func() {
						a.askAt(assistant.Focus{Area: "history", PR: attempt.PR, Attempt: attempt.ID, Head: attempt.Head}, a.T("guide.explain"))
					})
				}
			})
		})
	}).Key(attempt.ID).Style(fillStyle)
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
		"history.model":       {"审查模型", "Review model", "レビューモデル"},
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
