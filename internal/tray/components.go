package tray

import (
	"fmt"
	"strings"
	"time"

	"github.com/ELY-Open-Source/CrychicUI/button"
	"github.com/ELY-Open-Source/CrychicUI/data"
	"github.com/ELY-Open-Source/CrychicUI/display"
	"github.com/ELY-Open-Source/CrychicUI/feedback"
	"github.com/ELY-Open-Source/CrychicUI/icon"
	"github.com/ELY-Open-Source/CrychicUI/kit"
	"github.com/ELY-Open-Source/CrychicUI/layout"
	"github.com/ELY-Open-Source/CrychicUI/overlay"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

// Shared building blocks built on CrychicUI and MyGo 1.0 primitives.

var (
	fillStyle = s.Of(s.Width(s.Fill), s.Height(s.Fill))
	fillW     = s.Width(s.Fill)
	fillH     = s.Height(s.Fill)
	grow1     = s.Of(s.Grow(1), s.MinWidth(0))
	growV     = s.Of(s.Grow(1), s.MinHeight(0))
)

// sortedTable holds sort and selection state shared by usage and repo tables.
// Its zero value is ready to use (account_identity resets it with sortedTable{}).
type sortedTable struct {
	order    ui.SortOrder
	selected string
}

// sortedDataTable renders a CrychicUI data.DataTable synced to t.order.
// When onPick is non-nil, clicking a row calls onPick with the row's key and
// clears selection so it behaves as a drill-down action.
func sortedDataTable[T any, K comparable, V ui.ListValue[T]](a *App, label string, items V, key func(T) K, cols []ui.TableColumn, cell func(item T, col int), t *sortedTable, height float32, onPick func(K)) ui.Element {
	sortSig := bindSort(a, &t.order)
	opts := data.DataTableOptions[K]{
		Empty:  a.T("common.empty"),
		Height: height,
		Sort:   sortSig,
	}
	var rows *ui.Set[K]
	if onPick != nil {
		rows = ui.NewSet[K]()
		opts.Rows = rows
	}
	el := data.DataTable(label, items, key, cols, cell, opts).Style(fillW, s.BorderWidth(0), s.Radius(0))
	el.OnChange(func() {
		changed := false
		if next := sortSig.Peek(); next != t.order {
			t.order = next
			changed = true
		}
		if onPick != nil && rows.PeekLen() > 0 {
			keys := rows.PeekKeys()
			rows.Clear()
			if len(keys) > 0 {
				onPick(keys[0])
				changed = true
			}
		}
		if changed {
			a.bump()
		}
	})
	return el
}

func readBool[B ui.BoolValue](v B) func() bool {
	switch x := any(v).(type) {
	case bool:
		return func() bool { return x }
	case func() bool:
		return x
	case ui.Reader[bool]:
		return x.Get
	default:
		return func() bool { return false }
	}
}

// pageHeader is the title row of a page, with actions at its right.
func pageHeader[V ui.StringValue](title V, actions func()) ui.Element {
	return layout.PageHeader(title, layout.PageHeaderOptions{Actions: actions}).
		Style(s.Padding(sp4, sp5, sp3, sp5))
}

// selectionPanel themes a list container so selected rows use Margo's soft
// accent surface and normal ink.
func selectionPanel() ui.Element {
	c := ui.Current()
	return ui.Themed(func() *ui.Theme {
		t := *c.Theme()
		p := &lightPalette
		if t.Dark {
			p = &darkPalette
		}
		t.Accent, t.InactiveAccent, t.AccentText = p.AccentSoft, p.AccentSoft, p.Text
		return &t
	}).Style(fillW, growV, s.Background(s.Transparent))
}

// listRow renders one row in a master list, with an accent bar when selected.
func listRow[B ui.BoolValue](selected B, height float32) ui.Element {
	isSelected := readBool(selected)
	return ui.Column().Style(
		fillW, s.Height(height), s.Gap(sp1), s.Justify(s.Center),
		s.Dynamic(func() s.Attr {
			if isSelected() {
				return s.Of(s.BorderWidth(0, 0, 0, 3), s.BorderColor(colAccentInk), s.Padding(sp2, sp3, sp2, sp3-3))
			}
			return s.Padding(sp2, sp3)
		}),
	)
}

// sectionTitle heads a group of content inside a page.
func sectionTitle[V ui.StringValue](title V, extra func()) ui.Element {
	return ui.Row().Style(fillW, s.Gap(sp2), s.Align(s.Center), s.Margin(sp4, 0, sp1, 0)).Children(func() {
		ui.Text(title).Style(s.FontSize(fsSection), s.FontWeight(s.Semibold), s.TextColor(s.Palette.Text))
		if extra != nil {
			extra()
		}
	})
}

// Status labels are plain text. Only the selected row has a background.
func chip[V ui.StringValue](text V, t tone) ui.Element {
	fg, _ := toneColors(t)
	return ui.Text(text).Style(s.FontSize(fsSmall), s.FontWeight(s.Semibold), s.SingleLine(true), s.NoShrink(true), s.TextColor(fg))
}

func chipDyn(text func() string, t func() tone) ui.Element {
	return ui.Text(text).Style(s.FontSize(fsSmall), s.FontWeight(s.Semibold), s.SingleLine(true), s.NoShrink(true), s.TextColor(func() s.Color {
		fg, _ := toneColors(t())
		return fg
	}))
}

// badge is a filled CrychicUI display.Badge mapped from margo's tone.
func badge[V ui.StringValue](text V, t tone) ui.Element {
	return display.Badge(text, display.BadgeOptions{Variant: toneBadge(t)})
}

// dot is a small colored circle.
func dot(t tone) ui.Element {
	fg, _ := toneColors(t)
	return ui.Box().Style(s.Width(8), s.Height(8), s.Radius(4), s.Background(fg), s.NoShrink(true))
}

// dotDyn is a small colored circle whose tone follows a getter.
func dotDyn(t func() tone) ui.Element {
	return ui.Box().Style(s.Width(8), s.Height(8), s.Radius(4), s.NoShrink(true),
		s.Background(func() s.Color {
			fg, _ := toneColors(t())
			return fg
		}))
}

// muted is secondary text.
func muted[V ui.StringValue](text V) ui.Element {
	return kit.Muted(text).Style(s.FontSize(fsSmall))
}

// infoTip is a small help mark whose explanation shows on hover.
func infoTip[V ui.StringValue](text V) ui.Element {
	return ui.Icon(icon.Must("info")).
		Style(s.Width(13), s.Height(13), s.NoShrink(true), s.TextColor(colFaint), s.Cursor(s.CursorHelp)).
		Tooltip(text).Label(text)
}

// emptyState is the placeholder of an empty page or list, built on CrychicUI.
func emptyState(title, body string) ui.Element {
	return emptyStateWith("inbox", title, body, "", nil)
}

// emptyStateWith renders a CrychicUI feedback.EmptyState with a custom Lucide
// glyph and optional primary action button.
func emptyStateWith(glyph, title, body, action string, onAction func()) ui.Element {
	if title == "" {
		title = " "
	}
	return ui.Column().Style(fillW, s.Padding(sp5, sp5), s.Align(s.Center)).Children(func() {
		feedback.EmptyState(glyph, title, body, action, onAction)
	})
}

// kv is one label and selectable value line.
func kv[K, V ui.StringValue](label K, value V) ui.Element {
	return ui.Row().Style(fillW, s.Gap(sp3), s.Align(s.Center)).Children(func() {
		kit.Muted(label).Style(s.FontSize(fsBody), s.Width(140), s.NoShrink(true))
		ui.Text(value).Style(s.FontSize(fsBody), s.TextColor(s.Palette.Text), grow1).Selectable()
	})
}

func toneIconName(t tone) string {
	switch t {
	case toneSuccess:
		return "check-circle"
	case toneWarning:
		return "alert-triangle"
	case toneDanger:
		return "alert-circle"
	default:
		return "info"
	}
}

// banner is a full-width semantic notice strip with an optional CrychicUI action button.
func banner(t tone, text, action string, onAction func()) ui.Element {
	fg, bg := toneColors(t)
	row := ui.Row().Style(fillW, s.Gap(sp3), s.Padding(sp2, sp5), s.Background(bg),
		s.BorderWidth(0, 0, 1, 0), s.BorderColor(fg.Alpha(0.25)), s.Align(s.Center)).
		Role(ui.RoleStatus)
	return kit.Arrive(row, kit.From{Y: -6, Fade: 1}, 0).Children(func() {
		ui.Icon(icon.Must(toneIconName(t))).Style(s.Width(15), s.Height(15), s.NoShrink(true), s.TextColor(fg))
		ui.Text(text).Style(s.FontSize(fsBody), s.TextColor(fg), grow1)
		if action != "" && onAction != nil {
			actionButton(action, onAction)
		}
	})
}

// Align all button variants without a visible outline.
var solidEdge = s.Of(s.BorderWidth(1), s.BorderColor(s.Transparent))

// primaryButton is a CrychicUI solid accent button.
func primaryButton[L ui.StringValue](label L, onClick func()) ui.Element {
	return button.Solid(label, onClick).Style(solidEdge)
}

// Keep actions visible before hover, including on cards and in the sidebar.
func buttonFill(ink s.Color, opacity float32) s.Attr {
	return s.Of(s.Background(ink.Alpha(opacity)),
		s.Hover(s.Background(ink.Alpha(opacity+0.06))),
		s.Pressed(s.Background(ink.Alpha(opacity+0.12))))
}

var (
	neutralButtonFill = buttonFill(s.Palette.Text, 0.10)
	accentButtonFill  = buttonFill(colAccentInk, 0.16)
	dangerButtonFill  = buttonFill(colDangerInk, 0.14)
)

func actionButton[L ui.StringValue](label L, onClick func()) ui.Element {
	return button.Ghost(label, onClick).Style(solidEdge, accentButtonFill, s.TextColor(colAccentInk))
}

func ghostButton[L ui.StringValue](label L, onClick func()) ui.Element {
	return button.Ghost(label, onClick).Style(solidEdge, neutralButtonFill)
}

func dangerButton[L ui.StringValue](label L, onClick func()) ui.Element {
	return button.Ghost(label, onClick).Style(solidEdge, dangerButtonFill, s.TextColor(colDangerInk))
}

// dangerConfirmButton is the filled button that commits a destructive or
// far-reaching action inside a confirmation.
func dangerConfirmButton[L ui.StringValue](label L, onClick func()) ui.Element {
	return button.Destructive(label, onClick).Style(solidEdge)
}

func detailGroup(content func()) ui.Element {
	return ui.Column().Style(fillW, s.Padding(sp2, 0), s.Gap(sp2)).Children(content)
}

// Keep the native focus ring and accessible name even on an icon-only action.
func plainIcon(label, glyph string, run func()) ui.Element {
	return kit.Press(ui.ButtonBase().Label(label).Tooltip(label).Style(s.Width(32), s.Height(32),
		s.Align(s.Center), s.Justify(s.Center), s.Radius(radius), s.TextColor(s.Palette.TextMuted),
		neutralButtonFill, s.Hover(s.TextColor(s.Palette.Text)))).
		OnClick(run).Children(func() { ui.Icon(icon.Must(glyph)).Style(s.Width(16), s.Height(16)) })
}

// confirm mounts a CrychicUI ConfirmDialog or DangerDialog bound to *open.
// onConfirm runs on confirmation; closing or cancelling clears *open and bumps.
func confirm(a *App, open *bool, title, message, action string, danger bool, onConfirm func()) {
	openSig := bindSignal(a, open)
	cancelFn := func() {
		*open = false
		a.bump()
	}
	confirmFn := func(string) {
		*open = false
		if onConfirm != nil {
			onConfirm()
		}
		a.bump()
	}
	if danger {
		overlay.DangerDialog(title, message, openSig, overlay.DangerDialogOptions{
			Cancel:   a.T("common.cancel"),
			Confirm:  action,
			OnAction: confirmFn,
			OnClose:  cancelFn,
		})
		return
	}
	overlay.ConfirmDialog(title, message, openSig, overlay.ConfirmDialogOptions{
		Cancel:   a.T("common.cancel"),
		Confirm:  action,
		OnAction: confirmFn,
		OnClose:  cancelFn,
	})
}

// confirmDynamic mounts a CrychicUI ConfirmDialog or DangerDialog whose title,
// message, action label, and danger flag are computed when *open becomes true.
func confirmDynamic(a *App, open *bool, title, message, action func() string, danger func() bool, onConfirm func()) {
	ui.Show(func() bool {
		a.watch()
		return *open
	}, func() {
		t, m, act, d := title(), message(), action(), danger()
		if t == "" {
			t = a.T("common.confirm")
		}
		if act == "" {
			act = a.T("common.confirm")
		}
		confirm(a, open, t, m, act, d, onConfirm)
	})
}

// scrollPage is the scrolling body of a page with CrychicUI edge fade shadows.
func scrollPage(fn func()) ui.Element {
	return layout.ScrollArea(func() {
		ui.Column().Style(fillW, s.Padding(0, sp5, sp5, sp5), s.Gap(sp2)).Children(fn)
	}).Style(growV, fillW)
}

// Formatting ----------------------------------------------------------------

func (a *App) nowTime() time.Time {
	if a != nil && a.now != nil {
		return a.now()
	}
	return time.Now()
}

// relTime renders a time relative to now, in the window's language.
func (a *App) relTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	now := a.nowTime()
	d := now.Sub(t)
	if d < 0 {
		return a.Tf("time.in", fmtDuration(-d))
	}
	switch {
	case d < time.Minute:
		return a.T("time.justNow")
	case d < time.Hour:
		return a.Tf("time.minutes", int(d/time.Minute))
	}
	ly, lm, ld := t.Local().Date()
	ny, nm, nd := now.Local().Date()
	days := int(time.Date(ny, nm, nd, 0, 0, 0, 0, time.UTC).Sub(time.Date(ly, lm, ld, 0, 0, 0, 0, time.UTC)) / (24 * time.Hour))
	switch {
	case days <= 0:
		return a.Tf("time.hours", max(1, int(d/time.Hour)))
	case days == 1:
		return a.T("time.yesterday")
	case days < 7:
		return a.Tf("time.days", days)
	case ly == ny:
		return t.Local().Format("01-02")
	}
	return t.Local().Format("2006-01-02")
}

// fmtClock renders a time of day, with the date when it is not today.
func fmtClock(t time.Time) string {
	return fmtClockAt(t, time.Now())
}

func fmtClockAt(t, now time.Time) string {
	if t.IsZero() {
		return ""
	}
	l := t.Local()
	ny, nm, nd := now.Local().Date()
	if y, m, d := l.Date(); y == ny && m == nm && d == nd {
		return l.Format("15:04")
	}
	return l.Format("01-02 15:04")
}

func (a *App) fmtClock(t time.Time) string {
	return fmtClockAt(t, a.nowTime())
}

// fmtTokens renders a token count compactly: 950, 12.3K, 5.36M, 1.20B.
func fmtTokens(n int64) string {
	f := float64(n)
	switch {
	case n >= 1_000_000_000:
		return trimZeros(fmt.Sprintf("%.2f", f/1e9)) + "B"
	case n >= 1_000_000:
		return trimZeros(fmt.Sprintf("%.2f", f/1e6)) + "M"
	case n >= 10_000:
		return trimZeros(fmt.Sprintf("%.1f", f/1e3)) + "K"
	}
	return fmt.Sprint(n)
}

func trimZeros(s string) string {
	if strings.Contains(s, ".") {
		s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	}
	return s
}

// fmtDuration renders a duration as 45s, 12m30s, 2h05m.
func fmtDuration(d time.Duration) string {
	if d < 0 {
		d = -d
	}
	d = d.Round(time.Second)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d/time.Second))
	case d < time.Hour:
		m := int(d / time.Minute)
		s := int((d % time.Minute).Round(time.Second) / time.Second)
		if s == 0 {
			return fmt.Sprintf("%dm", m)
		}
		return fmt.Sprintf("%dm%02ds", m, s)
	}
	h := int(d / time.Hour)
	m := int((d % time.Hour) / time.Minute)
	return fmt.Sprintf("%dh%02dm", h, m)
}
