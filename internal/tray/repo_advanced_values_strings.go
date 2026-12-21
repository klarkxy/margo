package tray

func init() {
	registerPoolsRoutesStrings("zh", map[string]string{
		"repoAdvNoModel":      "尚未配置模型",
		"repoAdvUnavailable":  "请检查配置",
		"repoAdvNoBudget":     "本仓库未单独设限",
		"repoAdvGlobalBudget": "全局配额 %s Token/天仍适用",
		"repoAdvNoLines":      "变更行数不限",
		"repoAdvLines":        "%d 行",
		"repoAdvInlineHint":   "只影响评论展示，低于阈值的发现折叠在摘要中",
		"repoAdvCount":        "单仓修改 %d 项",
	})
	registerPoolsRoutesStrings("en", map[string]string{
		"repoAdvNoModel":      "Model not configured",
		"repoAdvUnavailable":  "Check configuration",
		"repoAdvNoBudget":     "No separate repository limit",
		"repoAdvGlobalBudget": "Global quota of %s tokens/day still applies",
		"repoAdvNoLines":      "Unlimited lines",
		"repoAdvLines":        "%d lines",
		"repoAdvInlineHint":   "Display only. Lower severities are folded into the summary.",
		"repoAdvCount":        "Repo overrides: %d",
	})
	registerPoolsRoutesStrings("ja", map[string]string{
		"repoAdvNoModel":      "モデル未設定",
		"repoAdvUnavailable":  "設定を確認してください",
		"repoAdvNoBudget":     "このリポジトリ固有の上限なし",
		"repoAdvGlobalBudget": "全体の上限 %s トークン/日も適用",
		"repoAdvNoLines":      "変更行数の上限なし",
		"repoAdvLines":        "%d 行",
		"repoAdvInlineHint":   "コメント表示のみ。しきい値未満の指摘は概要に折りたたまれます。",
		"repoAdvCount":        "個別設定 %d 件",
	})
}
