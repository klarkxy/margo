package tray

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/store"
)

type modelsState struct {
	retry                      *catalogRead
	provider                   providerForm
	catalog                    map[string][]llm.ProviderModel
	poolOpen, individualOpen   bool
	editing, rev, name, member string
	pool                       store.PoolConfig
	single                     store.ModelSettings
}

func moveItem[T any](rows []T, from, to int) {
	if from < 0 || to < 0 || from >= len(rows) || to >= len(rows) || from == to {
		return
	}
	item := rows[from]
	if from < to {
		copy(rows[from:to], rows[from+1:to+1])
	} else {
		copy(rows[to+1:from+1], rows[to:from])
	}
	rows[to] = item
}

func (a *App) modelOptions(pools bool) []string {
	cfg := a.cfg.work
	var opts []string
	for name, list := range a.models.catalog {
		if !a.providerMatches(name) {
			continue
		}
		for _, m := range list {
			if m.ToolCall != nil && !*m.ToolCall {
				continue
			}
			opts = append(opts, modelRef(name, m.ID))
		}
	}
	for name, p := range cfg.Pools {
		if pools {
			opts = append(opts, "@"+name)
		}
		opts = append(opts, p.Models...)
	}
	if cfg.Model != "" && (pools || !store.IsPoolSyntax(cfg.Model)) {
		opts = append(opts, cfg.Model)
	}
	for key := range cfg.Models {
		if !store.IsPoolSyntax(key) {
			opts = append(opts, key)
		}
	}
	for _, r := range cfg.Repos {
		if r.Model != "" && !store.IsPoolSyntax(r.Model) {
			opts = append(opts, r.Model)
		}
	}
	slices.Sort(opts)
	return slices.Compact(opts)
}

func modelRef(provider, model string) string {
	if provider != "" {
		return provider + "/" + model
	}
	if strings.Contains(model, "/") {
		return "//" + model
	}
	return model
}

func (a *App) modelPicker(c *ui.Context, key string, value *string, inherited string) {
	opts := a.modelOptions(true)
	hint := a.T("model.choosePlaceholder")
	if inherited != "" {
		hint = a.Tf("common.inherit", inherited)
	}
	ui.Combobox(c.Key(key), value, opts).Placeholder(hint).Grow(1).MaxWidth(380).Label(a.T("field.model"))
}

func (a *App) protocolField(c *ui.Context, p *string) {
	optChoice(c, a, a.T("model.protocol"), "", p, a.choices(store.ProtocolOpenAIChat, store.ProtocolOpenAIResponses, store.ProtocolAnthropic), a.T("set.automatic"))
}

func poolReferenced(cfg store.Config, name string) bool {
	match := func(s string) bool { return strings.EqualFold(s, "@"+name) }
	return match(cfg.Model) || slices.ContainsFunc(cfg.Repos, func(r store.RepoConfig) bool { return match(r.Model) }) ||
		slices.ContainsFunc(cfg.Routes, func(r store.RouteConfig) bool { return match(r.Model) }) ||
		slices.ContainsFunc(cfg.People, func(p store.PersonConfig) bool { return match(p.Model) })
}
func (a *App) openPool(name string) {
	m := &a.models
	m.editing, m.name, m.member, m.rev, m.poolOpen = name, name, "", a.cfg.revision, true
	m.pool = a.cfg.work.Pools[name]
	m.pool.Models = slices.Clone(m.pool.Models)
}
func (a *App) poolsView(c *ui.Context) {
	cfg := &a.cfg.work
	sectionTitle(c, a.T("model.pools"), func() {
		ui.Spacer(c)
		if ui.Button(c, a.T("model.newPool")).Clicked() {
			a.openPool("")
		}
	})
	if len(cfg.Pools) == 0 {
		muted(c, a.T("model.emptyPools"))
	}
	for _, name := range slices.Sorted(maps.Keys(cfg.Pools)) {
		pool := cfg.Pools[name]
		ui.Row(c.Key("pool-"+name)).FillWidth().Padding(sp2, 0).Gap(sp2).AlignItems(ui.Center).Children(func() {
			ui.Column(c).Grow(1).Gap(sp1).Children(func() {
				ui.Text(c, "@"+name).FontWeight(600)
				members := strings.Join(pool.Models, " → ")
				muted(c, members).MaxLines(2).Tooltip(members)
			})
			muted(c, a.T("model."+fallback(pool.Strategy, store.PoolStrategyFailover)))
			if ui.Button(c, a.T("common.edit")).Clicked() {
				a.openPool(name)
			}
			inUse := poolReferenced(*cfg, name)
			remove := dangerButton(c, a.T("common.remove")).Disabled(inUse)
			if inUse {
				remove.Tooltip(a.T("model.inUse"))
			}
			if remove.Clicked() {
				delete(cfg.Pools, name)
			}
		})
	}
}

func (a *App) poolDialog(c *ui.Context) {
	m := &a.models
	cfg := &a.cfg.work
	pool := &m.pool
	valid := func() bool {
		if !store.ValidPoolName(m.name) {
			return false
		}
		if _, _, exists := store.LookupPool(cfg.Pools, m.name); exists && m.editing == "" {
			return false
		}
		return store.ValidatePools(map[string]store.PoolConfig{m.name: *pool}) == nil
	}
	a.formDialog(c.Key("pool"), a.T("model.pools"), &m.poolOpen, func() {
		if m.editing == "" {
			textField(c, "pool-name", a.T("model.poolName"), &m.name, "daily")
		} else {
			kv(c, a.T("model.poolName"), "@"+m.name)
		}
		fieldRow(c, a.T("model.strategy"), "", func() {
			v := fallback(pool.Strategy, store.PoolStrategyFailover)
			if selectChoice(c, a.T("model.strategy"), &v, []choice{{store.PoolStrategyFailover, a.T("model.failover")}, {store.PoolStrategyRoundRobin, a.T("model.round_robin")}}) {
				pool.Strategy = v
			}
		})
		fieldRow(c, a.T("model.overflow"), a.T("model.overflowHint"), func() { ui.Switch(c, &pool.Overflow).Label(a.T("model.overflow")) })
		effortField(c, a, &pool.Effort, cfg.Effort)
		optText(c, a, "pool.idle", a.T("field.idle"), a.T("field.duration"), &pool.IdleTimeout, cfg.IdleTimeout)
		sectionTitle(c, a.T("model.members"), nil)
		remove := -1
		from, to := -1, -1
		for j, member := range pool.Models {
			ui.Row(c.Key(j)).FillWidth().Gap(sp2).AlignItems(ui.Center).Children(func() {
				ui.Text(c, fmt.Sprintf("%d    %s", j+1, member)).SingleLine().Grow(1).Tooltip(member)
				if ui.Button(c, "↑").Label(a.T("rule.up")).Disabled(j == 0).Clicked() {
					from, to = j, j-1
				}
				if ui.Button(c, "↓").Label(a.T("rule.down")).Disabled(j+1 == len(pool.Models)).Clicked() {
					from, to = j, j+1
				}
				if dangerButton(c, a.T("common.remove")).Clicked() {
					remove = j
				}
			})
		}
		if remove >= 0 {
			pool.Models = slices.Delete(pool.Models, remove, remove+1)
		} else {
			moveItem(pool.Models, from, to)
		}
		ui.Row(c).FillWidth().Gap(sp2).AlignItems(ui.Center).Children(func() {
			ui.Combobox(c, &m.member, a.modelOptions(false)).Label(a.T("model.members")).Placeholder("provider/model").Grow(1)
			bad := strings.TrimSpace(m.member) == "" || store.IsPoolSyntax(m.member) || slices.Contains(pool.Models, m.member) || store.ValidateModelSelection(*cfg, m.member) != nil
			if ui.Button(c, a.T("common.add")).Disabled(bad).Clicked() {
				pool.Models = append(pool.Models, m.member)
				m.member = ""
			}
		})
		if m.name != "" && len(pool.Models) > 0 && !valid() {
			ui.Text(c, a.T("model.invalid")).TextColor(pal(c).Danger)
		}
	}, a.T("common.done"), valid, func() {
		if cfg.Pools == nil {
			cfg.Pools = map[string]store.PoolConfig{}
		}
		cfg.Pools[m.name] = *pool
	})
}

func (a *App) openSingle(name string) {
	m := &a.models
	m.name, m.editing, m.individualOpen, m.rev = name, name, true, a.cfg.revision
	m.single = a.cfg.work.Models[name]
}

func (a *App) individualView(c *ui.Context) {
	cfg := &a.cfg.work
	sectionTitle(c, a.T("model.individual"), func() {
		ui.Spacer(c)
		if ui.Button(c, a.T("common.add")).Clicked() {
			a.openSingle("")
		}
	})
	if len(cfg.Models) == 0 {
		muted(c, a.T("model.emptySingle"))
	}
	for _, name := range slices.Sorted(maps.Keys(cfg.Models)) {
		v := cfg.Models[name]
		ui.Row(c.Key("single-"+name)).FillWidth().Gap(sp2).AlignItems(ui.Center).Padding(sp2, 0).Children(func() {
			ui.Text(c, name).SingleLine().Tooltip(name).Grow(1)
			if v.MaxConcurrency > 0 {
				muted(c, a.Tf("model.max", v.MaxConcurrency))
			}
			if v.Effort != "" {
				muted(c, a.T("opt."+v.Effort))
			}
			if ui.Button(c, a.T("common.edit")).Clicked() {
				a.openSingle(name)
			}
			if dangerButton(c, a.T("common.remove")).Clicked() {
				delete(cfg.Models, name)
			}
		})
	}
}

func (a *App) modelDialogs(c *ui.Context) {
	m := &a.models
	cfg := &a.cfg.work
	a.providerDialogs(c)
	if m.rev != a.cfg.revision {
		m.poolOpen = false
		m.individualOpen = false
	}
	a.poolDialog(c)
	a.formDialog(c.Key("individual"), a.T("model.individual"), &m.individualOpen, func() {
		if m.editing != "" {
			kv(c, a.T("pr.model"), m.name)
		} else {
			fieldRow(c, a.T("pr.model"), "", func() { ui.Combobox(c, &m.name, a.modelOptions(false)).Label(a.T("pr.model")).Grow(1) })
		}
		optInt(c, a, "model.concurrency", a.T("model.concurrency"), "", "", &m.single.MaxConcurrency, a.T("set.automatic"))
		effortField(c, a, &m.single.Effort, cfg.Effort)
		optText(c, a, "model.idle", a.T("field.idle"), a.T("field.duration"), &m.single.IdleTimeout, cfg.IdleTimeout)
		a.protocolField(c, &m.single.Protocol)
	}, a.T("common.done"), func() bool {
		_, dup := cfg.Models[m.name]
		return (m.editing != "" || !dup) && !store.IsPoolSyntax(m.name) && strings.TrimSpace(m.name) != "" && strings.TrimSpace(m.name) == m.name
	}, func() {
		if cfg.Models == nil {
			cfg.Models = map[string]store.ModelSettings{}
		}
		cfg.Models[m.name] = m.single
	})
}

func init() {
	register(map[string]msg{
		"model.choosePlaceholder": {"选择或输入 provider/model 或 @模型池", "Choose provider/model or @pool", "provider/model または @プールを選択"},
		"model.pools":             {"模型池", "Model pools", "モデルプール"},
		"model.newPool":           {"添加模型池", "Add pool", "プール追加"},
		"model.inUse":             {"请先替换使用此模型池的配置", "Replace references to this pool first", "先にこのプールの参照を解除してください"},
		"model.emptyPools":        {"尚未配置模型池", "No model pools", "プールなし"},
		"model.poolName":          {"模型池名称", "Pool name", "プール名"},
		"model.strategy":          {"选择策略", "Strategy", "選択方式"},
		"model.failover":          {"顺序回退", "Failover", "順次切り替え"},
		"model.round_robin":       {"轮询", "Round robin", "ラウンドロビン"},
		"model.overflow":          {"允许溢出", "Allow overflow", "オーバーフローを許可"},
		"model.overflowHint":      {"当前模型并发已满时，允许调度到池中其他模型", "Use another member when the current model is at capacity", "現在のモデルが上限に達したら他のモデルを使用"},
		"model.members":           {"模型顺序", "Model order", "モデル順"},
		"model.invalid":           {"名称重复或模型池配置无效", "Duplicate name or invalid pool settings", "名前の重複または設定エラー"},
		"model.individual":        {"单模型设置", "Per-model settings", "モデル別設定"},
		"model.emptySingle":       {"所有模型使用默认配置", "All models use defaults", "全モデルで既定値を使用"},
		"model.max":               {"并发 %d", "Concurrency %d", "同時実行 %d"},
		"model.concurrency":       {"最大并发", "Max concurrency", "最大同時実行数"},
	})
}
