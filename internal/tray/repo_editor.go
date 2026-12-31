package tray

import (
	"fmt"
	"slices"
	"strings"

	"github.com/ELY-Open-Source/CrychicUI/layout"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/store"
)

func (a *App) closeRepo() {
	p := &a.repos
	p.selectTarget("")
	a.bump()
}

func (a *App) currentRepoConfig(name string) store.RepoConfig {
	ids := store.RepoIndices(a.cfg.work, name)
	if len(ids) == 1 {
		return store.CloneRepoConfig(a.cfg.work.Repos[ids[0]])
	}
	return store.RepoConfig{Name: name}
}

func (a *App) inventoryRepo(name string) (engine.WatchRepo, bool) {
	for _, r := range a.snap.Inventory.Repos {
		if strings.EqualFold(r.Name, name) {
			return r, true
		}
	}
	return engine.WatchRepo{}, false
}

func (a *App) repoDetail() {
	ui.DynamicOn(func() string {
		a.watch()
		return a.repos.selected
	}, func(name string) {
		if name == "" {
			return
		}
		a.repoDetailFor(name)
	})
}

func (a *App) repoDetailFor(name string) {
	p := &a.repos
	cfg := &a.cfg.work
	size := ui.Current().Size()
	narrow := func() bool { return size.Get().Width < 1010 }

	owner := store.ValidOwner(name)
	draft := a.currentReview(name)
	last := store.CloneRepoConfig(draft)

	ui.Watch(func() uint64 { return a.watch() }, func(_, _ uint64) {
		if !store.EqualRepoConfig(draft, last) {
			if a.cfg.typing == nil {
				a.changeSetting(func() {
					a.storeReview(store.CloneRepoConfig(draft))
					last = store.CloneRepoConfig(draft)
				})
			} else {
				a.storeReview(store.CloneRepoConfig(draft))
				last = store.CloneRepoConfig(draft)
				a.bump()
			}
			return
		}
		cur := a.currentReview(name)
		if !store.EqualRepoConfig(cur, last) {
			draft = store.CloneRepoConfig(cur)
			last = store.CloneRepoConfig(cur)
			a.bump()
		}
	})

	ui.Column().Key("detail."+name).Style(
		growV, fillW,
		s.Dynamic(func() s.Attr {
			if narrow() {
				return s.Of(s.BorderWidth(1, 0, 0, 0), s.BorderColor(colDivider), s.Padding(sp2, 0, 0, 0))
			}
			return s.Attr{}
		}),
	).Children(func() {
		ui.Row().Style(fillW, s.Padding(sp1, sp4, sp2, sp4), s.Gap(sp2), s.Align(s.Center)).Children(func() {
			ui.Text(name).Style(s.FontSize(fsSection), s.FontWeight(s.Bold), s.SingleLine(true), grow1).
				TruncateMiddle().Tooltip(name)
			if !owner {
				actionButton(a.T("repo.viewPRs"), func() {
					a.showRepoPRs(name)
				})
			}
			actionButton(func() string {
				if narrow() {
					return a.T("queue.back")
				}
				return a.T("common.close")
			}, func() {
				a.closeRepo()
			})
		})

		layout.ScrollArea(func() {
			ui.Column().Style(fillW, s.Padding(0, sp4, sp4, sp4), s.Gap(sp2)).Children(func() {
				if owner {
					muted(a.Tf("repo.ownerScope", name)).Style(fillW)
					ui.DynamicOn(func() int64 {
						a.watch()
						return a.snap.Status.Watch.OwnerDayTokens[strings.ToLower(name)]
					}, func(tokens int64) { kv(a.T("repo.tokens"), fmtTokens(tokens)) })
					a.ownerMonitoring(name)
				} else {
					muted(a.T("repo.repoScope")).Style(fillW)
					ui.Dynamic(func() {
						a.watch()
						r, ok := a.inventoryRepo(name)
						if !ok {
							return
						}
						ui.Column().Style(fillW, s.Gap(sp2)).Children(func() {
							if slices.Contains(r.Sources, "invitation") {
								repoName := r.Name
								a.targetButtonDyn(primaryButton(a.T("repo.accept"), func() {
									login, version := a.invitationLogin(), a.snap.Inventory.InventoryVersion
									if !a.canAcceptInvite(repoName, login, version) {
										return
									}
									p.inviteRepo = repoName
									p.inviteIdentity, p.inviteVersion = login, version
									p.invite = true
									a.bump()
								}), func() bool {
									login, version := a.invitationLogin(), a.snap.Inventory.InventoryVersion
									return !a.canAcceptInvite(repoName, login, version)
								})
							}
							details := slices.Clone(r.Flags)
							if r.ErrorCode != nil {
								details = append(details, *r.ErrorCode)
							}
							if r.AutoHoldReason != "" {
								details = append(details, r.AutoHoldReason)
							}
							if r.NextRetryAt != nil {
								details = append(details, a.relTime(*r.NextRetryAt))
							}
							if len(details) > 0 {
								muted(strings.Join(details, " · ")).Style(fillW).Selectable()
							}
							if r.ReadPulls != "" || r.WriteReview != "" {
								kv(a.T("repo.accessLabel"), a.Tf("repo.access", a.accessLabel(r.ReadPulls), a.accessLabel(r.WriteReview)))
							}
							if r.OpenCount != nil {
								kv(a.T("repo.open"), fmt.Sprint(*r.OpenCount))
							}
							if tokens := a.snap.Status.Watch.RepoDayTokens[store.RepoKey(name)]; tokens > 0 {
								kv(a.T("repo.tokens"), fmtTokens(tokens))
							}
						})
					})

				}
				dupOrInvalid := func() bool {
					a.watch()
					return !owner && (len(store.RepoIndices(*cfg, name)) > 1 || !store.ValidRepoName(name))
				}
				ui.Show(dupOrInvalid, func() { a.repoConflicts(name) }, func() {
					if !owner {
						a.repoMode(name)
					}
					ui.Row().Style(fillW, s.Align(s.Center), s.Gap(sp2), s.Padding(sp2, 0), s.BorderWidth(1, 0, 0, 0), s.BorderColor(colDivider)).Children(func() {
						ui.Text(a.T("repo.settings")).Style(s.FontSize(fsSection), s.FontWeight(s.Semibold))
						infoTip(a.T("repo.inherit"))
					})
					ui.DynamicOn(func() reviewDefaults { a.watch(); return a.reviewDefaults(name) }, func(d reviewDefaults) {
						muted(fallback(d.source, a.T("repo.globalSource"))).Style(fillW)
						muted(func() string {
							a.watch()
							if fields := a.overrideLabels(draft); fields != "" {
								return a.Tf("repo.custom", fields)
							}
							return a.T("repo.noOverrides")
						}).Style(fillW)
						optBoolLabel(a, a.T("repo.autoReview"), a.T("repo.priority"), &draft.AutoReview, a.Tf("common.inherit", d.review))
						optBoolLabel(a, a.T("field.auto"), a.T("repo.priority"), &draft.AutoPost, a.Tf("common.inherit", d.post))
						reviewOpen := bindSignal(a, &p.reviewOpen)
						ui.Collapsible(a.T("repo.parameters"), reviewOpen, func() {
							a.modelField("repo.model", a.T("field.model"), &draft.Model, d.model)
							effortField(a, &draft.Effort, d.effort)
							intensityField(a, &draft.Intensity, d.intensity)
							planField(a, &draft.Plan, d.plan)
							languageField(a, &draft.Language, d.language)
							severityField(a, &draft.InlineMinSeverity, d.severity)
						}).Style(fillW).OnChange(func() {
							p.reviewOpen = reviewOpen.Peek()
							a.bump()
						})

						limitsOpen := bindSignal(a, &p.limitsOpen)
						ui.Collapsible(a.T("repo.resources"), limitsOpen, func() {
							a.budgetField("repo.tokens", &draft.TokensPerDay, 0)
							if owner {
								muted(a.T("repo.shared")).Style(fillW)
							} else {
								ui.Show(func() bool { a.watch(); return draft.TokensPerDay == 0 }, func() { muted(a.T("repo.noBudget")).Style(fillW) })
								if d.ownerBudget > 0 {
									muted(a.Tf("repo.sharedLimit", d.ownerBudget)).Style(fillW)
								}
							}
							optInt(a, "repo.lines", a.T("field.lines"), "", "", &draft.MaxLines, d.lines)
							optText(a, "repo.timeout", a.T("field.timeout"), a.T("field.duration"), &draft.Timeout, d.timeout)
							optText(a, "repo.idle", a.T("field.idle"), a.T("field.duration"), &draft.IdleTimeout, d.idle)
							a.tokensField("field.globs", &draft.GeneratedGlobs, nil)
							if d.globs != "" {
								muted(a.Tf("repo.extraGlobs", d.globs)).Style(fillW)
							}
						}).Style(fillW).OnChange(func() {
							p.limitsOpen = limitsOpen.Peek()
							a.bump()
						})

					})
					ui.Show(func() bool {
						a.watch()
						return draft.HasReviewOverrides()
					}, func() {
						actionButton(a.T("repo.reset"), func() {
							// The existing draft watcher commits this change. Preserve both the
							// legacy watch flag and the explicit mode exactly as loaded.
							draft = store.RepoConfig{Name: draft.Name, Watch: draft.Watch, WatchMode: draft.WatchMode}
							a.bump()
						})
					})
				})
			})
		}).Style(growV, fillW)
	})
}

func (a *App) storeRepo(r store.RepoConfig) {
	cfg := &a.cfg.work
	ids := store.RepoIndices(*cfg, r.Name)
	if len(ids) > 1 {
		return
	}
	if !r.Watch && r.EffectiveWatchMode() == "" && !r.HasReviewOverrides() {
		if len(ids) == 1 {
			cfg.Repos = slices.Delete(cfg.Repos, ids[0], ids[0]+1)
			if len(cfg.Repos) == 0 && a.cfg.base.Repos == nil {
				cfg.Repos = nil
			}
		}
		return
	}
	if len(ids) == 1 {
		cfg.Repos[ids[0]] = r
	} else {
		cfg.Repos = append(cfg.Repos, r)
	}
}

func (a *App) accessLabel(state string) string {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "":
		return "—"
	case "ok":
		return a.T("repo.accessOK")
	case "no_access":
		return a.T("repo.accessDenied")
	case "pending_invitation":
		return a.T("repo.accessInvite")
	default:
		return state
	}
}

func fallback(s, def string) string {
	if s != "" {
		return s
	}
	return def
}

func init() {
	register(map[string]msg{
		"repo.viewPRs":      {"查看 PR", "View PRs", "PR を表示"},
		"repo.settings":     {"审查设置", "Review settings", "レビュー設定"},
		"repo.parameters":   {"模型与审查方式", "Model and review options", "モデルとレビュー方法"},
		"repo.resources":    {"额度、时限与文件范围", "Budgets, time limits and files", "上限、制限時間、ファイル"},
		"repo.mode":         {"监控方式", "Monitoring", "監視方法"},
		"repo.follow":       {"跟随自动发现", "Follow discovery", "自動検出に従う"},
		"repo.always":       {"始终监控", "Always watch", "常に監視"},
		"repo.noOverrides":  {"未单独设置，沿用上级默认值。", "Using inherited defaults.", "上位の既定値を使用します。"},
		"repo.accessLabel":  {"权限", "Access", "権限"},
		"repo.access":       {"读取 PR %s · 发布审查 %s", "Read PRs %s · Post reviews %s", "PR 読み取り %s · 公開 %s"},
		"repo.accessOK":     {"正常", "OK", "正常"},
		"repo.accessDenied": {"无权限", "No access", "権限なし"},
		"repo.accessInvite": {"待接受邀请", "Invitation pending", "招待待ち"},
		"repo.inherit":      {"未指定的字段先继承所属用户或组织，再使用全局默认值。匹配的规则优先。", "Unset fields use owner settings, then global defaults. Matching rules take priority.", "未設定の項目は所有者、全体の順に継承します。一致したルールが優先されます。"},
		"repo.priority":     {"匹配的规则可以覆盖此项", "A matching rule may override this", "一致するルールが優先されます"},
		"repo.reset":        {"恢复全部审查设置的继承", "Clear review overrides", "レビューの上書きを解除"},
		"repo.noBudget":     {"无单仓上限，仍受全局预算限制。", "No repository limit. The global budget still applies.", "個別の上限はありません。全体の予算は引き続き適用されます。"},
		"repo.duplicate":    {"仓库配置重复或名称无效，请移除有误的条目。", "Duplicate or invalid repository. Remove the incorrect entries.", "無効または重複したリポジトリです。不要な項目を削除してください。"},
	})
}
