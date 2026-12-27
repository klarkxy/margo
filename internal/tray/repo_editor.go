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

// repoDetail renders a clean read-only status summary for the selected repository.
// All repository and rule edits are handled conversationally via Margo Assistant.
func (a *App) repoDetail(c *ui.Context) {
	p := &a.repos
	name := p.selected
	cfg := a.cfg.base
	ids := store.RepoIndices(cfg, name)
	w, _ := c.Size()
	narrow := w < 1010
	panel := ui.Column(c.Key("detail." + name)).Grow(1).FillWidth()
	if narrow {
		panel.BorderWidth(1, 0, 0, 0).BorderColor(pal(c).Divider).Padding(sp2, 0, 0, 0)
	}
	panel.Children(func() {
		ui.Row(c).FillWidth().Padding(sp1, sp4, sp2, sp4).Gap(sp2).AlignItems(ui.Center).Children(func() {
			ui.Text(c, name).FontSize(fsSection).Bold().SingleLine().TruncateMiddle().Grow(1).Tooltip(name)
			closeLabel := a.T("common.close")
			if narrow {
				closeLabel = a.T("queue.back")
			}
			if ui.Button(c, closeLabel).Clicked() {
				a.closeRepo()
			}
		})
		ui.Scroll(c).Grow(1).FillWidth().Children(func() {
			ui.Column(c).FillWidth().Padding(0, sp4, sp4, sp4).Gap(sp3).Children(func() {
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
						kv(c, a.T("repo.accessLabel"), a.Tf("repo.access", a.accessLabel(r.ReadPulls), a.accessLabel(r.WriteReview)))
					}
					if r.OpenCount != nil {
						kv(c, a.T("repo.open"), fmt.Sprint(*r.OpenCount))
					}
					if tokens := a.snap.Status.Watch.RepoDayTokens[store.RepoKey(name)]; tokens > 0 {
						kv(c, a.T("repo.tokens"), fmtTokens(tokens))
					}
					break
				}

				if len(ids) > 1 || !store.ValidRepoName(name) {
					ui.Text(c, a.T("repo.duplicate")).TextColor(pal(c).Warning).FillWidth()
				} else if len(ids) == 1 {
					r := cfg.Repos[ids[0]]
					modeLabel := a.T("repo.follow")
					switch r.EffectiveWatchMode() {
					case store.RepoWatchInclude:
						modeLabel = a.T("repo.always")
					case store.RepoWatchExclude:
						modeLabel = a.T("repo.excluded")
					}
					kv(c, a.T("repo.mode"), modeLabel)
					if r.Model != "" {
						kv(c, a.T("field.model"), r.Model)
					}
					if r.Effort != "" {
						kv(c, a.T("field.effort"), r.Effort)
					}
					if r.Intensity != "" {
						kv(c, a.T("field.intensity"), r.Intensity)
					}
					if r.Plan != "" {
						kv(c, a.T("field.plan"), r.Plan)
					}
					if r.Timeout != "" {
						kv(c, a.T("field.timeout"), r.Timeout)
					}
					if r.IdleTimeout != "" {
						kv(c, a.T("field.idle"), r.IdleTimeout)
					}
					if r.MaxLines > 0 {
						kv(c, a.T("field.lines"), fmt.Sprint(r.MaxLines))
					}
					if r.InlineMinSeverity != "" {
						kv(c, a.T("field.threshold"), r.InlineMinSeverity)
					}
					if r.Language != "" {
						kv(c, a.T("field.lang"), r.Language)
					}
					if r.TokensPerDay > 0 {
						kv(c, a.T("field.tokens"), fmtTokens(r.TokensPerDay))
					}
					if r.AutoPost != nil {
						v := a.T("common.off")
						if *r.AutoPost {
							v = a.T("common.on")
						}
						kv(c, a.T("field.auto"), v)
					}
					if len(r.GeneratedGlobs) > 0 {
						kv(c, a.T("field.globs"), strings.Join(r.GeneratedGlobs, ", "))
					}
				} else {
					kv(c, a.T("repo.mode"), a.T("repo.follow"))
					muted(c, a.T("repo.noOverrides")).FillWidth()
				}

				ui.Row(c).FillWidth().Gap(sp2).Margin(sp2, 0, 0, 0).Children(func() {
					if ui.PrimaryButton(c, a.T("repo.adjustOne")).Clicked() {
						a.openAssistant(a.Tf("asst.prefillRepoOne", name))
					}
				})
			})
		})
	})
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
		"repo.mode":         {"监控方式", "Monitoring", "監視方法"},
		"repo.follow":       {"跟随自动发现", "Follow discovery", "自動検出に従う"},
		"repo.always":       {"始终监控", "Always watch", "常に監視"},
		"repo.noOverrides":  {"未设置单仓覆盖项，继承全局设置与规则。", "No repository overrides; inherits global settings and rules.", "個別設定はありません。全体設定とルールを継承します。"},
		"repo.adjustOne":    {"在助手中调整此仓库", "Adjust in Assistant", "アシスタントでこのリポジトリを調整"},
		"repo.duplicate":    {"仓库配置重复或名称无效，可在助手中清理。", "Duplicate or invalid repository entry; ask Assistant to clean it up.", "重複または無効なリポジトリ設定があります。アシスタントで整理できます。"},
		"repo.accessLabel":  {"权限", "Access", "権限"},
		"repo.access":       {"读取 PR %s · 发布审查 %s", "Read PRs %s · Post reviews %s", "PR 読み取り %s · 公開 %s"},
		"repo.accessOK":     {"正常", "OK", "正常"},
		"repo.accessDenied": {"无权限", "No access", "権限なし"},
		"repo.accessInvite": {"待接受邀请", "Invitation pending", "招待待ち"},
	})
}
