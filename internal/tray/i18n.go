package tray

import (
	"fmt"
	"slices"
)

// msg is one string in the three UI languages.
type msg struct{ zh, en, ja string }

var catalog = map[string]msg{}

func init() {
	register(map[string]msg{
		"alert.legacy":     {"后台服务使用旧版构建，建议更新并重启服务。", "Legacy service build. Update and restart the service.", "旧バージョンのサービスです。更新して再起動してください。"},
		"alert.unreported": {"后台服务没有报告构建版本。", "The service did not report a build version.", "サービスのビルド情報がありません。"},
		"alert.format":     {"数据格式版本不兼容，请使用配套版本。", "Incompatible data format. Use matching builds.", "データ形式が異なります。対応するバージョンを使用してください。"},
		"alert.oldDesktop": {"当前服务缺少工作台功能。请在任务结束后更新并重启服务。", "Some features need a newer service. Update and restart it after active reviews finish.", "一部の機能には新しいサービスが必要です。処理完了後に更新して再起動してください。"},
	})
}

func init() {
	register(map[string]msg{
		"usage.noTrend": {"服务未返回趋势数据", "Trend data unavailable", "推移データはありません"},
	})
}

// register adds strings to the catalog. Each page file registers its own
// strings from init; a duplicate key is a programming error.
func register(m map[string]msg) {
	for k, v := range m {
		if _, dup := catalog[k]; dup {
			panic("tray: duplicate string key " + k)
		}
		catalog[k] = v
	}
}

func tr(lang, key string) string {
	m, ok := catalog[key]
	if !ok {
		return key
	}
	switch lang {
	case "en":
		return m.en
	case "ja":
		return m.ja
	default:
		return m.zh
	}
}

func trf(lang, key string, args ...any) string { return fmt.Sprintf(tr(lang, key), args...) }

// T returns a string in the window's language. UI thread.
func (a *App) T(key string) string { return tr(a.Language(), key) }

// Tf formats a string in the window's language. UI thread.
func (a *App) Tf(key string, args ...any) string { return trf(a.Language(), key, args...) }

// catalogKeys lists every key, for tests.
func catalogKeys() []string {
	keys := make([]string, 0, len(catalog))
	for k := range catalog {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func init() {
	register(map[string]msg{
		// Navigation.
		"nav.prs":      {"PR 审查", "PR reviews", "PR レビュー"},
		"nav.repos":    {"仓库", "Repositories", "リポジトリ"},
		"nav.usage":    {"用量", "Usage", "使用量"},
		"nav.settings": {"设置", "Settings", "設定"},

		// Service state.
		"service.online":         {"运行中", "Running", "稼働中"},
		"service.paused":         {"已暂停发现", "Polling paused", "検出を一時停止中"},
		"service.details":        {"查看服务状态和额度", "View service status and limits", "サービスの状態と上限を表示"},
		"service.limits":         {"查看和调整额度", "View and adjust limits", "上限を確認・変更"},
		"service.pauseHint":      {"暂停只会停止发现新 PR。已排队和运行中的审查会继续。要停止服务，请使用托盘菜单。", "Pausing stops discovery. Queued and running reviews continue. Use the tray menu to stop the service.", "一時停止中も待機中・実行中のレビューは続きます。サービスの停止はトレイメニューから行えます。"},
		"service.offline":        {"未连接", "Disconnected", "未接続"},
		"service.starting":       {"正在启动服务", "Starting service", "サービスを起動中"},
		"service.startFailed":    {"服务启动失败", "Service failed to start", "サービスの起動に失敗"},
		"service.recovering":     {"服务正在恢复", "Service is recovering", "サービスを復旧中"},
		"service.recoveryFailed": {"服务恢复失败，请查看日志", "Service recovery failed; check the log", "サービスの復旧に失敗しました。ログを確認してください"},
		"service.degraded":       {"部分数据未能刷新", "Some data failed to refresh", "一部のデータを更新できませんでした"},
		"service.start":          {"启动服务", "Start service", "サービスを起動"},
		"service.pause":          {"暂停发现新 PR", "Pause polling", "検出を一時停止"},
		"service.resume":         {"恢复发现新 PR", "Resume polling", "検出を再開"},
		"service.reviewing":      {"审查 %d/%d", "Reviewing %d/%d", "レビュー中 %d/%d"},
		"service.lastPoll":       {"上次轮询", "Last poll", "前回のポーリング"},
		"service.workers":        {"Worker", "Workers", "ワーカー"},
		"service.hourStarts":     {"近 1 小时启动", "Starts in last hour", "直近 1 時間の開始"},
		"service.dayStarts":      {"近 24 小时启动", "Starts in last 24 h", "直近 24 時間の開始"},
		"service.dayTokens":      {"今日 Token", "Tokens today", "本日のトークン"},
		"service.version":        {"版本", "Version", "バージョン"},
		"service.unlimited":      {"不限", "No limit", "無制限"},

		// Tray icon and menu.
		"tray.counts":        {"审查中 %d · 等待中 %d · 需处理 %d", "Reviewing %d · Waiting %d · Needs you %d", "レビュー中 %d · 待機中 %d · 要対応 %d"},
		"tray.open":          {"打开 Margo", "Open Margo", "Margo を開く"},
		"tray.pause":         {"暂停发现新 PR", "Pause polling for PRs", "PR の検出を一時停止"},
		"tray.resume":        {"恢复发现新 PR", "Resume polling for PRs", "PR の検出を再開"},
		"tray.openAtLogin":   {"开机启动", "Open at login", "ログイン時に起動"},
		"tray.notify":        {"桌面通知", "Desktop notifications", "デスクトップ通知"},
		"tray.quit":          {"退出", "Quit", "終了"},
		"tray.stopAssistant": {"助手正在回复，停止服务会中断本次回复。", "Stopping the service interrupts the current assistant reply.", "サービスを停止するとアシスタントの応答が中断されます。"},
		"tray.quitKeep":      {"仅退出托盘，保留后台服务", "Quit tray and keep service running", "トレイのみ終了してサービスを継続"},
		"tray.quitStop":      {"退出并停止服务", "Quit and stop service", "サービスを停止して終了"},
		"tray.stopAsk":       {"停止 Margo 服务并退出？", "Stop Margo and quit?", "Margo サービスを停止して終了しますか？"},
		"tray.stopWork":      {"正在审查 %d 个，排队 %d 个。保留队列和检查点，下次启动时未完成的模型调用可能需要重跑。", "%d reviews running, %d queued. The queue and checkpoints are kept. Some model calls may repeat on the next start.", "実行中 %d 件、待機中 %d 件。キューとチェックポイントは保持され、未完了のモデル呼び出しは再実行される場合があります。"},
		"tray.shared":        {"此服务由托盘以外的程序启动。停止后，其他客户端也会断开。", "Another program started this service. Stopping it disconnects other clients too.", "別のプログラムが開始したサービスです。停止すると他のクライアントも切断されます。"},
		"tray.exiting":       {"正在等待后台服务安全退出…", "Waiting for the service to stop safely…", "サービスの安全な停止を待っています…"},
		"tray.stopFailed":    {"未能确认服务已停止", "Could not confirm service shutdown", "サービスの停止を確認できませんでした"},
		"tray.stopHint":      {"托盘仍在运行。可稍后重试，或仅退出托盘。", "The tray is still open. Try again later or quit only the tray.", "トレイは起動中です。後で再試行するか、トレイのみ終了してください。"},
		"tray.unsaved":       {"放弃未保存的内容并退出？", "Discard unsaved changes and quit?", "未保存の変更を破棄して終了しますか？"},
		"tray.unsavedHint":   {"取消退出可以继续编辑。", "Cancel to continue editing.", "キャンセルすると編集を続けられます。"},

		// Notifications.
		"notify.ready0":        {"%s 审查完成，没有意见，等待发布", "%s reviewed with no comments; ready to publish", "%s のレビューが完了しました（指摘なし）。公開待ちです"},
		"notify.ready":         {"%s 审查完成，%d 条意见等待发布", "%s reviewed; %d comments ready to publish", "%s のレビューが完了しました。指摘 %d 件が公開待ちです"},
		"notify.posted0":       {"已发布 %s 的审查，没有意见", "Published the review of %s with no comments", "%s のレビューを公開しました（指摘なし）"},
		"notify.posted":        {"已发布 %s 的审查，%d 条意见", "Published the review of %s with %d comments", "%s のレビューを公開しました（指摘 %d 件）"},
		"notify.failed":        {"%s 审查失败", "Review of %s failed", "%s のレビューに失敗しました"},
		"notify.publishFailed": {"%s 发布失败", "Publishing %s failed", "%s の公開に失敗しました"},

		// PR display states.
		"kind.skipped": {"已跳过", "Skipped", "スキップ"},
		"kind.queued":  {"排队", "Queued", "待機中"},
		"kind.ci":      {"等待 CI", "Waiting for CI", "CI 待ち"},
		"kind.running": {"审查中", "Reviewing", "レビュー中"},
		"kind.draft":   {"待发布", "To publish", "公開待ち"},
		"kind.done":    {"已完成", "Done", "完了"},
		"kind.failed":  {"失败", "Failed", "失敗"},
		"kind.closed":  {"已关闭", "Closed", "クローズ"},

		"attn.failed":     {"审查失败，自动重试已停止", "Review failed; automatic retries stopped", "レビューに失敗し、自動再試行を停止しました"},
		"attn.publishErr": {"发布到 GitHub 失败", "Publishing to GitHub failed", "GitHub への公開に失敗しました"},
		"attn.draft":      {"草稿等待发布", "Draft waits to be published", "下書きが公開待ちです"},
		"attn.reconcile":  {"上次发布结果未确认，请先核对", "The last publish is unconfirmed; check it first", "前回の公開結果が未確認です。先に確認してください"},

		// Common words and actions.
		"common.failed":    {"失败", "Failed", "失敗"},
		"common.cancel":    {"取消", "Cancel", "キャンセル"},
		"common.confirm":   {"确认", "Confirm", "確認"},
		"common.save":      {"保存", "Save", "保存"},
		"common.discard":   {"放弃", "Discard", "破棄"},
		"common.close":     {"关闭", "Close", "閉じる"},
		"common.retry":     {"重试", "Retry", "再試行"},
		"common.refresh":   {"刷新", "Refresh", "更新"},
		"common.edit":      {"编辑", "Edit", "編集"},
		"common.remove":    {"移除", "Remove", "削除"},
		"common.add":       {"添加", "Add", "追加"},
		"common.default":   {"默认", "Default", "デフォルト"},
		"common.defaultV":  {"默认（%s）", "Default (%s)", "デフォルト（%s）"},
		"common.none":      {"无", "None", "なし"},
		"common.loading":   {"加载中…", "Loading…", "読み込み中…"},
		"common.unknown":   {"未知", "Unknown", "不明"},
		"common.on":        {"开", "On", "オン"},
		"common.off":       {"关", "Off", "オフ"},
		"common.search":    {"搜索", "Search", "検索"},
		"common.openGH":    {"在 GitHub 打开", "Open on GitHub", "GitHub で開く"},
		"common.copied":    {"已复制", "Copied", "コピーしました"},
		"common.saved":     {"已保存", "Saved", "保存しました"},
		"common.done":      {"完成", "Done", "完了"},
		"common.more":      {"更多", "More", "その他"},
		"common.empty":     {"暂无内容", "Nothing here", "項目がありません"},
		"common.inherit":   {"继承：%s", "Inherited: %s", "継承: %s"},
		"common.reset":     {"恢复继承", "Reset to inherited", "継承に戻す"},
		"common.clear":     {"清除", "Clear", "クリア"},
		"common.noResults": {"无匹配结果", "No results", "一致する結果がありません"},
		"common.dismiss":   {"忽略", "Dismiss", "非表示"},
		"common.copy":      {"复制", "Copy", "コピー"},
		"common.allow":     {"允许", "Allow", "許可"},
		"common.deny":      {"拒绝", "Deny", "拒否"},
		"common.allowed":   {"已允许", "Allowed", "許可済み"},
		"common.denied":    {"已拒绝", "Denied", "拒否済み"},
		"common.stop":      {"停止", "Stop", "停止"},
		"common.prev":      {"上一页", "Previous", "前へ"},
		"common.next":      {"下一页", "Next", "次へ"},
		"common.expand":    {"展开", "Expand", "展開"},
		"common.collapse":  {"收起", "Collapse", "折りたたむ"},

		// Relative time.
		"time.justNow":   {"刚刚", "just now", "たった今"},
		"time.minutes":   {"%d 分钟前", "%dm ago", "%d 分前"},
		"time.hours":     {"%d 小时前", "%dh ago", "%d 時間前"},
		"time.yesterday": {"昨天", "yesterday", "昨日"},
		"time.days":      {"%d 天前", "%dd ago", "%d 日前"},
		"time.in":        {"%s 后", "in %s", "%s 後"},
	})
}
