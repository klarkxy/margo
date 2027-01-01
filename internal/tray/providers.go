package tray

import (
	"context"
	"errors"
	"io"
	"net"
	"slices"
	"strings"

	"github.com/ELY-Open-Source/CrychicUI/input"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/store"
)

type providerForm struct {
	edit, remove, keyOpen, removeKey, test bool
	prefer                                 bool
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
	return false
}

func (a *App) providersView() {
	cfg := &a.cfg.work
	sectionTitle(a.T("model.providers"), func() {
		ui.Spacer()
		actionButton(a.T("model.new"), func() {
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
	var menus []*ui.Signal[bool]
	var targets []store.ProviderConfig
	ui.Dynamic(func() {
		a.watch()
		// Keep menus open over background polls, but never transfer an
		// action to a changed, reordered or newly added provider.
		if !slices.Equal(cfg.Providers, targets) {
			targets = slices.Clone(cfg.Providers)
			menus = make([]*ui.Signal[bool], len(targets))
			for i := range menus {
				menus[i] = ui.NewSignal(false)
			}
		}
		shown := false
		ui.Column().Style(fillW).Children(func() {
			for j, p := range cfg.Providers {
				a.providerRow(p, j, menus[j])
				shown = true
			}
			if !shown {
				muted(a.T("model.emptyProviders"))
			}
		})
	})
}

func (a *App) providerRow(p store.ProviderConfig, index int, menu *ui.Signal[bool]) {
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
		fillW, s.Gap(sp1), s.Padding(sp2, 0),
		s.BorderWidth(0, 0, 1, 0), s.BorderColor(colDivider),
	).Children(func() {
		ui.Row().Style(fillW, s.Gap(sp2), s.Align(s.Center)).Children(func() {
			ui.Text(name).Style(s.FontWeight(s.Semibold), grow1, s.SingleLine(true))
			if index == 0 && len(a.cfg.work.Providers) > 1 {
				chip(a.T("model.preferred"), toneInfo)
			}
			if !saved {
				chip(a.T("model.saveFirst"), toneWarning)
			} else if status.KeySource == "" || status.KeySource == "none" {
				chip(a.T("model.noKey"), toneWarning)
			} else {
				chip(status.KeySource, toneSuccess)
			}
			other := []secondaryAction{{label: a.T("common.edit"), disabled: busy, run: func() { a.editProvider(index) }}}
			// An unnamed provider is only legal in position zero.
			if index > 0 && a.cfg.work.Providers[0].Name != "" {
				other = append(other, secondaryAction{label: a.T("model.prefer"), disabled: busy || !saved, run: func() {
					*g = providerForm{prefer: true, name: p.Name, index: index, rev: a.cfg.revision}
					a.bump()
				}})
			}
			if saved {
				keyAction := func() {
					*g = providerForm{keyOpen: true, name: p.Name, rev: a.cfg.revision}
					a.bump()
				}
				if status.KeySource == "" || status.KeySource == "none" {
					actionButton(a.T("model.key"), keyAction).Disabled(busy)
				} else {
					other = append(other, secondaryAction{label: a.T("model.key"), disabled: busy, run: keyAction})
				}
				actionButton(a.T("model.fetch"), func() { a.fetchModels(p.Name) }).Disabled(busy)
				other = append(other, secondaryAction{label: a.T("model.test"), disabled: busy, run: func() {
					*g = providerForm{test: true, name: p.Name, rev: a.cfg.revision}
					for _, model := range m.catalog[p.Name] {
						if !model.ProviderRejectsTools() {
							g.model = model.ID
							break
						}
					}
					a.bump()
				}})
			}
			other = append(other, secondaryAction{label: a.T("common.remove"), danger: true, disabled: busy, run: func() {
				*g = providerForm{remove: true, name: p.Name, index: index, rev: a.cfg.revision}
				a.bump()
			}})
			a.moreActions(menu, other)
		})
		line := fallback(p.Protocol, a.T("set.automatic")) + "   " + p.BaseURL
		if names, ok := m.catalog[p.Name]; saved && ok {
			line += "   ·   " + a.Tf("model.count", len(names))
		}
		muted(line).Style(fillW).Selectable()
		if status.KeyStoreError != "" {
			ui.Text(status.KeyStoreError).Style(s.TextColor(colDangerInk), fillW)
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

func activeModelSelections(cfg store.Config) []string {
	names := []string{cfg.Model}
	for _, p := range cfg.Pools {
		names = append(names, p.Models...)
	}
	for _, r := range cfg.Repos {
		names = append(names, r.Model)
	}
	for _, r := range cfg.Routes {
		names = append(names, r.Model)
	}
	for _, p := range cfg.People {
		names = append(names, p.Model)
	}
	return names
}

// Removing a provider can also change the first provider. In particular,
// a sole unnamed provider interprets vendor/id as an upstream ID. Never
// let adding or removing a named provider silently reinterpret that ID.
func (a *App) providerChangeIssue(providers []store.ProviderConfig) string {
	before := a.cfg.work
	after := before
	after.Providers = providers
	if store.ValidateProviders(providers) != nil {
		return "model.badProvider"
	}
	rejected := a.rejectedModels()
	for _, ref := range activeModelSelections(before) {
		if ref == "" || store.IsPoolSyntax(ref) || store.ValidateModelSelection(before, ref) != nil {
			continue
		}
		if len(providers) == 0 || store.ValidateModelSelection(after, ref) != nil {
			return "model.providerInUse"
		}
		next := store.CanonicalModelEndpoint(after, ref)
		if next != store.CanonicalModelEndpoint(before, ref) {
			if name, _, _ := store.ParseModelSelection(ref); name != "" {
				return "model.providerInUse"
			}
			if rejected[next] {
				return "model.noTools"
			}
		}
	}
	// Group per-model settings by their post-change endpoint; block if two
	// previously distinct endpoints would collapse into one (even if each
	// already had aliases). Allow removing a provider that is only referenced
	// by unused per-model settings, unless it would silently reinterpret onto
	// an unnamed provider.
	groups := make(map[string]string, len(before.Models))
	for key := range before.Models {
		if key == "" || store.IsPoolSyntax(key) || store.ValidateModelSelection(before, key) != nil {
			continue
		}
		if len(providers) == 0 || store.ValidateModelSelection(after, key) != nil {
			continue
		}
		beforeEP := store.CanonicalModelEndpoint(before, key)
		afterEP := store.CanonicalModelEndpoint(after, key)
		if afterEP != beforeEP {
			if name, _, _ := store.ParseModelSelection(key); name != "" {
				return "model.providerInUse"
			}
		}
		if prev, ok := groups[afterEP]; ok && prev != beforeEP {
			return "model.providerConflict"
		}
		groups[afterEP] = beforeEP
	}
	for _, pool := range before.Pools {
		seen := make(map[string]bool, len(pool.Models))
		for _, member := range pool.Models {
			endpoint := store.CanonicalModelEndpoint(after, member)
			if endpoint == "" {
				continue
			}
			if seen[endpoint] {
				return "model.providerConflict"
			}
			seen[endpoint] = true
		}
	}
	return ""
}

func (a *App) applyProviderOrder(remove bool) {
	g := &a.models.provider
	cfg := &a.cfg.work
	if g.rev != a.cfg.revision || a.cfg.remoteRev != "" || g.index < 0 || g.index >= len(cfg.Providers) || cfg.Providers[g.index].Name != g.name {
		return
	}
	providers := slices.Clone(cfg.Providers)
	if remove {
		providers = slices.Delete(providers, g.index, g.index+1)
	} else {
		moveItem(providers, g.index, 0)
	}
	if issue := a.providerChangeIssue(providers); issue != "" {
		a.toast(a.T(issue))
		return
	}
	a.changeSetting(func() {
		cfg.Providers = providers
		if remove {
			delete(a.models.catalog, g.name)
		}
	})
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
		if g.name == name && g.test && rev == a.cfg.revision && generation == a.snap.generation && a.snap.Online && a.providerMatches(name) {
			// The service still recommends a protocol when every check
			// fails. Match the CLI's separate system and tool requirements.
			if !slices.ContainsFunc(results, func(r store.DoctorResult) bool {
				return r.Protocol == selected && r.SystemOK && r.ToolsOK
			}) {
				selected = ""
			}
			g.results, g.selected, g.testedModel = results, selected, model
			// A successful probe makes a manually entered ID available in
			// the normal picker. It never changes the configured selection.
			if selected != "" {
				if a.models.catalog == nil {
					a.models.catalog = map[string][]llm.ProviderModel{}
				}
				rows := a.models.catalog[name]
				if !slices.ContainsFunc(rows, func(m llm.ProviderModel) bool { return m.ID == model }) {
					a.models.catalog[name] = append(rows, llm.ProviderModel{ID: model})
				}
			}
		}
	})
}

func (a *App) providerDialogs() {
	cfg := &a.cfg.work
	g := &a.models.provider

	ui.Watch(func() bool {
		a.watch()
		return (g.edit || g.remove || g.prefer || g.keyOpen || g.removeKey || g.test) && g.rev != a.cfg.revision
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
	addIssue := func() string {
		if g.index < 0 && len(cfg.Providers) == 1 && cfg.Providers[0].Name == "" && valid() {
			return a.providerChangeIssue(append(slices.Clone(cfg.Providers), *p))
		}
		return ""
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
		ui.Dynamic(func() {
			a.watch()
			if issue := addIssue(); issue != "" {
				ui.Text(a.T(issue)).Style(fillW, s.TextColor(colDangerInk))
			} else if g.index < 0 {
				muted(a.T("model.nextKey")).Style(fillW)
			}
		})
	}, a.T("common.done"), func() bool { return valid() && addIssue() == "" }, func() {
		if g.index < 0 {
			cfg.Providers = append(cfg.Providers, *p)
		} else if g.index < len(cfg.Providers) {
			cfg.Providers[g.index] = *p
		}
		delete(a.models.catalog, p.Name)
	})

	confirmDynamic(
		a,
		&g.prefer,
		func() string { return a.T("model.prefer") },
		func() string { return a.Tf("model.preferImpact", g.name) },
		func() string { return a.T("common.confirm") },
		func() bool { return false },
		func() { a.applyProviderOrder(false) },
	)

	confirmDynamic(
		a,
		&g.remove,
		func() string { return a.T("common.remove") },
		func() string {
			message := a.Tf("model.remove", fallback(g.name, a.T("common.default")))
			if g.index == 0 && len(cfg.Providers) > 1 {
				message += "\n" + a.Tf("model.preferImpact", cfg.Providers[1].Name)
			}
			return message
		},
		func() string { return a.T("common.remove") },
		func() bool { return true },
		func() { a.applyProviderOrder(true) },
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
				ghostButton(a.T("common.cancel"), func() {
					g.keyOpen = false
					g.secret = ""
					a.bump()
				})
				primaryButton(a.T("common.save"), func() {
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
			modelInput(testModelSig, func() []string {
				a.watch()
				var models []string
				for _, model := range a.models.catalog[g.name] {
					if !model.ProviderRejectsTools() {
						models = append(models, model.ID)
					}
				}
				return models
			}).Placeholder(a.T("model.upstreamID")).Label(a.T("pr.model")).Style(fillW).OnChange(func() {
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
						} else if issue := concreteModelIssue(*cfg, modelRef(g.name, g.testedModel), a.rejectedModels()); issue != "" {
							ui.Text(a.T(issue)).Style(fillW, s.TextColor(colDangerInk))
						} else {
							muted(a.T("model.testPassed")).Style(fillW)
						}
					})
				})
			})
			ui.Row().Style(s.Gap(sp2), fillW, s.Justify(s.End)).Children(func() {
				actionButton(a.T("common.close"), func() {
					g.test = false
					a.bump()
				})
				primaryButton(a.T("model.run"), func() {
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
		"model.providers":        {"供应商", "Providers", "プロバイダー"},
		"model.emptyProviders":   {"尚未配置供应商，请先添加一个供应商或网关。", "No providers configured yet. Add a provider to get started.", "プロバイダーが未設定です。プロバイダーを追加してください。"},
		"model.name":             {"名称", "Name", "名前"},
		"model.new":              {"添加供应商", "Add provider", "プロバイダーを追加"},
		"model.url":              {"服务地址", "Base URL", "ベース URL"},
		"model.protocol":         {"协议", "Protocol", "プロトコル"},
		"model.env":              {"密钥环境变量名", "API key variable", "キーの環境変数名"},
		"model.key":              {"密钥", "API key", "API キー"},
		"model.noKey":            {"未配置密钥", "No API key", "キー未設定"},
		"model.saveFirst":        {"待生效", "Pending", "適用待ち"},
		"model.nextKey":          {"添加后可设置密钥、获取模型或测试连接。", "After adding the provider, you can set a key, fetch models or test the connection.", "追加後にキーの設定、モデルの取得、接続テストができます。"},
		"model.keyHint":          {"密钥立即写入系统凭据库，不写入配置文件。", "Keys are saved immediately in the system credential store.", "キーはシステムの資格情報に直接保存されます。"},
		"model.keyError":         {"密钥操作失败，请检查系统凭据库", "Check the system credential store and try again", "資格情報を確認して再試行してください"},
		"model.removeKey":        {"移除已存密钥", "Remove saved key", "保存済みキーを削除"},
		"model.askKey":           {"立即移除 %s 的系统凭据？", "Remove the saved key for %s now?", "%s の保存済みキーを削除しますか？"},
		"model.changeUrl":        {"此供应商的现有密钥将用于新地址，请核对目标。", "This provider’s saved key will be used at the new URL. Verify the destination.", "新しい URL に現在のキーを使用します。送信先を確認してください。"},
		"model.badProvider":      {"请检查名称是否重复以及服务地址是否有效", "Check provider name and URL", "名前と URL を確認してください"},
		"model.remove":           {"移除供应商 %s？生效后将尝试清理其系统凭据库中的密钥。", "Remove %s? Once applied, Margo will try to delete its key from the OS credential store.", "%s を削除しますか？適用後に OS の資格情報からキーの削除を試みます。"},
		"model.test":             {"测试连接", "Test provider", "接続テスト"},
		"model.fetch":            {"获取模型", "Fetch models", "モデルを取得"},
		"model.count":            {"%d 个模型", "%d models", "モデル %d 件"},
		"model.cost":             {"测试会向供应商发送请求，可能产生费用。", "Testing sends requests to this provider and may incur charges.", "テストはプロバイダーにリクエストを送信します。料金が発生する場合があります。"},
		"model.run":              {"开始测试", "Run test", "テスト開始"},
		"model.upstreamID":       {"供应商模型 ID", "Provider model ID", "プロバイダーのモデル ID"},
		"model.testPassed":       {"测试通过，可在模型选择器中选择。", "Test passed. The model is available in the model picker.", "テストに成功しました。モデル一覧から選択できます。"},
		"model.preferred":        {"首选", "Preferred", "優先"},
		"model.prefer":           {"设为首选供应商", "Make preferred", "優先プロバイダーに設定"},
		"model.preferImpact":     {"%s 将成为首选供应商。未指定供应商的模型（包括 // 开头的模型）将把审查内容发送给它。", "%s will become the preferred provider. Models without a provider name, including IDs starting with //, will send review content there.", "%s が優先プロバイダーになります。プロバイダー名を省略したモデル（// で始まるものを含む）のレビュー内容はこの送信先に送られます。"},
		"model.providerInUse":    {"请先调整受影响的模型引用。首选供应商的模型名含 / 时请在前面加 //。", "Update the affected model references first. For IDs with / on the preferred provider, prefix them with //.", "先に関連するモデルの指定を変更してください。優先プロバイダーで / を含む名前には先頭に // を付けてください。"},
		"model.providerConflict": {"切换后会出现重复的单模型设置或模型池成员，请先调整。", "Resolve duplicate settings or pool members before switching providers.", "切り替え後に重複するモデル設定またはプール内のモデルを先に調整してください。"},
		"model.testFailed":       {"未找到可用的协议", "No usable protocol", "利用可能なプロトコルなし"},
		"model.system":           {"系统指令", "System", "システム"},
		"model.tools":            {"工具调用", "Tools", "ツール"},
		"model.cache":            {"缓存", "Cache", "キャッシュ"},
	})
}
