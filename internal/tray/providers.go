package tray

import (
	"context"
	"errors"
	"io"
	"net"
	"slices"
	"strings"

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

func (a *App) providersView(c *ui.Context) {
	cfg := &a.cfg.work
	sectionTitle(c, a.T("model.providers"), func() {
		ui.Spacer(c)
		if ui.Button(c, a.T("model.new")).Clicked() {
			a.editProvider(-1)
		}
	})
	if a.snap.ProvidersErr != nil {
		muted(c, firstLine(errText(a.snap.ProvidersErr))).FillWidth()
	}
	shown := false
	for j, p := range cfg.Providers {
		a.providerRow(c, p, j)
		shown = true
	}
	if len(cfg.Providers) == 0 {
		for _, p := range a.snap.Providers {
			if p.Name == store.LocalMagpieProviderName {
				a.providerRow(c, store.ProviderConfig{Name: p.Name, BaseURL: p.BaseURL, Protocol: p.Protocol}, -1)
				shown = true
			}
		}
	}
	if !shown {
		muted(c, a.T("model.emptyProviders"))
	}
	ui.Divider(c).FillWidth().Margin(sp1, 0)
	fieldRow(c, a.T("model.magpie"), a.T("model.magpieHint"), func() {
		ui.Switch(c, &cfg.AllowLocalMagpie).Label(a.T("model.magpie"))
	})
}

func (a *App) providerRow(c *ui.Context, p store.ProviderConfig, index int) {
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
	ui.Column(c.Key("provider-"+p.Name)).FillWidth().Gap(sp2).Padding(sp3, 0).BorderWidth(0, 0, 1, 0).BorderColor(pal(c).Divider).Children(func() {
		ui.Row(c).FillWidth().Gap(sp2).AlignItems(ui.Center).Children(func() {
			ui.Text(c, name).FontWeight(600).Grow(1).SingleLine()
			if !saved {
				chip(c, a.T("model.saveFirst"), toneWarning)
			} else if status.KeySource == "" || status.KeySource == "none" {
				chip(c, a.T("model.noKey"), toneWarning)
			} else {
				chip(c, status.KeySource, toneSuccess)
			}
			if index >= 0 {
				if ui.Button(c, a.T("common.edit")).Disabled(busy).Clicked() {
					a.editProvider(index)
				}
				if dangerButton(c, a.T("common.remove")).Disabled(busy).Clicked() {
					*g = providerForm{remove: true, name: p.Name, index: index, rev: a.cfg.revision}
				}
			}
		})
		muted(c, fallback(p.Protocol, a.T("set.automatic"))+"   "+p.BaseURL).Selectable().FillWidth()
		if status.KeyStoreError != "" {
			ui.Text(c, status.KeyStoreError).TextColor(pal(c).Danger).FillWidth()
		}
		if saved {
			ui.Row(c).FillWidth().Gap(sp2).AlignItems(ui.Center).Children(func() {
				if index >= 0 && ui.Button(c, a.T("model.key")).Disabled(busy).Clicked() {
					*g = providerForm{keyOpen: true, name: p.Name, rev: a.cfg.revision}
				}
				if ui.Button(c, a.T("model.fetch")).Disabled(busy).Clicked() {
					a.fetchModels(p.Name)
				}
				if ui.Button(c, a.T("model.test")).Disabled(busy).Clicked() {
					*g = providerForm{test: true, name: p.Name, rev: a.cfg.revision}
					if list := m.catalog[p.Name]; len(list) > 0 {
						g.model = list[0].ID
					}
				}
				if names, ok := m.catalog[p.Name]; ok {
					muted(c, a.Tf("model.count", len(names)))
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

func (a *App) providerDialogs(c *ui.Context) {
	cfg := &a.cfg.work
	g := &a.models.provider
	if g.rev != a.cfg.revision {
		*g = providerForm{}
		return
	}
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
	a.formDialog(c.Key("edit-provider"), a.T("model.providers"), &g.edit, func() {
		if g.index < 0 {
			textField(c, "provider.name", a.T("model.name"), &p.Name, "provider")
		} else {
			kv(c, a.T("model.name"), fallback(p.Name, a.T("common.default")))
		}
		a.protocolField(c, &p.Protocol)
		textField(c, "provider.url", a.T("model.url"), &p.BaseURL, "https://…")
		textField(c, "provider.env", a.T("model.env"), &p.APIKeyEnv, "API_KEY")
		if g.index >= 0 && g.index < len(cfg.Providers) && cfg.Providers[g.index].BaseURL != p.BaseURL {
			ui.Text(c, a.T("model.changeUrl")).TextColor(pal(c).Warning).FillWidth()
		}
		if p.BaseURL != "" && !valid() {
			ui.Text(c, a.T("model.badProvider")).TextColor(pal(c).Danger).FillWidth()
		}
		if g.index < 0 {
			muted(c, a.T("model.nextKey")).FillWidth()
		}
	}, a.T("common.done"), valid, func() {
		if g.index < 0 {
			cfg.Providers = append(cfg.Providers, *p)
		} else if g.index < len(cfg.Providers) {
			cfg.Providers[g.index] = *p
		}
		delete(a.models.catalog, p.Name)
	})
	if g.remove && confirm(c.Key("remove-provider"), a, &g.remove, a.T("common.remove"), a.Tf("model.remove", fallback(g.name, a.T("common.default"))), a.T("common.remove"), true) {
		if g.index >= 0 && g.index < len(cfg.Providers) && cfg.Providers[g.index].Name == g.name {
			cfg.Providers = slices.Delete(cfg.Providers, g.index, g.index+1)
			delete(a.models.catalog, g.name)
		}
	}
	ui.Modal(c.Key("key"), &g.keyOpen, func() {
		ui.Column(c).Width(465).Gap(sp3).Children(func() {
			ui.Text(c, fallback(g.name, a.T("common.default"))+"   "+a.T("model.key")).Bold()
			ui.TextInput(c, &g.secret).Password().Label(a.T("model.key")).FillWidth()
			muted(c, a.T("model.keyHint")).FillWidth()
			if dangerButton(c, a.T("model.removeKey")).Clicked() {
				g.removeKey = true
				g.keyOpen = false
			}
			if a.dialogButtons(c, &g.keyOpen, a.T("common.save"), strings.TrimSpace(g.secret) != "" && a.providerMatches(g.name) && a.snap.Online, false) {
				a.changeKey(g.name, strings.TrimSpace(g.secret), false)
			}
		})
	})
	if !g.keyOpen {
		g.secret = ""
	}
	if g.removeKey && confirm(c.Key("remove-key"), a, &g.removeKey, a.T("model.removeKey"), a.Tf("model.askKey", fallback(g.name, a.T("common.default"))), a.T("common.remove"), true) {
		a.changeKey(g.name, "", true)
	}
	ui.Modal(c.Key("test-provider"), &g.test, func() {
		ui.Column(c).Width(510).Gap(sp3).Children(func() {
			ui.Text(c, a.T("model.test")+"   "+fallback(g.name, a.T("common.default"))).Bold()
			var models []string
			for _, model := range a.models.catalog[g.name] {
				models = append(models, model.ID)
			}
			ui.Combobox(c, &g.model, models).FillWidth().Placeholder("model-id").Label(a.T("pr.model"))
			muted(c, a.T("model.cost")).FillWidth()
			if g.testedModel == strings.TrimSpace(g.model) && g.testedModel != "" {
				for _, r := range g.results {
					ui.Row(c).FillWidth().Gap(sp2).Children(func() {
						ui.Text(c, r.Protocol).Grow(1)
						for _, v := range []struct {
							k  string
							ok bool
						}{{"model.system", r.SystemOK}, {"model.tools", r.ToolsOK}, {"model.cache", r.CacheOK}} {
							tone := toneDanger
							if v.ok {
								tone = toneSuccess
							}
							chip(c, a.T(v.k), tone)
						}
					})
					if r.Error != "" {
						ui.Text(c, firstLine(r.Error)).TextColor(pal(c).Danger).MaxLines(2).FillWidth()
					}
				}
				if g.selected == "" {
					ui.Text(c, a.T("model.testFailed")).TextColor(pal(c).Danger)
				}
			}
			ui.Row(c).Gap(sp2).FillWidth().Justify(ui.End).Children(func() {
				if ui.Button(c, a.T("common.close")).Clicked() {
					g.test = false
				}
				if g.selected != "" && g.testedModel == strings.TrimSpace(g.model) && ui.Button(c, a.T("model.choose")).Clicked() {
					cfg.Model = modelRef(g.name, g.testedModel)
					g.test = false
				}
				if ui.PrimaryButton(c, a.T("model.run")).Disabled(a.isBusy("provider.probe") || !a.snap.Online || strings.TrimSpace(g.model) == "").Clicked() {
					a.testProvider()
				}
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
		"model.remove":         {"保存配置时将移除 %s 及其系统密钥。", "Saving will remove %s and its stored key.", "設定の保存時に %s と保存済みキーを削除します。"},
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
