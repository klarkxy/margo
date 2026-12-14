package tray

import (
	"sort"
	"strings"

	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/store"
)

type repoRowStatus string

const (
	repoRowWatchedAlways  repoRowStatus = "watchedAlways"
	repoRowWatchedByOwner repoRowStatus = "watchedByOwner"
	repoRowExcluded       repoRowStatus = "excluded"
	repoRowNotMatched     repoRowStatus = "notMatched"
)

type repoRow struct {
	Inventory     bool
	Name          string
	ConfigIndices []int
	Observed      int
	Preview       bool
	Index         int
	Mode          string
	Watched       bool
	Status        repoRowStatus
	Owner         string
}

// A legacy service has no per-repo proof of a successful scan. PR records
// supply observed counts only, never membership or a confirmed zero.
func legacyRepoRows(saved store.Config, watched []string, pulls []engine.PRView) []repoRow {
	rows := repoRows(configForm{Repos: saved.Repos}, watched)
	counts := map[string]int{}
	for _, pr := range pulls {
		counts[store.RepoKey(pr.Key.FullName())]++
	}
	for i := range rows {
		rows[i].Observed = counts[store.RepoKey(rows[i].Name)]
	}
	return rows
}

func repoRows(saved configForm, watched []string) []repoRow {
	names := map[string]string{}
	active := map[string]bool{}
	for _, name := range watched {
		if key := store.RepoKey(name); key != "" {
			names[key] = strings.TrimSpace(name)
			active[key] = true
		}
	}
	for _, repo := range saved.Repos {
		if key := store.RepoKey(repo.Name); key != "" {
			names[key] = strings.TrimSpace(repo.Name)
		}
	}
	index := store.RepoIndex(store.Config{Repos: saved.Repos})
	rows := make([]repoRow, 0, len(names))
	for key, name := range names {
		owner, _, _ := strings.Cut(name, "/")
		row := repoRow{Name: name, Owner: owner, Index: -1, ConfigIndices: index[key], Mode: store.RepoWatchInherit, Status: repoRowNotMatched, Watched: active[key]}
		if len(index[key]) == 1 {
			row.Index = index[key][0]
			row.Mode = saved.Repos[row.Index].EffectiveWatchMode()
		}
		switch {
		case len(index[key]) > 1:
			row.Watched = false
		case row.Mode == store.RepoWatchExclude:
			row.Status = repoRowExcluded
		case row.Watched && row.Mode == store.RepoWatchInclude:
			row.Status = repoRowWatchedAlways
		case row.Watched:
			row.Status = repoRowWatchedByOwner
		}
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool { return store.RepoKey(rows[i].Name) < store.RepoKey(rows[j].Name) })
	return rows
}

// Draft controls use their own indices; they do not alter live membership.
func (m *Model) previewRows(rows []repoRow) []repoRow {
	if !m.cfgDirty {
		return rows
	}
	seen := map[string]bool{}
	for _, r := range rows {
		seen[store.RepoKey(r.Name)] = true
	}
	for _, r := range repoRows(m.cfgForm, nil) {
		if !seen[store.RepoKey(r.Name)] {
			r.Preview = true
			rows = append(rows, r)
		}
	}
	return rows
}

func (m *Model) ensureRepoConfig(row repoRow) *store.RepoConfig {
	if ids := store.RepoIndices(store.Config{Repos: m.cfgForm.Repos}, row.Name); len(ids) == 1 {
		return &m.cfgForm.Repos[ids[0]]
	}
	m.cfgForm.Repos = append(m.cfgForm.Repos, store.RepoConfig{Name: row.Name})
	return &m.cfgForm.Repos[len(m.cfgForm.Repos)-1]
}

func (m *Model) applyRepoWatchMode(repo *store.RepoConfig, modeIdx int) {
	repoKey := strings.ToLower(strings.TrimSpace(repo.Name))
	switch modeIdx {
	case 1:
		repo.SetWatchMode(store.RepoWatchInclude)
		if !m.cfgForm.repoNeedsPath(*repo) && !m.editingRepoPaths[repoKey] {
			m.stageConfigEdit()
		} else {
			if m.editingRepoPaths == nil {
				m.editingRepoPaths = map[string]bool{}
			}
			m.editingRepoPaths[repoKey] = true
			m.markConfigEdited()
		}
	case 2:
		repo.SetWatchMode(store.RepoWatchExclude)
		delete(m.editingRepoPaths, repoKey)
		m.stageConfigEdit()
	default:
		repo.SetWatchMode(store.RepoWatchInherit)
		delete(m.editingRepoPaths, repoKey)
		m.stageConfigEdit()
	}
}

// Keep original config indices so edits on filtered rows target the same repository.
func filterRepoRows(rows []repoRow, query string) []repoRow {
	query = strings.ToLower(strings.TrimSpace(query))
	if query == "" {
		return rows
	}
	var matches []repoRow
	for _, row := range rows {
		if strings.Contains(strings.ToLower(row.Name), query) {
			matches = append(matches, row)
		}
	}
	return matches
}
