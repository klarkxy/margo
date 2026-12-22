package tray

func init() {
	for key, labels := range map[string][3]string{
		"runRateWait":        {"限流解除后自动继续", "Resume when the rate limit resets", "レート制限の解除後に自動再開"},
		"runState_candidate": {"候选", "Candidate", "候補"},
		"runState_ci":        {"等待 CI", "Waiting for CI", "CI 待ち"},
		"runState_verify":    {"待核验", "Awaiting verification", "確認待ち"},
		"runState_github":    {"等待 GitHub 恢复", "Waiting for GitHub", "GitHub の復旧待ち"},
		"runState_retry":     {"等待任务重试", "Waiting for automatic retry", "自動再試行待ち"},
		"runState_running":   {"执行中", "Running", "実行中"},
		"runState_done":      {"已完成", "Completed", "完了"},
		"runState_failed":    {"最终失败", "Final failure", "最終失敗"},
		"runState_publish":   {"发布待核对", "Check publication", "投稿結果の確認待ち"},
		"runState_filtered":  {"已筛选排除", "Filtered out", "対象外"},
		"runState_unknown":   {"当前状态未知", "Current status unknown", "現在の状態は不明です"},
		"runNext_candidate":  {"满足审查条件后排队", "Queue when eligible", "条件を満たすとキューに追加"},
		"runNext_ci":         {"CI 状态更新后重新评估", "Recheck when CI updates", "CI の更新後に再判定"},
		"runNext_verify":     {"核实 PR 状态后重新评估", "Recheck after verifying the PR", "PR の確認後に再判定"},
		"runNext_github":     {"GitHub 恢复后自动继续", "Resume automatically when GitHub recovers", "GitHub の復旧後に自動再開"},
		"runNext_retry":      {"等待期结束后自动重试", "Retry automatically after the wait", "待機時間の終了後に自動再試行"},
		"runNext_running":    {"等待本次审查结束", "Wait for the review to finish", "レビューの完了を待機"},
		"runNext_done":       {"无需重试", "No retry needed", "再試行は不要です"},
		"runNext_failed":     {"自动重试已停止，请检查失败原因", "Automatic retries stopped. Check the failure details", "自動再試行は終了しました。失敗の原因を確認してください"},
		"runNext_filtered":   {"查看审查范围和筛选条件", "Check review scope and filters", "レビュー範囲と条件を確認"},
		"runNext_unknown":    {"服务未提供当前决策，请刷新或更新服务", "Current decision unavailable. Refresh or update the service", "現在の判定を取得できません。再読み込みするかサービスを更新してください"},
		"runCurrentPR":       {"当前 PR", "Current PR", "現在の PR"},
		"runSelectedAttempt": {"所选尝试", "Selected attempt", "選択した試行"},
		"runNewHead":         {"当前提交 %s，所选记录属于旧提交 %s", "Current commit %s. Selected attempt belongs to earlier commit %s", "現在のコミットは %s です。選択した試行は以前のコミット %s のものです"},
		"runAttemptTotal":    {"已执行 %d 次", "Attempts made: %d", "実行回数 %d 回"},
		"runLastFailure":     {"上次失败", "Last failure", "前回の失敗"},
		"runReason":          {"当前原因", "Reason", "現在の理由"},
		"runNextStep":        {"下一步", "Next step", "次の操作"},
		"runEarliest":        {"最早 %s", "Earliest %s", "最短で %s"},
		"runAccess":          {"检查仓库权限后重新核验", "Check repository access before verification", "リポジトリの権限を確認してから再確認"},
		"runServerError":     {"GitHub 服务端错误", "GitHub server error", "GitHub サーバーエラー"},
		"runNetworkError":    {"连接 GitHub 失败", "Could not connect to GitHub", "GitHub に接続できません"},
		"runPermit":          {"等待 GitHub 请求名额", "Waiting for a GitHub request slot", "GitHub リクエストの空き待ち"},
		"runGitHubError":     {"GitHub 请求失败", "GitHub request failed", "GitHub へのリクエストに失敗"},
		"runModelError":      {"模型服务暂时不可用", "Model service unavailable", "モデルサービスが一時的に利用できません"},
		"runTimeout":         {"审查超时", "Review timed out", "レビューがタイムアウトしました"},
		"runInternal":        {"内部错误", "Internal error", "内部エラー"},
		"runInterrupted":     {"审查中断", "Review interrupted", "レビューが中断されました"},
	} {
		for i, lang := range []string{"zh", "en", "ja"} {
			stringTable[lang][key] = labels[i]
		}
	}
}
