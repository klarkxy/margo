package tray

import "maps"

func init() {
	maps.Copy(stringTable["zh"], map[string]string{
		"inlineMinSeverityLabel":   "行内评论最低严重程度",
		"inlineMinSeverityDesc":    "低于这一级的意见不发行内评论，统一收入评审总结的折叠区块；评审结论与本地草稿保持不变。",
		"inlineMinSeverityDefault": "默认 (警告)",
		"findingFolded":            "将放入折叠区块",
	})
	maps.Copy(stringTable["ja"], map[string]string{
		"inlineMinSeverityLabel":   "インラインコメントの最低重大度",
		"inlineMinSeverityDesc":    "このレベル未満の指摘はインラインコメントにせず、レビュー概要の折りたたみブロックにまとめます。判定とローカル下書きは変わりません。",
		"inlineMinSeverityDefault": "デフォルト (警告)",
		"findingFolded":            "折りたたみに格納",
	})
	maps.Copy(stringTable["en"], map[string]string{
		"inlineMinSeverityLabel":   "Minimum severity for inline comments",
		"inlineMinSeverityDesc":    "Findings below this level skip inline comments and go into the collapsible block in the review summary. The verdict and local drafts stay the same.",
		"inlineMinSeverityDefault": "Default (Warning)",
		"findingFolded":            "Folded into summary",
	})
}
