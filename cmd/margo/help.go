package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
)

var helpGroups = []struct {
	title    helpText
	commands string
}{
	{helpText{"Run reviews", "发起审查", "レビューを実行"}, "review pr"},
	{helpText{"Manage attempts and drafts", "管理任务和草稿", "試行と下書きを管理"}, "jobs drafts post discard"},
	{helpText{"Set up reviews", "配置审查", "レビューを設定"}, "github providers models pools owners repos config"},
	{helpText{"Operate and diagnose", "服务运维和诊断", "運用と診断"}, "gui serve version doctor state-import"},
}

var helpSubcommands = map[string]string{
	"jobs": "wait retry", "drafts": "preview", "serve": "status stop restart",
	"github": "status login import use logout accept", "providers": "list add remove set-key clear-key test",
	"pools": "list add remove", "owners": "list set clear", "repos": "list set clear", "config": "path validate explain migrate limits",
}

var (
	helpUsage    = helpText{"Usage", "用法", "使い方"}
	helpExamples = helpText{"Examples", "示例", "実行例"}
	helpAliases  = helpText{"Aliases", "别名", "別名"}
	helpOptions  = helpText{"Options", "选项", "オプション"}
)

func printRootHelp(w io.Writer, lang helpLanguage) {
	fmt.Fprintf(w, "%s:\n  margo <command> [args]\n  margo help <command> [<subcommand>]\n", helpUsage[lang])
	for _, group := range helpGroups {
		fmt.Fprintf(w, "\n%s:\n", group.title[lang])
		for _, command := range strings.Fields(group.commands) {
			fmt.Fprintf(w, "  %-13s %s\n", command, helpPages[command].summary[lang])
		}
	}
	guidance := helpText{
		"Replace the example PR and draft ID with yours. Use --json for automation; the PR review returns draft_id for the preview step.",
		"请将示例中的 PR 和草稿 ID 换成实际值。自动化请用 --json；PR 审查会返回供预览步骤使用的 draft_id。",
		"例の PR と下書き ID は実際の値に置き換えてください。自動化には --json を使います。PR レビューはプレビューに使う draft_id を返します。",
	}
	title := helpText{"Agent examples", "Agent 调用示例", "エージェント向け実行例"}
	fmt.Fprintf(w, "\n%s:\n  margo review --json\n  margo pr \"owner/repo#42\" --json\n  margo drafts preview %s --json\n  %s\n", title[lang], draftExample, guidance[lang])
	footer := helpText{
		"With no command, margo review is implied. Run margo <command> [<subcommand>] --help for details.\nSet MARGO_UI_LANG to en (default), zh, or ja. Commands, flags, and JSON fields keep their original spelling.",
		"省略命令时默认执行 margo review。运行 margo <command> [<subcommand>] --help 查看详情。\n将 MARGO_UI_LANG 设为 en（默认）、zh 或 ja。命令、选项名和 JSON 字段保持原样。",
		"コマンドを省略すると margo review が実行されます。詳細は margo <command> [<subcommand>] --help を実行してください。\nMARGO_UI_LANG に en（既定）、zh、ja を指定できます。コマンド名、オプション名、JSON フィールド名は変わりません。",
	}
	fmt.Fprintf(w, "\n%s\n", footer[lang])
}

func subcommandHelpPath(command, sub string) string {
	for _, name := range strings.Fields(helpSubcommands[command]) {
		path := command + " " + name
		if sub == name || slices.Contains(strings.Fields(helpPages[path].aliases), sub) {
			return path
		}
	}
	if command == "jobs" && sub == "discard" { // Removed, but keep the migration hint discoverable.
		return "jobs discard"
	}
	return ""
}

func printCommandHelp(w io.Writer, lang helpLanguage, path string, fs *flag.FlagSet) {
	page := helpPages[path]
	fmt.Fprintf(w, "%s: margo %s", helpUsage[lang], path)
	if page.args != "" {
		fmt.Fprint(w, " ", page.args)
	}
	fmt.Fprintf(w, "\n\n%s\n", page.summary[lang])
	if page.note[lang] != "" {
		fmt.Fprintln(w, page.note[lang])
	}
	if page.aliases != "" {
		fmt.Fprintf(w, "%s: %s\n", helpAliases[lang], strings.Join(strings.Fields(page.aliases), ", "))
	}
	if subs := strings.Fields(helpSubcommands[path]); len(subs) > 0 {
		title := helpText{"Subcommands", "子命令", "サブコマンド"}
		fmt.Fprintf(w, "\n%s:\n", title[lang])
		for _, sub := range subs {
			child := helpPages[path+" "+sub]
			name := sub
			if child.aliases != "" {
				name += " (" + strings.Join(strings.Fields(child.aliases), ", ") + ")"
			}
			fmt.Fprintf(w, "  %-22s %s\n", name, child.summary[lang])
		}
	}
	if fs != nil {
		first := true
		fs.VisitAll(func(f *flag.Flag) {
			if first {
				fmt.Fprintf(w, "\n%s:\n", helpOptions[lang])
				first = false
			}
			metavar, usage := flag.UnquoteUsage(f)
			spec := "--" + f.Name
			if len(f.Name) == 1 {
				spec = "-" + f.Name
			}
			if metavar != "" {
				if label := helpMetavar[f.Name]; label != "" {
					metavar = label
				}
				spec += " " + metavar
			}
			flagPath := path
			if path == "owners set" {
				flagPath = "repos set"
			}
			localized, ok := helpFlagText[flagPath+"/"+f.Name]
			if !ok {
				localized = helpFlagText[f.Name]
			}
			if localized[lang] != "" {
				usage = localized[lang]
			}
			if f.DefValue != "" && f.DefValue != "false" && f.DefValue != "0" {
				label := helpText{"default", "默认值", "既定値"}
				usage += fmt.Sprintf(" (%s: %s)", label[lang], f.DefValue)
			}
			fmt.Fprintf(w, "  %-27s %s\n", spec, usage)
		})
	}
	if len(page.examples) > 0 {
		fmt.Fprintf(w, "\n%s:\n", helpExamples[lang])
		for _, example := range page.examples {
			fmt.Fprintln(w, "  "+example)
		}
	}
}

func isHelpFlag(arg string) bool { return arg == "--help" || arg == "-h" }

// hasHelpFlag skips values and stops at the flag terminator or first positional
// argument when a FlagSet is supplied. Do not parse user
// values merely to display help: a flag's parser can have side effects.
func hasHelpFlag(args []string, fs *flag.FlagSet) bool {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		if isHelpFlag(arg) {
			return true
		}
		if len(arg) < 2 || arg[0] != '-' {
			if fs != nil {
				break
			}
			continue
		}
		if fs == nil {
			continue
		}
		name := strings.TrimPrefix(strings.TrimPrefix(arg, "-"), "-")
		if name, _, inline := strings.Cut(name, "="); !inline {
			if f := fs.Lookup(name); f != nil {
				if value, ok := f.Value.(interface{ IsBoolFlag() bool }); !ok || !value.IsBoolFlag() {
					i++
				}
			}
		}
	}
	return false
}

// Use the command's own registered flags. Normal parsing and its existing
// usage/error paths are unchanged when neither spelling of help is present.
func parseCLIFlags(fs *flag.FlagSet, args []string) error {
	if _, ok := helpPages[fs.Name()]; ok && hasHelpFlag(args, fs) {
		printCommandHelp(fs.Output(), cliHelpLanguage(), fs.Name(), fs)
		return flag.ErrHelp
	}
	return fs.Parse(args)
}

// These pages have no FlagSet. Commands with a default list/status subcommand
// are also handled here so their overview is distinct from explicit subhelp.
func overviewHasNoFlags(path string) bool {
	switch path {
	case "github", "pools", "providers", "owners", "repos", "config", "config path", "gui", "serve", "serve status", "serve stop", "serve restart", "version", "providers clear-key", "jobs discard":
		return true
	}
	return false
}

func helpTopicError(w io.Writer, lang helpLanguage, topic string) int {
	message := helpText{"Unknown help topic %q. Run margo help to list commands.", "未知的帮助主题 %q。运行 margo help 查看命令列表。", "ヘルプ項目 %q が見つかりません。margo help でコマンドを一覧表示できます。"}
	fmt.Fprintf(w, message[lang]+"\n", topic)
	return 2
}

// Intercept help forms that cannot simply go through a command's flag parser.
// Recognized flag-backed topics are forwarded to their registration path with
// one synthetic --help and return before command work begins.
func dispatchCLIHelp(args []string, w io.Writer) (int, bool) {
	command := args[0]
	if command == "help" || isHelpFlag(command) {
		lang := cliHelpLanguage()
		topic := args[1:]
		if len(topic) == 0 {
			printRootHelp(w, lang)
			return 0, true
		}
		if command != "help" || len(topic) > 2 || helpPages[topic[0]].summary[helpEnglish] == "" || strings.Contains(topic[0], " ") {
			return helpTopicError(w, lang, strings.Join(topic, " ")), true
		}
		path := topic[0]
		if len(topic) == 2 {
			path = subcommandHelpPath(path, topic[1])
			if path == "" {
				return helpTopicError(w, lang, strings.Join(topic, " ")), true
			}
		}
		if fs := reviewHelpFlags(path); fs != nil {
			printCommandHelp(w, lang, path, fs)
		} else if overviewHasNoFlags(path) {
			printCommandHelp(w, lang, path, nil)
		} else {
			return runCommand(append(strings.Fields(path), "--help")), true
		}
		return 0, true
	}

	rest := args[1:]
	if !hasHelpFlag(rest, nil) {
		return 0, false
	}
	path := command
	if command == "--version" {
		path = "version"
	} else if strings.HasPrefix(command, "-") { // Implicit review, e.g. margo --json --help.
		path, rest = "review", args
	}
	if len(rest) != 0 {
		if sub := subcommandHelpPath(path, rest[0]); sub != "" {
			path, rest = sub, rest[1:]
		} else if overviewHasNoFlags(path) && helpSubcommands[path] != "" && !strings.HasPrefix(rest[0], "-") {
			return helpTopicError(w, cliHelpLanguage(), path+" "+rest[0]), true
		}
	}
	if fs := reviewHelpFlags(path); fs != nil {
		if path == "pr" {
			valueFlags := map[string]bool{}
			fs.VisitAll(func(f *flag.Flag) {
				if value, ok := f.Value.(interface{ IsBoolFlag() bool }); !ok || !value.IsBoolFlag() {
					valueFlags[f.Name] = true
				}
			})
			rest = interspersedFlagArgs(rest, valueFlags)
		}
		if hasHelpFlag(rest, fs) {
			printCommandHelp(w, cliHelpLanguage(), path, fs)
			return 0, true
		}
	}
	if overviewHasNoFlags(path) && hasHelpFlag(rest, nil) {
		printCommandHelp(w, cliHelpLanguage(), path, nil)
		return 0, true
	}
	return 0, false
}

// review and pr own their flag registration in their report modules. Until
// those registrations are shared, a parity test checks these local definitions
// against the real parsers. fsFlag is already independent and reused directly.
func reviewHelpFlags(path string) *flag.FlagSet {
	if path != "review" && path != "pr" {
		return nil
	}
	fs := flag.NewFlagSet(path, flag.ContinueOnError)
	fsFlag(fs)
	for _, name := range []string{"json", "v", "fresh"} {
		fs.Bool(name, false, "")
	}
	for _, name := range []string{"model", "effort", "plan", "timeout", "intensity"} {
		fs.String(name, "", "")
	}
	if path == "review" {
		fs.Bool("md", false, "")
		for _, name := range []string{"base", "head", "layerfs-project", "layerfs-branch", "layerfs-root"} {
			fs.String(name, "", "")
		}
	} else {
		fs.Bool("full", false, "")
		fs.Bool("queue", false, "")
		fs.Bool("draft-only", false, "")
	}
	return fs
}

// Metavariables and translations are display metadata, not accepted flags.
// VisitAll on the real FlagSet (or the tested review/PR adapter) defines the list.
var helpMetavar = map[string]string{
	"revision": "REV",
	"fs":       "BACKEND", "base": "REV", "head": "REV", "layerfs-project": "STORE/PROJECT", "layerfs-branch": "BRANCH", "layerfs-root": "DIR",
	"model": "ID", "set": "ID", "effort": "LEVEL", "timeout": "DURATION", "idle-timeout": "DURATION", "plan": "MODE", "intensity": "LEVEL",
	"drop": "ID[,ID...]", "preset": "NAME", "url": "URL", "protocol": "PROTO", "key-env": "ENV", "provider": "NAME", "filter": "TEXT", "strategy": "STRATEGY",
	"watch": "MODE", "language": "LANG", "include-forks": "POLICY", "auto-review": "POLICY", "auto-post": "POLICY", "max-lines": "N|unlimited", "inline-min-severity": "LEVEL|default", "repo": "REPO", "path": "DIR", "author": "LOGIN", "me": "LOGIN", "role": "ROLE", "tokens-per-day": "BUDGET", "db": "PATH", "out": "DIR", "per-hour": "N", "per-day": "N", "max-concurrency": "N",
}

var helpFlagText = map[string]helpText{
	"apply":                    {"Back up and convert the file.", "备份并转换文件。", "バックアップ後に設定を変換します。"},
	"revision":                 {"Require the revision shown by the preview.", "仅转换预览时的文件版本。", "プレビュー時と同じファイルの場合のみ変換します。"},
	"all":                      {"", "遍历所有草稿页。", "すべての下書きページを取得します。"},
	"json":                     {"Write JSON.", "以 JSON 格式输出。", "JSON 形式で出力します。"},
	"md":                       {"Write Markdown.", "以 Markdown 格式输出。", "Markdown 形式で出力します。"},
	"v":                        {"Show verbose output.", "输出详细信息。", "詳細を出力します。"},
	"fresh":                    {"Start from scratch instead of resuming a saved checkpoint.", "忽略已保存的检查点，从头开始。", "保存済みチェックポイントを使わず、最初から実行します。"},
	"fs":                       {"Filesystem backend: local, git-tree, layerfs, or layerfs-strict.", "文件系统后端：local、git-tree、layerfs 或 layerfs-strict。", "ファイルシステムのバックエンド: local、git-tree、layerfs、layerfs-strict。"},
	"base":                     {"Base revision; without --head compare the working tree against merge-base(REV, HEAD).", "基准版本；省略 --head 时，将工作区与 merge-base(REV, HEAD) 比较。", "基準リビジョン。--head を省くと作業ツリーを merge-base(REV, HEAD) と比較します。"},
	"head":                     {"Head revision for reviewing committed changes only; requires --base.", "仅审查已提交变更的目标版本；须指定 --base。", "コミット済みの変更のみをレビューする対象リビジョン。--base が必要です。"},
	"layerfs-project":          {"External LayerFS project in STORE/PROJECT format.", "外部 LayerFS 项目。", "外部 LayerFS プロジェクト。"},
	"layerfs-branch":           {"External LayerFS branch.", "外部 LayerFS 分支。", "外部 LayerFS ブランチ。"},
	"layerfs-root":             {"External LayerFS home directory.", "外部 LayerFS 主目录。", "外部 LayerFS のホームディレクトリ。"},
	"model":                    {"Model ID to use for this review.", "指定模型 ID。", "使用するモデル ID を指定します。"},
	"effort":                   {"Reasoning effort: low, medium, or high.", "推理强度：low、medium 或 high。", "推論の強度: low、medium、high。"},
	"plan":                     {"Planning mode: survey or groups.", "规划模式：survey 或 groups。", "計画モード: survey または groups。"},
	"intensity":                {"Review intensity: light, medium, or heavy.", "审查强度：light、medium 或 heavy。", "レビューの強度: light、medium、heavy。"},
	"timeout":                  {"Active review time limit (e.g. 20m).", "审查运行的时间上限（如 20m）。", "レビューの実行時間の上限（例: 20m）。"},
	"review/timeout":           {"Active review time limit, excluding time waiting for a worker slot (e.g. 20m).", "审查运行的时间上限，不计等待执行槽位的时间（如 20m）。", "レビューの実行時間の上限。ワーカースロットの待機時間は含みません（例: 20m）。"},
	"queue":                    {"Queue the review and exit. Watched PRs follow the automatic posting rules.", "插队后退出。监控范围内的 PR 沿用自动发布规则。", "キューに登録して終了します。監視中の PR には自動投稿ルールが適用されます。"},
	"draft-only":               {"Keep the queued review local even when automatic posting is enabled.", "此次插队只保留本地草稿，即使已开启自动发布。", "自動投稿が有効でも今回のキュー実行はローカルの下書きに留めます。"},
	"full":                     {"Force a full review.", "强制执行完整审查。", "完全レビューを強制します。"},
	"drop":                     {"", "排除指定的问题 ID，以逗号分隔。", "除外する指摘の ID をカンマ区切りで指定します。"},
	"yes":                      {"", "跳过交互确认，直接发布。", "対話による確認を省略して公開します。"},
	"reconcile":                {"", "仅核对已有发布意图，不再次发布。", "既存の公開処理を照合し、再投稿は行いません。"},
	"jobs wait/timeout":        {"", "等待请求或单次执行的最长时间（如 10m）。", "リクエストまたは試行の待機時間の上限（例: 10m）。"},
	"web":                      {"", "在浏览器中通过隔离的临时 gh 流程登录。", "分離された一時的な gh フローでブラウザーから認証します。"},
	"token-stdin":              {"", "从标准输入读取个人访问令牌。", "標準入力から個人アクセストークンを読み取ります。"},
	"default":                  {"", "恢复使用默认 GitHub 凭据。", "既定の GitHub 認証情報に戻します。"},
	"preset":                   {"", "内置预设：openai、anthropic、deepseek、gemini。", "組み込みプリセット: openai、anthropic、deepseek、gemini。"},
	"url":                      {"", "供应商的 API 基础地址（如 https://api.example.com/v1）。", "プロバイダーの API ベース URL（例: https://api.example.com/v1）。"},
	"protocol":                 {"", "协议：auto、openai-chat、openai-responses 或 anthropic。", "プロトコル: auto、openai-chat、openai-responses、anthropic。"},
	"key-env":                  {"", "保存 API 密钥的环境变量名。", "API キーを格納した環境変数の名前。"},
	"key-stdin":                {"", "从标准输入读取 API 密钥并保存到系统凭据库。", "標準入力から API キーを読み取り、OS の資格情報ストアに保存します。"},
	"keep-key":                 {"", "在系统凭据库中保留 API 密钥。", "API キーを OS の資格情報ストアに残します。"},
	"replace":                  {"", "替换同名的现有配置。", "同名の既存設定を置き換えます。"},
	"providers add/model":      {"", "将指定模型设为此供应商的默认模型。", "指定モデルをこのプロバイダーの既定に設定します。"},
	"providers test/model":     {"", "使用指定模型快速检测系统提示和工具调用。", "指定モデルでシステムプロンプトとツール呼び出しを簡易確認します。"},
	"strategy":                 {"", "模型池路由策略：failover 或 round_robin。", "プールのルーティング戦略: failover または round_robin。"},
	"overflow":                 {"", "当前模型达到并发上限时，允许 Agent 使用池内其他模型启动。", "現在のモデルが同時実行の上限に達した場合、プール内の別モデルでエージェントを開始します。"},
	"set-default":              {"", "将全局默认模型设为 @<name>。", "全体の既定モデルを @<name> に設定します。"},
	"set":                      {"", "直接保存模型 ID 或 provider/model，无需列出模型。", "モデルを一覧表示せずにモデル ID または provider/model を保存します。"},
	"models/model":             {"", "为指定模型配置设置，不更改默认、仓库或作者选用的模型。", "既定・リポジトリ・作成者ごとのモデル選択は変えず、指定モデルの設定を変更します。"},
	"models/repo":              {"", "配置指定的仓库（owner/repo 或路径）。", "指定したリポジトリ（owner/repo またはパス）を設定します。"},
	"models/author":            {"", "配置指定的 GitHub 作者账号。", "指定した GitHub 作成者のログイン名を設定します。"},
	"filter":                   {"", "按不区分大小写的子字符串筛选模型。", "大文字・小文字を区別せず、部分一致でモデルを絞り込みます。"},
	"provider":                 {"", "仅列出指定供应商的模型。", "指定のプロバイダーのモデルに絞り込みます。"},
	"max-concurrency":          {"", "此模型的并发工作数上限（0 表示恢复为不限）。", "モデルの同時ワーカー数の上限（0 で無制限に戻します）。"},
	"watch":                    {"", "监控模式：include 或 exclude。", "監視モード: include または exclude。"},
	"repos set/model":          {"", "模型 ID 或 @pool；用 default 清除覆盖。", "モデル ID または @pool。default で上書きを解除します。"},
	"repos set/effort":         {"", "推理强度：low、medium、high；用 default 清除覆盖。", "推論の強度: low、medium、high。default で上書きを解除します。"},
	"repos set/intensity":      {"", "审查强度：light、medium、heavy；用 default 清除覆盖。", "レビューの強度: light、medium、heavy。default で上書きを解除します。"},
	"repos set/plan":           {"", "规划模式：survey、groups；用 default 清除覆盖。", "計画モード: survey、groups。default で上書きを解除します。"},
	"repos set/timeout":        {"", "审查运行超时（如 20m、0s）；用 default 清除覆盖。", "レビューの実行タイムアウト（例: 20m、0s）。default で上書きを解除します。"},
	"idle-timeout":             {"", "模型流的空闲超时，如 3m。", "モデルストリームのアイドルタイムアウト（例: 3m）。"},
	"repos set/idle-timeout":   {"", "模型流空闲超时（如 3m）；用 default 清除覆盖。", "モデルストリームのアイドルタイムアウト（例: 3m）。default で上書きを解除します。"},
	"language":                 {"", "审查语言：zh、en、ja；用 default 清除覆盖。", "レビュー言語: zh、en、ja。default で上書きを解除します。"},
	"tokens-per-day":           {"", "每日 token 预算（如 500k、2M、0、unlimited）。", "一日のトークン予算（例: 500k、2M、0、unlimited）。"},
	"repos set/tokens-per-day": {"", "每日 token 预算（如 500k、2M、0、unlimited、default）。", "一日のトークン予算（例: 500k、2M、0、unlimited、default）。"},
	"auto-review":              {"", "明确规则未决定时是否自动审查，可选 true/on、false/off 或 default/inherit。", "明示的なルールで決まらない場合の自動レビュー。true/on、false/off、default/inherit を指定します。"},
	"include-forks":            {"", "自动发现是否包含 Fork，可选 true/on、false/off 或 default/inherit。", "フォークを自動検出するかを on、off、inherit で指定します。"},
	"auto-post":                {"", "自动发布策略：true/on、false/off 或 default/inherit。", "自動公開の方針: true/on、false/off、default/inherit。"},
	"max-lines":                {"", "自动审查行数上限；用 unlimited 或 default 清除覆盖，继承上层限制。", "自動レビューの対象行数の上限。unlimited または default で上書きを解除し、上位の上限を継承します。"},
	"inline-min-severity":      {"", "生成行内评论的最低级别：critical、error、warning、info，none 仅发布总结。用 default 清除覆盖。", "行内コメントを付ける最低重大度: critical、error、warning、info。none で要約のみ投稿。default で上書きを解除します。"},
	"repo":                     {"", "仓库名称，格式为 owner/repo。", "owner/repo 形式のリポジトリ名。"},
	"path":                     {"", "本地仓库目录。", "ローカルリポジトリのディレクトリ。"},
	"author":                   {"", "PR 作者的 GitHub 登录名。", "PR 作成者の GitHub ログイン名。"},
	"role":                     {"", "PR 作者与仓库的关系（如 OWNER、MEMBER、CONTRIBUTOR）。", "PR 作成者とリポジトリの関係（例: OWNER、MEMBER、CONTRIBUTOR）。"},
	"me":                       {"", "评估 who 条件时使用的审查者登录名，默认 github.user。", "who 条件の評価に使うレビュアーのログイン名。既定は github.user。"},
	"requested":                {"", "假定 PR 已请求 --me 或 github.user 审查。", "--me または github.user にレビューが依頼されたものとして評価します。"},
	"per-hour":                 {"", "每小时自动审查次数上限（0 恢复默认）。", "一時間あたりの自動レビュー上限（0 で既定値に戻します）。"},
	"per-day":                  {"", "每日自动审查次数上限（0 恢复默认）。", "一日あたりの自動レビュー上限（0 で既定値に戻します）。"},
	"quick":                    {"", "跳过两次长提示词缓存探测，快速检查连通性。", "長いプロンプトを使うキャッシュの二重テストを省き、接続を簡易確認します。"},
	"db":                       {"", "以只读方式打开的旧版 SQLite 数据库。", "読み取り専用で開く旧形式の SQLite データベース。"},
	"out":                      {"", "目标状态目录，须为空或尚未创建。", "保存先の状態ディレクトリ。空か未作成である必要があります。"},
}

type helpLanguage int

const (
	helpEnglish helpLanguage = iota
	helpChinese
	helpJapanese
)

type helpText [3]string // English, Simplified Chinese, Japanese.

func cliHelpLanguage() helpLanguage {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("MARGO_UI_LANG"))) {
	case "zh":
		return helpChinese
	case "ja":
		return helpJapanese
	default:
		return helpEnglish
	}
}

type helpPage struct {
	args     string
	summary  helpText
	examples []string // Commands stay identical across languages.
	aliases  string   // Space-separated subcommand aliases.
	note     helpText
}

const requestExample = "0123456789abcdef0123456789abc"
const attemptExample = "0123456789abcdef01234"
const draftExample = "0123456789abcdef01234567"

var helpPages = map[string]helpPage{
	"version": {
		summary:  helpText{"Show the local CLI build without starting a service.", "显示本机 CLI 版本，无需启动服务。", "サービスを起動せずにローカル CLI のバージョンを表示します。"},
		examples: []string{"margo --version", "margo serve status"},
	},
	"review": {
		args:     "[options]",
		summary:  helpText{"Review local changes (the default command).", "审查本地变更（默认命令）。", "ローカルの変更をレビューします（既定のコマンド）。"},
		examples: []string{"margo review --json", "margo review --base main --head HEAD --md"},
		note: helpText{
			"By default, review compares staged, unstaged, and untracked changes against HEAD. Use --base REV to compare against the merge base, or --base REV --head REV to review committed changes. For external LayerFS, pair --layerfs-project with --layerfs-branch or with --base and --head.",
			"默认以 HEAD 为基准审查暂存、未暂存和未跟踪的变更。用 --base REV 改为与合并基点比较，或用 --base REV --head REV 审查已提交的变更。使用外部 LayerFS 时，--layerfs-project 须搭配 --layerfs-branch，或同时指定 --base 和 --head。",
			"既定では、ステージ済み・未ステージ・未追跡の変更を HEAD と比較します。--base REV はマージベースとの比較、--base REV --head REV はコミット済みの変更のレビューに使います。外部 LayerFS では --layerfs-project を --layerfs-branch、または --base と --head の組み合わせと併用します。",
		},
	},
	"pr": {
		args:     "<owner/repo#N | PR URL> [options]",
		summary:  helpText{"Review a GitHub pull request or queue it for the service.", "审查 GitHub 拉取请求，或将其加入服务队列。", "GitHub のプルリクエストをレビューするか、サービスのキューに追加します。"},
		examples: []string{`margo pr "owner/repo#42" --queue --draft-only --json`, `margo pr "owner/repo#42" --json`},
		note:     helpText{"Use the request_id from --queue --json with margo jobs wait. Watched PRs follow automatic posting rules. Add --draft-only to keep this queued result local. Foreground reviews and manual retries remain drafts. --fs=layerfs-strict cannot be combined with --queue.", "用 margo jobs wait 跟踪 --queue --json 返回的 request_id。监控范围内的 PR 沿用自动发布规则。加 --draft-only 只保留本地草稿。前台审查与手动重试仍保留为草稿。--fs=layerfs-strict 不能与 --queue 合用。", "--queue --json の request_id は margo jobs wait で追跡できます。監視中の PR には自動投稿ルールが適用されます。今回をローカルの下書きにするには --draft-only を指定します。フォアグラウンド実行と手動再試行は引き続き下書きです。--fs=layerfs-strict は --queue と併用できません。"},
	},
	"drafts": {
		args:     "[draft-id] [options]",
		summary:  helpText{"List or inspect review drafts.", "列出或查看审查草稿。", "レビュー下書きの一覧または詳細を表示します。"},
		examples: []string{"margo drafts --all --json", "margo drafts preview " + draftExample + " --json"},
	},
	"drafts preview": {
		args:     "<draft-id> [options]",
		summary:  helpText{"Preview what would be published, without posting.", "预览将发布的内容，不会实际发布。", "公開せずに、投稿予定の内容を確認します。"},
		examples: []string{"margo drafts preview " + draftExample + " --json"},
	},
	"post": {
		args:     "<draft-id> [options]",
		summary:  helpText{"Publish a review draft or reconcile a pending publish.", "发布审查草稿，或核对尚未确认的发布结果。", "レビュー下書きを公開するか、保留中の公開結果を照合します。"},
		examples: []string{"margo drafts preview " + draftExample + " --json", "margo post " + draftExample},
		note:     helpText{"Preview first. Publishing with --json requires --yes; use --reconcile to check an existing publish without posting again.", "请先预览。用 --json 发布时必须加 --yes；可用 --reconcile 核对已有发布，不会再次发布。", "先にプレビューしてください。--json で公開するには --yes が必要です。再投稿せずに公開結果を照合するには --reconcile を使います。"},
	},
	"discard": {
		args:     "<draft-id>",
		summary:  helpText{"Discard a review draft.", "丢弃审查草稿。", "レビューの下書きを破棄します。"},
		examples: []string{"margo discard " + draftExample},
	},
	"jobs": {
		args:     "[attempt-id | request-id] [options]",
		summary:  helpText{"Inspect requests and attempts, wait for results or retry an attempt.", "查询请求与执行记录，等待结果或重试。", "リクエストと試行を確認し、結果を待つか再試行します。"},
		examples: []string{"margo jobs --json", "margo jobs " + requestExample + " --json", "margo jobs wait " + attemptExample + " --timeout 10m --json"},
	},
	"jobs wait": {
		args:     "<attempt-id | request-id> [options]",
		summary:  helpText{"Wait for one attempt or follow a request through retries.", "等待单次执行，或按请求 ID 跟踪后续重试。", "1 回の試行の完了を待つか、リクエスト ID で再試行も追跡します。"},
		examples: []string{"margo jobs wait " + requestExample + " --timeout 2h --json", "margo jobs wait " + attemptExample + " --timeout 10m --json"},
		note:     helpText{"A timeout (exit 4) or Ctrl-C stops waiting without canceling the review. A request ID follows service restarts. An attempt ID always selects that one attempt.", "超时（退出码 4）或按 Ctrl-C 会停止等待，任务会继续运行。按请求 ID 等待可跨服务重启，按执行 ID 仅查询该次执行。", "タイムアウト（終了コード 4）または Ctrl-C で待機を終了しても、試行は継続します。リクエスト ID ならサービス再起動後も追跡し、試行 ID なら指定した試行だけを確認します。"},
	},
	"jobs retry": {
		args:     "<attempt-id> [options]",
		summary:  helpText{"Queue another attempt for the same review.", "将同一审查的新一次尝试加入队列。", "同じレビューの再試行をキューに追加します。"},
		examples: []string{"margo jobs retry " + attemptExample + " --fresh --json"},
	},
	"jobs discard": {
		summary: helpText{"This action was removed. Use margo discard <draft-id> to discard a draft.", "此操作已移除。请用 margo discard <draft-id> 丢弃草稿。", "この操作は廃止されました。下書きの破棄には margo discard <draft-id> を使います。"},
	},
	"gui": {
		summary: helpText{"Open the Margo desktop window.", "打开 Margo 桌面窗口。", "Margo のウィンドウを開きます。"},
		note: helpText{
			"Install margo-tray beside margo. The tray connects to a running service or starts its own. Closing the window hides it. Choose a quit option in the tray menu to stop or keep the service.",
			"请将 margo-tray 与 margo 放在同一目录。托盘会连接已运行的服务，或自行启动服务。关闭窗口会隐藏到托盘。退出时可在托盘菜单选择停止或保留服务。",
			"margo-tray を margo と同じ場所に配置してください。既存のサービスに接続するか、新しく開始します。ウィンドウを閉じるとトレイに格納されます。終了時はトレイメニューでサービスの停止または継続を選べます。",
		},
		examples: []string{"margo gui"},
	},
	"serve": {
		args:     "[status|stop|restart]",
		summary:  helpText{"Run, inspect, stop or restart the local review service.", "运行、检查、停止或重启本地审查服务。", "ローカルのレビューサービスを実行、確認、停止、再起動します。"},
		examples: []string{"margo serve status"},
		note:     helpText{"Pausing discovery in the tray stops polling for new PR work. The service and existing attempts keep running.", "在托盘中暂停发现会停止轮询新的 PR；服务和已有任务会继续运行。", "トレイで検出を一時停止すると、新しい PR のポーリングが止まります。サービスと既存の試行は継続します。"},
	},
	"serve status": {
		summary:  helpText{"Show service, polling, and queue status.", "显示服务、轮询和队列状态。", "サービス、ポーリング、キューの状態を表示します。"},
		examples: []string{"margo serve status"},
	},
	"serve stop": {
		summary:  helpText{"Stop the service and keep the review queue and compatible checkpoints.", "停止后台服务，保留审查队列和兼容的检查点。", "キューと互換性のあるチェックポイントを保持してサービスを停止します。"},
		note:     helpText{"The next review request can start the service again. Unfinished model calls may repeat.", "下一次审查请求可以重新启动服务，未完成的模型调用可能需要重跑。", "次のレビュー要求でサービスが起動し、未完了のモデル呼び出しが再実行される場合があります。"},
		examples: []string{"margo serve stop"},
	},
	"serve restart": {
		summary:  helpText{"Restart the service with this CLI build and resume compatible checkpoints.", "用当前 CLI 版本重启服务并从兼容的检查点续跑。", "現在の CLI でサービスを再起動し、互換性のあるチェックポイントから再開します。"},
		note:     helpText{"The queue and discovery setting are preserved. An unfinished model call may be repeated.", "保留队列和发现设置。尚未完成的模型调用可能会重跑。", "キューと検出設定は維持されます。完了していないモデル呼び出しは再実行される場合があります。"},
		examples: []string{"margo serve restart"},
	},
	"github": {
		args:     "[subcommand]",
		summary:  helpText{"Manage GitHub authentication and repository invitations.", "管理 GitHub 身份验证和仓库邀请。", "GitHub の認証とリポジトリへの招待を管理します。"},
		examples: []string{"margo github --json", "margo github login --web"},
		note:     helpText{"Default subcommand: status.", "默认子命令：status。", "既定のサブコマンド: status。"},
	},
	"github status": {
		args:     "[options]",
		summary:  helpText{"Show the active GitHub identity and stored accounts.", "查看当前 GitHub 身份和已保存的账号。", "現在の GitHub ユーザーと保存済みアカウントを表示します。"},
		examples: []string{"margo github status --json"},
	},
	"github login": {
		args:     "[options]",
		summary:  helpText{"Sign in with the browser or a token from stdin.", "通过浏览器登录，或从标准输入读取令牌。", "ブラウザーまたは標準入力から渡したトークンでログインします。"},
		examples: []string{"margo github login --web"},
	},
	"github import": {
		args:     "[login] [options]",
		summary:  helpText{"Import credentials from GitHub CLI (gh).", "从 GitHub CLI（gh）导入凭据。", "GitHub CLI (gh) から認証情報を取り込みます。"},
		examples: []string{"margo github import --json"},
	},
	"github use": {
		args:     "(<login> | --default) [options]",
		summary:  helpText{"Select a saved account or return to default credentials.", "选择已保存的账号，或恢复使用默认凭据。", "保存済みアカウントを選択するか、既定の認証情報に戻します。"},
		examples: []string{"margo github use --default --json"},
	},
	"github logout": {
		args:     "[login] [options]",
		aliases:  "remove rm",
		summary:  helpText{"Remove a saved GitHub account from Margo.", "从 Margo 移除已保存的 GitHub 账号。", "Margo から保存済みの GitHub アカウントを削除します。"},
		examples: []string{"margo github logout my-reviewer --json"},
	},
	"github accept": {
		args:     "<owner/repo> [options]",
		summary:  helpText{"Accept a repository invitation as the active reviewer.", "以当前审查者身份接受仓库邀请。", "現在のレビュアーとしてリポジトリへの招待を承諾します。"},
		examples: []string{"margo github accept owner/repo --json"},
	},
	"providers": {
		args:     "[subcommand]",
		summary:  helpText{"Manage model providers and their API credentials.", "管理模型供应商及其 API 凭据。", "モデルプロバイダーと API 認証情報を管理します。"},
		examples: []string{"margo providers list --json", "margo providers test openai"},
		note:     helpText{"Default subcommand: list.", "默认子命令：list。", "既定のサブコマンド: list。"},
	},
	"providers list": {
		args: "[options]", aliases: "ls",
		summary:  helpText{"List configured providers.", "列出已配置的供应商。", "設定済みのプロバイダーを一覧表示します。"},
		examples: []string{"margo providers list --json"},
	},
	"providers add": {
		args:     "[name] [options]",
		summary:  helpText{"Add a provider from a preset or a custom URL.", "按预设或自定义 URL 添加供应商。", "プリセットまたはカスタム URL からプロバイダーを追加します。"},
		examples: []string{"margo providers add --preset openai --key-env OPENAI_API_KEY"},
	},
	"providers remove": {
		args: "<name> [options]", aliases: "rm",
		summary:  helpText{"Remove a configured provider.", "移除已配置的供应商。", "設定済みのプロバイダーを削除します。"},
		examples: []string{"margo providers remove staging --keep-key"},
	},
	"providers set-key": {
		args:     "<name> [--key-stdin]",
		summary:  helpText{"Read an API key from stdin and save it to the OS credential store.", "从标准输入读取 API 密钥，并保存到系统凭据库。", "標準入力から API キーを読み取り、OS の資格情報ストアに保存します。"},
		examples: []string{`$env:OPENAI_API_KEY | margo providers set-key openai --key-stdin`},
	},
	"providers clear-key": {
		args:     "<name>",
		summary:  helpText{"Delete a provider's saved key from the OS credential store.", "从系统凭据库删除供应商保存的密钥。", "OS の資格情報ストアからプロバイダーの保存済みキーを削除します。"},
		examples: []string{"margo providers clear-key staging"},
	},
	"providers test": {
		args:     "[name] [options]",
		summary:  helpText{"Test connectivity for a model provider.", "测试模型供应商的连通性。", "モデルプロバイダーへの接続を確認します。"},
		examples: []string{"margo providers test openai"},
	},
	"pools": {
		args:     "[subcommand]",
		summary:  helpText{"Manage model pools and routing strategies.", "管理模型池和路由策略。", "モデルプールとルーティング戦略を管理します。"},
		examples: []string{"margo pools list --json"},
		note:     helpText{"Default subcommand: list.", "默认子命令：list。", "既定のサブコマンド: list。"},
	},
	"pools list": {
		args: "[options]", aliases: "ls",
		summary:  helpText{"List configured model pools.", "列出已配置的模型池。", "設定済みのモデルプールを一覧表示します。"},
		examples: []string{"margo pools list --json"},
	},
	"pools add": {
		args: "<name> <model>... [options]", aliases: "set",
		summary:  helpText{"Create a model pool or replace one with --replace.", "创建模型池；加 --replace 可替换已有模型池。", "モデルプールを作成します。既存のプールを置き換えるには --replace を指定します。"},
		examples: []string{"margo pools add fast openai/gpt-4.1-mini openai/gpt-4.1 --strategy failover"},
	},
	"pools remove": {
		args: "<name>", aliases: "rm",
		summary:  helpText{"Remove a model pool.", "移除模型池。", "モデルプールを削除します。"},
		examples: []string{"margo pools remove fast"},
	},
	"models": {
		args:     "[options]",
		summary:  helpText{"List available models or configure model settings.", "列出可用模型，或调整模型设置。", "利用可能なモデルの一覧を表示するか、モデル設定を変更します。"},
		examples: []string{"margo models --provider openai --json", "margo models --set openai/gpt-4.1-mini"},
	},
	"owners": {
		args:     "[subcommand]",
		summary:  helpText{"Manage defaults for repositories owned by a GitHub user or organization.", "管理 GitHub 用户或组织名下仓库的默认设置。", "GitHub ユーザーまたは組織が所有するリポジトリの既定値を管理します。"},
		examples: []string{"margo owners list --json", "margo help owners set"},
	},
	"owners list": {
		args: "[options]", aliases: "ls",
		summary:  helpText{"List owner overrides.", "列出用户或组织的覆盖设置。", "所有者ごとの上書き設定を一覧表示します。"},
		examples: []string{"margo owners list --json"},
	},
	"owners set": {
		args:     "<owner> <setting>...",
		summary:  helpText{"Set owner defaults without changing watch.owners.", "设置用户或组织的默认值，保留 watch.owners 监控名单。", "watch.owners を変更せずに所有者の既定値を設定します。"},
		examples: []string{"margo owners set acme --auto-review on --auto-post off", "margo owners set acme --include-forks inherit"},
		note:     helpText{"The daily budget is shared by all repositories under this owner.", "每日预算由该用户或组织名下的所有仓库共享。", "一日の予算はこの所有者の全リポジトリで共有します。"},
	},
	"owners clear": {
		args:     "<owner>",
		summary:  helpText{"Clear owner overrides and keep discovery and repository entries.", "清除用户或组织的覆盖设置，保留监控名单和仓库配置。", "所有者の上書き設定を解除し、監視リストとリポジトリ設定を維持します。"},
		examples: []string{"margo owners clear acme"},
	},
	"repos": {
		args:     "[subcommand]",
		summary:  helpText{"Manage per-repository review and watch settings.", "管理各仓库的审查和监控设置。", "リポジトリごとのレビューと監視設定を管理します。"},
		examples: []string{"margo repos list --json", "margo help repos set"},
		note:     helpText{"Default subcommand: list.", "默认子命令：list。", "既定のサブコマンド: list。"},
	},
	"repos list": {
		args: "[options]", aliases: "ls",
		summary:  helpText{"List repository overrides.", "列出仓库级覆盖设置。", "リポジトリごとの上書き設定を一覧表示します。"},
		examples: []string{"margo repos list --json"},
	},
	"repos set": {
		args:     "<owner/repo | path> <setting>...",
		summary:  helpText{"Set one or more repository overrides.", "为仓库设置一项或多项覆盖设置。", "リポジトリの上書き設定を一つ以上指定します。"},
		examples: []string{"margo repos set owner/repo --watch include --max-lines 500", "margo repos set . --inline-min-severity warning"},
	},
	"repos clear": {
		args:     "<owner/repo | path>",
		summary:  helpText{"Clear overrides for a repository.", "清除某个仓库的覆盖设置。", "指定したリポジトリの上書き設定を解除します。"},
		examples: []string{"margo repos clear owner/repo"},
	},
	"config": {
		args:     "<subcommand>",
		summary:  helpText{"Inspect configuration and adjust automatic review limits.", "检查配置并调整自动审查配额。", "設定の確認と自動レビュー上限の調整を行います。"},
		examples: []string{"margo config validate --json", "margo config explain --repo owner/repo --json"},
	},
	"config path": {
		summary:  helpText{"Print the configuration file path.", "显示配置文件路径。", "設定ファイルのパスを表示します。"},
		examples: []string{"margo config path"},
	},
	"config validate": {
		args:     "[options]",
		summary:  helpText{"Check the configuration for errors and warnings.", "检查配置中的错误和警告。", "設定にエラーや警告がないか確認します。"},
		examples: []string{"margo config validate --json"},
	},
	"config explain": {
		args:     "[options]",
		summary:  helpText{"Explain which review settings apply to a given context.", "说明在指定场景下哪些审查设置会生效。", "指定した条件で適用されるレビュー設定とその根拠を表示します。"},
		examples: []string{"margo config explain --repo owner/repo --author octocat --json"},
		note:     helpText{"Use --repo to inspect inherited owner defaults and --author for the PR author.", "用 --repo 查看仓库继承的所有者设置，用 --author 指定 PR 作者。", "--repo で所有者から継承した設定を確認し、--author で PR 作成者を指定します。"},
	},
	"config migrate": {
		args:     "[options]",
		summary:  helpText{"Preview a config upgrade. Use --apply to back up and convert the file.", "预览配置升级。使用 --apply 备份并转换文件。", "設定の移行をプレビューします。--apply でバックアップ後に変換します。"},
		examples: []string{"margo config migrate", "margo config migrate --apply"},
	},
	"config limits": {
		args:     "[options]",
		summary:  helpText{"Show or change global automatic review limits.", "查看或修改全局自动审查配额。", "自動レビューの全体上限を表示または変更します。"},
		examples: []string{"margo config limits --json", "margo config limits --tokens-per-day 500k"},
	},
	"doctor": {
		args:     "[model] [options]",
		summary:  helpText{"Check review environment, repository access, and model connectivity.", "检查审查环境、仓库权限和模型连通性。", "レビュー環境、リポジトリへのアクセス、モデルへの接続を確認します。"},
		examples: []string{"margo doctor --quick"},
	},
	"state-import": {
		args:     "--out DIR [options]",
		summary:  helpText{"Import legacy SQLite state into a separate directory.", "将旧版 SQLite 状态导入独立目录。", "旧形式の SQLite 状態を別のディレクトリに取り込みます。"},
		examples: []string{"margo state-import --db ./margo.db --out ./imported-state --json"},
		note:     helpText{"Omit --db to use margo.db in the current state directory.", "省略 --db 时，使用当前状态目录中的 margo.db。", "--db を省略すると、現在の状態ディレクトリにある margo.db を使用します。"},
	},
}
