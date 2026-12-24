package tray

func init() {
	for key, labels := range map[string][3]string{
		"ghAuthWaitToImport":     {"请先完成或取消浏览器登录，再导入或刷新账号。", "Finish or cancel browser sign-in to import or refresh accounts.", "アカウントのインポートや更新は、ブラウザでのログインを完了またはキャンセルしてから行えます。"},
		"inventoryPendingMode":   {"待应用的监控方式", "Watch mode changes to apply", "適用待ちの監視方法"},
		"inventoryStatus":        {"状态", "Status", "状態"},
		"inventoryLastCoverage":  {"最近完整扫描：%s", "Last full scan: %s", "前回の完全スキャン：%s"},
		"inventoryNotInSnapshot": {"清单中暂无记录", "Not in inventory", "一覧に未掲載"},
		"overviewSkipped":        {"Fork %d · 已归档 %d", "Forks %d · Archived %d", "フォーク %d · アーカイブ済み %d"},
		"overviewInactive":       {"仅配置去向", "Configured destination only", "設定上の送信先のみ"},
		"overviewRoles":          {"已选 %d 种作者角色", "%d selected author roles", "選択した作成者の役割 %d 件"},
		"overviewTeam":           {"仓库团队成员", "Repository team members", "リポジトリのチームメンバー"},
		"overviewMode":           {"监控方式", "Watch mode", "監視方法"},
		"overviewScope":          {"全局 PR 初筛", "Global PR screening", "全体の PR 選別"},
		"overviewDestination":    {"自动审查结果", "Auto-review results", "自動レビュー結果"},
		"overviewLocal":          {"仅存本地草稿", "Local draft only", "ローカル下書きのみ"},
		"overviewGitHub":         {"尝试发布到 GitHub", "Try posting to GitHub", "GitHub への投稿を試行"},
		"repoPostGlobal":         {"使用全局设置（%s）", "Use global setting (%s)", "全体設定を使用（%s）"},
		"repoPostGitHub":         {"自动发布到 GitHub", "Auto-post to GitHub", "GitHub に自動投稿"},
		"repoPostUnknown":        {"自动发布已开启，尚未确认提交权限", "Auto-post is on. Posting permission is unconfirmed.", "自動投稿はオンです。投稿権限は未確認です。"},
		"repoPostRetained":       {"未监控时仍保留发布偏好", "Posting preference retained while unwatched", "監視対象外でも投稿設定は保持されます"},
		"repoPostAccount":        {"检查 GitHub 账号", "Check GitHub account", "GitHub アカウントを確認"},
		"repoPostConditions":     {"手动审查和不完整的结果仅存本地草稿。自动审查满足发布条件时才会尝试提交。", "Manual reviews and incomplete results stay as local drafts. Only eligible automatic reviews can post.", "手動レビューと未完了の結果はローカル下書きに保存します。条件を満たす自動レビューのみ投稿を試みます。"},
		"overviewDiagnostics":    {"扫描与权限", "Scan and permissions", "スキャンと権限"},
		"overviewReadDenied":     {"无法读取 PR，请检查审查账号的仓库权限", "Cannot read PRs. Check the review account’s repository access.", "PR を読み取れません。レビュー用アカウントの権限を確認してください。"},
		"overviewWriteDenied":    {"请检查仓库写入权限", "Check repository write access.", "リポジトリへの書き込み権限を確認してください。"},
		"overviewInvalidRole":    {"请检查作者角色", "Check author roles", "作成者の役割を確認してください"},
		"overviewUnknown":        {"监控状态待确认", "Watch status unconfirmed", "監視状況は未確認"},
	} {
		for i, lang := range []string{"zh", "en", "ja"} {
			stringTable[lang][key] = labels[i]
		}
	}
}
