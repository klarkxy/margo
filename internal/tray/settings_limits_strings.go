package tray

func init() {
	for language, text := range map[string]string{
		"zh": "自动发布：全局默认关闭；存在开启自动发布的规则配置。实际是否生效取决于规则顺序和 PR 匹配结果。",
		"en": "Auto-post: off globally; rules are configured to enable it. Effective behavior depends on rule order and the matching PR.",
		"ja": "自動投稿：全体の既定値はオフ。有効にするルールが設定されています。実際の適用はルールの順序と PR の一致結果によります。",
	} {
		stringTable[language]["cfgAutoPostConfiguredRules"] = text
	}

	for language, labels := range map[string][6]string{
		"zh": {"跟随默认", "自定义", "立即", "用量额度", "诊断", "行"},
		"ja": {"既定に従う", "カスタム", "すぐに実行", "利用枠", "診断", "行"},
		"en": {"Follow default", "Custom", "Immediately", "Usage limits", "Diagnostics", "lines"},
	} {
		for i, key := range [...]string{"limitFollowDefault", "limitCustomValue", "limitImmediately", "limitQuotaGroup", "limitDiagnostics", "limitLinesUnit"} {
			stringTable[language][key] = labels[i]
		}
	}
}
