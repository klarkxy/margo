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

// configDraft keeps in-progress input separate from the last accepted state.
type configDraft struct {
	typing, queued *configEdit
	inlineEdit     *configEdit
	previewRevert  *store.Config
	manualDraft    bool // work contains edits that require explicit Save (assistant/trial/dialog/prior-account)
	pendingRevert  bool // work reverted an in-flight write before an external revision arrived
	writing        bool
	loaded         bool
	base           store.Config // as last read or saved
	work           store.Config // edited copy
	revision       string
	remoteRev      string // a newer revision seen while edits were pending
	saveErr        string
	savedAt        time.Time
	confirm        *saveProposal
	pendingSave    *configReceipt
	keyCleanup     keyCleanupNotice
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
		if !s.FetchedAt.After(receipt.completed) {
			return
		}
		if !receipt.stop && !reflect.DeepEqual(cloneConfig(d.work), receipt.proposed) && !reflect.DeepEqual(cloneConfig(d.work), cloneConfig(s.Config.Config)) {
			d.pendingRevert = true
			d.manualDraft = true
		}
		d.pendingSave = nil
	}
	if !d.loaded || (!d.writing && !d.dirty() && rev != d.revision) {
		d.base = cloneConfig(s.Config.Config)
		d.work = cloneConfig(s.Config.Config)
		d.revision = rev
		d.remoteRev = ""
		d.saveErr = ""
		d.inlineEdit = nil
		d.previewRevert = nil
		d.manualDraft = false
		d.pendingRevert = false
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
	return d.loaded && (d.pendingRevert || !reflect.DeepEqual(d.base, d.work))
}

func (d *configDraft) discard() {
	d.typing, d.queued, d.inlineEdit = nil, nil, nil
	d.previewRevert = nil
	d.manualDraft, d.pendingRevert = false, false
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

// Leave explicit draft controls available for proposals and multi-field forms.
func (a *App) saveBar() {
	a.keyCleanupBar()
	ui.Show(func() bool {
		a.watch()
		return a.cfg.dirty() && a.cfg.typing == nil && !a.cfg.writing && !a.isBusy("config.preview") && a.cfg.confirm == nil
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
			primaryButton(func() string {
				a.watch()
				if d.saveErr != "" {
					return a.T("common.retry")
				}
				return a.T("common.save")
			}, func() {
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
		plainIcon(a.T("common.reset"), "rotate-ccw", func() { a.changeSetting(clear) }).Tooltip(a.T("common.reset"))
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
		input := ui.TextInput(sig).Placeholder(placeholder)
		input.Key(key).Label(label).Style(grow1, s.MaxWidth(360))
		a.settingInput(input, func() {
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
		input := ui.TextInput(sig).Placeholder(placeholder)
		input.Key(key).Label(label).Style(s.Width(140))
		a.settingInput(input, func() {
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
			a.changeSetting(func() {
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
			})
		})
	})
}

func init() {
	register(map[string]msg{
		"cfg.unsaved":       {"有未保存的更改", "You have unsaved changes", "未保存の変更があります"},
		"cfg.remoteChanged": {"设置已在别处更改。保留了本地输入，放弃后可载入最新设置。", "Settings changed elsewhere. Discard local edits to load the latest settings.", "別の場所で設定が変更されました。手元の編集を破棄すると最新の設定を読み込みます。"},
		"cfg.conflict":      {"设置版本有变化，未覆盖其他更改。请重新载入。", "Settings changed elsewhere. Reload to see the latest version.", "設定が変更されたため上書きしていません。再読み込みしてください。"},
		"cfg.notApplied":    {"设置暂未生效。已保留输入，可在服务就绪后重试。", "Settings have not been applied. Retry when the service is ready.", "入力を保持しています。サービスの準備が整ったら再試行してください。"},
	})
}
