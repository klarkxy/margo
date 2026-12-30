package tray

import (
	"reflect"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/store"
)

// A second committed field can arrive while the previous update is waiting
// for the service. Coalesce complete edits, never keystrokes or poll results.
type configEdit struct {
	work  store.Config
	epoch uint64
}

func (a *App) currentEdit() *configEdit {
	return &configEdit{work: cloneConfig(a.cfg.work), epoch: a.snap.accountEpoch}
}

func (a *App) matchesEdit(edit *configEdit) bool {
	return edit != nil && edit.epoch == a.snap.accountEpoch && reflect.DeepEqual(edit.work, cloneConfig(a.cfg.work))
}

func (a *App) recordScopeRollback(before *configEdit) {
	// Edits coalesced during preview share one confirmation. A second
	// expansion must not become the rollback point for the first one.
	if a.cfg.rollback == nil && affectsScope(before.work, a.cfg.work) && a.cfg.work.AnyAutoPostEnabled() {
		a.cfg.rollback = before
	}
}

// Shared controls can also be editing an isolated dialog (a rule, a
// provider, or parameters for just one review). Only a change to the actual
// configuration is an instruction to update the service.
func (a *App) changeSetting(change func()) {
	before := a.currentEdit()
	change()
	if !a.matchesEdit(before) {
		a.recordScopeRollback(before)
		a.applyConfigEdits()
	} else {
		a.bump()
	}
}

// Track the original draft once per edit. Keep the working value current
// for validation and conflict detection, but don't write a partially typed
// duration, model limit or label. Enter and focus loss share one commit.
func (a *App) settingInput(input *ui.TextInputElement, change func()) {
	var edit *configEdit
	finish := func() {
		if edit == nil {
			return
		}
		before := edit
		edit = nil
		if a.cfg.typing != before {
			return
		}
		a.cfg.typing = nil
		if before.epoch == a.snap.accountEpoch && !a.matchesEdit(before) {
			a.applyConfigEdits()
		} else if !a.isBusy("config.save") && !a.isBusy("config.preview") {
			a.flushConfigEdits()
		}
	}
	ui.OnCleanup(func() {
		if edit != nil && a.cfg.typing == edit {
			a.post(finish)
		}
	})
	input.OnSubmit(finish).OnFocusLeave(finish).OnChange(func() {
		if edit == nil || a.cfg.typing != edit {
			edit = a.currentEdit()
			a.cfg.typing = edit
		}
		change()
	})
}

// Only explicit UI actions enter this path. Reconnecting or reloading a
// snapshot must never grant permission to retry an old write.
func (a *App) applyConfigEdits() {
	d := &a.cfg
	defer a.bump()
	if !d.loaded || a.exiting {
		return
	}
	if d.reconfirm {
		if d.dirty() {
			return
		}
		d.reconfirm = false
	}
	if a.isBusy("config.save") || a.isBusy("config.preview") {
		d.queued = a.currentEdit()
		return
	}
	d.queued = nil
	if !d.dirty() {
		d.rollback = nil
		d.saveErr = ""
		return
	}
	if !a.configReady() || a.snap.accountPending || a.snap.Status.Draining() {
		d.saveErr = a.T("cfg.notApplied")
		return
	}
	a.saveConfig()
}

func (a *App) flushConfigEdits() {
	d := &a.cfg
	edit := d.queued
	if edit == nil || d.pendingSave != nil {
		return
	}
	if edit.epoch == a.snap.accountEpoch && d.typing != nil && !a.matchesEdit(edit) {
		// The next field is still being typed. Committing it supersedes
		// this snapshot. Undoing that input must still apply this one.
		return
	}
	d.queued = nil
	if d.confirm == nil && a.matchesEdit(edit) && a.currentAccount(edit.epoch) {
		a.applyConfigEdits()
	}
}

// Advance only an editor opened during our own successful write. Leave
// credential operations, previews and unrelated service revisions pinned.
func (a *App) advanceEditors(p saveProposal, saved api.ConfigSnapshot, stop bool) {
	if !reflect.DeepEqual(p.config, cloneConfig(saved.Config)) {
		return
	}
	m, r := &a.models, &a.repos
	if (m.poolOpen || m.individualOpen) && m.rev == p.revision {
		m.rev = saved.Revision
	}
	if m.provider.edit && m.provider.rev == p.revision {
		m.provider.rev = saved.Revision
	}
	if (r.rule.edit || r.rule.person) && r.rule.rev == p.revision {
		// An emergency stop disables auto-post on saved rules; keep an open
		// rule editor pinned to the old revision if its draft or saved rule
		// had auto-post enabled so submitting cannot silently re-introduce it.
		ruleStopConflict := false
		if stop && r.rule.edit {
			if r.rule.draft.AutoPost != nil && *r.rule.draft.AutoPost {
				ruleStopConflict = true
			} else if i := r.rule.index; i >= 0 && i < len(a.cfg.base.Routes) && i < len(saved.Config.Routes) &&
				!reflect.DeepEqual(a.cfg.base.Routes[i].AutoPost, saved.Config.Routes[i].AutoPost) {
				ruleStopConflict = true
			}
		}
		if !ruleStopConflict {
			r.rule.rev = saved.Revision
		}
	}
	if (r.discovery || r.adding) && r.editorRev == p.revision {
		r.editorRev = saved.Revision
	}
}
