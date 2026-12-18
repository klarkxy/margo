package tray

import "maps"

func init() {
	maps.Copy(stringTable["zh"], map[string]string{
		"cfgStateValidation": "校验未通过",
		"cfgStateConflict":   "配置已被其他位置修改",
		"cfgStatePartial":    "部分更改未应用",
		"cfgStateRepair":     "配置需要修复",
		"cfgApplyConflict":   "应用前请先重新加载：当前编辑已保留，服务端可能已有新版本。",
		"cfgObjectReview":    "审查",
		"cfgObjectGeneral":   "通用",
		"cfgObjectPublish":   "发布",
		"cfgObjectModel":     "模型",
	})
	maps.Copy(stringTable["ja"], map[string]string{
		"cfgStateValidation": "検証に失敗しました",
		"cfgStateConflict":   "設定が別の場所で変更されました",
		"cfgStatePartial":    "一部の変更を適用できませんでした",
		"cfgStateRepair":     "設定の修復が必要です",
		"cfgApplyConflict":   "適用する前に再読み込みしてください。編集内容は保持されています。",
		"cfgObjectReview":    "レビュー",
		"cfgObjectGeneral":   "一般",
		"cfgObjectPublish":   "公開",
		"cfgObjectModel":     "モデル",
	})
	maps.Copy(stringTable["en"], map[string]string{
		"cfgStateValidation": "Validation failed",
		"cfgStateConflict":   "Configuration changed elsewhere",
		"cfgStatePartial":    "Some changes were not applied",
		"cfgStateRepair":     "Configuration needs repair",
		"cfgApplyConflict":   "Reload before applying: your edits are kept, and a newer version may exist on the service.",
		"cfgObjectReview":    "Review",
		"cfgObjectGeneral":   "General",
		"cfgObjectPublish":   "Publish",
		"cfgObjectModel":     "Models",
	})
}
