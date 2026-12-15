package tray

func init() {
	for key, labels := range map[string][3]string{
		"ghAuthSectionTitle":     {"GitHub 账号", "GitHub Account", "GitHub アカウント"},
		"ghAuthIsolationHint":    {"专属登录保存在 Margo 独立凭据库中，不会修改或覆盖终端默认 gh 登录状态。", "Dedicated sign-ins are stored in Margo's credential store and never modify your terminal's default gh login.", "専用ログインは Margo 独自の認証情報ストアに保存され、端末のデフォルト gh ログインを変更しません。"},
		"ghAuthBadgeDedicated":   {"专属凭据", "Dedicated keyring", "専用認証情報"},
		"ghAuthBadgeDefault":     {"默认凭据", "Default credentials", "デフォルト認証情報"},
		"ghAuthBadgeGHFallback":  {"默认 gh 回退", "Default gh fallback", "デフォルト gh フォールバック"},
		"ghAuthBadgeEnv":         {"环境变量", "Environment variable", "環境変数"},
		"ghAuthBadgeMissing":     {"缺少凭据", "Credentials missing", "認証情報なし"},
		"ghAuthVerifiedAs":       {"已验证身份：@%s", "Verified as @%s", "確認済みアカウント: @%s"},
		"ghAuthBrowserSignIn":    {"浏览器登录专属账号", "Sign in with browser", "ブラウザで専用ログイン"},
		"ghAuthImportDefault":    {"从默认 gh 导入", "Import from default gh", "デフォルト gh から取り込む"},
		"ghAuthTokenSignIn":      {"粘贴 Token 登录", "Sign in with token", "トークンでログイン"},
		"ghAuthUseDefault":       {"切回默认凭据", "Use default credentials", "デフォルト認証情報に戻す"},
		"ghAuthCurrentBadge":     {"当前使用", "Active", "使用中"},
		"ghAuthSwitchUse":        {"切换使用", "Use", "切り替え"},
		"ghAuthRemoveAccount":    {"移除", "Remove", "削除"},
		"ghAuthSavedAccounts":    {"Margo 专属账号", "Margo dedicated accounts", "Margo 専用アカウント"},
		"ghAuthDefaultAccounts":  {"终端默认 gh 账号", "Terminal default gh accounts", "端末のデフォルト gh アカウント"},
		"ghAuthDefaultActiveTag": {"默认当前", "default active", "デフォルト有効"},
		"ghAuthImportAction":     {"导入 @%s", "Import @%s", "@%s を取り込む"},
		"ghAuthReimportAction":   {"更新导入 @%s", "Re-import @%s", "@%s を再取り込み"},
		"ghAuthNoDefaultFound":   {"未在终端默认 gh 中检测到已登录账号。", "No signed-in accounts found in terminal default gh.", "端末のデフォルト gh にログイン済みアカウントが見つかりません。"},
		"ghAuthDiscovering":      {"正在读取终端默认 gh 账号…", "Checking terminal default gh accounts…", "端末のデフォルト gh アカウントを確認中…"},
		"ghAuthTokenLabel":       {"GitHub Personal Access Token", "GitHub Personal Access Token", "GitHub Personal Access Token"},
		"ghAuthSaveAndUse":       {"保存并启用", "Save & use", "保存して使用"},
		"ghAuthDeviceWaiting":    {"正在等待浏览器完成 GitHub 授权…", "Waiting for GitHub authorization in your browser…", "ブラウザでの GitHub 認可を待機しています…"},
		"ghAuthDeviceCode":       {"一次性授权码：%s", "One-time code: %s", "ワンタイムコード: %s"},
		"ghAuthCopyCode":         {"复制授权码", "Copy code", "コードをコピー"},
		"ghAuthCopiedCode":       {"已复制", "Copied", "コピー済み"},
		"ghAuthOpenDeviceURL":    {"打开 GitHub 授权页面", "Open GitHub authorization", "GitHub 認可ページを開く"},
		"ghAuthApplyFirst":       {"请先应用或放弃未保存的设置更改，再切换 GitHub 账号。", "Apply or discard unsaved settings changes before switching GitHub accounts.", "GitHub アカウントを切り替える前に、未保存の設定変更を適用または破棄してください。"},
	} {
		for i, lang := range []string{"zh", "en", "ja"} {
			stringTable[lang][key] = labels[i]
		}
	}
}
