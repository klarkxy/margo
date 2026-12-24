package tray

func init() {
	for key, labels := range map[string][3]string{
		"setupReopen":               {"重新打开引导", "Reopen guide", "ガイドを再表示"},
		"setupHide":                 {"稍后设置", "Set up later", "後で設定"},
		"setupIntro":                {"连接模型后，选择怎么审查 PR、结果留在哪里。第一次可以手动审查，把结果留在本地。", "Connect a model, then decide which PRs to review and where results go. For your first review, try one PR and keep the draft local.", "モデルを接続し、レビュー対象と結果の扱いを選びます。最初は PR を1件だけ手動でレビューし、下書きをローカルに残せます。"},
		"setupCollapsed":            {"初始配置 · 已完成 %d/%d", "Initial setup · %d/%d done", "初期設定 · %d/%d 完了"},
		"offlineHint":               {"无法连接本地服务。启动或重启 Margo 服务后即可继续。", "The local service is not reachable. Start or restart the Margo service to continue.", "ローカルサービスに接続できません。Margo サービスを起動または再起動すると続行できます。"},
		"inboxEmptyHint":            {"待处理事项已全部处理完，可以在全部 PR 中查看已有记录。", "Everything pending is handled. Open All PRs to browse existing pull requests.", "対応待ちの項目はすべて処理済みです。すべての PR で既存の項目を確認できます。"},
		"accessBlockedHint":         {"打开仓库的权限详情，查看当前 GitHub 账号能否读取 PR、发布审查。", "Open repository access details to see what the current GitHub account can read or publish.", "アクセス権限の詳細を開き、現在の GitHub アカウントで PR の読み取りとレビューの投稿ができるか確認してください。"},
		"openRepoAction":            {"查看仓库权限", "View repository access", "アクセス権限を確認"},
		"setupSaveFailed":           {"无法保存本地进度，请检查 tray.json 后重试", "Could not save progress. Check tray.json and retry.", "進行状況を保存できません。tray.json を確認して再試行してください。"},
		"setupConfigHint":           {"打开设置查看错误详情，修复后回到审查页继续。", "Open Settings to see what went wrong, then return to Reviews after fixing it.", "設定で問題の詳細を確認し、修正したらレビュー画面に戻ってください。"},
		"setupReadFailed":           {"无法确认当前配置", "Unable to verify settings", "現在の設定を確認できません"},
		"setupSkip":                 {"跳过", "Skip", "スキップ"},
		"setupResume":               {"继续", "Resume", "再開"},
		"setupSkipped":              {"已跳过", "Skipped", "スキップ済み"},
		"setupModelTitle":           {"1  连接模型", "1. Connect a model", "1. モデルを接続"},
		"setupScopeTitle":           {"2  选择审查范围", "2. Choose what to review", "2. レビュー対象を選択"},
		"setupPublishTitle":         {"3  确认账号与发布方式", "3. Check your GitHub account", "3. GitHub アカウントを確認"},
		"setupPickScope":            {"可以只手动提交 PR，不监控仓库。", "Review PRs manually or watch repositories.", "リポジトリを監視せず、手動でレビューできます。"},
		"setupManual":               {"仅手动", "Manual only", "手動のみ"},
		"setupPicker":               {"选择要监控的仓库", "Choose repositories to watch", "監視するリポジトリを選択"},
		"setupDraftDefault":         {"仅生成本地草稿", "Local drafts only", "ローカル下書きのみ"},
		"setupKeepLocal":            {"保留草稿", "Keep local", "下書きを維持"},
		"setupPosting":              {"检查 GitHub 账号", "Check GitHub account", "GitHub アカウントを確認"},
		"setupPostingOn":            {"自动发布已开启", "Auto-post is on", "自動公開は有効です"},
		"setupIdentityPending":      {"账号待确认", "Account not verified", "アカウント未確認"},
		"setupIdentityFailed":       {"请检查账号", "Check your account", "アカウントを確認してください"},
		"setupAccessIssue":          {"检查权限和扫描状态", "Check access and scan status", "権限とスキャン状況を確認"},
		"setupProbeFailed":          {"探测失败", "Probe failed", "接続テスト失敗"},
		"setupProbePending":         {"尚未验证", "Not verified", "未検証"},
		"draftSummaryOnly":          {"只发布审查总结，不发送单条意见。", "Publish the review summary only, with no individual findings.", "個別の指摘は送信せず、レビューの概要のみ投稿します。"},
		"previousSubmissionContent": {"查看上次提交的内容", "Show content from the previous submission", "前回の送信内容を表示"},
		"publicationOutcomeUnknown": {"发布结果未知", "Publication outcome unknown", "投稿結果は未確認"},
		"publishPreviewHint":        {"下方是将发布到 GitHub 的审查。确认目标 PR 和账号后再发布。", "Review what will be posted to GitHub. Confirm the target PR and account before publishing.", "次の内容が GitHub に投稿されます。対象の PR と投稿アカウントを確認してください。"},
		"publishReconcileHint":      {"只核对上一次是否已发布，不会再次发布。", "Check whether the last review was posted. This does not post it again.", "前回のレビューが投稿済みか確認します。再投稿はしません。"},
		"settingsReviewIntro":       {"这些是审查的默认设置。仓库或规则可以覆盖它们。", "These defaults apply unless a repository or matching rule overrides them.", "リポジトリ設定や一致したルールで上書きされない場合に使われます。"},
		"settingsPollingIntro":      {"选择同时处理多少任务，以及自动审查何时需要等待。", "Choose how much can run at once and when automatic reviews should wait.", "同時に実行できる件数と、自動レビューを待機させる条件を設定します。"},
		"setupPoolCount":            {" · 已验证 %d/%d", " · Verified %d/%d", " · 検証済み %d/%d"},
	} {
		for i, lang := range []string{"zh", "en", "ja"} {
			stringTable[lang][key] = labels[i]
		}
	}
}
