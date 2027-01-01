package tray

import (
	"strconv"
	"strings"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

func (a *App) modelStatusRows() {
	a.watch()
	st := a.snap.Status
	if !a.snap.Online || len(st.Models) == 0 && st.WaitingPRs == 0 {
		muted(a.T("common.unknown"))
		return
	}
	muted(a.Tf("dispatch.waiting", st.WaitingPRs)).Style(fillW)
	muted(a.globalCapacityText()).Style(fillW).Selectable()
	for _, m := range st.Models {
		ui.Column().Key(m.Model).Style(fillW, s.Gap(sp1)).Children(func() {
			a.modelHealthRow(m.Model, m.Health, m.Cause, m.Until)
			muted(a.capacityText(m.PRInUse, m.PRLimit, m.WorkerInUse, m.WorkerLimit, m.WorkerReserved) + " · " + a.Tf("dispatch.related", m.WaitingPRs)).Style(fillW).Selectable()
		})
	}
}

func (a *App) modelHealthRow(model, health, cause string, until time.Time) {
	ui.Row().Style(fillW, s.Gap(sp2), s.Align(s.Center)).Children(func() {
		chip(a.dispatchHealthLabel(health), a.dispatchHealthTone(health)).Style(s.NoShrink(true))
		ui.Text(model).Style(grow1, s.FontWeight(s.Semibold)).Selectable()
	})
	var details []string
	if cause != "" {
		key := "breaker." + cause
		if catalog[key] == (msg{}) {
			key = "breaker.unknown"
		}
		details = append(details, a.T(key))
	}
	if !until.IsZero() {
		details = append(details, a.Tf("dispatch.recheck", breakerTime(until)))
	}
	if len(details) > 0 {
		muted(strings.Join(details, " · ")).Style(fillW).Selectable()
	}
}

func (a *App) globalCapacityText() string {
	st := a.snap.Status
	prs, workers := a.T("common.unknown"), a.T("common.unknown")
	if st.Concurrency > 0 {
		prs = strconv.Itoa(st.Concurrency)
	}
	if st.Workers != nil && st.Workers.Limit > 0 {
		workers = strconv.Itoa(st.Workers.Limit)
	}
	return a.Tf("dispatch.global", prs, workers)
}

func (a *App) capacityText(pr, prLimit, workers, workerLimit, reserved int) string {
	limit := func(n int) string {
		if n <= 0 {
			return a.T("dispatch.globalOnly")
		}
		return strconv.Itoa(n)
	}
	return a.Tf("dispatch.capacity", pr, limit(prLimit), workers, limit(workerLimit), reserved)
}

func init() {
	register(map[string]msg{
		"dispatch.models":            {"模型健康与容量", "Model health and capacity", "モデルの状態と使用状況"},
		"dispatch.waiting":           {"等待中的 PR 共 %d 个（已去重）", "%d distinct PRs waiting", "待機中の PR は合計 %d 件（重複を除く）"},
		"dispatch.related":           {"关联等待 %d", "Related waiting PRs %d", "関連する待機 PR %d 件"},
		"dispatch.capacity":          {"主 PR %d/%s · 工作线程 %d/%s · 预留 %d", "Primary PRs %d/%s · Workers %d/%s · Reserved %d", "主担当 PR %d/%s · ワーカー %d/%s · 予約 %d"},
		"dispatch.global":            {"各模型同时受全局上限约束：普通 PR %s，手动快车道可额外 1 个，工作线程 %s。", "Shared limits also apply: %s standard PRs (+1 for manual priority) and %s workers.", "モデル別上限に加え、全体で通常 PR %s 件（手動優先は追加 1 件まで）、ワーカー %s 個が上限です。"},
		"dispatch.candidatesUnknown": {"候选模型状态未知，请刷新重试。", "Candidate status unavailable. Refresh to retry.", "候補モデルの状態を取得できません。更新して再試行してください。"},
		"dispatch.globalOnly":        {"仅全局限制", "global only", "全体上限のみ"},
		"dispatch.recheck":           {"最早复判 %s", "Earliest recheck %s", "最短の再判定時刻 %s"},
		"dispatch.rule":              {"规则 #%d", "Rule #%d", "ルール #%d"},
		"dispatch.source.manual":     {"手动指定", "Manual override", "手動指定"},
		"dispatch.source.route":      {"路由规则", "Routing rule", "ルーティングルール"},
		"dispatch.source.config":     {"默认配置", "Configured default", "既定の設定"},
		"dispatch.source.default":    {"默认值", "Default", "既定値"},
		"dispatch.source.person":     {"作者设置", "Author settings", "作成者設定"},
		"dispatch.source.owner":      {"所有者设置", "Owner settings", "所有者設定"},
		"dispatch.source.repo":       {"仓库设置", "Repository settings", "リポジトリ設定"},
	})
}
