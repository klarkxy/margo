package tray

import "github.com/egoist/mygo/ui"

// usagePage is the state of the usage page.
type usagePage struct {
	rangeIdx int
}

func (a *App) usageView(c *ui.Context) {
	pageHeader(c, a.T("nav.usage"), nil)
}
