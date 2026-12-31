package tray

func init() {
	register(map[string]msg{
		"repo.globalSource":  {"审查默认值来自全局设置。", "Review defaults come from global settings.", "レビューの既定値は全体設定から継承します。"},
		"repo.toggle":        {"展开或收起 %s", "Expand or collapse %s", "%s を展開・折りたたむ"},
		"repo.manual":        {"单独监控", "Individual", "個別監視"},
		"repo.autoReview":    {"自动审查", "Auto-review", "自動レビュー"},
		"repo.target":        {"监控对象", "Watch target", "監視対象"},
		"repo.placeholder":   {"用户、组织、owner/repo 或 GitHub 链接", "Owner, owner/repo or GitHub URL", "所有者、owner/repo または GitHub URL"},
		"repo.addHint":       {"输入用户或组织名以自动发现仓库，或指定单个仓库。", "Enter an owner to discover repositories or specify a single repository.", "所有者名でリポジトリを自動検出するか、単一のリポジトリを指定します。"},
		"repo.discoverHint":  {"自动发现 %s 的仓库，包括以后新建的仓库。", "Discover repositories owned by %s, including future ones.", "%s の今後作成されるリポジトリも自動検出します。"},
		"repo.watchHint":     {"始终监控 %s，保留已有审查设置。", "Always watch %s and keep its review settings.", "%s のレビュー設定を保持して常に監視します。"},
		"repo.discoverOwner": {"自动发现仓库", "Discover repositories", "リポジトリを自動検出"},
		"repo.discoveryHelp": {"关闭后，仍保留单独指定的仓库和审查设置。", "Turning discovery off keeps explicit watches and review settings.", "オフにしても個別の監視とレビュー設定は保持されます。"},
		"repo.ownerScope":    {"用户或组织 · 适用于 %s 拥有的所有仓库，包括未来新增的仓库。", "Owner · Applies to all current and future repositories owned by %s.", "所有者 · %s が所有する現在と将来の全リポジトリに適用します。"},
		"repo.repoScope":     {"仓库 · 仅影响当前仓库", "Repository · Applies only to this repository", "リポジトリ · このリポジトリのみに適用"},
		"repo.byRules":       {"按规则", "Rules", "ルール"},
		"repo.parent":        {"来自 %s 的默认值 · %s", "Defaults from %s · %s", "%s の既定値 · %s"},
		"repo.custom":        {"当前单独设置 · %s", "Local overrides · %s", "個別設定 · %s"},
		"repo.shared":        {"该用户或组织的全部仓库共享此额度，全局上限仍然生效。", "Shared by all repositories under this owner. Global limits still apply.", "所有者の全リポジトリで共有します。全体の上限も適用されます。"},
		"repo.sharedLimit":   {"所属用户或组织每日共享 %d Token。", "Owner shares %d tokens per day across repositories.", "所有者全体で 1 日 %d トークンを共有します。"},
		"repo.extraGlobs":    {"同时应用上级模式 · %s", "Also applied from parent scopes · %s", "上位のパターンも適用 · %s"},
	})
}
