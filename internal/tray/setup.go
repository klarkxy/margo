package tray

import "github.com/egoist/mygo/ui"

// setupPage is the state of the first-run checklist.
type setupPage struct {
	hidden bool
}

// setupNeeded reports whether the first-run checklist replaces the pages.
func (a *App) setupNeeded() bool { return false }

func (a *App) setupView(c *ui.Context) {}
