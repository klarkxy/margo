package tray

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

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

func (a *App) reposView(c *ui.Context) {
	p := &a.repos
	if !a.cfg.loaded {
		emptyState(c, a.T("nav.repos"), a.T("common.loading"))
		return
	}
	ui.Row(c).FillWidth().Padding(sp4, sp5, sp3, sp5).AlignItems(ui.Center).Gap(sp2).Children(func() {
		ui.Tabs(c, &p.tab, a.T("nav.repos"), a.T("repo.rules")).Label(a.T("nav.repos"))
		ui.Spacer(c)
		if p.tab == 0 {
			if p.selected == "" && a.snap.Status.Assistant && ui.Button(c, a.T("repo.askAssistant")).Disabled(!a.snap.Online).Clicked() {
				a.openAssistant(a.T("asst.prefillRepos"))
			}
			if ui.PrimaryButton(c, a.T("repo.add")).Clicked() {
				p.name = ""
				p.adding = true
				p.editorRev = a.cfg.revision
			}
		} else {
			if ui.Button(c, a.T("rule.preview")).Disabled(a.isBusy("rule.preview") || !a.configReady()).Clicked() {
				a.previewRules()
			}
			if ui.PrimaryButton(c, a.T("rule.add")).Clicked() {
				a.editRule(-1)
			}
		}
	})
	if p.tab == 1 {
		a.rulesView(c)
		return
	}
	if a.snap.InventoryErr != nil {
		banner(c, toneWarning, firstLine(errText(a.snap.InventoryErr)), "")
	}
	a.repoToolbar(c)
	if p.selected == "" {
		a.repoTable(c, false)
	} else {
		w, _ := c.Size()
		if w < 1010 {
			a.repoDetail(c)
		} else {
			if p.split == 0 {
				p.split = 370
			}
			p.split = max(280, min(p.split, w-navWidth(c)-490))
			ui.Split(c, &p.split, func() { a.repoTable(c, true) }, func() { a.repoDetail(c) }).SplitReset(370).Grow(1).FillWidth()
		}
	}
	a.repoModals(c)
}

func (a *App) repoToolbar(c *ui.Context) {
	p := &a.repos
	cfg := &a.cfg.work
	inv := a.snap.Inventory
	w, _ := c.Size()
	ui.Row(c).FillWidth().Gap(sp2).AlignItems(ui.Center).Padding(0, sp5, sp3, sp5).Children(func() {
		names := strings.Join(cfg.Watch.Owners, ", ")
		if names == "" {
			names = a.T("common.none")
		}
		label := a.Tf("repo.discovery", names)
		muted(c, label).Grow(1).SingleLine().Tooltip(label)
		if len(cfg.Routes) > 0 {
			muted(c, a.Tf("repo.ruleCount", len(cfg.Routes))).SingleLine()
		}
		if inv.LastFullCoverageAt != nil && w >= 1100 {
			muted(c, a.Tf("repo.last", fmtClock(*inv.LastFullCoverageAt))).SingleLine()
		}
		if ui.Button(c, a.T("repo.scope")).Clicked() {
			p.owners = slices.Clone(cfg.Watch.Owners)
			p.forks = cfg.Watch.IncludeForks
			p.discovery = true
			p.editorRev = a.cfg.revision
		}
		if ui.Button(c, a.T("repo.scan")).Disabled(!a.snap.Online || a.isBusy("scan")).Clicked() {
			a.do("scan", func(ctx context.Context) error { _, err := a.client.RefreshWatch(ctx); return err }, func(err error) {
				if err != nil {
					a.toastErr(err)
					return
				}
				a.toast(a.T("repo.scanning"))
				a.requestReload(func(r *reloadFlags) { r.inventory = true })
			})
		}
	})
	for _, owner := range inv.Owners {
		if len(owner.Errors) > 0 || owner.Persistence == "failed" || owner.State == "failed" {
			banner(c, toneWarning, owner.Name+" · "+strings.Join(owner.Errors, ", "), "")
			break
		}
	}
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

func (a *App) repoTable(c *ui.Context, compact bool) {
	p := &a.repos
	t := &p.table
	rows, count := a.repoRows()
	w, _ := c.Size()
	margin := float32(sp5)
	if compact {
		margin = sp3
	}
	ui.Column(c).Grow(1).FillWidth().Padding(0, margin, sp4, margin).Gap(sp3).Children(func() {
		filters := func() {
			opts := []string{}
			for j, k := range []string{"watched", "excluded", "all", "problem"} {
				opts = append(opts, fmt.Sprintf("%s %d", a.T("repo."+k), count[j]))
			}
			if compact {
				label := opts[p.filter]
				if ui.Select(c, &label, opts).Label(a.T("repo.status")).Changed() {
					p.filter = max(0, slices.Index(opts, label))
				}
			} else {
				ui.Segmented(c, &p.filter, opts...).Label(a.T("repo.status"))
			}
		}
		narrow := w < 1050 || compact
		ui.Row(c).FillWidth().Gap(sp3).AlignItems(ui.Center).Children(func() {
			ui.SearchField(c, &p.query).Label(a.T("repo.search")).Placeholder(a.T("repo.search")).Grow(1)
			if !narrow {
				filters()
			}
		})
		if narrow {
			filters()
		}
		cols := []ui.TableColumn{{ID: "name", Title: a.T("nav.repos"), Sortable: true}, {ID: "status", Title: a.T("repo.status"), Width: 106, Sortable: true}}
		if !compact {
			cols = append(cols, ui.TableColumn{ID: "open", Title: a.T("repo.open"), Width: 96, Align: ui.End, Sortable: true}, ui.TableColumn{ID: "tokens", Title: a.T("repo.tokens"), Width: 122, Align: ui.End, Sortable: true}, ui.TableColumn{ID: "overrides", Title: a.T("repo.overrides"), Width: min(248, (w-navWidth(c))*.23), Sortable: true})
		}
		if t.list.Selected == nil {
			t.selected = -1
		}
		if p.selected != "" {
			t.selected = slices.IndexFunc(rows, func(r repositoryRow) bool {
				return strings.EqualFold(r.Name, p.selected)
			})
		} else {
			t.selected = -1
		}
		t.list.Selected = &t.selected
		t.list.Label = func(i int) string { return rows[i].Name }
		t.list.Sort = &t.order
		t.list.Key = func(i int) any { return store.RepoKey(rows[i].Name) }
		t.list.RowHeight = 36
		selectionPanel(c).Children(func() {
			tab := ui.Table(c.Key(compact), &t.list, cols, len(rows), func(i, j int) {
				r := rows[i]
				val := "—"
				switch j {
				case 0:
					val = r.Name
				case 1:
					tone := toneNeutral
					if r.watched {
						tone = toneSuccess
					}
					if r.problem {
						tone = toneWarning
					}
					ui.Row(c).Gap(sp2).AlignItems(ui.Center).Children(func() { dot(c, tone); ui.Text(c, r.status).SingleLine() })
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
				ui.Text(c, val).SingleLine().TruncateMiddle().Tooltip(val)
			}).FillWidth().Grow(1)
			if (tab.Changed() || tab.Submitted()) && t.selected >= 0 && t.selected < len(rows) {
				p.selected = rows[t.selected].Name
			}
		})
		if len(rows) == 0 {
			msg := a.T("repo.empty")
			if !a.snap.InventoryLoaded || a.snap.Inventory.State == "loading" {
				msg = a.T("common.loading")
			}
			muted(c, msg)
		}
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

func (a *App) repoModals(c *ui.Context) {
	p := &a.repos
	cfg := &a.cfg.work
	if p.invite && (!strings.EqualFold(p.selected, p.inviteRepo) || !a.canAcceptInvite(p.inviteRepo, p.inviteIdentity, p.inviteVersion)) {
		p.clearInvite()
	}
	if p.editorRev != a.cfg.revision {
		p.adding = false
		p.discovery = false
	}
	a.formDialog(c.Key("add-repo"), a.T("repo.add"), &p.adding, func() {
		textField(c, "repo.new", a.T("nav.repos"), &p.name, "owner/repo")
		if p.name != "" && !store.ValidRepoName(p.name) {
			ui.Text(c, a.T("repo.invalid")).TextColor(pal(c).Danger)
		}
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
	a.formDialog(c.Key("discover"), a.T("repo.auto"), &p.discovery, func() {
		a.tokensField(c, "repo.owners", &p.owners, nil)
		ui.Checkbox(c, &p.forks, a.T("repo.forks")).Disabled(!a.snap.Status.Workbench)
		if ui.Button(c, a.T("repo.authorRules")).Disabled(slices.ContainsFunc(p.owners, func(owner string) bool { return !store.ValidOwner(owner) })).Clicked() {
			cfg.Watch.Owners = slices.Clone(p.owners)
			cfg.Watch.IncludeForks = p.forks
			p.discovery = false
			p.tab = 1
		}
		for _, o := range p.owners {
			if !store.ValidOwner(o) {
				ui.Text(c, a.Tf("repo.badOwner", o)).TextColor(pal(c).Danger)
			}
		}
	}, a.T("common.done"), func() bool {
		return !slices.ContainsFunc(p.owners, func(o string) bool { return !store.ValidOwner(o) })
	}, func() {
		cfg.Watch.Owners = slices.Clone(p.owners)
		cfg.Watch.IncludeForks = p.forks
	})
	if confirm(c.Key("invite"), a, &p.invite, a.T("repo.accept"), a.Tf("repo.ask", p.inviteIdentity, p.inviteRepo), a.T("common.confirm"), false) &&
		a.canAcceptInvite(p.inviteRepo, p.inviteIdentity, p.inviteVersion) {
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
	}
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
