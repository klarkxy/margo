package tray

import (
	"fmt"
	"slices"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
)

func completedAt(it PRItem) time.Time {
	if it.View.Last != nil && !it.View.Last.FinishedAt.IsZero() {
		return it.View.Last.FinishedAt
	}
	return it.Activity
}

// Show only new, actionable observations. This view uses the last local
// snapshot, so there are no extra polls, model calls or desktop alerts.
func (a *App) inboxBrief() {
	scrollPage(func() {
		ui.DynamicOn(func() *Snapshot { a.watch(); return a.snap }, func(snap *Snapshot) {
			if !snap.workbenchCurrent() || snap.queueStats().attention != 0 {
				return
			}
			title := a.T("brief.cleared")
			t := toneSuccess
			if snap.Status.Paused {
				title = a.T("service.paused")
				t = toneWarning
			}
			if pollFailed(snap.Status) {
				title = a.T("queue.pollFailed")
				t = toneWarning
			}
			if snap.Status.Draining() || snap.Status.Readiness != "" && snap.Status.Readiness != api.DaemonReady {
				t, title = a.serviceStatusInfo()
			}
			ui.Row().Style(fillW, s.Gap(sp2), s.Align(s.Center), s.Margin(sp5, 0, 0, 0)).Children(func() {
				dot(t)
				ui.Text(title).Style(grow1, s.FontSize(fsTitle), s.FontWeight(s.Bold))
			})
			if h := snap.Status.Health; h != nil && h.LastSuccessfulPollAt != nil {
				muted(a.Tf("queue.lastScan", fmtClock(*h.LastSuccessfulPollAt))).Style(fillW)
			}
			if snap.MetricsErr == nil && snap.showMetrics(api.MetricsRangeToday, time.Now()) {
				m := snap.Metrics
				o := m.Observations
				if len(o.ModelFailures) > 0 || o.Timeouts >= 3 {
					ui.Column().Style(fillW, s.Gap(sp2), s.Padding(sp3), s.Background(colWarningSoft), s.Radius(radius)).Children(func() {
						text := a.Tf("insight.timeout", o.Timeouts)
						if len(o.ModelFailures) > 0 {
							text = a.Tf("insight.model", o.ModelFailures[0].Model, o.ModelFailures[0].Count)
						}
						ui.Text(text).Style(fillW, s.FontWeight(s.Semibold))
						ghostButton(a.T("insight.details"), func() {
							a.usage.rangeIdx, a.usage.insights = 0, true
							a.navigate(PageUsage)
						}).Style(s.AlignSelf(s.Start))
					})
				}
			}
			var rows []PRItem
			for _, it := range snap.Items {
				if !it.Historical && !snap.isRemoved(it) && it.Kind == kindDone {
					rows = append(rows, it)
				}
			}
			slices.SortStableFunc(rows, func(x, y PRItem) int {
				return completedAt(y).Compare(completedAt(x))
			})
			if len(rows) > 3 {
				rows = rows[:3]
			}
			if len(rows) > 0 {
				sectionTitle(a.T("brief.latest"), nil)
				for _, it := range rows {
					ui.Column().Key(it.Key).Style(fillW, s.Gap(sp1), s.Padding(sp2, 0), s.BorderWidth(1, 0, 0, 0), s.BorderColor(colDivider)).Children(func() {
						ui.Text(fallback(it.Title, it.Key)).Style(fillW, s.MaxLines(2), s.FontWeight(s.Semibold)).Tooltip(it.Title)
						ui.Row().Style(fillW, s.Gap(sp2), s.Align(s.Center)).Children(func() {
							label, tone := a.itemStatusChip(it)
							chip(label, tone)
							muted(fmt.Sprintf("%s  ·  %s", it.Key, a.relTime(completedAt(it)))).Style(grow1, s.SingleLine(true)).Tooltip(it.Key)
							ghostButton(a.T("history.openPR"), func() { a.openPR(it.Repo, it.Number) })
						})
					})
				}
			}
			ui.Row().Style(fillW, s.Gap(sp2), s.Wrap(true)).Children(func() {
				ghostButton(a.T("brief.history"), func() { a.navigate(PageHistory) })
				a.askButton(a.T("brief.ask"), func() { a.openAssistant(a.T("brief.prompt")) })
			})
		})
	})
}

func init() {
	register(map[string]msg{
		"brief.cleared": {"审查动态", "Review activity", "レビュー状況"},
		"brief.latest":  {"最近完成", "Recently completed", "最近完了したレビュー"},
		"brief.history": {"全部执行记录", "All runs", "全実行履歴"},
		"brief.ask":     {"请助手总结", "Ask for a summary", "要約を依頼"},
		"brief.prompt":  {"请总结今天的审查情况和需要我处理的异常。", "Summarize today’s reviews and any problems I need to handle.", "本日のレビュー状況と対応が必要な問題をまとめて。"},
	})
}
