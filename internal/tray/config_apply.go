package tray

import (
	"reflect"
	"slices"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/store"
)

// A second committed field can arrive while the previous update is waiting
// for the service. Coalesce complete edits, never keystrokes or poll results.
type configEdit struct {
	work   store.Config
	revert *store.Config // pre-scope-change draft to restore if auto-confirm is canceled
	epoch  uint64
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

func (a *App) canAutoApplyFrom(before *configEdit) bool {
	d := &a.cfg
	if !d.loaded || d.manualDraft || d.pendingRevert || before == nil || before.epoch != a.snap.accountEpoch {
		return false
	}
	if reflect.DeepEqual(before.work, d.base) || reflect.DeepEqual(before.work, cloneConfig(d.base)) {
		return true
	}
	return d.inlineEdit != nil && d.inlineEdit.epoch == before.epoch && reflect.DeepEqual(d.inlineEdit.work, before.work)
}

func (a *App) commitSettingEdit(before *configEdit) {
	d := &a.cfg
	if !a.canAutoApplyFrom(before) {
		d.manualDraft = true
		a.bump()
		return
	}
	var revert *store.Config
	if d.previewRevert != nil {
		rev := cloneConfig(*d.previewRevert)
		revert = &rev
	} else if affectsScope(before.work, d.work) {
		rev := cloneConfig(before.work)
		revert = &rev
	} else if affectsScope(d.base, d.work) {
		rev := cloneConfig(d.base)
		revert = &rev
	}
	a.applyConfigEditsWithRevert(revert)
}

// revertScopeEdit rolls back only the publication/watch scope fields from prev,
// keeping any unrelated pending or concurrent edits intact.
func revertScopeEdit(work *store.Config, prev store.Config) {
	work.Watch.Owners = slices.Clone(prev.Watch.Owners)
	work.Watch.IncludeForks = prev.Watch.IncludeForks
	work.Watch.AutoPost = prev.Watch.AutoPost
	work.Watch.Who = prev.Watch.Who
	if prev.Watch.Authors != nil {
		work.Watch.Authors = slices.Clone(prev.Watch.Authors)
	} else {
		work.Watch.Authors = nil
	}
	work.Repos = store.CloneRepos(prev.Repos)
	work.Routes = store.CloneRoutes(prev.Routes)
}

// Shared controls can also be editing an isolated dialog (a rule, a
// provider, or parameters for just one review). Only a change to the actual
// configuration is an instruction to update the service.
func (a *App) changeSetting(change func()) {
	before := a.currentEdit()
	change()
	if !a.matchesEdit(before) {
		a.commitSettingEdit(before)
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
		if before.epoch != a.snap.accountEpoch {
			a.bump()
			return
		}
		if !a.matchesEdit(before) {
			a.commitSettingEdit(before)
			return
		}
		if a.cfg.queued != nil {
			a.flushConfigEdits()
		}
		a.bump()
	}
	ui.OnCleanup(func() {
		if !a.exiting && edit != nil {
			a.post(finish)
		}
	})
	input.OnSubmit(finish).OnFocusLeave(finish).OnChange(func() {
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
	a.applyConfigEditsWithRevert(nil)
}

func (a *App) applyConfigEditsWithRevert(revert *store.Config) {
	d := &a.cfg
	defer a.bump()
	if !d.loaded || a.exiting || d.manualDraft || d.pendingRevert {
		return
	}
	d.inlineEdit = a.currentEdit()
	if a.isBusy("config.save") || a.isBusy("config.preview") {
		q := a.currentEdit()
		q.revert = revert
		d.queued = q
		return
	}
	d.queued = nil
	if !d.dirty() {
		d.saveErr = ""
		d.inlineEdit = nil
		return
	}
	if !a.configReady() || a.snap.accountPending || a.snap.Status.Draining() {
		d.saveErr = a.T("cfg.notApplied")
		return
	}
	a.saveConfigWithRevert(revert)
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
	if d.confirm != nil || d.manualDraft || d.pendingRevert {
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
	a.applyConfigEditsWithRevert(edit.revert)
}
