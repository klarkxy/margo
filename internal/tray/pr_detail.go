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

	"github.com/ELY-Open-Source/CrychicUI/layout"
	s "github.com/egoist/mygo/style"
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

func (a *App) disclosureSignal(open *bool) *ui.Signal[bool] {
	sig := bindSignal(a, open)
	ui.Watch(sig.Get, func(v, prev bool) {
		if v != prev && *open != v {
			*open = v
			a.bump()
		}
	})
	return sig
}

func (a *App) collapsible(key, label string, open *bool, content func()) ui.Element {
	return ui.Collapsible(label, a.disclosureSignal(open), content).Key(key).Style(fillW)
}

func (a *App) loadTimeline(d *prDetails, key state.PRKey, before string) {
	if d.loading {
		return
	}
	d.loading = true
	d.timelineErr = nil
	if before == "" {
		d.cache.entries = nil
	}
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
	if p == nil || p.key != it.Key || p.head != it.View.Head || p.draftID != id || p.account != a.identity() || p.signature != sig || !p.cache.matches(a.snap) {
		p = &prDetails{key: it.Key, head: it.View.Head, draftID: id, account: a.identity(), signature: sig, revision: it.View.AttemptsRevision, opened: map[string]*bool{}}
		p.cache = prCacheState{key: it.View.Key, epoch: a.snap.accountEpoch, generation: a.snap.generation}
		a.prs.detail = p
		a.loadTimeline(p, it.View.Key, "")
		a.loadDraft(p)
	} else if !p.loading && it.View.AttemptsRevision != p.revision {
		p.revision = it.View.AttemptsRevision
		a.loadTimeline(p, it.View.Key, "")
	}
	return p
}

func (a *App) prDetail(key string) {
	size := ui.Current().Size()
	// Keep an open menu across timeline updates, never across targets.
	var menuFor *prDetails
	var menu *ui.Signal[bool]
	ui.Effect(func() {
		a.watch()
		needLive := false
		if it, ok := a.selectedPR(); ok && it.Key == key {
			if it.Kind == kindRunning && it.View.Running != nil && it.View.Running.ID != "" {
				needLive = true
			} else if last := it.View.Last; last != nil && last.ID != "" && !last.FinishedAt.IsZero() && time.Since(last.FinishedAt) <= 90*time.Second {
				needLive = true
			}
		}
		a.setHint(func(h *fetchHints) { h.live = needLive })
	})

	layout.ScrollArea(func() {
		ui.Column().Style(fillW, s.Gap(sp2), s.Dynamic(func() s.Attr {
			w := size.Get().Width
			pad := float32(sp5)
			if w-navWidth(w)-a.prs.split < 480 {
				pad = sp3
			}
			return s.Padding(sp5, pad)
		})).Children(func() {
			ui.Dynamic(func() {
				a.watch()
				it, ok := a.selectedPR()
				if !ok || it.Key != key {
					return
				}
				d := a.details(it)
				if menuFor != d {
					menuFor, menu = d, ui.NewSignal(false)
				}
				title := it.Title
				if title == "" {
					title = prID(it.View.Key)
				}
				ui.Text(title).Style(s.FontSize(fsTitle), s.FontWeight(s.Bold), fillW, s.TextColor(s.Palette.Text)).Selectable()
				ref := prID(it.View.Key)
				if it.Author != "" {
					ref += " · @" + it.Author
				}
				if it.View.Head != "" {
					ref += " · " + shortHead(it.View.Head)
				}
				muted(ref).Style(fillW).Selectable()
				ui.Row().Style(fillW, s.Gap(sp2), s.Align(s.Center), s.Margin(sp2, 0, sp1, 0)).Children(func() {
					label, statusTone := a.itemStatusChip(it)
					if it.Kind == kindDone && it.Draft != nil && it.Draft.Status == store.DraftPosted {
						label = a.postedLabel(it.Draft)
						if it.Draft.PostedPartial {
							statusTone = toneWarning
						}
					}
					chip(label, statusTone).Style(s.NoShrink(true))
					a.reviewStatusText(it, d, label)
				})
				a.publicationStatus(it, d)
				a.reviewGuidance(it, d)
				a.prActions(it, d, menu)
				a.prCacheSummary(it, d)
				a.showReceipt(it)
				if it.Kind == kindRunning {
					a.liveReview(it, d)
				} else if last := it.View.Last; last != nil && last.ID != "" && !last.FinishedAt.IsZero() && time.Since(last.FinishedAt) <= 90*time.Second {
					if workers := a.attemptWorkers(it.Key, last.ID); len(workers) > 0 {
						a.collapsible("recent", a.T("stream.recent"), d.expanded("recent"), func() {
							a.directionRows(d, nil, workers)
						})
					}
				}
				if d.draftID != "" {
					a.conclusion(d, it)
				}
				a.timeline(d, it)
			})
		})
	}).Key("detail-" + key).Style(fillStyle)
}

func (a *App) liveReview(it PRItem, d *prDetails) {
	at := it.View.Running
	if at == nil {
		return
	}
	sectionTitle(a.T("pr.live"), nil)
	if a.snap.LiveErr != nil {
		muted(a.T("pr.liveUnavailable")).Style(fillW, s.TextColor(s.Palette.Warning))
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
	ui.Row().Style(fillW, s.Wrap(true), s.Align(s.Center), s.Gap(sp2), s.Padding(sp2, sp3),
		s.Background(s.Palette.Surface), s.Radius(radius)).Children(func() {
		if len(details) > 0 {
			chip(a.Tf("pr.progress", active, waiting), toneInfo)
		}
		if !at.StartedAt.IsZero() && !at.StartedAt.After(now) {
			muted(fmtDuration(now.Sub(at.StartedAt)))
		}
		if tokens > 0 {
			muted(fmtTokens(tokens) + " Token").Tooltip(a.T("pr.liveUsage"))
		}
	})
	if at.StageAt.After(at.StartedAt) && !at.StageAt.After(now) {
		muted(a.Tf("pr.stageElapsed", fmtDuration(now.Sub(at.StageAt))))
	}
	sectionTitle(a.T("pr.directions"), nil)
	if len(plan)+len(details) == 0 && a.snap.LiveErr == nil {
		muted(a.T("stream.planning")).Style(fillW)
	}
	a.directionRows(d, plan, details)
}

func (a *App) workerRow(pr string, w review.LiveWorker) ui.Element {
	status := a.workerStateLabel(w)
	if w.Turn > 0 {
		status = a.Tf("pr.workerTurn", w.Turn, status)
	}
	label := a.workerLabel(w)
	worker := w
	return ui.Column().Style(fillW, s.Gap(sp1)).Children(func() {
		ui.Row().Style(fillW, s.Align(s.Center), s.Gap(sp2)).Children(func() {
			ui.Text(label).Tooltip(label).Style(grow1, s.MaxLines(3), s.FontWeight(s.Semibold)).Selectable()
			actionButton(a.T("stream.view"), func() {
				a.openWorkerStream(pr, worker)
			}).Label(a.Tf("stream.openWorker", label)).Disabled(func() bool {
				a.watch()
				return worker.ID == "" || !a.snap.Online
			}).Style(s.NoShrink(true))
		})
		ui.Row().Style(fillW, s.Align(s.Center), s.Gap(sp2)).Children(func() {
			chip(status, workerTone(worker.State)).Style(s.NoShrink(true))
			model := fallback(worker.Model, worker.HomeModel)
			muted(model).TruncateMiddle().Tooltip(model).Style(grow1, s.SingleLine(true))
			if !worker.UpdatedAt.IsZero() {
				muted(a.relTime(worker.UpdatedAt)).Tooltip(a.Tf("pr.updated", fmtClock(worker.UpdatedAt))).Style(s.NoShrink(true))
			}
		})
		if len(worker.ActiveTools) > 0 {
			muted(strings.Join(worker.ActiveTools, ", ")).Style(fillW).Selectable()
		}
		if worker.State == review.WorkerRetrying && worker.LastActivity != "" {
			muted(firstLine(worker.LastActivity)).Tooltip(worker.LastActivity).
				Style(s.FontSize(fsSmall), fillW, s.MaxLines(2)).Selectable()
		}
		if worker.Error != "" {
			ui.Text(firstLine(worker.Error)).Tooltip(worker.Error).
				Style(s.FontSize(fsSmall), s.TextColor(colDangerInk), fillW, s.MaxLines(2)).Selectable()
		}
	})
}

func (a *App) conclusion(d *prDetails, it PRItem) {
	sectionTitle(a.T("pr.conclusion"), nil)
	if d.fetching {
		muted(a.T("common.loading"))
		return
	}
	if d.draftErr != nil {
		banner(toneWarning, firstLine(errText(d.draftErr)), a.T("common.retry"), func() {
			a.loadDraft(d)
		})
		return
	}
	draft := &d.draft
	a.coverageDetails(*draft)
	partial := draft.Posted != nil && draft.Posted.Partial
	if partial {
		a.partialPublication(draft.Posted.Verdict)
	} else if draft.Posted != nil && draft.Posted.Verdict != "" {
		ui.Text(a.Tf("delivery.publishedVerdict", a.stage(draft.Posted.Verdict))).Style(fillW, s.FontWeight(s.Semibold))
	} else if draft.PublishIntent != nil && draft.PublishIntent.Verdict != "" {
		ui.Text(a.Tf("delivery.plannedVerdict", a.stage(draft.PublishIntent.Verdict))).Style(fillW, s.FontWeight(s.Semibold))
	} else if draft.Assessment != nil && draft.Assessment.Verdict != "" {
		ui.Text(a.Tf("delivery.assessment", a.stage(draft.Assessment.Verdict))).Style(fillW, s.FontWeight(s.Semibold))
	}
	if draft.Assessment != nil && draft.Assessment.Summary != "" {
		renderMD(draft.Assessment.Summary)
	}
	if len(draft.ReviewDirections) > 0 {
		dirs := slices.Clone(draft.ReviewDirections)
		a.collapsible("review-directions", a.Tf("stream.planned", len(dirs)), d.expanded("review-directions"), func() {
			for _, direction := range dirs {
				ui.Text(direction).Style(fillW).Selectable()
			}
		})
	}
	if draft.Assessment != nil {
		if direction := sink.SanitizeAssessmentDirectionText(draft.Assessment.Direction); direction != "" {
			dirText := direction
			a.collapsible("assessment", a.T("stream.assessment"), d.expanded("assessment"), func() {
				ui.Text(dirText).Style(fillW, s.LineHeight(1.45)).Selectable()
			})
		}
	}
	for _, warning := range draft.Warnings {
		ui.Text(warning).Style(fillW, s.TextColor(s.Palette.Warning)).Selectable()
	}
	if draft.HeadSHA != "" && it.View.Head != "" && !strings.EqualFold(draft.HeadSHA, it.View.Head) {
		chip(a.T("pr.older")+" "+shortHead(draft.HeadSHA), toneWarning)
	}
	rechecks := draft.ReviewRechecks()
	a.recheckDetails(rechecks, draft.PendingRechecks, partial)
	if len(draft.Findings) == 0 {
		if len(rechecks) == 0 && len(draft.PendingRechecks) == 0 && !coverageIncomplete(*draft) {
			muted(a.T("pr.clear"))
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
	for _, sev := range []string{"critical", "error", "warning", "info", "other"} {
		findings := groups[sev]
		if len(findings) == 0 {
			continue
		}
		k := sev
		group := findings
		// Findings are the reason to open a draft. Only the minor ones start folded.
		open := k != "info" && k != "other"
		a.collapsible(k, fmt.Sprintf("%s   %d", a.T("severity."+k), len(group)), d.disclosure("severity-"+k, open), func() {
			for _, item := range group {
				f := item
				ui.Column().Key(f.ID).Style(fillW, s.Padding(sp2, 0, sp3, 0), s.Gap(sp2)).Children(func() {
					ui.Row().Style(fillW, s.Gap(sp2), s.Align(s.Center)).Children(func() {
						dot(severityTone(k))
						ui.Text(f.Title).Style(grow1, s.FontWeight(s.Semibold)).Selectable()
					})
					muted(fmt.Sprintf("%s:%d", f.Path, f.StartLine)).Style(fillW).Selectable()
					for _, body := range []string{f.Scenario, f.Example, f.Fix} {
						if body != "" {
							renderMD(body)
						}
					}
					ui.Row().Style(fillW, s.Align(s.Center), s.Wrap(true), s.Gap(sp2)).Children(func() {
						a.findingChoice(it, d, f)
						if f.ID != "" && it.Draft != nil && it.Draft.ID == d.draft.ID {
							ui.Spacer()
							a.askButton(a.T("guide.askFinding"), func() {
								focus := reviewFocus(it)
								if d.draft.HeadSHA != "" && !strings.EqualFold(d.draft.HeadSHA, focus.Head) {
									focus.Head = d.draft.HeadSHA
									focus.Attempt = ""
								}
								focus.Finding = f.ID
								a.askAt(focus, a.T("guide.findingPrompt"))
							})
						}
					})
				})
			}
		})
	}
}

func severityTone(severity string) tone {
	switch severity {
	case "critical", "error":
		return toneDanger
	case "warning":
		return toneWarning
	case "info":
		return toneInfo
	}
	return toneNeutral
}

func renderMD(text string) {
	// GitHub text remains inert; external navigation has its own explicit button.
	markdown.View(text, &markdown.Options{OnLink: func(string) bool { return true }}).Style(fillW)
}

func (a *App) timeline(d *prDetails, it PRItem) {
	sectionTitle(a.T("pr.timeline"), func() {
		ui.Spacer()
		actionButton(a.T("common.refresh"), func() {
			// Re-probe the cache endpoint on explicit refresh in case a
			// transient identity-check 404 marked it unsupported.
			d.cache.unsupported = false
			a.loadTimeline(d, it.View.Key, "")
			a.loadDraft(d)
		}).Disabled(func() bool {
			a.watch()
			return d.loading || !a.snap.Online
		})
	})
	if d.timelineErr != nil {
		ui.Text(firstLine(errText(d.timelineErr))).Style(fillW, s.TextColor(colDangerInk))
	}
	if len(d.timeline.Events) == 0 && !d.loading && d.timelineErr == nil {
		muted(a.T("pr.noEvents"))
	}
	for i, ev := range d.timeline.Events {
		e := ev
		ui.Column().Key(i).Style(fillW, s.Padding(sp2, 0), s.Gap(sp1),
			s.BorderWidth(1, 0, 0, 0), s.BorderColor(colDivider)).Children(func() {
			switch {
			case e.Attempt != nil:
				a.attemptRow(d, e.Attempt)
			case e.Publication != nil:
				pub := e.Publication
				ui.Text(fmtClock(e.At) + "    " + a.T("pr.publish") + " · " + a.stage(pub.Status)).Style(s.FontWeight(s.Semibold))
				if plan := a.publicationPlan(*pub); plan != "" {
					muted(plan).Style(fillW).Selectable()
				}
				if pub.Error != "" {
					ui.Text(pub.Error).Style(s.TextColor(colDangerInk)).Selectable()
				}
				for _, warning := range pub.Warnings {
					muted(warning)
				}
			case e.Kind == "wait":
				muted(fmtClock(e.At) + "  " + a.T("pr.next") + " · " + a.reason(it))
			case e.Kind == "request":
				muted(fmtClock(e.At) + "  " + a.T("pr.manual"))
			}
		})
	}
	if d.loading {
		muted(a.T("common.loading"))
	} else if d.timeline.Before != "" {
		before := d.timeline.Before
		actionButton(a.T("pr.history"), func() {
			a.loadTimeline(d, it.View.Key, before)
		})
	}
}

func (a *App) attemptRow(d *prDetails, at *engine.AttemptView) {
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
	usage := d.attemptCache(at)
	label := strings.Join([]string{fmtClock(at.StartedAt), a.stage(outcome), a.cacheHit(usage)}, " · ")
	var values []string
	if at.Model != "" {
		values = append(values, at.Model)
	}
	if !at.FinishedAt.IsZero() && !at.StartedAt.IsZero() {
		values = append(values, fmtDuration(at.FinishedAt.Sub(at.StartedAt)))
	}
	if at.Usage != nil {
		values = append(values, fmtTokens(at.Usage.Total())+" Token")
	}
	attempt := at
	ui.Row().Style(fillW, s.Gap(sp2), s.Align(s.Start)).Children(func() {
		dot(t).Style(s.Margin(sp2, 0, 0, 0))
		a.cacheDisclosure(attempt.ID, label, strings.Join(values, " · "), d.expanded("attempt-"+attempt.ID), func() {
			ui.Column().Style(s.Gap(sp2), fillW).Children(func() {
				// Keep async cache loading/stage changes inside a stable
				// container so sibling action buttons preserve focus paths.
				ui.Column().Style(s.Gap(sp2), fillW).Children(func() {
					a.attemptCacheDetails(d, attempt)
				})
				muted(strings.Join([]string{a.stage(string(attempt.Trigger)), shortHead(attempt.Head), attempt.ID}, "  ")).Style(fillW).Selectable()
				if reason := a.failureText(attempt); reason != "" && reason != firstLine(attempt.Error) {
					muted(reason).Style(fillW)
				}
				if attempt.Error != "" {
					ui.Text(attempt.Error).Style(fillW, s.TextColor(colDangerInk)).Selectable()
				}
				if attempt.Stage != "" {
					muted(a.stage(attempt.Stage))
				}
				if attempt.LogDir != "" && a.OpenPath != nil && filepath.IsAbs(attempt.LogDir) {
					logDir := attempt.LogDir
					actionButton(a.T("pr.logs"), func() {
						a.toastErr(a.OpenPath(logDir))
					})
				}
				if attempt.DraftID != d.draftID && api.IsReviewDraft(attempt.DraftID, attempt.DraftKind) {
					draftID := attempt.DraftID
					prKey := d.key
					actionButton(a.T("pr.older"), func() {
						a.openHistorical(draftID, prKey)
					})
				}
			})
		}).Style(grow1)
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
