package tray

func init() {
	for key, labels := range map[string][3]string{
		"inviteHintPrivate":       {"该仓库当前权限不足，请先在 GitHub 邀请 @%s，再点「接受邀请」。", "Access is currently insufficient. Invite @%s on GitHub first, then click Accept invitation.", "現在の権限が不足しています。先に GitHub で @%s を招待してから「招待を承認」を押してください。"},
		"inviteHintUnlisted":      {"如果这是私有仓库，请先在 GitHub 邀请 @%s，再点「接受邀请」。", "If this is a private repository, invite @%s on GitHub first, then click Accept invitation.", "プライベートリポジトリの場合は、先に GitHub で @%s を招待してから「招待を承認」を押してください。"},
		"inviteHintPending":       {"已收到 %s 的仓库邀请，接受后将立即刷新权限。", "A pending repository invitation exists for %s. Accept it to refresh access immediately.", "%s のリポジトリ招待が届いています。承認すると権限をすぐ再確認します。"},
		"inviteCopyLogin":         {"复制 @%s", "Copy @%s", "@%s をコピー"},
		"inviteCopiedLogin":       {"已复制 @%s", "Copied @%s", "@%s をコピー済み"},
		"inviteOpenSettings":      {"打开协作者设置", "Open collaborator settings", "コラボレーター設定を開く"},
		"inviteAccept":            {"接受邀请", "Accept invitation", "招待を承認"},
		"inviteAccepting":         {"正在接受…", "Accepting…", "承認中…"},
		"inviteAccepted":          {"已接受 %s 的邀请，正在刷新权限…", "Accepted invitation for %s; refreshing access…", "%s の招待を承認しました。権限を再確認しています…"},
		"inviteAcceptedNoRefresh": {"已接受 %s 的邀请，请稍后手动刷新权限。", "Accepted invitation for %s. Refresh access manually when ready.", "%s の招待を承認しました。必要に応じて権限を手動更新してください。"},
		"inviteNotFound":          {"未找到 %s 的待接受邀请，请先在 GitHub 邀请 @%s。", "No pending invitation found for %s. Invite @%s on GitHub first.", "%s の保留中招待が見つかりません。先に GitHub で @%s を招待してください。"},
		"inviteNotFoundAnon":      {"未找到 %s 的待接受邀请，请先在 GitHub 发送协作者邀请。", "No pending invitation found for %s. Send a collaborator invitation on GitHub first.", "%s の保留中招待が見つかりません。先に GitHub で招待を送ってください。"},
		"inviteLegacyService":     {"当前运行的服务版本不支持接受邀请，请重启更新后的服务。", "The running service does not support accepting invitations. Restart it with an updated build.", "実行中のサービスは招待承認に対応していません。更新版で再起動してください。"},
		"inviteRateLimited":       {"GitHub 限流中，请 %d 秒后重试。", "GitHub rate limit reached; retry in %ds.", "GitHub のレート制限中です。%d 秒後に再試行してください。"},
		"inviteTimeout":           {"请求超时，请点击刷新确认邀请是否已生效。", "Request timed out; refresh to verify whether the invitation took effect.", "タイムアウトしました。更新して招待が反映されたか確認してください。"},
	} {
		for i, lang := range []string{"zh", "en", "ja"} {
			stringTable[lang][key] = labels[i]
		}
	}
}
