package tray

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func shortHead(head string) string { return head[:min(8, len(head))] }

func (a *App) showRepoPRs(name string) {
	a.navigate(PagePRs)
	a.prs.filter, a.prs.filterChosen = prFilterAll, true
	a.prs.query, a.prs.selected, a.prs.target = name+"#", "", ""
	a.prs.scrollToSelected = true
}

func (a *App) visiblePRs() []PRItem {
	p := &a.prs
	q := strings.ToLower(strings.TrimSpace(p.query))
	if strings.HasPrefix(q, "https://") {
		if repo, number, ok := pastedPR(q); ok {
			q = prRef(repo, number)
		}
	}
	items := a.snap.Items
	if p.showHistory() && len(p.history.rows) > 0 {
		seen := make(map[string]bool, len(items))
		for _, it := range items {
			seen[it.Key] = true
		}
		items = slices.Clone(items)
		for _, it := range p.history.rows {
			if !seen[it.Key] {
				items = append(items, it)
			}
		}
		slices.SortStableFunc(items, func(x, y PRItem) int { return y.Activity.Compare(x.Activity) })
	}
	out := make([]PRItem, 0, len(items))
	for _, it := range items {
		if p.scope != "" && queueFor(it) != p.scope {
			continue
		}
		if p.scope == "" && p.filter == prFilterAttention && it.Attention == attnNone {
			continue
		}
		if p.scope == "" && p.filter == prFilterActive && it.Kind != kindQueued && it.Kind != kindRunning && it.Kind != kindCI {
			continue
		}
		if !matchesPRQuery(it, q) {
			continue
		}
		out = append(out, it)
	}
	if p.target != "" && p.showHistory() && q == "" {
		if slices.ContainsFunc(out, func(it PRItem) bool { return it.Key == p.target }) {
			p.target = ""
		} else if it, ok := a.pendingTarget(); ok {
			out = append([]PRItem{it}, out...)
		}
	}
	return out
}

// Notifications and manual requests can arrive before the next poll. Keep
// the requested PR selected instead of silently displaying an unrelated one.
func (a *App) pendingTarget() (PRItem, bool) {
	key, err := state.ParsePRKey(a.prs.target)
	if err != nil {
		return PRItem{}, false
	}
	it := classifyPRs([]engine.PRView{{Key: key}}, nil)[0]
	it.Title = it.Key
	it.Historical = true
	return it, true
}

func (a *App) prList(c *ui.Context) {
	p := &a.prs
	ui.Column(c).Fill().Children(func() {
		ui.Column(c).FillWidth().Gap(sp2).Padding(sp4, sp3, sp3, sp3).Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(sp2).Children(func() {
				ui.Text(c, a.T("pr.listTitle")).FontSize(fsTitle).Bold().Grow(1)
				if ui.PrimaryButton(c, a.T("pr.manual")).Disabled(!a.snap.Online || a.snap.Status.Draining()).Clicked() {
					p.manual = manualForm{open: true}
				}
			})
			if p.scope != "" {
				ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(sp2).Children(func() {
					ui.Text(c, a.T(string(p.scope))).Bold().FontSize(fsSection).Grow(1)
					if ui.Button(c, a.T("queue.back")).Clicked() {
						p.scope, p.scrollToSelected = "", true
					}
				})
			} else if ui.Segmented(c, &p.filter, a.T("pr.attention"), a.T("pr.active"), a.T("pr.all")).FillEqually().FillWidth().Label(a.T("nav.prs")).Changed() {
				p.filterChosen = true
				p.scrollToSelected = true
			}
			ui.Row(c).FillWidth().Gap(sp2).AlignItems(ui.Center).Children(func() {
				if ui.SearchField(c, &p.query).Placeholder(a.T("pr.search")).Label(a.T("pr.search")).Grow(1).Changed() {
					p.scrollToSelected = true
				}
			})
		})
		if p.showHistory() {
			a.ensureHistory()
		}
		list := a.visiblePRs()
		if p.scope == queueFailed || p.scope == "" && p.filter == prFilterAttention {
			ids := failedIDs(list)
			if len(ids) > 1 {
				ui.Row(c).FillWidth().Padding(sp1, sp3, sp2, sp3).AlignItems(ui.Center).Children(func() {
					muted(c, a.Tf("pr.failures", len(ids))).Grow(1)
					if ui.Button(c, a.T("pr.retryAll")).Disabled(!a.canPreviewBatch()).Clicked() {
						a.previewRetry(ids)
					}
				})
			}
		}
		if p.batch.tracking() {
			if ui.Button(c, a.T("pr.batch")).Margin(0, sp3, sp2, sp3).Clicked() {
				p.batch.open = true
			}
		}
		pos := slices.IndexFunc(list, func(it PRItem) bool { return it.Key == p.selected })
		if pos < 0 && len(list) > 0 {
			pos = 0
			p.scrollToSelected = true
		}
		p.list.Selected = &p.row
		p.list.Key = func(i int) any { return list[i].Key }
		p.list.Label = func(i int) string { return list[i].Key + " " + list[i].Title + " " + a.T(kindKey(list[i].Kind)) }
		if p.scrollToSelected || p.row != pos {
			p.list.Choose(pos)
			if pos >= 0 {
				p.list.ScrollIntoView(pos)
			}
			p.scrollToSelected = false
		}
		selectionPanel(c).Children(func() {
			ui.List(c, &p.list, len(list), func(i int) {
				it := list[i]
				listRow(c, p.row == i, 82).Children(func() {
					ui.Row(c).FillWidth().Gap(7).AlignItems(ui.Center).Children(func() {
						reference := prRef(it.Repo, it.Number)
						ui.Text(c, reference).Grow(1).SingleLine().TruncateMiddle().Tooltip(reference).FontSize(fsBody).FontWeight(600)
						muted(c, a.rowTime(it)).SingleLine().Shrink(0)
					})
					title := it.Title
					if title == "" {
						title = a.reason(it)
					}
					ui.Text(c, title).FontSize(fsBody).SingleLine().FillWidth().Tooltip(title)
					a.queueLine(c, it)
				})
			}).FillWidth().Grow(1).Children(func() {
				if len(list) == 0 {
					if a.snap.workbenchCurrent() && p.scope == "" && p.filter == prFilterAttention && p.query == "" {
						emptyState(c, a.T("pr.caughtUp"), a.T("pr.caughtUpHint"))
					} else {
						emptyState(c, a.T("pr.noMatches"), "")
					}
				}
			})
		})
		if p.row >= 0 && p.row < len(list) {
			p.selected = list[p.row].Key
		} else {
			p.selected = ""
		}
		if p.selected != p.target {
			p.target = ""
		}
		if p.showHistory() {
			a.historyFooter(c)
		}
	})
}

func (a *App) selectedPR() (PRItem, bool) {
	for _, it := range a.snap.Items {
		if it.Key == a.prs.selected {
			return it, true
		}
	}
	if a.prs.showHistory() {
		for _, it := range a.prs.history.rows {
			if it.Key == a.prs.selected {
				return it, true
			}
		}
	}
	if a.prs.target != "" && a.prs.selected == a.prs.target {
		return a.pendingTarget()
	}
	return PRItem{}, false
}

func (a *App) reason(it PRItem) string {
	return a.prReason(it, true)
}

func (a *App) prReason(it PRItem, includeTime bool) string {
	if it.Historical {
		return a.T("pr.historical")
	}
	if it.Attention == attnFailed {
		if current := it.View.Current; current != nil && current.State == "failed" && current.LastFailure != nil &&
			current.Attempts == 0 && (current.RetryEligible == nil || !*current.RetryEligible) {
			return a.T("target.unowned")
		}
		if text := a.failureText(it.failureAttempt()); text != "" {
			return text
		}
	}
	if it.Attention == attnDraft {
		return ""
	}
	if k := attnKey(it.Attention); k != "" {
		return a.T(k)
	}
	if it.Kind == kindRunning && it.View.Running != nil {
		if it.View.Running.Stage == "reviewing" {
			return a.T(kindKey(kindRunning))
		}
		return a.stage(it.View.Running.Stage)
	}
	if it.Kind == kindDone && it.Draft != nil && it.Draft.Status == store.DraftPosted {
		return a.postedLabel(it.Draft)
	}
	r := it.Reason
	if r == "" {
		r = string(it.View.Reason)
	}
	k := "why." + r
	if _, ok := catalog[k]; ok {
		r = a.T(k)
	} else {
		r = strings.ReplaceAll(r, "_", " ")
	}
	if rule := it.View.MatchedRuleName; rule != "" {
		r += " · " + rule
	}
	if cur := it.View.Current; includeTime && cur != nil && cur.NextAt.After(time.Now()) {
		r = strings.TrimSpace(r + "  " + a.Tf("queue.next", fmtClock(cur.NextAt)))
	}
	return strings.TrimSpace(r)
}

func (a *App) stage(s string) string {
	if _, ok := catalog["stage."+s]; ok {
		return a.T("stage." + s)
	}
	if progress, ok := strings.CutPrefix(s, "directions "); ok {
		return a.T("stage.directions") + " " + progress
	}
	return strings.ReplaceAll(s, "_", " ")
}
func (a *App) schemaCompatible() bool {
	switch a.snap.Status.Compatibility() {
	case api.ServiceSchemaOlder, api.ServiceSchemaNewer:
		return false
	default:
		return true
	}
}
func (a *App) canAct() bool {
	s := a.snap
	return s.workbenchCurrent() && !a.isBusy("github.action") && a.currentAccount(s.accountEpoch) &&
		a.schemaCompatible() &&
		(s.Status.Readiness == "" || s.Status.Readiness == api.DaemonReady)
}

func (a *App) identity() string {
	return a.snap.login()
}

func (a *App) chooseDefaultFilter() {
	p := &a.prs
	if !p.filterChosen && len(a.snap.Items) > 0 {
		p.filter = prFilterAll
		for _, it := range a.snap.Items {
			if it.Attention != attnNone {
				p.filter = prFilterAttention
				break
			}
			if it.Kind == kindQueued || it.Kind == kindCI || it.Kind == kindRunning {
				p.filter = prFilterActive
			}
		}
		// Show available rows during a partial first poll. Let a complete
		// snapshot choose again unless the user has picked a filter.
		p.filterChosen = a.snap.workbenchCurrent()
	}
}

func (a *App) prsView(c *ui.Context) {
	p := &a.prs
	a.chooseDefaultFilter()
	w, _ := c.Size()
	if p.split == 0 {
		p.split = 342
	}
	p.split = max(242, min(p.split, w-navWidth(c)-348))
	if a.snap.Online && !a.snap.workbenchCurrent() {
		if banner(c, toneWarning, a.T("pr.stale"), a.T("common.refresh")) {
			a.wake()
		}
	}
	ui.Split(c, &p.split, func() { a.prList(c) }, func() {
		if it, ok := a.selectedPR(); ok {
			a.prDetail(c, it)
		} else {
			msg := a.T("pr.noSelection")
			if a.snap.FetchedAt.IsZero() {
				msg = a.T("common.loading")
			} else if a.snap.workbenchCurrent() && len(a.snap.Items) == 0 && p.query == "" && p.scope == "" {
				emptyState(c, a.T("pr.getStarted"), a.T("pr.startHint"))
				ui.Row(c).FillWidth().Justify(ui.Center).Children(func() {
					if ui.Button(c, a.T("pr.pickRepos")).Clicked() {
						a.jumpRepos(repoFilterAll)
					}
				})
				return
			}
			emptyState(c, msg, "")
		}
	}).SplitReset(342).FillWidth().Grow(1)
	a.manualDialog(c)
	a.batchDialog(c)
	a.prDialogs(c)
}

func prID(v state.PRKey) string { return fmt.Sprintf("%s#%d", v.FullName(), v.Number) }

func init() {
	register(map[string]msg{
		"pr.listTitle":     {"审查列表", "Reviews", "レビュー一覧"},
		"pr.caughtUp":      {"暂时没有待处理的 PR", "Inbox is clear", "要対応の PR はありません"},
		"pr.caughtUpHint":  {"切换到「进行中」查看进度，或在「全部」中查找历史记录。", "Check Active for progress or All for earlier reviews.", "進行中の状況や「すべて」の履歴を確認できます。"},
		"pr.getStarted":    {"开始第一次审查", "Start your first review", "最初のレビューを開始"},
		"pr.startHint":     {"用「手动审查」指定一个 PR，或选择要自动监控的仓库。", "Use Review a PR for a single request or choose repositories to watch automatically.", "手動で PR を指定するか、自動監視するリポジトリを選択してください。"},
		"pr.pickRepos":     {"选择监控仓库", "Choose repositories", "監視するリポジトリを選択"},
		"queue.next":       {"下次检查 %s", "Next check %s", "次回の確認 %s"},
		"stage.prepare":    {"准备变更", "Preparing changes", "変更を準備中"},
		"stage.survey":     {"调查变更", "Surveying changes", "変更を調査中"},
		"stage.plan":       {"规划审查", "Planning review", "レビューを計画中"},
		"stage.directions": {"审查方向", "Directions", "レビュー観点"},
		"stage.recheck":    {"复核历史意见", "Rechecking findings", "以前の指摘を再確認中"},
		"stage.filter":     {"筛选意见", "Filtering findings", "指摘を選別中"},
		"stage.save":       {"保存草稿", "Saving draft", "下書きを保存中"},
		"pr.attention":     {"需处理", "Inbox", "要対応"},
		"pr.active":        {"进行中", "Active", "進行中"},
		"pr.all":           {"全部", "All", "すべて"},
		"pr.search":        {"搜索 PR、仓库或作者", "Search PRs, repos, authors", "PR、リポジトリ、作成者"},
		"pr.manual":        {"手动审查", "Review a PR", "手動レビュー"},
		"pr.paste":         {"选择仓库或粘贴 PR 链接", "Choose a repository or paste a PR URL", "リポジトリを選択または PR の URL を貼り付け"},
		"pr.pasteHint":     {"可直接粘贴 GitHub PR 链接或 owner/repo#123，也可分别填写仓库和编号。", "Paste a GitHub PR URL or owner/repo#123, or enter the repository and number separately.", "GitHub の PR リンクか owner/repo#123 を貼り付けるか、リポジトリと番号を個別に入力してください。"},
		"pr.failures":      {"%d 个失败", "%d failed", "失敗 %d 件"},
		"pr.retryAll":      {"全部重试", "Retry all", "すべて再試行"},
		"pr.batch":         {"批量重试进度", "Batch progress", "一括再試行の進捗"},
		"pr.noMatches":     {"没有匹配的 PR", "No matching PRs", "一致する PR はありません"},
		"pr.noSelection":   {"选择一个 PR 查看详情", "Select a PR to see details", "PR を選んで詳細を表示"},
		"pr.history":       {"加载更早的审查", "Load older reviews", "過去のレビューを読み込む"},
		"pr.historical":    {"历史记录，当前状态未知", "Past review, current state unknown", "履歴、現在の状態は不明"},
		"pr.posted":        {"已发布", "Published", "公開済み"},
		"pr.stale":         {"PR 或草稿信息未更新，操作已暂停", "PR or draft data is stale. Actions are paused.", "PR または下書きの更新に失敗しました。操作は停止中です。"},
	})
}

func init() {
	register(map[string]msg{
		"why.verification_pending": {"等待核实 PR 状态", "Verifying PR state", "PR の状態を確認中"},
		"why.checks_pending":       {"等待检查完成", "Waiting for checks", "チェック完了待ち"},
		"why.checks_failed":        {"有检查未通过", "Checks failed", "チェック失敗"},
		"why.checks_unknown":       {"无法获取检查结果", "Checks unavailable", "チェック結果を取得できません"},
		"why.rule_skip":            {"规则跳过", "Skipped by rule", "ルールでスキップ"},
		"why.rule_review":          {"命中审查规则", "Matched a review rule", "レビュールールに一致"},
		"why.no_rule_matched":      {"没有命中审查规则", "No matching rule", "一致するルールなし"},
		"why.quota_hour":           {"每小时额度已用完", "Hourly limit reached", "時間上限に到達"},
		"why.quota_day":            {"今日额度已用完", "Daily limit reached", "本日の上限に到達"},
		"why.token_budget_global":  {"已达每日 Token 预算", "Daily token limit reached", "一日のトークン上限に到達"},
		"why.token_budget_repo":    {"已达仓库 Token 预算", "Repository token limit reached", "リポジトリのトークン上限に到達"},
		"why.debounce":             {"等待推送稳定", "Waiting after push", "プッシュ後の待機"},
		"why.manual_request":       {"手动请求", "Manual request", "手動リクエスト"},
		"why.access_blocked":       {"检查仓库访问权限", "Check repository permissions", "リポジトリの権限を確認"},
		"why.draft_pr":             {"草稿 PR", "Draft PR", "下書き PR"},
		"why.not_watched":          {"未监控", "Not monitored", "監視対象外"},
		"why.retry_backoff":        {"等待重试", "Waiting to retry", "再試行待ち"},
		"why.already_reviewed":     {"已审查当前版本", "Current revision reviewed", "現在のリビジョンをレビュー済み"},
		"why.ready":                {"等待空闲名额", "Waiting for a slot", "空き待ち"},
		"why.paused":               {"监控已暂停", "Monitoring paused", "監視を停止中"},
		"why.closed":               {"已关闭或合并", "Closed or merged", "終了またはマージ済み"},
		"why.canceled":             {"已取消", "Canceled", "キャンセル済み"},
		"why.identity_unknown":     {"等待核实账号", "Verifying account", "アカウント確認中"},
		"why.reviewers_unknown":    {"等待核实审查人", "Verifying reviewers", "レビュアーを確認中"},
		"why.scan_unverified":      {"等待重新扫描", "Waiting for another scan", "再スキャン待ち"},
		"why.partial_discovery":    {"仓库发现尚未完成", "Discovery is incomplete", "リポジトリ検出が未完了"},
		"why.persistence_failed":   {"保存失败", "Could not save", "保存に失敗"},
		"why.held":                 {"已暂缓", "On hold", "保留中"},
		"why.breaker_open":         {"供应商暂不可用", "Provider unavailable", "プロバイダーを利用できません"},
		"why.who_mismatch":         {"不符合审查范围", "Outside review scope", "レビュー対象外"},
		"why.author_not_allowed":   {"作者不在审查范围内", "Author outside scope", "対象外の作成者"},
		"why.locked_no_access":     {"无权访问", "Access denied", "アクセス権がありません"},
	})
}

func init() {
	register(map[string]msg{
		"stage.reviewing":  {"正在审查", "Reviewing", "レビュー中"},
		"stage.publishing": {"正在发布", "Publishing", "公開中"},
		"stage.preparing":  {"准备中", "Preparing", "準備中"},
		"stage.fetching":   {"正在读取变更", "Fetching changes", "変更を取得中"},
		"stage.running":    {"运行中", "Running", "実行中"},
		"stage.failed":     {"失败", "Failed", "失敗"},
		"stage.succeeded":  {"成功", "Succeeded", "成功"},
		"stage.timed_out":  {"超时", "Timed out", "タイムアウト"},
		"stage.canceled":   {"已取消", "Canceled", "キャンセル済み"},
		"stage.posted":     {"已发布", "Published", "公開済み"},
		"stage.skipped":    {"已跳过", "Skipped", "スキップ"},
		"stage.watch":      {"自动审查", "Automatic", "自動"},
		"stage.manual":     {"手动审查", "Manual", "手動"},
	})
}
