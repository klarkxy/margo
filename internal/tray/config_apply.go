package tray

import (
	"reflect"

	"github.com/egoist/mygo/ui"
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
	if edit == nil || edit.epoch != a.snap.accountEpoch {
		return false
	}
	if reflect.DeepEqual(edit.work, a.cfg.work) {
		return true
	}
	return reflect.DeepEqual(edit.work, cloneConfig(a.cfg.work))
}

func (a *App) recordScopeRollback(before *configEdit) {
	// Edits coalesced during preview share one confirmation. A second
	// expansion must not become the rollback point for the first one.
	// During reconfirm, the confirmation baseline is d.base (rebuilt on apply).
	if !a.cfg.reconfirm && a.cfg.rollback == nil && affectsScope(before.work, a.cfg.work) && a.cfg.work.AnyAutoPostEnabled() {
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
func (a *App) settingInput(input *ui.TextInputElement, text *ui.Signal[string], value func() string, change func()) {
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
		if before.epoch != a.snap.accountEpoch {
			a.bump()
			return
		}
		if !a.matchesEdit(before) {
			a.recordScopeRollback(before)
			a.applyConfigEdits()
			return
		}
		if a.cfg.queued != nil && !a.isBusy("config.save") && !a.isBusy("config.preview") {
			a.flushConfigEdits()
		}
		a.bump()
	}
	ui.OnCleanup(func() {
		if !a.exiting && edit != nil && a.cfg.typing == edit {
			a.post(finish)
		}
	})
	input.OnSubmit(finish).OnFocusLeave(finish)
	// Undo and redo update the text signal without firing OnChange.
	// Values mirrored from a service refresh already match the draft.
	ui.Watch(text.Get, func(shown, _ string) {
		if shown == value() {
			return
		}
		if edit == nil || a.cfg.typing != edit {
			if prev := a.cfg.typing; prev != nil && prev != edit && prev.epoch == a.snap.accountEpoch {
				// Another input was unmounted before its deferred cleanup ran;
				// inherit its pre-edit snapshot so auto-apply is preserved.
				edit = prev
			} else {
				edit = a.currentEdit()
			}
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
	if d.reconfirm || d.manualDraft {
		if d.dirty() {
			return
		}
		d.reconfirm = false
		d.manualDraft = false
	}
	if d.pendingRevert {
		return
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
	if edit == nil {
		return
	}
	if !a.currentAccount(edit.epoch) || edit.epoch != a.snap.accountEpoch {
		d.queued = nil
		return
	}
	if d.confirm != nil || d.reconfirm || d.manualDraft || d.pendingRevert {
		d.queued = nil
		return
	}
	if d.pendingSave != nil || a.isBusy("config.save") || a.isBusy("config.preview") {
		return
	}
	if !a.matchesEdit(edit) {
		if d.typing == nil || d.typing.epoch != edit.epoch {
			d.queued = nil
		}
		return
	}
	d.queued = nil
	a.applyConfigEdits()
}
