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
