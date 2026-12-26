package tray

import "github.com/egoist/mygo/ui"

const (
	prFilterAttention = iota
	prFilterActive
	prFilterAll
)

// prsPage is the state of the PR page.
type prsPage struct {
	filter           int
	filterChosen     bool // the user picked a filter; do not switch automatically
	query            string
	selected         string // PRItem.Key
	scrollToSelected bool
	list             ui.ListState
	split            float32
}

func (a *App) prsView(c *ui.Context) {
	pageHeader(c, a.T("nav.prs"), nil)
}
