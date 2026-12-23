package tray

func init() {
	for key, labels := range map[string][3]string{
		"inviteHintPrivate":  {"私有仓库需先在 GitHub 邀请 @%s，再点「接受邀请」。", "Private repositories must invite @%s on GitHub first, then click Accept invitation.", "プライベートリポジトリは先に GitHub で @%s を招待してから「招待を承認」を押してください。"},
		"inviteHintPending":  {"已收到 %s 的仓库邀请，接受后将立即刷新权限。", "A pending repository invitation exists for %s. Accept it to refresh access immediately.", "%s のリポジトリ招待が届いています。承認すると権限をすぐ再確認します。"},
		"inviteCopyLogin":    {"复制 @%s", "Copy @%s", "@%s をコピー"},
		"inviteCopiedLogin":  {"已复制 @%s", "Copied @%s", "@%s をコピー済み"},
		"inviteOpenSettings": {"打开协作者设置", "Open collaborator settings", "コラボレーター設定を開く"},
		"inviteAccept":       {"接受邀请", "Accept invitation", "招待を承認"},
		"inviteAccepting":    {"正在接受…", "Accepting…", "承認中…"},
		"inviteAccepted":     {"已接受 %s 的邀请，正在刷新权限…", "Accepted invitation for %s; refreshing access…", "%s の招待を承認しました。権限を再確認しています…"},
		"inviteNotFound":     {"未找到 %s 的待接受邀请，请先在 GitHub 邀请 @%s。", "No pending invitation found for %s. Invite @%s on GitHub first.", "%s の保留中招待が見つかりません。先に GitHub で @%s を招待してください。"},
		"inviteNotFoundAnon": {"未找到 %s 的待接受邀请，请先在 GitHub 发送协作者邀请。", "No pending invitation found for %s. Send a collaborator invitation on GitHub first.", "%s の保留中招待が見つかりません。先に GitHub で招待を送ってください。"},
	} {
		for i, lang := range []string{"zh", "en", "ja"} {
			stringTable[lang][key] = labels[i]
		}
	}
}
