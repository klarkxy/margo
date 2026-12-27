package tray

import (
	"fmt"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
)

// Shared building blocks. Pages compose these and mygo widgets; nothing here
// draws a widget mygo already has.

// pageHeader is the title row of a page, with actions at its right.
func pageHeader(c *ui.Context, title string, actions func()) {
	p := pal(c)
	ui.Row(c).FillWidth().Gap(sp2).Padding(sp4, sp5, sp3, sp5).AlignItems(ui.Center).Children(func() {
		ui.Text(c, title).FontSize(fsTitle).Bold().TextColor(p.Text)
		ui.Spacer(c)
		if actions != nil {
			actions()
		}
	})
}

func selectionPanel(c *ui.Context) ui.Element {
	colors := pal(c)
	theme := *c.Theme()
	theme.Accent, theme.InactiveAccent, theme.AccentText = colors.AccentSoft, colors.AccentSoft, colors.Text
	return ui.Themed(c, &theme).FillWidth().Grow(1).Background(ui.Transparent)
}

func listRow(c *ui.Context, selected bool, height float32) ui.Element {
	row := ui.Column(c).FillWidth().Height(height).Gap(sp1).Padding(sp2, sp3).Justify(ui.Center)
	if selected {
		row.BorderWidth(0, 0, 0, 3).BorderColor(pal(c).AccentInk).Padding(sp2, sp3, sp2, sp3-3)
	}
	return row
}

// sectionTitle heads a group of content inside a page.
func sectionTitle(c *ui.Context, title string, extra func()) {
	p := pal(c)
	ui.Row(c).FillWidth().Gap(sp2).AlignItems(ui.Center).Margin(sp4, 0, sp1, 0).Children(func() {
		ui.Text(c, title).FontSize(fsSection).FontWeight(600).TextColor(p.Text)
		if extra != nil {
			extra()
		}
	})
}

// chip is a short status label in a pill.
func chip(c *ui.Context, text string, t tone) ui.Element {
	fg, bg := pal(c).tone(t)
	return ui.Text(c, text).FontSize(fsSmall).FontWeight(600).TextColor(fg).Background(bg).
		Padding(1, 7).Radius(999).NoWrap()
}

// dot is a small colored circle.
func dot(c *ui.Context, t tone) ui.Element {
	fg, _ := pal(c).tone(t)
	return ui.Box(c).Size(8, 8).Radius(4).Background(fg).Shrink(0)
}

// muted is secondary text.
func muted(c *ui.Context, text string) ui.Element {
	return ui.Text(c, text).FontSize(fsSmall).TextColor(pal(c).Muted)
}

// infoTip is a small help mark whose explanation shows on hover.
func infoTip(c *ui.Context, text string) ui.Element {
	return ui.Text(c, "ⓘ").FontSize(fsSmall).TextColor(pal(c).Faint).Tooltip(text).Label(text).Cursor(ui.CursorHelp)
}

// emptyState is the placeholder of an empty page or list.
func emptyState(c *ui.Context, title, body string) {
	p := pal(c)
	ui.Column(c).FillWidth().Padding(48, sp5).Gap(sp2).AlignItems(ui.Center).Children(func() {
		ui.Text(c, title).FontSize(fsSection).FontWeight(600).TextColor(p.Muted)
		if body != "" {
			ui.Text(c, body).FontSize(fsBody).TextColor(p.Faint).TextAlign(ui.Center).MaxWidth(420)
		}
	})
}

// kv is one label and value line.
func kv(c *ui.Context, label, value string) {
	p := pal(c)
	ui.Row(c).FillWidth().Gap(sp3).Children(func() {
		ui.Text(c, label).FontSize(fsBody).TextColor(p.Muted).Width(140).Shrink(0)
		ui.Text(c, value).FontSize(fsBody).TextColor(p.Text).Grow(1).Selectable()
	})
}

// banner is a one-line notice with an optional action. It returns true when
// the action is clicked.
func banner(c *ui.Context, t tone, text, action string) bool {
	fg, bg := pal(c).tone(t)
	clicked := false
	ui.Row(c).FillWidth().Gap(sp3).Padding(sp2, sp5).Background(bg).AlignItems(ui.Center).Children(func() {
		dot(c, t)
		ui.Text(c, text).FontSize(fsBody).TextColor(fg).Grow(1)
		if action != "" && ui.Button(c, action).Clicked() {
			clicked = true
		}
	})
	return clicked
}

// dangerButton is a button for an action that loses something.
func dangerButton(c *ui.Context, label string) ui.Element {
	return ui.Button(c, label).TextColor(pal(c).Danger)
}

// card is a raised box for list items and grouped content.
func card(c *ui.Context) ui.Element {
	p := pal(c)
	return ui.Column(c).FillWidth().Padding(sp3, sp4).Gap(sp2).Radius(radius).Background(p.Surface)
}

// confirm shows a modal question. It returns true in the frame the user
// confirms; open is cleared on any answer.
func confirm(c *ui.Context, a *App, open *bool, title, message, action string, danger bool) bool {
	confirmed := false
	ui.Modal(c, open, func() {
		p := pal(c)
		ui.Column(c).Width(420).Gap(sp3).Children(func() {
			ui.Text(c, title).FontSize(fsSection).Bold().TextColor(p.Text)
			if message != "" {
				ui.Text(c, message).FontSize(fsBody).TextColor(p.Muted).LineHeight(1.45)
			}
			ui.Row(c).FillWidth().Gap(sp2).Justify(ui.End).Margin(sp2, 0, 0, 0).Children(func() {
				if ui.Button(c, a.T("common.cancel")).Clicked() {
					*open = false
				}
				var b ui.Element
				if danger {
					b = dangerButton(c, action)
				} else {
					b = ui.PrimaryButton(c, action)
				}
				if b.Clicked() {
					*open = false
					confirmed = true
				}
			})
		})
	})
	return confirmed
}

// scrollPage is the scrolling body of a page with the standard margins.
func scrollPage(c *ui.Context, fn func()) {
	ui.Scroll(c).Grow(1).FillWidth().Children(func() {
		ui.Column(c).FillWidth().Padding(0, sp5, sp5, sp5).Gap(sp2).Children(fn)
	})
}

// Formatting ----------------------------------------------------------------

// relTime renders a time relative to now, in the window's language.
func (a *App) relTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	now := time.Now()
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
	if t.IsZero() {
		return ""
	}
	l := t.Local()
	ny, nm, nd := time.Now().Date()
	if y, m, d := l.Date(); y == ny && m == nm && d == nd {
		return l.Format("15:04")
	}
	return l.Format("01-02 15:04")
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
