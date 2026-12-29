package tray

import (
	"fmt"
	"slices"
	"strings"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/store"
)

// A queue scope narrows the list to one current state. Past attempts are only
// loaded for an unscoped All, so a failed old revision cannot enter a retry
// selection.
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

// inFilter reports whether a pull request belongs to one of the list's three
// views. Queue scopes only ever narrow the chosen view.
func inFilter(it PRItem, filter int) bool {
	switch filter {
	case prFilterAttention:
		return it.Attention != attnNone
	case prFilterActive:
		return it.Kind == kindQueued || it.Kind == kindRunning || it.Kind == kindCI
	}
	return true
}

// scopeCount is one state present in the chosen view.
type scopeCount struct {
	scope queueScope
	count int
}

// scopeCounts lists the states matching the chosen view and search query. The
// chosen scope stays in the list when its last pull request leaves, so it can
// always be cleared.
func (a *App) scopeCounts() []scopeCount {
	q := strings.ToLower(strings.TrimSpace(a.prs.query))
	counts := map[queueScope]int{}
	for _, it := range a.snap.Items {
		if inFilter(it, a.prs.filter) && matchesPRQuery(it, q) {
			counts[queueFor(it)]++
		}
	}
	var out []scopeCount
	for _, scope := range queueScopes {
		if counts[scope] > 0 || a.prs.scope == scope {
			out = append(out, scopeCount{scope, counts[scope]})
		}
	}
	if len(out) < 2 && a.prs.scope == "" {
		return nil
	}
	return out
}

// scopeLabel names a state and, when the counts are current, its size.
func (a *App) scopeLabel(c scopeCount) string {
	if !a.snap.workbenchCurrent() {
		return a.T(string(c.scope))
	}
	return fmt.Sprintf("%s %d", a.T(string(c.scope)), c.count)
}

// scopeBar narrows the chosen view to one state. Choosing the active state
// again clears it.
func (a *App) scopeBar() {
	scopes := ui.NewMemoFunc(func() []scopeCount {
		a.watch()
		return a.scopeCounts()
	}, slices.Equal)
	ui.Show(func() bool { return len(scopes.Get()) > 0 }, func() {
		ui.Row().Style(fillW, s.Wrap(true), s.Gap(sp1)).Children(func() {
			ui.Dynamic(func() {
				a.watch()
				for _, c := range scopes.Get() {
					label, on := a.scopeLabel(c), a.prs.scope == c.scope
					fg, bg := s.Palette.TextMuted, colNeutralSoft
					if on {
						fg, bg = colAccentInk, colAccentSoft
					}
					ui.ButtonBase().Key(string(c.scope)).Label(label).Role(ui.RoleToggleButton).Checked(on).
						Style(s.Padding(3, sp2), s.Radius(radius), s.Background(bg), s.NoShrink(true)).
						OnClick(func() { a.toggleScope(c.scope) }).
						Children(func() {
							ui.Text(label).Style(s.FontSize(fsSmall), s.SingleLine(true), s.TextColor(fg))
						})
				}
			})
		})
	})
}

func (a *App) toggleScope(scope queueScope) {
	p := &a.prs
	if p.scope == scope {
		scope = ""
	}
	// A later poll must not switch the view under an explicit choice.
	p.scope, p.filterChosen = scope, true
	p.target, p.scrollToSelected = "", true
	if p.showHistory() {
		a.ensureHistory()
	}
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
		"queue.running":      {"审查中", "Reviewing", "レビュー中"},
		"queue.waiting":      {"等待中", "Waiting", "待機中"},
		"queue.failed":       {"失败", "Failed", "失敗"},
		"queue.drafts":       {"待发布", "To publish", "公開待ち"},
		"queue.done":         {"已完成", "Done", "完了"},
		"queue.skipped":      {"已跳过", "Skipped", "スキップ"},
		"queue.back":         {"返回列表", "Back to list", "一覧に戻る"},
		"queue.retry":        {"等待重试", "Retry pending", "再試行待ち"},
		"queue.unconfirmed":  {"发布待核对", "Check publication", "公開の確認待ち"},
		"queue.findings":     {"%d 条意见", "%d findings", "指摘 %d 件"},
	})
}
