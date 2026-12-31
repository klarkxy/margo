package tray

func init() {
	register(map[string]msg{
		"overview.excluded":     {"排除 %d 个仓库", "%d excluded", "除外 %d 件"},
		"overview.forks":        {"含 Fork", "Including forks", "フォークを含む"},
		"overview.disconnected": {"尚未连接账号", "No account connected", "アカウント未接続"},
		"overview.advanced":     {"调查上限 %d 轮  ·  Worker 并发 %d", "%d survey turns  ·  %d workers", "調査上限 %d ターン  ·  ワーカー %d"},
		"overview.repoName":     {"选择或输入 owner/repo", "Select or enter owner/repo", "owner/repo を選択または入力"},
		"overview.noReview":     {"没有规则会启动自动审查", "No rule starts an automatic review", "自動レビューを開始するルールがありません"},
		"set.overview":          {"概览", "Overview", "概要"},
		"overview.plan":         {"请帮我设置自动审查，先逐项确认仓库、审查方式和发布权限。", "Help me set up automatic reviews. First ask which repositories, how to review and when to post.", "自動レビューを設定したいです。まず対象、レビュー方法、公開権限を順に確認してください。"},

		"overview.watch": {"监控范围", "Watch scope", "監視範囲"},

		"overview.included": {"指定 %d 个仓库", "%d explicitly watched", "個別指定 %d 件"},
		"overview.noWatch":  {"未指定账号或仓库", "No owners or repositories selected", "対象が未指定です"},
		"overview.which":    {"哪些 PR", "Which PRs", "対象 PR"},

		"overview.ruleCount":   {"按顺序匹配 %d 条规则，%d 个作者有单独设置", "%d rules in order, %d author overrides", "ルール %d 件、作成者別の設定 %d 件"},
		"overview.mine":        {"只审查我创建的 PR", "Only PRs I create", "自分の PR のみ"},
		"overview.all":         {"审查所有符合条件的 PR", "All eligible PRs", "対象となる全 PR"},
		"overview.modelOrPool": {"模型或模型池", "Model or pool", "モデルまたはプール"},
		"overview.model":       {"默认模型", "Default model", "既定モデル"},
		"overview.noModel":     {"尚未选择模型", "No model selected", "モデル未選択"},

		"overview.review": {"默认审查", "Default review", "既定のレビュー"},

		"overview.when":  {"何时开始", "When to start", "開始条件"},
		"overview.delay": {"推送后等 %s，最多同时审查 %d 条", "Wait %s after push, up to %d reviews at once", "プッシュ後 %s 待機、同時に最大 %d 件"},
		"overview.ci":    {"等待 CI", "Wait for CI", "CI 待ち"},

		"overview.post": {"发布方式", "Publishing", "公開方法"},
		"overview.auto": {"默认自动发布", "Auto-publish by default", "既定で自動公開"},
		"overview.some": {"默认留草稿，部分范围允许自动发布", "Drafts by default, with auto-publish overrides", "原則下書き、一部は自動公開"},

		"overview.limits": {"自动审查额度", "Review limits", "自動レビュー上限"},
		"overview.quota":  {"每小时 %d 次，24 小时内 %d 次", "%d per hour, %d per 24 hours", "1 時間に %d 件、24 時間に %d 件"},
		"overview.budget": {"每日 %s Token", "%s tokens daily", "1 日 %s トークン"},

		"overview.try": {"用 PR 试算", "Try a PR", "PR で試算"},
	})
}
