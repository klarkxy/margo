package tray

import (
	"fmt"
	"strings"

	cuiChoice "github.com/ELY-Open-Source/CrychicUI/choice"
	"github.com/ELY-Open-Source/CrychicUI/layout"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

func (a *App) batchDialog() {
	b := &a.prs.batch
	openSig := bindSignal(a, &b.open)
	ui.Watch(openSig.Get, func(v, prev bool) {
		if !v && prev && b.open {
			b.open = false
			a.bump()
		}
	})
	size := ui.Current().Size()
	ui.Dialog(openSig, func(panel ui.Element) {
		panel.Style(
			s.MaxWidth(func() s.Length { return s.Px(min(max(320, size.Get().Width-48), 580)) }),
			s.MaxHeight(func() s.Length { return s.Px(max(280, size.Get().Height-48)) }),
		)
		ui.Column().Style(
			s.Width(func() s.Length { return s.Px(min(530, max(320, size.Get().Width-96))) }),
			s.Gap(sp3),
		).Children(func() {
			ui.DynamicOn(func() string {
				a.watch()
				items := b.progress.Items
				if !b.tracking() || b.pending.BatchID != "" {
					items = b.preview.Items
				}
				var sb strings.Builder
				fmt.Fprintf(&sb, "%t|%t|%s|%s|%s|%t|%t|%s|%d|",
					b.tracking(), b.pending.BatchID != "", b.id, b.preview.ID,
					b.progress.BatchID, b.progress.Done, b.progress.Stopped, b.notice, len(b.others))
				for _, it := range items {
					sb.WriteString(it.AttemptID)
					sb.WriteByte(':')
					sb.WriteString(it.Status)
					sb.WriteByte(':')
					sb.WriteString(it.Reason)
					sb.WriteByte(',')
				}
				return sb.String()
			}, func(_ string) {
				preview, pending := !b.tracking(), b.pending.BatchID != ""
				items := b.progress.Items
				if preview {
					items = b.preview.Items
					ui.Text(func() string {
						a.watch()
						selected, total := b.selection()
						return a.Tf("pr.batchConfirm", len(selected), total, b.preview.Account)
					}).Style(s.FontWeight(s.Bold), s.TextColor(s.Palette.Text))
					ui.Text(a.T("pr.batchWarning")).Style(fillW, s.TextColor(s.Palette.Warning))
				} else {
					ui.Row().Style(fillW, s.Gap(sp2), s.Align(s.Center)).Children(func() {
						ui.Text(a.T("pr.batch")).Style(s.FontWeight(s.Bold), s.TextColor(s.Palette.Text))
						muted("@"+b.account()).Style(grow1, s.SingleLine(true))
						switch {
						case b.progress.Done && b.progress.Stopped:
							chip(a.T("stage.stopped"), toneNeutral)
						case b.progress.Done:
							chip(a.T("common.done"), toneNeutral)
						case b.progress.Stopped:
							chip(a.T("batch.stopping"), toneWarning)
						case b.progress.BatchID != "":
							chip(a.T("stage.running"), toneAccent)
						}
					})
					if pending {
						items = b.preview.Items
					}
					if b.notice != "" {
						ui.Text(a.T(b.notice)).Style(fillW, s.TextColor(s.Palette.Warning))
					} else if b.progress.BatchID == "" {
						muted(a.T("common.loading"))
					}
				}
				ui.Show(func() bool {
					a.watch()
					return (preview || b.notice == "batch.missing") && !a.batchValid(*b)
				}, func() {
					ui.Text(a.T("pr.changed")).Style(fillW, s.TextColor(colDangerInk))
				}, func() {
					if b.notice == "batch.missing" {
						muted(a.T("pr.batchWarning")).Style(fillW)
					}
				})
				layout.ScrollArea(func() {
					ui.Column().Style(fillW, s.Gap(sp2)).Children(func() {
						for _, item := range items {
							it := item
							line := prID(it.Key) + "  " + shortHead(it.Head)
							if !pending {
								line += "  " + a.stage(it.Status)
								if it.Reason != "" && it.Reason != it.Status {
									line += "  " + a.stage(it.Reason)
								}
							}
							if preview && batchEligible(it) {
								attemptID := it.AttemptID
								includeSig := bindValue(a, func() bool { return !b.excluded[attemptID] })
								cuiChoice.Check(line, includeSig).Key(attemptID).OnChange(func() {
									if b.excluded == nil {
										b.excluded = map[string]bool{}
									}
									if includeSig.Peek() {
										delete(b.excluded, attemptID)
									} else {
										b.excluded[attemptID] = true
									}
									a.bump()
								})
							} else {
								ui.Text(line).Style(fillW).Selectable()
							}
						}
					})
				}).Style(
					fillW,
					s.MaxHeight(func() s.Length { return s.Px(min(330, max(120, size.Get().Height-310))) }),
				)
				busy := func() bool {
					a.watch()
					return a.isBusy("batch") || !a.batchOnline() || !strings.EqualFold(a.identity(), b.account())
				}
				ui.Row().Style(fillW, s.Gap(sp2), s.Wrap(true), s.Justify(s.End)).Children(func() {
					actionButton(a.T("common.close"), func() {
						b.open = false
						a.bump()
					})
					if preview {
						primaryButton(a.T("common.retry"), func() {
							a.retryBatch("commit")
						}).Disabled(func() bool {
							selected, _ := b.selection()
							return busy() || !a.batchValid(*b) || len(selected) == 0
						})
						return
					}
					if b.pending.BatchID == "" && len(b.others) > 0 {
						actionButton(a.T("batch.next"), func() {
							a.nextBatch(true)
						}).Disabled(busy)
					}
					if !b.running() {
						return
					}
					if b.canForget() {
						actionButton(a.T("batch.forget"), func() {
							a.forgetBatch()
						}).Disabled(busy)
					}
					actionButton(a.T("common.refresh"), func() {
						a.retryBatch("refresh")
					}).Disabled(busy)
					if b.notice == "batch.missing" {
						primaryButton(a.T("batch.replay"), func() {
							a.retryBatch("commit")
						}).Disabled(func() bool {
							return busy() || !a.batchValid(*b)
						})
					}
					if b.progress.BatchID != "" && !b.progress.Stopped {
						dangerButton(a.T("pr.stopBatch"), func() {
							a.retryBatch("stop")
						}).Disabled(busy)
					}
				})
			})
		})
	})
}

func init() {
	register(map[string]msg{
		"batch.submitting":      {"正在提交已确认的任务…", "Submitting the confirmed jobs…", "確認済みのタスクを送信中…"},
		"batch.unknown":         {"提交可能已受理，请刷新进度，勿重复提交。退出跟踪不会停止任务。", "The batch may have been accepted. Refresh before retrying. Jobs can continue after you stop tracking.", "送信済みの可能性があります。再送する前に進捗を更新してください。追跡を終了してもタスクは停止しません。"},
		"batch.missing":         {"未查到批次。可用原批次和原选择重试，或退出跟踪。退出不会停止任务。", "Batch not found. Retry the same selection or stop tracking. Jobs already running will continue.", "一括処理が見つかりません。同じ ID と選択内容で再送するか、タスクを停止せずに追跡を終了できます。"},
		"batch.gone":            {"批次已失效或不属于当前账号。可重新预览。", "Batch unavailable for this account. You can preview again.", "このアカウントで一括処理を確認できません。再度プレビューできます。"},
		"batch.unavailable":     {"进度暂时不可用，请刷新重试。退出跟踪不会停止任务。", "Progress unavailable. Refresh to try again. Jobs can continue after you stop tracking.", "進捗を取得できません。更新してください。追跡を終了してもタスクは停止しません。"},
		"batch.stopping":        {"已停止派发，等待收尾", "Dispatch stopped · finishing", "追加実行を停止・終了待ち"},
		"batch.next":            {"下一批", "Next batch", "次の一括処理"},
		"batch.replay":          {"按原选择重试", "Retry selection", "同じ選択で再送"},
		"batch.forget":          {"退出跟踪", "Stop tracking", "追跡を終了"},
		"stage.finished":        {"已结束", "Finished", "終了"},
		"stage.storage":         {"等待保存", "Waiting for storage", "保存待ち"},
		"stage.error":           {"错误", "Error", "エラー"},
		"stage.request_missing": {"请求已失效", "Request missing", "依頼が見つかりません"},
		"stage.account_changed": {"账号已切换", "Account changed", "アカウント変更"},
	})
}
