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

// A waitBucket splits queueWaiting into mutually exclusive sub-states so users
// can tell how many waiting PRs are ready to start versus blocked on CI,
// verification, or other conditions.
type waitBucket string

const (
	waitReady     waitBucket = "queue.wait.ready"
	waitCIPending waitBucket = "queue.wait.ci"
	waitCIFailed  waitBucket = "queue.wait.ciFailed"
	waitVerify    waitBucket = "queue.wait.verify"
	waitOther     waitBucket = "queue.wait.other"
)

var waitBuckets = [...]waitBucket{waitReady, waitCIPending, waitCIFailed, waitVerify, waitOther}

func waitBucketTone(b waitBucket) tone {
	switch b {
	case waitReady:
		return toneSuccess
	case waitCIPending:
		return toneWarning
	case waitCIFailed:
		return toneDanger
	case waitVerify:
		return toneInfo
	default:
		return toneNeutral
	}
}

func itemReasonCode(it PRItem) string {
	if it.Reason != "" {
		return it.Reason
	}
	if cur := it.View.Current; cur != nil && cur.Reason != "" {
		return cur.Reason
	}
	return string(it.View.Reason)
}

// waitBucketFor classifies every queueWaiting pull request into one of the five
// mutually exclusive waiting sub-buckets. Non-waiting pull requests return "".
func waitBucketFor(it PRItem) waitBucket {
	if queueFor(it) != queueWaiting {
		return ""
	}
	reason := itemReasonCode(it)
	switch policy.Reason(reason) {
	case policy.ReasonChecksFailed:
		return waitCIFailed
	case policy.ReasonChecksPending, policy.ReasonChecksUnknown:
		return waitCIPending
	case policy.ReasonVerificationPending, policy.ReasonIdentityUnknown,
		policy.ReasonReviewersUnknown, policy.ReasonScanUnverified,
		policy.ReasonPartialDiscovery, policy.ReasonPersistenceFailed:
		return waitVerify
	case policy.ReasonReady, policy.ReasonManualRequest:
		if it.Attention == attnVerify {
			return waitVerify
		}
		return waitReady
	}
	if it.Kind == kindCI {
		return waitCIPending
	}
	if reason != string(policy.ReasonAccessBlocked) &&
		(it.Attention == attnVerify || it.View.VerificationPending ||
			(it.View.Current != nil && it.View.Current.State == "verify")) {
		return waitVerify
	}
	if reason == "" && it.View.Action == policy.ActionRun {
		return waitReady
	}
	return waitOther
}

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
	counts        map[queueScope]int // nil when unknown, distinct from an empty queue
	waitingCounts map[waitBucket]int // breakdown of counts[queueWaiting], nil when unknown
	attention     int
	activeWait    bool
}

func (s *Snapshot) queueStats() queueStats {
	if !s.workbenchCurrent() {
		return queueStats{}
	}
	q := queueStats{
		counts:        make(map[queueScope]int, len(queueScopes)),
		waitingCounts: make(map[waitBucket]int, len(waitBuckets)),
	}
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
			q.waitingCounts[waitBucketFor(it)]++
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

func formatWaitingBreakdown(lang string, counts map[waitBucket]int) string {
	if len(counts) == 0 {
		return ""
	}
	parts := make([]string, 0, len(waitBuckets))
	for _, b := range waitBuckets {
		if n := counts[b]; n > 0 {
			parts = append(parts, fmt.Sprintf("%s %d", tr(lang, string(b)), n))
		}
	}
	return strings.Join(parts, " · ")
}

func (a *App) waitingBreakdownText(counts map[waitBucket]int) string {
	return formatWaitingBreakdown(a.Language(), counts)
}

func (a *App) sidebarWaitingSummary(stats queueStats) string {
	return a.Tf("queue.wait.sidebar", stats.counts[queueWaiting], stats.waitingCounts[waitReady])
}

func (p *prsPage) showHistory() bool {
	return p.filter == prFilterAll && p.scope == "" && p.wait == ""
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

// waitBucketCount is one waiting sub-state present in the chosen view.
type waitBucketCount struct {
	bucket waitBucket
	count  int
}

func (a *App) filteredWaitCounts() map[waitBucket]int {
	q := strings.ToLower(strings.TrimSpace(a.prs.query))
	counts := make(map[waitBucket]int, len(waitBuckets))
	for _, it := range a.snap.Items {
		if inFilter(it, a.prs.filter) && matchesPRQuery(it, q) && queueFor(it) == queueWaiting {
			counts[waitBucketFor(it)]++
		}
	}
	return counts
}

// waitBucketCounts returns the waiting sub-states to display in the breakdown
// bar. It appears whenever the user scopes to Waiting, activates a waiting
// sub-filter, or views the Active tab with at least one waiting PR.
func (a *App) waitBucketCounts() []waitBucketCount {
	p := &a.prs
	show := p.wait != "" || p.scope == queueWaiting || (p.filter == prFilterActive && p.scope == "")
	if !show {
		return nil
	}
	counts := a.filteredWaitCounts()
	var out []waitBucketCount
	for _, b := range waitBuckets {
		if counts[b] > 0 || p.wait == b {
			out = append(out, waitBucketCount{b, counts[b]})
		}
	}
	return out
}

func (a *App) waitBucketLabel(c waitBucketCount) string {
	if !a.snap.workbenchCurrent() {
		return a.T(string(c.bucket))
	}
	return fmt.Sprintf("%s %d", a.T(string(c.bucket)), c.count)
}

func (a *App) waitBarHeading(buckets []waitBucketCount) string {
	if !a.snap.workbenchCurrent() {
		return a.T("queue.wait.heading")
	}
	total := 0
	for _, c := range buckets {
		total += c.count
	}
	return a.Tf("queue.wait.headingCount", total)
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
				var waitTip string
				if a.snap.workbenchCurrent() {
					waitTip = a.waitingBreakdownText(a.filteredWaitCounts())
				}
				for _, c := range scopes.Get() {
					scope := c.scope
					label, on := a.scopeLabel(c), a.prs.scope == scope
					fg, bg := s.Palette.TextMuted, colNeutralSoft
					if on {
						fg, bg = colAccentInk, colAccentSoft
					}
					btn := ui.ButtonBase().Key(string(scope)).Label(label).Role(ui.RoleToggleButton).Checked(on).
						Style(s.Padding(3, sp2), s.Radius(radius), s.Background(bg), s.NoShrink(true)).
						OnClick(func() { a.toggleScope(scope) }).
						Children(func() {
							ui.Text(label).Style(s.FontSize(fsSmall), s.SingleLine(true), s.TextColor(fg))
						})
					if scope == queueWaiting && waitTip != "" {
						btn.Tooltip(waitTip)
					}
				}
			})
		})
	})
}

// waitBar surfaces the waiting queue breakdown and allows sub-filtering by
// waiting sub-state without crowding the top-level scope bar.
func (a *App) waitBar() {
	buckets := ui.NewMemoFunc(func() []waitBucketCount {
		a.watch()
		return a.waitBucketCounts()
	}, slices.Equal)
	ui.Show(func() bool { return len(buckets.Get()) > 0 }, func() {
		ui.Column().Style(
			fillW, s.Padding(sp2, sp2), s.Gap(sp1), s.Radius(radius),
			s.Background(s.Palette.Surface), s.BorderWidth(1), s.BorderColor(colDivider),
		).Children(func() {
			ui.Row().Style(fillW, s.Align(s.Center), s.Gap(sp2)).Children(func() {
				ui.Text(func() string {
					a.watch()
					return a.waitBarHeading(buckets.Get())
				}).Style(s.FontSize(fsSmall-1), s.FontWeight(s.Semibold), s.TextColor(s.Palette.TextMuted), grow1)
			})
			ui.Row().Style(fillW, s.Wrap(true), s.Gap(sp1)).Children(func() {
				ui.Dynamic(func() {
					a.watch()
					for _, c := range buckets.Get() {
						bucket := c.bucket
						label, on := a.waitBucketLabel(c), a.prs.wait == bucket
						fg, bg, border := s.Palette.Text, s.Palette.Background, colDivider
						if on {
							fg, bg, border = colAccentInk, colAccentSoft, colAccentInk
						}
						dotColor, _ := toneColors(waitBucketTone(bucket))
						ui.ButtonBase().Key(string(bucket)).Label(label).Role(ui.RoleToggleButton).Checked(on).
							Style(s.Padding(2, 7), s.Radius(4), s.Background(bg), s.BorderWidth(1), s.BorderColor(border), s.NoShrink(true)).
							OnClick(func() { a.toggleWaitBucket(bucket) }).
							Children(func() {
								ui.Row().Style(s.Gap(5), s.Align(s.Center), s.NoShrink(true)).Children(func() {
									ui.Box().Style(s.Width(6), s.Height(6), s.Radius(3), s.Background(dotColor), s.NoShrink(true))
									txt := ui.Text(label).Style(s.FontSize(fsSmall-1), s.SingleLine(true), s.TextColor(fg))
									if on {
										txt.Style(s.FontWeight(s.Semibold))
									}
								})
							})
					}
				})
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
	p.scope, p.wait, p.filterChosen = scope, "", true
	p.target, p.scrollToSelected = "", true
	if p.showHistory() {
		a.ensureHistory()
	}
	a.bump()
}

func (a *App) toggleWaitBucket(bucket waitBucket) {
	p := &a.prs
	if p.scope == queueWaiting && p.wait == bucket {
		p.wait = ""
	} else {
		p.scope = queueWaiting
		p.wait = bucket
	}
	p.filterChosen = true
	p.target, p.scrollToSelected = "", true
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

func (a *App) itemStatusChip(it PRItem) (string, tone) {
	if it.Historical {
		return a.T(kindKey(it.Kind)), kindTone(it.Kind)
	}
	if it.Kind == kindRunning && (it.View.Publishing || it.Draft != nil && it.Draft.Posting) {
		return a.T("stage.publishing"), toneInfo
	}
	if it.Kind == kindDone && it.Draft != nil && it.Draft.Status == store.DraftPosted {
		return a.T("pr.posted"), toneSuccess
	}
	if it.Attention == attnReconcile {
		return a.T("queue.unconfirmed"), kindTone(it.Kind)
	}
	if it.Attention == attnPublishErr {
		return a.T("attn.publishErr"), toneDanger
	}
	if queueFor(it) == queueWaiting {
		switch b := waitBucketFor(it); b {
		case waitReady, waitCIPending, waitCIFailed, waitVerify:
			return a.T(string(b)), waitBucketTone(b)
		case waitOther:
			if cur := it.View.Current; cur != nil && cur.State == "retry" {
				return a.T("queue.retry"), toneWarning
			}
			return a.T(kindKey(it.Kind)), toneWarning
		}
	}
	return a.T(kindKey(it.Kind)), kindTone(it.Kind)
}

func (a *App) rowStatus(it PRItem) (string, string) {
	status, _ := a.itemStatusChip(it)
	if it.Historical {
		return status, a.T("pr.historical")
	}
	if it.Kind == kindRunning && (it.View.Publishing || it.Draft != nil && it.Draft.Posting) {
		return status, ""
	}
	if it.Kind == kindDone && it.Draft != nil && it.Draft.Status == store.DraftPosted {
		return status, ""
	}
	if it.Attention == attnReconcile || it.Attention == attnPublishErr {
		return status, ""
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
	if reason == status || it.Kind == kindDone || it.Kind == kindClosed {
		return status, ""
	}
	return status, strings.TrimSpace(reason)
}

func (a *App) queueLine(it PRItem) {
	status, more := a.rowStatus(it)
	_, chipTone := a.itemStatusChip(it)
	ui.Row().Style(s.Width(s.Fill), s.Gap(sp2), s.Align(s.Center)).Children(func() {
		chip(status, chipTone).Style(s.NoShrink(true))
		if more != "" {
			muted(more).Style(s.SingleLine(true), s.Grow(1), s.MinWidth(0)).Tooltip(more)
		}
	})
}

func init() {
	register(map[string]msg{
		"tray.unknownCounts":      {"审查中 %d · 等待和需处理数量未知", "Reviewing %d · Waiting and attention counts unknown", "レビュー中 %d · 待機中・要対応の件数は不明"},
		"queue.running":           {"审查中", "Reviewing", "レビュー中"},
		"queue.waiting":           {"等待中", "Waiting", "待機中"},
		"queue.failed":            {"失败", "Failed", "失敗"},
		"queue.drafts":            {"待发布", "To publish", "公開待ち"},
		"queue.done":              {"已完成", "Done", "完了"},
		"queue.skipped":           {"已跳过", "Skipped", "スキップ"},
		"queue.back":              {"返回列表", "Back to list", "一覧に戻る"},
		"queue.retry":             {"等待重试", "Retry pending", "再試行待ち"},
		"queue.unconfirmed":       {"发布待核对", "Check publication", "公開の確認待ち"},
		"queue.findings":          {"%d 条意见", "%d findings", "指摘 %d 件"},
		"queue.wait.heading":      {"等待构成", "Waiting breakdown", "待機の内訳"},
		"queue.wait.headingCount": {"等待构成 · %d", "Waiting breakdown · %d", "待機の内訳 · %d"},
		"queue.wait.ready":        {"就绪", "Ready", "準備完了"},
		"queue.wait.ci":           {"等待 CI", "Waiting for CI", "CI 待ち"},
		"queue.wait.ciFailed":     {"CI 失败", "CI failed", "CI 失敗"},
		"queue.wait.verify":       {"等待验证", "Verifying", "検証待ち"},
		"queue.wait.other":        {"其他等待", "Other waiting", "その他待機"},
		"queue.wait.sidebar":      {"等待 %d · 就绪 %d", "Wait %d · Ready %d", "待機 %d · 準備 %d"},
		"queue.wait.detail":       {"%d（%s）", "%d (%s)", "%d（%s）"},
	})
}
