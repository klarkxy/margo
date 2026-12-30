package tray

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/ELY-Open-Source/CrychicUI/layout"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/store"
)

type saveProposal struct {
	open               bool
	config             store.Config
	revert             *store.Config
	revision, identity string
	preview            api.WatchPreview
}

// Keep only what is needed to reconcile a completed write with a new
// connection. Never replay a save or install the old service's auth state.
type configReceipt struct {
	revision  string
	proposed  store.Config
	stop      bool
	completed time.Time
}

func (d *configDraft) acceptSave(saved api.ConfigSnapshot, receipt *configReceipt) {
	d.savedAt = receipt.completed
	d.base = cloneConfig(saved.Config)
	if receipt.stop {
		d.work.DisableAllAutoPost()
		if d.queued != nil {
			d.queued.work.DisableAllAutoPost()
		}
		if d.inlineEdit != nil {
			d.inlineEdit.work.DisableAllAutoPost()
		}
		if d.typing != nil {
			d.typing.work.DisableAllAutoPost()
		}
	} else if reflect.DeepEqual(cloneConfig(d.work), receipt.proposed) {
		d.work = cloneConfig(saved.Config)
	}
	d.revision, d.remoteRev, d.saveErr = saved.Revision, "", ""
	d.confirm, d.pendingSave, d.previewRevert = nil, nil, nil
	if !d.dirty() {
		d.manualDraft = false
		d.pendingRevert = false
		d.inlineEdit = nil
	}
}

// advanceUnchangedFormRevisions keeps revision-pinned complex dialogs open
// across an in-flight inline save when that save did not modify the data those
// forms depend on. External revisions still trigger the stale-form watchers.
func (a *App) advanceUnchangedFormRevisions(prevRev string, prevBase, next store.Config) {
	if prevRev == "" || prevRev == a.cfg.revision {
		return
	}
	nextRev := a.cfg.revision
	if g := &a.models.provider; g.rev == prevRev && reflect.DeepEqual(prevBase.Providers, next.Providers) {
		g.rev = nextRev
	}
	if m := &a.models; m.rev == prevRev &&
		reflect.DeepEqual(prevBase.Providers, next.Providers) &&
		reflect.DeepEqual(prevBase.Pools, next.Pools) &&
		reflect.DeepEqual(prevBase.Models, next.Models) {
		m.rev = nextRev
	}
	if p := &a.repos; p.editorRev == prevRev &&
		reflect.DeepEqual(prevBase.Repos, next.Repos) &&
		slices.Equal(prevBase.Watch.Owners, next.Watch.Owners) &&
		prevBase.Watch.IncludeForks == next.Watch.IncludeForks {
		p.editorRev = nextRev
	}
	if e := &a.repos.rule; e.rev == prevRev &&
		reflect.DeepEqual(prevBase.Routes, next.Routes) &&
		reflect.DeepEqual(prevBase.People, next.People) &&
		reflect.DeepEqual(prevBase.Pools, next.Pools) &&
		(!e.showPreview || !affectsScope(prevBase, next)) {
		e.rev = nextRev
	}
}

func (a *App) configReady() bool {
	s := a.snap
	return a.cfg.loaded && a.cfg.pendingSave == nil && a.cfg.remoteRev == "" &&
		s.Online && s.ConfigLoaded && s.ConfigErr == nil && s.Config.Revision == a.cfg.revision &&
		!a.isBusy("provider.cleanup") && !a.isBusy("config.save") && !a.isBusy("github.action") && a.currentAccount(s.accountEpoch) && a.schemaCompatible()
}

func (d *configDraft) changes() int {
	x, y := reflect.ValueOf(d.base), reflect.ValueOf(d.work)
	count := 0
	for i := 0; i < x.NumField(); i++ {
		if !reflect.DeepEqual(x.Field(i).Interface(), y.Field(i).Interface()) {
			count++
		}
	}
	return count
}

func (a *App) resetEditors() {
	a.repos = reposPage{tab: a.repos.tab, filter: a.repos.filter, query: a.repos.query}
	a.models = modelsState{}
}

func affectsScope(base, next store.Config) bool {
	return !slices.Equal(base.Watch.Owners, next.Watch.Owners) || base.Watch.IncludeForks != next.Watch.IncludeForks ||
		base.Watch.AutoPost != next.Watch.AutoPost || !reflect.DeepEqual(base.Repos, next.Repos) ||
		!reflect.DeepEqual(store.EffectiveRoutes(base), store.EffectiveRoutes(next)) || store.AutoPostMayExpand(base, next)
}

// saveConfig validates and previews the exact draft before a possible expansion.
// A preview does not confer permission to save subsequent edits.
func (a *App) saveConfig() {
	a.saveConfigWithRevert(nil)
}

func (a *App) saveConfigWithRevert(revert *store.Config) {
	d := &a.cfg
	if !a.configReady() || !d.dirty() || a.isBusy("config.preview") {
		return
	}
	if d.work.SurveyTurns.Validate() != nil {
		d.saveErr = a.T("set.surveyInvalid")
		a.bump()
		return
	}
	if d.work.ReviewerTurns.Validate() != nil {
		d.saveErr = a.T("set.reviewerInvalid")
		a.bump()
		return
	}
	if issues := store.ValidateConfigDraft(d.work); len(issues) > 0 {
		d.saveErr = issues[0].Field + " " + issues[0].Message
		a.bump()
		return
	}
	p := saveProposal{config: cloneConfig(d.work), revert: revert, revision: d.revision, identity: a.identity()}
	d.saveErr = ""
	if !affectsScope(d.base, p.config) || !p.config.AnyAutoPostEnabled() {
		a.commitConfig(p, false)
		return
	}
	epoch := a.snap.accountEpoch
	d.previewRevert = revert
	a.query("config.preview", func(ctx context.Context) error {
		var err error
		p.preview, err = a.client.PreviewWatch(ctx, p.config, p.revision)
		return err
	}, func(err error) {
		if epoch != a.snap.accountEpoch || !a.currentAccount(epoch) {
			a.flushConfigEdits()
			return
		}
		d.previewRevert = nil
		if !a.proposalCurrent(&p) {
			if d.queued != nil {
				a.flushConfigEdits()
				return
			}
			a.toast(a.T("cfg.changed"))
			return
		}
		if err != nil {
			d.queued = nil
			d.saveErr = a.configErrorText(err)
			return
		}
		d.queued = nil
		if p.preview.RequiresConfirmation || store.AutoPostMayExpand(d.base, p.config) {
			p.open = true
			d.confirm = &p
			return
		}
		a.commitConfig(p, false)
	})
}

func (a *App) proposalCurrent(p *saveProposal) bool {
	return a.configReady() && a.cfg.revision == p.revision && p.identity == a.identity() && reflect.DeepEqual(cloneConfig(a.cfg.work), p.config)
}

func (a *App) confirmConfig() {
	d := &a.cfg
	openSig := bindValue(a, func() bool {
		p := d.confirm
		return p != nil && p.open && a.proposalCurrent(p)
	})
	ui.Watch(openSig.Get, func(v, prev bool) {
		if !v && prev && d.confirm != nil {
			p := d.confirm
			d.confirm = nil
			if a.proposalCurrent(p) && p.revert != nil {
				d.typing, d.queued = nil, nil
				revertScopeEdit(&d.work, *p.revert)
				if !d.dirty() {
					d.saveErr = ""
					d.inlineEdit = nil
					d.manualDraft = false
				} else if !d.manualDraft {
					d.inlineEdit = a.currentEdit()
				}
			}
			a.bump()
		}
	})
	size := ui.Current().Size()
	ui.Dialog(openSig, func(panel ui.Element) {
		panel.Style(
			s.MaxWidth(580),
			s.Width(func() s.Length { return s.Px(min(555, max(320, size.Get().Width-50))) }),
		)
		ui.Dynamic(func() {
			a.watch()
			p := d.confirm
			if p == nil || !a.proposalCurrent(p) {
				return
			}
			prev := p.preview
			ui.Column().Style(fillW, s.Gap(sp3)).Children(func() {
				ui.Text(a.T("cfg.confirm")).Style(s.FontSize(fsTitle), s.FontWeight(s.Bold), s.TextColor(s.Palette.Text))
				login := prev.Login
				if login == "" {
					login = p.identity
				}
				n := max(0, a.snap.Inventory.Summary.InScope+len(prev.Added)-len(prev.Removed))
				ui.Text(a.Tf("cfg.impact", login, n, len(prev.Added), len(prev.Removed))).Style(fillW)
				if len(prev.UnknownOwners) > 0 {
					ui.Text(a.Tf("cfg.unknown", strings.Join(prev.UnknownOwners, ", "))).
						Style(s.TextColor(s.Palette.Warning), fillW)
				}
				if !prev.UnknownCountsKnown || prev.UnknownOpenPRs > 0 {
					ui.Text(a.T("cfg.incomplete")).Style(s.TextColor(s.Palette.Warning))
				}
				layout.ScrollArea(func() {
					ui.Column().Style(fillW, s.Gap(sp1)).Children(func() {
						for _, name := range prev.Added {
							ui.Text("+ " + name)
						}
						for _, name := range prev.Removed {
							ui.Text("− " + name)
						}
						for _, rule := range prev.RuleHits {
							muted(fmt.Sprintf("%d  %s   %d PR", rule.Index+1, rule.Name, rule.OpenPRs))
						}
					})
				}).Style(fillW, s.MaxHeight(162))
				valid := login != "" && strings.EqualFold(login, p.identity) && a.snap.Auth.IdentityError == "" && a.snap.AuthErr == nil
				if !valid {
					ui.Text(a.T("cfg.identity")).Style(s.TextColor(colDangerInk))
				}
				proposal := *p
				a.dialogButtons(&p.open, a.T("cfg.approve"), func() bool { return valid }, false, func() {
					d.confirm = nil
					a.commitConfig(proposal, false)
				})
			})
		})
	})
}

// Stop automatic publication immediately using only the last saved revision.
// Other pending edits stay in the editor and cannot turn posting back on.
func (a *App) disablePosting() {
	if !a.configReady() {
		return
	}
	next := cloneConfig(a.cfg.base)
	if !next.DisableAllAutoPost() {
		a.cfg.work.DisableAllAutoPost()
		a.bump()
		return
	}
	a.commitConfig(saveProposal{config: next, revision: a.cfg.revision}, true)
}

func (a *App) commitConfig(p saveProposal, stop bool) {
	d := &a.cfg
	if !a.configReady() || (!stop && !a.proposalCurrent(&p)) {
		return
	}
	epoch := a.snap.accountEpoch
	var saved api.ConfigSnapshot
	receipt := &configReceipt{proposed: p.config, stop: stop}
	changed := errors.New(a.T("cfg.changed"))
	confirmed := p.preview.RequiresConfirmation || store.AutoPostMayExpand(d.base, p.config)
	d.writing = true
	a.do("config.save", func(ctx context.Context) error {
		if confirmed {
			latest, err := a.client.PreviewWatch(ctx, p.config, p.revision)
			if err != nil {
				return err
			}
			if latest.Login != p.preview.Login || latest.InventoryVersion != p.preview.InventoryVersion ||
				!slices.Equal(latest.Added, p.preview.Added) || !slices.Equal(latest.Removed, p.preview.Removed) || !slices.Equal(latest.UnknownOwners, p.preview.UnknownOwners) {
				return changed
			}
		}
		// Re-check after the asynchronous confirmation read, before sending
		// a new write. A returned receipt is handled separately below.
		if !a.currentAccount(epoch) {
			return changed
		}
		var err error
		saved, err = a.client.SaveConfig(ctx, p.config, p.revision)
		receipt.revision, receipt.completed = saved.Revision, time.Now()
		return err
	}, func(err error) {
		d.writing = false
		current := epoch == a.snap.accountEpoch && a.currentAccount(epoch)
		if err != nil {
			if !current {
				a.flushConfigEdits()
				return
			}
			d.queued = nil
			d.saveErr = a.configErrorText(err)
			a.toast(d.saveErr)
			return
		}
		if !current || d.remoteRev != "" && d.remoteRev != saved.Revision {
			if current {
				d.queued = nil
			}
			// Never adopt another session's retry authorization. Keep just
			// the provider names that may need checking after a late save.
			saved.KeyCleanup = nil
			d.keyCleanup.record(d.base, saved)
			d.pendingSave = receipt
			if a.snap.Online && a.currentAccount(a.snap.accountEpoch) {
				d.sync(a.snap)
			}
		} else {
			prevRev, prevBase := d.revision, d.base
			d.keyCleanup.record(d.base, saved)
			d.acceptSave(saved, receipt)
			a.advanceUnchangedFormRevisions(prevRev, prevBase, saved.Config)
			next := *a.snap
			next.Config = saved
			a.snap = &next
			switch {
			case len(d.keyCleanup.failed) > 0:
				a.toast(a.T("cleanup.savedWarning"))
			case len(d.keyCleanup.check) > 0:
				a.toast(a.T("cleanup.savedUnknown"))
			default:
				a.toast(a.T("common.saved"))
			}
		}
		a.requestReload(func(r *reloadFlags) {
			r.config, r.inventory, r.metrics, r.providers, r.auth = true, true, true, true, true
		})
		a.flushConfigEdits()
	})
}

func init() {
	register(map[string]msg{
		"cfg.changes":    {"%d 项配置已更改", "%d changed settings", "設定変更 %d 件"},
		"cfg.changed":    {"配置或监控范围有变化，请重新保存并核对。", "Configuration or scope changed. Review and save again.", "設定または範囲が変わりました。再確認してください。"},
		"cfg.confirm":    {"确认自动发布范围", "Confirm automatic publication", "自動公開の範囲を確認"},
		"cfg.impact":     {"发布身份 @%s，变更后监控 %d 个已知仓库，新增 %d 个，移除 %d 个。匹配的审查会直接发布到 GitHub。", "Publishing as @%s. %d known repositories in scope, %d added, %d removed. Matching reviews will be posted to GitHub.", "@%s として公開。対象は既知の %d 件、追加 %d 件、削除 %d 件。一致するレビューは GitHub に公開されます。"},
		"cfg.unknown":    {"以下账号的仓库范围尚未确定，后续发现的仓库也可能自动发布。%s", "Future repositories may also be included for %s", "今後検出されるリポジトリも含まれる可能性があります。%s"},
		"cfg.incomplete": {"部分 PR 的匹配结果尚未确定。", "Some PR matches are still unknown.", "一部の PR の適用結果は未確定です。"},
		"cfg.identity":   {"请先核实 GitHub 发布身份。", "Verify the GitHub account first.", "先に GitHub アカウントを確認してください。"},
		"cfg.approve":    {"确认并保存", "Confirm and save", "確認して保存"},
	})
}
