package tray

func init() {
	for key, labels := range map[string][3]string{
		"setupReopen":          {"重新打开引导", "Reopen guide", "ガイドを再表示"},
		"setupHide":            {"稍后设置", "Set up later", "後で設定"},
		"setupIntro":           {"完成下面三步即可开始审查，也可以稍后再设置。", "Finish these three steps to start reviewing, or set them up later.", "次の3項目を完了するとレビューを開始できます。後で設定することもできます。"},
		"setupCollapsed":       {"初始配置 · 已完成 %d/%d", "Initial setup · %d/%d done", "初期設定 · %d/%d 完了"},
		"offlineHint":          {"无法连接本地服务。启动或重启 Margo 服务后即可继续。", "The local service is not reachable. Start or restart the Margo service to continue.", "ローカルサービスに接続できません。Margo サービスを起動または再起動すると続行できます。"},
		"inboxEmptyHint":       {"待处理事项已全部处理完，可以在全部 PR 中查看已有记录。", "Everything pending is handled. Open All PRs to browse existing pull requests.", "対応待ちの項目はすべて処理済みです。すべての PR で既存の項目を確認できます。"},
		"accessBlockedHint":    {"仓库访问受阻。打开对应仓库检查拉取和发布权限。", "Repository access is blocked. Open this repository to check fetch and publish permissions.", "リポジトリへのアクセスが遮断されています。該当リポジトリを開いて取得と公開の権限を確認してください。"},
		"openRepoAction":       {"打开仓库", "Open repository", "リポジトリを開く"},
		"setupSaveFailed":      {"无法保存本地进度，请检查 tray.json 后重试", "Could not save progress. Check tray.json and retry.", "進行状況を保存できません。tray.json を確認して再試行してください。"},
		"setupReadFailed":      {"无法确认当前配置", "Unable to verify settings", "現在の設定を確認できません"},
		"setupSkip":            {"跳过", "Skip", "スキップ"},
		"setupResume":          {"继续", "Resume", "再開"},
		"setupSkipped":         {"已跳过", "Skipped", "スキップ済み"},
		"setupModelTitle":      {"1  默认模型", "1  Default model", "1  既定モデル"},
		"setupScopeTitle":      {"2  审查范围", "2  Review scope", "2  レビュー範囲"},
		"setupPublishTitle":    {"3  发布方式", "3  Publishing", "3  公開方法"},
		"setupPickScope":       {"可以只手动提交 PR，不监控仓库。", "Review PRs manually or watch repositories.", "リポジトリを監視せず、手動でレビューできます。"},
		"setupManual":          {"仅手动", "Manual only", "手動のみ"},
		"setupPicker":          {"选择仓库", "Repositories", "リポジトリを選択"},
		"setupDraftDefault":    {"仅生成本地草稿", "Local drafts only", "ローカル下書きのみ"},
		"setupKeepLocal":       {"保留草稿", "Keep local", "下書きを維持"},
		"setupPosting":         {"账号与发布", "Account & posting", "アカウントと公開"},
		"setupPostingOn":       {"自动发布已开启", "Auto-post is on", "自動公開は有効です"},
		"setupIdentityPending": {"账号待确认", "Account not verified", "アカウント未確認"},
		"setupIdentityFailed":  {"请检查账号", "Check your account", "アカウントを確認してください"},
		"setupAccessIssue":     {"检查权限和扫描状态", "Check access and scan status", "権限とスキャン状況を確認"},
		"setupProbeFailed":     {"探测失败", "Probe failed", "接続テスト失敗"},
		"setupProbePending":    {"尚未验证", "Not verified", "未検証"},
		"setupPoolCount":       {" · 已验证 %d/%d", " · Verified %d/%d", " · 検証済み %d/%d"},
	} {
		for i, lang := range []string{"zh", "en", "ja"} {
			stringTable[lang][key] = labels[i]
		}
	}
}
