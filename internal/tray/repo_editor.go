package tray

import (
	"fmt"
	"slices"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/store"
)

func (a *App) closeRepo() {
	p := &a.repos
	p.selected = ""
	p.table.list.Choose(-1)
}

func (a *App) repoEditor(c *ui.Context) {
	p := &a.repos
	name := p.selected
	cfg := &a.cfg.work
	ids := store.RepoIndices(*cfg, name)
	ui.Column(c.Key("editor." + name)).Grow(1).FillWidth().Children(func() {
		ui.Row(c).FillWidth().Padding(sp1, sp4, sp2, sp4).Gap(sp2).AlignItems(ui.Center).Children(func() {
			ui.Text(c, name).FontSize(fsSection).Bold().SingleLine().TruncateMiddle().Grow(1).Tooltip(name)
			if ui.Button(c, a.T("common.close")).Clicked() {
				a.closeRepo()
			}
		})
		ui.Scroll(c).Grow(1).FillWidth().Children(func() {
			ui.Column(c).FillWidth().Padding(0, sp4, sp4, sp4).Gap(sp1).Children(func() {
				for _, r := range a.snap.Inventory.Repos {
					if !strings.EqualFold(r.Name, name) {
						continue
					}
					if slices.Contains(r.Sources, "invitation") {
						login, version := a.invitationLogin(), a.snap.Inventory.InventoryVersion
						if a.targetButton(ui.Button(c, a.T("repo.accept")), !a.canAcceptInvite(r.Name, login, version)).Clicked() {
							p.inviteRepo = r.Name
							p.inviteIdentity, p.inviteVersion = login, version
							p.invite = true
						}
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
						muted(c, strings.Join(details, " · ")).FillWidth().Selectable()
					}
					if r.ReadPulls != "" || r.WriteReview != "" {
						muted(c, a.Tf("repo.access", r.ReadPulls, r.WriteReview)).FillWidth()
					}
					break
				}
				if len(ids) > 1 || !store.ValidRepoName(name) {
					ui.Text(c, a.T("repo.duplicate")).TextColor(pal(c).Warning).FillWidth()
					for _, idx := range ids {
						r := cfg.Repos[idx]
						ui.Row(c.Key(idx)).FillWidth().Gap(sp2).Children(func() {
							ui.Text(c, fmt.Sprintf("#%d   %s   %s   %s", idx+1, r.Name, r.Model, a.overrideLabels(r))).Grow(1)
							if dangerButton(c, a.T("common.remove")).Clicked() {
								cfg.Repos = slices.Delete(cfg.Repos, idx, idx+1)
								a.closeRepo()
							}
						})
						if p.selected == "" {
							break
						}
					}
					return
				}
				r := store.RepoConfig{Name: name}
				var old store.RepoConfig
				if len(ids) == 1 {
					r = store.CloneRepoConfig(cfg.Repos[ids[0]])
				}
				old = store.CloneRepoConfig(r)
				fieldRow(c, a.T("repo.mode"), "", func() {
					mode := r.EffectiveWatchMode()
					if selectChoice(c, a.T("repo.mode"), &mode, []choice{{"", a.T("repo.follow")}, {store.RepoWatchInclude, a.T("repo.always")}, {store.RepoWatchExclude, a.T("repo.excluded")}}) {
						r.SetWatchMode(mode)
					}
				})
				sectionTitle(c, a.T("repo.overrides"), func() { infoTip(c, a.T("repo.inherit")) })
				a.modelField(c, "repo.model", a.T("field.model"), &r.Model, cfg.Model)
				effortField(c, a, &r.Effort, cfg.Effort)
				intensityField(c, a, &r.Intensity, fallback(cfg.Intensity, "light"))
				planField(c, a, &r.Plan, fallback(cfg.Plan, "survey"))
				optText(c, a, "repo.timeout", a.T("field.timeout"), a.T("field.duration"), &r.Timeout, cfg.Timeout)
				optText(c, a, "repo.idle", a.T("field.idle"), a.T("field.duration"), &r.IdleTimeout, cfg.IdleTimeout)
				lines := a.T("service.unlimited")
				if cfg.MaxLines > 0 {
					lines = fmt.Sprint(cfg.MaxLines)
				}
				optInt(c, a, "repo.lines", a.T("field.lines"), "", "", &r.MaxLines, lines)
				severityField(c, a, &r.InlineMinSeverity, fallback(cfg.InlineMinSeverity, store.DefaultInlineMinSeverity))
				languageField(c, a, &r.Language, fallback(cfg.Language, "zh"))
				a.budgetField(c, "repo.tokens", &r.TokensPerDay, cfg.Watch.Limits.TokensPerDay)
				optBool(c, a, a.T("field.auto"), a.T("repo.priority"), &r.AutoPost, cfg.Watch.AutoPost)
				a.tokensField(c, "field.globs", &r.GeneratedGlobs, nil)
				if len(ids) == 1 {
					if dangerButton(c, a.T("repo.reset")).Clicked() {
						cfg.Repos = slices.Delete(cfg.Repos, ids[0], ids[0]+1)
						a.closeRepo()
						return
					}
				}
				if !store.EqualRepoConfig(old, r) {
					a.storeRepo(r)
				}
			})
		})
	})
}

// An override on a discovered repository does not pin it in scope. Removing
// its last field should restore the previous config without an empty entry.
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

func fallback(s, def string) string {
	if s != "" {
		return s
	}
	return def
}

func init() {
	register(map[string]msg{
		"repo.inherit":   {"留空继承全局配置，匹配的规则可能覆盖仓库配置。", "Empty fields inherit global settings. Matching rules may override them.", "空欄は全体設定を継承します。ルールが優先される場合があります。"},
		"repo.priority":  {"匹配的规则可以覆盖此项", "A matching rule may override this", "一致するルールが優先されます"},
		"repo.mode":      {"监控方式", "Monitoring", "監視方法"},
		"repo.follow":    {"跟随自动发现", "Follow discovery", "自動検出に従う"},
		"repo.always":    {"始终监控", "Always watch", "常に監視"},
		"repo.reset":     {"移除单仓配置", "Remove repository settings", "個別設定を削除"},
		"repo.duplicate": {"仓库配置重复或名称无效，请移除有误的条目。", "Duplicate or invalid repository. Remove the incorrect entries.", "無効または重複したリポジトリです。不要な項目を削除してください。"},
		"repo.access":    {"读取 PR  %s　发布审查  %s", "Read PRs  %s     Post reviews  %s", "PR 読み取り  %s　公開  %s"},
	})
}
