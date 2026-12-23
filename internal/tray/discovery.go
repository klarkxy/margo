package tray

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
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

func (m *Model) clearDiscoveryLocked() {
	m.discovery = discoveryRead{updating: true, inventory: api.WatchInventory{State: "loading"}}
	m.rediscovery = api.WatchRefresh{}
	m.inviteState = repoInviteUIState{}
	m.status.RepoAccess = nil
	m.status.WatchedRepos = nil
}

func missingWatchRoute(err error) bool {
	var e *api.Error
	return errors.As(err, &e) && e.Status == http.StatusNotFound
}

func watchConflict(err error) bool {
	var e *api.Error
	return errors.Is(err, store.ErrConfigConflict) || errors.As(err, &e) && e.Status == http.StatusConflict
}

// Called with m.mu held. Show the terminal state for one refresh only;
// the service retains its last refresh ID until the next manual request.
func (m *Model) updateRefreshProgress(inv api.WatchInventory) {
	current := m.rediscovery
	if current.RefreshID == "" {
		return
	}
	if current.State != "queued" && current.State != "running" {
		m.rediscovery = api.WatchRefresh{}
		return
	}
	if progress := inv.Refresh; progress != nil && progress.RefreshID == current.RefreshID {
		m.rediscovery = *progress
		if progress.State != "queued" && progress.State != "running" && m.inviteState.lastOK {
			m.inviteState.lastMessage = ""
		}
	} else {
		m.rediscovery = api.WatchRefresh{}
	}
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
	// A paused or newly invalidated scan can carry historical counts and a
	// verification hold without any failed read or actionable error.
	pending := r.Scan == "not_attempted" && r.ErrorCode == nil
	hold := r.AutoHoldReason != "" && !(pending && r.AutoHoldReason == "scan_unverified")
	return r.ErrorCode != nil || hold || r.ScopeReason == "config_conflict" ||
		denied(r.ReadPulls) || denied(r.WriteReview) || slices.Contains(r.Sources, "invitation") ||
		r.Scan == "blocked" || r.Scan == "failed" || r.Scan == "rate_limited" || (r.InScope && r.Stale && !pending)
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
	return m.Text("serviceUnknownVersion")
}

func (m *Model) discoveryReadError(code string) string {
	if source, detail, ok := strings.Cut(code, ":"); ok && (source == "primary" || source == "affiliated") {
		return m.discoveryLabel(source) + ": " + m.discoveryReadError(detail)
	}
	if status, ok := strings.CutPrefix(code, "http_"); ok && len(status) == 3 && isPositiveDigits(status) {
		return fmt.Sprintf(m.Text("discoveryHTTP"), status)
	}
	switch code {
	case "open_pulls":
		return m.Text("pollOpenPullsFailed")
	case "timeout", "cancelled", "rate_limited", "persistence_failed", "metadata_conflict":
		return m.discoveryLabel(code)
	default:
		return m.Text("discovery_read_failed")
	}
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
	return label + m.historicalOpenPRs(r)
}

func (m *Model) historicalOpenPRs(r api.WatchRepo) string {
	if r.LastOpenCount == nil {
		return ""
	}
	return " · " + fmt.Sprintf(m.Text("discoveryHistorical"), *r.LastOpenCount) + " · " + watchTime(r.LastSuccessAt)
}

func scanDenied(r api.WatchRepo) bool {
	denied := func(state string) bool { return state == "no_access" || state == "pending_invitation" }
	return r.Scan == "blocked" || denied(r.ReadPulls)
}

// scanStatusLabel is the status column: whether this row was scanned this
// round, is waiting for a scan, was denied, shows an earlier result, or sits
// outside the monitored scope. Only openPRCountLabel reports a count.
func (m *Model) scanStatusLabel(r api.WatchRepo) string {
	if !r.InScope {
		label := m.Text("discoveryScanOutOfScope")
		if reason := m.discoveryLabel(r.ScopeReason); reason != "" && reason != m.Text("serviceUnknownVersion") {
			label += " · " + reason
		}
		return label
	}
	if scanDenied(r) {
		return m.Text("discovery_blocked")
	}
	if r.Scan == "success" && !r.Stale && r.OpenCount != nil {
		return m.Text("discoveryScanSuccess")
	}
	label := m.discoveryLabel(r.Scan)
	if r.Scan == "success" {
		label = m.Text("discovery_stale")
	}
	return label + m.historicalOpenPRs(r)
}

// openPRCountLabel shows a confirmed current count, including zero, and a
// dash whenever the service has no current result to show.
func (m *Model) openPRCountLabel(r api.WatchRepo) string {
	if !r.InScope || scanDenied(r) {
		return "—"
	}
	if r.Scan == "success" && !r.Stale && r.OpenCount != nil {
		return strconv.Itoa(*r.OpenCount)
	}
	return "—"
}

func (m *Model) authorAssociationLabel(assoc string) string {
	role := strings.ToUpper(strings.TrimSpace(assoc))
	if role == "" {
		return ""
	}
	if role == "NONE" {
		return m.Text("prRoleNone")
	}
	return m.roleLabel(role)
}

func (m *Model) decisionLabel(view engine.PRView) string {
	var parts []string

	if role := m.authorAssociationLabel(view.AuthorAssociation); role != "" {
		parts = append(parts, role)
	}
	if view.Action != "" {
		parts = append(parts, m.discoveryLabel(string(view.Action)))
	}
	if view.Action == policy.ActionWait && !view.At.IsZero() {
		parts = append(parts, view.At.Local().Format(time.DateTime))
	}
	return strings.Join(parts, " · ")
}

func (m *Model) manualChoices(cfg store.Config) ([]api.WatchRepo, discoveryRead) {
	m.mu.Lock()
	d, watched, online := m.discovery, m.status.WatchedRepos, m.online
	m.mu.Unlock()
	repos := d.inventory.Repos
	if d.err != nil || len(repos) == 0 && d.inventory.State != "complete" {
		// Fallback shortcuts are not inventory facts. Never merge a previous
		// account's rows into an error response or a confirmed empty list.
		repos = nil
		if !online || discoveryDenied(d.err) {
			watched = nil
		}
		scan := "unknown"
		if missingWatchRoute(d.err) {
			scan = "legacy"
		}
		for _, row := range repoRows(configForm{Repos: cfg.Repos}, watched) {
			if store.ValidRepoName(row.Name) {
				repos = append(repos, api.WatchRepo{Name: row.Name, InScope: row.Watched, Scan: scan, WatchMode: row.Mode})
			}
		}
	}
	out := make([]api.WatchRepo, 0, len(repos))
	seen := make(map[string]bool, len(repos))
	for _, watched := range []bool{true, false} {
		for _, repo := range repos {
			repo.Name = strings.TrimSpace(repo.Name)
			key := store.RepoKey(repo.Name)
			if repo.InScope == watched && !seen[key] && store.ValidRepoName(repo.Name) {
				seen[key] = true
				out = append(out, repo)
			}
		}
	}
	return out, d
}

func discoveryDenied(err error) bool {
	var e *api.Error
	return errors.As(err, &e) && (e.Status == http.StatusForbidden || e.Status == http.StatusUnauthorized)
}

func (m *Model) manualChoiceLabel(r api.WatchRepo) string {
	if r.Scan == "blocked" || r.ReadPulls == "no_access" || r.ReadPulls == "pending_invitation" {
		return r.Name + " · " + m.Text("discovery_blocked")
	}
	if !r.InScope && (r.Scan != "legacy" && r.Scan != "unknown" || r.WatchMode == store.RepoWatchExclude) {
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
