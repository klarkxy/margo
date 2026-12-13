package tray

func init() {
	for key, labels := range map[string][3]string{
		"repoUnconfirmed":     {"未确认", "Unconfirmed", "未確認"},
		"repoObserved":        {"已观测 %d 个 PR", "Observed PRs: %d", "観測済み PR: %d"},
		"repoPreview":         {"暂存设置预览", "Staged settings preview", "未適用の設定プレビュー"},
		"repoOwnerDuplicates": {"将忽略重复账号：%s", "Duplicate accounts ignored: %s", "重複アカウントを除外します: %s"},
		"repoConfirmOwners":   {"确认修复账号列表", "Confirm corrected accounts", "アカウントの修正を確認"},
		"repoConfirmRoles":    {"确认修复角色", "Confirm corrected roles", "役割の修正を確認"},
		"repoRolesDefault":    {"使用默认角色", "Use default roles", "既定の役割を使用"},
		"repoRolesCustom":     {"自定义", "Custom roles", "カスタム"},
		"repoRolesEmpty":      {"没有作者角色会通过自动初筛", "No author role will pass automatic screening", "自動選別を通過する役割はありません"},
		"repoNameInvalid":     {"仓库名格式应为 owner/repo。", "Expected owner/repo.", "owner/repo の形式で入力してください。"},
		"repoRename":          {"修正仓库名", "Correct repository name", "リポジトリ名を修正"},
		"repoRenameHint":      {"请填写 owner/repo，保留原路径、模型、强度和监控方式。", "Enter owner/repo to keep the path, model, effort and watch mode.", "owner/repo を入力してください。パス、モデル、強度、監視設定は維持されます。"},
		"repoRenameTaken":     {"此仓库已有配置，请换一个名称。", "This repository already has settings. Choose another name.", "設定済みのリポジトリです。別の名前を入力してください。"},
		"repoInvalidRole":     {"无法识别角色 %q，请先点击下方对应角色移除它。", "Unknown role %q. Select it below to remove it first.", "不明な役割 %q を下で選択し、先に削除してください。"},
		"repoDuplicate":       {"%s 配置冲突 %v，已暂停自动审查。逐项选择保留值。", "%s has conflicting entries %v. Automatic review paused. Select each field.", "%s の設定が重複 %v。自動レビューを停止中。項目ごとに選択してください。"},
		"repoResolve":         {"暂存所选值", "Stage selected values", "選択内容を仮保存"},
		"repoActiveRevision":  {"当前生效版本：%s", "Active revision: %s", "適用中の版: %s"},
		"repoRemovalOutside":  {"移除后恢复继承：账号未配置，不会自动纳入。", "Removing restores inheritance. This account is not configured.", "削除後は継承します。アカウントが未設定です。"},
		"repoRemovalInherit":  {"移除后恢复账号规则，是否纳入须由服务确认发现结果。", "Removing restores account rules. Discovery must be confirmed by the service.", "削除後はアカウント規則を継承します。検出結果はサービスの確認が必要です。"},
	} {
		for i, lang := range []string{"zh", "en", "ja"} {
			stringTable[lang][key] = labels[i]
		}
	}
}
