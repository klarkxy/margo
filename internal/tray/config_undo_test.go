package tray

import (
	"testing"

	"github.com/egoist/mygo/ui"
)

func TestSettingsCommitVisibleHistory(t *testing.T) {
	for _, mode := range []string{"undo", "redo", "after enter", "immediate blur", "refresh"} {
		t.Run(mode, func(t *testing.T) {
			f := sampleClient()
			a, tt := newWindow(t, f)
			a.navigate(PageSettings)
			label := a.T("field.timeout")
			a.settings.search = label
			syncFrame(a, tt)
			focusSetting(t, tt, label)
			if mode == "refresh" {
				a.cfg.base.Timeout, a.cfg.work.Timeout = "15m", "15m"
				syncFrame(a, tt)
				if tt.TextInputState().Text != "15m" {
					t.Fatal("updated field not visible")
				}
			} else {
				tt.Type("12m")
				tt.Frame()
				if mode == "after enter" {
					tt.Key(0, ui.KeyEnter)
					waitForApplied(t, a, tt)
					if a.cfg.base.Timeout != "12m" {
						t.Fatal("initial edit was not applied")
					}
				}
				tt.Key(ui.Cmd, ui.KeyZ)
				if mode == "immediate blur" {
					tt.Key(0, ui.KeyTab)
					tt.Frame()
					waitForApplied(t, a, tt)
					if f.called("save config") || a.cfg.dirty() || a.cfg.typing != nil {
						t.Fatal("immediate focus change applied a reverted input")
					}
					return
				}
				tt.Frame()
				if tt.TextInputState().Text != "" {
					t.Fatal("undo did not clear the text")
				}
				if mode == "redo" {
					tt.Key(ui.Cmd|ui.Shift, ui.KeyZ)
					tt.Frame()
					if tt.TextInputState().Text != "12m" {
						t.Fatal("redo did not restore the text")
					}
				}
			}
			shown := tt.TextInputState().Text
			tt.Key(0, ui.KeyTab)
			tt.Frame()
			waitForApplied(t, a, tt)
			if a.cfg.dirty() || a.cfg.base.Timeout != shown || a.cfg.typing != nil {
				t.Fatalf("shown %q, applied %q, work %q", shown, a.cfg.base.Timeout, a.cfg.work.Timeout)
			}
			if (mode == "undo" || mode == "refresh") && f.called("save config") {
				t.Fatal("sent a reverted or externally refreshed value")
			}
		})
	}
}
