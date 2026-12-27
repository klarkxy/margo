package tray

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func (a *App) prActions(c *ui.Context, it PRItem, d *prDetails) {
	disabled := !a.canAct() || a.isBusy("pr.action") || a.isBusy("pr.preview")
	ui.Row(c).FillWidth().Wrap().Gap(sp2).AlignItems(ui.Center).Children(func() {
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
			if ui.PrimaryButton(c, a.T("pr.publish")).Disabled(disabled || !a.snap.Status.Workbench || !d.readyToPost(it)).Clicked() {
				a.previewPublication(it, d)
			}
			if dangerButton(c, a.T("pr.discard")).Disabled(disabled).Clicked() {
				a.askReview(it, "discard")
			}
		case it.Kind == kindFailed && it.Attention == attnFailed:
			if modelFailure(it.failureAttempt()) && ui.Button(c, a.T("failure.models")).Clicked() {
				a.jumpSettings("models")
			}
			if ui.PrimaryButton(c, a.T("common.retry")).Disabled(disabled).Clicked() {
				a.reviewAgain(it)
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
	// A single retry is a manual request, like "margo jobs retry".
	// Batch retries use watch publication policy and require a separate preview.
	if at := it.failureAttempt(); at != nil && it.Attention == attnFailed {
		m.retryID, m.head, m.account = at.ID, it.View.Head, a.identity()
		if at.Params != nil {
			m.params = *at.Params
			m.params.Fresh = false
		}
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
			ui.Row(c).FillWidth().Gap(sp2).AlignItems(ui.Center).Disabled(m.retryID != "").Children(func() {
				ui.Combobox(c, &m.repo, names).Grow(1).Placeholder("owner/repo").Label(a.T("nav.repos"))
				ui.Text(c, "#")
				ui.TextInput(c, &m.number).Width(100).Placeholder("123").Label(a.T("pr.number"))
			})
			fieldRow(c, a.T("pr.model"), "", func() { a.modelPicker(c, "manual.model", &m.params.Model, a.cfg.base.Model) })
			effortField(c, a, &m.params.Effort, a.cfg.base.Effort)
			ui.Checkbox(c, &m.params.Full, a.T("pr.full"))
			ui.Checkbox(c, &m.params.Fresh, a.T("pr.fresh"))
			repo := strings.TrimSpace(m.repo)
			num, err := strconv.Atoi(strings.TrimSpace(m.number))
			ok := store.ValidRepoName(repo) && err == nil && num > 0 && a.canAct()
			if m.retryID != "" {
				it, found := a.selectedPR()
				if !found || m.head != it.View.Head || m.account != a.identity() || it.Key != prKey(repo, num) || it.View.Request != nil || it.View.Running != nil || !slices.Contains(failedIDs([]PRItem{it}), m.retryID) {
					ui.Text(c, a.T("pr.changed")).TextColor(pal(c).Danger)
					ok = false
				} else {
					muted(c, a.T("pr.retryLocal")).FillWidth()
				}
			}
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
	if it.View.Request != nil {
		dialog.requestID = it.View.Request.ID
	}
	if it.View.Running != nil {
		dialog.attemptID = it.View.Running.ID
	}
	if it.Draft != nil && action != "stop" {
		dialog.id, dialog.intent, dialog.draftHead = it.Draft.ID, it.Draft.PublishIntentID, it.Draft.HeadSHA
	}
	a.prs.dialog = dialog
}

func (a *App) openHistorical(id, key string) {
	var result api.DraftReview
	legacy, account := !a.snap.Status.Workbench, a.identity()
	a.query("pr.preview", func(ctx context.Context) error {
		if !legacy {
			var err error
			result, err = a.client.DraftReview(ctx, id, nil)
			// A non-nil list, including [], identifies reviews with complete
			// recheck and partial-receipt metadata.
			if err != nil || result.PendingRecheckIDs != nil {
				return err
			}
		}
		d, body, err := a.client.DraftPreview(ctx, id, nil)
		if err != nil {
			return err
		}
		if d.ID != id {
			return store.ErrDraftNotFound
		}
		if legacy {
			result = api.DraftReview{Owner: d.Owner, Repo: d.Repo, Number: d.Number, HeadSHA: d.HeadSHA, Body: body}
		} else if result.HeadSHA != d.HeadSHA || prKey(result.Owner+"/"+result.Repo, result.Number) != prKey(d.Owner+"/"+d.Repo, d.Number) {
			return store.ErrDraftNotFound
		}
		result.Rechecks, result.Incomplete = d.ReviewRechecks(), coverageIncomplete(d)
		result.PendingRechecks, result.PendingRecheckIDs = len(d.PendingRechecks), d.PendingRechecks
		if d.Posted != nil && d.Posted.Partial {
			result.Partial, result.PlannedVerdict = true, d.Posted.Verdict
		}
		return nil
	}, func(err error) {
		if err != nil {
			a.toastErr(err)
			return
		}
		if a.identity() == account && a.prs.selected == key && key == prKey(result.Owner+"/"+result.Repo, result.Number) {
			a.prs.dialog = reviewDialog{open: true, action: "older", key: key, preview: result, head: result.HeadSHA}
		}
	})
}

func (a *App) previewPublication(it PRItem, d *prDetails) {
	a.askReview(it, "publish")
	q := a.prs.dialog
	a.prs.dialog.open = false
	q.detail = d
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
		if !a.reviewValid(q) {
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
		if it.View.Publishing || it.Draft != nil && it.Draft.Posting {
			return false
		}
		if q.requestID != "" {
			return it.View.Request != nil && it.View.Request.ID == q.requestID
		}
		return q.attemptID != "" && it.View.Running != nil && it.View.Running.ID == q.attemptID
	}
	d := it.Draft
	if d == nil || d.ID != q.id || d.HeadSHA != q.draftHead || d.Posting || it.View.Publishing || d.PublishIntentID != q.intent {
		return false
	}
	if q.action == "reconcile" {
		return q.intent != "" && d.HasPublishIntent && q.identity != ""
	}
	if d.HasPublishIntent || d.Status != store.DraftOpen || it.Kind == kindClosed {
		return false
	}
	if q.action == "discard" {
		return true
	}
	if q.action == "takeover" {
		return d.CanTakeOver && d.PublishStatus == engine.PublicationDeferred && q.identity != "" && q.draftHead != "" &&
			(q.head == "" || strings.EqualFold(q.draftHead, q.head)) && (q.detail == nil || q.detail == a.prs.detail)
	}
	if q.action != "publish" || q.preview.PendingRechecks > 0 || q.detail == nil || a.prs.detail != q.detail || !q.detail.readyToPost(it) || !slices.Equal(q.detail.drops(), q.drops) {
		return false
	}
	return a.snap.Status.Workbench && q.identity != "" && a.snap.AuthErr == nil && a.snap.Auth.IdentityError == "" &&
		strings.EqualFold(q.head, q.preview.HeadSHA) && prKey(q.preview.Owner+"/"+q.preview.Repo, q.preview.Number) == q.key
}

func (a *App) prDialogs(c *ui.Context) {
	q := &a.prs.dialog
	ui.Modal(c.Key("confirm-review"), &q.open, func() {
		w, h := c.Size()
		ui.Column(c).Width(min(680, w-96)).Gap(sp3).Children(func() {
			ui.Text(c, a.T("pr."+q.action)).FontSize(fsSection).Bold()
			ui.Text(c, q.key+"  "+shortHead(fallback(q.draftHead, q.head))).Selectable()
			if q.draftHead != "" && q.head != "" && !strings.EqualFold(q.draftHead, q.head) {
				ui.Text(c, a.Tf("delivery.otherHead", shortHead(q.head))).FillWidth().TextColor(pal(c).Warning)
			}
			if q.action == "publish" || q.action == "older" {
				if q.action == "publish" {
					ui.Text(c, a.Tf("pr.publishAs", q.identity, len(q.preview.Comments), len(q.drops))).FillWidth()
				}
				ui.Scroll(c).Height(min(470, h-255)).FillWidth().Children(func() {
					ui.Column(c).FillWidth().Gap(sp2).Padding(sp2).Children(func() {
						if q.action == "older" {
							if q.preview.Incomplete {
								chip(c, a.T("pr.partial"), toneWarning).AlignSelf(ui.Start)
							}
							if q.preview.Partial {
								a.partialPublication(c, q.preview.PlannedVerdict)
							}
							if q.preview.PendingRechecks > 0 {
								ui.Text(c, a.Tf("delivery.pending", q.preview.PendingRechecks)).TextColor(pal(c).Warning).FillWidth()
							}
							a.recheckDetails(c, q.preview.Rechecks, q.preview.PendingRecheckIDs, q.preview.Partial)
						} else if q.preview.Incomplete || q.detail != nil && coverageIncomplete(q.detail.draft) {
							ui.Text(c, a.T("delivery.confirmPartial")).TextColor(pal(c).Warning).FillWidth()
						}
						if q.action == "publish" && q.preview.ResolutionReplies > 0 {
							muted(c, a.Tf("delivery.resolutions", q.preview.ResolutionReplies)).FillWidth()
						}
						if q.preview.BodyTruncated {
							ui.Text(c, a.T("delivery.truncated")).TextColor(pal(c).Warning).FillWidth()
						}
						renderMD(c, q.preview.Body)
						for _, line := range q.preview.Comments {
							ui.Text(c, fmt.Sprintf("%s:%d", line.Path, line.Line)).FontWeight(600).FillWidth()
							renderMD(c, line.Body)
						}
					})
				})
			} else {
				if q.action == "reconcile" && q.identity != "" {
					ui.Text(c, a.Tf("delivery.account", q.identity)).FillWidth()
				}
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
			label := a.T("pr." + q.action)
			switch q.action {
			case "takeover", "reconcile", "publish":
				label = a.T("delivery.confirm." + q.action)
			}
			if a.dialogButtons(c, &q.open, label, valid && !a.isBusy("pr.action"), q.action == "discard" || q.action == "stop") {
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
	original := a.prs.detail
	previous, hadEdit := a.prs.exclusions[q.id][q.findingID]
	var result runner.PostResult
	changed := errors.New(a.T("pr.changed"))
	a.do("pr.action", func(ctx context.Context) error {
		var err error
		if q.action == "publish" || q.action == "reconcile" {
			auth, e := a.client.GitHubAuth(ctx, true, false)
			if e != nil {
				return e
			}
			if auth.IdentityError != "" || !strings.EqualFold(auth.VerifiedLogin, q.identity) {
				return changed
			}
		}
		switch q.action {
		case "publish":
			latest, e := a.client.DraftReview(ctx, q.id, q.drops)
			if e != nil {
				return e
			}
			if !reflect.DeepEqual(q.preview, latest) {
				return changed
			}
			if q.preview.Digest != "" {
				result, err = a.client.PostDraftConfirmed(ctx, q.id, q.drops, q.identity, q.draftHead, q.preview.Digest)
			} else {
				// Older workbench services still get the account, head and client-side comparison.
				result, err = a.client.PostDraftAs(ctx, q.id, q.drops, q.identity, q.draftHead)
			}
		case "takeover":
			err = a.client.TakeOverDraft(ctx, q.id, q.draftHead, q.identity)
		case "reconcile":
			result, err = a.client.ReconcileDraftAs(ctx, q.id, q.intent, q.identity)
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
		if err == nil && a.identity() == q.identity {
			switch q.action {
			case "takeover":
				// A poll may already have replaced the deferred draft. Apply
				// only the requested change, without undoing a newer choice.
				d := a.prs.detail
				current, edited := a.prs.exclusions[q.id][q.findingID]
				if q.detail != nil && q.findingID != "" && d != nil && d.key == q.key && d.head == q.head &&
					d.draftID == q.id && d.account == q.identity && edited == hadEdit && current == previous {
					a.excludeFinding(d, q.findingID, q.exclude)
				}
			case "publish", "discard", "reconcile":
				delete(a.prs.exclusions, q.id)
			}
		}
		if q.action == "publish" || q.action == "reconcile" {
			if a.identity() == q.identity {
				if a.prs.receipts == nil {
					a.prs.receipts = map[string]postReceipt{}
				}
				a.prs.receipts[q.key] = postReceipt{id: q.id, identity: q.identity, head: q.draftHead, result: result, err: err}
			}
		}
		if d := a.prs.detail; d != nil && d.key == q.key && (q.action != "takeover" || d == original) {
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
	rev, login := a.snap.Config.Revision, a.identity()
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
		if login != a.identity() || rev != a.snap.Config.Revision {
			a.toast(a.T("pr.changed"))
			return
		}
		a.prs.batch = batchView{open: true, preview: preview, id: "tray-" + preview.ID, revision: rev, excluded: map[string]bool{}}
	})
}

func batchEligible(item engine.BatchItem) bool {
	return item.AttemptID != "" && (item.Status == "ready" || item.Status == "verify")
}

// The preview items drive both the checkboxes and the submitted scope.
// Aggregate counters cannot add a task that wasn't shown as selectable.
func (b batchView) selection() (ids []string, total int) {
	for _, item := range b.preview.Items {
		if !batchEligible(item) {
			continue
		}
		total++
		if !b.excluded[item.AttemptID] {
			ids = append(ids, item.AttemptID)
		}
	}
	return ids, total
}

func (a *App) retryBatch(action string) {
	b := a.prs.batch
	commit := engine.BatchCommit{PreviewID: b.preview.ID, Account: b.preview.Account, BatchID: b.id}
	if action == "commit" {
		if !a.batchValid(b) {
			a.toast(a.T("pr.changed"))
			return
		}
		commit.AttemptIDs, _ = b.selection()
		if len(commit.AttemptIDs) == 0 {
			return
		}
	}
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
		if a.prs.batch.id == b.id {
			a.prs.batch.progress = result
		}
	})
}

func (a *App) batchValid(b batchView) bool {
	return a.canAct() && b.revision == a.snap.Config.Revision && b.preview.Account != "" && strings.EqualFold(b.preview.Account, a.identity()) && (b.preview.ExpiresAt.IsZero() || time.Now().Before(b.preview.ExpiresAt))
}
func (a *App) batchDialog(c *ui.Context) {
	b := &a.prs.batch
	ui.Modal(c.Key("batch"), &b.open, func() {
		_, h := c.Size()
		ui.Column(c).Width(520).Gap(sp3).Children(func() {
			preview := b.progress.BatchID == ""
			selected, total := b.selection()
			items := b.progress.Items
			if preview {
				items = b.preview.Items
				ui.Text(c, a.Tf("pr.batchConfirm", len(selected), total, b.preview.Account)).Bold()
				ui.Text(c, a.T("pr.batchWarning")).TextColor(pal(c).Warning).FillWidth()
				if !a.batchValid(*b) {
					ui.Text(c, a.T("pr.changed")).TextColor(pal(c).Danger)
				}
			} else {
				ui.Text(c, a.T("pr.batch")).Bold()
			}
			ui.Scroll(c).MaxHeight(min(330, h-290)).FillWidth().Children(func() {
				ui.Column(c).FillWidth().Gap(sp2).Children(func() {
					for _, it := range items {
						line := prID(it.Key) + "  " + shortHead(it.Head) + "  " + a.stage(it.Status)
						if it.Reason != "" && it.Reason != it.Status {
							line += "  " + a.stage(it.Reason)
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
			busy := a.isBusy("batch") || !a.canAct()
			ui.Row(c).FillWidth().Gap(sp2).Justify(ui.End).Children(func() {
				if ui.Button(c, a.T("common.close")).Clicked() {
					b.open = false
				}
				if preview {
					if ui.PrimaryButton(c, a.T("common.retry")).Disabled(busy || !a.batchValid(*b) || len(selected) == 0).Clicked() {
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
		"stage.ready":          {"可重试", "Ready", "再試行可能"},
		"stage.verify":         {"待核实", "Needs verification", "要確認"},
		"stage.deferred":       {"等待处理", "Deferred", "保留"},
		"stage.paused":         {"已暂停", "Paused", "一時停止"},
		"stage.stale":          {"已失效", "Outdated", "期限切れ"},
		"stage.head_changed":   {"已有新提交", "New revision", "新しいリビジョン"},
		"stage.no_permission":  {"权限不足", "No permission", "権限不足"},
		"stage.closed":         {"已关闭", "Closed", "終了"},
		"stage.rate_limit":     {"等待额度", "Waiting for quota", "上限待ち"},
		"stage.retrying":       {"正在重试", "Retrying", "再試行中"},
		"stage.draft":          {"已有草稿", "Draft exists", "下書きあり"},
		"stage.publish_failed": {"发布失败", "Publication failed", "公開失敗"},
		"stage.missing_head":   {"缺少提交版本", "Missing revision", "リビジョン不明"},
		"stage.stopped":        {"已停止", "Stopped", "停止済み"},
		"stage.submitted":      {"已提交", "Submitted", "送信済み"},
	})
}

func init() {
	register(map[string]msg{
		"pr.retryLocal":   {"这次重试会生成本地草稿，发布需另行确认。", "This retry creates a local draft. Publishing requires confirmation.", "再試行の結果は下書きに保存され、公開には確認が必要です。"},
		"pr.batchWarning": {"批量重试遵循监控规则，符合自动发布条件的结果会直接发到 GitHub。", "Batch retries follow watch rules. Eligible reviews will be published to GitHub automatically.", "一括再試行では監視ルールに従い、対象のレビューは GitHub に自動公開されます。"},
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
		"pr.ask.reconcile": {"将核对上次发布。如果只发出了一部分，Margo 可能继续向 GitHub 发送剩余评论和审查正文，并完成回复、标签同步或清理未提交的审查。继续吗？", "Check the previous publication. If only part was sent, Margo may publish the remaining comments and review to GitHub, finish replies, sync labels or clean up pending reviews. Continue?", "前回の公開結果を照合します。一部のみ送信済みの場合、残りのコメントやレビューを GitHub に送信し、返信、ラベル同期、未送信レビューの削除を行うことがあります。続けますか？"},
		"pr.publishAs":     {"以 @%s 发布，行内评论 %d 条，已排除 %d 条", "Posting as @%s · %d inline · %d excluded", "@%s として公開、行内 %d 件、除外 %d 件"},
		"pr.batchConfirm":  {"已选 %d / %d 个重试任务 · @%s", "Selected %d of %d retries · @%s", "再試行 %d / %d 件選択 · @%s"},
		"pr.stopBatch":     {"停止剩余任务", "Stop remaining jobs", "残りを停止"},
	})
}
