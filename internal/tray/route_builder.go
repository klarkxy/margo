package tray

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/store"
)

// A route match is not a watch selection. Read only names from the current
// inventory and observed authors, never call discovery or edit Repos/People.
type routeChoices struct {
	repos, authors []string
}

func validRouteLogin(login string) bool {
	return store.ValidOwner(strings.TrimSuffix(login, "[bot]"))
}

func (m *Model) routeChoices() routeChoices {
	var out routeChoices
	seen := map[string]bool{}
	addRepo := func(name string) {
		key := store.RepoKey(name)
		if !seen[key] && store.ValidRepoName(name) {
			out.repos = append(out.repos, strings.TrimSpace(name))
			seen[key] = true
		}
	}
	addAuthor := func(login string) {
		login = strings.TrimPrefix(strings.TrimSpace(login), "@")
		key := "@" + strings.ToLower(login)
		if !seen[key] && validRouteLogin(login) {
			out.authors = append(out.authors, "@"+login)
			seen[key] = true
		}
	}
	// Refresh replaces these snapshots together, so no second copy of
	// the attempts and drafts is needed on each frame of an open editor.
	m.mu.Lock()
	d, prs := m.discovery, m.prs
	if d.updating || m.refresh.prs.err != nil {
		prs = nil
	}
	m.mu.Unlock()
	if d.err == nil && !d.updating && (d.inventory.ConfigRevision == "" || d.inventory.ConfigRevision == m.cfgRevision) {
		for _, r := range d.inventory.Repos {
			addRepo(r.Name)
		}
	}
	for _, r := range m.cfgForm.Repos {
		addRepo(r.Name)
	}
	for _, person := range m.cfgForm.People {
		addAuthor(person.Login)
	}
	for _, pr := range prs {
		addAuthor(pr.Author)
	}
	slices.Sort(out.repos)
	slices.Sort(out.authors)
	return out
}

// Only offer a projection that can round-trip the original tokens exactly.
// A literal @OWNER is a login, not the GitHub OWNER role. Unknown paths,
// exclusions, globs, mixed lists and unpublished overrides stay advanced.
func (choices routeChoices) simple(r store.RouteConfig) bool {
	if r.Plan != "" || r.Timeout != "" || len(r.Repos) > 1 || len(r.Authors) > 1 {
		return false
	}
	if len(r.Repos) == 1 && !slices.Contains(choices.repos, r.Repos[0]) {
		return false
	}
	return len(r.Authors) == 0 || slices.Contains(knownRoles, r.Authors[0]) || slices.Contains(choices.authors, r.Authors[0])
}

func (f configForm) newRouteDraft() store.RouteConfig {
	r := store.RouteConfig{
		Name:      strings.TrimSpace(f.NewRouteName),
		Repos:     splitCSV(f.NewRouteRepos),
		Authors:   splitCSV(f.NewRouteAuthors),
		Who:       slices.Clone(f.NewRouteWho),
		Action:    strings.TrimSpace(f.NewRouteAction),
		AutoPost:  cloneBoolPtr(f.NewRouteAutoPost),
		Model:     strings.TrimSpace(f.NewRouteModel),
		Intensity: strings.TrimSpace(f.NewRouteIntensity),
		Effort:    strings.TrimSpace(f.NewRouteEffort),
	}
	if r.Name == "" {
		var parts []string
		if len(r.Repos) == 1 && store.ValidRepoName(r.Repos[0]) {
			parts = append(parts, r.Repos[0])
		}
		if len(r.Authors) == 1 && (store.IsGitHubAuthorRole(r.Authors[0]) || strings.HasPrefix(r.Authors[0], "@")) {
			parts = append(parts, r.Authors[0])
		}
		if len(r.Who) > 0 && len(parts) == 0 {
			parts = append(parts, strings.Join(r.Who, ", "))
		}
		r.Name = strings.Join(parts, " · ")
		if r.Name == "" {
			r.Name = fmt.Sprintf("rule-%d", len(f.Routes)+1)
		}
	}
	return r
}

func routeHasOverrides(r store.RouteConfig) bool {
	return r.Action != "" || r.AutoPost != nil || r.Model != "" || r.Effort != "" || r.Intensity != "" || r.Plan != "" || r.Timeout != ""
}

func (m *Model) routeWarning(c *ui.Context, colors palette, r store.RouteConfig) {
	allRepos := len(r.Repos) == 0 || slices.Contains(r.Repos, "*")
	allAuthors := len(r.Authors) == 0 || slices.Contains(r.Authors, "*") || slices.Contains(r.Authors, "@*")
	if allRepos && allAuthors && len(r.Who) == 0 && !hasRouteExclusion(r.Repos) && !hasRouteExclusion(r.Authors) {
		ui.Text(c, m.Text("routeMatchAll")).FontSize(12).Bold().TextColor(colors.Warning)
	}
	if !routeHasOverrides(r) {
		ui.Text(c, m.Text("ruleNoActionOrOverride")).FontSize(12).TextColor(colors.TextMuted)
	}
}

func hasRouteExclusion(tokens []string) bool {
	return slices.ContainsFunc(tokens, func(s string) bool { return strings.HasPrefix(s, "!") })
}

// The menu uses localized labels, but only the original tokens enter the draft.
func (m *Model) routeChoice(c *ui.Context, label, anyLabel string, tokens []string, selected *[]string) bool {
	labels := []string{anyLabel}
	for _, token := range tokens {
		labels = append(labels, m.localizedAuthorToken(token))
	}
	value := anyLabel
	if len(*selected) == 1 {
		value = m.localizedAuthorToken((*selected)[0])
	}
	changed := false
	ui.Column(c).Grow(1).MinWidth(190).Gap(4).Children(func() {
		ui.Text(c, label).Bold().FontSize(12).TextColor(pal(c).TextMuted)
		if ui.Combobox(c, &value, labels).FillWidth().Label(label).Changed() {
			if idx := slices.Index(labels, value); idx >= 0 {
				if idx == 0 {
					*selected = nil
				} else {
					*selected = []string{tokens[idx-1]}
				}
				changed = true
			}
		}
	})
	return changed
}

// Existing advanced lists are never reconstructed from comma-separated text:
// a path can contain a comma, and editing a sibling must preserve it verbatim.
func (m *Model) routePatterns(c *ui.Context, label, hint string, patterns *[]string) {
	ui.Row(c).FillWidth().Gap(6).Wrap().AlignItems(ui.Center).Children(func() {
		ui.Text(c, label).FontSize(12).Bold().TextColor(pal(c).TextMuted)
		if uiButtonSmall(c, "+", btnSecondary).Label(label + " +").Clicked() {
			*patterns = append(*patterns, "")
			m.stageConfigEdit()
		}
	})
	remove := -1
	for i := range *patterns {
		ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
			if uiField(c, "", &(*patterns)[i], hint).Changed() {
				m.stageConfigEdit()
			}
			if uiButtonSmall(c, "−", btnSecondary).Label(fmt.Sprintf("%s %d −", label, i+1)).Clicked() {
				remove = i
			}
		})
	}
	if remove >= 0 {
		*patterns = slices.Delete(*patterns, remove, remove+1)
		if len(*patterns) == 0 {
			*patterns = nil
		}
		m.stageConfigEdit()
	}
}

func (m *Model) routeConditions(c *ui.Context, key string, r *store.RouteConfig, creating bool, choices routeChoices) {
	mode := key + ":advanced"
	if m.routeEditing == nil {
		m.routeEditing = map[string]bool{}
	}
	simple := choices.simple(*r)
	if !simple {
		m.routeEditing[mode] = true
	}
	advanced := m.routeEditing[mode]
	ui.Row(c).FillWidth().Wrap().Gap(6).Children(func() {
		if simple && uiButtonChoice(c, m.Text("routeBasic"), !advanced).Clicked() {
			delete(m.routeEditing, mode)
			advanced = false
		}
		if uiButtonChoice(c, m.Text("routeAdvanced"), advanced).Clicked() {
			m.routeEditing[mode] = true
			advanced = true
		}
	})
	if advanced {
		if creating {
			if uiField(c, m.Text("routeReposLabel"), &m.cfgForm.NewRouteRepos, "my-org/*, !my-org/legacy-*").Changed() {
				m.cfgEditRev++
			}
			if uiField(c, m.Text("routeAuthorsLabel"), &m.cfgForm.NewRouteAuthors, "CONTRIBUTOR, @*bot*").Changed() {
				m.cfgEditRev++
			}
		} else {
			m.routePatterns(c, m.Text("routeRepoPatterns"), "org/*", &r.Repos)
			m.routePatterns(c, m.Text("routeAuthorPatterns"), "@*bot*", &r.Authors)
		}
		return
	}
	ui.Row(c).FillWidth().Gap(8).Wrap().Children(func() {
		repoChanged := m.routeChoice(c, m.Text("runPreviewRepo"), m.Text("routeAllRepos"), choices.repos, &r.Repos)
		authorChanged := m.routeChoice(c, m.Text("routeLoginRole"), m.Text("routeAllAuthors"), slices.Concat(knownRoles, choices.authors), &r.Authors)
		if repoChanged || authorChanged {
			if creating {
				m.cfgForm.NewRouteRepos = strings.Join(r.Repos, ", ")
				m.cfgForm.NewRouteAuthors = strings.Join(r.Authors, ", ")
				m.cfgEditRev++
			} else {
				m.stageConfigEdit()
			}
		}
	})
	ui.Text(c, m.Text("routeOnly")).FontSize(12).TextColor(pal(c).TextMuted)
}

type routeReorder struct {
	before           routePreviewState
	origin           string
	from, to         int
	generation, edit uint64
}

// Row keys are positional. A different rule must not inherit an open
// editor or partially typed model from a row that moved or disappeared.
func (m *Model) clearIndexedRouteEditors() {
	maps.DeleteFunc(m.routeEditing, func(k string, _ bool) bool { return strings.HasPrefix(k, "route-edit:") })
	maps.DeleteFunc(m.modelPickerOpen, func(k string, _ bool) bool { return strings.HasPrefix(k, "route:") })
	maps.DeleteFunc(m.modelPickerText, func(k, _ string) bool { return strings.HasPrefix(k, "route:") })
}

func (m *Model) moveRoute(from, to int) {
	routes := m.cfgForm.Routes
	m.cfgForm.swapRoutes(from, to)
	m.clearIndexedRouteEditors()
	m.stageConfigEdit()
	m.routeMove = routeReorder{origin: m.routePreviewOrigin(), before: m.routePreviewState, from: from, to: to, generation: m.cfgFormGen, edit: m.cfgEditRev}
	m.previewOpen = true
	// Seed only an empty simulator. Never replace a manually entered sample.
	if m.runPreviewRepo == "" && m.runPreviewAuthor == "" && m.runPreviewRoleIdx == 0 {
		for _, r := range []store.RouteConfig{routes[to], routes[from]} {
			for _, name := range r.Repos {
				if m.runPreviewRepo == "" && store.ValidRepoName(name) {
					m.runPreviewRepo = name
				}
			}
			for _, a := range r.Authors {
				if i := slices.Index(knownRoles, strings.ToUpper(a)); i >= 0 && m.runPreviewRoleIdx == 0 {
					m.runPreviewRoleIdx = i + 1
				}
				if login, ok := strings.CutPrefix(a, "@"); ok && validRouteLogin(login) && m.runPreviewAuthor == "" {
					m.runPreviewAuthor = login
				}
			}
		}
	}
}

func (m *Model) routePreviewOrigin() string {
	if m.repoReturn != nil {
		return store.RepoKey(m.repoReturn.name)
	}
	return ""
}

func (m *Model) canUndoRouteMove() bool {
	move := m.routeMove
	return move.from != move.to && move.generation == m.cfgFormGen && move.edit == m.cfgEditRev && max(move.from, move.to) < len(m.cfgForm.Routes)
}

func (m *Model) routeMoveControls(c *ui.Context, colors palette) {
	if !m.canUndoRouteMove() {
		return
	}
	move := m.routeMove
	ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Wrap().Children(func() {
		ui.Text(c, m.Text("routeOrderChange")).FontSize(12).Bold().TextColor(colors.Accent)
		if uiButtonSmall(c, m.Text("routeUndoMove"), btnSecondary).Clicked() {
			m.cfgForm.swapRoutes(move.from, move.to)
			m.clearIndexedRouteEditors()
			if move.origin == m.routePreviewOrigin() {
				m.routePreviewState = move.before
			}
			m.routeMove = routeReorder{}
			m.stageConfigEdit()
		}
	})
}

// Recompute both sides from the same sample, even after editing its author.
// A new config generation or any subsequent draft edit expires the comparison.
func (m *Model) routeComparison(c *ui.Context, colors palette, after runPreview) {
	move := m.routeMove
	if !m.canUndoRouteMove() {
		return
	}
	beforeCfg, err := m.cfgForm.toConfig(m.cfgBase)
	if err != nil {
		return
	}
	routes := beforeCfg.Routes
	routes[move.from], routes[move.to] = routes[move.to], routes[move.from]
	before, err := m.resolveRoutePreview(beforeCfg)
	if err != nil {
		ui.Text(c, firstLine(err.Error())).FontSize(12).TextColor(colors.Danger)
		return
	}
	prev := m.runPreviewRows(before)
	changed := false
	for i, row := range m.runPreviewRows(after) {
		if prev[i] == row {
			continue
		}
		changed = true
		describe := func(r previewRow) string {
			if r.source == "" {
				return r.value
			}
			return r.value + " (" + r.source + ")"
		}
		ui.Text(c, row.label+": "+describe(prev[i])+" → "+describe(row)).FontSize(12).TextColor(colors.Text)
	}
	if !changed {
		ui.Text(c, m.Text("routeNoChange")).FontSize(12).TextColor(colors.TextMuted)
	}
}
