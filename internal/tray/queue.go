package tray

import (
	"fmt"
	"strings"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/store"
)

// Queue shortcuts operate on the current workbench. Past attempts are only
// loaded for All, so a failed old revision cannot enter a retry selection.
type queueScope string

const (
	queueRunning queueScope = "queue.running"
	queueWaiting queueScope = "queue.waiting"
	queueFailed  queueScope = "queue.failed"
	queueDraft   queueScope = "queue.drafts"
	queueDone    queueScope = "queue.done"
	queueSkipped queueScope = "queue.skipped"
)

var queueScopes = [...]queueScope{queueRunning, queueWaiting, queueFailed, queueDraft, queueDone, queueSkipped}

func queueFor(it PRItem) queueScope {
	if it.Historical {
		return ""
	}
	switch it.Kind {
	case kindRunning:
		return queueRunning
	case kindQueued, kindCI:
		return queueWaiting
	case kindFailed:
		return queueFailed
	case kindDraft:
		return queueDraft
	case kindDone:
		return queueDone
	case kindSkipped:
		return queueSkipped
	}
	return ""
}

// Cached rows can still be read under the stale-data banner. Only a
// successful, matching pair of reads can establish current queue counts.
func (s *Snapshot) workbenchCurrent() bool {
	return s.Online && !s.accountPending && s.PRsErr == nil && !s.PRsStale && s.DraftErr == nil
}

type queueStats struct {
	counts     map[queueScope]int // nil when unknown, distinct from an empty queue
	attention  int
	activeWait bool
}

func (s *Snapshot) queueStats() queueStats {
	if !s.workbenchCurrent() {
		return queueStats{}
	}
	q := queueStats{counts: make(map[queueScope]int, len(queueScopes))}
	for _, it := range s.Items {
		if it.Historical {
			continue
		}
		if it.Attention != attnNone {
			q.attention++
		}
		scope := queueFor(it)
		q.counts[scope]++
		if scope == queueWaiting {
			// Manual requests (including backoff) bypass the watch pause.
			// Batch retries follow the watch policy even with a request ID.
			req := it.View.Request
			manual := req != nil && req.Via != string(policy.TriggerBatchRetry) &&
				it.View.Reason != policy.ReasonPaused && it.View.Reason != policy.ReasonHeld
			q.activeWait = q.activeWait || !s.Status.Paused || manual
		}
	}
	return q
}

func (p *prsPage) showHistory() bool {
	return p.filter == prFilterAll && p.scope == ""
}

func (a *App) queueNavigation(stats *ui.Memo[queueStats]) {
	ui.SidebarSection(a.T("queue.title"), nil, func() {
		for _, scope := range queueScopes {
			sc := scope
			ui.SidebarItem(string(sc), nil, a.T(string(sc))).Children(func() {
				known := func() bool { return stats.Get().counts != nil }
				accented := func() bool {
					st := stats.Get()
					return st.counts != nil && st.counts[sc] > 0 && (sc == queueFailed || sc == queueDraft || sc == queueRunning)
				}
				ui.Show(accented, func() {
					level := toneInfo
					if sc == queueFailed {
						level = toneDanger
					} else if sc == queueDraft {
						level = toneAccent
					}
					chip(func() string {
						if c := stats.Get().counts; c != nil {
							return fmt.Sprint(c[sc])
						}
						return "0"
					}, level)
				}, func() {
					ui.Badge(func() string {
						if !known() {
							return "—"
						}
						return fmt.Sprint(stats.Get().counts[sc])
					})
				})
			})
		}
	})
}

func (a *App) selectQueue(scope queueScope) {
	a.chooseDefaultFilter()
	a.navigate(PagePRs)
	p := &a.prs
	p.scope = scope
	p.query, p.target, p.scrollToSelected = "", "", true
	a.bump()
}

// Display the next scheduled check ahead of the age of the last failure.
// A review in backoff can otherwise look like a new terminal error.
func (a *App) rowTime(it PRItem) string {
	if queueFor(it) == queueWaiting {
		if cur := it.View.Current; cur != nil && !cur.NextAt.IsZero() {
			return a.relTime(cur.NextAt)
		}
	}
	return a.relTime(it.Activity)
}

func (a *App) rowStatus(it PRItem) (string, string) {
	status := a.T(kindKey(it.Kind))
	if it.Historical {
		return status, a.T("pr.historical")
	}
	if it.Kind == kindRunning && (it.View.Publishing || it.Draft != nil && it.Draft.Posting) {
		return a.T("stage.publishing"), ""
	}
	if it.Kind == kindDone && it.Draft != nil && it.Draft.Status == store.DraftPosted {
		return a.T("pr.posted"), ""
	}
	if it.Attention == attnReconcile {
		return a.T("queue.unconfirmed"), ""
	}
	if it.Attention == attnPublishErr {
		return a.T("attn.publishErr"), ""
	}
	if it.Attention == attnFailed {
		if code := failureKey(it.failureAttempt()); code != "" {
			if _, exists := catalog["brief."+code]; exists {
				return status, a.T("brief." + code)
			}
		}
	}
	if it.Kind == kindDraft {
		return status, a.Tf("queue.findings", findingTotal(it.Draft))
	}
	reason := a.prReason(it, false)
	if it.Kind == kindQueued {
		if cur := it.View.Current; cur != nil && cur.State == "retry" {
			status = a.T("queue.retry")
		}
	}
	if reason == status || it.Kind == kindDone || it.Kind == kindClosed {
		return status, ""
	}
	return status, strings.TrimSpace(reason)
}

func (a *App) queueLine(it PRItem) {
	status, more := a.rowStatus(it)
	ui.Row().Style(s.Width(s.Fill), s.Gap(sp2), s.Align(s.Center)).Children(func() {
		chip(status, kindTone(it.Kind)).Style(s.NoShrink(true))
		if more != "" {
			muted(more).Style(s.SingleLine(true), s.Grow(1), s.MinWidth(0)).Tooltip(more)
		}
	})
}

func init() {
	register(map[string]msg{
		"tray.unknownCounts": {"审查中 %d · 等待和需处理数量未知", "Reviewing %d · Waiting and attention counts unknown", "レビュー中 %d · 待機中・要対応の件数は不明"},
		"queue.title":        {"当前 PR", "Current PRs", "現在の PR"},
		"queue.running":      {"执行中", "Running", "実行中"},
		"queue.waiting":      {"等待中", "Waiting", "待機中"},
		"queue.failed":       {"失败", "Failed", "失敗"},
		"queue.drafts":       {"草稿", "Drafts", "下書き"},
		"queue.done":         {"已完成", "Completed", "完了"},
		"queue.skipped":      {"已跳过", "Skipped", "スキップ"},
		"queue.back":         {"返回列表", "Back to list", "一覧に戻る"},
		"queue.retry":        {"等待重试", "Retry pending", "再試行待ち"},
		"queue.unconfirmed":  {"发布待核对", "Check publication", "公開の確認待ち"},
		"queue.findings":     {"%d 条意见", "%d findings", "指摘 %d 件"},
	})
}
