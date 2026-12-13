package tray

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/store"
)

// Read-only inventory snapshots are replaced as a unit. Search, selection,
// scroll keys and draft edits belong to the view, not to this generation.
type discoveryRead struct {
	updating  bool
	inventory api.WatchInventory
	err       error
}

func (m *Model) discoverySnapshot() discoveryRead {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.discovery
}

func missingWatchRoute(err error) bool {
	var e *api.Error
	return errors.As(err, &e) && e.Status == http.StatusNotFound
}

func (m *Model) rediscover(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, refreshTimeout)
	defer cancel()
	progress, err := m.client.RefreshWatch(ctx)
	m.mu.Lock()
	m.rediscovery = progress
	m.mu.Unlock()
	return m.record(err)
}

func (m *Model) refreshProgress() api.WatchRefresh {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.rediscovery
}

const (
	inventoryWatched = iota
	inventoryAll
	inventoryExcluded
	inventoryIssues
)

func issueRepo(r api.WatchRepo) bool {
	denied := func(state string) bool { return state == "no_access" || state == "pending_invitation" }
	return r.ErrorCode != nil || r.AutoHoldReason != "" || r.ScopeReason == "config_conflict" ||
		denied(r.ReadPulls) || denied(r.WriteReview) || slices.Contains(r.Sources, "invitation") ||
		r.Scan == "blocked" || r.Scan == "failed" || r.Scan == "rate_limited" || (r.InScope && r.Stale)
}

type inventorySelection struct {
	rows                                        []api.WatchRepo
	filtered, excluded, forks, archived, issues int
}

func selectInventory(rows []api.WatchRepo, filter int, query string) inventorySelection {
	q := store.RepoKey(query)
	var s inventorySelection
	for _, r := range rows {
		issue := issueRepo(r)
		if issue {
			s.issues++
		}
		if !r.InScope {
			s.excluded++
			switch r.ScopeReason {
			case "archived":
				s.archived++
			case "fork":
				s.forks++
			}
		}
		if filter == inventoryWatched && !r.InScope || filter == inventoryExcluded && r.InScope || filter == inventoryIssues && !issue {
			continue
		}
		s.filtered++
		if strings.Contains(store.RepoKey(r.Name), q) {
			s.rows = append(s.rows, r)
		}
	}
	return s
}

func (m *Model) discoveryLabel(code string) string {
	if label := m.Text("discovery_" + code); label != "" {
		return label
	}
	return orDefault(code, m.Text("serviceUnknownVersion"))
}

func (m *Model) discoveryState(d discoveryRead) string {
	inv := d.inventory
	switch {
	case missingWatchRoute(d.err):
		return m.Text("discoveryLegacy")
	case errors.Is(d.err, api.ErrNotRunning):
		return m.Text("serviceOffline")
	case d.err != nil:
		return firstLine(d.err.Error())
	case inv.Paused || inv.State == "paused":
		return m.Text("discoveryPaused")
	case inv.State == "" || inv.State == "loading":
		return m.Text("discovery_loading")
	case inv.Summary.InScope > 0 && inv.Summary.Blocked == inv.Summary.InScope:
		return m.Text("discoveryAllBlocked")
	case inv.State == "complete" && len(inv.Repos) == 0:
		return m.Text("discoveryEmpty")
	default:
		return m.discoveryLabel(inv.State)
	}
}

func (m *Model) scanLabel(r api.WatchRepo) string {
	if r.Scan == "success" && !r.Stale && r.OpenCount != nil {
		return fmt.Sprintf(m.Text("discoverySuccess"), *r.OpenCount)
	}
	label := m.discoveryLabel(r.Scan)
	if r.Scan == "success" {
		label = m.Text("discovery_stale")
	}
	if r.LastOpenCount != nil {
		label += " · " + fmt.Sprintf(m.Text("discoveryHistorical"), *r.LastOpenCount)
	}
	return label
}

func (m *Model) decisionLabel(view engine.PRView) string {
	var parts []string

	if view.AuthorAssociation != "" {
		parts = append(parts, view.AuthorAssociation)
	}
	if view.Action != "" {
		parts = append(parts, m.discoveryLabel(string(view.Action)))
	}
	if view.Action == policy.ActionWait && !view.At.IsZero() {
		parts = append(parts, view.At.Local().Format(time.DateTime))
	}
	return strings.Join(parts, " · ")
}

func (m *Model) manualChoices(cfg store.Config) []api.WatchRepo {
	d := m.discoverySnapshot()
	repos := d.inventory.Repos
	if missingWatchRoute(d.err) {
		status, _, _, _, _, _ := m.Snapshot()
		for _, row := range repoRows(newConfigForm(cfg), status.WatchedRepos) {
			repos = append(repos, api.WatchRepo{Name: row.Name, InScope: row.Watched, Scan: "legacy", WatchMode: row.Mode})
		}
	}
	out := make([]api.WatchRepo, 0, len(repos))
	for _, watched := range []bool{true, false} {
		for _, repo := range repos {
			if repo.InScope == watched {
				out = append(out, repo)
			}
		}
	}
	return out
}

func (m *Model) manualChoiceLabel(r api.WatchRepo) string {
	if r.Scan == "blocked" || r.ReadPulls == "no_access" || r.ReadPulls == "pending_invitation" {
		return r.Name + " · " + m.Text("discovery_blocked")
	}
	if !r.InScope && (r.Scan != "legacy" || r.WatchMode == store.RepoWatchExclude) {
		return r.Name + " · " + m.Text("discoveryExcluded")
	}
	return r.Name
}

func watchTime(t *time.Time) string {
	if t == nil || t.IsZero() {
		return "—"
	}
	return t.Local().Format(time.DateTime)
}
