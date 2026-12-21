package tray

func init() {
	for key, labels := range map[string][3]string{
		"overviewSkipped":     {"Fork %d · 已归档 %d", "Forks %d · Archived %d", "フォーク %d · アーカイブ済み %d"},
		"overviewInactive":    {"仅配置去向", "Configured destination only", "設定上の送信先のみ"},
		"overviewRoles":       {"已选 %d 种作者角色", "%d selected author roles", "選択した作成者の役割 %d 件"},
		"overviewTeam":        {"仓库团队成员", "Repository team members", "リポジトリのチームメンバー"},
		"overviewMode":        {"监控方式", "Watch mode", "監視方法"},
		"overviewScope":       {"全局 PR 初筛", "Global PR screening", "全体の PR 選別"},
		"overviewDestination": {"自动审查结果", "Auto-review results", "自動レビュー結果"},
		"overviewLocal":       {"仅保存在本地", "Local only", "ローカルにのみ保存"},
		"overviewGitHub":      {"提交到 GitHub PR", "Post to the GitHub PR", "GitHub の PR に投稿"},
		"overviewDiagnostics": {"扫描与权限", "Scan and permissions", "スキャンと権限"},
		"overviewReadDenied":  {"无法读取 PR，请检查审查账号的仓库权限", "Cannot read PRs. Check the review account’s repository access.", "PR を読み取れません。レビュー用アカウントの権限を確認してください。"},
		"overviewWriteDenied": {"请检查仓库写入权限", "Check repository write access.", "リポジトリへの書き込み権限を確認してください。"},
		"overviewInvalidRole": {"请检查作者角色", "Check author roles", "作成者の役割を確認してください"},
		"overviewUnknown":     {"监控状态待确认", "Watch status unconfirmed", "監視状況は未確認"},
	} {
		for i, lang := range []string{"zh", "en", "ja"} {
			stringTable[lang][key] = labels[i]
		}
	}
}
