package tray

import (
	"fmt"

	"github.com/egoist/mygo/ui"
)

type settingsPage struct {
	jump                       string
	statusOpen, alertsExpanded bool
	github                     accountForm
}

func (a *App) settingsView(c *ui.Context) {
	s := &a.settings
	p := pal(c)
	if !a.cfg.loaded {
		msg := a.T("common.loading")
		if a.snap.ConfigErr != nil {
			msg = firstLine(errText(a.snap.ConfigErr))
		}
		emptyState(c, a.T("nav.settings"), msg)
		return
	}
	pageHeader(c, a.T("nav.settings"), func() {
		if ui.Button(c, a.T("set.openAssistant")).Clicked() {
			a.openAssistant("")
		}
	})

	jump := s.jump
	if jump == "general" {
		jump = "about"
	}

	ui.Scroll(c.Key("settings-body")).Grow(1).FillWidth().Children(func() {
		ui.Column(c).FillWidth().AlignItems(ui.Center).Padding(0, sp5, sp5, sp5).Children(func() {
			ui.Column(c).FillWidth().MaxWidth(760).Gap(sp4).Children(func() {
				cfg := &a.cfg.work

				// 1. Gateway providers, default model and pools.
				a.settingsCard(c, "models", a.T("set.models"), a.T("set.modelsDesc"), jump == "models", func() {
					a.modelField(c, "settings.model", a.T("set.defaultModel"), &cfg.Model, "")
					a.providersView(c)
					a.poolsView(c)
				})

				// 2. GitHub accounts (credentials live in OS keyring, never in chat).
				a.settingsCard(c, "github", a.T("set.github"), a.T("set.githubDesc"), jump == "github", func() {
					a.githubAccounts(c)
					a.githubConnect(c)
					if a.cfg.base.AnyAutoPostEnabled() {
						ui.Row(c).FillWidth().Gap(sp3).Padding(sp2+2, sp3).Margin(sp2, 0, 0, 0).
							Radius(radius).Background(p.WarningSoft).AlignItems(ui.Center).Children(func() {
							dot(c, toneWarning)
							ui.Text(c, a.T("set.autoActive")).FontSize(fsSmall).TextColor(p.Warning).Grow(1)
							if dangerButton(c, a.T("set.stopAuto")).Disabled(!a.configReady()).Clicked() {
								a.disablePosting()
							}
						})
					}
				})

				// 3. Local display preferences and diagnostics.
				a.settingsCard(c, "about", a.T("set.general"), "", jump == "about", func() {
					a.uiLanguage(c)
					fieldRow(c, a.T("set.theme"), "", func() {
						mode := a.theme
						if ui.Segmented(c, &mode, a.T("set.system"), a.T("set.light"), a.T("set.dark")).Label(a.T("set.theme")).Changed() {
							a.setThemeMode(mode)
						}
					})
					fieldRow(c, a.T("set.notify"), "", func() {
						on := a.NotificationsEnabled()
						if ui.Switch(c, &on).Label(a.T("set.notify")).Changed() {
							a.SetNotificationsEnabled(on)
						}
					})
					ui.Divider(c).FillWidth().Margin(sp2, 0)
					a.about(c)
				})

				// Subtle guide directing all other knobs to Margo Assistant.
				ui.Row(c).FillWidth().Gap(sp3).Padding(sp3, sp4).Radius(8).
					Background(p.Surface).BorderWidth(1).BorderColor(p.Divider).AlignItems(ui.Center).Children(func() {
					ui.Column(c).Grow(1).Gap(sp1).Children(func() {
						ui.Text(c, a.T("set.assistantNoteTitle")).FontSize(fsBody).FontWeight(600).TextColor(p.Text)
						muted(c, a.T("set.assistantNoteBody")).FillWidth()
					})
					if ui.PrimaryButton(c, a.T("set.openAssistant")).Clicked() {
						a.openAssistant("")
					}
				})
			})
		})
	})
	if s.jump != "" {
		s.jump = ""
	}
	a.accountDialogs(c)
	a.modelDialogs(c)
}

func (a *App) settingsCard(c *ui.Context, id, title, desc string, scrollHere bool, body func()) {
	p := pal(c)
	box := ui.Column(c.Key("section-"+id)).FillWidth().Gap(sp2).Padding(sp4, sp4).Radius(8).
		Background(p.Surface).BorderWidth(1).BorderColor(p.Divider)
	if scrollHere {
		box.ScrollIntoView(ui.ScrollIntoViewOptions{Block: ui.ScrollStart})
	}
	box.Children(func() {
		ui.Column(c).FillWidth().Gap(sp1).Padding(0, 0, sp2, 0).BorderWidth(0, 0, 1, 0).BorderColor(p.Divider).Children(func() {
			ui.Text(c, title).FontSize(fsSection).Bold().TextColor(p.Text)
			if desc != "" {
				muted(c, desc).FillWidth()
			}
		})
		body()
	})
}

func (a *App) about(c *ui.Context) {
	s := a.snap
	kv(c, a.T("service.version"), s.Status.Version)
	kv(c, "API", fmt.Sprint(s.Status.APIVersion))
	kv(c, a.T("set.configPath"), s.Config.Path)
	for _, issue := range s.Config.Issues {
		ui.Text(c, issue.Field+"  "+issue.Message).TextColor(pal(c).Warning).Selectable().FillWidth()
	}
	ui.Row(c).FillWidth().Gap(sp2).Margin(sp2, 0, 0, 0).Children(func() {
		if ui.Button(c, a.T("set.logs")).Disabled(s.Config.LogDir == "" || a.OpenPath == nil).Clicked() {
			a.toastErr(a.OpenPath(s.Config.LogDir))
		}
		if ui.Button(c, a.T("set.copy")).Clicked() {
			body := fmt.Sprintf("Margo %s\nAPI %d\nformat %d\nstate %s\npaused %t\nactive %d\nqueued %d\nrepositories %d\nconfig issues %d", s.Status.Version, s.Status.APIVersion, s.Status.FormatVersion, s.Status.Readiness, s.Status.Paused, s.Status.Running, s.Status.Ready, s.Inventory.Summary.InScope, len(s.Config.Issues))
			c.WriteClipboard(body)
			a.toast(a.T("common.copied"))
		}
		if ui.Button(c, a.T("set.setup")).Clicked() {
			a.setSetupHidden(false)
			a.setup.force = true
		}
	})
}

func init() {
	register(map[string]msg{
		"set.models":             {"网关与模型", "Gateway & models", "ゲートウェイとモデル"},
		"set.modelsDesc":         {"接入模型供应商并选择默认模型或模型池。API 密钥直接保存在系统凭据库中。", "Connect model providers and choose a default model or pool. API keys are stored in the OS credential store.", "モデルプロバイダーを接続し、既定のモデルまたはプールを選択します。API キーはシステムの資格情報に保存されます。"},
		"set.defaultModel":       {"默认模型", "Default model", "既定のモデル"},
		"set.automatic":          {"自动", "Automatic", "自動"},
		"set.github":             {"GitHub 账号", "GitHub account", "GitHub アカウント"},
		"set.githubDesc":         {"用于读取 PR 和发布审查意见的 GitHub 身份。", "GitHub identity used to read PRs and publish reviews.", "PR の読み取りやレビュー公開に使用する GitHub アカウントです。"},
		"set.autoActive":         {"当前已开启自动发布，需要时可立即全部停用。", "Automatic posting is currently enabled. You can stop all auto-posting immediately.", "現在自動公開が有効です。必要に応じて今すぐすべて停止できます。"},
		"set.stopAuto":           {"立即全部停用", "Stop all now", "今すぐ全停止"},
		"set.general":            {"外观与关于", "Appearance & about", "外観と情報"},
		"set.uiLang":             {"界面语言", "Display language", "表示言語"},
		"set.theme":              {"主题", "Theme", "テーマ"},
		"set.system":             {"跟随系统", "System", "システム"},
		"set.light":              {"浅色", "Light", "ライト"},
		"set.dark":               {"深色", "Dark", "ダーク"},
		"set.notify":             {"桌面通知", "Notifications", "デスクトップ通知"},
		"set.configPath":         {"配置文件", "Configuration file", "設定ファイル"},
		"set.logs":               {"打开日志目录", "Open logs", "ログを開く"},
		"set.copy":               {"复制诊断信息", "Copy diagnostics", "診断情報をコピー"},
		"set.setup":              {"启动引导", "Setup", "初期設定"},
		"set.openAssistant":      {"打开 Margo 助手", "Open Margo Assistant", "Margo アシスタントを開く"},
		"set.assistantNoteTitle": {"其他设置已交给 Margo 助手", "Other settings live in Margo Assistant", "その他の設定は Margo アシスタントへ"},
		"set.assistantNoteBody":  {"审查强度、并发与调度、每日额度、仓库监控与规则、标签同步和日志设置都可以直接在助手里用自然语言修改。", "Review intensity, concurrency, daily quotas, repository watch scope, rules, labels, and logs can all be configured directly in chat.", "レビュー強度、同時実行数、日次上限、監視リポジトリやルール、ラベル同期、ログ設定はすべてアシスタントから会話で変更できます。"},
	})
}
