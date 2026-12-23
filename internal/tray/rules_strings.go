package tray

func init() {
	for key, labels := range map[string][3]string{
		"reason_rule_review":       {"已命中审查规则。", "Matched a review rule.", "レビュールールに一致しました。"},
		"reason_rule_skip":         {"命中跳过规则，不会自动审查。", "Matched a skip rule, so it will not be reviewed automatically.", "スキップルールに一致したため、自動レビューしません。"},
		"reason_no_rule_matched":   {"没有规则命中，不会自动审查。", "No rule matched, so it will not be reviewed automatically.", "一致するルールがないため、自動レビューしません。"},
		"prMatchedRule":            {"命中 #%d %s", "Matched #%d %s", "#%d %s に一致"},
		"prMatchedRuleUnnamed":     {"命中 #%d", "Matched #%d", "#%d に一致"},
		"prMatchedRuleSkip":        {"命中 #%d %s（跳过）", "Matched #%d %s (skip)", "#%d %s に一致（スキップ）"},
		"prMatchedRuleSkipUnnamed": {"命中 #%d（跳过）", "Matched #%d (skip)", "#%d に一致（スキップ）"},
		"prNoRuleMatched":          {"没有规则命中", "No rule matched", "一致するルールなし"},
		"prCreateRuleFrom":         {"从此 PR 新建规则", "Create rule from this PR", "この PR からルールを作成"},

		"ruleActionLabel":        {"动作", "Action", "アクション"},
		"ruleActionReview":       {"审查", "Review", "レビュー"},
		"ruleActionSkip":         {"跳过", "Skip", "スキップ"},
		"ruleActionModelOnly":    {"仅覆盖模型", "Model only", "モデルのみ"},
		"ruleWhoLabel":           {"谁的 PR", "Whose PR", "対象 PR"},
		"ruleWhoMe":              {"我创建的", "Created by me", "自分が作成"},
		"ruleWhoRequested":       {"请我审查的", "Review requested", "レビュー依頼あり"},
		"ruleAutoPostLabel":      {"自动发布", "Auto-post", "自動投稿"},
		"ruleAutoPostFollow":     {"跟随仓库 / 全局", "Follow repo / global", "リポジトリ / 全体に従う"},
		"ruleAutoPostOn":         {"自动发布", "Auto-post", "自動投稿"},
		"ruleAutoPostOff":        {"仅本地草稿", "Local draft", "ローカル下書き"},
		"ruleModelOptions":       {"模型与强度选项", "Model & intensity options", "モデル・強度オプション"},
		"ruleHitsOpenPRs":        {"命中 %d 个开放 PR", "Hits %d open PRs", "オープン PR %d 件に一致"},
		"ruleUnmatchedOpenPRs":   {"%d 个开放 PR 没有命中任何规则（将跳过）", "%d open PRs match no rule (will be skipped)", "オープン PR %d 件はどのルールにも一致しません（スキップ）"},
		"rulesSectionTitleNew":   {"审查规则", "Review rules", "レビュールール"},
		"rulesSectionHintNew":    {"从上往下匹配，第一条设置了动作的命中规则决定审不审；没有命中则跳过。仅设置模型的规则不影响审不审。", "Matched top to bottom. The first matching rule with an action decides review vs skip; unmatched PRs are skipped. Model-only rules do not decide action.", "上から順に照合し、アクションを持つ最初の一致ルールがレビューするかスキップするかを決めます。一致しない PR はスキップされます。モデルのみのルールは判定に影響しません。"},
		"rulesEmptyNew":          {"暂无审查规则，所有 PR 都将跳过。点击“新建规则”开始配置。", "No review rules yet; all PRs will be skipped. Click New rule to add one.", "レビュールールがありません。すべての PR がスキップされます。ルールを追加してください。"},
		"ruleAddToggleNew":       {"新建规则", "New rule", "ルールを追加"},
		"ruleCreateBtnNew":       {"添加规则", "Add rule", "ルールを保存"},
		"ruleNoActionOrOverride": {"请选择动作（审查 / 跳过）或至少一项模型覆盖。", "Choose an action (review / skip) or at least one model override.", "アクション（レビュー / スキップ）またはモデル上書きを 1 つ以上選択してください。"},
		"ruleAuthorsChipsHint":   {"作者角色（可多选）", "Author roles (multi-select)", "作成者ロール（複数選択可）"},
		"ruleDecisionCol":        {"规则判定", "Rule decision", "ルール判定"},
		"ruleAutoPostCol":        {"自动发布", "Auto-post", "自動投稿"},
		"ruleChipAllRepos":       {"全部仓库", "All repos", "全リポジトリ"},
		"ruleChipAllAuthors":     {"全部作者", "All authors", "全作成者"},
		"ruleAutoPostOnList":     {"规则启用自动发布", "Rules enabling auto-post", "自動投稿を有効にするルール"},
		"ruleAutoPostOffList":    {"规则关闭自动发布", "Rules disabling auto-post", "自動投稿を無効にするルール"},
		"ruleActiveSummary":      {"当前审查规则", "Active review rules", "有効なレビュールール"},

		"ruleAutoDiscoveryTitle":      {"自动发现账号", "Auto-discovery accounts", "自動検出アカウント"},
		"ruleAutoDiscoverySummary":    {"已配置 %d 个自动发现账号", "%d auto-discovery accounts", "自動検出アカウント %d 件"},
		"ruleAutoDiscoveryEmpty":      {"未配置自动发现账号（可展开添加，或直接手动添加仓库）", "No auto-discovery accounts (expand to add, or add repositories manually)", "自動検出アカウント未設定（展開して追加するか、リポジトリを手動追加）"},
		"repoPostAddPrompt":           {"%s 有 %d 个开放 PR，现有规则会审其中 %d 个。", "%s has %d open PRs; current rules will review %d of them.", "%s にはオープン PR が %d 件あり、現在のルールでは %d 件をレビューします。"},
		"repoPostAddPromptPending":    {"已添加 %s 到轮询来源。现有规则决定哪些 PR 会被自动审查。", "Added %s to polling sources. Current rules decide which PRs are reviewed automatically.", "%s をポーリング対象に追加しました。自動レビューの対象は現在のルールで決まります。"},
		"repoPostAddQuickRule":        {"新建规则：审查此仓库全部 PR", "New rule: review all PRs in this repo", "新規ルール：このリポジトリの全 PR をレビュー"},
		"repoPostAddDismiss":          {"关闭", "Dismiss", "閉じる"},
		"repoRuleCoverage":            {"命中 %d 条审查规则", "Matches %d review rules", "%d 件のレビュールールに一致"},
		"repoRuleCoverageNone":        {"尚无审查规则命中此仓库", "No review rule matches this repo yet", "このリポジトリに一致するレビュールールはまだありません"},
		"repoOwnerDiscoveredMode":     {"自动发现轮询", "Auto-discovered", "自動検出でポーリング"},
		"overviewDependsOnRules":      {"按规则决定（自动发布 / 仅草稿）", "Depends on rules (auto-post / draft)", "ルールによる（自動投稿 / 下書き）"},
		"previewIdentity":             {"取决于当前 GitHub 账号", "Depends on active GitHub account", "使用する GitHub アカウントによる"},
		"previewRequested":            {"取决于 PR 是否请求了你审查", "Depends on review request status", "レビュー依頼の有無による"},
		"noticeLegacyInheritExcluded": {"仓库 %s 原为继承模式且账号不在自动发现名单中，已迁移为“不轮询”。", "Repository %s used legacy inherit mode outside watch.owners and was migrated to Do not poll.", "リポジトリ %s は自動検出対象外の継承モードだったため、ポーリングしない設定に移行しました。"},
	} {
		for i, lang := range []string{"zh", "en", "ja"} {
			stringTable[lang][key] = labels[i]
		}
	}
}
