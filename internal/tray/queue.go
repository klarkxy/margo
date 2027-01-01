package tray

import (
	"fmt"
	"strings"

	"github.com/ELY-Open-Source/CrychicUI/icon"
	"github.com/ELY-Open-Source/CrychicUI/kit"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/store"
)

// A queue scope selects one current state. Past attempts are only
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
	waitRetry     waitBucket = "queue.retry"
	waitOther     waitBucket = "queue.wait.other"
)

var waitBuckets = [...]waitBucket{waitReady, waitCIPending, waitCIFailed, waitVerify, waitRetry, waitOther}

func waitBucketTone(b waitBucket) tone {
	switch b {
	case waitReady:
		return toneSuccess
	case waitCIPending, waitRetry:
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

// waitBucketFor classifies every queueWaiting pull request into one of the
// mutually exclusive waiting sub-buckets. Non-waiting pull requests return "".
func waitBucketFor(it PRItem) waitBucket {
	if queueFor(it) != queueWaiting {
		return ""
	}
	reason := dispatchWaitReason(it, itemReasonCode(it))
	switch policy.Reason(reason) {
	case policy.ReasonRetryBackoff:
		return waitRetry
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
		if it.Historical || s.isRemoved(it) {
			continue
		}
		if needsDecision(it) {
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

// A shortcut is used only while there is no explicit status selection.
func inFilter(it PRItem, filter int) bool {
	switch filter {
	case prFilterAttention:
		return needsDecision(it)
	case prFilterActive:
		return it.Kind == kindQueued || it.Kind == kindRunning || it.Kind == kindCI
	}
	return true
}

// scopeCount is a single current state in the search results.
type scopeCount struct {
	scope queueScope
	count int
}

// Counts span all current PRs so the same menu works from every shortcut.
func (a *App) scopeCounts() []scopeCount {
	q := normalizePRQuery(a.prs.query)
	counts := map[queueScope]int{}
	for _, it := range a.snap.Items {
		if a.snap.isRemoved(it) {
			continue
		}
		if matchesPRQuery(it, q) {
			counts[queueFor(it)]++
		}
	}
	var out []scopeCount
	for _, scope := range queueScopes {
		out = append(out, scopeCount{scope, counts[scope]})
	}
	return out
}

func (a *App) filteredRemovedCount() int {
	q := normalizePRQuery(a.prs.query)
	count := 0
	for _, it := range a.removedItems() {
		if matchesPRQuery(it, q) {
			count++
		}
	}
	return count
}

// scopeLabel names a state and, when the counts are current, its size.
func (a *App) scopeLabel(c scopeCount) string {
	if !a.snap.workbenchCurrent() {
		return a.T(string(c.scope))
	}
	return fmt.Sprintf("%s %d", a.T(string(c.scope)), c.count)
}

// waitBucketCount is one reason for waiting.
type waitBucketCount struct {
	bucket waitBucket
	count  int
}

func (a *App) filteredWaitCounts() map[waitBucket]int {
	q := normalizePRQuery(a.prs.query)
	counts := make(map[waitBucket]int, len(waitBuckets))
	for _, it := range a.snap.Items {
		if a.snap.isRemoved(it) {
			continue
		}
		if matchesPRQuery(it, q) && queueFor(it) == queueWaiting {
			counts[waitBucketFor(it)]++
		}
	}
	return counts
}

func (a *App) waitBucketCounts() []waitBucketCount {
	p := &a.prs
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

// Status choices and the three shortcuts are mutually exclusive. Remember
// the shortcut so choosing a status a second time can return to it.
func (a *App) prFilters(rows *ui.Memo[[]PRItem]) {
	p := &a.prs
	labels := []string{a.T("pr.attention"), a.T("pr.active"), a.T("pr.all")}
	selected := bindValue(a, func() int {
		if p.scope != "" {
			return -1
		}
		return clampFilter(p.filter, len(labels))
	})
	compact := func() bool { a.watch(); return p.split < 300 }
	ui.Row().Style(fillW, s.Align(s.Center), s.Gap(sp1)).Children(func() {
		tabs := ui.TabsBase(selected)
		tabs.List.Label(a.T("nav.prs")).Style(s.Direction(s.Horizontal), s.NoShrink(true), s.Gap(sp1), s.When(compact, s.Gap(1))).
			OnChange(func() {
				p.filter, p.scope, p.wait = selected.Peek(), "", ""
				p.filterChosen, p.scrollToSelected = true, true
				p.target = ""
				if p.showHistory() {
					a.ensureHistory()
				}
				a.bump()
			}).Children(func() {
			for _, label := range labels {
				tabs.Tab().Label(label).Style(s.Padding(sp2, sp1+2), s.TextColor(s.Palette.TextMuted),
					s.Hover(s.TextColor(s.Palette.Text)),
					s.Checked(s.TextColor(colAccentInk), s.BorderWidth(0, 0, 2, 0), s.BorderColor(colAccentInk), s.Padding(sp2, sp1+2, sp2-2, sp1+2)),
					s.When(compact, s.Padding(sp2, 2), s.Checked(s.Padding(sp2, 2, sp2-2, 2)))).
					Children(func() { ui.Text(label).Style(s.SingleLine(true), s.When(compact, s.FontSize(fsSmall))) })
			}
		})
		ui.Spacer()
		a.statusMenu(rows, compact)
	})
}

func (a *App) statusMenu(rows *ui.Memo[[]PRItem], compact func() bool) {
	p := &a.prs
	title := func() string {
		a.watch()
		current := a.snap.workbenchCurrent()
		if p.wait != "" {
			if !current {
				return a.T(string(p.wait))
			}
			return a.waitBucketLabel(waitBucketCount{p.wait, len(rows.Get())})
		}
		if p.scope != "" {
			if !current {
				return a.T(string(p.scope))
			}
			return a.scopeLabel(scopeCount{p.scope, len(rows.Get())})
		}
		return a.T("queue.filter")
	}
	active := func() bool { a.watch(); return p.scope != "" }
	menuOpen := ui.NewSignal(false)
	menu := ui.MenuBase(menuOpen)
	// Close an open menu if a poll or search changes its items, counts or state
	// so stale status/wait choices are never left clickable.
	ui.Watch(func() string {
		a.watch()
		var b strings.Builder
		fmt.Fprintf(&b, "%t|%s|%s", a.snap.workbenchCurrent(), p.scope, p.wait)
		for _, c := range a.scopeCounts() {
			fmt.Fprintf(&b, "|s:%s=%d", c.scope, c.count)
		}
		for _, c := range a.waitBucketCounts() {
			fmt.Fprintf(&b, "|w:%s=%d", c.bucket, c.count)
		}
		if removed := len(a.removedItems()); removed > 0 || p.scope == queueRemoved {
			fmt.Fprintf(&b, "|r:%d=%d", removed, a.filteredRemovedCount())
		}
		return b.String()
	}, func(cur, prev string) {
		if cur != prev && menuOpen.Peek() {
			menuOpen.Set(false)
		}
	})
	kit.Press(menu.Trigger.Label(a.T("queue.filter")).Description(title).Tooltip(title)).Style(
		s.Direction(s.Horizontal), s.Align(s.Center), s.Gap(sp1), s.Padding(sp2, sp1), s.MinWidth(0),
		s.TextColor(s.Palette.TextMuted), s.Hover(s.TextColor(s.Palette.Text)),
		s.When(active, s.TextColor(colAccentInk), s.BorderWidth(0, 0, 2, 0), s.BorderColor(colAccentInk), s.Padding(sp2, sp1, sp2-2, sp1)),
	).Children(func() {
		ui.Text(func() string {
			if compact() && p.scope != "" {
				if p.wait != "" {
					return a.T(string(p.wait))
				}
				return a.T(string(p.scope))
			}
			return title()
		}).Style(s.SingleLine(true), s.MinWidth(0), s.When(compact, s.FontSize(fsSmall)))
		ui.Icon(icon.Must("chevron-down")).Style(s.Width(13), s.Height(13), s.NoShrink(true))
	})
	menu.Popup(func(panel ui.Element) {
		panel.Style(s.Width(198), s.Padding(sp1), s.Background(s.Palette.Background), s.Radius(radius), s.BorderWidth(1), s.BorderColor(s.Palette.Border))
		item := func(label, caption string, count int, on bool, choose func()) {
			menu.CheckItem(ui.NewSignal(on)).Label(label).Style(fillW, s.Padding(sp1+2, sp2), s.Radius(radius),
				s.Hover(s.Background(s.Palette.SurfaceHover)), s.Focused(s.Background(s.Palette.SurfaceHover)),
				s.Checked(s.TextColor(colAccentInk))).OnClick(choose).Children(func() {
				ui.Row().Style(fillW, s.Align(s.Center)).Children(func() {
					ui.Text(caption).Style(s.SingleLine(true))
					if on {
						ui.Icon(icon.Must("check")).Style(s.Width(14), s.Height(14), s.Margin(0, 0, 0, sp1))
					}
					ui.Spacer()
					if a.snap.workbenchCurrent() {
						muted(fmt.Sprint(count))
					}
				})
			})
		}
		for _, c := range a.scopeCounts() {
			item(a.scopeLabel(c), a.T(string(c.scope)), c.count, p.scope == c.scope && p.wait == "", func() { a.toggleScope(c.scope) })
		}
		if buckets := a.waitBucketCounts(); len(buckets) > 0 {
			menu.Separator().Style(fillW, s.Height(1), s.Background(colDivider), s.Margin(sp1, 0))
			muted(a.T("queue.wait.heading")).Style(s.FontSize(fsSmall), s.Padding(sp1, sp2))
			for _, c := range buckets {
				item(a.waitBucketLabel(c), a.T(string(c.bucket)), c.count, p.wait == c.bucket, func() { a.toggleWaitBucket(c.bucket) })
			}
		}
		if len(a.removedItems()) > 0 || p.scope == queueRemoved {
			c := scopeCount{scope: queueRemoved, count: a.filteredRemovedCount()}
			menu.Separator().Style(fillW, s.Height(1), s.Background(colDivider), s.Margin(sp1, 0))
			item(a.scopeLabel(c), a.T(string(queueRemoved)), c.count, p.scope == queueRemoved, func() { a.toggleScope(queueRemoved) })
		}
	}, ui.Placement{Align: s.End})
}

func (a *App) toggleScope(scope queueScope) {
	p := &a.prs
	if p.scope == scope && p.wait == "" {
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
	if it.Historical && it.Kind == "" && a.snap.isRemoved(it) {
		return a.T("queue.removed"), toneNeutral
	}
	if it.Historical {
		if it.View.Last.Canceled() {
			return a.T("stage.canceled"), toneNeutral
		}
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
		return a.T("delivery.postFailed"), toneDanger
	}
	if it.Kind == kindDraft {
		return a.draftStatusChip(it)
	}
	if queueFor(it) == queueWaiting {
		switch b := waitBucketFor(it); b {
		case waitReady, waitCIPending, waitCIFailed, waitVerify, waitRetry:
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
	if waitBucketFor(it) == waitRetry && itemReasonCode(it) == string(policy.ReasonRetryBackoff) {
		return status, it.View.MatchedRuleName
	}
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
		"tray.unknownCounts":  {"审查中 %d · 等待和需处理数量未知", "Reviewing %d · Waiting and attention counts unknown", "レビュー中 %d · 待機中・要対応の件数は不明"},
		"queue.running":       {"审查中", "Reviewing", "レビュー中"},
		"queue.waiting":       {"等待中", "Waiting", "待機中"},
		"queue.failed":        {"失败", "Failed", "失敗"},
		"queue.drafts":        {"草稿", "Drafts", "下書き"},
		"queue.done":          {"已完成", "Done", "完了"},
		"queue.skipped":       {"已跳过", "Skipped", "スキップ"},
		"queue.back":          {"返回列表", "Back to list", "一覧に戻る"},
		"queue.retry":         {"等待重试", "Retry pending", "再試行待ち"},
		"queue.unconfirmed":   {"发布待核对", "Check publication", "公開の確認待ち"},
		"queue.findings":      {"%d 条意见", "%d findings", "指摘 %d 件"},
		"queue.wait.heading":  {"等待构成", "Waiting breakdown", "待機の内訳"},
		"queue.filter":        {"状态", "Status", "状態"},
		"queue.wait.ready":    {"就绪", "Ready", "準備完了"},
		"queue.wait.ci":       {"等待 CI", "CI pending", "CI 待ち"},
		"queue.wait.ciFailed": {"CI 失败", "CI failed", "CI 失敗"},
		"queue.wait.verify":   {"等待验证", "Verifying", "検証待ち"},
		"queue.wait.other":    {"其他等待", "Other", "その他待機"},
		"queue.wait.sidebar":  {"等待 %d · 就绪 %d", "Wait %d · Ready %d", "待機 %d · 準備 %d"},
		"queue.wait.detail":   {"%d（%s）", "%d (%s)", "%d（%s）"},
	})
}
