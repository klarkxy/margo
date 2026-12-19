package tray

func init() {
	for key, labels := range map[string][3]string{
		"uUsageScope":                 {"数据范围：全部审查 %d 次（已结束 %d = 成功 %d + 失败 %d；取消 %d · 运行中 %d）", "Scope: all %d attempts (finished %d = succeeded %d + failed %d; canceled %d, running %d)", "対象範囲：全レビュー %d 件（完了 %d = 成功 %d + 失敗 %d；キャンセル %d・実行中 %d）"},
		"uUsageQueued":                {" · 排队 %d", " · queued %d", "・待機 %d"},
		"uRefreshedAt":                {"更新于 %s", "Updated %s", "%s に更新"},
		"uUsageCoverageFull":          {"已结束审查用量覆盖 %d/%d（无缺失）", "Usage coverage for finished attempts: %d/%d (none missing)", "完了レビューの使用量カバー %d/%d（欠損なし）"},
		"uNoFinishedSamples":          {"暂无已结束审查样本", "No finished attempt samples yet", "完了したレビューのサンプルはまだありません"},
		"uCacheDenom":                 {"%s / %s 输入合计", "%s / %s total input", "%s / %s 入力合計"},
		"uColModel":                   {"模型", "Model", "モデル"},
		"uColRepo":                    {"仓库", "Repository", "リポジトリ"},
		"uColRuns":                    {"次数", "Runs", "回数"},
		"uColTokens":                  {"Token", "Tokens", "トークン"},
		"uColCache":                   {"缓存命中", "Cache hit", "キャッシュ率"},
		"uColAvgDur":                  {"平均耗时", "Avg duration", "平均所要時間"},
		"uPerfRange":                  {"时间范围：%s–%s · %d 个样本", "Range: %s–%s · %d samples", "期間：%s–%s・サンプル %d 件"},
		"uPerfRangeNone":              {"时间范围：暂无样本", "Range: no samples yet", "期間：サンプルなし"},
		"uPerfCoverage":               {"分钟分桶样本覆盖 %d/%d（%d 个无样本）", "Minute buckets with samples: %d/%d (%d without samples)", "分バケットのサンプルカバー %d/%d（%d 件サンプルなし）"},
		"uPerfSystemUnsupported":      {"当前平台未提供系统 CPU 采样；系统 CPU 图留空。", "This platform does not report system CPU; the system CPU chart stays empty.", "この環境ではシステム CPU のサンプルを取得できないため、グラフは空になります。"},
		"uPerfSystemUnsupportedShort": {"当前平台不支持", "Not supported", "未対応"},
		"uNoSamples":                  {"尚无样本", "No samples yet", "サンプルなし"},
		"uPerfMissingHint":            {"缺口表示该分钟没有采样，不按 0 绘制。", "Gaps mark minutes with no samples; they are not drawn as zero.", "隙間はその分サンプルがないことを示し、0 としては描画しません。"},
		"uPerfMissingTooltip":         {"无样本", "no samples", "サンプルなし"},
	} {
		for i, lang := range []string{"zh", "en", "ja"} {
			stringTable[lang][key] = labels[i]
		}
	}
}
