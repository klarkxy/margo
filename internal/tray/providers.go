package tray

import (
	"context"
	"errors"
	"io"
	"net"
	"slices"
	"strings"

	"github.com/ELY-Open-Source/CrychicUI/button"
	cuiChoice "github.com/ELY-Open-Source/CrychicUI/choice"
	"github.com/ELY-Open-Source/CrychicUI/input"
	"github.com/ELY-Open-Source/CrychicUI/layout"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/store"
)

type providerForm struct {
	edit, remove, keyOpen, removeKey, test bool
	rev                                    string
	index                                  int
	draft                                  store.ProviderConfig
	name, secret, model                    string
	results                                []store.DoctorResult
	selected, testedModel                  string
}

func (a *App) providerMatches(name string) bool {
	if !a.cfg.loaded || a.cfg.remoteRev != "" {
		return false
	}
	for _, p := range a.cfg.work.Providers {
		if p.Name == name {
			return slices.Contains(a.cfg.base.Providers, p)
		}
	}
	return name == store.LocalMagpieProviderName && len(a.cfg.work.Providers) == 0 && len(a.cfg.base.Providers) == 0 && a.cfg.work.AllowLocalMagpie == a.cfg.base.AllowLocalMagpie
}

func (a *App) providersView() {
	cfg := &a.cfg.work
	sectionTitle(a.T("model.providers"), func() {
		ui.Spacer()
		button.Outline(a.T("model.new"), func() {
			a.editProvider(-1)
		})
	})
	ui.Show(func() bool { a.watch(); return a.snap.ProvidersErr != nil }, func() {
		muted(func() string {
			a.watch()
			if a.snap.ProvidersErr != nil {
				return firstLine(errText(a.snap.ProvidersErr))
			}
			return ""
		}).Style(fillW)
	})
	ui.Dynamic(func() {
		a.watch()
		shown := false
		ui.Column().Style(fillW).Children(func() {
			for j, p := range cfg.Providers {
				a.providerRow(p, j)
				shown = true
			}
			if len(cfg.Providers) == 0 {
				for _, p := range a.snap.Providers {
					if p.Name == store.LocalMagpieProviderName {
						a.providerRow(store.ProviderConfig{Name: p.Name, BaseURL: p.BaseURL, Protocol: p.Protocol}, -1)
						shown = true
					}
				}
			}
			if !shown {
				muted(a.T("model.emptyProviders"))
			}
		})
	})
	layout.Divider(layout.DividerOptions{}).Style(s.Margin(sp1, 0))
	magpieSig := bindSignal(a, &cfg.AllowLocalMagpie)
	ui.Row().Style(fillW, s.Gap(sp2), s.Padding(sp2, 0), s.Align(s.Center)).Children(func() {
		cuiChoice.Toggle(a.T("model.magpie"), magpieSig).OnChange(func() {
			cfg.AllowLocalMagpie = magpieSig.Peek()
			a.bump()
		})
		infoTip(a.T("model.magpieHint"))
	})
}

func (a *App) providerRow(p store.ProviderConfig, index int) {
	m := &a.models
	g := &m.provider
	saved := a.providerMatches(p.Name)
	busy := a.isBusy("provider.key") || a.isBusy("provider.probe") || a.isBusy("provider.discover") || !a.snap.Online
	status := api.ProviderStatus{}
	for _, v := range a.snap.Providers {
		if v.Name == p.Name {
			status = v
			break
		}
	}
	name := fallback(p.Name, a.T("common.default"))
	ui.Column().Key("provider-"+p.Name).Style(
		fillW, s.Gap(sp2), s.Padding(sp3, 0),
		s.BorderWidth(0, 0, 1, 0), s.BorderColor(colDivider),
	).Children(func() {
		ui.Row().Style(fillW, s.Gap(sp2), s.Align(s.Center)).Children(func() {
			ui.Text(name).Style(s.FontWeight(s.Semibold), grow1, s.SingleLine(true))
			if !saved {
				chip(a.T("model.saveFirst"), toneWarning)
			} else if status.KeySource == "" || status.KeySource == "none" {
				chip(a.T("model.noKey"), toneWarning)
			} else {
				chip(status.KeySource, toneSuccess)
			}
			if index >= 0 {
				idx := index
				provName := p.Name
				button.Outline(a.T("common.edit"), func() {
					a.editProvider(idx)
				}).Disabled(busy)
				dangerButton(a.T("common.remove"), func() {
					*g = providerForm{remove: true, name: provName, index: idx, rev: a.cfg.revision}
					a.bump()
				}).Disabled(busy)
			}
		})
		muted(fallback(p.Protocol, a.T("set.automatic")) + "   " + p.BaseURL).Style(fillW).Selectable()
		if status.KeyStoreError != "" {
			ui.Text(status.KeyStoreError).Style(s.TextColor(colDangerInk), fillW)
		}
		if saved {
			provName := p.Name
			ui.Row().Style(fillW, s.Gap(sp2), s.Align(s.Center)).Children(func() {
				if index >= 0 {
					button.Outline(a.T("model.key"), func() {
						*g = providerForm{keyOpen: true, name: provName, rev: a.cfg.revision}
						a.bump()
					}).Disabled(busy)
				}
				button.Outline(a.T("model.fetch"), func() {
					a.fetchModels(provName)
				}).Disabled(busy)
				button.Outline(a.T("model.test"), func() {
					*g = providerForm{test: true, name: provName, rev: a.cfg.revision}
					if list := m.catalog[provName]; len(list) > 0 {
						g.model = list[0].ID
					}
					a.bump()
				}).Disabled(busy)
				if names, ok := m.catalog[provName]; ok {
					muted(a.Tf("model.count", len(names)))
				}
			})
		}
	})
}

func (a *App) editProvider(index int) {
	g := providerForm{edit: true, index: index, rev: a.cfg.revision}
	if index >= 0 {
		g.draft = a.cfg.work.Providers[index]
	}
	a.models.provider = g
	a.bump()
}

type catalogRead struct {
	name, rev  string
	generation uint64
}

func serviceDisconnected(err error) bool {
	var n net.Error
	return errors.Is(err, api.ErrNotRunning) || errors.Is(err, context.Canceled) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.As(err, &n)
}

// Model lists are fetched on demand. Repeat only an interrupted read once
// after the service reconnects. Never repeat a probe or a credential write.
func (a *App) recoverModelList() {
	prev := a.models.retry
	if prev == nil || !a.snap.Online || prev.generation == a.snap.generation {
		return
	}
	a.models.retry = nil
	if a.cfg.revision == prev.rev && a.providerMatches(prev.name) && !a.isBusy("provider.discover") {
		a.loadModelList(prev.name, false)
	}
}

func (a *App) fetchModels(name string) { a.loadModelList(name, true) }

func (a *App) loadModelList(name string, manual bool) {
	if a.isBusy("provider.discover") || !a.providerMatches(name) {
		return
	}
	req := catalogRead{name: name, rev: a.cfg.revision, generation: a.snap.generation}
	a.models.retry = nil
	var list []llm.ProviderModel
	a.query("provider.discover", func(ctx context.Context) error {
		var err error
		list, err = a.client.ProviderModels(ctx, name, manual)
		return err
	}, func(err error) {
		if req.rev != a.cfg.revision || !a.providerMatches(name) {
			return
		}
		restarted := !a.snap.Online || req.generation != a.snap.generation
		if manual && (serviceDisconnected(err) || restarted && err == nil) {
			a.models.retry = &req
			a.recoverModelList()
		}
		if restarted {
			return
		}
		if err != nil {
			a.toastErr(err)
			return
		}
		if a.models.catalog == nil {
			a.models.catalog = map[string][]llm.ProviderModel{}
		}
		a.models.catalog[name] = list
		a.toast(a.Tf("model.count", len(list)))
	})
}

func (a *App) changeKey(name, secret string, remove bool) {
	if !a.providerMatches(name) {
		return
	}
	var result api.ProviderStatus
	a.do("provider.key", func(ctx context.Context) error {
		var err error
		if remove {
			result, err = a.client.DeleteProviderKey(ctx, name)
		} else {
			result, err = a.client.SetProviderKey(ctx, name, secret)
		}
		return err
	}, func(err error) {
		if err != nil {
			a.toast(a.T("model.keyError"))
			return
		}
		delete(a.models.catalog, name)
		next := *a.snap
		next.Providers = slices.Clone(next.Providers)
		for i, p := range next.Providers {
			if p.Name == name {
				next.Providers[i] = result
			}
		}
		a.snap = &next
		a.toast(a.T("common.saved"))
		a.requestReload(func(r *reloadFlags) { r.providers = true })
	})
}

func (a *App) testProvider() {
	g := &a.models.provider
	name, model, rev := g.name, strings.TrimSpace(g.model), g.rev
	generation := a.snap.generation
	if model == "" || !a.providerMatches(name) {
		return
	}
	g.results, g.selected, g.testedModel = nil, "", ""
	a.bump()
	var results []store.DoctorResult
	var selected string
	a.query("provider.probe", func(ctx context.Context) error {
		var err error
		results, selected, err = a.client.ProbeProvider(ctx, name, model)
		return err
	}, func(err error) {
		if err != nil {
			a.toastErr(err)
			return
		}
		if g.name == name && g.test && rev == a.cfg.revision && generation == a.snap.generation && a.snap.Online {
			g.results, g.selected, g.testedModel = results, selected, model
		}
	})
}

func (a *App) providerDialogs() {
	cfg := &a.cfg.work
	g := &a.models.provider

	ui.Watch(func() bool {
		a.watch()
		return (g.edit || g.remove || g.keyOpen || g.removeKey || g.test) && g.rev != a.cfg.revision
	}, func(stale, _ bool) {
		if stale {
			*g = providerForm{}
			a.bump()
		}
	})

	p := &g.draft
	valid := func() bool {
		if g.index < 0 && strings.TrimSpace(p.Name) == "" {
			return false
		}
		if p.Name == "." || p.Name == ".." || strings.ContainsAny(p.Name, "?#\\") {
			return false
		}
		for j, item := range cfg.Providers {
			if j != g.index && strings.EqualFold(p.Name, item.Name) {
				return false
			}
		}
		return p.Validate() == nil
	}

	a.formDialog(a.T("model.providers"), &g.edit, func() {
		ui.Show(func() bool { a.watch(); return g.index < 0 }, func() {
			textField(a, "provider.name", a.T("model.name"), &p.Name, "provider")
		}, func() {
			kv(a.T("model.name"), func() string { a.watch(); return fallback(p.Name, a.T("common.default")) })
		})
		a.protocolField(&p.Protocol)
		textField(a, "provider.url", a.T("model.url"), &p.BaseURL, "https://…")
		textField(a, "provider.env", a.T("model.env"), &p.APIKeyEnv, "API_KEY")
		ui.Show(func() bool {
			a.watch()
			return g.index >= 0 && g.index < len(cfg.Providers) && cfg.Providers[g.index].BaseURL != p.BaseURL
		}, func() {
			ui.Text(a.T("model.changeUrl")).Style(s.TextColor(s.Palette.Warning), fillW)
		})
		ui.Show(func() bool {
			a.watch()
			return p.BaseURL != "" && !valid()
		}, func() {
			ui.Text(a.T("model.badProvider")).Style(s.TextColor(colDangerInk), fillW)
		})
		ui.Show(func() bool { a.watch(); return g.index < 0 }, func() {
			muted(a.T("model.nextKey")).Style(fillW)
		})
	}, a.T("common.done"), valid, func() {
		if g.index < 0 {
			cfg.Providers = append(cfg.Providers, *p)
		} else if g.index < len(cfg.Providers) {
			cfg.Providers[g.index] = *p
		}
		delete(a.models.catalog, p.Name)
	})

	confirmDynamic(
		a,
		&g.remove,
		func() string { return a.T("common.remove") },
		func() string { return a.Tf("model.remove", fallback(g.name, a.T("common.default"))) },
		func() string { return a.T("common.remove") },
		func() bool { return true },
		func() {
			if g.index >= 0 && g.index < len(cfg.Providers) && cfg.Providers[g.index].Name == g.name {
				cfg.Providers = slices.Delete(cfg.Providers, g.index, g.index+1)
				delete(a.models.catalog, g.name)
			}
		},
	)

	keyOpenSig := bindSignal(a, &g.keyOpen)
	ui.Watch(keyOpenSig.Get, func(v, prev bool) {
		if !v && prev {
			g.keyOpen = false
			g.secret = ""
			a.bump()
		}
	})
	secretSig := bindSignal(a, &g.secret)
	ui.Dialog(keyOpenSig, func(panel ui.Element) {
		panel.Style(s.Width(505))
		ui.Column().Style(fillW, s.Gap(sp3)).Children(func() {
			ui.Text(func() string {
				a.watch()
				return fallback(g.name, a.T("common.default")) + "   " + a.T("model.key")
			}).Style(s.FontWeight(s.Bold))
			input.PasswordField(a.T("model.key"), secretSig, input.PasswordFieldOptions{
				Placeholder: a.T("model.key"),
			}).Style(fillW).OnChange(func() {
				g.secret = secretSig.Peek()
				a.bump()
			})
			muted(a.T("model.keyHint")).Style(fillW)
			dangerButton(a.T("model.removeKey"), func() {
				g.removeKey = true
				g.keyOpen = false
				g.secret = ""
				a.bump()
			})
			ui.Row().Style(fillW, s.Justify(s.End), s.Align(s.Center), s.Gap(sp2), s.Margin(sp2, 0, 0, 0)).Children(func() {
				button.Ghost(a.T("common.cancel"), func() {
					g.keyOpen = false
					g.secret = ""
					a.bump()
				})
				button.Solid(a.T("common.save"), func() {
					secret := strings.TrimSpace(g.secret)
					name := g.name
					g.keyOpen = false
					g.secret = ""
					a.changeKey(name, secret, false)
					a.bump()
				}).Disabled(func() bool {
					a.watch()
					return !(strings.TrimSpace(g.secret) != "" && a.providerMatches(g.name) && a.snap.Online)
				})
			})
		})
	})

	confirmDynamic(
		a,
		&g.removeKey,
		func() string { return a.T("model.removeKey") },
		func() string { return a.Tf("model.askKey", fallback(g.name, a.T("common.default"))) },
		func() string { return a.T("common.remove") },
		func() bool { return true },
		func() {
			a.changeKey(g.name, "", true)
		},
	)

	testOpenSig := bindSignal(a, &g.test)
	ui.Watch(testOpenSig.Get, func(v, prev bool) {
		if !v && prev && g.test {
			g.test = false
			a.bump()
		}
	})
	testModelSig := bindSignal(a, &g.model)
	ui.Dialog(testOpenSig, func(panel ui.Element) {
		panel.Style(s.Width(550))
		ui.Column().Style(fillW, s.Gap(sp3)).Children(func() {
			ui.Text(func() string {
				a.watch()
				return a.T("model.test") + "   " + fallback(g.name, a.T("common.default"))
			}).Style(s.FontWeight(s.Bold))
			ui.Combobox(testModelSig, func() []string {
				a.watch()
				var models []string
				for _, model := range a.models.catalog[g.name] {
					models = append(models, model.ID)
				}
				return models
			}).Placeholder("model-id").Label(a.T("pr.model")).Style(fillW).OnChange(func() {
				g.model = testModelSig.Peek()
				a.bump()
			})
			muted(a.T("model.cost")).Style(fillW)
			ui.Show(func() bool {
				a.watch()
				return g.testedModel == strings.TrimSpace(g.model) && g.testedModel != ""
			}, func() {
				ui.Dynamic(func() {
					a.watch()
					ui.Column().Style(fillW, s.Gap(sp2)).Children(func() {
						for _, r := range g.results {
							res := r
							ui.Row().Style(fillW, s.Gap(sp2), s.Align(s.Center)).Children(func() {
								ui.Text(res.Protocol).Style(grow1)
								for _, v := range []struct {
									k  string
									ok bool
								}{{"model.system", res.SystemOK}, {"model.tools", res.ToolsOK}, {"model.cache", res.CacheOK}} {
									tn := toneDanger
									if v.ok {
										tn = toneSuccess
									}
									chip(a.T(v.k), tn)
								}
							})
							if res.Error != "" {
								ui.Text(firstLine(res.Error)).Style(s.TextColor(colDangerInk), s.MaxLines(2), fillW)
							}
						}
						if g.selected == "" {
							ui.Text(a.T("model.testFailed")).Style(s.TextColor(colDangerInk))
						}
					})
				})
			})
			ui.Row().Style(s.Gap(sp2), fillW, s.Justify(s.End)).Children(func() {
				button.Outline(a.T("common.close"), func() {
					g.test = false
					a.bump()
				})
				ui.Show(func() bool {
					a.watch()
					return g.selected != "" && g.testedModel == strings.TrimSpace(g.model)
				}, func() {
					button.Outline(a.T("model.choose"), func() {
						cfg.Model = modelRef(g.name, g.testedModel)
						g.test = false
						a.bump()
					})
				})
				button.Solid(a.T("model.run"), func() {
					a.testProvider()
				}).Disabled(func() bool {
					a.watch()
					return a.isBusy("provider.probe") || !a.snap.Online || strings.TrimSpace(g.model) == ""
				})
			})
		})
	})
}

func init() {
	register(map[string]msg{
		"model.providers":      {"供应商", "Providers", "プロバイダー"},
		"model.emptyProviders": {"尚未配置供应商，请先添加一个网关或开启本机 Magpie。", "No providers configured yet. Add a provider or enable local Magpie.", "プロバイダーが未設定です。プロバイダーを追加するかローカル Magpie を有効にしてください。"},
		"model.name":           {"名称", "Name", "名前"},
		"model.new":            {"添加供应商", "Add provider", "プロバイダーを追加"},
		"model.url":            {"服务地址", "Base URL", "ベース URL"},
		"model.protocol":       {"协议", "Protocol", "プロトコル"},
		"model.env":            {"密钥环境变量名", "API key variable", "キーの環境変数名"},
		"model.key":            {"密钥", "API key", "API キー"},
		"model.noKey":          {"未配置密钥", "No API key", "キー未設定"},
		"model.saveFirst":      {"待保存", "Unsaved", "未保存"},
		"model.nextKey":        {"保存配置后，可以在供应商旁设置系统密钥、获取模型或测试连接。", "Save the configuration to set a key, fetch models or test the provider.", "設定を保存するとキーの設定やモデルの取得、接続のテストができます。"},
		"model.magpie":         {"允许本机 Magpie", "Allow local Magpie", "ローカル Magpie を許可"},
		"model.magpieHint":     {"允许服务使用已验证的本机 Magpie 网关", "Allow the service to use a verified local Magpie gateway", "確認済みのローカル Magpie を使用します"},
		"model.keyHint":        {"密钥立即写入系统凭据库，不写入配置文件。", "Keys are saved immediately in the system credential store.", "キーはシステムの資格情報に直接保存されます。"},
		"model.keyError":       {"密钥操作失败，请检查系统凭据库", "Check the system credential store and try again", "資格情報を確認して再試行してください"},
		"model.removeKey":      {"移除已存密钥", "Remove saved key", "保存済みキーを削除"},
		"model.askKey":         {"立即移除 %s 的系统凭据？", "Remove the saved key for %s now?", "%s の保存済みキーを削除しますか？"},
		"model.changeUrl":      {"保存后，此供应商的现有密钥将用于新地址，请核对目标。", "This provider’s saved key will be used at the new URL. Verify the destination.", "保存後は新しい URL に現在のキーを使用します。送信先を確認してください。"},
		"model.badProvider":    {"请检查名称是否重复以及服务地址是否有效", "Check provider name and URL", "名前と URL を確認してください"},
		"model.remove":         {"保存配置时将移除 %s。保存成功后，会尝试清理该供应商在系统凭据库中的密钥。", "Saving removes %s. Once saved, Margo will try to delete its key from the OS credential store.", "設定を保存すると %s が削除されます。保存後に OS の資格情報からキーの削除を試みます。"},
		"model.test":           {"测试连接", "Test provider", "接続テスト"},
		"model.fetch":          {"获取模型", "Fetch models", "モデルを取得"},
		"model.count":          {"%d 个模型", "%d models", "モデル %d 件"},
		"model.cost":           {"测试会向供应商发送请求，可能产生费用。", "Testing sends requests to this provider and may incur charges.", "テストはプロバイダーにリクエストを送信します。料金が発生する場合があります。"},
		"model.run":            {"开始测试", "Run test", "テスト開始"},
		"model.choose":         {"设为默认模型", "Use as default", "既定に設定"},
		"model.testFailed":     {"未找到可用的协议", "No usable protocol", "利用可能なプロトコルなし"},
		"model.system":         {"系统指令", "System", "システム"},
		"model.tools":          {"工具调用", "Tools", "ツール"},
		"model.cache":          {"缓存", "Cache", "キャッシュ"},
	})
}
