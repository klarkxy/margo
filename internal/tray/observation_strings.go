package tray

func init() {
	register(map[string]msg{
		"inbox.follow":     {"自动跟进 %d", "In progress %d", "自動処理 %d"},
		"inbox.view":       {"查看", "View", "表示"},
		"inbox.next":       {"%s 检查 %s", "%s check for %s", "%s に %s を確認"},
		"insight.model":    {"使用 %s 的最近 %d 次已完成审查均失败", "%s failed on its last %d completed reviews", "%s の直近 %d 件のレビューが失敗"},
		"insight.repeat":   {"%s 同一版本审查 %d 次，已报告 %s Token", "%s reviewed %d times on one revision, %s reported tokens", "%s の同一コミットを %d 回レビュー、報告済み %s トークン"},
		"insight.compare":  {"%s 用量较此前 %d 天日均值变化 %s", "Usage on %s vs. the prior %d-day average, %s", "%s の使用量は前 %d 日の平均比 %s"},
		"insight.timeout":  {"所选时段有 %d 次审查超时", "%d reviews timed out in this period", "この期間に %d 回タイムアウト"},
		"insight.share":    {"%s 占已报告用量的 %s", "%s used %s of reported tokens", "%s が報告済み使用量の %s を占めます"},
		"insight.details":  {"查看明细", "Breakdown", "内訳"},
		"insight.errors":   {"失败 %d 次，其中超时 %d 次。%d 次报告了用量，合计 %s Token。", "%d failures including %d timeouts. %d reported usage, totaling %s tokens.", "失敗 %d 件、うちタイムアウト %d 件。%d 件の報告合計は %s トークンです。"},
		"insight.revision": {"审查 %d 次，失败 %d 次，%d 次已上报，共 %s Token", "%d reviews, %d failed, %d with usage, %s tokens", "レビュー %d 件、失敗 %d 件、報告 %d 件、%s トークン"},
		"insight.masked":   {"第 %d 条规则已决定审查或跳过及自动发布，这里的模型、时限等其他设置仍可生效。", "Rule %d already decides review/skip and auto-post. Other overrides like model or timeout can still apply.", "ルール %d がレビュー可否と自動公開を決定済み。モデルや期限など他の設定は有効な場合があります。"},
	})
}
