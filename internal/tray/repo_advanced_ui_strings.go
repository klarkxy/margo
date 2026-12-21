package tray

import "maps"

func init() {
	maps.Copy(stringTable["zh"], map[string]string{
		"repoAdvancedModel":      "模型与审查方式",
		"repoAdvancedResources":  "资源与限制",
		"repoAdvancedInline":     "行内评论",
		"repoAdvancedCopy":       "复制完整模型路径",
		"repoAdvancedContext":    "作者和角色可能改变模型、分组上限、思考深度、规划及超时设置。",
		"repoAdvancedPreview":    "用此仓库试算",
		"repoAdvancedDuration":   "请输入非负时长，如 10m 或 30s。留空继承。",
		"repoAdvancedBudgetHint": "0 表示本仓库未单独设限，全局配额仍适用。",
		"repoAdvancedLinesHint":  "0 或留空时使用全局行数限制。",
	})
	maps.Copy(stringTable["en"], map[string]string{
		"repoAdvancedModel":      "Model and review settings",
		"repoAdvancedResources":  "Resources and limits",
		"repoAdvancedInline":     "Inline comments",
		"repoAdvancedCopy":       "Copy full model path",
		"repoAdvancedContext":    "Author and role can affect the model, group limit, reasoning effort, plan and timeouts.",
		"repoAdvancedPreview":    "Simulate for this repository",
		"repoAdvancedDuration":   "Enter a non-negative duration such as 10m or 30s. Leave blank to inherit.",
		"repoAdvancedBudgetHint": "With 0, only the global quota applies.",
		"repoAdvancedLinesHint":  "Use 0 or leave blank to inherit the global line limit.",
	})
	maps.Copy(stringTable["ja"], map[string]string{
		"repoAdvancedModel":      "モデルとレビュー方法",
		"repoAdvancedResources":  "リソースと制限",
		"repoAdvancedInline":     "行内コメント",
		"repoAdvancedCopy":       "モデルのフルパスをコピー",
		"repoAdvancedContext":    "作成者やロールにより、モデル、グループ上限、思考量、計画、タイムアウトが変わる場合があります。",
		"repoAdvancedPreview":    "このリポジトリで試算",
		"repoAdvancedDuration":   "10m や 30s など、0 以上の時間を入力してください。空欄で継承します。",
		"repoAdvancedBudgetHint": "0 は個別上限なし。全体の割り当ては適用されます。",
		"repoAdvancedLinesHint":  "0 または空欄で全体の行数制限を継承します。",
	})
}
