package tray

import "github.com/egoist/mygo/ui"

const (
	repoFilterWatched = iota
	repoFilterExcluded
	repoFilterAll
	repoFilterProblem
)

// reposPage is the state of the repositories page.
type reposPage struct {
	tab    int
	filter int
	query  string
}

func (a *App) reposView(c *ui.Context) {
	pageHeader(c, a.T("nav.repos"), nil)
}
