package tray

import (
	"slices"
	"strconv"
	"strings"

	cuiChoice "github.com/ELY-Open-Source/CrychicUI/choice"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/layerfs"
	"github.com/klarkxy/margo/internal/store"
)

// Search captions only. Never add the configured executable or its arguments.
const (
	fsBackendSearchKeys = "set.backend fs.backend set.fs.intro set.fs.localTitle set.fs.localDesc set.fs.gitTreeTitle set.fs.gitTreeDesc set.fs.layerfsTitle set.fs.layerfsDesc opt.local opt.git-tree opt.layerfs"
	layerFSFieldKeys    = "set.layerfs.root set.layerfs.wsl_distro set.layerfs.sync_timeout set.layerfs.call_timeout set.layerfs.command set.layerfs.args"
)

type fsBackendOption struct {
	value, title, desc string
}

var fsBackendOptions = []fsBackendOption{
	{"local", "set.fs.localTitle", "set.fs.localDesc"},
	{"git-tree", "set.fs.gitTreeTitle", "set.fs.gitTreeDesc"},
	{"layerfs", "set.fs.layerfsTitle", "set.fs.layerfsDesc"},
}

func (a *App) fsBackendSummary(backend string) string {
	effective := fallback(backend, store.DefaultFSBackend)
	if _, ok := catalog["opt."+effective]; ok {
		return a.T("opt." + effective)
	}
	return effective
}

func (a *App) fsBackendField() {
	fs := &a.cfg.work.FS
	selected := bindValue(a, func() string { return fallback(fs.Backend, store.DefaultFSBackend) })
	pick := func() {
		if next := selected.Peek(); next != fallback(fs.Backend, store.DefaultFSBackend) {
			a.changeSetting(func() { fs.Backend = next })
		}
	}
	ui.Column().Style(fillW, s.Gap(sp2), s.Padding(sp1, 0, sp2, 0)).Children(func() {
		muted(a.T("set.fs.intro")).Style(fillW)
		ui.RadioGroup(func() {
			for _, opt := range fsBackendOptions {
				cuiChoice.OptionCard(a.T(opt.title), a.T(opt.desc), opt.value, selected).OnChange(pick)
			}
		}).Label(a.T("set.backend")).Style(fillW, s.Gap(sp2))
	})
}

func hasLayerFSOptions(c layerfs.Config) bool {
	return c.Root != "" || c.WSLDistro != "" || c.SyncTimeout != "" || c.CallTimeout != "" ||
		c.Command != "" || len(c.Args) != 0
}

func (a *App) layerFSFields() {
	fs := &a.cfg.work.FS
	ui.Show(func() bool {
		a.watch()
		// Keep the last override mounted until clearing it has committed on blur.
		return fs.Backend == "layerfs" || hasLayerFSOptions(fs.LayerFS) || hasLayerFSOptions(a.cfg.base.FS.LayerFS)
	}, func() {
		c := &fs.LayerFS
		sectionTitle(a.T("set.layerfs.title"), nil)
		optText(a, "set.layerfs.root", a.T("set.layerfs.root"), a.T("set.layerfs.rootHint"), &c.Root, "")
		optText(a, "set.layerfs.wsl_distro", a.T("set.layerfs.wsl_distro"), a.T("set.layerfs.wslHint"), &c.WSLDistro, "")
		optText(a, "set.layerfs.sync_timeout", a.T("set.layerfs.sync_timeout"), a.T("field.duration"), &c.SyncTimeout, "60s")
		optText(a, "set.layerfs.call_timeout", a.T("set.layerfs.call_timeout"), a.T("field.duration"), &c.CallTimeout, "15s")

		var open bool
		var edit layerFSProgramEdit
		fieldRow(a.T("set.layerfs.command"), "", func() {
			muted(func() string {
				a.watch()
				if c.Command != "" || len(c.Args) != 0 {
					return a.T("set.layerfs.custom")
				}
				return a.T("common.default")
			})
			actionButton(a.T("set.layerfs.edit"), func() {
				edit = newLayerFSProgramEdit(*c, a.snap.accountEpoch)
				open = true
				a.bump()
			})
		})
		ui.Watch(func() bool { a.watch(); return open }, func(now, prev bool) {
			if prev && !now {
				edit = layerFSProgramEdit{}
			}
		})
		a.formDialog(a.T("set.layerfs.edit"), &open, func() {
			edit.fields(a)
		}, a.T("common.done"), func() bool {
			return edit.canApply(a)
		}, func() {
			// formDialog applies this one change through the normal config writer.
			if edit.canApply(a) {
				c.Command, c.Args = edit.next.Command, slices.Clone(edit.next.Args)
			}
		})
	})
}

// Only the command pair belongs to this dialog. Neither typing nor losing
// focus may put a partial edit into the draft used by other settings.
type layerFSProgramEdit struct {
	original, next layerfs.Config
	epoch          uint64
	argsGen        uint64
	approved       bool
}

func newLayerFSProgramEdit(c layerfs.Config, epoch uint64) layerFSProgramEdit {
	return layerFSProgramEdit{
		original: layerfs.Config{Command: c.Command, Args: slices.Clone(c.Args)},
		next:     layerfs.Config{Command: c.Command, Args: slices.Clone(c.Args)},
		epoch:    epoch,
	}
}

func (e *layerFSProgramEdit) matchesOriginal(c layerfs.Config) bool {
	return c.Command == e.original.Command && slices.Equal(c.Args, e.original.Args)
}

func (e *layerFSProgramEdit) issue(a *App) string {
	if a.snap.accountEpoch != e.epoch || !a.currentAccount(e.epoch) || a.snap.accountPending ||
		a.cfg.remoteRev != "" || !e.matchesOriginal(a.cfg.work.FS.LayerFS) {
		return "set.layerfs.stale"
	}
	if len(e.next.Args) > 0 && strings.TrimSpace(e.next.Command) == "" {
		return "set.layerfs.missing"
	}
	// Validate in memory. Do not probe the program or echo validation details.
	if len(store.ValidateConfigDraft(store.Config{FS: store.FSConfig{LayerFS: e.next}})) != 0 {
		return "set.layerfs.invalid"
	}
	return ""
}

func (e *layerFSProgramEdit) canApply(a *App) bool {
	return e.approved && !e.matchesOriginal(e.next) && e.issue(a) == ""
}

func (e *layerFSProgramEdit) fields(a *App) {
	ui.Text(a.T("set.layerfs.risk")).Style(fillW, s.Padding(sp2, sp3), s.Radius(radius),
		s.Background(colWarningSoft), s.TextColor(s.Palette.Text))
	reveal := ui.NewSignal(false)
	approved := bindSignal(a, &e.approved)
	changed := func() {
		e.approved = false
		a.bump()
	}
	// A native secure input keeps values out of clipboard and accessibility
	// text until the user explicitly reveals them for this dialog only.
	input := func(key, label, placeholder string, value *string) {
		sig := bindSignal(a, value)
		ui.TextInput(sig).Password(func() bool { return !reveal.Get() }).Placeholder(placeholder).
			Key(key).Label(label).Style(grow1)
		// Undo and redo update the signal without firing OnChange. A reset or
		// reorder already updated the draft before bindSignal mirrors it here.
		ui.Watch(sig.Get, func(v, _ string) {
			if v != *value {
				*value = v
				changed()
			}
		})
	}
	fieldRow(a.T("set.layerfs.command"), "", func() {
		input("set.layerfs.command", a.T("set.layerfs.command"), a.T("common.default"), &e.next.Command)
	})
	fieldRow(a.T("set.layerfs.args"), "", func() {
		actionButton(a.T("set.layerfs.add"), func() {
			e.next.Args = append(e.next.Args, "")
			changed()
		})
	})
	// Each row represents exactly one argument, including an empty string.
	// Rebuild argument inputs when order changes so undo history never crosses rows.
	type argsKey struct {
		n   int
		gen uint64
	}
	ui.DynamicOn(func() argsKey { a.watch(); return argsKey{len(e.next.Args), e.argsGen} }, func(k argsKey) {
		n := k.n
		for i := range n {
			label := a.Tf("set.layerfs.arg", i+1)
			fieldRow(label, "", func() {
				input("set.layerfs.args."+strconv.Itoa(i), label, a.T("set.layerfs.empty"), &e.next.Args[i])
				plainIcon(a.Tf("set.layerfs.up", i+1), "chevron-up", func() {
					moveItem(e.next.Args, i, i-1)
					e.argsGen++
					changed()
				}).Disabled(i == 0)
				plainIcon(a.Tf("set.layerfs.down", i+1), "chevron-down", func() {
					moveItem(e.next.Args, i, i+1)
					e.argsGen++
					changed()
				}).Disabled(i+1 == n)
				plainIcon(a.Tf("set.layerfs.remove", i+1), "x", func() {
					e.next.Args = slices.Delete(e.next.Args, i, i+1)
					e.argsGen++
					changed()
				})
			})
		}
	})
	ui.Row().Style(fillW, s.Align(s.Center), s.Justify(s.SpaceBetween), s.Gap(sp2)).Children(func() {
		cuiChoice.Check(a.T("set.layerfs.reveal"), reveal)
		ghostButton(a.T("set.layerfs.reset"), func() {
			e.next.Command, e.next.Args = "", nil
			e.argsGen++
			changed()
		})
	})
	ui.DynamicOn(func() string { a.watch(); return e.issue(a) }, func(issue string) {
		if issue != "" {
			ui.Text(a.T(issue)).Style(fillW, s.TextColor(colDangerInk))
		}
	})
	cuiChoice.Check(a.T("set.layerfs.consent"), approved).OnChange(func() {
		e.approved = approved.Peek()
		a.bump()
	}).Disabled(func() bool {
		a.watch()
		return e.matchesOriginal(e.next) || e.issue(a) != ""
	})
}

func init() {
	register(map[string]msg{
		"pr.fsFallback.asset_batch":     {"资源文件过多", "Large asset batch", "大量のアセット"},
		"pr.fsFallback.cooldown":        {"同步冷却中", "Sync cooldown", "同期待機中"},
		"pr.fsFallback.unavailable":     {"后端不可用", "Backend unavailable", "利用不可"},
		"pr.fsFallback.sync_timeout":    {"同步超时", "Sync timeout", "同期タイムアウト"},
		"pr.fsFallback.call_timeout":    {"调用超时", "Call timeout", "呼び出しタイムアウト"},
		"pr.fsFallback.lock_wait":       {"锁等待超时", "Lock timeout", "ロック待機タイムアウト"},
		"pr.fsFallback.caller_deadline": {"请求超时", "Request timeout", "要求タイムアウト"},
		"pr.fsReused":                   {"工作树已复用", "Reused worktree", "作業ツリー再利用"},
		"pr.fsSummary":                  {"文件系统 %s · 准备 %d ms · 读取 %d · 搜索 %d · 对象命中 %d/%d", "Filesystem %s · Setup %d ms · Reads %d · Searches %d · Blob hits %d/%d", "ファイルシステム %s · 準備 %d ms · 読取 %d · 検索 %d · オブジェクトヒット %d/%d"},
		"set.fs.intro":                  {"选择审查时读取仓库文件的方式。除 local 外，后端探测或运行时异常时会自动回退。", "Choose how Margo reads repository files during reviews. Non-local backends automatically fall back if probing or reading fails.", "レビュー時にリポジトリのファイルを読み取る方法を選びます。local 以外は検出や読み取りに失敗すると自動でフォールバックします。"},
		"set.fs.localTitle":             {"本地", "Local", "ローカル"},
		"set.fs.localDesc":              {"直接读取现有工作区。审查提交时复用独立的 Git 工作树。", "Read local changes in place. Reuse dedicated Git worktrees for committed revisions.", "ローカル変更を直接読み取り、コミットには専用の Git 作業ツリーを再利用します。"},
		"set.fs.gitTreeTitle":           {"git-tree（默认）", "git-tree (default)", "git-tree（既定）"},
		"set.fs.gitTreeDesc":            {"直接从 Git 对象库读取已提交文件树，不在磁盘创建分离式 Worktree，减少磁盘占用与 I/O；适用于提交区间、PR 与后台服务，异常时自动回退到本地。", "Reads committed file trees directly from the Git object database without creating detached worktrees on disk, reducing disk usage and I/O for commit ranges, PRs, and service reviews. Falls back to local on error.", "Git オブジェクト DB からコミット済みツリーを直接読み取り、ディスクに分離 Worktree を作らず I/O を抑えます。コミット範囲・PR・サービスレビュー向けで、障害時はローカルにフォールバックします。"},
		"set.fs.layerfsTitle":           {"LayerFS（冻结快照）", "LayerFS (frozen snapshots)", "LayerFS（凍結スナップショット）"},
		"set.fs.layerfsDesc":            {"已提交版本使用 LayerFS 快照，失败时依次尝试 git-tree 和本地。Windows 默认使用 WSL2。", "Use LayerFS snapshots for commits, then git-tree and local on failure. Windows uses WSL2 by default.", "コミットは LayerFS を使い、失敗時は git-tree、ローカルの順に試します。Windows では既定で WSL2 を使います。"},
		"set.backendHelp":               {"默认直接读取 Git 对象。local 复用工作树，layerfs 使用快照。", "Read Git objects by default. Local reuses worktrees. LayerFS uses snapshots.", "既定は Git オブジェクト。local は作業ツリーを再利用し、layerfs はスナップショットを使います。"},
		"set.layerfs.title":             {"LayerFS", "LayerFS", "LayerFS"},
		"set.layerfs.root":              {"根目录", "Root directory", "ルートディレクトリ"},
		"set.layerfs.rootHint":          {"使用 Windows 默认命令时，请填写 WSL 2 中 /mnt 之外的 Linux 绝对路径。", "With the default Windows command, use an absolute Linux path outside /mnt in WSL 2.", "Windows の既定コマンドでは、WSL 2 内の /mnt 配下を除く Linux の絶対パスを指定します。"},
		"set.layerfs.wsl_distro":        {"WSL 发行版", "WSL distribution", "WSL ディストロ"},
		"set.layerfs.wslHint":           {"仅在 Windows 默认命令下用于选择 WSL 发行版（留空使用默认发行版）；修改此项也会改变托管快照的缓存标识。", "Selects the WSL distribution for the default Windows command (blank uses default); changing it also changes the managed snapshot cache key.", "Windows の既定コマンドでのみ WSL ディストリビューション選択に使われます（空欄で既定値）。変更すると管理スナップショットのキャッシュ識別子も変わります。"},
		"set.layerfs.sync_timeout":      {"同步超时", "Sync timeout", "同期タイムアウト"},
		"set.layerfs.call_timeout":      {"调用超时", "Call timeout", "呼出タイムアウト"},
		"set.layerfs.command":           {"外部命令", "External command", "外部コマンド"},
		"set.layerfs.args":              {"命令参数", "Arguments", "引数"},
		"set.layerfs.custom":            {"已自定义", "Custom", "カスタム"},
		"set.layerfs.edit":              {"编辑命令和参数", "Edit command and arguments", "コマンドと引数を編集"},
		"set.layerfs.risk":              {"使用 LayerFS 时，Margo 会以服务权限运行指定程序。命令和参数以明文保存，请勿输入密钥。", "Margo runs this program with service permissions when using LayerFS. Commands and arguments are stored in plain text. Do not enter secrets.", "LayerFS の使用時に Margo はサービスの権限でプログラムを実行します。コマンドと引数は平文で保存されるため、秘密情報を入力しないでください。"},
		"set.layerfs.arg":               {"参数 %d", "Argument %d", "引数 %d"},
		"set.layerfs.add":               {"添加参数", "Add argument", "引数を追加"},
		"set.layerfs.empty":             {"空字符串", "Empty string", "空文字列"},
		"set.layerfs.up":                {"上移参数 %d", "Move argument %d up", "引数 %d を上へ"},
		"set.layerfs.down":              {"下移参数 %d", "Move argument %d down", "引数 %d を下へ"},
		"set.layerfs.remove":            {"移除参数 %d", "Remove argument %d", "引数 %d を削除"},
		"set.layerfs.reveal":            {"显示命令和参数", "Show command and arguments", "コマンドと引数を表示"},
		"set.layerfs.reset":             {"恢复默认命令", "Restore default command", "既定のコマンドに戻す"},
		"set.layerfs.consent":           {"我允许 Margo 使用这组命令和参数", "I authorize Margo to use this command and its arguments", "このコマンドと引数の使用を Margo に許可します"},
		"set.layerfs.missing":           {"使用参数时必须指定命令。", "Specify a command to use arguments.", "引数を使用するにはコマンドを指定してください。"},
		"set.layerfs.invalid":           {"命令不能全为空白。命令和参数不能包含换行符或空字符。", "The command cannot be whitespace only. Remove line breaks and NUL characters from the command and arguments.", "空白のみのコマンドは使用できません。コマンドと引数から改行と NUL 文字を削除してください。"},
		"set.layerfs.stale":             {"配置或账号已更改，请重新打开编辑窗口。", "Settings or account changed. Reopen the editor.", "設定またはアカウントが変更されました。編集画面を開き直してください。"},
	})
}
