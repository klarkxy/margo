package tray

func init() {
	for key, labels := range map[string][3]string{
		"modelChangeDefault":          {"更换默认模型或模型池", "Change default model or pool", "既定のモデル・プールを変更"},
		"modelDefaultUnset":           {"未选择默认模型", "No default model selected", "既定のモデルは未選択"},
		"modelDefaultInvalid":         {"当前选择不可用，请更换。", "This choice is unavailable. Choose another.", "現在の選択は利用できません。変更してください。"},
		"modelDiagnostics":            {"诊断", "Diagnostics", "診断"},
		"providerTestDiagnostics":     {"测试连接与诊断", "Connection test and diagnostics", "接続テストと診断"},
		"providerSavedWithoutKeyHint": {"可先保存；连接前再添加 API Key。", "You can save now and add an API key before connecting.", "先に保存し、接続前に API キーを追加できます。"},
		"providerAwaitingTest":        {"已配置，可测试连接", "Configured; ready to test", "設定済み・接続テスト可能"},
		"providerChooseDefault":       {"选择默认模型", "Choose the default model", "既定のモデルを選択"},
		"poolAdvanced":                {"高级设置", "Advanced settings", "詳細設定"},
		"poolFailoverSummary":         {"按成员顺序尝试，不可用时换下一个。", "Try members in order; switch when one is unavailable.", "上から順に試し、使えない場合は次へ切り替えます。"},
		"poolRoundRobinSummary":       {"每次审查轮流选择成员，不可用时换下一个。", "Rotate the starting member each review; switch if unavailable.", "レビューごとに開始メンバーを変え、使えない場合は次へ切り替えます。"},
	} {
		for i, language := range [...]string{"zh", "en", "ja"} {
			stringTable[language][key] = labels[i]
		}
	}
}
