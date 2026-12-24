package tray

func init() {
	for key, labels := range map[string][3]string{
		"liveWorkerDetails":    {"工作进程详情", "Worker details", "ワーカーの詳細"},
		"liveWorkerCount":      {"使用 %d/%d 个工作槽位，%d 个等待中", "%d/%d worker slots in use, %d waiting", "ワーカー枠 %d/%d 使用中、%d 件待機"},
		"uFinishedAttempts":    {"已结束的审查", "Finished reviews", "終了したレビュー"},
		"uRepoRanking":         {"仓库用量排行（按 Token）", "Repositories ranked by tokens", "リポジトリ別トークン使用量"},
		"uAllRepos":            {"全部 %d 个仓库", "All %d repositories", "全 %d リポジトリ"},
		"uUsageDetails":        {"用量详情", "Usage details", "使用量の詳細"},
		"batchAdvancedFilters": {"高级筛选", "Advanced filters", "詳細フィルター"},
		"batchReadyCount":      {"%d 项可重试", "%d ready to retry", "%d 件再試行可"},
		"batchVerifyCount":     {"%d 项待核验", "%d need verification", "%d 件要確認"},
		"batchSkippedCount":    {"%d 项将跳过", "%d skipped", "%d 件スキップ"},
		"batchSelectionCounts": {"已选 %d/%d 项，其中 %d 项可重试", "%d of %d selected, %d ready to retry", "%d/%d 件選択、うち %d 件再試行可"},
		"batchVerifyOnly":      {"至少选择一项可重试的记录才能启动批次。GitHub 状态更新后，可刷新预览。", "Select at least one ready item to start a batch. Refresh the preview after GitHub status updates.", "バッチを開始するには再試行可能な項目を1件以上選択してください。GitHub の状態が更新されたらプレビューを更新できます。"},
		"batchNoReady":         {"预览中没有可重试的记录。可调整筛选后重新预览。", "No items are ready. Adjust the filters to preview a different set.", "再試行可能な項目がありません。フィルターを調整してプレビューし直せます。"},
		"batchChooseReady":     {"请选择至少一项可重试的记录。", "Select at least one item that is ready to retry.", "再試行可能な項目を1件以上選択してください。"},
		"batchCheckAgain":      {"刷新预览", "Refresh preview", "プレビューを更新"},
	} {
		for i, lang := range []string{"zh", "en", "ja"} {
			stringTable[lang][key] = labels[i]
		}
	}
}
