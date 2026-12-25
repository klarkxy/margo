package tray

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strconv"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/store"
)

// configDraft is the one editing model for service configuration: every page
// edits work, and a single bar at the bottom of the window saves or discards
// all pending edits together.
type configDraft struct {
	loaded    bool
	base      store.Config // as last read or saved
	work      store.Config // edited copy
	revision  string
	remoteRev string // a newer revision seen while edits were pending
	saveErr   string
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
	if !s.ConfigLoaded {
		return
	}
	rev := s.Config.Revision
	if !d.loaded || (!d.dirty() && rev != d.revision) {
		d.base = cloneConfig(s.Config.Config)
		d.work = cloneConfig(s.Config.Config)
		d.revision = rev
		d.remoteRev = ""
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
	d.work = cloneConfig(d.base)
	d.saveErr = ""
}

// saveConfig saves the draft. UI thread.
func (a *App) saveConfig() {
	d := &a.cfg
	if !d.dirty() {
		return
	}
	work, rev := cloneConfig(d.work), d.revision
	var saved api.ConfigSnapshot
	a.do("config.save", func(ctx context.Context) error {
		var err error
		saved, err = a.client.SaveConfig(ctx, work, rev)
		return err
	}, func(err error) {
		if err != nil {
			d.saveErr = a.configErrorText(err)
			return
		}
		d.saveErr = ""
		d.base = cloneConfig(saved.Config)
		d.work = cloneConfig(saved.Config)
		d.revision = saved.Revision
		d.remoteRev = ""
		a.toast(a.T("common.saved"))
		a.requestReload(func(r *reloadFlags) { r.config, r.inventory, r.metrics = true, true, true })
	})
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
func (a *App) saveBar(c *ui.Context) {
	d := &a.cfg
	if !d.dirty() {
		return
	}
	p := pal(c)
	ui.Row(c).FillWidth().Gap(sp2).Padding(sp2, sp5).AlignItems(ui.Center).
		Background(p.Surface).BorderWidth(1, 0, 0, 0).BorderColor(p.Border).Children(func() {
		text, color := a.T("cfg.unsaved"), p.Text
		switch {
		case d.saveErr != "":
			text, color = d.saveErr, p.Danger
		case d.remoteRev != "":
			text, color = a.T("cfg.remoteChanged"), p.Warning
		}
		ui.Text(c, text).FontSize(fsBody).TextColor(color).Grow(1).MaxLines(2)
		if ui.Button(c, a.T("common.discard")).Disabled(a.isBusy("config.save")).Clicked() {
			d.discard()
		}
		if ui.PrimaryButton(c, a.T("common.save")).Disabled(a.isBusy("config.save")).Clicked() {
			a.saveConfig()
		}
	})
}

// Fields whose empty value means "inherit" -----------------------------------

// fieldRow is a setting: a label with an optional help mark, then the control.
func fieldRow(c *ui.Context, label, help string, control func()) {
	p := pal(c)
	ui.Row(c).FillWidth().Gap(sp4).Padding(sp2, 0).AlignItems(ui.Center).Children(func() {
		ui.Row(c).Width(200).Shrink(0).Gap(sp1).AlignItems(ui.Center).Children(func() {
			ui.Text(c, label).FontSize(fsBody).TextColor(p.Text)
			if help != "" {
				infoTip(c, help)
			}
		})
		ui.Row(c).Grow(1).Gap(sp2).AlignItems(ui.Center).Children(control)
	})
}

// resetMark is a small button that clears an override.
func resetMark(c *ui.Context, a *App, show bool, clear func()) {
	if !show {
		return
	}
	if ui.Button(c, "↺").Tooltip(a.T("common.reset")).Label(a.T("common.reset")).Clicked() {
		clear()
	}
}

// optText edits a string whose empty value inherits `inherited`.
func optText(c *ui.Context, a *App, key, label, help string, value *string, inherited string) {
	fieldRow(c, label, help, func() {
		in := ui.TextInput(c.Key(key), value).Grow(1).MaxWidth(360)
		if inherited != "" {
			in.Placeholder(a.Tf("common.defaultV", inherited))
		} else {
			in.Placeholder(a.T("common.default"))
		}
		resetMark(c, a, *value != "", func() { *value = "" })
	})
}

// optInt edits a positive integer whose zero value inherits `inherited`.
func optInt(c *ui.Context, a *App, key, label, help, unit string, value *int, inherited string) {
	fieldRow(c, label, help, func() {
		text := ""
		if *value > 0 {
			text = strconv.Itoa(*value)
		}
		in := ui.TextInput(c.Key(key), &text).Width(140)
		if inherited != "" {
			in.Placeholder(a.Tf("common.defaultV", inherited))
		} else {
			in.Placeholder(a.T("common.default"))
		}
		if in.Changed() {
			n, err := strconv.Atoi(strings.TrimSpace(text))
			if strings.TrimSpace(text) == "" {
				*value = 0
			} else if err == nil && n >= 0 {
				*value = n
			}
		}
		if unit != "" {
			muted(c, unit)
		}
		resetMark(c, a, *value > 0, func() { *value = 0 })
	})
}

// choice is one option of an enumerated setting.
type choice struct {
	value string
	label string
}

// optChoice picks one of a few values; the first segment inherits.
func optChoice(c *ui.Context, a *App, label, help string, value *string, options []choice, inherited string) {
	fieldRow(c, label, help, func() {
		labels := make([]string, 0, len(options)+1)
		def := a.T("common.default")
		if inherited != "" {
			def = a.Tf("common.defaultV", inherited)
		}
		labels = append(labels, def)
		idx := 0
		for i, o := range options {
			labels = append(labels, o.label)
			if strings.EqualFold(o.value, *value) && *value != "" {
				idx = i + 1
			}
		}
		if ui.Segmented(c, &idx, labels...).Label(label).Changed() {
			if idx == 0 {
				*value = ""
			} else {
				*value = options[idx-1].value
			}
		}
	})
}

// optBool picks inherit, on or off for an optional boolean.
func optBool(c *ui.Context, a *App, label, help string, value **bool, inherited bool) {
	fieldRow(c, label, help, func() {
		inh := a.T("common.off")
		if inherited {
			inh = a.T("common.on")
		}
		idx := 0
		if *value != nil {
			if **value {
				idx = 1
			} else {
				idx = 2
			}
		}
		if ui.Segmented(c, &idx, a.Tf("common.defaultV", inh), a.T("common.on"), a.T("common.off")).Label(label).Changed() {
			switch idx {
			case 0:
				*value = nil
			case 1:
				v := true
				*value = &v
			default:
				v := false
				*value = &v
			}
		}
	})
}

func init() {
	register(map[string]msg{
		"cfg.unsaved":       {"有未保存的更改", "You have unsaved changes", "未保存の変更があります"},
		"cfg.remoteChanged": {"配置已在别处修改，保存前请先放弃本地更改并重新编辑", "The configuration changed elsewhere; discard and edit again before saving", "設定が別の場所で変更されました。破棄してから編集し直してください"},
		"cfg.conflict":      {"配置已在别处修改，请放弃更改后重试", "The configuration changed elsewhere; discard your changes and try again", "設定が別の場所で変更されました。変更を破棄して再試行してください"},
	})
}
