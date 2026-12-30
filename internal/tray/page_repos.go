package tray

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	cuiChoice "github.com/ELY-Open-Source/CrychicUI/choice"
	"github.com/ELY-Open-Source/CrychicUI/input"
	"github.com/ELY-Open-Source/CrychicUI/navigation"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

const (
	repoFilterWatched = iota
	repoFilterExcluded
	repoFilterAll
	repoFilterProblem
)

type reposPage struct {
	inviteIdentity            string
	inviteVersion             string
	tab, filter               int
	query, selected           string
	table                     sortedTable
	split                     float32
	discovery, adding, invite bool
	owners                    []string
	forks                     bool
	name                      string
	inviteRepo                string
	editorRev                 string
	rule                      ruleEditor
	reviewOpen, limitsOpen    bool
}

type repositoryRow struct {
	engine.WatchRepo
	tokens            int64
	overrides, status string
	problem, watched  bool
}

func (a *App) reposView() {
	p := &a.repos
	ui.Show(func() bool {
		a.watch()
		return !a.cfg.loaded
	}, func() {
		emptyState(a.T("nav.repos"), a.T("common.loading"))
	}, func() {
		a.reposLoadedView(p)
	})
}

func (a *App) reposLoadedView(p *reposPage) {
	tabNames := []string{a.T("repo.list"), a.T("repo.rules")}
	tabSig := bindValue(a, func() string {
		if p.tab == 1 {
			return tabNames[1]
		}
		return tabNames[0]
	})

	pageHeader(a.T("nav.repos"), func() {
		ui.Show(func() bool { a.watch(); return p.tab == 0 }, func() {
			ui.Show(func() bool {
				a.watch()
				return p.selected == "" && a.snap.Status.Assistant && a.snap.Status.AssistantDrafts
			}, func() {
				actionButton(a.T("repo.askAssistant"), func() {
					a.openAssistant(a.T("asst.prefillRepos"))
				}).Disabled(func() bool { a.watch(); return !a.snap.Online })
			})
			primaryButton(a.T("repo.add"), func() {
				p.name = ""
				p.adding = true
				p.editorRev = a.cfg.revision
				a.bump()
			})
		}, func() {
			a.askButton(a.T("repo.askAssistant"), func() { a.openAssistant("") })
			actionButton(a.T("rule.preview"), func() {
				a.previewRules()
			}).Disabled(func() bool {
				a.watch()
				return a.isBusy("rule.preview") || !a.configReady()
			})
			primaryButton(a.T("rule.add"), func() {
				a.editRule(-1)
			})
		})
	})

	// Tabs pad their labels by sp3; the inset lines them up with the title.
	ui.Row().Style(fillW, s.Padding(0, sp5, sp3, sp5-sp3)).Children(func() {
		navigation.UnderlineTabs(a.T("nav.repos"), tabNames, tabSig).OnChange(func() {
			if tabSig.Peek() == tabNames[1] {
				p.tab = 1
			} else {
				p.tab = 0
			}
			a.bump()
		})
	})

	size := ui.Current().Size()
	ui.DynamicOn(func() int {
		a.watch()
		return p.tab
	}, func(tab int) {
		if tab == 1 {
			a.rulesView()
			return
		}
		ui.Column().Style(fillW, growV).Children(func() {
			ui.Show(func() bool { a.watch(); return a.snap.InventoryErr != nil }, func() {
				ui.Dynamic(func() {
					a.watch()
					if a.snap.InventoryErr != nil {
						banner(toneWarning, firstLine(errText(a.snap.InventoryErr)), "", nil)
					}
				})
			})
			a.repoToolbar()
			ui.DynamicOn(func() string {
				a.watch()
				if p.selected == "" {
					return "table"
				}
				if size.Get().Width < 1010 {
					return "detail"
				}
				return "split"
			}, func(mode string) {
				switch mode {
				case "table":
					a.repoTable(false)
				case "detail":
					a.repoDetail()
				default:
					if p.split == 0 {
						p.split = 370
					}
					splitSig := bindSignal(a, &p.split)
					ui.Split(splitSig, func() { a.repoTable(true) }, func() { a.repoDetail() }).
						Reset(370).
						Limits(ui.SplitLimits{FirstMin: 280, SecondMin: 490}).
						Style(growV, fillW).
						OnChange(func() {
							p.split = splitSig.Peek()
						})
				}
			})
			a.repoModals()
		})
	})
}

func (a *App) repoToolbar() {
	p := &a.repos
	cfg := &a.cfg.work
	size := ui.Current().Size()
	ui.Row().Style(fillW, s.Gap(sp2), s.Align(s.Center), s.Padding(0, sp5, sp3, sp5)).Children(func() {
		discoveryLabel := func() string {
			a.watch()
			names := strings.Join(cfg.Watch.Owners, ", ")
			if names == "" {
				names = a.T("common.none")
			}
			return a.Tf("repo.discovery", names)
		}
		muted(discoveryLabel).Style(grow1, s.SingleLine(true)).Tooltip(discoveryLabel)
		ui.Show(func() bool { a.watch(); return len(cfg.Routes) > 0 }, func() {
			muted(func() string { a.watch(); return a.Tf("repo.ruleCount", len(cfg.Routes)) }).Style(s.SingleLine(true))
		})
		ui.Show(func() bool {
			a.watch()
			return a.snap.Inventory.LastFullCoverageAt != nil && size.Get().Width >= 1100
		}, func() {
			muted(func() string {
				a.watch()
				if t := a.snap.Inventory.LastFullCoverageAt; t != nil {
					return a.Tf("repo.last", fmtClock(*t))
				}
				return ""
			}).Style(s.SingleLine(true))
		})
		actionButton(a.T("repo.scope"), func() {
			p.owners = slices.Clone(cfg.Watch.Owners)
			p.forks = cfg.Watch.IncludeForks
			p.discovery = true
			p.editorRev = a.cfg.revision
			a.bump()
		})
		actionButton(a.T("repo.scan"), a.scanRepositories).Disabled(func() bool {
			a.watch()
			return !a.snap.Online || a.isBusy("scan")
		})
	})
	ownerErr := ui.NewMemo(func() string {
		a.watch()
		for _, owner := range a.snap.Inventory.Owners {
			if len(owner.Errors) > 0 || owner.Persistence == "failed" || owner.State == "failed" {
				return owner.Name + " · " + strings.Join(owner.Errors, ", ")
			}
		}
		return ""
	})
	ui.Show(func() bool { return ownerErr.Get() != "" }, func() {
		ui.Dynamic(func() {
			if msg := ownerErr.Get(); msg != "" {
				banner(toneWarning, msg, "", nil)
			}
		})
	})
}

func (a *App) repoRows() ([]repositoryRow, [4]int) {
	p := &a.repos
	cfg := a.cfg.work
	configs := store.RepoIndex(cfg)
	resolver := watch.NewScopeResolver(cfg)
	inv := a.snap.Inventory.Repos
	all := slices.Clone(inv)
	seen := map[string]bool{}
	for _, repo := range inv {
		seen[store.RepoKey(repo.Name)] = true
	}
	for _, r := range cfg.Repos {
		key := store.RepoKey(r.Name)
		if !seen[key] {
			all = append(all, engine.WatchRepo{Name: r.Name, ScopeReason: "pending_discovery"})
			seen[key] = true
		}
	}
	counts := [4]int{}
	var rows []repositoryRow
	q := strings.ToLower(strings.TrimSpace(p.query))
	for _, r := range all {
		key := store.RepoKey(r.Name)
		facts := watch.RepoFacts{
			Listed:            slices.Contains(r.Sources, "owner"),
			Disabled:          slices.Contains(r.Flags, "disabled"),
			Archived:          slices.Contains(r.Flags, "archived"),
			Fork:              slices.Contains(r.Flags, "fork"),
			Invitation:        slices.Contains(r.Sources, "invitation"),
			Blocked:           r.ScopeReason == "retained_blocked",
			PreviouslyInScope: r.InScope,
		}
		scope := resolver.Resolve(r.Name, facts)
		row := repositoryRow{WatchRepo: r, watched: scope.InScope, tokens: a.snap.Status.Watch.RepoDayTokens[key]}
		row.problem = r.Stale || r.ErrorCode != nil || r.AutoHoldReason != "" ||
			r.Scan == "blocked" || r.Scan == "failed" || r.Scan == "rate_limited" ||
			r.ReadPulls == "no_access" || r.WriteReview == "no_access" ||
			r.ReadPulls == "pending_invitation" || r.WriteReview == "pending_invitation" ||
			slices.Contains(r.Sources, "invitation") || len(configs[key]) > 1 || !store.ValidRepoName(key)
		if ids := configs[key]; len(ids) == 1 {
			local := cfg.Repos[ids[0]]
			row.overrides = a.overrideLabels(local)
		}
		row.status = a.T("repo.excluded")
		if row.watched {
			row.status = a.T("repo.watched")
		}
		if r.InScope != row.watched {
			row.status = a.T("repo.pending")
		}
		if row.problem {
			row.status = a.T("repo.problem")
		}
		matches := [4]bool{row.watched, !row.watched, true, row.problem}
		for i, on := range matches {
			if on {
				counts[i]++
			}
		}
		if matches[p.filter] && strings.Contains(key, q) {
			rows = append(rows, row)
		}
	}
	order := p.table.order
	slices.SortStableFunc(rows, func(a, b repositoryRow) int {
		var n int
		switch order.Column {
		case "status":
			n = cmp.Compare(a.status, b.status)
		case "tokens":
			n = cmp.Compare(a.tokens, b.tokens)
		case "open":
			n = cmp.Compare(a.count(), b.count())
		case "overrides":
			n = cmp.Compare(a.overrides, b.overrides)
		case "name":
			n = cmp.Compare(store.RepoKey(a.Name), store.RepoKey(b.Name))
		default:
			n = cmp.Compare(b.count(), a.count())
		}
		if order.Descending {
			return -n
		}
		return n
	})
	return rows, counts
}

func (r repositoryRow) count() int {
	if r.OpenCount == nil {
		return -1
	}
	return *r.OpenCount
}

func (a *App) overrideLabels(r store.RepoConfig) string {
	var labels []string
	add := func(changed bool, k string) {
		if changed {
			labels = append(labels, a.T(k))
		}
	}
	add(r.Model != "", "pr.model")
	add(r.AutoPost != nil, "field.auto")
	add(r.Effort != "", "field.effort")
	add(r.Intensity != "", "field.intensity")
	add(r.Plan != "", "field.plan")
	add(r.MaxLines > 0, "field.lines")
	add(r.Timeout != "", "field.timeout")
	add(r.IdleTimeout != "", "field.idle")
	add(r.Language != "", "field.lang")
	add(r.TokensPerDay > 0, "field.tokens")
	add(r.InlineMinSeverity != "", "field.threshold")
	add(len(r.GeneratedGlobs) > 0, "field.globs")
	return strings.Join(labels, " · ")
}

type repoRowsSnap struct {
	rows   []repositoryRow
	counts [4]int
}

func (a *App) repoTable(compact bool) {
	p := &a.repos
	t := &p.table
	size := ui.Current().Size()
	margin := float32(sp5)
	if compact {
		margin = sp3
	}

	snapMemo := ui.NewMemoFunc(func() repoRowsSnap {
		a.watch()
		rows, counts := a.repoRows()
		return repoRowsSnap{rows: rows, counts: counts}
	}, nil)
	rowsMemo := ui.NewMemoFunc(func() []repositoryRow {
		return snapMemo.Get().rows
	}, nil)
	countsMemo := ui.NewMemo(func() [4]int {
		return snapMemo.Get().counts
	})

	filterKeys := []string{"watched", "excluded", "all", "problem"}
	filters := func() {
		ui.DynamicOn(countsMemo.Get, func(count [4]int) {
			opts := make([]string, len(filterKeys))
			for j, k := range filterKeys {
				opts[j] = fmt.Sprintf("%s %d", a.T("repo."+k), count[j])
			}
			filterLabel := bindValue(a, func() string {
				if p.filter >= 0 && p.filter < len(opts) {
					return opts[p.filter]
				}
				return opts[0]
			})
			if compact {
				cuiChoice.Dropdown(a.T("repo.status"), opts, filterLabel).OnChange(func() {
					p.filter = max(0, slices.Index(opts, filterLabel.Peek()))
					a.bump()
				})
			} else {
				navigation.UnderlineTabs(a.T("repo.status"), opts, filterLabel).OnChange(func() {
					p.filter = max(0, slices.Index(opts, filterLabel.Peek()))
					a.bump()
				})
			}
		})
	}

	querySig := bindSignal(a, &p.query)
	narrow := ui.NewMemo(func() bool {
		return compact || size.Get().Width < 1050
	})

	ui.Column().Style(growV, fillW, s.Padding(0, margin, sp4, margin), s.Gap(sp3)).Children(func() {
		ui.Row().Style(fillW, s.Gap(sp3), s.Align(s.Center)).Children(func() {
			input.SearchInput(querySig, input.SearchInputOptions{
				Placeholder: a.T("repo.search"),
			}).Style(grow1).OnChange(func() {
				p.query = querySig.Peek()
				a.bump()
			})
			ui.Show(func() bool { return !narrow.Get() }, filters)
		})
		ui.Show(narrow.Get, filters)

		cols := []ui.TableColumn{
			{ID: "name", Title: a.T("nav.repos"), Sortable: true},
			{ID: "status", Title: a.T("repo.status"), Width: 106, Sortable: true},
		}
		if !compact {
			cols = append(cols,
				ui.TableColumn{ID: "open", Title: a.T("repo.open"), Width: 96, Align: s.End, Sortable: true},
				ui.TableColumn{ID: "tokens", Title: a.T("repo.tokens"), Width: 122, Align: s.End, Sortable: true},
				ui.TableColumn{ID: "overrides", Title: a.T("repo.overrides"), Width: 220, Sortable: true},
			)
		}
		ui.Show(func() bool { return len(rowsMemo.Get()) > 0 }, func() {
			selectionPanel().Children(func() {
				sortedDataTable(
					a,
					a.T("nav.repos"),
					rowsMemo,
					func(r repositoryRow) string { return store.RepoKey(r.Name) },
					cols,
					func(r repositoryRow, col int) {
						val := "—"
						switch col {
						case 0:
							val = r.Name
						case 1:
							tn := toneNeutral
							if r.watched {
								tn = toneSuccess
							}
							if r.problem {
								tn = toneWarning
							}
							ui.Row().Style(s.Gap(sp2), s.Align(s.Center)).Children(func() {
								dot(tn)
								ui.Text(r.status).Style(s.SingleLine(true))
							})
							return
						case 2:
							if r.OpenCount != nil {
								val = fmt.Sprint(*r.OpenCount)
							}
						case 3:
							if r.tokens > 0 {
								val = fmtTokens(r.tokens)
							}
						case 4:
							if r.overrides != "" {
								val = r.overrides
							}
						}
						ui.Text(val).Style(s.SingleLine(true)).TruncateMiddle().Tooltip(val)
					},
					t,
					0,
					func(key string) {
						for _, r := range rowsMemo.Peek() {
							if store.RepoKey(r.Name) == key {
								p.selected = r.Name
								t.selected = key
								break
							}
						}
					},
				).Style(fillW, growV)
			})
		}, func() {
			muted(func() string {
				a.watch()
				if !a.snap.InventoryLoaded || a.snap.Inventory.State == "loading" {
					return a.T("common.loading")
				}
				return a.T("repo.empty")
			})
		})
	})
}

func (p *reposPage) clearInvite() {
	p.invite, p.inviteRepo, p.inviteIdentity, p.inviteVersion = false, "", "", ""
}

// Both the opener and the confirmation must refer to an invitation in
// the current account's own successful inventory read.
func (s *Snapshot) hasInvitation(name, login, version string) bool {
	inv := s.Inventory
	if !s.Online || s.accountPending || !s.InventoryLoaded || s.InventoryErr != nil || s.ConfigErr != nil ||
		s.AuthErr != nil && !missingEndpoint(s.AuthErr) || s.Auth.IdentityError != "" || s.Auth.WebLogin.InProgress() ||
		login == "" || !sameLogin(login, s.login()) || !sameLogin(inv.Login, login) || inv.InventoryVersion != version ||
		version != "" && s.Status.InventoryVersion != "" && version != s.Status.InventoryVersion {
		return false
	}
	return slices.ContainsFunc(inv.Repos, func(r engine.WatchRepo) bool {
		return strings.EqualFold(r.Name, name) && slices.Contains(r.Sources, "invitation")
	})
}

func (a *App) scanRepositories() {
	a.do("scan", func(ctx context.Context) error { _, err := a.client.RefreshWatch(ctx); return err }, func(err error) {
		if err != nil {
			a.toastErr(err)
			return
		}
		a.toast(a.T("repo.scanning"))
		a.requestReload(func(r *reloadFlags) { r.inventory = true })
	})
}

func (a *App) canAcceptInvite(name, login, version string) bool {
	if a.isBusy("invitation") || !sameLogin(a.invitationLogin(), login) || !a.snap.hasInvitation(name, login, version) {
		return false
	}
	// A refresh can be waiting for the next frame while this frame handles a click.
	a.mu.Lock()
	latest := a.last
	a.mu.Unlock()
	return latest == nil || latest == a.snap || latest.accountEpoch == a.snap.accountEpoch && latest.hasInvitation(name, login, version)
}

func (a *App) repoModals() {
	p := &a.repos
	cfg := &a.cfg.work

	ui.Watch(func() bool {
		a.watch()
		return p.invite && (!strings.EqualFold(p.selected, p.inviteRepo) || !a.canAcceptInvite(p.inviteRepo, p.inviteIdentity, p.inviteVersion))
	}, func(stale, _ bool) {
		if stale {
			p.clearInvite()
			a.bump()
		}
	})

	ui.Watch(func() bool {
		a.watch()
		return (p.adding || p.discovery) && p.editorRev != a.cfg.revision
	}, func(stale, _ bool) {
		if stale {
			p.adding = false
			p.discovery = false
			a.bump()
		}
	})

	a.formDialog(a.T("repo.add"), &p.adding, func() {
		textField(a, "repo.new", a.T("nav.repos"), &p.name, "owner/repo")
		ui.Show(func() bool {
			a.watch()
			return p.name != "" && !store.ValidRepoName(p.name)
		}, func() {
			ui.Text(a.T("repo.invalid")).Style(s.TextColor(colDangerInk))
		})
	}, a.T("common.add"), func() bool { return store.ValidRepoName(p.name) }, func() {
		name := strings.TrimSpace(p.name)
		if len(store.RepoIndices(*cfg, name)) == 0 {
			r := store.RepoConfig{Name: name}
			r.SetWatchMode(store.RepoWatchInclude)
			cfg.Repos = append(cfg.Repos, r)
		}
		p.selected = name
		p.query = ""
		p.filter = repoFilterAll
	})

	forksSig := bindSignal(a, &p.forks)
	a.formDialog(a.T("repo.auto"), &p.discovery, func() {
		a.tokensField("repo.owners", &p.owners, nil)
		cuiChoice.Check(a.T("repo.forks"), forksSig).
			Disabled(func() bool { a.watch(); return !a.snap.Status.Workbench }).
			OnChange(func() {
				p.forks = forksSig.Peek()
				a.bump()
			})
		actionButton(a.T("repo.authorRules"), func() {
			p.discovery = false
			p.tab = 1
			a.changeSetting(func() {
				cfg.Watch.Owners = slices.Clone(p.owners)
				cfg.Watch.IncludeForks = p.forks
			})
		}).Disabled(func() bool {
			a.watch()
			return slices.ContainsFunc(p.owners, func(owner string) bool { return !store.ValidOwner(owner) })
		})
		badOwners := ui.NewMemoFunc(func() []string {
			a.watch()
			var bad []string
			for _, o := range p.owners {
				if !store.ValidOwner(o) {
					bad = append(bad, o)
				}
			}
			return bad
		}, slices.Equal)
		ui.Show(func() bool { return len(badOwners.Get()) > 0 }, func() {
			ui.For(badOwners, func(o string) string { return o }, func(o string) {
				ui.Text(a.Tf("repo.badOwner", o)).Style(s.TextColor(colDangerInk))
			})
		})
	}, a.T("common.done"), func() bool {
		return !slices.ContainsFunc(p.owners, func(o string) bool { return !store.ValidOwner(o) })
	}, func() {
		cfg.Watch.Owners = slices.Clone(p.owners)
		cfg.Watch.IncludeForks = p.forks
	})

	confirmDynamic(
		a,
		&p.invite,
		func() string { return a.T("repo.accept") },
		func() string { return a.Tf("repo.ask", p.inviteIdentity, p.inviteRepo) },
		func() string { return a.T("common.confirm") },
		func() bool { return false },
		func() {
			if !a.canAcceptInvite(p.inviteRepo, p.inviteIdentity, p.inviteVersion) {
				p.clearInvite()
				return
			}
			name, login, epoch := p.inviteRepo, p.inviteIdentity, a.targetEpoch
			p.clearInvite()
			a.do("invitation", func(ctx context.Context) error {
				_, err := a.client.AcceptRepoInvitationAs(ctx, name, login)
				return err
			}, func(err error) {
				if err != nil {
					if epoch == a.targetEpoch {
						a.invitationError(err)
					}
					return
				}
				a.requestReload(func(r *reloadFlags) { r.inventory = true })
			})
		},
	)
}

func init() {
	register(map[string]msg{
		"repo.discovery":    {"自动发现   %s", "Discovery   %s", "自動検出   %s"},
		"repo.scope":        {"设置范围", "Edit scope", "監視範囲を設定"},
		"repo.ruleCount":    {"%d 条规则", "%d rules", "ルール %d 件"},
		"repo.last":         {"上次扫描 %s", "Scanned %s", "スキャン %s"},
		"repo.scan":         {"立即扫描", "Scan now", "今すぐスキャン"},
		"repo.scanning":     {"已请求扫描", "Scan requested", "スキャンを依頼しました"},
		"repo.askAssistant": {"询问助手", "Ask Assistant", "アシスタントに相談"},
		"repo.status":       {"状态", "Status", "状態"},
		"repo.watched":      {"监控中", "Watching", "監視中"},
		"repo.pending":      {"待应用", "Pending", "適用待ち"},
		"repo.excluded":     {"已排除", "Excluded", "除外"},
		"repo.problem":      {"异常", "Issues", "問題あり"},
		"repo.all":          {"全部", "All", "すべて"},
		"repo.search":       {"搜索仓库", "Search repositories", "リポジトリ検索"},
		"repo.open":         {"开放 PR", "Open PRs", "未完了 PR"},
		"repo.tokens":       {"今日 Token", "Tokens today", "本日 Token"},
		"repo.overrides":    {"覆盖项", "Overrides", "上書き項目"},
		"repo.empty":        {"当前筛选下没有仓库", "No repositories match", "一致するリポジトリなし"},
		"repo.accept":       {"接受邀请", "Accept invitation", "招待を承諾"},
		"repo.ask":          {"以 @%s 接受 %s 的 GitHub 仓库邀请？", "Accept the invitation for @%s to join %s on GitHub?", "@%s として %s への GitHub 招待を承諾しますか？"},
		"repo.list":         {"仓库列表", "Repository list", "リポジトリ一覧"},
		"repo.rules":        {"规则与人员", "Rules and people", "ルールとユーザー"},
		"repo.auto":         {"自动发现", "Discovery", "自動検出"},
		"repo.add":          {"添加仓库", "Add repository", "リポジトリを追加"},
		"repo.invalid":      {"请填写 owner/repo 格式的仓库名", "Enter a repository as owner/repo", "owner/repo の形式で入力"},
		"repo.owners":       {"用户或组织", "Users or organizations", "ユーザーまたは組織"},
		"repo.forks":        {"自动监控发现的 Fork 仓库", "Include forks in discovery", "フォークを監視対象に含める"},
		"repo.authorRules":  {"在规则中设置作者筛选", "Set author filters in rules", "ルールで作成者を絞り込む"},
		"repo.badOwner":     {"无效的账号或组织名 %s", "Invalid account or organization %s", "無効なアカウントまたは組織 %s"},
	})
}
