package tray

import (
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"time"

	cuiChoice "github.com/ELY-Open-Source/CrychicUI/choice"
	"github.com/ELY-Open-Source/CrychicUI/kit"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/store"
)

// configDraft is the one editing model for service configuration: every page
// edits work, and a single bar at the bottom of the window saves or discards
// all pending edits together.
type configDraft struct {
	loaded      bool
	base        store.Config // as last read or saved
	work        store.Config // edited copy
	revision    string
	remoteRev   string // a newer revision seen while edits were pending
	saveErr     string
	savedAt     time.Time
	confirm     *saveProposal
	pendingSave *configReceipt
	keyCleanup  keyCleanupNotice
}

func cloneConfig(cfg store.Config) store.Config {
	data, err := json.Marshal(cfg)
	if err != nil {
		return cfg
	}
	var out store.Config
	if err := json.Unmarshal(data, &out); err != nil {
		return cfg
	}
	return out
}

// sync takes a new snapshot. Pending edits are never overwritten; a newer
// server revision is remembered so saving reports the conflict.
func (d *configDraft) sync(s *Snapshot) {
	if !s.ConfigLoaded || s.ConfigErr != nil || !d.savedAt.IsZero() && s.FetchedAt.Before(d.savedAt) {
		return
	}
	rev := s.Config.Revision
	if receipt := d.pendingSave; receipt != nil {
		// An old service response cannot replace the active account's
		// configuration. Only a matching current read proves this write.
		if rev != "" && rev == receipt.revision {
			d.acceptSave(s.Config, receipt)
			return
		}
		if s.FetchedAt.Before(receipt.completed) {
			return
		}
		d.pendingSave = nil
	}
	if !d.loaded || (!d.dirty() && rev != d.revision) {
		d.base = cloneConfig(s.Config.Config)
		d.work = cloneConfig(s.Config.Config)
		d.revision = rev
		d.remoteRev = ""
		d.saveErr = ""
		d.loaded = true
		return
	}
	if rev != d.revision {
		d.remoteRev = rev
	} else {
		d.remoteRev = ""
	}
}

func (d *configDraft) dirty() bool {
	return d.loaded && !reflect.DeepEqual(d.base, d.work)
}

func (d *configDraft) discard() {
	d.pendingSave = nil
	d.work = cloneConfig(d.base)
	d.confirm = nil
	d.saveErr = ""
}

func (a *App) configErrorText(err error) string {
	var apiErr *api.Error
	if errors.As(err, &apiErr) {
		if apiErr.Status == http.StatusConflict || apiErr.Code == "revision_conflict" {
			return a.T("cfg.conflict")
		}
		if len(apiErr.Issues) > 0 {
			parts := make([]string, 0, len(apiErr.Issues))
			for _, is := range apiErr.Issues {
				parts = append(parts, strings.TrimSpace(is.Field+": "+is.Message))
			}
			return strings.Join(parts, "; ")
		}
	}
	return firstLine(errText(err))
}

// saveBar shows pending configuration edits at the bottom of the window.
func (a *App) saveBar() {
	a.keyCleanupBar()
	ui.Show(func() bool {
		a.watch()
		return a.cfg.dirty()
	}, func() {
		d := &a.cfg
		bar := ui.Row().Style(fillW, s.Gap(sp2), s.Padding(sp2, sp5), s.Align(s.Center),
			s.Background(s.Palette.Surface), s.BorderWidth(1, 0, 0, 0), s.BorderColor(s.Palette.Border))
		kit.Arrive(bar, kit.From{Y: 16, Fade: 1}, 0).Children(func() {
			ui.Text(func() string {
				a.watch()
				switch {
				case d.saveErr != "":
					return d.saveErr
				case d.remoteRev != "":
					return a.T("cfg.remoteChanged")
				default:
					return a.Tf("cfg.changes", d.changes())
				}
			}).Style(s.FontSize(fsBody), grow1, s.MaxLines(2), s.TextColor(func() s.Color {
				a.watch()
				switch {
				case d.saveErr != "":
					return colDangerInk
				case d.remoteRev != "":
					return s.Palette.Warning
				default:
					return s.Palette.Text
				}
			}))
			ui.Show(func() bool { a.watch(); return a.snap.Status.RulePreviews }, func() {
				ghostButton(a.T("trial.bar"), a.inspectDraft).Disabled(func() bool { a.watch(); return !a.configReady() })
			})
			actionButton(a.T("common.discard"), func() {
				d.discard()
				d.sync(a.snap)
				a.resetEditors()
				a.bump()
			}).Disabled(func() bool {
				a.watch()
				return a.isBusy("config.save")
			})
			primaryButton(a.T("common.save"), func() {
				a.saveConfig()
			}).Disabled(func() bool {
				a.watch()
				return !a.configReady() || a.isBusy("config.preview")
			})
		})
	})
	a.confirmConfig()
}

// Fields whose empty value means "inherit" -----------------------------------

// fieldRow is a setting: a label with an optional help mark, then the control.
func fieldRow(label, help string, control func()) {
	size := ui.Current().Size()
	ui.Row().Style(fillW, s.Gap(sp4), s.Padding(sp2, 0), s.Align(s.Center)).Children(func() {
		ui.Row().Style(
			s.Width(func() s.Length { return s.Px(min(182, size.Get().Width*0.18)) }),
			s.NoShrink(true), s.Gap(sp1), s.Align(s.Center),
		).Children(func() {
			ui.Text(label).Style(s.FontSize(fsBody), s.TextColor(s.Palette.Text))
			if help != "" {
				infoTip(help)
			}
		})
		ui.Row().Style(grow1, s.Gap(sp2), s.Align(s.Center)).Children(control)
	})
}

// resetMark is a small CrychicUI icon button that clears an override.
func resetMark(a *App, show func() bool, clear func()) {
	ui.Show(show, func() {
		plainIcon(a.T("common.reset"), "rotate-ccw", clear).Tooltip(a.T("common.reset"))
	})
}

// optText edits a string whose empty value inherits inherited.
func optText(a *App, key, label, help string, value *string, inherited string) {
	placeholder := a.T("common.default")
	if inherited != "" {
		placeholder = a.Tf("common.defaultV", inherited)
	}
	sig := bindSignal(a, value)
	fieldRow(label, help, func() {
		ui.TextInput(sig).Placeholder(placeholder).Key(key).Label(label).
			Style(grow1, s.MaxWidth(360)).OnChange(func() {
			*value = sig.Peek()
			a.bump()
		})
		resetMark(a, func() bool { a.watch(); return *value != "" }, func() {
			*value = ""
			a.bump()
		})
	})
}

// optInt edits a positive integer whose zero value inherits inherited.
func optInt(a *App, key, label, help, unit string, value *int, inherited string) {
	placeholder := a.T("common.default")
	if inherited != "" {
		placeholder = a.Tf("common.defaultV", inherited)
	}
	format := func() string {
		if *value > 0 {
			return strconv.Itoa(*value)
		}
		return ""
	}
	sig := bindValue(a, format)
	fieldRow(label, help, func() {
		ui.TextInput(sig).Placeholder(placeholder).Key(key).Label(label).
			Style(s.Width(140)).OnChange(func() {
			text := strings.TrimSpace(sig.Peek())
			if text == "" {
				*value = 0
				a.bump()
			} else if n, err := strconv.Atoi(text); err == nil && n >= 0 {
				*value = n
				a.bump()
			} else {
				// Reject invalid input immediately, even when the draft did
				// not change and its binding would otherwise stay silent.
				sig.Set(format())
			}
		})
		if unit != "" {
			muted(unit)
		}
		resetMark(a, func() bool { a.watch(); return *value > 0 }, func() {
			*value = 0
			a.bump()
		})
	})
}

// choice is one option of an enumerated setting.
type choice struct {
	value string
	label string
}

// optChoice picks one of a few values; the first option inherits.
func optChoice(a *App, label, help string, value *string, options []choice, inherited string) {
	fieldRow(label, help, func() {
		def := a.T("common.default")
		for _, o := range options {
			if o.value == inherited {
				inherited = o.label
				break
			}
		}
		if inherited != "" {
			def = a.Tf("common.defaultV", inherited)
		}
		selectChoice(a, label, value, append([]choice{{"", def}}, options...))
	})
}

// optBool picks inherit, on or off for an optional boolean via CrychicUI Segments.
func optBool(a *App, label, help string, value **bool, inherited bool) {
	inh := a.T("common.off")
	if inherited {
		inh = a.T("common.on")
	}
	labels := []string{a.Tf("common.defaultV", inh), a.T("common.on"), a.T("common.off")}
	current := func() string {
		if *value == nil {
			return labels[0]
		}
		if **value {
			return labels[1]
		}
		return labels[2]
	}
	segSig := bindValue(a, current)
	fieldRow(label, help, func() {
		cuiChoice.Segments(label, labels, segSig).OnChange(func() {
			switch segSig.Peek() {
			case labels[0]:
				*value = nil
			case labels[1]:
				v := true
				*value = &v
			default:
				v := false
				*value = &v
			}
			a.bump()
		})
	})
}

func init() {
	register(map[string]msg{
		"cfg.unsaved":       {"有未保存的更改", "You have unsaved changes", "未保存の変更があります"},
		"cfg.remoteChanged": {"配置已在别处修改，保存前请先放弃本地更改并重新编辑", "The configuration changed elsewhere; discard and edit again before saving", "設定が別の場所で変更されました。破棄してから編集し直してください"},
		"cfg.conflict":      {"配置已在别处修改，请放弃更改后重试", "The configuration changed elsewhere; discard your changes and try again", "設定が別の場所で変更されました。変更を破棄して再試行してください"},
	})
}
