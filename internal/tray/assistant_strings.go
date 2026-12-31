package tray

func init() {
	register(map[string]msg{
		"guide.ruleResult":      {"%s 的规则试算", "Rule preview for %s", "%s のルール試算"},
		"guide.totals":          {"审查 %d 次，已报告 %s Token", "%d reviews, %s reported tokens", "レビュー %d 件、報告済み %s トークン"},
		"guide.override":        {"单仓设置", "Repository override", "個別設定"},
		"guide.options":         {"核对 %s 的审查参数", "Review options for %s", "%s の設定を確認"},
		"guide.setupTitle":      {"先选仓库，再决定怎么审查和发布", "Choose repositories, review style and posting", "対象を選び、レビュー方法と公開を決める"},
		"guide.finding":         {"审查意见", "Finding", "指摘"},
		"guide.clearFocus":      {"移除关联内容", "Remove context", "対象を外す"},
		"guide.ask":             {"想了解什么？", "What would you like to know?", "何を確認しますか？"},
		"guide.cost":            {"哪些审查消耗最多？", "Which reviews used the most tokens?", "消費の多いレビューは？"},
		"guide.reduce":          {"如何降低用量？", "How can I reduce usage?", "使用量を減らすには？"},
		"guide.explain":         {"发生了什么？需要我处理吗？", "What happened? Do I need to act?", "何が起きましたか？対応は必要ですか？"},
		"guide.effect":          {"哪些设置在这条 PR 上生效？", "Which settings apply to this PR?", "この PR に適用される設定は？"},
		"guide.only":            {"只调整这次审查，有什么办法？", "What can I change for this run only?", "今回だけ変更できる項目は？"},
		"guide.setup":           {"带我设置自动审查", "Help me set up automatic reviews", "自動レビューの設定を案内して"},
		"guide.watchMine":       {"帮我选择要监控的仓库", "Help me choose repositories to watch", "監視するリポジトリを一緒に選んで"},
		"guide.noPost":          {"只生成草稿，发布前让我确认", "Keep drafts local until I approve", "下書きのみ作成し、公開前に確認する"},
		"guide.repo":            {"这里的审查和发布规则是什么？", "Which review and posting rules apply?", "適用されるレビューと公開のルールは？"},
		"guide.explainSettings": {"解释这一页的设置", "Explain this section", "この設定を説明して"},
		"guide.proposal":        {"建议", "Proposed", "提案"},
		"guide.proposed":        {"建议调整 %d 项设置", "%d proposed changes", "設定変更案 %d 件"},
		"guide.changed":         {"草稿或配置版本已变化。保留了当前编辑，请重新生成建议。", "The draft or version changed. Your edits are intact. Request a new proposal.", "下書きか設定が変更されました。編集は保持されています。再度提案を依頼してください。"},
		"guide.take":            {"应用更改", "Apply changes", "変更を適用"},
		"guide.reject":          {"忽略建议", "Dismiss proposal", "提案を破棄"},
		"guide.failures":        {"查看失败的审查", "View failed reviews", "失敗したレビューを表示"},
		"guide.openPR":          {"查看 %s", "Open %s", "%s を開く"},
		"guide.currentDraft":    {"基于未保存的设置", "Using unsaved settings", "未保存の設定を使用"},
		"guide.upgrade":         {"更新并重启服务后，即可用助手生成设置草稿。", "Update and restart the service to use assistant drafts.", "設定案を作成するにはサービスを更新して再起動してください。"},
	})
}
