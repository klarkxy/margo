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
	Name    string
	Index   int
	Mode    string
	Watched bool
	Status  repoRowStatus
	Owner   string
}

func repoRows(f configForm, discovered []string) []repoRow {
	watchCfg := f.repoWatchConfig()
	rowsByKey := map[string]repoRow{}
	for i, repo := range f.Repos {
		name := strings.TrimSpace(repo.Name)
		key := strings.ToLower(name)
		if name == "" {
			continue
		}
		owner, _, _ := strings.Cut(name, "/")
		watched := repo.EffectivelyWatched(watchCfg)
		status := repoRowNotMatched
		switch repo.EffectiveWatchMode() {
		case store.RepoWatchInclude:
			status = repoRowWatchedAlways
		case store.RepoWatchExclude:
			status = repoRowExcluded
		default:
			if watched {
				status = repoRowWatchedByOwner
			}
		}
		rowsByKey[key] = repoRow{Name: name, Index: i, Mode: repo.EffectiveWatchMode(), Watched: watched, Status: status, Owner: owner}
	}
	for _, name := range discovered {
		name = strings.TrimSpace(name)
		key := strings.ToLower(name)
		if name == "" || rowsByKey[key].Name != "" {
			continue
		}
		repo := store.RepoConfig{Name: name}
		owner, _, _ := strings.Cut(name, "/")
		watched := repo.EffectivelyWatched(watchCfg)
		status := repoRowNotMatched
		if watched {
			status = repoRowWatchedByOwner
		}
		rowsByKey[key] = repoRow{Name: name, Index: -1, Mode: store.RepoWatchInherit, Watched: watched, Status: status, Owner: owner}
	}
	out := make([]repoRow, 0, len(rowsByKey))
	for _, row := range rowsByKey {
		out = append(out, row)
	}
	sort.Slice(out, func(i, j int) bool {
		li, lj := strings.ToLower(out[i].Name), strings.ToLower(out[j].Name)
		if li != lj {
			return li < lj
		}
		return out[i].Name < out[j].Name
	})
	return out
}

func effectiveRepoRows(f configForm, pulls []engine.PRView) []repoRow {
	return repoRows(f, discoveredUnwatchedRepos(f.Repos, pulls))
}

func (m *Model) ensureRepoConfig(row repoRow) *store.RepoConfig {
	if row.Index >= 0 && row.Index < len(m.cfgForm.Repos) {
		return &m.cfgForm.Repos[row.Index]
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
