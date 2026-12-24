package tray

func init() {
	for key, labels := range map[string][3]string{
		"auditQueueSelectRun":     {"从当前列表选择一项查看详情。", "Select a row in this list to see its details.", "この一覧で行を選択すると詳細が表示されます。"},
		"auditOpenAcceptedPR":     {"查看已提交的 PR", "Open requested PR", "依頼した PR を開く"},
		"auditRetryOverridesHint": {"沿用上次提交的审查参数；未指定的值按当前设置解析。", "Reuse the previous request’s overrides. Unspecified values use current settings.", "前回の依頼の上書き指定を再利用します。未指定の値には現在の設定を使用します。"},
		"auditRetryCurrentHint":   {"按当前设置重新审查，不沿用上次请求的参数覆盖。", "Review again using current settings, without the previous request’s overrides.", "前回の依頼の上書き指定を引き継がず、現在の設定で再レビューします。"},
		"jobRetryOriginal":        {"沿用上次参数重试", "Retry with previous overrides", "前回の上書き指定で再試行"},
		"jobRetryShort":           {"沿用上次参数", "Previous overrides", "前回の指定"},
		"jobRerunShort":           {"使用当前设置", "Current settings", "現在の設定"},
	} {
		for i, lang := range []string{"zh", "en", "ja"} {
			stringTable[lang][key] = labels[i]
		}
	}
}
