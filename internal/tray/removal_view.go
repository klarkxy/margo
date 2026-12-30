package tray

import (
	"fmt"
	"maps"
	"strings"
	"time"

	cuiChoice "github.com/ELY-Open-Source/CrychicUI/choice"
	"github.com/ELY-Open-Source/CrychicUI/icon"
	"github.com/ELY-Open-Source/CrychicUI/layout"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

func (a *App) listTools(listMemo *ui.Memo[[]PRItem]) {
	page := &a.prs
	ui.Show(func() bool {
		a.watch()
		rows := listMemo.Get()
		ids := failedIDs(rows)
		retries := len(ids) > 1 && (page.scope == queueFailed || page.scope == "" && page.filter == prFilterAttention)
		batch := page.batch.tracking()
		multiple := len(rows) > 1 && (page.scope == queueFailed || page.scope == queueDraft || page.scope == queueRemoved)
		return retries || multiple || batch
	}, func() {
		ui.Row().Style(fillW, s.Gap(sp2), s.Wrap(true), s.Align(s.Center), s.Padding(sp1, sp3, sp2, sp3)).Children(func() {
			ui.Show(func() bool {
				a.watch()
				rows := listMemo.Get()
				ids := failedIDs(rows)
				retries := len(ids) > 1 && (page.scope == queueFailed || page.scope == "" && page.filter == prFilterAttention)
				multiple := len(rows) > 1 && (page.scope == queueFailed || page.scope == queueDraft || page.scope == queueRemoved)
				return retries || multiple
			}, func() {
				muted(func() string {
					a.watch()
					rows := listMemo.Get()
					if page.scope == queueFailed {
						return a.Tf("pr.failures", len(rows))
					}
					if page.scope == "" && page.filter == prFilterAttention {
						return a.Tf("pr.failures", len(failedIDs(rows)))
					}
					return a.Tf("remove.total", len(rows))
				}).Style(grow1)
			})
			ui.Show(func() bool {
				a.watch()
				rows := listMemo.Get()
				return len(failedIDs(rows)) > 1 && (page.scope == queueFailed || page.scope == "" && page.filter == prFilterAttention)
			}, func() {
				actionButton(a.T("pr.retryAll"), func() {
					ids := failedIDs(listMemo.Peek())
					if len(ids) > 1 {
						a.previewRetry(ids)
					}
				}).Disabled(func() bool {
					a.watch()
					return !a.canPreviewBatch()
				})
			})
			ui.Show(func() bool {
				a.watch()
				return page.batch.tracking()
			}, func() {
				actionButton(a.T("pr.batch"), func() {
					page.batch.open = true
					a.bump()
				})
			})
			ui.Show(func() bool {
				a.watch()
				rows := listMemo.Get()
				return len(rows) > 1 && (page.scope == queueFailed || page.scope == queueDraft || page.scope == queueRemoved)
			}, func() {
				actionButton(func() string {
					a.watch()
					if page.scope == queueRemoved {
						return a.T("remove.bulkRestore")
					}
					return a.T("remove.bulk")
				}, func() {
					rows := listMemo.Peek()
					if len(rows) > 1 {
						a.askRemoval(rows, page.scope == queueRemoved)
					}
				}).Disabled(func() bool {
					a.watch()
					return !a.canRemove()
				})
			})
		})
	})
}

func (a *App) removedDetail(item PRItem) {
	mark := a.snap.removed[item.Key]
	ui.Column().Style(fillW, s.Margin(sp2, 0), s.Padding(sp3), s.Gap(sp2),
		s.Background(s.Palette.Surface), s.Radius(radius),
		s.BorderWidth(1), s.BorderColor(s.Palette.Border)).Children(func() {
		ui.Row().Style(fillW, s.Gap(sp2), s.Align(s.Center)).Children(func() {
			ui.Icon(icon.Must("trash-2")).Style(s.Width(18), s.Height(18), s.NoShrink(true), s.TextColor(s.Palette.TextMuted))
			ui.Text(a.T("queue.removed")).Style(s.FontWeight(s.Semibold), s.TextColor(s.Palette.Text))
			if !mark.At.IsZero() {
				muted(mark.At.Local().Format(time.DateTime))
			}
		})
		muted(a.T("remove.restoreHint")).Style(fillW, s.LineHeight(1.45))
		if item.Kind != "" {
			status, reason := a.rowStatus(item)
			_, statusTone := a.itemStatusChip(item)
			ui.Row().Style(fillW, s.Gap(sp2), s.Align(s.Center)).Children(func() {
				chip(status, statusTone)
				if reason != "" {
					muted(reason).Style(grow1)
				}
			})
		}
		ui.Row().Style(fillW, s.Gap(sp2), s.Align(s.Center)).Children(func() {
			a.removalAction(item)
		})
	})
}

func (a *App) removalAction(item PRItem) {
	if a.snap.isRemoved(item) {
		primaryButton(a.T("remove.restore"), func() {
			a.askRemoval([]PRItem{item}, true)
		}).Disabled(func() bool {
			a.watch()
			return !a.canRemove()
		})
		return
	}
	size := ui.Current().Size()
	narrow := func() bool {
		a.watch()
		w := size.Get().Width
		return w-navWidth(w)-a.prs.split < 420
	}
	disabled := func() bool {
		a.watch()
		return !a.canRemove()
	}
	ui.Show(narrow, func() {
		plainIcon(a.T("remove.action"), "trash-2", func() {
			a.askRemoval([]PRItem{item}, false)
		}).Disabled(disabled).Tooltip(a.T("remove.hint"))
	}, func() {
		ghostButton(a.T("remove.action"), func() {
			a.askRemoval([]PRItem{item}, false)
		}).Disabled(disabled).Tooltip(a.T("remove.hint"))
	})
}

func (a *App) removalPrompt() {
	dialog := &a.prs.removal
	openSig := bindSignal(a, &dialog.open)
	ui.Watch(openSig.Get, func(v, prev bool) {
		if !v && prev && dialog.open {
			dialog.open = false
			a.bump()
		}
	})
	size := ui.Current().Size()
	ui.Dialog(openSig, func(panel ui.Element) {
		panel.Style(
			s.MaxWidth(func() s.Length { return s.Px(min(max(320, size.Get().Width-48), 558)) }),
			s.MaxHeight(func() s.Length { return s.Px(max(280, size.Get().Height-48)) }),
		)
		ui.Column().Style(
			s.Width(func() s.Length { return s.Px(min(510, max(320, size.Get().Width-96))) }),
			s.Gap(sp3),
		).Children(func() {
			ui.DynamicOn(func() string {
				a.watch()
				if !dialog.open {
					return ""
				}
				var sb strings.Builder
				fmt.Fprintf(&sb, "%t|%s|%s|%d|%d|%s|%s|%d|",
					dialog.restore, dialog.account, dialog.revision,
					dialog.epoch, dialog.targetEpoch, dialog.scope, dialog.wait, len(dialog.rows))
				for _, item := range dialog.rows {
					sb.WriteString(item.Key)
					sb.WriteByte(',')
				}
				return sb.String()
			}, func(sig string) {
				if sig == "" {
					return
				}
				title, hint := a.T("remove.title"), a.T("remove.hint")
				if dialog.restore {
					title, hint = a.T("remove.restore"), a.T("remove.restoreHint")
				}
				ui.Row().Style(fillW, s.Gap(sp2), s.Align(s.Center)).Children(func() {
					ui.Icon(icon.Must("trash-2")).Style(s.Width(19), s.Height(19), s.NoShrink(true), s.TextColor(s.Palette.TextMuted))
					ui.Text(title).Style(s.FontSize(fsTitle), s.FontWeight(s.Bold), s.TextColor(s.Palette.Text))
				})
				muted(hint).Style(fillW, s.LineHeight(1.5))
				if len(dialog.rows) == 1 {
					item := dialog.rows[0]
					ui.Column().Style(fillW, s.Padding(sp3), s.Gap(sp1),
						s.Background(s.Palette.Surface), s.Radius(radius),
						s.BorderWidth(1), s.BorderColor(s.Palette.Border)).Children(func() {
						ui.Text(item.Key).Style(s.FontWeight(s.Semibold), fillW, s.TextColor(s.Palette.Text)).Selectable()
						if item.Title != "" && item.Title != item.Key {
							muted(item.Title).Style(s.MaxLines(2), fillW)
						}
					})
					if !dialog.restore {
						switch {
						case a.canStopOnRemoval(item):
							stopSig := bindSignal(a, &dialog.stop)
							cuiChoice.Check(a.T("remove.cancelWork"), stopSig).OnChange(func() {
								dialog.stop = stopSig.Peek()
								a.bump()
							})
						case canDiscardOnRemoval(item):
							discardSig := bindSignal(a, &dialog.discard)
							cuiChoice.Check(a.T("remove.discard"), discardSig).OnChange(func() {
								dialog.discard = discardSig.Peek()
								a.bump()
							})
						case item.View.Publishing || item.Draft != nil && (item.Draft.HasPublishIntent || item.Draft.Posting):
							ui.Text(a.T("remove.receipt")).Style(s.TextColor(s.Palette.Warning), fillW)
						case item.Kind == kindQueued || item.Kind == kindCI:
							muted(a.T("remove.scheduled")).Style(fillW)
						}
					}
				} else {
					ui.Row().Style(fillW, s.Align(s.Center), s.Gap(sp2)).Children(func() {
						muted(func() string {
							a.watch()
							return a.Tf("remove.selected", dialog.selectedCount(), len(dialog.rows))
						}).Style(grow1)
						actionButton(func() string {
							a.watch()
							if dialog.selectedCount() == len(dialog.rows) {
								return a.T("remove.selectNone")
							}
							return a.T("remove.selectAll")
						}, func() {
							all := dialog.selectedCount() == len(dialog.rows)
							for _, item := range dialog.rows {
								dialog.selected[item.Key] = !all
							}
							a.bump()
						})
					})
					layout.ScrollArea(func() {
						ui.Column().Style(fillW, s.Padding(sp2), s.Gap(sp2)).Children(func() {
							for _, row := range dialog.rows {
								item := row
								key := item.Key
								checkedSig := bindValue(a, func() bool { return dialog.selected[key] })
								ui.Row().Key(key).Style(fillW, s.Align(s.Center), s.Gap(sp3), s.Padding(sp1)).Children(func() {
									cuiChoice.Check(key, checkedSig).Tooltip(key).Style(s.MaxWidth(225)).OnChange(func() {
										dialog.selected[key] = checkedSig.Peek()
										a.bump()
									})
									if item.Title != "" && item.Title != key {
										muted(item.Title).Tooltip(item.Title).Style(grow1, s.SingleLine(true))
									}
								})
							}
						})
					}).Style(
						fillW,
						s.MaxHeight(func() s.Length { return s.Px(min(310, max(120, size.Get().Height-284))) }),
						s.Background(s.Palette.Surface), s.Radius(radius),
						s.BorderWidth(1), s.BorderColor(s.Palette.Border),
					)
				}
				ui.Show(func() bool {
					a.watch()
					selected, valid := a.removalCurrent(*dialog)
					return !valid && len(selected) == 0 && dialog.selectedCount() > 0
				}, func() {
					ui.Text(a.T("pr.changed")).Style(s.TextColor(s.Palette.Warning), fillW)
				})
				acceptLabel := func() string {
					a.watch()
					accept := a.T("remove.confirm")
					if dialog.restore {
						accept = a.T("remove.confirmRestore")
					}
					if dialog.stop {
						accept = a.T("remove.stopConfirm")
					}
					if dialog.discard {
						accept = a.T("remove.discardConfirm")
					}
					if len(dialog.rows) > 1 {
						selected, _ := a.removalCurrent(*dialog)
						accept += fmt.Sprintf(" (%d)", len(selected))
					}
					return accept
				}
				ui.Row().Style(fillW, s.Justify(s.End), s.Align(s.Center), s.Gap(sp2), s.Margin(sp2, 0, 0, 0)).Children(func() {
					ghostButton(a.T("common.cancel"), func() {
						dialog.open = false
						a.bump()
					})
					ui.DynamicOn(func() bool {
						a.watch()
						return dialog.discard || dialog.stop
					}, func(danger bool) {
						doConfirm := func() {
							snapshot := *dialog
							snapshot.selected = maps.Clone(dialog.selected)
							dialog.open = false
							a.applyRemoval(snapshot)
							a.bump()
						}
						var btn ui.Element
						if danger {
							btn = dangerConfirmButton(acceptLabel, doConfirm)
						} else {
							btn = primaryButton(acceptLabel, doConfirm)
						}
						btn.Disabled(func() bool {
							a.watch()
							_, valid := a.removalCurrent(*dialog)
							return !valid
						})
					})
				})
			})
		})
	})
}

func init() {
	register(map[string]msg{
		"queue.removed":            {"回收站", "Trash", "ゴミ箱"},
		"remove.action":            {"删除", "Remove", "削除"},
		"remove.discardedNotMoved": {"草稿已丢弃，但未能保存回收站记录。", "Draft discarded. Could not save the Trash entry.", "下書きは破棄しましたが、ゴミ箱に保存できませんでした。"},
		"remove.stoppedNotMoved":   {"审查已取消，但未能保存回收站记录。", "Review canceled. Could not save the Trash entry.", "レビューは中止しましたが、ゴミ箱に保存できませんでした。"},
		"remove.title":             {"从审查列表删除", "Remove from reviews", "レビュー一覧から削除"},
		"remove.hint":              {"只从本机列表移除，可在回收站恢复。保留执行历史，不影响 GitHub 上的 PR 和评论。", "Move to local Trash. Run history and GitHub PRs and comments are preserved.", "この端末のゴミ箱に移します。実行履歴と GitHub の PR やコメントは残ります。"},
		"remove.restoreHint":       {"恢复到审查列表，不会重新启动审查或重新发布。", "Restore to the review list without starting a review or publishing.", "レビューや公開を再実行せず、一覧に戻します。"},
		"remove.confirm":           {"移至回收站", "Move to Trash", "ゴミ箱へ移動"},
		"remove.confirmRestore":    {"恢复到列表", "Restore to list", "一覧に戻す"},
		"remove.restore":           {"恢复", "Restore", "復元"},
		"remove.bulk":              {"批量删除", "Remove…", "一括削除"},
		"remove.bulkRestore":       {"批量恢复", "Restore…", "一括復元"},
		"remove.total":             {"共 %d 条", "%d items", "全 %d 件"},
		"remove.selected":          {"已选 %d / %d", "%d of %d selected", "%d / %d 件を選択"},
		"remove.selectAll":         {"全选", "Select all", "すべて選択"},
		"remove.selectNone":        {"取消全选", "Deselect all", "選択を解除"},
		"remove.moved":             {"已移入回收站，可恢复 · %d 条", "Moved %d to Trash", "%d 件をゴミ箱に移動しました"},
		"remove.restored":          {"已恢复 %d 条", "Restored %d items", "%d 件を復元しました"},
		"remove.empty":             {"回收站为空", "Trash is empty", "ゴミ箱は空です"},
		"remove.cancelWork":        {"同时取消这次审查，恢复列表不会重启任务", "Also cancel this review. Restoring the row will not restart it.", "このレビューも中止する。復元しても再開されません。"},
		"remove.discard":           {"同时丢弃未发布草稿，丢弃后无法恢复草稿", "Also discard the unpublished draft permanently", "未公開の下書きも破棄する。下書きは復元できません。"},
		"remove.stopConfirm":       {"取消审查并删除", "Cancel review and remove", "中止して削除"},
		"remove.discardConfirm":    {"丢弃草稿并删除", "Discard draft and remove", "下書きを破棄して削除"},
		"remove.receipt":           {"发布或核对仍会继续。恢复列表后可查看结果。", "Publication or reconciliation continues. Restore the row to check the result.", "投稿または照合は継続します。復元すると結果を確認できます。"},
		"remove.scheduled":         {"现有监控规则仍生效。新任务或新提交将重新出现。", "Monitoring continues. New work or a new commit will appear again.", "監視は続きます。新しい処理やコミットで再表示されます。"},
	})
}
