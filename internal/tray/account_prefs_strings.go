package tray

func init() {
	for key, labels := range map[string][3]string{
		"cfgPublishSummaryTitle":     {"发布概览", "Publishing overview", "投稿の概要"},
		"cfgPublishIdentity":         {"当前发布身份：%s", "Publishing as %s", "現在の投稿アカウント：%s"},
		"cfgAutoPostGlobalOffRules":  {"自动发布：全局默认关闭；规则可单独开启。", "Auto-post: off by default; rules can enable it.", "自動投稿：全体の既定値はオフですが、ルールで有効にできます。"},
		"cfgAutoPostRepoOverridesOn": {"单仓开启：%s", "Enabled for repositories: %s", "個別にオンのリポジトリ：%s"},
		"cfgAutoPostRulePrecedence":  {"匹配规则可覆盖全局和单仓设置；实际发布还取决于 PR 状态和账号权限。", "Matching rules can override global and repository settings. Posting also depends on PR status and account permissions.", "一致するルールは全体・リポジトリ設定より優先されます。投稿は PR の状態とアカウント権限にも依存します。"},
		"cfgAutoPostScopeGlobal":     {"自动发布：全局默认开启。", "Auto-post: on by default for all repositories.", "自動投稿：全体の既定値はオンです。"},
		"cfgAutoPostScopeOptOut":     {"单仓关闭：%s", "Disabled for repositories: %s", "個別にオフのリポジトリ：%s"},
		"cfgAutoPostScopeRepoOn":     {"自动发布范围：全局关闭，仅以下仓库单独开启：%s", "Auto-post scope: off globally; enabled only for these repositories: %s", "自動投稿の範囲：全体ではオフ、次のリポジトリのみオン：%s"},
		"cfgAutoPostScopeOff":        {"自动发布范围：已关闭，所有审查草稿都需要你确认后发布。", "Auto-post scope: off; every review draft waits for your confirmation before posting.", "自動投稿の範囲：オフ。すべてのレビュー下書きは投稿前に確認が必要です。"},
		"cfgAuthLegacyHint":          {"当前服务不支持账号管理。升级或重启 margo serve 后可在此登录、导入或切换账号。", "This service does not support account management. Update or restart margo serve to sign in, import, or switch accounts here.", "このサービスはアカウント管理に対応していません。margo serve を更新または再起動すると、ここでログイン・取り込み・切り替えができます。"},
		"cfgLocalPrefTag":            {"本地即时偏好", "Local preference · immediate", "ローカル即時設定"},
		"cfgPendingConfigTag":        {"待应用配置", "Pending configuration", "適用待ちの設定"},
		"cfgPendingConfigHint":       {"待应用配置：保存并点击“应用更改”后生效。", "Pending configuration: takes effect after you save and apply changes.", "適用待ちの設定：保存して「変更を適用」すると反映されます。"},
		"unknownKeysSuggest":         {"%s（是否想写 %s？）", "%s (did you mean %s?)", "%s（%s の間違いですか？）"},
	} {
		for i, lang := range []string{"zh", "en", "ja"} {
			stringTable[lang][key] = labels[i]
		}
	}
}
