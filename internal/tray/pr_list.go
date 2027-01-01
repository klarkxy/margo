package tray

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ELY-Open-Source/CrychicUI/input"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func shortHead(head string) string { return head[:min(8, len(head))] }

func (a *App) showRepoPRs(name string) {
	a.navigate(PagePRs)
	a.prs.filter, a.prs.filterChosen = prFilterAll, true
	a.prs.query, a.prs.selected, a.prs.target = name+"#", "", ""
	a.prs.scrollToSelected = true
	a.bump()
}

func (a *App) visiblePRs() []PRItem {
	p := &a.prs
	q := normalizePRQuery(p.query)
	items := a.snap.Items
	if p.scope == queueRemoved {
		items = a.removedItems()
	}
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
		if p.scope != queueRemoved && a.snap.isRemoved(it) && (p.target != it.Key || !p.showHistory()) {
			continue
		}
		if p.scope != "" && p.scope != queueRemoved && queueFor(it) != p.scope {
			continue
		}
		if p.wait != "" && waitBucketFor(it) != p.wait {
			continue
		}
		if p.scope == "" && !inFilter(it, p.filter) {
			continue
		}
		if !matchesPRQuery(it, q) {
			continue
		}
		out = append(out, it)
	}
	if p.target != "" && p.showHistory() && q == "" {
		if index := slices.IndexFunc(out, func(it PRItem) bool { return it.Key == p.target }); index >= 0 {
			if !a.snap.isRemoved(out[index]) {
				p.target = ""
			}
		} else if it, ok := a.pendingTarget(); ok {
			out = append([]PRItem{it}, out...)
		}
	}
	if p.filter == prFilterActive && (p.scope == "" || p.scope == queueWaiting) {
		// Preserve inbox activity order within each group.
		slices.SortStableFunc(out, func(x, y PRItem) int {
			return activePRRank(x) - activePRRank(y)
		})
	}
	return out
}

func activePRRank(it PRItem) int {
	if it.Kind == kindRunning {
		return 0
	}
	if waitBucketFor(it) == waitReady {
		return 1
	}
	return 2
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

func clampFilter(idx, n int) int {
	if idx < 0 || idx >= n {
		return 0
	}
	return idx
}

func (a *App) prList() {
	p := &a.prs
	querySig := bindSignal(a, &p.query)

	listMemo := ui.NewMemoFunc(func() []PRItem {
		a.watch()
		return a.visiblePRs()
	}, nil)

	selSig := ui.NewSignal(p.selected)
	var listEl *ui.ListElement[PRItem, string]

	syncSelection := func() {
		items := listMemo.Peek()
		pos := slices.IndexFunc(items, func(it PRItem) bool { return it.Key == p.selected })
		if pos < 0 && len(items) > 0 {
			pos = 0
			p.scrollToSelected = true
		}
		wantKey := ""
		if pos >= 0 && pos < len(items) {
			wantKey = items[pos].Key
		}
		changed := p.row != pos || p.selected != wantKey
		p.row = pos
		p.selected = wantKey
		if p.selected != p.target {
			p.target = ""
		}
		if selSig.Peek() != wantKey {
			selSig.Set(wantKey)
		}
		if p.scrollToSelected {
			p.scrollToSelected = false
			if listEl != nil && pos >= 0 {
				listEl.ScrollTo(pos, s.Center)
			}
		}
		if changed {
			a.bump()
		}
	}

	ui.Watch(func() uint64 { return a.watch() }, func(_, _ uint64) {
		syncSelection()
	})
	ui.Watch(selSig.Get, func(key, prev string) {
		if key == prev || key == p.selected {
			return
		}
		items := listMemo.Peek()
		pos := slices.IndexFunc(items, func(it PRItem) bool { return it.Key == key })
		if pos >= 0 {
			p.row = pos
			p.selected = key
			if p.selected != p.target {
				p.target = ""
			}
			a.bump()
		}
	})

	ui.Column().Style(fillStyle).Children(func() {
		ui.Column().Style(fillW, s.Gap(sp2), s.Padding(sp4, sp3, sp3, sp3)).Children(func() {
			ui.Row().Style(fillW, s.Align(s.Center), s.Gap(sp2)).Children(func() {
				ui.Text(a.T("pr.listTitle")).Style(s.FontSize(fsTitle), s.When(func() bool { a.watch(); return p.split < 300 }, s.FontSize(fsSection)), s.FontWeight(s.Bold), s.TextColor(s.Palette.Text), grow1)
				actionButton(a.T("pr.manual"), func() {
					p.manual = manualForm{open: true}
					a.bump()
				}).Disabled(func() bool {
					a.watch()
					return !a.snap.Online || a.snap.Status.Draining()
				})
			})
			a.prFilters(listMemo)
			ui.Row().Style(fillW, s.Gap(sp2), s.Align(s.Center)).Children(func() {
				input.SearchInput(querySig, input.SearchInputOptions{Placeholder: a.T("pr.search")}).
					Style(grow1).OnChange(func() {
					p.query = querySig.Peek()
					p.scrollToSelected = true
					a.bump()
				})
			})
		})

		a.listTools(listMemo)

		ui.Show(func() bool {
			return len(listMemo.Get()) == 0
		}, func() {
			ui.Column().Style(fillW, growV).Children(func() {
				ui.Show(func() bool {
					a.watch()
					return p.scope == queueRemoved && p.query == ""
				}, func() {
					emptyStateWith("trash-2", a.T("remove.empty"), "", "", nil)
				}, func() {
					ui.Show(func() bool {
						a.watch()
						return a.snap.workbenchCurrent() && p.scope == "" && p.wait == "" && p.filter == prFilterAttention && p.query == ""
					}, func() {
						emptyState(a.T("pr.caughtUp"), a.T("pr.caughtUpHint"))
					}, func() {
						emptyState(a.T("pr.noMatches"), "")
					})
				})
			})
		}, func() {
			selectionPanel().Children(func() {
				// In a running-only queue, every row already has the same
				// status. Show the useful stage beside the repository instead.
				ui.DynamicOn(func() bool { a.watch(); return p.scope == queueRunning }, func(runningOnly bool) {
					height := float32(76)
					if runningOnly {
						height = 60
					}
					listEl = ui.List(listMemo, func(it PRItem) string { return it.Key }, func(initial PRItem, r ui.ListRow) {
						key := initial.Key
						current := func() PRItem {
							for _, item := range listMemo.Get() {
								if item.Key == key {
									return item
								}
							}
							return initial
						}
						currentPeek := func() PRItem {
							for _, item := range listMemo.Peek() {
								if item.Key == key {
									return item
								}
							}
							return initial
						}
						listRow(r.Selected, height).Children(func() {
							title := func() string {
								a.watch()
								it := current()
								if it.Title != "" {
									return it.Title
								}
								return a.reason(it)
							}
							ui.Text(title).TooltipTruncated().Style(s.FontSize(fsBody), s.FontWeight(s.Semibold),
								s.SingleLine(true), fillW, s.TextColor(s.Palette.Text))
							ui.Row().Style(fillW, s.Gap(sp2), s.Align(s.Center)).Children(func() {
								reference := prRef(initial.Repo, initial.Number)
								muted(reference).TruncateMiddle().TooltipTruncated().Style(grow1, s.SingleLine(true))
								if runningOnly {
									stage := func() string {
										a.watch()
										label, more := a.rowStatus(current())
										return fallback(more, label)
									}
									muted(stage).Tooltip(func() string {
										return stage() + "   " + a.rowTime(current())
									}).Style(s.SingleLine(true), s.MaxWidth(144), s.TextColor(colInfo))
									return
								}
								muted(func() string {
									a.watch()
									return a.rowTime(current())
								}).Style(s.SingleLine(true), s.NoShrink(true))
							})
							if runningOnly {
								return
							}
							ui.DynamicOn(func() string {
								a.watch()
								it := current()
								st, more := a.rowStatus(it)
								return string(it.Kind) + "|" + string(waitBucketFor(it)) + "|" + st + "|" + more
							}, func(_ string) {
								a.queueLine(currentPeek())
							})
						})
					}).RowHeight(height).Select(selSig).RowLabel(func(it PRItem) string {
						status, _ := a.itemStatusChip(it)
						return it.Key + " " + it.Title + " " + status
					}).Style(fillW, growV)
					// A scope change can consume the scroll request on the old list.
					if pos := slices.IndexFunc(listMemo.Peek(), func(it PRItem) bool { return it.Key == p.selected }); pos >= 0 {
						listEl.ScrollTo(pos, s.Center)
					}
				})
			})
		})

		a.automaticFooter()
		ui.Show(func() bool {
			a.watch()
			return p.showHistory()
		}, func() {
			a.historyFooter()
		})
	})
}

func (a *App) selectedPR() (PRItem, bool) {
	if a.prs.scope == queueRemoved {
		for _, item := range a.removedItems() {
			if item.Key == a.prs.selected {
				return item, true
			}
		}
		return PRItem{}, false
	}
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
	if it.Attention == attnPublishErr {
		return a.T("delivery.postFailed")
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
	var recheckAt time.Time
	if dv := it.View.Dispatch; it.View.Running == nil && dv != nil {
		r = dispatchWaitReason(it, r)
		if dv.RecheckAt.After(a.nowTime()) {
			recheckAt = dv.RecheckAt
		}
	}
	k := "why." + r
	if _, ok := catalog[k]; ok {
		r = a.T(k)
	} else if dk := "delivery.reason." + r; catalog[dk] != (msg{}) {
		r = a.T(dk)
	} else {
		r = strings.ReplaceAll(r, "_", " ")
	}
	if rule := it.View.MatchedRuleName; rule != "" {
		r += " · " + rule
	}
	if includeTime {
		if cur := it.View.Current; recheckAt.IsZero() && cur != nil && cur.NextAt.After(a.nowTime()) {
			recheckAt = cur.NextAt
		}
		if !recheckAt.IsZero() {
			r = strings.TrimSpace(r + "  " + a.Tf("queue.next", a.fmtClock(recheckAt)))
		}
	}
	return strings.TrimSpace(r)
}

func dispatchWaitReason(it PRItem, reason string) string {
	dv := it.View.Dispatch
	if dv != nil && it.View.Running == nil && dv.WaitReason != "" && dv.WaitReason != engine.WaitReasonReady &&
		(reason == "" || reason == string(policy.ReasonReady) || reason == string(policy.ReasonManualRequest)) {
		return dv.WaitReason
	}
	return reason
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
		if a.snap.workbenchCurrent() {
			// A complete first read can safely show a quiet inbox. Keep
			// anything readable visible on a partial or stale first read.
			p.filter, p.filterChosen = prFilterAttention, true
			return
		}
		p.filter = prFilterAll
		for _, it := range a.snap.activeItems() {
			if needsDecision(it) {
				p.filter = prFilterAttention
				break
			}
			if it.Kind == kindQueued || it.Kind == kindCI || it.Kind == kindRunning {
				p.filter = prFilterActive
			}
		}
		// A later complete snapshot may still select the inbox.
	}
}

type prSyncKey struct {
	snap        *Snapshot
	showHistory bool
}

func (a *App) prsView() {
	p := &a.prs
	if p.split == 0 {
		p.split = 342
	}
	splitSig := bindSignal(a, &p.split)
	ui.Watch(splitSig.Get, func(v, prev float32) {
		if v != prev && p.split != v {
			wasCompact := p.split < 300
			p.split = v
			if (v < 300) != wasCompact {
				a.bump()
			}
		}
	})

	ui.Watch(func() prSyncKey {
		a.watch()
		return prSyncKey{snap: a.snap, showHistory: p.showHistory()}
	}, func(cur, _ prSyncKey) {
		prevFilter, prevChosen := p.filter, p.filterChosen
		a.chooseDefaultFilter()
		if cur.showHistory {
			a.ensureHistory()
		}
		if p.filter != prevFilter || p.filterChosen != prevChosen {
			a.bump()
		}
	})

	ui.Show(func() bool {
		a.watch()
		return a.snap.Online && !a.snap.workbenchCurrent()
	}, func() {
		banner(toneWarning, a.T("pr.stale"), a.T("common.refresh"), func() { a.wake() })
	})

	ui.Split(splitSig, func() { a.prList() }, func() {
		ui.DynamicOn(func() string {
			a.watch()
			if it, ok := a.selectedPR(); ok {
				return "pr:" + it.Key
			}
			if a.snap.FetchedAt.IsZero() {
				return "empty:loading"
			}
			if p.scope == queueRemoved && p.query == "" {
				return "empty:removed"
			}
			if a.snap.workbenchCurrent() && len(a.snap.Items) == 0 && p.query == "" && p.scope == "" && p.wait == "" {
				return "empty:start"
			}
			if a.snap.workbenchCurrent() && p.filter == prFilterAttention && p.query == "" && p.scope == "" && p.wait == "" {
				return "empty:brief"
			}
			return "empty:none"
		}, func(mode string) {
			if key, ok := strings.CutPrefix(mode, "pr:"); ok {
				a.prDetail(key)
				return
			}
			a.setHint(func(h *fetchHints) { h.live = false })
			switch mode {
			case "empty:loading":
				emptyState(a.T("common.loading"), "")
			case "empty:removed":
				emptyStateWith("trash-2", a.T("remove.empty"), "", "", nil)
			case "empty:brief":
				a.inboxBrief()
			case "empty:start":
				emptyStateWith("git-pull-request", a.T("pr.getStarted"), a.T("pr.startHint"), a.T("pr.pickRepos"), func() {
					a.jumpRepos(repoFilterAll)
				})
			default:
				emptyState(a.T("pr.noSelection"), "")
			}
		})
	}).Reset(342).LimitsFunc(func(room float32) ui.SplitLimits {
		return ui.SplitLimits{FirstMin: 242, SecondMin: 348}
	}).Style(fillW, growV)

	a.manualDialog()
	a.batchDialog()
	a.prDialogs()
	a.removalPrompt()
}

func prID(v state.PRKey) string { return fmt.Sprintf("%s#%d", v.FullName(), v.Number) }

func init() {
	register(map[string]msg{
		"pr.listTitle":     {"工作台", "Workbench", "ワークベンチ"},
		"pr.caughtUp":      {"暂时没有待处理的 PR", "Inbox is clear", "要対応の PR はありません"},
		"pr.caughtUpHint":  {"新草稿和异常会显示在这里。", "New drafts and issues appear here.", "新しい下書きや問題をここに表示します。"},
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
		"pr.active":        {"跟进中", "Active", "進行中"},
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
		"why.verification_pending":   {"等待核实 PR 状态", "Verifying PR state", "PR の状態を確認中"},
		"why.checks_pending":         {"等待检查完成", "Waiting for checks", "チェック完了待ち"},
		"why.checks_failed":          {"有检查未通过", "Checks failed", "チェック失敗"},
		"why.checks_unknown":         {"无法获取检查结果", "Checks unavailable", "チェック結果を取得できません"},
		"why.rule_skip":              {"规则跳过", "Skipped by rule", "ルールでスキップ"},
		"why.rule_review":            {"命中审查规则", "Matched a review rule", "レビュールールに一致"},
		"why.no_rule_matched":        {"没有命中审查规则", "No matching rule", "一致するルールなし"},
		"why.quota_hour":             {"每小时额度已用完", "Hourly limit reached", "時間上限に到達"},
		"why.quota_day":              {"今日额度已用完", "Daily limit reached", "本日の上限に到達"},
		"why.token_budget_global":    {"已达每日 Token 预算", "Daily token limit reached", "一日のトークン上限に到達"},
		"why.token_budget_repo":      {"已达仓库 Token 预算", "Repository token limit reached", "リポジトリのトークン上限に到達"},
		"why.token_budget_owner":     {"已达用户或组织共享 Token 预算", "Owner token limit reached", "所有者の共有トークン上限に到達"},
		"why.debounce":               {"等待推送稳定", "Waiting after push", "プッシュ後の待機"},
		"why.manual_request":         {"手动请求", "Manual request", "手動リクエスト"},
		"why.access_blocked":         {"检查仓库访问权限", "Check repository permissions", "リポジトリの権限を確認"},
		"why.draft_pr":               {"草稿 PR", "Draft PR", "下書き PR"},
		"why.not_watched":            {"未监控", "Not monitored", "監視対象外"},
		"why.failed":                 {"审查失败", "Review failed", "レビュー失敗"},
		"why.retry_backoff":          {"等待重试", "Waiting to retry", "再試行待ち"},
		"why.already_reviewed":       {"已审查当前版本", "Current revision reviewed", "現在のリビジョンをレビュー済み"},
		"why.ready":                  {"等待空闲名额", "Waiting for a slot", "空き待ち"},
		"why.paused":                 {"监控已暂停", "Monitoring paused", "監視を停止中"},
		"why.closed":                 {"已关闭或合并", "Closed or merged", "終了またはマージ済み"},
		"why.canceled":               {"已取消", "Canceled", "キャンセル済み"},
		"why.identity_unknown":       {"等待核实账号", "Verifying account", "アカウント確認中"},
		"why.reviewers_unknown":      {"等待核实审查人", "Verifying reviewers", "レビュアーを確認中"},
		"why.scan_unverified":        {"等待重新扫描", "Waiting for another scan", "再スキャン待ち"},
		"why.partial_discovery":      {"仓库发现尚未完成", "Discovery is incomplete", "リポジトリ検出が未完了"},
		"why.persistence_failed":     {"保存失败", "Could not save", "保存に失敗"},
		"why.held":                   {"已暂缓", "On hold", "保留中"},
		"why.breaker_open":           {"供应商暂不可用", "Provider unavailable", "プロバイダーを利用できません"},
		"why.model_probe":            {"正在恢复探测", "Recovery probe active", "回復プローブ中"},
		"why.model_degraded":         {"模型降级限流中", "Model degraded", "モデル縮退中"},
		"why.model_pr_capacity":      {"单模型 PR 并发已满", "Model PR limit reached", "モデル別 PR 上限に達しました"},
		"why.model_worker_capacity":  {"单模型工作并发已满", "Model worker limit reached", "モデル別ワーカー上限に達しました"},
		"why.global_pr_capacity":     {"全局 PR 并发已满", "Global PR limit reached", "全体の PR 上限に達しました"},
		"why.global_worker_capacity": {"全局工作并发已满", "Global worker limit reached", "全体のワーカー上限に達しました"},
		"why.model_resolve_error":    {"模型配置无效", "Invalid model configuration", "モデル設定が無効です"},
		"why.priority_queue":         {"等待高优先级任务", "Waiting behind priority review", "優先レビュー完了待ち"},
		"why.preflight":              {"正在预检 PR", "Preflight check in progress", "事前確認中"},
		"why.batch_pacing":           {"批量重试限速等待", "Waiting for batch pacing", "一括再試行の間隔待ち"},
		"why.publishing":             {"正在发布审查", "Publishing review", "レビュー公開中"},
		"why.reply_writing":          {"正在写入回复", "Writing reply", "返信書き込み中"},
		"why.who_mismatch":           {"不符合审查范围", "Outside review scope", "レビュー対象外"},
		"why.author_not_allowed":     {"作者不在审查范围内", "Author outside scope", "対象外の作成者"},
		"why.locked_no_access":       {"无权访问", "Access denied", "アクセス権がありません"},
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
