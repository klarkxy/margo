package tray

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/store"
)

// Use the real desktop fields. The caption precedes the input and has the
// same accessible text, so click in the control column.
func focusSetting(t *testing.T, tt *ui.Tester, label string) {
	t.Helper()
	settleFrames(tt)
	caption, ok := tt.Find(label)
	if !ok {
		t.Fatalf("missing %s in %q", label, tt.Texts())
	}
	p := caption.Center()
	p.X += 190
	tt.ClickAt(p)
	tt.Frame()
	if !tt.Focused(label) || !tt.TextInputState().Active {
		t.Fatalf("%s did not take focus at %+v: %q", label, p, tt.Texts())
	}
}

func waitForApplied(t *testing.T, a *App, tt *ui.Tester) {
	t.Helper()
	framesUntil(t, tt, func() bool { return !a.isBusy("config.save") && !a.isBusy("config.preview") })
	settleFrames(tt)
}

func TestSettingsCommitOnBlurOrEnter(t *testing.T) {
	for _, mode := range []string{"tab", "enter", "window", "navigate"} {
		t.Run(mode, func(t *testing.T) {
			f := sampleClient()
			a, tt := newWindow(t, f)
			a.navigate(PageSettings)
			label := a.T("field.timeout")
			a.settings.search = label
			syncFrame(a, tt)
			focusSetting(t, tt, label)
			for _, part := range []string{"1", "2", "m"} {
				tt.Type(part)
				tt.Frame()
				if a.isBusy("config.save") || f.called("save config") || !tt.Focused(label) {
					t.Fatalf("wrote or lost focus before commit %q", part)
				}
			}
			if !a.cfg.dirty() || a.cfg.work.Timeout != "12m" || tt.HasText(a.T("common.save")) {
				t.Fatalf("invalid live field %q, %q", a.cfg.work.Timeout, tt.Texts())
			}
			switch mode {
			case "tab":
				tt.Key(0, ui.KeyTab)
			case "window":
				tt.SetFocused(false)
			case "enter":
				tt.Key(0, ui.KeyEnter)
			case "navigate":
				click(t, tt, a.T("nav.prs"))
			}
			tt.Frame()
			waitForApplied(t, a, tt)
			if a.cfg.dirty() || a.cfg.base.Timeout != "12m" || !f.called("save config") {
				t.Fatalf("blur did not apply %q; error=%q, UI=%q", a.cfg.base.Timeout, a.cfg.saveErr, tt.Texts())
			}
			tt.SetFocused(true)
			tt.Key(0, ui.KeyTab)
			tt.Frame()
			waitForApplied(t, a, tt)
			if a.cfg.revision != "rev-1+1" {
				t.Fatalf("duplicate write after blur %q", a.cfg.revision)
			}
		})
	}
}

func TestSettingsInvalidAndFailedWritesRetainInput(t *testing.T) {
	f := sampleClient()
	a, tt := newWindow(t, f)
	a.navigate(PageSettings)
	label := a.T("field.timeout")
	a.settings.search = label
	syncFrame(a, tt)
	focusSetting(t, tt, label)
	tt.Type("17q")
	tt.Key(0, ui.KeyTab)
	tt.Frame()
	waitForApplied(t, a, tt)
	if a.cfg.saveErr == "" || !a.cfg.dirty() || a.cfg.work.Timeout != "17q" || f.called("save config") {
		t.Fatalf("invalid field lost or saved: %q %q", a.cfg.saveErr, a.cfg.work.Timeout)
	}
	f.saveErr = errors.New("disk busy")
	focusSetting(t, tt, label)
	tt.Key(ui.Ctrl, ui.KeyA)
	tt.Type("17m")
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	waitForApplied(t, a, tt)
	if !tt.HasText("disk busy") || !a.cfg.dirty() || a.cfg.work.Timeout != "17m" {
		t.Fatalf("failed write lost input: %q %q", a.cfg.saveErr, tt.Texts())
	}
	f.saveErr = nil
	click(t, tt, a.T("common.retry"))
	waitForApplied(t, a, tt)
	if a.cfg.dirty() || a.cfg.base.Timeout != "17m" || a.cfg.saveErr != "" {
		t.Fatalf("retry failed: %q", a.cfg.saveErr)
	}
}

type orderedConfigClient struct {
	*fakeClient
	start   chan store.Config
	release chan struct{}
}

func (f *orderedConfigClient) SaveConfig(ctx context.Context, c store.Config, rev string) (api.ConfigSnapshot, error) {
	f.start <- cloneConfig(c)
	select {
	case <-ctx.Done():
		return api.ConfigSnapshot{}, ctx.Err()
	case <-f.release:
	}
	f.mu.Lock()
	current := f.config.Revision
	f.mu.Unlock()
	if rev != current {
		return api.ConfigSnapshot{}, errors.New("stale revision")
	}
	return f.fakeClient.SaveConfig(ctx, c, rev)
}

func TestCommittedEditsAreSerializedAndBoundToAccount(t *testing.T) {
	for _, mode := range []string{"edits", "undo", "switch", "partial", "external"} {
		t.Run(mode, func(t *testing.T) {
			f := sampleClient()
			a := newTestApp(f)
			a.drain()
			c := &orderedConfigClient{fakeClient: f, start: make(chan store.Config, 4), release: make(chan struct{})}
			a.client = c
			a.cfg.work.Timeout = "12m"
			a.applyConfigEdits()
			select {
			case first := <-c.start:
				if first.Timeout != "12m" {
					t.Fatal(first.Timeout)
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("first write never started: %s", a.cfg.saveErr)
			}
			a.cfg.work.Timeout = "15m"
			a.applyConfigEdits()
			a.cfg.work.Timeout = "16m"
			if mode == "undo" {
				a.cfg.work.Timeout = ""
			}
			a.applyConfigEdits()
			switch mode {
			case "switch":
				a.snap.accountEpoch++
			case "partial":
				a.cfg.work.Timeout = "18"
			case "external":
				a.cfg.remoteRev = "another"
			}
			if len(c.start) > 0 {
				t.Fatal("overlapping writes")
			}
			close(c.release)
			settle(t, a, func() bool { return !a.isBusy("config.save") })
			if mode == "edits" || mode == "undo" {
				want := "16m"
				if mode == "undo" {
					want = ""
				}
				if a.cfg.dirty() || a.cfg.base.Timeout != want || a.cfg.revision != "rev-1+1+1" || len(c.start) != 1 {
					t.Fatalf("lost most recent change: got %q, %q, %d, %s", a.cfg.base.Timeout, a.cfg.revision, len(c.start), a.cfg.saveErr)
				}
			} else if len(c.start) > 0 || !a.cfg.dirty() || a.cfg.work.Timeout == "12m" {
				t.Fatal("crossed identity, conflict or incomplete field")
			}
		})
	}
}

func TestAutomaticScopeExpansionStillRequiresConfirmation(t *testing.T) {
	f := sampleClient()
	f.config.Config.Watch.AutoPost = false
	f.preview = api.WatchPreview{Login: "reviewer", RequiresConfirmation: true, InventoryVersion: "inv-1", UnknownCountsKnown: true}
	a, tt := newWindow(t, f)
	a.navigate(PageSettings)
	a.settings.search = a.T("field.auto")
	syncFrame(a, tt)
	settleFrames(tt)
	click(t, tt, a.T("field.auto"))
	framesUntil(t, tt, func() bool { return a.cfg.confirm != nil })
	settleFrames(tt)
	if f.called("save config") || !tt.HasText(a.T("cfg.confirm")) {
		t.Fatalf("unexpected scope change %s", strings.Join(tt.Texts(), " "))
	}
	click(t, tt, a.T("common.cancel"))
	settleFrames(tt)
	if a.cfg.confirm != nil || a.cfg.work.Watch.AutoPost || f.called("save config") {
		t.Fatal("cancel left posting enabled")
	}
	click(t, tt, a.T("field.auto"))
	framesUntil(t, tt, func() bool { return a.cfg.confirm != nil })
	settleFrames(tt)
	click(t, tt, a.T("cfg.approve"))
	waitForApplied(t, a, tt)
	if a.cfg.dirty() || !a.cfg.base.Watch.AutoPost || !f.called("save config") {
		t.Fatal(a.cfg.saveErr)
	}
}

func TestInlineEditDoesNotAutoSaveManualOrPreviousAccountDraft(t *testing.T) {
	for _, mode := range []string{"manual_draft", "account_switch"} {
		t.Run(mode, func(t *testing.T) {
			f := sampleClient()
			a := newTestApp(f)
			a.drain()
			if mode == "manual_draft" {
				// Simulate an assistant proposal or rule form draft in cfg.work.
				a.cfg.work.Concurrency = 3
				a.cfg.work.Timeout = "25m"
				a.cfg.manualDraft = true
			} else {
				// Previous account had an unapplied inline edit, then account epoch changed.
				a.changeSetting(func() { a.cfg.work.Timeout = "30m" })
				settle(t, a, func() bool { return !a.isBusy("config.save") })
				f.mu.Lock()
				f.saveErr = errors.New("offline")
				f.mu.Unlock()
				a.changeSetting(func() { a.cfg.work.Timeout = "31m" })
				settle(t, a, func() bool { return !a.isBusy("config.save") })
				f.mu.Lock()
				f.saveErr = nil
				f.mu.Unlock()
				a.mu.Lock()
				a.snap.accountEpoch++
				if a.last != nil {
					a.last.accountEpoch = a.snap.accountEpoch
				}
				a.mu.Unlock()
				a.resetAccountUI("reviewer-b")
			}
			if !a.configReady() {
				t.Fatalf("%s: expected configReady before inline toggle", mode)
			}
			beforeCalls := 0
			f.mu.Lock()
			for _, c := range f.calls {
				if c == "save config" {
					beforeCalls++
				}
			}
			f.mu.Unlock()

			// An unrelated inline toggle must NOT auto-save the pending draft.
			a.changeSetting(func() { a.cfg.work.Logs.Debug = true })
			settle(t, a, func() bool { return !a.isBusy("config.save") })

			afterCalls := 0
			f.mu.Lock()
			for _, c := range f.calls {
				if c == "save config" {
					afterCalls++
				}
			}
			f.mu.Unlock()
			if afterCalls != beforeCalls {
				t.Fatalf("%s: inline toggle unexpectedly saved draft (%d -> %d)", mode, beforeCalls, afterCalls)
			}
			if !a.cfg.dirty() || !a.cfg.work.Logs.Debug || !a.cfg.manualDraft {
				t.Fatalf("%s: expected dirty manualDraft with Logs.Debug=true, got dirty=%v manual=%v", mode, a.cfg.dirty(), a.cfg.manualDraft)
			}
		})
	}
}

func TestCancelConfirmPreservesUnrelatedEdits(t *testing.T) {
	t.Run("explicit_save_keeps_draft", func(t *testing.T) {
		f := sampleClient()
		f.config.Config.Watch.AutoPost = false
		f.preview = api.WatchPreview{Login: "reviewer", RequiresConfirmation: true, InventoryVersion: "inv-1", UnknownCountsKnown: true}
		a, tt := newWindow(t, f)
		a.cfg.work.Timeout = "25m"
		a.cfg.work.Watch.AutoPost = true
		a.cfg.manualDraft = true
		a.saveConfig()
		framesUntil(t, tt, func() bool { return a.cfg.confirm != nil })
		settleFrames(tt)
		click(t, tt, a.T("common.cancel"))
		settleFrames(tt)
		if a.cfg.confirm != nil || a.cfg.work.Timeout != "25m" || !a.cfg.work.Watch.AutoPost {
			t.Fatalf("explicit save cancel should keep draft intact: confirm=%v timeout=%q auto=%v", a.cfg.confirm, a.cfg.work.Timeout, a.cfg.work.Watch.AutoPost)
		}
	})

	t.Run("inline_auto_post_reverts_only_scope_keeping_failed_edit", func(t *testing.T) {
		f := sampleClient()
		f.config.Config.Watch.AutoPost = false
		f.preview = api.WatchPreview{Login: "reviewer", RequiresConfirmation: true, InventoryVersion: "inv-1", UnknownCountsKnown: true}
		a, tt := newWindow(t, f)
		f.saveErr = errors.New("disk busy")
		a.changeSetting(func() { a.cfg.work.Timeout = "17m" })
		waitForApplied(t, a, tt)
		f.saveErr = nil
		a.changeSetting(func() { a.cfg.work.Watch.AutoPost = true })
		framesUntil(t, tt, func() bool { return a.cfg.confirm != nil })
		settleFrames(tt)
		click(t, tt, a.T("common.cancel"))
		settleFrames(tt)
		if a.cfg.confirm != nil || a.cfg.work.Watch.AutoPost || a.cfg.work.Timeout != "17m" {
			t.Fatalf("auto-confirm cancel should revert only scope and keep 17m: auto=%v timeout=%q", a.cfg.work.Watch.AutoPost, a.cfg.work.Timeout)
		}
	})
}

func TestQueuedEditFlushesWhenConcurrentTypingReverts(t *testing.T) {
	f := sampleClient()
	a := newTestApp(f)
	a.drain()
	c := &orderedConfigClient{fakeClient: f, start: make(chan store.Config, 4), release: make(chan struct{})}
	a.client = c
	a.changeSetting(func() { a.cfg.work.Timeout = "12m" })
	<-c.start

	// Queue a second committed edit while first write is in flight.
	a.changeSetting(func() { a.cfg.work.Timeout = "16m" })
	// Begin typing a third uncommitted edit.
	typingBefore := a.currentEdit()
	a.cfg.typing = typingBefore
	a.cfg.work.Timeout = "18"

	// First write finishes while user is still typing; queued 16m must be preserved, not dropped.
	close(c.release)
	settle(t, a, func() bool { return !a.isBusy("config.save") })
	if len(c.start) != 0 || a.cfg.queued == nil {
		t.Fatalf("expected queued 16m to wait for typing to end: starts=%d queued=%v", len(c.start), a.cfg.queued)
	}

	// User reverts typing back to 16m and blurs.
	a.cfg.work.Timeout = "16m"
	a.cfg.typing = nil
	a.flushConfigEdits()
	settle(t, a, func() bool { return !a.isBusy("config.save") })
	if a.cfg.dirty() || a.cfg.base.Timeout != "16m" || len(c.start) != 1 {
		t.Fatalf("reverted typing failed to flush queued 16m: base=%q dirty=%v starts=%d", a.cfg.base.Timeout, a.cfg.dirty(), len(c.start))
	}
}

func TestDisablePostingFlushesQueuedNonPostingEdit(t *testing.T) {
	f := sampleClient()
	f.config.Config.Watch.AutoPost = true
	a := newTestApp(f)
	a.drain()
	c := &orderedConfigClient{fakeClient: f, start: make(chan store.Config, 4), release: make(chan struct{})}
	a.client = c

	a.disablePosting()
	first := <-c.start
	if first.Watch.AutoPost {
		t.Fatal("disablePosting should disable auto-post")
	}
	// While stop is in flight, commit an unrelated inline edit.
	a.changeSetting(func() { a.cfg.work.InlineMinSeverity = "critical" })
	close(c.release)
	settle(t, a, func() bool { return !a.isBusy("config.save") })
	if a.cfg.dirty() || a.cfg.base.Watch.AutoPost || a.cfg.base.InlineMinSeverity != "critical" {
		t.Fatalf("queued edit lost or restored auto-post: base=%+v dirty=%v", a.cfg.base, a.cfg.dirty())
	}
}

func TestUndoDuringSavePreservedAcrossExternalRevision(t *testing.T) {
	f := sampleClient()
	a := newTestApp(f)
	a.drain()
	c := &orderedConfigClient{fakeClient: f, start: make(chan store.Config, 4), release: make(chan struct{})}
	a.client = c

	// Commit 12m, then undo back to "" while write is in flight.
	a.changeSetting(func() { a.cfg.work.Timeout = "12m" })
	<-c.start
	a.changeSetting(func() { a.cfg.work.Timeout = "" })

	// External client saves r3 keeping 12m + Debug=true before our r2 receipt returns.
	ext := f.config
	ext.Revision = "r3"
	ext.Config.Timeout = "12m"
	ext.Config.Logs.Debug = true
	snap := *a.snap
	snap.Config = ext
	snap.FetchedAt = time.Now().Add(time.Second)
	a.cfg.sync(&snap)

	close(c.release)
	settle(t, a, func() bool { return !a.isBusy("config.save") })
	// Subsequent poll with r3 after receipt completed must NOT silently overwrite user's undo "".
	snap.FetchedAt = time.Now().Add(2 * time.Second)
	a.cfg.sync(&snap)
	if a.cfg.work.Timeout != "" || a.cfg.remoteRev != "r3" || !a.cfg.dirty() {
		t.Fatalf("external revision overwrote pending undo: timeout=%q remoteRev=%q dirty=%v", a.cfg.work.Timeout, a.cfg.remoteRev, a.cfg.dirty())
	}
}

func TestFormDialogSurvivesUnrelatedInFlightInlineSave(t *testing.T) {
	f := sampleClient()
	a, tt := newWindow(t, f)
	c := &orderedConfigClient{fakeClient: f, start: make(chan store.Config, 4), release: make(chan struct{})}
	a.client = c

	a.changeSetting(func() { a.cfg.work.Timeout = "12m" })
	<-c.start
	// Open Add Provider dialog while unrelated Timeout save is in flight.
	a.editProvider(-1)
	a.models.provider.draft.Name = "demo"
	a.models.provider.draft.BaseURL = "https://demo.invalid/v1"
	tt.Frame()

	close(c.release)
	waitForApplied(t, a, tt)
	if !a.models.provider.edit || a.models.provider.draft.Name != "demo" || a.models.provider.rev != a.cfg.revision {
		t.Fatalf("unrelated inline save closed provider dialog: edit=%v name=%q rev=%q cfgRev=%q",
			a.models.provider.edit, a.models.provider.draft.Name, a.models.provider.rev, a.cfg.revision)
	}
	// Scope-affecting inline save must NOT advance rule preview revision.
	a.repos.rule.showPreview = true
	a.repos.rule.rev = a.cfg.revision
	prevBase := a.cfg.base
	nextCfg := cloneConfig(prevBase)
	nextCfg.Watch.IncludeForks = !prevBase.Watch.IncludeForks
	prevRev := a.cfg.revision
	a.cfg.revision = prevRev + "+1"
	a.advanceUnchangedFormRevisions(prevRev, prevBase, nextCfg)
	if a.repos.rule.rev == a.cfg.revision {
		t.Fatal("scope-affecting inline save should not advance rule preview revision")
	}
}

type staleEpochClient struct {
	*fakeClient
	start   chan store.Config
	release chan struct{}
}

func (f *staleEpochClient) SaveConfig(ctx context.Context, c store.Config, rev string) (api.ConfigSnapshot, error) {
	f.start <- cloneConfig(c)
	if c.Timeout == "12m" {
		<-f.release
		return api.ConfigSnapshot{}, errors.New("old connection closed")
	}
	return f.fakeClient.SaveConfig(ctx, c, rev)
}

func TestOldEpochSaveFailureDoesNotDropNewEpochQueuedEdit(t *testing.T) {
	f := sampleClient()
	a := newTestApp(f)
	a.drain()
	c := &staleEpochClient{fakeClient: f, start: make(chan store.Config, 4), release: make(chan struct{})}
	a.client = c

	a.changeSetting(func() { a.cfg.work.Timeout = "12m" })
	<-c.start

	// Simulate reconnect into a new account epoch while old save still holds config.save busy.
	a.mu.Lock()
	a.snap.accountEpoch++
	if a.last != nil {
		a.last.accountEpoch = a.snap.accountEpoch
	}
	a.mu.Unlock()
	a.resetAccountUI("reviewer")
	a.cfg.discard()
	a.changeSetting(func() { a.cfg.work.Logs.Debug = true })
	if a.cfg.queued == nil {
		t.Fatal("expected new-epoch edit to queue while old save is busy")
	}

	// Old save fails; new-epoch queued edit must flush once busy clears.
	close(c.release)
	settle(t, a, func() bool { return !a.isBusy("config.save") })
	if a.cfg.dirty() || !a.cfg.base.Logs.Debug {
		t.Fatalf("old epoch completion dropped new epoch edit: dirty=%v debug=%v err=%q", a.cfg.dirty(), a.cfg.base.Logs.Debug, a.cfg.saveErr)
	}
}

func TestOldEpochSaveSuccessDoesNotDropNewEpochQueuedEdit(t *testing.T) {
	f := sampleClient()
	a := newTestApp(f)
	a.drain()
	c := &orderedConfigClient{fakeClient: f, start: make(chan store.Config, 4), release: make(chan struct{})}
	a.client = c

	a.changeSetting(func() { a.cfg.work.Timeout = "12m" })
	<-c.start

	// Reconnect into a new account epoch while old save is still in flight.
	a.mu.Lock()
	a.snap.accountEpoch++
	if a.last != nil {
		a.last.accountEpoch = a.snap.accountEpoch
	}
	a.mu.Unlock()
	a.resetAccountUI("reviewer")
	a.cfg.discard()
	a.changeSetting(func() { a.cfg.work.Logs.Debug = true })
	if a.cfg.queued == nil {
		t.Fatal("expected new-epoch edit to queue while old save is busy")
	}

	// Old save succeeds (storing pendingSave); queued new-epoch edit must stay preserved.
	close(c.release)
	settle(t, a, func() bool { return !a.isBusy("config.save") })
	if a.cfg.pendingSave == nil || a.cfg.queued == nil {
		t.Fatalf("expected pendingSave and preserved queued edit, got pendingSave=%v queued=%v", a.cfg.pendingSave, a.cfg.queued)
	}
	// Next poll reconciles pendingSave and flushes the queued new-epoch edit.
	if _, err := a.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	a.drain()
	settle(t, a, func() bool { return !a.isBusy("config.save") })
	if a.cfg.dirty() || !a.cfg.base.Logs.Debug {
		t.Fatalf("new-epoch edit not flushed after pendingSave reconciled: dirty=%v debug=%v err=%q", a.cfg.dirty(), a.cfg.base.Logs.Debug, a.cfg.saveErr)
	}
}

func TestSettingInputCleanupCommitsOnDestroy(t *testing.T) {
	f := sampleClient()
	a, tt := newWindow(t, f)
	a.navigate(PageSettings)
	label := a.T("field.timeout")
	a.settings.search = label
	syncFrame(a, tt)
	focusSetting(t, tt, label)
	tt.Type("14m")
	tt.Frame()
	if a.cfg.typing == nil {
		t.Fatal("expected typing edit to be active")
	}
	// Destroy the input's dynamic scope by clearing the search to a non-matching term
	// while the input is still focused (no blur event sent by mygo/ui on unmount).
	a.settings.search = "no-such-setting-xyz"
	a.bump()
	tt.Frame()
	waitForApplied(t, a, tt)
	if a.cfg.typing != nil || a.cfg.dirty() || a.cfg.base.Timeout != "14m" {
		t.Fatalf("destroying focused input did not commit edit: typing=%v dirty=%v base=%q", a.cfg.typing, a.cfg.dirty(), a.cfg.base.Timeout)
	}
}
