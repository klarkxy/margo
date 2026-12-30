package tray

import (
	"fmt"
	"slices"
	"strings"

	cuiChoice "github.com/ELY-Open-Source/CrychicUI/choice"
	"github.com/ELY-Open-Source/CrychicUI/layout"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/store"
)

func (a *App) closeRepo() {
	p := &a.repos
	p.selected = ""
	p.table.selected = ""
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

	draft := a.currentRepoConfig(name)
	last := store.CloneRepoConfig(draft)

	ui.Watch(func() uint64 { return a.watch() }, func(_, _ uint64) {
		if !store.EqualRepoConfig(draft, last) {
			if a.cfg.typing == nil {
				a.changeSetting(func() {
					a.storeRepo(store.CloneRepoConfig(draft))
					last = store.CloneRepoConfig(draft)
				})
			} else {
				a.storeRepo(store.CloneRepoConfig(draft))
				last = store.CloneRepoConfig(draft)
				a.bump()
			}
			return
		}
		cur := a.currentRepoConfig(name)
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
			actionButton(a.T("repo.viewPRs"), func() {
				a.showRepoPRs(name)
			})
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

				ui.Row().Style(fillW, s.Align(s.Center), s.Gap(sp2), s.Padding(sp2, 0),
					s.BorderWidth(1, 0, 0, 0), s.BorderColor(colDivider)).Children(func() {
					ui.Text(a.T("repo.settings")).Style(s.FontSize(fsSection), s.FontWeight(s.Semibold))
					infoTip(a.T("repo.inherit"))
					ui.Spacer()
					ui.Show(func() bool { a.watch(); return a.snap.Status.Assistant && a.snap.Status.AssistantDrafts }, func() {
						actionButton(a.T("repo.adjustOne"), func() {
							a.openAssistant(a.Tf("asst.prefillRepoOne", name))
						}).Disabled(func() bool { a.watch(); return !a.snap.Online })
					})
				})

				dupOrInvalid := func() bool {
					a.watch()
					return len(store.RepoIndices(*cfg, name)) > 1 || !store.ValidRepoName(name)
				}
				ui.Show(dupOrInvalid, func() {
					ui.Dynamic(func() {
						a.watch()
						ids := store.RepoIndices(*cfg, name)
						ui.Column().Style(fillW, s.Gap(sp2)).Children(func() {
							ui.Text(a.T("repo.duplicate")).Style(s.TextColor(s.Palette.Warning), fillW)
							for _, idx := range ids {
								i := idx
								if i >= len(cfg.Repos) {
									continue
								}
								r := cfg.Repos[i]
								ui.Row().Key(i).Style(fillW, s.Gap(sp2), s.Align(s.Center)).Children(func() {
									ui.Text(fmt.Sprintf("#%d   %s   %s   %s", i+1, r.Name, r.Model, a.overrideLabels(r))).Style(grow1)
									dangerButton(a.T("common.remove"), func() {
										if i < len(cfg.Repos) {
											a.changeSetting(func() {
												cfg.Repos = slices.Delete(cfg.Repos, i, i+1)
											})
											a.closeRepo()
										}
									})
								})
							}
						})
					})
				}, func() {
					modeChoices := []choice{
						{"", a.T("repo.follow")},
						{store.RepoWatchInclude, a.T("repo.always")},
						{store.RepoWatchExclude, a.T("repo.excluded")},
					}
					modeLabels := []string{modeChoices[0].label, modeChoices[1].label, modeChoices[2].label}
					modeSig := bindValue(a, func() string {
						cur := draft.EffectiveWatchMode()
						for _, item := range modeChoices {
							if item.value == cur {
								return item.label
							}
						}
						return modeLabels[0]
					})
					fieldRow(a.T("repo.mode"), "", func() {
						cuiChoice.Dropdown(a.T("repo.mode"), modeLabels, modeSig).Style(grow1, s.MaxWidth(320)).OnChange(func() {
							if i := slices.Index(modeLabels, modeSig.Peek()); i >= 0 {
								draft.SetWatchMode(modeChoices[i].value)
								a.bump()
							}
						})
					})
					optBool(a, a.T("field.auto"), a.T("repo.priority"), &draft.AutoPost, cfg.Watch.AutoPost)
					overridesMemo := ui.NewMemo(func() string {
						a.watch()
						return a.overrideLabels(draft)
					})
					ui.Show(func() bool { return overridesMemo.Get() != "" }, func() {
						kv(a.T("repo.overrides"), overridesMemo)
					}, func() {
						muted(a.T("repo.noOverrides")).Style(fillW)
					})

					reviewOpen := bindSignal(a, &p.reviewOpen)
					ui.Collapsible(a.T("repo.parameters"), reviewOpen, func() {
						a.modelField("repo.model", a.T("field.model"), &draft.Model, cfg.Model)
						effortField(a, &draft.Effort, cfg.Effort)
						intensityField(a, &draft.Intensity, fallback(cfg.Intensity, "light"))
						planField(a, &draft.Plan, fallback(cfg.Plan, "survey"))
						languageField(a, &draft.Language, fallback(cfg.Language, "zh"))
						severityField(a, &draft.InlineMinSeverity, fallback(cfg.InlineMinSeverity, store.DefaultInlineMinSeverity))
					}).Style(fillW).OnChange(func() {
						p.reviewOpen = reviewOpen.Peek()
						a.bump()
					})

					limitsOpen := bindSignal(a, &p.limitsOpen)
					ui.Collapsible(a.T("repo.resources"), limitsOpen, func() {
						a.budgetField("repo.tokens", &draft.TokensPerDay, cfg.Watch.Limits.TokensPerDay)
						lines := a.T("service.unlimited")
						if cfg.MaxLines > 0 {
							lines = fmt.Sprint(cfg.MaxLines)
						}
						optInt(a, "repo.lines", a.T("field.lines"), "", "", &draft.MaxLines, lines)
						optText(a, "repo.timeout", a.T("field.timeout"), a.T("field.duration"), &draft.Timeout, cfg.Timeout)
						optText(a, "repo.idle", a.T("field.idle"), a.T("field.duration"), &draft.IdleTimeout, cfg.IdleTimeout)
						a.tokensField("field.globs", &draft.GeneratedGlobs, nil)
					}).Style(fillW).OnChange(func() {
						p.limitsOpen = limitsOpen.Peek()
						a.bump()
					})

					ui.Show(func() bool {
						a.watch()
						return len(store.RepoIndices(*cfg, name)) == 1
					}, func() {
						dangerButton(a.T("repo.reset"), func() {
							ids := store.RepoIndices(*cfg, name)
							if len(ids) == 1 {
								a.changeSetting(func() {
									cfg.Repos = slices.Delete(cfg.Repos, ids[0], ids[0]+1)
								})
								a.closeRepo()
							}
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
	if r.EffectiveWatchMode() == "" && !r.HasReviewOverrides() && store.FindRepo(a.cfg.base, r.Name) == nil {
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
		"repo.settings":     {"单仓设置", "Repository settings", "個別設定"},
		"repo.parameters":   {"模型与审查方式", "Model and review options", "モデルとレビュー方法"},
		"repo.resources":    {"额度、时限与文件范围", "Budgets, time limits and files", "上限、制限時間、ファイル"},
		"repo.mode":         {"监控方式", "Monitoring", "監視方法"},
		"repo.follow":       {"跟随自动发现", "Follow discovery", "自動検出に従う"},
		"repo.always":       {"始终监控", "Always watch", "常に監視"},
		"repo.noOverrides":  {"未设置单仓覆盖项，继承全局设置与规则。", "No repository overrides; inherits global settings and rules.", "個別設定はありません。全体設定とルールを継承します。"},
		"repo.adjustOne":    {"询问助手", "Ask Assistant", "アシスタントに相談"},
		"repo.accessLabel":  {"权限", "Access", "権限"},
		"repo.access":       {"读取 PR %s · 发布审查 %s", "Read PRs %s · Post reviews %s", "PR 読み取り %s · 公開 %s"},
		"repo.accessOK":     {"正常", "OK", "正常"},
		"repo.accessDenied": {"无权限", "No access", "権限なし"},
		"repo.accessInvite": {"待接受邀请", "Invitation pending", "招待待ち"},
		"repo.inherit":      {"留空继承全局配置，匹配的规则可能覆盖仓库配置。", "Empty fields inherit global settings. Matching rules may override them.", "空欄は全体設定を継承します。ルールが優先される場合があります。"},
		"repo.priority":     {"匹配的规则可以覆盖此项", "A matching rule may override this", "一致するルールが優先されます"},
		"repo.reset":        {"移除单仓配置", "Remove repository settings", "個別設定を削除"},
		"repo.duplicate":    {"仓库配置重复或名称无效，请移除有误的条目。", "Duplicate or invalid repository. Remove the incorrect entries.", "無効または重複したリポジトリです。不要な項目を削除してください。"},
	})
}
