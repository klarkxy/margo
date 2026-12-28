package tray

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/sink"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func (a *App) loadTimeline(d *prDetails, key state.PRKey, before string) {
	if d.loading {
		return
	}
	d.loading = true
	d.timelineErr = nil
	var page api.Timeline
	legacy := !a.snap.Status.Workbench
	a.query("", func(ctx context.Context) error {
		var err error
		if !legacy {
			page, err = a.client.Timeline(ctx, key, before)
		}
		var apiErr *api.Error
		if before == "" && (legacy || errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound) {
			records, legacyErr := a.client.PRAttempts(ctx, key, 200)
			page = api.BuildTimeline(nil, records, 0)
			return legacyErr
		}
		return err
	}, func(err error) {
		if a.prs.detail != d {
			return
		}
		d.loading = false
		d.timelineErr = err
		if err == nil {
			page = a.snap.reviewScope().timeline(key.FullName(), page)
			if before == "" {
				d.timeline = page
			} else {
				d.timeline.Events = append(d.timeline.Events, page.Events...)
				d.timeline.Before = page.Before
			}
		}
	})
}

func (a *App) loadDraft(d *prDetails) {
	if d.draftID == "" || d.fetching {
		return
	}
	d.fetching = true
	d.draftErr = nil
	id := d.draftID
	var draft store.Draft
	a.query("", func(ctx context.Context) error {
		var err error
		draft, _, err = a.client.DraftPreview(ctx, id, nil)
		return err
	}, func(err error) {
		if a.prs.detail != d {
			return
		}
		d.fetching = false
		if err == nil && (draft.Reply != nil || draft.ID != id || prKey(draft.Owner+"/"+draft.Repo, draft.Number) != d.key) {
			err = fmt.Errorf("%s", a.T("pr.changed"))
		}
		d.draftErr = err
		if err == nil {
			d.draft = draft
			edits := a.prs.exclusions[id]
			d.dropped = map[string]bool{}
			for _, k := range draft.RetryDrops {
				d.dropped[k] = true
			}
			maps.Copy(d.dropped, edits)
			for key := range d.dropped {
				if !d.selectableFinding(key) {
					delete(d.dropped, key)
					delete(edits, key)
				}
			}
		}
	})
}

func (d *prDetails) selectableFinding(id string) bool {
	return !slices.Contains(d.draft.PreviouslyPosted, id) && slices.ContainsFunc(d.draft.Findings, func(f finding.Finding) bool {
		return f.ID == id && postableFinding(f)
	})
}

func (a *App) details(it PRItem) *prDetails {
	id, sig := "", string(it.Kind)+":"+it.Reason
	if it.Historical && it.View.Last != nil {
		sig += ":history:" + it.View.Last.ID
	}
	if it.Draft != nil {
		id = it.Draft.ID
		sig += fmt.Sprint(it.Draft.Status, it.Draft.Posting, it.Draft.PublishIntentID, it.Draft.RetryDrops,
			it.Draft.HeadSHA, it.Draft.PublishStatus, it.Draft.PendingRecheckCount, it.Draft.Incomplete, it.Draft.CoverageStatus, it.View.AttemptsRevision,
			it.Draft.PostedPartial, a.snap.Config.Revision)
	} else if last := it.View.Last; last != nil && last.Head == it.View.Head && api.IsReviewDraft(last.DraftID, last.DraftKind) && it.Kind == kindDone {
		id = last.DraftID
	}
	if cur := it.View.Current; cur != nil {
		sig += cur.NextAt.String()
	}
	p := a.prs.detail
	if p == nil || p.key != it.Key || p.head != it.View.Head || p.draftID != id || p.account != a.identity() || p.signature != sig {
		p = &prDetails{key: it.Key, head: it.View.Head, draftID: id, account: a.identity(), signature: sig, revision: it.View.AttemptsRevision, opened: map[string]*bool{}}
		a.prs.detail = p
		a.loadTimeline(p, it.View.Key, "")
		a.loadDraft(p)
	} else if !p.loading && it.View.AttemptsRevision != p.revision {
		p.revision = it.View.AttemptsRevision
		a.loadTimeline(p, it.View.Key, "")
	}
	return p
}

func (a *App) prDetail(c *ui.Context, it PRItem) {
	d := a.details(it)
	p := pal(c)
	w, _ := c.Size()
	pad := float32(sp5)
	if w-navWidth(c)-a.prs.split < 480 {
		pad = sp3
	}
	ui.Scroll(c.Key("detail-" + it.Key)).Fill().Children(func() {
		ui.Column(c).FillWidth().Gap(sp2).Padding(sp5, pad).Children(func() {
			title := it.Title
			if title == "" {
				title = prID(it.View.Key)
			}
			ui.Text(c, title).FontSize(fsTitle).Bold().Selectable().FillWidth().TextColor(p.Text)
			ref := prID(it.View.Key)
			if it.Author != "" {
				ref += "   @" + it.Author
			}
			if it.View.Head != "" {
				ref += "   " + shortHead(it.View.Head)
			}
			muted(c, ref).Selectable().FillWidth()
			ui.Row(c).FillWidth().Gap(sp2).AlignItems(ui.Center).Margin(sp2, 0, sp1, 0).Children(func() {
				label, statusTone := a.T(kindKey(it.Kind)), kindTone(it.Kind)
				if it.Kind == kindDone && it.Draft != nil && it.Draft.Status == store.DraftPosted {
					label = a.postedLabel(it.Draft)
					if it.Draft.PostedPartial {
						statusTone = toneWarning
					}
				}
				chip(c, label, statusTone).Shrink(0)
				if reason := a.reason(it); reason != "" && reason != label {
					ui.Text(c, reason).Grow(1).Selectable().MaxLines(3).Tooltip(reason)
				}
			})
			a.publicationStatus(c, it, d)
			a.prActions(c, it, d)
			a.showReceipt(c, it)
			if it.Kind == kindRunning {
				a.liveReview(c, it, d)
			} else if last := it.View.Last; last != nil && last.ID != "" && !last.FinishedAt.IsZero() && time.Since(last.FinishedAt) <= 90*time.Second {
				a.frameHints.live = true
				if workers := a.attemptWorkers(it.Key, last.ID); len(workers) > 0 {
					ui.Collapsible(c.Key("recent"), a.T("stream.recent"), d.expanded("recent"), func() {
						a.directionRows(c, d, nil, workers)
					}).FillWidth()
				}
			}
			if d.draftID != "" {
				a.conclusion(c, d, it)
			}
			a.timeline(c, d, it)
		})
	})
}

func (a *App) liveReview(c *ui.Context, it PRItem, d *prDetails) {
	at := it.View.Running
	if at == nil {
		return
	}
	a.frameHints.live = at.ID != ""
	sectionTitle(c, a.T("pr.live"), nil)
	if a.snap.LiveErr != nil {
		muted(c, a.T("pr.liveUnavailable")).FillWidth().TextColor(pal(c).Warning)
	}
	details := a.attemptWorkers(it.Key, at.ID)
	plan := a.attemptPlan(it.Key, at.ID)
	var tokens int64
	active, waiting := 0, 0
	for _, worker := range details {
		if worker.State == review.WorkerQueued || worker.State == review.WorkerRetrying {
			waiting++
		} else if !worker.State.Terminal() {
			active++
		}
		if worker.Usage != nil {
			tokens += int64(worker.Usage.Total())
		}
	}
	// The live service evicts finished workers. Its current list is not
	// a denominator for progress and its partial usage can shrink.
	if at.Usage != nil && at.Usage.Total() > 0 {
		tokens = at.Usage.Total()
	}
	now := time.Now()
	ui.Row(c).FillWidth().Wrap().AlignItems(ui.Center).Gap(sp2).Padding(sp2, sp3).Background(pal(c).Surface).Radius(radius).Children(func() {
		if len(details) > 0 {
			chip(c, a.Tf("pr.progress", active, waiting), toneInfo)
		}
		if !at.StartedAt.IsZero() && !at.StartedAt.After(now) {
			muted(c, fmtDuration(now.Sub(at.StartedAt)))
		}
		if tokens > 0 {
			muted(c, fmtTokens(tokens)+" Token").Tooltip(a.T("pr.liveUsage"))
		}
	})
	if at.StageAt.After(at.StartedAt) && !at.StageAt.After(now) {
		muted(c, a.Tf("pr.stageElapsed", fmtDuration(now.Sub(at.StageAt))))
	}
	sectionTitle(c, a.T("pr.directions"), nil)
	if len(plan)+len(details) == 0 && a.snap.LiveErr == nil {
		muted(c, a.T("stream.planning")).FillWidth()
	}
	a.directionRows(c, d, plan, details)
}

func (a *App) workerRow(c *ui.Context, pr string, w review.LiveWorker) {
	p := pal(c)
	status := a.workerStateLabel(w)
	if w.Turn > 0 {
		status = a.Tf("pr.workerTurn", w.Turn, status)
	}
	label := a.workerLabel(w)
	ui.Column(c).FillWidth().Gap(sp1).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(sp2).Children(func() {
			ui.Text(c, label).Grow(1).MinWidth(0).MaxLines(3).Tooltip(label).FontWeight(600).Selectable()
			if ui.Button(c, a.T("stream.view")).Shrink(0).Label(a.Tf("stream.openWorker", label)).Disabled(w.ID == "" || !a.snap.Online).Clicked() {
				a.openWorkerStream(pr, w)
			}
		})
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(sp2).Children(func() {
			chip(c, status, workerTone(w.State)).Shrink(0)
			model := fallback(w.Model, w.HomeModel)
			muted(c, model).Grow(1).MinWidth(0).SingleLine().TruncateMiddle().Tooltip(model)
			if !w.UpdatedAt.IsZero() {
				muted(c, a.relTime(w.UpdatedAt)).Shrink(0).Tooltip(a.Tf("pr.updated", fmtClock(w.UpdatedAt)))
			}
		})
		if len(w.ActiveTools) > 0 {
			muted(c, strings.Join(w.ActiveTools, ", ")).FillWidth().Selectable()
		}
		if w.State == review.WorkerRetrying && w.LastActivity != "" {
			muted(c, firstLine(w.LastActivity)).FontSize(fsSmall).FillWidth().Selectable().MaxLines(2).Tooltip(w.LastActivity)
		}
		if w.Error != "" {
			ui.Text(c, firstLine(w.Error)).FontSize(fsSmall).TextColor(p.Danger).FillWidth().Selectable().MaxLines(2).Tooltip(w.Error)
		}
	})
}

func (a *App) conclusion(c *ui.Context, d *prDetails, it PRItem) {
	sectionTitle(c, a.T("pr.conclusion"), nil)
	if d.fetching {
		muted(c, a.T("common.loading"))
		return
	}
	if d.draftErr != nil {
		if banner(c, toneWarning, firstLine(errText(d.draftErr)), a.T("common.retry")) {
			a.loadDraft(d)
		}
		return
	}
	draft := &d.draft
	a.coverageDetails(c, *draft)
	partial := draft.Posted != nil && draft.Posted.Partial
	if partial {
		a.partialPublication(c, draft.Posted.Verdict)
	} else if draft.Posted != nil && draft.Posted.Verdict != "" {
		ui.Text(c, a.Tf("delivery.publishedVerdict", a.stage(draft.Posted.Verdict))).FontWeight(600).FillWidth()
	} else if draft.PublishIntent != nil && draft.PublishIntent.Verdict != "" {
		ui.Text(c, a.Tf("delivery.plannedVerdict", a.stage(draft.PublishIntent.Verdict))).FontWeight(600).FillWidth()
	} else if draft.Assessment != nil && draft.Assessment.Verdict != "" {
		ui.Text(c, a.Tf("delivery.assessment", a.stage(draft.Assessment.Verdict))).FontWeight(600).FillWidth()
	}
	if draft.Assessment != nil && draft.Assessment.Summary != "" {
		renderMD(c, draft.Assessment.Summary)
	}
	if len(draft.ReviewDirections) > 0 {
		ui.Collapsible(c.Key("review-directions"), a.Tf("stream.planned", len(draft.ReviewDirections)), d.expanded("review-directions"), func() {
			for _, direction := range draft.ReviewDirections {
				ui.Text(c, direction).FillWidth().Selectable()
			}
		}).FillWidth()
	}
	if draft.Assessment != nil {
		if direction := sink.SanitizeAssessmentDirectionText(draft.Assessment.Direction); direction != "" {
			ui.Collapsible(c.Key("assessment"), a.T("stream.assessment"), d.expanded("assessment"), func() {
				ui.Text(c, direction).FillWidth().Selectable().LineHeight(1.45)
			}).FillWidth()
		}
	}
	for _, warning := range draft.Warnings {
		ui.Text(c, warning).TextColor(pal(c).Warning).FillWidth().Selectable()
	}
	if draft.HeadSHA != "" && it.View.Head != "" && !strings.EqualFold(draft.HeadSHA, it.View.Head) {
		chip(c, a.T("pr.older")+" "+shortHead(draft.HeadSHA), toneWarning)
	}
	rechecks := draft.ReviewRechecks()
	a.recheckDetails(c, rechecks, draft.PendingRechecks, partial)
	if len(draft.Findings) == 0 {
		if len(rechecks) == 0 && len(draft.PendingRechecks) == 0 && !coverageIncomplete(*draft) {
			muted(c, a.T("pr.clear"))
		}
		return
	}
	groups := map[string][]finding.Finding{}
	for _, f := range draft.Findings {
		k := string(f.Severity.Canonical())
		if _, ok := catalog["severity."+k]; !ok {
			k = "other"
		}
		groups[k] = append(groups[k], f)
	}
	for _, k := range []string{"critical", "error", "warning", "info", "other"} {
		findings := groups[k]
		if len(findings) == 0 {
			continue
		}
		ui.Collapsible(c.Key(k), fmt.Sprintf("%s   %d", a.T("severity."+k), len(findings)), d.expanded("severity-"+k), func() {
			for _, f := range findings {
				ui.Column(c.Key(f.ID)).FillWidth().Padding(sp2, sp2, sp3, sp2).Gap(sp1).Children(func() {
					ui.Text(c, f.Title).FontWeight(600).Selectable().FillWidth()
					muted(c, fmt.Sprintf("%s:%d", f.Path, f.StartLine)).Selectable().FillWidth()
					for _, s := range []string{f.Scenario, f.Example, f.Fix} {
						if s != "" {
							renderMD(c, s)
						}
					}
					a.findingChoice(c, it, d, f)
				})
			}
		}).FillWidth()
	}
}

func renderMD(c *ui.Context, text string) {
	// GitHub text remains inert; external navigation has its own explicit button.
	markdown.View(c, text, &markdown.Options{OnLink: func(string) {}}).FillWidth()
}

func (a *App) timeline(c *ui.Context, d *prDetails, it PRItem) {
	sectionTitle(c, a.T("pr.timeline"), func() {
		ui.Spacer(c)
		if ui.Button(c, a.T("common.refresh")).Disabled(d.loading || !a.snap.Online).Clicked() {
			a.loadTimeline(d, it.View.Key, "")
			a.loadDraft(d)
		}
	})
	if d.timelineErr != nil {
		ui.Text(c, firstLine(errText(d.timelineErr))).TextColor(pal(c).Danger).FillWidth()
	}
	if len(d.timeline.Events) == 0 && !d.loading && d.timelineErr == nil {
		muted(c, a.T("pr.noEvents"))
	}
	for i, e := range d.timeline.Events {
		ui.Column(c.Key(i)).FillWidth().Padding(sp2, 0).Gap(sp1).BorderWidth(1, 0, 0, 0).BorderColor(pal(c).Divider).Children(func() {
			switch {
			case e.Attempt != nil:
				a.attemptRow(c, d, e.Attempt)
			case e.Publication != nil:
				pub := e.Publication
				ui.Text(c, fmtClock(e.At)+"    "+a.T("pr.publish")+" · "+a.stage(pub.Status)).FontWeight(600)
				if plan := a.publicationPlan(*pub); plan != "" {
					muted(c, plan).FillWidth().Selectable()
				}
				if pub.Error != "" {
					ui.Text(c, pub.Error).Selectable().TextColor(pal(c).Danger)
				}
				for _, warning := range pub.Warnings {
					muted(c, warning)
				}
			case e.Kind == "wait":
				muted(c, fmtClock(e.At)+"  "+a.T("pr.next")+" · "+a.reason(it))
			case e.Kind == "request":
				muted(c, fmtClock(e.At)+"  "+a.T("pr.manual"))
			}
		})
	}
	if d.loading {
		muted(c, a.T("common.loading"))
	} else if d.timeline.Before != "" {
		if ui.Button(c, a.T("pr.history")).Clicked() {
			a.loadTimeline(d, it.View.Key, d.timeline.Before)
		}
	}
}

func (a *App) attemptRow(c *ui.Context, d *prDetails, at *engine.AttemptView) {
	outcome := at.Outcome
	if outcome == "" {
		outcome = "running"
	}
	t := toneNeutral
	switch outcome {
	case state.OutcomeSucceeded:
		t = toneSuccess
	case state.OutcomeFailed, state.OutcomeTimedOut:
		t = toneDanger
	case "running":
		t = toneInfo
	}
	values := []string{fmtClock(at.StartedAt), a.stage(outcome)}
	if at.Model != "" {
		values = append(values, at.Model)
	}
	if !at.FinishedAt.IsZero() && !at.StartedAt.IsZero() {
		values = append(values, fmtDuration(at.FinishedAt.Sub(at.StartedAt)))
	}
	if at.Usage != nil {
		values = append(values, fmtTokens(at.Usage.Total())+" Token")
	}
	ui.Row(c).FillWidth().Gap(sp2).AlignItems(ui.Center).Children(func() {
		dot(c, t)
		ui.Collapsible(c.Key(at.ID), strings.Join(values, "   "), d.expanded("attempt-"+at.ID), func() {
			ui.Column(c).Gap(sp2).FillWidth().Children(func() {
				muted(c, strings.Join([]string{a.stage(string(at.Trigger)), shortHead(at.Head), at.ID}, "  ")).Selectable().FillWidth()
				if reason := a.failureText(at); reason != "" && reason != firstLine(at.Error) {
					muted(c, reason).FillWidth()
				}
				if at.Error != "" {
					ui.Text(c, at.Error).FillWidth().Selectable().TextColor(pal(c).Danger)
				}
				if at.Stage != "" {
					muted(c, a.stage(at.Stage))
				}
				if at.LogDir != "" && a.OpenPath != nil && filepath.IsAbs(at.LogDir) {
					if ui.Button(c, a.T("pr.logs")).Clicked() {
						a.toastErr(a.OpenPath(at.LogDir))
					}
				}
				if at.DraftID != d.draftID && api.IsReviewDraft(at.DraftID, at.DraftKind) {
					if ui.Button(c, a.T("pr.older")).Clicked() {
						a.openHistorical(at.DraftID, d.key)
					}
				}
			})
		}).Grow(1)
	})
}

func (d *prDetails) drops() []string {
	ids := []string{}
	for id, off := range d.dropped {
		if off {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

func init() {
	register(map[string]msg{
		"pr.timeline":        {"时间线", "Timeline", "タイムライン"},
		"pr.noEvents":        {"暂无审查记录", "No review history", "レビュー履歴なし"},
		"pr.next":            {"下次检查", "Next check", "次回確認"},
		"pr.conclusion":      {"审查结论", "Review", "レビュー結果"},
		"pr.older":           {"查看历史版本", "View previous revision", "過去の版を表示"},
		"pr.partial":         {"审查覆盖不完整", "Incomplete review coverage", "レビュー範囲が不完全です"},
		"pr.clear":           {"没有审查意见", "No findings", "指摘なし"},
		"pr.include":         {"发布这条意见", "Include in review", "この指摘を含める"},
		"pr.logs":            {"打开日志目录", "Open log folder", "ログフォルダーを開く"},
		"pr.live":            {"实时进度", "Live progress", "進捗"},
		"pr.progress":        {"执行中 %d，等待中 %d", "%d active, %d waiting", "実行中 %d、待機中 %d"},
		"pr.directions":      {"审查方向与 Worker", "Directions and workers", "レビュー観点とワーカー"},
		"pr.stageElapsed":    {"当前阶段已用 %s", "Time in current stage: %s", "現在の段階の経過時間 %s"},
		"pr.liveUnavailable": {"实时数据暂不可用，任务可能仍在运行。", "Live data unavailable. The review may still be running.", "進捗を取得できません。レビューが続いている可能性があります。"},
		"pr.liveUsage":       {"实时用量可能只包含当前和最近的任务。", "Live usage may only include active and recent tasks.", "使用量は実行中と最近のタスクに限られる場合があります。"},
		"pr.workerTurn":      {"第 %d 轮  %s", "Turn %d  %s", "%d ターン目  %s"},
		"pr.updated":         {"上次活动 %s", "Last activity %s", "最終動作 %s"},
		"pr.changed":         {"PR、草稿或账号已变化，请重新确认", "PR, draft or account changed. Check again.", "PR、下書きまたはアカウントが変更されました。再確認してください。"},
	})
}

func init() {
	register(map[string]msg{
		"severity.critical": {"严重", "Critical", "重大"},
		"severity.error":    {"错误", "Error", "エラー"},
		"severity.warning":  {"警告", "Warning", "警告"},
		"severity.info":     {"提示", "Info", "情報"},
		"severity.other":    {"其他", "Other", "その他"},
	})
}

func init() {
	register(map[string]msg{
		"stage.queued":            {"排队", "Queued", "待機中"},
		"stage.thinking":          {"思考中", "Thinking", "思考中"},
		"stage.streaming":         {"生成中", "Generating", "生成中"},
		"stage.tool":              {"调用工具", "Using tools", "ツール使用中"},
		"stage.done":              {"已完成", "Finished", "完了"},
		"stage.approved":          {"通过", "Approved", "承認"},
		"stage.changes_requested": {"需要修改", "Changes requested", "変更を要求"},
		"stage.needs_decision":    {"需要决策", "Decision needed", "判断が必要"},
	})
}
