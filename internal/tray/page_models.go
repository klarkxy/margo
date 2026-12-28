package tray

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/ELY-Open-Source/CrychicUI/button"
	cuiChoice "github.com/ELY-Open-Source/CrychicUI/choice"
	s "github.com/egoist/mygo/style"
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
			if m.ProviderRejectsTools() {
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

func (a *App) modelPicker(key string, value *string, inherited string) {
	hint := a.T("model.choosePlaceholder")
	if inherited != "" {
		hint = a.Tf("common.inherit", inherited)
	}
	valSig := bindSignal(a, value)
	ui.Combobox(valSig, func() []string {
		a.watch()
		return a.modelOptions(true)
	}).Placeholder(hint).Key(key).Label(a.T("field.model")).Style(grow1, s.MaxWidth(380)).OnChange(func() {
		*value = valSig.Peek()
		a.bump()
	})
}

func (a *App) protocolField(p *string) {
	optChoice(a, a.T("model.protocol"), "", p, a.choices(store.ProtocolOpenAIChat, store.ProtocolOpenAIResponses, store.ProtocolAnthropic), a.T("set.automatic"))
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
	a.bump()
}

func (a *App) poolsView() {
	cfg := &a.cfg.work
	sectionTitle(a.T("model.pools"), func() {
		ui.Spacer()
		button.Outline(a.T("model.newPool"), func() {
			a.openPool("")
		})
	})
	ui.Dynamic(func() {
		a.watch()
		if len(cfg.Pools) == 0 {
			muted(a.T("model.emptyPools"))
			return
		}
		ui.Column().Style(fillW).Children(func() {
			for _, name := range slices.Sorted(maps.Keys(cfg.Pools)) {
				poolName := name
				pool := cfg.Pools[poolName]
				ui.Row().Key("pool-"+poolName).Style(fillW, s.Padding(sp2, 0), s.Gap(sp2), s.Align(s.Center)).Children(func() {
					ui.Column().Style(grow1, s.Gap(sp1)).Children(func() {
						ui.Text("@" + poolName).Style(s.FontWeight(s.Semibold))
						members := strings.Join(pool.Models, " → ")
						muted(members).Style(s.MaxLines(2)).Tooltip(members)
					})
					muted(a.T("model." + fallback(pool.Strategy, store.PoolStrategyFailover)))
					button.Outline(a.T("common.edit"), func() {
						a.openPool(poolName)
					})
					inUse := poolReferenced(*cfg, poolName)
					rm := dangerButton(a.T("common.remove"), func() {
						delete(cfg.Pools, poolName)
						a.bump()
					}).Disabled(inUse)
					if inUse {
						rm.Tooltip(a.T("model.inUse"))
					}
				})
			}
		})
	})
}

func (a *App) poolDialog() {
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

	overflowSig := bindSignal(a, &pool.Overflow)
	memberSig := bindSignal(a, &m.member)
	stratChoices := []choice{
		{store.PoolStrategyFailover, a.T("model.failover")},
		{store.PoolStrategyRoundRobin, a.T("model.round_robin")},
	}
	stratLabels := []string{stratChoices[0].label, stratChoices[1].label}
	stratSig := bindValue(a, func() string {
		if pool.Strategy == store.PoolStrategyRoundRobin {
			return stratLabels[1]
		}
		return stratLabels[0]
	})

	a.formDialog(a.T("model.pools"), &m.poolOpen, func() {
		ui.Show(func() bool { a.watch(); return m.editing == "" }, func() {
			textField(a, "pool-name", a.T("model.poolName"), &m.name, "daily")
		}, func() {
			kv(a.T("model.poolName"), func() string { a.watch(); return "@" + m.name })
		})
		fieldRow(a.T("model.strategy"), "", func() {
			cuiChoice.Dropdown(a.T("model.strategy"), stratLabels, stratSig).Style(grow1, s.MaxWidth(320)).OnChange(func() {
				if idx := slices.Index(stratLabels, stratSig.Peek()); idx >= 0 {
					pool.Strategy = stratChoices[idx].value
					a.bump()
				}
			})
		})
		ui.Row().Style(fillW, s.Gap(sp2), s.Padding(sp2, 0), s.Align(s.Center)).Children(func() {
			cuiChoice.Toggle(a.T("model.overflow"), overflowSig).OnChange(func() {
				pool.Overflow = overflowSig.Peek()
				a.bump()
			})
			infoTip(a.T("model.overflowHint"))
		})
		effortField(a, &pool.Effort, cfg.Effort)
		optText(a, "pool.idle", a.T("field.idle"), a.T("field.duration"), &pool.IdleTimeout, cfg.IdleTimeout)
		sectionTitle(a.T("model.members"), nil)
		ui.Dynamic(func() {
			a.watch()
			ui.Column().Style(fillW, s.Gap(sp1)).Children(func() {
				for j, member := range pool.Models {
					idx := j
					mem := member
					ui.Row().Key(idx).Style(fillW, s.Gap(sp2), s.Align(s.Center)).Children(func() {
						ui.Text(fmt.Sprintf("%d    %s", idx+1, mem)).Style(s.SingleLine(true), grow1).Tooltip(mem)
						button.IconButton(a.T("rule.up"), "chevron-up", func() {
							moveItem(pool.Models, idx, idx-1)
							a.bump()
						}).Disabled(idx == 0)
						button.IconButton(a.T("rule.down"), "chevron-down", func() {
							moveItem(pool.Models, idx, idx+1)
							a.bump()
						}).Disabled(idx+1 == len(pool.Models))
						dangerButton(a.T("common.remove"), func() {
							if idx < len(pool.Models) {
								pool.Models = slices.Delete(pool.Models, idx, idx+1)
								a.bump()
							}
						})
					})
				}
			})
		})
		ui.Row().Style(fillW, s.Gap(sp2), s.Align(s.Center)).Children(func() {
			ui.Combobox(memberSig, func() []string {
				a.watch()
				return a.modelOptions(false)
			}).Placeholder("provider/model").Label(a.T("model.members")).Style(grow1).OnChange(func() {
				m.member = memberSig.Peek()
				a.bump()
			})
			button.Outline(a.T("common.add"), func() {
				pool.Models = append(pool.Models, m.member)
				m.member = ""
				a.bump()
			}).Disabled(func() bool {
				a.watch()
				return strings.TrimSpace(m.member) == "" || store.IsPoolSyntax(m.member) ||
					slices.Contains(pool.Models, m.member) || store.ValidateModelSelection(*cfg, m.member) != nil
			})
		})
		ui.Show(func() bool {
			a.watch()
			return m.name != "" && len(pool.Models) > 0 && !valid()
		}, func() {
			ui.Text(a.T("model.invalid")).Style(s.TextColor(colDangerInk))
		})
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
	a.bump()
}

func (a *App) individualView() {
	cfg := &a.cfg.work
	sectionTitle(a.T("model.individual"), func() {
		ui.Spacer()
		button.Outline(a.T("common.add"), func() {
			a.openSingle("")
		})
	})
	ui.Dynamic(func() {
		a.watch()
		if len(cfg.Models) == 0 {
			muted(a.T("model.emptySingle"))
			return
		}
		ui.Column().Style(fillW).Children(func() {
			for _, name := range slices.Sorted(maps.Keys(cfg.Models)) {
				modelName := name
				v := cfg.Models[modelName]
				ui.Row().Key("single-"+modelName).Style(fillW, s.Gap(sp2), s.Align(s.Center), s.Padding(sp2, 0)).Children(func() {
					ui.Text(modelName).Style(s.SingleLine(true), grow1).Tooltip(modelName)
					if v.MaxConcurrency > 0 {
						muted(a.Tf("model.max", v.MaxConcurrency))
					}
					if v.Effort != "" {
						muted(a.T("opt." + v.Effort))
					}
					button.Outline(a.T("common.edit"), func() {
						a.openSingle(modelName)
					})
					dangerButton(a.T("common.remove"), func() {
						delete(cfg.Models, modelName)
						a.bump()
					})
				})
			}
		})
	})
}

func (a *App) modelDialogs() {
	m := &a.models
	cfg := &a.cfg.work
	a.providerDialogs()

	ui.Watch(func() bool {
		a.watch()
		return (m.poolOpen || m.individualOpen) && m.rev != a.cfg.revision
	}, func(stale, _ bool) {
		if stale {
			m.poolOpen = false
			m.individualOpen = false
			a.bump()
		}
	})

	a.poolDialog()

	nameSig := bindSignal(a, &m.name)
	a.formDialog(a.T("model.individual"), &m.individualOpen, func() {
		ui.Show(func() bool { a.watch(); return m.editing != "" }, func() {
			kv(a.T("pr.model"), func() string { a.watch(); return m.name })
		}, func() {
			fieldRow(a.T("pr.model"), "", func() {
				ui.Combobox(nameSig, func() []string {
					a.watch()
					return a.modelOptions(false)
				}).Label(a.T("pr.model")).Style(grow1).OnChange(func() {
					m.name = nameSig.Peek()
					a.bump()
				})
			})
		})
		optInt(a, "model.concurrency", a.T("model.concurrency"), "", "", &m.single.MaxConcurrency, a.T("set.automatic"))
		effortField(a, &m.single.Effort, cfg.Effort)
		optText(a, "model.idle", a.T("field.idle"), a.T("field.duration"), &m.single.IdleTimeout, cfg.IdleTimeout)
		a.protocolField(&m.single.Protocol)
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
