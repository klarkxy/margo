package tray

import (
	"time"

	"github.com/ELY-Open-Source/CrychicUI/layout"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
)

type breakerView struct {
	open, models bool
	details      []policy.BreakerDetail
}

func (a *App) breakerDialog() {
	b := &a.breakerView
	open := bindSignal(a, &b.open)
	closeView := func() { b.open = false; a.bump() }
	ui.Watch(open.Get, func(v, prev bool) {
		if !v && prev && b.open {
			closeView()
		}
	})
	size := ui.Current().Size()
	ui.Dialog(open, func(panel ui.Element) {
		panel.Style(s.MaxWidth(640), s.Width(func() s.Length { return s.Px(min(620, size.Get().Width-60)) }))
		ui.Column().Style(fillW, s.Gap(sp3)).Children(func() {
			title := "breaker.title"
			if b.models {
				title = "dispatch.models"
			}
			ui.Text(a.T(title)).Style(s.FontSize(fsTitle), s.FontWeight(s.Bold))
			layout.ScrollArea(func() {
				ui.Column().Style(fillW, s.Gap(sp3), s.Padding(0, sp2, sp1, 0)).Children(func() {
					if b.models {
						ui.Dynamic(a.modelStatusRows)
						return
					}
					if len(b.details) == 0 {
						muted(a.T("breaker.missing")).Style(fillW)
					}
					for _, d := range b.details {
						ui.Column().Style(fillW, s.Gap(sp1)).Children(func() {
							ui.Text(d.Model).Style(fillW, s.FontWeight(s.Bold)).Tooltip(d.Model)
							reason := "breaker." + d.Reason
							if _, ok := catalog[reason]; !ok {
								reason = "breaker.unknown"
							}
							label := a.T(reason)
							if d.Drops > 0 {
								label = a.Tf("breaker.drops", d.Drops)
							}
							if d.Idle > 0 {
								label = a.Tf("breaker.idle", label, fmtDuration(d.Idle))
							}
							if d.HTTPStatus > 0 {
								label = a.Tf("breaker.http", label, d.HTTPStatus)
							}
							ui.Text(label).Style(fillW, s.TextColor(colDangerInk))
							if !d.At.IsZero() {
								muted(a.Tf("breaker.times", breakerTime(d.At), breakerTime(d.Until))).Style(fillW)
							}
							if key, err := state.ParsePRKey(d.PR); err == nil {
								ghostButton(a.Tf("breaker.pr", d.PR), func() { closeView(); a.openPR(key.FullName(), key.Number) })
							}
						})
					}
				})
			}).Style(fillW, s.MaxHeight(func() s.Length { return s.Px(max(130, min(440, size.Get().Height-210))) }))
			ui.Row().Style(fillW, s.Gap(sp2), s.Justify(s.End)).Children(func() {
				ghostButton(a.T("failure.models"), func() { closeView(); a.jumpSettings("models") })
				primaryButton(a.T("common.close"), closeView)
			})
		})
	})
}

func breakerTime(t time.Time) string { return t.Local().Format("01-02 15:04:05") }

func init() {
	register(map[string]msg{
		"breaker.drops":                   {"连续 %d 次流式响应为空或中断", "%d consecutive empty or interrupted streams", "連続 %d 回の空応答または中断"},
		"breaker.idle":                    {"%s · 已有 %s 未收到数据", "%s · No data for %s", "%s · %s データ受信なし"},
		"breaker.title":                   {"自动审查暂停原因", "Why automatic reviews paused", "自動レビューの停止理由"},
		"breaker.view":                    {"查看原因", "View cause", "原因を表示"},
		"breaker.missing":                 {"服务未提供失败详情，请检查服务版本或查看执行历史。", "No failure details available. Check the service version or run history.", "詳細がありません。サービスのバージョンまたは実行履歴を確認してください。"},
		"breaker.times":                   {"触发于 %s    最早重试 %s", "Triggered %s    Earliest retry %s", "発生 %s    再試行可能 %s"},
		"breaker.pr":                      {"查看 %s 时间线", "View %s timeline", "%s の履歴を表示"},
		"breaker.http":                    {"%s · HTTP %d", "%s · HTTP %d", "%s · HTTP %d"},
		"breaker.auth":                    {"模型服务拒绝认证，请检查凭据", "Authentication failed. Check credentials.", "認証失敗。認証情報を確認してください"},
		"breaker.rate_limit":              {"模型服务限制了请求频率", "Provider rate limit reached", "リクエスト頻度の制限"},
		"breaker.provider_quota":          {"模型服务额度已用尽", "Provider quota exhausted", "プロバイダーの利用枠を超過"},
		"breaker.provider_transient":      {"模型服务多次请求失败", "Repeated model request failures", "モデルへのリクエストが連続して失敗"},
		"breaker.provider_stream_breaker": {"流式响应多次为空或中断", "Repeated empty or interrupted streams", "応答が連続して空または中断"},
		"breaker.stream_closed":           {"流式响应提前中断", "Stream ended prematurely", "応答が途中で終了"},
		"breaker.stream_idle":             {"等待流式响应超时", "Stream idle timeout", "ストリームの応答待ちがタイムアウト"},
		"breaker.transport":               {"连接模型服务失败", "Provider connection failed", "モデルサービスへの接続に失敗"},
		"breaker.unknown":                 {"模型服务暂不可用", "Model temporarily unavailable", "モデルを一時的に利用できません"},
	})
}
