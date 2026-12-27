package tray

import (
	"context"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/gh"
)

type accountForm struct {
	tokenOpen, confirm, importOpen bool
	token, action, login           string
}

func (a *App) uiLanguage(c *ui.Context) {
	a.mu.Lock()
	lang := a.uiLang
	a.mu.Unlock()
	fieldRow(c, a.T("set.uiLang"), "", func() {
		opts := append([]choice{{"", a.T("common.default")}}, a.choices("zh", "en", "ja")...)
		if selectChoice(c, a.T("set.uiLang"), &lang, opts) {
			a.mu.Lock()
			a.uiLang = lang
			a.lang = normalizeLanguage(fallback(lang, a.snap.Status.Language))
			a.mu.Unlock()
			a.prefs.update(func(p *Prefs) { p.Language = lang })
		}
	})
}

func (a *App) canCheckAccount() bool {
	return a.snap.Online && a.snap.Status.Readiness != api.DaemonRestarting &&
		!a.isBusy("github.action") && !a.isBusy("invitation") && a.currentAccount(a.snap.accountEpoch)
}

func (a *App) accountAction(action, login string) {
	if !a.canCheckAccount() {
		return
	}
	epoch := a.snap.accountEpoch
	g := &a.settings.github
	token := g.token
	g.token = ""
	var status api.GitHubAuthStatus
	a.do("github.action", func(ctx context.Context) error {
		var err error
		switch action {
		case "check":
			status, err = a.client.GitHubAuth(ctx, true, false)
		case "discover":
			status, err = a.client.GitHubAuth(ctx, false, true)
		case "web":
			status, err = a.client.StartGitHubWebLogin(ctx)
		case "cancel":
			status, err = a.client.CancelGitHubWebLogin(ctx, login)
		case "token":
			status, err = a.client.LoginGitHubToken(ctx, strings.TrimSpace(token))
		case "import":
			status, err = a.client.ImportDefaultGitHub(ctx, login)
		case "switch":
			status, err = a.client.SelectGitHubAccount(ctx, login)
		case "remove":
			status, err = a.client.DeleteGitHubAccount(ctx, login)
		}
		return err
	}, func(err error) {
		if err != nil {
			if epoch != a.snap.accountEpoch || !a.currentAccount(epoch) {
				return
			}
			if action == "token" {
				a.toast(a.T("gh.signFailed"))
			} else {
				a.toastErr(err)
			}
		} else if a.applyAccount(action, status, epoch) {
			switch action {
			case "discover":
				g.importOpen = true
			case "check":
				if status.IdentityError == "" && status.VerifiedLogin != "" {
					a.toast(a.Tf("gh.verified", status.VerifiedLogin))
				}
			case "web", "cancel":
			default:
				g.importOpen = false
				a.toast(a.T("common.done"))
			}
		}
		a.requestReload(func(r *reloadFlags) { r.auth = true; r.config = true; r.inventory = true })
	})
}

func (a *App) githubAccounts(c *ui.Context) {
	s := a.snap
	g := &a.settings.github
	available := a.canCheckAccount()
	locked := !available || a.cfg.dirty() || a.isBusy("config.save") || s.Auth.WebLogin.InProgress()
	ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(sp2).Padding(sp1, 0).Children(func() {
		ui.Text(c, a.T("gh.currentIdentity")).FontWeight(600)
		if login := a.identity(); login != "" {
			chip(c, "@"+login, toneNeutral)
		}
		ui.Spacer(c)
		if ui.Button(c, a.T("gh.verify")).Disabled(!available).Clicked() {
			a.accountAction("check", "")
		}
	})
	if s.AuthErr != nil {
		ui.Text(c, firstLine(errText(s.AuthErr))).TextColor(pal(c).Warning).FillWidth()
	}
	for _, account := range s.Auth.Accounts {
		ui.Row(c.Key(account.Login)).FillWidth().Gap(sp2).AlignItems(ui.Center).Padding(sp1, 0).Children(func() {
			ui.Text(c, "@"+account.Login).SingleLine().Grow(1)
			chip(c, account.Source, toneNeutral)
			if account.Active && s.Auth.IdentityError == "" && strings.EqualFold(account.Login, s.Auth.VerifiedLogin) {
				chip(c, a.T("gh.current"), toneSuccess)
			} else if ui.Button(c, a.T("gh.switch")).Disabled(locked).Clicked() {
				g.action, g.login, g.confirm = "switch", account.Login, true
			}
			if dangerButton(c, a.T("common.remove")).Disabled(locked).Clicked() {
				g.action, g.login, g.confirm = "remove", account.Login, true
			}
		})
		if account.KeyStoreError != "" {
			muted(c, account.KeyStoreError).FillWidth()
		}
	}
	if s.Auth.ConfiguredUser != "" {
		ui.Row(c).FillWidth().Padding(sp1, 0).Children(func() {
			if ui.Button(c, a.T("gh.default")).Disabled(locked).Clicked() {
				g.action, g.login, g.confirm = "switch", "", true
			}
		})
	}
}

func (a *App) githubConnect(c *ui.Context) {
	g := &a.settings.github
	auth := a.snap.Auth
	w := auth.WebLogin
	if w.InProgress() {
		ui.Column(c).FillWidth().Gap(sp2).Children(func() {
			ui.Text(c, a.T("gh.wait"))
			if w.UserCode != "" {
				ui.Text(c, w.UserCode).FontSize(fsTitle).Bold().Selectable()
				if ui.Button(c, a.T("gh.open")).Disabled(a.OpenURL == nil).Clicked() {
					c.WriteClipboard(w.UserCode)
					a.toastErr(a.OpenURL("https://github.com/login/device"))
				}
			}
			if ui.Button(c, a.T("common.cancel")).Disabled(!a.canCheckAccount()).Clicked() {
				a.accountAction("cancel", w.SessionID)
			}
		})
		return
	}
	if w.State == gh.WebLoginFailed && w.Error != "" {
		ui.Text(c, firstLine(w.Error)).TextColor(pal(c).Danger).FillWidth()
	}
	locked := a.cfg.dirty() || !a.canCheckAccount() || a.isBusy("config.save")
	if a.cfg.dirty() {
		muted(c, a.T("gh.saveFirst")).FillWidth()
	}
	ui.Row(c).FillWidth().Gap(sp2).Padding(sp2, 0).Children(func() {
		if ui.Button(c, a.T("gh.browser")).Disabled(locked || !auth.GHAvailable).Tooltip(a.T("gh.ghHint")).Clicked() {
			a.accountAction("web", "")
		}
		if ui.Button(c, a.T("gh.import")).Disabled(locked).Clicked() {
			a.frameHints.githubGH = true
			a.accountAction("discover", "")
		}
		if ui.Button(c, a.T("gh.token")).Disabled(locked).Clicked() {
			g.tokenOpen = true
		}
	})
	if g.importOpen {
		a.frameHints.githubGH = true
		if auth.DefaultGHError != "" {
			muted(c, auth.DefaultGHError).FillWidth()
		}
		if len(auth.DefaultGH) == 0 {
			muted(c, a.T("gh.noAccounts"))
		}
		for _, acct := range auth.DefaultGH {
			ui.Row(c.Key("import-" + acct.Login)).FillWidth().Gap(sp3).AlignItems(ui.Center).Children(func() {
				ui.Text(c, "@"+acct.Login).Grow(1)
				if ui.Button(c, a.T("gh.import")).Disabled(locked).Clicked() {
					g.action, g.login, g.confirm = "import", acct.Login, true
				}
			})
		}
		if ui.Button(c, a.T("common.close")).Clicked() {
			g.importOpen = false
		}
	}
}

func (a *App) accountDialogs(c *ui.Context) {
	g := &a.settings.github
	ui.Modal(c.Key("token"), &g.tokenOpen, func() {
		ui.Column(c).Width(440).Gap(sp3).Children(func() {
			ui.Text(c, a.T("gh.token")).FontSize(fsSection).Bold()
			ui.TextInput(c, &g.token).Password().FillWidth().Label("GitHub Token").Placeholder("GitHub Token")
			muted(c, a.T("gh.tokenHelp")).FillWidth()
			if a.dialogButtons(c, &g.tokenOpen, a.T("gh.login"), strings.TrimSpace(g.token) != "" && !a.cfg.dirty() && a.canCheckAccount(), false) {
				a.accountAction("token", "")
			}
		})
	})
	if !g.tokenOpen {
		g.token = ""
	}
	if !g.confirm {
		return
	}
	label := a.T("gh." + g.action)
	name := "@" + g.login
	if g.login == "" {
		name = a.T("common.default")
	}
	body := a.Tf("gh.change", name)
	if g.action == "remove" {
		body = a.Tf("gh.delete", name)
	}
	if confirm(c.Key("github-confirm"), a, &g.confirm, label, body, label, g.action == "remove") && !a.cfg.dirty() && a.snap.Online {
		a.accountAction(g.action, g.login)
	}
}

func init() {
	register(map[string]msg{
		"gh.accounts":        {"GitHub 账号", "GitHub accounts", "GitHub アカウント"},
		"gh.currentIdentity": {"当前身份", "Active identity", "現在のアカウント"},
		"gh.current":         {"当前账号", "Current", "使用中"},
		"gh.verify":          {"核实身份", "Verify identity", "本人確認"},
		"gh.verified":        {"已核实 @%s", "Verified @%s", "@%s を確認しました"},
		"gh.switch":          {"切换", "Switch", "切り替え"},
		"gh.default":         {"使用默认身份", "Use default identity", "既定のアカウントを使用"},
		"gh.remove":          {"移除账号", "Remove account", "アカウントを削除"},
		"gh.browser":         {"浏览器登录", "Browser sign-in", "ブラウザーでログイン"},
		"gh.import":          {"从 gh 导入", "Import from gh", "gh から取得"},
		"gh.token":           {"粘贴 Token", "Paste token", "トークンを貼り付け"},
		"gh.wait":            {"等待 GitHub 浏览器授权", "Waiting for GitHub authorization", "GitHub の認証待ち"},
		"gh.open":            {"复制验证码并打开 GitHub", "Copy code and open GitHub", "コードをコピーして GitHub を開く"},
		"gh.ghHint":          {"浏览器登录需要安装 GitHub CLI", "Browser sign-in requires GitHub CLI", "ブラウザーログインには GitHub CLI が必要です"},
		"gh.noAccounts":      {"未发现可导入的 gh 账号", "No gh accounts found", "gh アカウントがありません"},
		"gh.change":          {"使用 %s 作为审查身份？切换账号将停用自动发布。", "Use %s for reviews? Changing accounts disables automatic posting.", "%s を使用しますか？切り替えると自動公開は停止します。"},
		"gh.delete":          {"移除 %s 以及保存在本机的对应凭据？", "Remove %s and its saved credentials from this computer?", "%s とその保存済みの認証情報を削除しますか？"},
		"gh.login":           {"登录", "Sign in", "ログイン"},
		"gh.tokenHelp":       {"验证通过后，Token 会存入系统凭据库。切换账号将停用自动发布。", "After verification the token goes to the system credential store. Switching accounts disables automatic posting.", "確認後、トークンはシステムの資格情報に保存されます。アカウント変更時に自動公開は停止します。"},
		"gh.saveFirst":       {"切换账号前请先保存或放弃配置更改", "Save or discard edits before changing accounts", "アカウントを変える前に設定を保存または破棄してください"},
		"gh.signFailed":      {"登录失败，请检查 Token 和凭据库", "Sign-in failed. Check the token and credential store.", "認証情報またはトークンを確認してください"},
	})
}
