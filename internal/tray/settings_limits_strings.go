package tray

func init() {
	for language, labels := range map[string][6]string{
		"zh": {"跟随默认", "自定义", "立即", "用量额度", "诊断", "行"},
		"ja": {"既定に従う", "カスタム", "すぐに実行", "利用枠", "診断", "行"},
		"en": {"Follow default", "Custom", "Immediately", "Usage limits", "Diagnostics", "lines"},
	} {
		for i, key := range [...]string{"limitFollowDefault", "limitCustomValue", "limitImmediately", "limitQuotaGroup", "limitDiagnostics", "limitLinesUnit"} {
			stringTable[language][key] = labels[i]
		}
	}
}
