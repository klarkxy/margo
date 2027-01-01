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
		if d.typing != nil {
			d.typing.work.DisableAllAutoPost()
		}
		// An emergency stop closes any prior confirmation batch while keeping
		// unrelated scope edits (e.g. IncludeForks) intact for later batches.
		d.rollback = nil
	} else if reflect.DeepEqual(cloneConfig(d.work), receipt.proposed) {
		d.work = cloneConfig(saved.Config)
	}
	d.revision, d.remoteRev, d.saveErr = saved.Revision, "", ""
	d.confirm, d.pendingSave = nil, nil
	d.retainUndo = false
	if !d.dirty() {
		d.reconfirm = false
		d.rollback = nil
		d.manualDraft = false
		d.pendingRevert = false
	}
}

// advanceUnchangedFormRevisions keeps revision-pinned complex dialogs open
// across an in-flight inline save when that save did not modify the data those
// forms depend on. External revisions still trigger the stale-form watchers.
func (a *App) advanceUnchangedFormRevisions(prevRev string, prevBase, next store.Config) {
	a.advanceFormRevisions(prevRev, prevBase, next, false)
}

func (a *App) advanceFormRevisions(prevRev string, prevBase, next store.Config, stop bool) {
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
		reflect.DeepEqual(prevBase.Owners, next.Owners) &&
		slices.Equal(prevBase.Watch.Owners, next.Watch.Owners) &&
		prevBase.Watch.IncludeForks == next.Watch.IncludeForks {
		p.editorRev = nextRev
	}
	if e := &a.repos.rule; e.rev == prevRev &&
		reflect.DeepEqual(prevBase.Routes, next.Routes) &&
		reflect.DeepEqual(prevBase.People, next.People) &&
		reflect.DeepEqual(prevBase.Pools, next.Pools) &&
		(!e.showPreview || !affectsScope(prevBase, next)) &&
		(!stop || !e.edit || e.draft.AutoPost == nil || !*e.draft.AutoPost) {
		e.rev = nextRev
	}
}

func (a *App) configReady() bool {
	s := a.snap
	return a.cfg.loaded && a.cfg.pendingSave == nil && a.cfg.remoteRev == "" &&
		s.Online && s.ConfigLoaded && s.ConfigErr == nil && s.Config.Revision == a.cfg.revision &&
		!a.isBusy("provider.cleanup") && !a.isBusy("config.save") && !a.isBusy("github.action") && a.currentAccount(s.accountEpoch) && a.schemaCompatible()
}

func (a *App) resetEditors() {
	a.repos = reposPage{tab: a.repos.tab, filter: a.repos.filter, query: a.repos.query}
	a.models = modelsState{}
}

func affectsScope(base, next store.Config) bool {
	return !slices.Equal(base.Watch.Owners, next.Watch.Owners) || base.Watch.IncludeForks != next.Watch.IncludeForks ||
		base.Watch.AutoPost != next.Watch.AutoPost || !reflect.DeepEqual(base.Repos, next.Repos) ||
		!reflect.DeepEqual(base.Owners, next.Owners) ||
		!reflect.DeepEqual(store.EffectiveRoutes(base), store.EffectiveRoutes(next)) || store.AutoPostMayExpand(base, next)
}

// saveConfig validates and previews the exact draft before a possible expansion.
// A preview does not confer permission to save subsequent edits.
func (a *App) saveConfig() {
	d := &a.cfg
	if !a.configReady() || d.reconfirm || !d.dirty() || a.isBusy("config.preview") {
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
	p := saveProposal{config: cloneConfig(d.work), revision: d.revision, identity: a.identity()}
	d.saveErr = ""
	if !affectsScope(d.base, p.config) || !p.config.AnyAutoPostEnabled() {
		a.commitConfig(p, false)
		return
	}
	epoch := a.snap.accountEpoch
	a.query("config.preview", func(ctx context.Context) error {
		var err error
		p.preview, err = a.client.PreviewWatch(ctx, p.config, p.revision)
		return err
	}, func(err error) {
		if epoch != a.snap.accountEpoch || !a.currentAccount(epoch) {
			// An obsolete read can only release the slot. An explicit
			// edit from the current connection needs its own fresh preview.
			a.flushConfigEdits()
			return
		}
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

func restoreScope(dst *store.Config, src store.Config) {
	saved := cloneConfig(src)
	dst.GitHub.User = saved.GitHub.User
	dst.Watch.Owners = saved.Watch.Owners
	dst.Watch.IncludeForks = saved.Watch.IncludeForks
	dst.Watch.AutoPost = saved.Watch.AutoPost
	dst.Watch.Authors = saved.Watch.Authors
	dst.Watch.Who = saved.Watch.Who
	dst.Repos = saved.Repos
	dst.Owners = saved.Owners
	dst.Routes = saved.Routes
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
			if a.proposalCurrent(p) {
				if before := d.rollback; before != nil && before.epoch == a.snap.accountEpoch {
					restoreScope(&d.work, before.work)
				}
				d.rollback = nil
				if d.dirty() {
					d.saveErr = a.T("cfg.notApplied")
				} else {
					d.saveErr = ""
					d.manualDraft = false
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
	// Start a separate batch for edits made during this write. An emergency
	// stop uses the saved config and leaves the current draft pending.
	var rollback *configEdit
	if !stop {
		rollback, d.rollback = d.rollback, nil
	}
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
			if rollback != nil {
				d.rollback = rollback
			}
			d.queued = nil
			d.saveErr = a.configErrorText(err)
			a.toast(d.saveErr)
			return
		}
		if !current || d.remoteRev != "" && d.remoteRev != saved.Revision {
			if d.queued != nil && d.queued.epoch == epoch && reflect.DeepEqual(d.work, d.base) && !reflect.DeepEqual(receipt.proposed, cloneConfig(d.work)) {
				d.retainUndo = true
			}
			if d.queued != nil && (current || d.queued.epoch == epoch) {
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
			if reflect.DeepEqual(p.config, cloneConfig(saved.Config)) {
				a.advanceFormRevisions(prevRev, prevBase, saved.Config, stop)
			}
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
		"cfg.changed":    {"设置或监控范围有变化，请重新核对。", "Settings or watch scope changed. Review the changes again.", "設定または対象範囲が変わりました。再度確認してください。"},
		"cfg.confirm":    {"确认自动发布范围", "Confirm automatic publication", "自動公開の範囲を確認"},
		"cfg.impact":     {"发布身份 @%s，变更后监控 %d 个已知仓库，新增 %d 个，移除 %d 个。匹配的审查会直接发布到 GitHub。", "Publishing as @%s. %d known repositories in scope, %d added, %d removed. Matching reviews will be posted to GitHub.", "@%s として公開。対象は既知の %d 件、追加 %d 件、削除 %d 件。一致するレビューは GitHub に公開されます。"},
		"cfg.unknown":    {"以下账号的仓库范围尚未确定，后续发现的仓库也可能自动发布。%s", "Future repositories may also be included for %s", "今後検出されるリポジトリも含まれる可能性があります。%s"},
		"cfg.incomplete": {"部分 PR 的匹配结果尚未确定。", "Some PR matches are still unknown.", "一部の PR の適用結果は未確定です。"},
		"cfg.identity":   {"请先核实 GitHub 发布身份。", "Verify the GitHub account first.", "先に GitHub アカウントを確認してください。"},
		"cfg.approve":    {"确认应用", "Confirm and apply", "確認して適用"},
	})
}
