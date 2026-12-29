package tray

import (
	"github.com/ELY-Open-Source/CrychicUI/icon"
	"github.com/ELY-Open-Source/CrychicUI/kit"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

type secondaryAction struct {
	label            string
	disabled, danger bool
	run              func()
}

// Native menu focus, keyboard navigation and dismissal. The command
// still opens its own confirmation whenever the underlying action needs one.
func (a *App) moreActions(open *ui.Signal[bool], actions []secondaryAction) {
	if len(actions) == 0 {
		return
	}
	label := a.T("common.more")
	m := ui.MenuBase(open)
	kit.Press(m.Trigger.Label(label)).Style(s.Direction(s.Horizontal), s.Align(s.Center), s.Gap(sp1),
		s.Padding(sp2, sp2), s.Radius(radius), s.TextColor(s.Palette.TextMuted),
		s.Hover(s.Background(s.Palette.SurfaceHover)), s.Pressed(s.Background(colAccentSoft))).Children(func() {
		ui.Text(label).Style(s.SingleLine(true))
		ui.Icon(icon.Must("chevron-down")).Style(s.Width(13), s.Height(13))
	})
	m.Popup(func(panel ui.Element) {
		panel.Style(s.Width(206), s.Padding(sp1), s.Background(s.Palette.Background), s.Radius(radius), s.BorderWidth(1), s.BorderColor(s.Palette.Border))
		for _, action := range actions {
			if action.danger {
				ui.Box().Style(fillW, s.Height(1), s.Background(colDivider), s.Margin(sp1, 0))
			}
			m.Item().Label(action.label).Disabled(action.disabled).Style(fillW, s.Padding(sp2, sp3), s.Radius(radius),
				s.Focused(s.Background(s.Palette.SurfaceHover)), s.Hover(s.Background(s.Palette.SurfaceHover))).OnClick(action.run).Children(func() {
				title := ui.Text(action.label).Style(s.SingleLine(true))
				if action.danger {
					title.Style(s.TextColor(colDangerInk))
				}
			})
		}
	})
}
