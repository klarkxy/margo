package tray

import (
	"context"
	"slices"
	"strings"

	"github.com/ELY-Open-Source/CrychicUI/button"
	cuiChoice "github.com/ELY-Open-Source/CrychicUI/choice"
	"github.com/ELY-Open-Source/CrychicUI/input"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/gh"
)

type accountForm struct {
	tokenOpen, confirm, importOpen bool
	token, action, login           string
}

func (a *App) uiLanguage() {
	opts := append([]choice{{"", a.T("common.default")}}, a.choices("zh", "en", "ja")...)
	labels := make([]string, len(opts))
	for i, item := range opts {
		labels[i] = item.label
	}
	labelFor := func(v string) string {
		for _, item := range opts {
			if item.value == v {
				return item.label
			}
		}
		return labels[0]
	}
	selSig := bindValue(a, func() string {
		a.mu.Lock()
		v := a.uiLang
		a.mu.Unlock()
		return labelFor(v)
	})
	fieldRow(a.T("set.uiLang"), "", func() {
		cuiChoice.Dropdown(a.T("set.uiLang"), labels, selSig).Style(grow1, s.MaxWidth(320)).OnChange(func() {
			idx := slices.Index(labels, selSig.Peek())
			if idx < 0 {
				return
			}
			lang := opts[idx].value
			a.mu.Lock()
			a.uiLang = lang
			a.lang = normalizeLanguage(fallback(lang, a.snap.Status.Language))
			a.mu.Unlock()
			a.prefs.update(func(p *Prefs) { p.Language = lang })
			a.bump()
		})
	})
}

func (a *App) canCheckAccount() bool {
	return a.snap.Online && !a.snap.Status.Draining() &&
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

func (a *App) githubAccounts() {
	g := &a.settings.github

	ui.Row().Style(fillW, s.Align(s.Center), s.Gap(sp2), s.Padding(sp1, 0)).Children(func() {
		ui.Text(a.T("gh.currentIdentity")).Style(s.FontWeight(s.Semibold))
		ui.Show(func() bool { a.watch(); return a.identity() != "" }, func() {
			chip(func() string { a.watch(); return "@" + a.identity() }, toneNeutral)
		})
		ui.Spacer()
		button.Outline(a.T("gh.verify"), func() {
			a.accountAction("check", "")
		}).Disabled(func() bool {
			a.watch()
			return !a.canCheckAccount()
		})
	})

	ui.Show(func() bool { a.watch(); return a.snap.AuthErr != nil }, func() {
		ui.Text(func() string {
			a.watch()
			if a.snap.AuthErr != nil {
				return firstLine(errText(a.snap.AuthErr))
			}
			return ""
		}).Style(s.TextColor(s.Palette.Warning), fillW)
	})

	ui.Dynamic(func() {
		a.watch()
		snap := a.snap
		available := a.canCheckAccount()
		locked := !available || a.cfg.dirty() || a.isBusy("config.save") || snap.Auth.WebLogin.InProgress()
		ui.Column().Style(fillW).Children(func() {
			for _, account := range snap.Auth.Accounts {
				acct := account
				ui.Row().Key(acct.Login).Style(fillW, s.Gap(sp2), s.Align(s.Center), s.Padding(sp1, 0)).Children(func() {
					ui.Text("@"+acct.Login).Style(s.SingleLine(true), grow1)
					chip(acct.Source, toneNeutral)
					if acct.Active && snap.Auth.IdentityError == "" && strings.EqualFold(acct.Login, snap.Auth.VerifiedLogin) {
						chip(a.T("gh.current"), toneSuccess)
					} else {
						button.Outline(a.T("gh.switch"), func() {
							g.action, g.login, g.confirm = "switch", acct.Login, true
							a.bump()
						}).Disabled(locked)
					}
					dangerButton(a.T("common.remove"), func() {
						g.action, g.login, g.confirm = "remove", acct.Login, true
						a.bump()
					}).Disabled(locked)
				})
				if acct.KeyStoreError != "" {
					muted(acct.KeyStoreError).Style(fillW)
				}
			}
			if snap.Auth.ConfiguredUser != "" {
				ui.Row().Style(fillW, s.Padding(sp1, 0)).Children(func() {
					button.Outline(a.T("gh.default"), func() {
						g.action, g.login, g.confirm = "switch", "", true
						a.bump()
					}).Disabled(locked)
				})
			}
		})
	})
}

func (a *App) githubConnect() {
	g := &a.settings.github
	c := ui.Current()

	ui.Effect(func() {
		a.watch()
		a.setHint(func(h *fetchHints) { h.githubGH = g.importOpen })
	})

	ui.Show(func() bool {
		a.watch()
		return a.snap.Auth.WebLogin.InProgress()
	}, func() {
		ui.Column().Style(fillW, s.Gap(sp2)).Children(func() {
			ui.Text(a.T("gh.wait"))
			ui.Show(func() bool { a.watch(); return a.snap.Auth.WebLogin.UserCode != "" }, func() {
				ui.Text(func() string { a.watch(); return a.snap.Auth.WebLogin.UserCode }).
					Style(s.FontSize(fsTitle), s.FontWeight(s.Bold)).Selectable()
				button.Outline(a.T("gh.open"), func() {
					c.WriteClipboard(a.snap.Auth.WebLogin.UserCode)
					if a.OpenURL != nil {
						a.toastErr(a.OpenURL("https://github.com/login/device"))
					}
				}).Disabled(a.OpenURL == nil)
			})
			button.Outline(a.T("common.cancel"), func() {
				a.accountAction("cancel", a.snap.Auth.WebLogin.SessionID)
			}).Disabled(func() bool { a.watch(); return !a.canCheckAccount() })
		})
	}, func() {
		locked := func() bool {
			a.watch()
			return a.cfg.dirty() || !a.canCheckAccount() || a.isBusy("config.save")
		}
		ui.Column().Style(fillW, s.Gap(sp1)).Children(func() {
			ui.Show(func() bool {
				a.watch()
				w := a.snap.Auth.WebLogin
				return w.State == gh.WebLoginFailed && w.Error != ""
			}, func() {
				ui.Text(func() string {
					a.watch()
					return firstLine(a.snap.Auth.WebLogin.Error)
				}).Style(s.TextColor(colDangerInk), fillW)
			})
			ui.Show(func() bool { a.watch(); return a.cfg.dirty() }, func() {
				muted(a.T("gh.saveFirst")).Style(fillW)
			})
			ui.Row().Style(fillW, s.Gap(sp2), s.Padding(sp2, 0)).Children(func() {
				button.Outline(a.T("gh.browser"), func() {
					a.accountAction("web", "")
				}).Disabled(func() bool {
					return locked() || !a.snap.Auth.GHAvailable
				}).Tooltip(a.T("gh.ghHint"))
				button.Outline(a.T("gh.import"), func() {
					a.setHint(func(h *fetchHints) { h.githubGH = true })
					a.accountAction("discover", "")
				}).Disabled(locked)
				button.Outline(a.T("gh.token"), func() {
					g.tokenOpen = true
					a.bump()
				}).Disabled(locked)
			})
			ui.Show(func() bool { a.watch(); return g.importOpen }, func() {
				ui.Dynamic(func() {
					a.watch()
					auth := a.snap.Auth
					isLocked := a.cfg.dirty() || !a.canCheckAccount() || a.isBusy("config.save")
					ui.Column().Style(fillW, s.Gap(sp1)).Children(func() {
						if auth.DefaultGHError != "" {
							muted(auth.DefaultGHError).Style(fillW)
						}
						if len(auth.DefaultGH) == 0 {
							muted(a.T("gh.noAccounts"))
						}
						for _, acct := range auth.DefaultGH {
							login := acct.Login
							ui.Row().Key("import-"+login).Style(fillW, s.Gap(sp3), s.Align(s.Center)).Children(func() {
								ui.Text("@" + login).Style(grow1)
								button.Outline(a.T("gh.import"), func() {
									g.action, g.login, g.confirm = "import", login, true
									a.bump()
								}).Disabled(isLocked)
							})
						}
						button.Outline(a.T("common.close"), func() {
							g.importOpen = false
							a.bump()
						})
					})
				})
			})
		})
	})
}

func (a *App) accountDialogs() {
	g := &a.settings.github

	tokenOpenSig := bindSignal(a, &g.tokenOpen)
	ui.Watch(tokenOpenSig.Get, func(v, prev bool) {
		if !v && prev {
			g.tokenOpen = false
			g.token = ""
			a.bump()
		}
	})
	tokenSig := bindSignal(a, &g.token)

	ui.Dialog(tokenOpenSig, func(panel ui.Element) {
		panel.Style(s.Width(480))
		ui.Column().Style(fillW, s.Gap(sp3)).Children(func() {
			ui.Text(a.T("gh.token")).Style(s.FontSize(fsSection), s.FontWeight(s.Bold))
			input.PasswordField("GitHub Token", tokenSig, input.PasswordFieldOptions{
				Placeholder: "GitHub Token",
			}).Style(fillW).OnChange(func() {
				g.token = tokenSig.Peek()
				a.bump()
			})
			muted(a.T("gh.tokenHelp")).Style(fillW)
			ui.Row().Style(fillW, s.Justify(s.End), s.Align(s.Center), s.Gap(sp2), s.Margin(sp2, 0, 0, 0)).Children(func() {
				button.Ghost(a.T("common.cancel"), func() {
					g.tokenOpen = false
					g.token = ""
					a.bump()
				})
				primaryButton(a.T("gh.login"), func() {
					g.tokenOpen = false
					a.accountAction("token", "")
					a.bump()
				}).Disabled(func() bool {
					a.watch()
					return !(strings.TrimSpace(g.token) != "" && !a.cfg.dirty() && a.canCheckAccount())
				})
			})
		})
	})

	confirmDynamic(
		a,
		&g.confirm,
		func() string { return a.T("gh." + g.action) },
		func() string {
			name := "@" + g.login
			if g.login == "" {
				name = a.T("common.default")
			}
			if g.action == "remove" {
				return a.Tf("gh.delete", name)
			}
			return a.Tf("gh.change", name)
		},
		func() string { return a.T("gh." + g.action) },
		func() bool { return g.action == "remove" },
		func() {
			if !a.cfg.dirty() && a.snap.Online {
				a.accountAction(g.action, g.login)
			}
		},
	)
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
