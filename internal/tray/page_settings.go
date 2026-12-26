package tray

import "github.com/egoist/mygo/ui"

// settingsPage is the state of the settings page and of the shell's popovers.
type settingsPage struct {
	jump           string // section to scroll to on the next frame
	statusOpen     bool
	alertsExpanded bool
}

func (a *App) settingsView(c *ui.Context) {
	pageHeader(c, a.T("nav.settings"), nil)
}
