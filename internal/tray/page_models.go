package tray

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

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
	pickerCommit               func() bool
	pickerBlocked              bool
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

func (a *App) protocolField(p *string) {
	optChoice(a, a.T("model.protocol"), "", p, a.choices(store.ProtocolOpenAIChat, store.ProtocolOpenAIResponses, store.ProtocolAnthropic), a.T("set.automatic"))
}

func poolReferenced(cfg store.Config, name string) bool {
	match := func(s string) bool { return strings.EqualFold(s, "@"+name) }
	for key := range cfg.Models {
		if match(key) {
			return true
		}
	}
	return match(cfg.Model) || slices.ContainsFunc(cfg.Repos, func(r store.RepoConfig) bool { return match(r.Model) }) ||
		slices.ContainsFunc(cfg.Owners, func(o store.OwnerConfig) bool { return match(o.Model) }) ||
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
		actionButton(a.T("model.newPool"), func() {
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
			rejected := a.rejectedModels()
			for _, name := range slices.Sorted(maps.Keys(cfg.Pools)) {
				poolName := name
				pool := cfg.Pools[poolName]
				ui.Row().Key("pool-"+poolName).Style(fillW, s.Padding(sp2, 0), s.Gap(sp2), s.Align(s.Center)).Children(func() {
					ui.Column().Style(grow1, s.Gap(sp1)).Children(func() {
						ui.Text("@" + poolName).Style(s.FontWeight(s.Semibold))
						members := strings.Join(pool.Models, " → ")
						muted(members).Style(s.MaxLines(2)).Tooltip(members)
						if issue := poolMembersIssue(*cfg, pool.Models, rejected); issue != "" {
							ui.Text(a.T(issue)).Style(fillW, s.TextColor(colDangerInk))
						}
					})
					muted(a.T("model." + fallback(pool.Strategy, store.PoolStrategyFailover)))
					actionButton(a.T("common.edit"), func() {
						a.openPool(poolName)
					})
					inUse := poolReferenced(*cfg, poolName)
					rm := dangerButton(a.T("common.remove"), func() {
						delete(cfg.Pools, poolName)
						a.applyConfigEdits()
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
		return store.ValidatePools(map[string]store.PoolConfig{m.name: *pool}) == nil &&
			poolMembersIssue(*cfg, pool.Models, a.rejectedModels()) == ""
	}
	memberIssue := func(rejected map[string]bool) string {
		if issue := concreteModelIssue(*cfg, m.member, rejected); issue != "" {
			return issue
		}
		endpoint := store.CanonicalModelEndpoint(*cfg, m.member)
		for _, member := range pool.Models {
			if store.CanonicalModelEndpoint(*cfg, member) == endpoint {
				return "model.duplicateMember"
			}
		}
		return ""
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
				rejected := a.rejectedModels()
				for j, member := range pool.Models {
					idx := j
					mem := member
					ui.Row().Key(idx).Style(fillW, s.Gap(sp2), s.Align(s.Center)).Children(func() {
						label := ui.Text(fmt.Sprintf("%d    %s", idx+1, mem)).Style(s.SingleLine(true), grow1).Tooltip(mem)
						if issue := concreteModelIssue(*cfg, mem, rejected); issue != "" {
							label.Style(s.TextColor(colDangerInk)).Tooltip(a.T(issue))
						}
						plainIcon(a.T("rule.up"), "chevron-up", func() {
							moveItem(pool.Models, idx, idx-1)
							a.bump()
						}).Disabled(idx == 0)
						plainIcon(a.T("rule.down"), "chevron-down", func() {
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
			modelInput(memberSig, func() []string {
				a.watch()
				return a.modelOptions(false)
			}).Placeholder(a.T("model.idHint")).Label(a.T("model.members")).Style(grow1).OnChange(func() {
				m.member = memberSig.Peek()
				a.bump()
			})
			actionButton(a.T("common.add"), func() {
				pool.Models = append(pool.Models, m.member)
				m.member = ""
				a.bump()
			}).Disabled(func() bool {
				a.watch()
				return m.member == "" || memberIssue(a.rejectedModels()) != ""
			})
		})
		ui.Dynamic(func() {
			a.watch()
			rejected := a.rejectedModels()
			issue := poolMembersIssue(*cfg, pool.Models, rejected)
			if issue == "" && m.member != "" {
				issue = memberIssue(rejected)
			}
			if issue == "" && m.name != "" && len(pool.Models) > 0 && !valid() {
				issue = "model.invalid"
			}
			if issue != "" {
				ui.Text(a.T(issue)).Style(fillW, s.TextColor(colDangerInk))
			}
		})
	}, a.T("common.done"), func() bool { return m.member == "" && valid() }, func() {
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

// Old settings can intentionally define different overrides for two
// spellings. Keep both editable, but prevent adding another alias.
func modelAliasExists(cfg store.Config, name, editing string) bool {
	endpoint := store.CanonicalModelEndpoint(cfg, name)
	for key := range cfg.Models {
		if key != editing && store.CanonicalModelEndpoint(cfg, key) == endpoint {
			return true
		}
	}
	return false
}

func (a *App) individualView() {
	cfg := &a.cfg.work
	sectionTitle(a.T("model.individual"), func() {
		ui.Spacer()
		actionButton(a.T("common.add"), func() {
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
					ui.Column().Style(grow1, s.Gap(sp1)).Children(func() {
						ui.Text(modelName).Style(fillW, s.SingleLine(true)).Tooltip(modelName)
						var summary []string
						if v.ContextWindow > 0 {
							summary = append(summary, a.Tf("model.contextValue", v.ContextWindow))
						}
						if v.MaxOutput > 0 {
							summary = append(summary, a.Tf("model.outputValue", v.MaxOutput))
						}
						if v.MaxPRConcurrency > 0 {
							summary = append(summary, a.Tf("model.maxPR", v.MaxPRConcurrency))
						}
						if v.MaxConcurrency > 0 {
							summary = append(summary, a.Tf("model.max", v.MaxConcurrency))
						}
						if v.Effort != "" {
							summary = append(summary, a.T("opt."+v.Effort))
						}
						if len(summary) > 0 {
							muted(strings.Join(summary, "   ·   ")).Style(fillW)
						}
						if modelAliasExists(*cfg, modelName, modelName) {
							ui.Text(a.T("model.alias")).Style(fillW, s.TextColor(s.Palette.Warning))
						}
					})
					actionButton(a.T("common.edit"), func() {
						a.openSingle(modelName)
					})
					dangerButton(a.T("common.remove"), func() {
						delete(cfg.Models, modelName)
						a.applyConfigEdits()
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
	issue := func() string {
		if m.editing == "" {
			if key := concreteModelIssue(*cfg, m.name, a.rejectedModels()); key != "" {
				return key
			}
			if modelAliasExists(*cfg, m.name, "") {
				return "model.duplicateSetting"
			}
		}
		if v := m.single.IdleTimeout; v != "" {
			if d, err := time.ParseDuration(v); err != nil || d < 0 {
				return "field.duration"
			}
		}
		return ""
	}
	a.formDialog(a.T("model.individual"), &m.individualOpen, func() {
		ui.Show(func() bool { a.watch(); return m.editing != "" }, func() {
			kv(a.T("pr.model"), func() string { a.watch(); return m.name })
		}, func() {
			fieldRow(a.T("pr.model"), "", func() {
				modelInput(nameSig, func() []string {
					a.watch()
					return a.modelOptions(false)
				}).Placeholder(a.T("model.idHint")).Label(a.T("pr.model")).Style(grow1).OnChange(func() {
					m.name = nameSig.Peek()
					a.bump()
				})
			})
		})
		concrete := func() bool { a.watch(); return !store.IsPoolSyntax(m.editing) }
		ui.Show(concrete, func() {
			optInt(a, "model.context_window", a.T("model.contextWindow"), "", a.T("model.tokens"), &m.single.ContextWindow, a.T("set.automatic"))
			optInt(a, "model.max_output", a.T("model.maxOutput"), "", a.T("model.tokens"), &m.single.MaxOutput, a.T("set.automatic"))
			optInt(a, "model.pr_concurrency", a.T("model.prConcurrency"), "", "", &m.single.MaxPRConcurrency, a.T("set.automatic"))
			optInt(a, "model.concurrency", a.T("model.concurrency"), "", "", &m.single.MaxConcurrency, a.T("set.automatic"))
			ui.Dynamic(func() {
				a.watch()
				if m.name == "" || store.IsPoolSyntax(m.name) {
					return
				}
				base := *cfg
				base.Models = maps.Clone(cfg.Models)
				delete(base.Models, m.name)
				pr, workers := base.Concurrency, store.EffectiveWorkerConcurrency(base)
				if pr <= 0 {
					pr = store.DefaultConfig().Concurrency
				}
				inherited := store.ResolveModelSettings(base, m.name)
				effective := func(n, global int) int {
					if n <= 0 {
						return global
					}
					return min(n, global)
				}
				resetPR := effective(inherited.MaxPRConcurrency, pr)
				resetWorkers := effective(inherited.MaxConcurrency, workers)
				limits := a.Tf("model.cleared", resetPR, resetWorkers)
				if m.single.MaxPRConcurrency > pr || m.single.MaxConcurrency > workers {
					if m.single.MaxPRConcurrency > 0 {
						resetPR = min(m.single.MaxPRConcurrency, pr)
					}
					if m.single.MaxConcurrency > 0 {
						resetWorkers = min(m.single.MaxConcurrency, workers)
					}
					limits += " · " + a.Tf("model.effective", resetPR, resetWorkers)
				}
				muted(limits).Style(fillW)
			})
		})
		effortField(a, &m.single.Effort, cfg.Effort)
		optText(a, "model.idle", a.T("field.idle"), a.T("field.duration"), &m.single.IdleTimeout, cfg.IdleTimeout)
		ui.Show(concrete, func() { a.protocolField(&m.single.Protocol) })
		ui.Dynamic(func() {
			a.watch()
			if key := issue(); m.name != "" && key != "" {
				ui.Text(a.T(key)).Style(fillW, s.TextColor(colDangerInk))
			}
		})
	}, a.T("common.done"), func() bool {
		return m.name != "" && issue() == ""
	}, func() {
		if cfg.Models == nil {
			cfg.Models = map[string]store.ModelSettings{}
		}
		cfg.Models[m.name] = m.single
	})
}

func init() {
	register(map[string]msg{
		"model.choosePlaceholder": {"选择或输入模型名或 @模型池", "Choose or enter a model or @pool", "モデル名または @プールを選択・入力"},
		"model.idHint":            {"模型名或 provider/model", "Model ID or provider/model", "モデル名または provider/model"},
		"model.syntax":            {"首选供应商可直接填模型名，名称含 / 时在前面加 //。也可填 provider/model 或 @模型池。", "For the preferred provider, enter a model ID. Prefix IDs containing / with //. You can also use provider/model or @pool.", "優先プロバイダーではモデル名を入力します。/ を含む名前は先頭に // を付けます。provider/model または @プールも使えます。"},
		"model.needProvider":      {"请先添加供应商", "Add a provider first", "先にプロバイダーを追加してください"},
		"model.badName":           {"请检查模型名和供应商名称", "Check the model ID and provider name", "モデル名とプロバイダー名を確認してください"},
		"model.noTools":           {"该模型不支持工具调用", "This model does not support tool calls", "このモデルはツール呼び出しに対応していません"},
		"model.badPool":           {"模型池不存在或成员不可用", "This pool is missing or has unavailable members", "プールが存在しないか、利用できないモデルが含まれています"},
		"model.duplicateMember":   {"模型池已包含此模型", "This model is already in the pool", "このモデルは既にプールに含まれています"},
		"model.duplicateSetting":  {"该模型已有设置，请编辑已有条目", "Settings already exist for this model. Edit the existing entry.", "このモデルには設定があります。既存の項目を編集してください。"},
		"model.alias":             {"另有设置指向同一模型", "Another entry targets this model", "同じモデルを指す設定が他にもあります"},
		"model.contextWindow":     {"上下文窗口", "Context window", "コンテキスト長"},
		"model.maxOutput":         {"最大输出", "Max output", "最大出力"},
		"model.contextValue":      {"上下文 %d", "Context %d", "コンテキスト %d"},
		"model.outputValue":       {"输出 %d", "Output %d", "出力 %d"},
		"model.tokens":            {"Token", "tokens", "トークン"},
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
		"model.maxPR":             {"PR 上限 %d", "PR cap %d", "PR上限 %d"},
		"model.prConcurrency":     {"单模型 PR 上限", "Max PR concurrency", "モデル別 PR 上限"},
		"model.max":               {"工作线程 %d", "Workers %d", "ワーカー %d"},
		"model.concurrency":       {"工作线程上限", "Max workers", "ワーカー上限"},
		"model.cleared":           {"清除后生效的上限：PR %d，工作线程 %d", "Limits after reset: %d PRs, %d workers", "リセット後の上限は PR %d 件、ワーカー %d 個"},
		"model.effective":         {"当前有效上限：PR %d，工作线程 %d", "Effective limits: %d PRs, %d workers", "実効上限は PR %d 件、ワーカー %d 個"},
	})
}
