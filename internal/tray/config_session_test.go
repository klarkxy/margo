package tray

import (
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/store"
)

func TestCancelPostingPreservesUnrelatedInput(t *testing.T) {
	f := sampleClient()
	f.config.Config.Watch.AutoPost = false
	f.preview = api.WatchPreview{Login: "reviewer", RequiresConfirmation: true, InventoryVersion: "inv-1", UnknownCountsKnown: true}
	a, tt := newWindow(t, f)
	a.cfg.work.Timeout = "17m"
	a.changeSetting(func() { a.cfg.work.Watch.AutoPost = true })
	a.changeSetting(func() { a.cfg.work.Watch.IncludeForks = true })
	framesUntil(t, tt, func() bool { return a.cfg.confirm != nil })
	settleFrames(tt)
	click(t, tt, a.T("common.cancel"))
	if a.cfg.work.Timeout != "17m" || !a.cfg.dirty() || a.cfg.work.Watch.AutoPost || a.cfg.work.Watch.IncludeForks || f.called("save config") {
		t.Fatal("cancel lost unrelated edits or enabled automatic posting")
	}
}

func TestCancelPostingKeepsPreviouslyApprovedScope(t *testing.T) {
	f := sampleClient()
	f.config.Config.Watch.AutoPost = false
	f.preview = api.WatchPreview{Login: "reviewer", RequiresConfirmation: true, InventoryVersion: "inv-1", UnknownCountsKnown: true}
	a, tt := newWindow(t, f)
	c := &orderedConfigClient{fakeClient: f, start: make(chan store.Config, 2), release: make(chan struct{})}
	a.client = c
	a.changeSetting(func() { a.cfg.work.Watch.AutoPost = true })
	framesUntil(t, tt, func() bool { return a.cfg.confirm != nil })
	settleFrames(tt)
	click(t, tt, a.T("cfg.approve"))
	select {
	case <-c.start:
	case <-time.After(3 * time.Second):
		t.Fatal("approved write did not start")
	}
	a.changeSetting(func() { a.cfg.work.Timeout = "17m" })
	a.changeSetting(func() { a.cfg.work.Watch.IncludeForks = true })
	close(c.release)
	framesUntil(t, tt, func() bool { return a.cfg.confirm != nil })
	settleFrames(tt)
	click(t, tt, a.T("common.cancel"))
	if !a.cfg.work.Watch.AutoPost || a.cfg.work.Watch.IncludeForks || a.cfg.work.Timeout != "17m" || a.cfg.revision != "rev-1+1" || len(c.start) != 0 {
		t.Fatal("cancel crossed the approved write or lost the next input")
	}
}

func TestPendingWriteCannotReviveUndoAfterReconnect(t *testing.T) {
	a, f := identityFixture(t)
	c := &orderedConfigClient{fakeClient: f.fakeClient, start: make(chan store.Config, 2), release: make(chan struct{})}
	a.client = c
	a.changeSetting(func() { a.cfg.work.Timeout = "14m" })
	select {
	case <-c.start:
	case <-time.After(3 * time.Second):
		t.Fatal("no initial write")
	}
	reconnectIdentity(t, a, f)
	a.cfg.discard()
	a.changeSetting(func() { a.cfg.work.Timeout = "21m" })
	a.changeSetting(func() { a.cfg.work.Timeout = a.cfg.base.Timeout })
	undo := a.cfg.queued
	if undo == nil || undo.epoch != a.snap.accountEpoch || a.cfg.dirty() {
		t.Fatal("no reverted edit in the new session")
	}
	close(c.release)
	settle(t, a, func() bool { return !a.isBusy("config.save") })
	// A fresh read from the new connection still has its original revision.
	// It can release the queue, but must not replay an already reverted edit.
	next := *a.snap
	next.FetchedAt = time.Now().Add(time.Second)
	a.cfg.sync(&next)
	a.flushConfigEdits()
	settle(t, a, func() bool { return !a.isBusy("config.save") })
	if a.cfg.dirty() || a.cfg.queued != nil || len(c.start) != 0 {
		t.Fatal("a late write turned another session's reverted edit into a pending change")
	}
}

func TestSwitchHoldsUnappliedEdits(t *testing.T) {
	a, f := identityFixture(t)
	a.cfg.work.Timeout = "30m"
	f.useAccount("second")
	refreshIdentity(t, a)
	refreshIdentity(t, a)
	if !a.cfg.reconfirm || !a.cfg.dirty() {
		t.Fatal("old edits were not isolated")
	}
	a.changeSetting(func() { a.cfg.work.Logs.Debug = true })
	settle(t, a, func() bool { return !a.isBusy("config.save") })
	if f.called("save config") || a.cfg.work.Timeout != "30m" || !a.cfg.work.Logs.Debug {
		t.Fatal("submitted old settings for a new account")
	}
	// Manually reverting all pending edits back to base must clear reconfirm/manualDraft.
	a.changeSetting(func() {
		a.cfg.work.Timeout = a.cfg.base.Timeout
		a.cfg.work.Logs.Debug = a.cfg.base.Logs.Debug
	})
	if a.cfg.reconfirm || a.cfg.manualDraft || a.cfg.dirty() {
		t.Fatalf("reverting edits back to base left reconfirm=%v manualDraft=%v dirty=%v", a.cfg.reconfirm, a.cfg.manualDraft, a.cfg.dirty())
	}
	// Re-dirty and verify discard also releases old settings.
	a.cfg.work.Timeout = "30m"
	a.cfg.reconfirm = true
	a.cfg.manualDraft = true
	a.cfg.discard()
	if a.cfg.reconfirm || a.cfg.manualDraft || a.cfg.dirty() {
		t.Fatal("discard did not release old settings")
	}
}

func TestPendingWriteFinishesDuringNextEdit(t *testing.T) {
	for _, tc := range []string{"revert input", "emergency stop", "conflict", "editor"} {
		t.Run(tc, func(t *testing.T) {
			f := sampleClient()
			a := newTestApp(f)
			a.drain()
			c := &orderedConfigClient{fakeClient: f, start: make(chan store.Config, 3), release: make(chan struct{})}
			a.client = c
			if tc == "emergency stop" {
				a.disablePosting()
			} else {
				a.changeSetting(func() { a.cfg.work.Timeout = "12m" })
			}
			select {
			case <-c.start:
			case <-time.After(3 * time.Second):
				t.Fatal("no initial write")
			}
			if tc == "editor" {
				a.openPool("daily")
				a.models.member = "new member"
			} else {
				a.changeSetting(func() {
					if tc == "conflict" {
						a.cfg.work.Timeout = ""
					} else {
						a.cfg.work.Timeout = "16m"
					}
				})
			}
			var tt *ui.Tester
			if tc == "revert input" {
				a.navigate(PageSettings)
				a.settings.search = a.T("field.timeout")
				tt = openTester(t, a.View, 1180, 760, ui.TesterOptions{})
				focusSetting(t, tt, a.T("field.timeout"))
				tt.Key(ui.Cmd, ui.KeyA)
				tt.Type("18")
				tt.Frame()
				if a.cfg.work.Timeout != "18" || a.cfg.typing == nil {
					t.Fatal("no partial input")
				}
			}
			if tc == "conflict" {
				a.cfg.remoteRev = "external"
			}
			close(c.release)
			settle(t, a, func() bool { return !a.isBusy("config.save") })
			switch tc {
			case "editor":
				if a.models.rev != a.cfg.revision || !a.models.poolOpen || a.models.member != "new member" {
					t.Fatal("own write invalidated a newer dialog")
				}
			case "conflict":
				next := *a.snap
				next.FetchedAt = time.Now().Add(time.Second)
				next.Config.Revision = "external"
				next.Config.Config.Timeout = "12m"
				a.cfg.sync(&next)
				if !a.cfg.dirty() || a.cfg.remoteRev != "external" || a.cfg.work.Timeout != "" || len(c.start) > 0 {
					t.Fatal("external snapshot replaced a pending undo")
				}
			case "emergency stop":
				if a.cfg.dirty() || a.cfg.base.AnyAutoPostEnabled() || a.cfg.base.Timeout != "16m" || len(c.start) != 1 {
					t.Fatal("stop swallowed an unrelated committed edit")
				}
			case "revert input":
				if len(c.start) != 0 || a.cfg.work.Timeout != "18" {
					t.Fatal("partial input leaked into a write")
				}
				tt.Key(ui.Cmd, ui.KeyA)
				tt.Type("16m")
				tt.Frame()
				tt.Key(0, ui.KeyTab)
				tt.Frame()
				waitForApplied(t, a, tt)
				if a.cfg.dirty() || a.cfg.base.Timeout != "16m" || len(c.start) != 1 {
					t.Fatal("prior committed value was stranded")
				}
			}
		})
	}
}

func TestNewEditWhileObsoletePreviewDrains(t *testing.T) {
	a, f := identityFixture(t)
	c := &delayedConfigPreview{identityClient: f, started: make(chan struct{}), release: make(chan struct{})}
	a.client = c
	a.cfg.base.Watch.AutoPost = false
	a.cfg.work.Watch.AutoPost = true
	a.applyConfigEdits()
	select {
	case <-c.started:
	case <-time.After(3 * time.Second):
		t.Fatal("preview not started")
	}
	reconnectIdentity(t, a, f)
	a.cfg.discard()
	a.changeSetting(func() { a.cfg.work.Timeout = "20m" })
	close(c.release)
	settle(t, a, func() bool { return !a.isBusy("config.save") && !a.isBusy("config.preview") })
	if a.cfg.confirm != nil || a.cfg.base.Timeout != "20m" || a.cfg.dirty() {
		t.Fatalf("old preview blocked new edit: %v %s", a.cfg.confirm, a.cfg.saveErr)
	}
}

func TestLayoutDisposalCommitsOnlyTypedValue(t *testing.T) {
	f := sampleClient()
	a, tt := newWindow(t, f)
	a.navigate(PageSettings)
	a.settings.search = a.T("field.timeout")
	syncFrame(a, tt)
	focusSetting(t, tt, a.T("field.timeout"))
	tt.Type("14m")
	tt.Frame()
	a.settings.search = "field.idle"
	syncFrame(a, tt)
	framesUntil(t, tt, func() bool { return a.cfg.typing == nil && !a.isBusy("config.save") })
	if a.cfg.base.Timeout != "14m" || a.cfg.dirty() {
		t.Fatal("unmounted field lost its edit")
	}
}

func TestCancelPostingRevertsDirectScopeEditsAndKeepsMidPreviewInput(t *testing.T) {
	f := sampleClient()
	f.config.Config.Watch.AutoPost = true
	f.config.Config.Watch.IncludeForks = false
	f.config.Config.Routes = []store.RouteConfig{{Name: "skip-all", Action: store.RouteActionSkip}}
	f.preview = api.WatchPreview{Login: "reviewer", RequiresConfirmation: true, InventoryVersion: "inv-1", UnknownCountsKnown: true}
	a, tt := newWindow(t, f)
	// Removing a skip rule widens auto-post scope and must capture rollback.
	a.navigate(PageRepos)
	a.repos.tab = 1
	syncFrame(a, tt)
	click(t, tt, a.T("common.remove"))
	// Simulate an unrelated UI edit made while preview is in flight.
	a.changeSetting(func() { a.cfg.work.Logs.Debug = true })
	framesUntil(t, tt, func() bool { return a.cfg.confirm != nil })
	settleFrames(tt)
	click(t, tt, a.T("common.cancel"))
	if len(a.cfg.work.Routes) != 1 || !a.cfg.work.Logs.Debug {
		t.Fatalf("cancel failed to revert route removal or lost debug edit: routes=%d debug=%v", len(a.cfg.work.Routes), a.cfg.work.Logs.Debug)
	}
}

func TestEmergencyStopClearsOldRollbackAndPinsRuleEditor(t *testing.T) {
	f := sampleClient()
	f.config.Config.Watch.AutoPost = true
	f.config.Config.Watch.IncludeForks = false
	// Keep the saved route without AutoPost so prevBase.Routes == next.Routes
	// across disablePosting, ensuring the stop-specific rule draft guard is exercised.
	f.config.Config.Routes = []store.RouteConfig{{Name: "review-rule", Action: store.RouteActionReview}}
	f.preview = api.WatchPreview{Login: "reviewer", RequiresConfirmation: true, InventoryVersion: "inv-1", UnknownCountsKnown: true}
	a, tt := newWindow(t, f)
	c := &orderedConfigClient{fakeClient: f, start: make(chan store.Config, 3), release: make(chan struct{})}
	a.client = c
	// Start with an IncludeForks expansion that sets rollback, then trigger emergency stop.
	a.changeSetting(func() { a.cfg.work.Watch.IncludeForks = true })
	a.disablePosting()
	select {
	case <-c.start:
	case <-time.After(3 * time.Second):
		t.Fatal("emergency stop write did not start")
	}
	// Open the rule editor and toggle AutoPost=true in its draft while stop is in flight.
	a.editRule(0)
	autoTrue := true
	a.repos.rule.draft.AutoPost = &autoTrue
	oldRev := a.repos.rule.rev
	close(c.release)
	settle(t, a, func() bool { return !a.isBusy("config.save") })
	if a.repos.rule.rev != oldRev {
		t.Fatalf("emergency stop advanced rule editor revision from %q to %q despite AutoPost=true", oldRev, a.repos.rule.rev)
	}
	if a.cfg.rollback != nil {
		t.Fatalf("emergency stop left stale rollback behind: %+v", a.cfg.rollback)
	}
	// Re-enabling AutoPost and canceling must preserve IncludeForks=true.
	a.changeSetting(func() { a.cfg.work.Watch.AutoPost = true })
	framesUntil(t, tt, func() bool { return a.cfg.confirm != nil })
	settleFrames(tt)
	click(t, tt, a.T("common.cancel"))
	if a.cfg.work.Watch.AutoPost || !a.cfg.work.Watch.IncludeForks {
		t.Fatalf("cancel after emergency stop lost IncludeForks: auto=%v forks=%v", a.cfg.work.Watch.AutoPost, a.cfg.work.Watch.IncludeForks)
	}
}

func TestRetainUndoClearsWhenRemoteRestoresBaseRevision(t *testing.T) {
	f := sampleClient()
	a := newTestApp(f)
	a.drain()
	c := &orderedConfigClient{fakeClient: f, start: make(chan store.Config, 2), release: make(chan struct{})}
	a.client = c
	a.changeSetting(func() { a.cfg.work.Logs.Debug = true })
	select {
	case <-c.start:
	case <-time.After(3 * time.Second):
		t.Fatal("initial write did not start")
	}
	a.changeSetting(func() { a.cfg.work.Logs.Debug = false })
	a.cfg.remoteRev = "external"
	close(c.release)
	settle(t, a, func() bool { return !a.isBusy("config.save") })
	if !a.cfg.retainUndo || !a.cfg.dirty() {
		t.Fatal("expected retainUndo after late write under external conflict")
	}
	// External client restores the original revision; fresh snapshot clears retainUndo.
	next := *a.snap
	next.FetchedAt = time.Now().Add(time.Second)
	next.Config.Revision = a.cfg.revision
	next.Config.Config = cloneConfig(a.cfg.base)
	a.cfg.sync(&next)
	if a.cfg.retainUndo || a.cfg.dirty() || a.cfg.remoteRev != "" {
		t.Fatalf("retainUndo stuck after external restore: retain=%v dirty=%v remote=%q", a.cfg.retainUndo, a.cfg.dirty(), a.cfg.remoteRev)
	}
}

func TestReconnectReconfirmCancelRevertsScopeExpansion(t *testing.T) {
	a, f := identityFixture(t)
	f.config.Config.Watch.AutoPost = false
	f.config.Revision = "rev-0"
	f.preview = api.WatchPreview{Login: a.identity(), RequiresConfirmation: true, InventoryVersion: "inv-1", UnknownCountsKnown: true}
	refreshIdentity(t, a)
	a.cfg.work.Timeout = "19m"
	a.changeSetting(func() { a.cfg.work.Watch.AutoPost = true })
	reconnectIdentity(t, a, f)
	if !a.cfg.reconfirm || a.cfg.rollback != nil {
		t.Fatalf("expected reconfirm=true and cleared rollback after reconnect")
	}
	// A second scope edit made during reconfirm must not become the rollback
	// baseline for the pre-reconnect AutoPost expansion.
	a.changeSetting(func() { a.cfg.work.Watch.IncludeForks = true })
	a.navigate(PageSettings)
	tt := openTester(t, a.View, 1180, 760, ui.TesterOptions{})
	click(t, tt, a.T("cfg.applyPending"))
	framesUntil(t, tt, func() bool { return a.cfg.confirm != nil })
	settleFrames(tt)
	click(t, tt, a.T("common.cancel"))
	if a.cfg.work.Watch.AutoPost || a.cfg.work.Watch.IncludeForks || a.cfg.work.Timeout != "19m" {
		t.Fatalf("cancel after reconfirm failed to revert scope or lost timeout: auto=%v forks=%v timeout=%q", a.cfg.work.Watch.AutoPost, a.cfg.work.Watch.IncludeForks, a.cfg.work.Timeout)
	}
}
