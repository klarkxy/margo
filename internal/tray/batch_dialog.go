package tray

import (
	"strings"

	"github.com/egoist/mygo/ui"
)

func (a *App) batchDialog(c *ui.Context) {
	b := &a.prs.batch
	ui.Modal(c.Key("batch"), &b.open, func() {
		w, h := c.Size()
		ui.Column(c).Width(min(530, w-90)).Gap(sp3).Children(func() {
			preview, pending := !b.tracking(), b.pending.BatchID != ""
			var selected []string
			var total int
			items := b.progress.Items
			if preview {
				selected, total = b.selection()
				items = b.preview.Items
				ui.Text(c, a.Tf("pr.batchConfirm", len(selected), total, b.preview.Account)).Bold()
				ui.Text(c, a.T("pr.batchWarning")).TextColor(pal(c).Warning).FillWidth()
			} else {
				ui.Row(c).FillWidth().Gap(sp2).AlignItems(ui.Center).Children(func() {
					ui.Text(c, a.T("pr.batch")).Bold()
					muted(c, "@"+b.account()).Grow(1).SingleLine()
					switch {
					case b.progress.Done && b.progress.Stopped:
						chip(c, a.T("stage.stopped"), toneNeutral)
					case b.progress.Done:
						chip(c, a.T("common.done"), toneNeutral)
					case b.progress.Stopped:
						chip(c, a.T("batch.stopping"), toneWarning)
					case b.progress.BatchID != "":
						chip(c, a.T("stage.running"), toneAccent)
					}
				})
				if pending {
					items = b.preview.Items
				}
				if b.notice != "" {
					ui.Text(c, a.T(b.notice)).FillWidth().TextColor(pal(c).Warning)
				} else if b.progress.BatchID == "" {
					muted(c, a.T("common.loading"))
				}
			}
			if (preview || b.notice == "batch.missing") && !a.batchValid(*b) {
				ui.Text(c, a.T("pr.changed")).TextColor(pal(c).Danger).FillWidth()
			} else if b.notice == "batch.missing" {
				muted(c, a.T("pr.batchWarning")).FillWidth()
			}
			ui.Scroll(c).MaxHeight(min(330, h-310)).FillWidth().Children(func() {
				ui.Column(c).FillWidth().Gap(sp2).Children(func() {
					for _, it := range items {
						line := prID(it.Key) + "  " + shortHead(it.Head)
						if !pending {
							line += "  " + a.stage(it.Status)
							if it.Reason != "" && it.Reason != it.Status {
								line += "  " + a.stage(it.Reason)
							}
						}
						if preview && batchEligible(it) {
							include := !b.excluded[it.AttemptID]
							if ui.Checkbox(c.Key(it.AttemptID), &include, line).Changed() {
								if include {
									delete(b.excluded, it.AttemptID)
								} else {
									b.excluded[it.AttemptID] = true
								}
							}
						} else {
							ui.Text(c, line).Selectable().FillWidth()
						}
					}
				})
			})
			busy := a.isBusy("batch") || !a.batchOnline() || !strings.EqualFold(a.identity(), b.account())
			ui.Row(c).FillWidth().Gap(sp2).Wrap().Justify(ui.End).Children(func() {
				if ui.Button(c, a.T("common.close")).Clicked() {
					b.open = false
				}
				if preview {
					if ui.PrimaryButton(c, a.T("common.retry")).Disabled(busy || !a.batchValid(*b) || len(selected) == 0).Clicked() {
						a.retryBatch("commit")
					}
					return
				}
				if b.pending.BatchID == "" && len(b.others) > 0 && ui.Button(c, a.T("batch.next")).Disabled(busy).Clicked() {
					a.nextBatch(true)
					return
				}
				if !b.running() {
					return
				}
				if b.canForget() && ui.Button(c, a.T("batch.forget")).Disabled(a.isBusy("batch")).Clicked() {
					a.forgetBatch()
					return
				}
				if ui.Button(c, a.T("common.refresh")).Disabled(busy).Clicked() {
					a.retryBatch("refresh")
				}
				if b.notice == "batch.missing" && ui.PrimaryButton(c, a.T("batch.replay")).Disabled(busy || !a.batchValid(*b)).Clicked() {
					a.retryBatch("commit")
				}
				if b.progress.BatchID != "" && !b.progress.Stopped && dangerButton(c, a.T("pr.stopBatch")).Disabled(busy).Clicked() {
					a.retryBatch("stop")
				}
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
