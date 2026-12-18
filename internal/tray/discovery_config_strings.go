package tray

func init() {
	for key, labels := range map[string][3]string{
		"pickerInput":         {"从清单选择，或粘贴 GitHub 仓库 / PR 链接", "Choose from discovery or paste a GitHub repository or PR link", "一覧から選択、または GitHub のリポジトリ・PR リンクを貼り付け"},
		"pickerInvalid":       {"请输入 owner/repo 或有效的 GitHub 仓库、PR 链接。", "Enter owner/repo or a valid GitHub repository or PR link.", "owner/repo または有効な GitHub リポジトリ・PR リンクを入力してください。"},
		"pickerLimit":         {"显示前 %d 个匹配项，输入名称可缩小范围。", "Showing the first %d matches. Type to narrow the list.", "先頭 %d 件を表示中。名前を入力して絞り込めます。"},
		"pickerBlockers":      {"定位阻塞项", "Show blockers", "問題箇所へ"},
		"pickerLocate":        {"查看仓库", "View repository", "リポジトリを表示"},
		"pickerManual":        {"仍可手动输入仓库。", "You can still enter a repository manually.", "手入力もできます。"},
		"pickerIntersection":  {"自动初筛：生效仓库 ∩ %s ∩ 作者角色（%s）", "Automatic screening: in-scope repositories ∩ %s ∩ author roles (%s)", "自動選別：対象リポジトリ ∩ %s ∩ 作成者の役割（%s）"},
		"pickerDefaultFilter": {"即使选了全部 PR，默认角色也不含普通贡献者（CONTRIBUTOR）。", "Even with all PRs selected, the default roles exclude ordinary contributors (CONTRIBUTOR).", "すべての PR を選んでも、既定の役割には一般の貢献者（CONTRIBUTOR）が含まれません。"},
		"pickerRoleUnknown":   {"存在未知角色，请在发现范围中检查：%s", "Unknown roles. Check discovery scope: %s", "不明な役割があります。検出範囲を確認してください：%s"},
		"pickerRoleDefault":   {"默认", "Default", "既定"},
		"pickerEditScope":     {"查看筛选条件", "View filters", "条件を確認"},
		"pickerRepoOnly":      {"只添加这个仓库，不会添加整个账号。", "Adds only this repository, not the whole owner.", "このリポジトリのみ追加します。所有者全体は追加しません。"},
		"pickerReadFailed":    {"清单读取失败，扫描结果未知。", "Inventory read failed. Scan results are unknown.", "一覧の取得に失敗しました。スキャン結果は不明です。"},

		"repoUnconfirmed":          {"未确认", "Unconfirmed", "未確認"},
		"repoObserved":             {"已观测 %d 个 PR", "Observed PRs: %d", "観測済み PR: %d"},
		"repoPreview":              {"暂存设置预览", "Staged settings preview", "未適用の設定プレビュー"},
		"repoOwnerDuplicates":      {"将忽略重复账号：%s", "Duplicate accounts ignored: %s", "重複アカウントを除外します: %s"},
		"repoConfirmOwners":        {"确认修复账号列表", "Confirm corrected accounts", "アカウントの修正を確認"},
		"repoConfirmRoles":         {"确认修复角色", "Confirm corrected roles", "役割の修正を確認"},
		"repoRolesDefault":         {"使用默认角色", "Use default roles", "既定の役割を使用"},
		"repoRolesCustom":          {"自定义", "Custom roles", "カスタム"},
		"repoRolesEmpty":           {"没有作者角色会通过自动初筛", "No author role will pass automatic screening", "自動選別を通過する役割はありません"},
		"repoNameInvalid":          {"仓库名格式应为 owner/repo。", "Expected owner/repo.", "owner/repo の形式で入力してください。"},
		"repoRename":               {"修正仓库名", "Correct repository name", "リポジトリ名を修正"},
		"repoRenameHint":           {"请填写 owner/repo，保留模型、强度和监控方式。", "Enter owner/repo to keep the model, effort and watch mode.", "owner/repo を入力してください。モデル、強度、監視設定は維持されます。"},
		"repoRenameTaken":          {"此仓库已有配置，请换一个名称。", "This repository already has settings. Choose another name.", "設定済みのリポジトリです。別の名前を入力してください。"},
		"repoInvalidRole":          {"无法识别角色 %q，请先点击下方对应角色移除它。", "Unknown role %q. Select it below to remove it first.", "不明な役割 %q を下で選択し、先に削除してください。"},
		"repoDuplicate":            {"%s 配置冲突 %v，已暂停自动审查。逐项选择保留值。", "%s has conflicting entries %v. Automatic review paused. Select each field.", "%s の設定が重複 %v。自動レビューを停止中。項目ごとに選択してください。"},
		"repoResolve":              {"暂存所选值", "Stage selected values", "選択内容を仮保存"},
		"repoActiveRevision":       {"当前生效版本：%s", "Active revision: %s", "適用中の版: %s"},
		"repoRemovalOutside":       {"移除后恢复继承：账号未配置，不会自动纳入。", "Removing restores inheritance. This account is not configured.", "削除後は継承します。アカウントが未設定です。"},
		"repoRemovalInherit":       {"移除后恢复账号规则，是否纳入须由服务确认发现结果。", "Removing restores account rules. Discovery must be confirmed by the service.", "削除後はアカウント規則を継承します。検出結果はサービスの確認が必要です。"},
		"noticeLegacyPathOnlyRepo": {"%s 只按本地路径 %s 配置，已不再生效，其中的模型和力度设置也不会应用。请用 owner/repo 重新添加。", "%s was identified only by the local path %s and no longer applies; its model and effort settings are ignored. Add the repository again as owner/repo.", "%s はローカルパス %s のみで設定されているため無効になり、モデルと推論量の設定も適用されません。owner/repo で追加し直してください。"},
		"noticeRoutePathPattern":   {"路由规则 %s 中的 %s 是本地路径，只对命令行本地审查生效，不会匹配 PR 审查。", "Route pattern %s (%s) is a local path. It applies only to local CLI reviews, not PR reviews.", "ルート %s のパターン %s はローカルパスのため、CLI のローカルレビューにのみ適用され、PR レビューには一致しません。"},
		"noticeInvalidRepoPattern": {"路由规则 %s 中的 %s 不是有效的仓库模式。请改为 owner/repo 或 owner/*。", "Route pattern %s (%s) is not a valid repository pattern. Use owner/repo or owner/*.", "ルート %s のパターン %s は有効なリポジトリパターンではありません。owner/repo または owner/* を指定してください。"},
		"legacyNoticesFold":        {"%d 条旧本地路径提示", "%d legacy local-path notices", "旧ローカルパスの通知 %d 件"},
		"noticeRepairAdd":          {"用 owner/repo 重新添加", "Add again as owner/repo", "owner/repo で追加し直す"},
		"noticeRepairRoutes":       {"编辑路由规则", "Edit routing rules", "ルート設定を編集"},

		"discoveryColRepo":        {"仓库", "Repository", "リポジトリ"},
		"discoveryColSource":      {"来源", "Source", "取得元"},
		"discoveryColScan":        {"扫描", "Scan", "スキャン"},
		"discoveryColOpen":        {"开放 PR", "Open PRs", "オープン PR"},
		"discoveryScanSuccess":    {"本轮成功", "Scanned", "今回成功"},
		"discoveryScanOutOfScope": {"范围外", "Out of scope", "範囲外"},
		"discoveryPreviewRows":    {"预览行 %d（尚未同步到服务）", "%d preview rows (not yet saved to the service)", "プレビュー行 %d 件（まだサービスに同期されていません）"},
		"discoveryPreviewTag":     {"预览", "Preview", "プレビュー"},
		"discoveryExpand":         {"展开", "Expand", "展開"},
	} {
		for i, lang := range []string{"zh", "en", "ja"} {
			stringTable[lang][key] = labels[i]
		}
	}
}
