package tray

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func (a *App) prActions(c *ui.Context, it PRItem, d *prDetails) {
	disabled := !a.canAct() || a.isBusy("pr.action") || a.isBusy("pr.preview")
	ui.Row(c).FillWidth().Gap(sp2).AlignItems(ui.Center).Children(func() {
		switch {
		case it.Attention == attnReconcile:
			if ui.PrimaryButton(c, a.T("pr.reconcile")).Disabled(disabled).Clicked() {
				a.askReview(it, "reconcile")
			}
		case it.Kind == kindRunning && (it.View.Publishing || it.Draft != nil && it.Draft.Posting):
			muted(c, a.T("stage.publishing"))
		case it.Kind == kindRunning || it.View.Request != nil:
			if ui.Button(c, a.T("pr.stop")).Disabled(disabled).Clicked() {
				a.askReview(it, "stop")
			}
		case it.Draft != nil && it.Draft.Status == store.DraftOpen && it.Kind != kindClosed:
			if ui.PrimaryButton(c, a.T("pr.publish")).Disabled(disabled || d.draft.ID != it.Draft.ID || d.draftErr != nil || it.View.Head == "").Clicked() {
				a.previewPublication(it, d)
			}
			if dangerButton(c, a.T("pr.discard")).Disabled(disabled).Clicked() {
				a.askReview(it, "discard")
			}
		case it.Kind == kindFailed && it.Attention == attnFailed:
			if ui.PrimaryButton(c, a.T("common.retry")).Disabled(disabled).Clicked() {
				if ids := failedIDs([]PRItem{it}); len(ids) > 0 {
					a.previewRetry(ids)
				} else {
					a.reviewAgain(it)
				}
			}
		case it.Kind != kindClosed:
			if ui.Button(c, a.T("pr.review")).Disabled(disabled).Clicked() {
				a.reviewAgain(it)
			}
		}
		if ui.Button(c, a.T("common.openGH")).Disabled(a.OpenURL == nil).Clicked() {
			a.toastErr(a.OpenURL(it.URL))
		}
	})
}
func (a *App) reviewAgain(it PRItem) {
	m := manualForm{open: true, repo: it.Repo, number: strconv.Itoa(it.Number)}
	if at := it.failureAttempt(); at != nil && at.Params != nil {
		m.params = *at.Params
	}
	a.prs.manual = m
}
func (a *App) manualDialog(c *ui.Context) {
	m := &a.prs.manual
	ui.Modal(c.Key("manual"), &m.open, func() {
		ui.Column(c).Width(495).Gap(sp3).Children(func() {
			ui.Text(c, a.T("pr.manual")).FontSize(fsTitle).Bold()
			names := []string{}
			for _, r := range a.snap.Inventory.Repos {
				if r.InScope {
					names = append(names, r.Name)
				}
			}
			ui.Row(c).FillWidth().Gap(sp2).AlignItems(ui.Center).Children(func() {
				ui.Combobox(c, &m.repo, names).Grow(1).Placeholder("owner/repo").Label(a.T("nav.repos"))
				ui.Text(c, "#")
				ui.TextInput(c, &m.number).Width(100).Placeholder("123").Label(a.T("pr.number"))
			})
			fieldRow(c, a.T("pr.model"), "", func() { a.modelPicker(c, "manual.model", &m.params.Model, a.cfg.work.Model) })
			effortField(c, a, &m.params.Effort, a.cfg.work.Effort)
			ui.Checkbox(c, &m.params.Full, a.T("pr.full"))
			ui.Checkbox(c, &m.params.Fresh, a.T("pr.fresh"))
			repo := strings.TrimSpace(m.repo)
			num, err := strconv.Atoi(strings.TrimSpace(m.number))
			ok := store.ValidRepoName(repo) && err == nil && num > 0 && a.canAct()
			if a.dialogButtons(c, &m.open, a.T("pr.start"), ok && !a.isBusy("pr.action"), false) {
				params := m.params
				want := prRef(repo, num)
				var key state.PRKey
				a.do("pr.action", func(ctx context.Context) error {
					var err error
					key, _, err = a.client.RequestReview(ctx, want, params, "tray")
					return err
				}, func(err error) {
					if err != nil {
						a.toastErr(err)
						return
					}
					a.openPR(key.FullName(), key.Number)
					a.toast(a.T("pr.requested"))
				})
			}
		})
	})
}

func (a *App) askReview(it PRItem, action string) {
	dialog := reviewDialog{open: true, action: action, key: it.Key, head: it.View.Head, identity: a.identity(), revision: a.snap.Config.Revision}
	if it.Draft != nil {
		dialog.id, dialog.intent = it.Draft.ID, it.Draft.PublishIntentID
	}
	a.prs.dialog = dialog
}

func (a *App) openHistorical(id, key string) {
	var result api.DraftReview
	a.query("pr.preview", func(ctx context.Context) error {
		var err error
		result, err = a.client.DraftReview(ctx, id, nil)
		return err
	}, func(err error) {
		if err != nil {
			a.toastErr(err)
			return
		}
		if a.prs.selected == key && key == prKey(result.Owner+"/"+result.Repo, result.Number) {
			a.prs.dialog = reviewDialog{open: true, action: "older", key: key, preview: result, head: result.HeadSHA}
		}
	})
}

func (a *App) previewPublication(it PRItem, d *prDetails) {
	a.askReview(it, "publish")
	q := a.prs.dialog
	a.prs.dialog.open = false
	q.drops = d.drops()
	a.query("pr.preview", func(ctx context.Context) error {
		var err error
		q.preview, err = a.client.DraftReview(ctx, q.id, q.drops)
		return err
	}, func(err error) {
		if err != nil {
			a.toastErr(err)
			return
		}
		if !a.reviewValid(q) || a.prs.detail != d || !slices.Equal(d.drops(), q.drops) {
			a.toast(a.T("pr.changed"))
			return
		}
		delete(a.prs.receipts, q.key)
		a.prs.dialog = q
	})
}

func (a *App) reviewValid(q reviewDialog) bool {
	it, ok := a.selectedPR()
	if !ok || it.Key != q.key || it.View.Head != q.head || a.identity() != q.identity || a.snap.Config.Revision != q.revision || !a.canAct() {
		return false
	}
	if q.action == "stop" {
		return !it.View.Publishing && (it.View.Request != nil || it.Kind == kindRunning)
	}
	d := it.Draft
	if d == nil || d.ID != q.id || d.Posting || it.View.Publishing || d.PublishIntentID != q.intent {
		return false
	}
	if q.action == "reconcile" {
		return q.intent != "" && d.HasPublishIntent
	}
	if d.HasPublishIntent || d.Status != store.DraftOpen || it.Kind == kindClosed {
		return false
	}
	if q.action == "discard" {
		return true
	}
	return q.action == "publish" && q.identity != "" && a.snap.AuthErr == nil && a.snap.Auth.IdentityError == "" && q.head != "" &&
		q.head == q.preview.HeadSHA && q.head == d.HeadSHA && prKey(q.preview.Owner+"/"+q.preview.Repo, q.preview.Number) == q.key
}

func (a *App) prDialogs(c *ui.Context) {
	q := &a.prs.dialog
	ui.Modal(c.Key("confirm-review"), &q.open, func() {
		w, h := c.Size()
		ui.Column(c).Width(min(680, w-96)).Gap(sp3).Children(func() {
			ui.Text(c, a.T("pr."+q.action)).FontSize(fsSection).Bold()
			ui.Text(c, q.key+"  "+shortHead(q.head)).Selectable()
			if q.action == "publish" || q.action == "older" {
				if q.action == "publish" {
					ui.Text(c, a.Tf("pr.publishAs", q.identity, len(q.preview.Comments), len(q.drops)))
				}
				ui.Scroll(c).Height(min(470, h-255)).FillWidth().Children(func() {
					ui.Column(c).FillWidth().Gap(sp2).Padding(sp2).Children(func() {
						renderMD(c, q.preview.Body)
						for _, line := range q.preview.Comments {
							ui.Text(c, fmt.Sprintf("%s:%d", line.Path, line.Line)).FontWeight(600).FillWidth()
							renderMD(c, line.Body)
						}
					})
				})
			} else {
				ui.Text(c, a.T("pr.ask."+q.action)).FillWidth()
			}
			if q.action == "older" {
				if ui.Button(c, a.T("common.close")).Clicked() {
					q.open = false
				}
				return
			}
			valid := a.reviewValid(*q)
			if !valid {
				ui.Text(c, a.T("pr.changed")).TextColor(pal(c).Danger)
			}
			if a.dialogButtons(c, &q.open, a.T("pr."+q.action), valid && !a.isBusy("pr.action"), q.action == "discard" || q.action == "stop") {
				a.executeReview(*q)
			}
		})
	})
}

func (a *App) executeReview(q reviewDialog) {
	if !a.reviewValid(q) {
		a.toast(a.T("pr.changed"))
		return
	}
	var result runner.PostResult
	changed := errors.New(a.T("pr.changed"))
	a.do("pr.action", func(ctx context.Context) error {
		var err error
		switch q.action {
		case "publish":
			auth, e := a.client.GitHubAuth(ctx, true, false)
			if e != nil {
				return e
			}
			if auth.IdentityError != "" || !strings.EqualFold(auth.VerifiedLogin, q.identity) {
				return changed
			}
			latest, e := a.client.DraftReview(ctx, q.id, q.drops)
			if e != nil {
				return e
			}
			if !reflect.DeepEqual(q.preview, latest) {
				return changed
			}
			result, err = a.client.PostDraftAs(ctx, q.id, q.drops, q.identity, q.head)
		case "reconcile":
			result, err = a.client.ReconcileDraft(ctx, q.id, q.intent)
		case "discard":
			err = a.client.DiscardDraft(ctx, q.id)
		case "stop":
			err = a.client.CancelReview(ctx, q.key)
		default:
			return changed
		}
		return err
	}, func(err error) {
		if err != nil {
			a.toastErr(err)
		} else {
			a.toast(a.T("common.done"))
		}
		if err == nil && q.id != "" {
			delete(a.prs.exclusions, q.id)
		}
		if q.action == "publish" || q.action == "reconcile" {
			if a.identity() == q.identity {
				if a.prs.receipts == nil {
					a.prs.receipts = map[string]postReceipt{}
				}
				a.prs.receipts[q.key] = postReceipt{id: q.id, identity: q.identity, head: q.head, result: result, err: err}
			}
		}
		if a.prs.detail != nil && a.prs.detail.key == q.key {
			a.prs.detail = nil
		}
	})
}

func failedIDs(rows []PRItem) []string {
	var out []string
	for _, it := range rows {
		if it.Attention != attnFailed {
			continue
		}
		if at := it.failureAttempt(); at != nil && at.ID != "" && (it.View.Head == "" || strings.EqualFold(it.View.Head, at.Head)) {
			out = append(out, at.ID)
		}
	}
	return out
}

func (a *App) previewRetry(ids []string) {
	if len(ids) == 0 || a.prs.batch.running() {
		return
	}
	var preview engine.BatchPreview
	filter := engine.BatchFilter{AttemptIDs: slices.Clone(ids)}
	a.query("batch", func(ctx context.Context) error {
		var err error
		preview, err = a.client.PreviewBatchRetry(ctx, filter)
		return err
	}, func(err error) {
		if err != nil {
			a.toastErr(err)
			return
		}
		a.prs.batch = batchView{open: true, preview: preview, id: "tray-" + preview.ID}
	})
}

func (a *App) retryBatch(action string) {
	b := a.prs.batch
	commit := engine.BatchCommit{PreviewID: b.preview.ID, Account: b.preview.Account, BatchID: b.id, All: true}
	var result engine.BatchProgress
	a.do("batch", func(ctx context.Context) error {
		var err error
		switch action {
		case "commit":
			result, err = a.client.CommitBatchRetry(ctx, commit)
		case "stop":
			result, err = a.client.StopBatchRetry(ctx, b.progress.BatchID)
		default:
			result, err = a.client.BatchRetryProgress(ctx, b.progress.BatchID)
		}
		return err
	}, func(err error) {
		if err != nil {
			a.toastErr(err)
			return
		}
		a.prs.batch.progress = result
	})
}

func (a *App) batchDialog(c *ui.Context) {
	b := &a.prs.batch
	ui.Modal(c.Key("batch"), &b.open, func() {
		_, h := c.Size()
		ui.Column(c).Width(520).Gap(sp3).Children(func() {
			preview := b.progress.BatchID == ""
			items := b.progress.Items
			if preview {
				items = b.preview.Items
				ui.Text(c, a.Tf("pr.batchConfirm", b.preview.Retryable, b.preview.Verify, b.preview.Account)).Bold()
			} else {
				ui.Text(c, a.T("pr.batch")).Bold()
			}
			ui.Scroll(c).Height(min(330, h-220)).FillWidth().Children(func() {
				ui.Column(c).FillWidth().Gap(sp2).Children(func() {
					for _, it := range items {
						ui.Text(c, prID(it.Key)+"  "+shortHead(it.Head)+"  "+a.stage(it.Status)+"  "+it.Reason).Selectable().FillWidth()
					}
				})
			})
			busy := a.isBusy("batch") || !a.canAct()
			ui.Row(c).FillWidth().Gap(sp2).Justify(ui.End).Children(func() {
				if ui.Button(c, a.T("common.close")).Clicked() {
					b.open = false
				}
				if preview {
					if ui.PrimaryButton(c, a.T("common.retry")).Disabled(busy || b.preview.Retryable+b.preview.Verify == 0).Clicked() {
						a.retryBatch("commit")
					}
				} else if b.running() {
					if ui.Button(c, a.T("common.refresh")).Disabled(busy).Clicked() {
						a.retryBatch("refresh")
					}
					if dangerButton(c, a.T("pr.stopBatch")).Disabled(busy).Clicked() {
						a.retryBatch("stop")
					}
				} else {
					chip(c, a.T("common.done"), toneNeutral)
				}
			})
		})
	})
}

func init() {
	register(map[string]msg{
		"pr.review":        {"发起审查", "Review", "レビュー"},
		"pr.number":        {"PR 编号", "PR number", "PR 番号"},
		"pr.model":         {"模型", "Model", "モデル"},
		"pr.fresh":         {"不复用上次审查进度", "Start without a checkpoint", "前回の進捗を使わない"},
		"pr.full":          {"审查完整变更", "Review the full diff", "差分全体をレビュー"},
		"pr.start":         {"开始审查", "Start review", "レビュー開始"},
		"pr.requested":     {"已提交审查请求", "Review requested", "レビューを依頼しました"},
		"pr.stop":          {"取消审查", "Cancel review", "レビューを中止"},
		"pr.publish":       {"发布", "Publish", "公開"},
		"pr.discard":       {"丢弃草稿", "Discard draft", "下書きを破棄"},
		"pr.reconcile":     {"核对发布结果", "Check publication", "公開結果を照合"},
		"pr.ask.stop":      {"取消此 PR 的审查请求或正在执行的审查？", "Cancel the request or running review for this PR?", "この PR の依頼または進行中のレビューを中止しますか？"},
		"pr.ask.discard":   {"草稿将被丢弃，无法恢复。", "This will permanently discard the draft.", "この下書きを破棄すると元に戻せません。"},
		"pr.ask.reconcile": {"核对上次提交到 GitHub 的结果，再决定是否需要重试。", "Check the previous GitHub submission before retrying.", "再試行の前に GitHub への前回の送信結果を確認します。"},
		"pr.publishAs":     {"以 @%s 发布，行内评论 %d 条，已排除 %d 条", "Posting as @%s · %d inline · %d excluded", "@%s として公開、行内 %d 件、除外 %d 件"},
		"pr.batchConfirm":  {"重试 %d 个，待核实 %d 个 · @%s", "Retry %d and verify %d · @%s", "再試行 %d 件、確認 %d 件 · @%s"},
		"pr.stopBatch":     {"停止剩余任务", "Stop remaining jobs", "残りを停止"},
	})
}
