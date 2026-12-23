package tray

import (
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/store"
)

var pickerCommit = regexp.MustCompile(`^[a-fA-F0-9]{3,40}$`)

func pickerIdentity(name string) string {
	if strings.HasSuffix(strings.ToLower(name), ".git") {
		name = name[:len(name)-len(".git")]
	}
	if name != strings.TrimSpace(name) || !store.ValidRepoName(name) {
		return ""
	}
	return name
}

// Never fetch a pasted URL. Accept only GitHub repository and pull-request
// references, then use the service's repository identity rules.
func pickerRepoName(input string) string {
	raw := strings.TrimSpace(input)
	if name := pickerIdentity(raw); name != "" {
		return name
	}
	if strings.HasPrefix(raw, "https://") {
		u, err := url.Parse(raw)
		if err != nil || !strings.EqualFold(u.Host, "github.com") || u.User != nil || strings.Contains(u.EscapedPath(), "%") {
			return ""
		}
		path := strings.TrimSuffix(strings.TrimPrefix(u.Path, "/"), "/")
		if name := pickerIdentity(path); name != "" {
			return name
		}
		parts := strings.Split(path, "/")
		if len(parts) < 4 || len(parts) > 6 || parts[2] != "pull" {
			return ""
		}
		if len(parts) == 5 && parts[4] != "files" && parts[4] != "commits" && parts[4] != "checks" {
			return ""
		}
		// ParseRef validates the PR number, but ignores arbitrary trailing paths.
		if len(parts) == 6 && ((parts[4] != "files" && parts[4] != "commits") || !pickerCommit.MatchString(parts[5])) {
			return ""
		}
	}
	owner, repo, n, err := gh.ParseRef(raw)
	if err != nil || n <= 0 {
		return ""
	}
	return pickerIdentity(owner + "/" + repo)
}

func (m *Model) openRepositoryPicker() {
	m.openRepoList("")
	m.manualRepoOpen = true
	m.repoCopyOpen = false
}

func hasCopyableReviewSettings(r store.RepoConfig) bool {
	return r.Model != "" || r.Effort != "" || r.Intensity != "" || r.Plan != "" ||
		r.Language != "" || r.Timeout != "" || r.IdleTimeout != "" ||
		r.TokensPerDay > 0 || r.MaxLines > 0 || r.InlineMinSeverity != "" ||
		len(r.GeneratedGlobs) > 0
}

// Explicit copy keeps review parameters only. Auto-post always returns to the
// global default so copying settings cannot silently widen publishing.
func copyRepoReviewSettings(dst *store.RepoConfig, src store.RepoConfig) {
	dst.Model = src.Model
	dst.Effort = src.Effort
	dst.Intensity = src.Intensity
	dst.Plan = src.Plan
	dst.Language = src.Language
	dst.Timeout = src.Timeout
	dst.IdleTimeout = src.IdleTimeout
	dst.TokensPerDay = src.TokensPerDay
	dst.MaxLines = src.MaxLines
	dst.InlineMinSeverity = src.InlineMinSeverity
	dst.AutoPost = nil
	dst.GeneratedGlobs = slices.Clone(src.GeneratedGlobs)
}

func (m *Model) copyableRepoSources(target string) []store.RepoConfig {
	seen := map[string]bool{}
	var out []store.RepoConfig
	for _, r := range m.cfgForm.Repos {
		if !store.ValidRepoName(r.Name) || !hasCopyableReviewSettings(r) {
			continue
		}
		key := store.RepoKey(r.Name)
		if key == store.RepoKey(target) || seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, store.CloneRepoConfig(r))
	}
	return out
}

func (m *Model) addRepoFromSource(src store.RepoConfig) error {
	f := &m.cfgForm
	name := pickerRepoName(f.NewRepoName)
	if !store.ValidRepoName(name) {
		return fmt.Errorf("%s", m.Text("pickerInvalid"))
	}
	m.clearRepoQuery()
	if len(store.RepoIndices(store.Config{Repos: f.Repos}, name)) > 0 {
		m.repoQuery = name
	} else {
		r := store.RepoConfig{Name: name}
		copyRepoReviewSettings(&r, src)
		f.Repos = append(f.Repos, r)
		m.applyRepoWatchMode(&f.Repos[len(f.Repos)-1], f.NewRepoMode)
	}
	f.NewRepoName, f.NewRepoMode = "", 0
	m.manualRepoOpen = false
	m.repoCopyOpen = false
	m.openRepoList(name)
	return nil
}

func (m *Model) repoScopeSummary() string {
	f := &m.cfgForm
	who := m.Text([]string{"pickerMine", "pickerRequested", "pickerAll"}[f.WatchWhoIdx])
	roles, invalid := parseAuthorRoles(f.WatchAuthors)
	if invalid != "" {
		return fmt.Sprintf(m.Text("pickerRoleUnknown"), invalid) + " " + m.Text("repoRolesEmpty")
	}
	if m.roleRepairPending() {
		return m.Text("pickerRepair")
	}
	if len(roles) == 0 {
		return m.Text("repoRolesEmpty")
	}
	if whoValues[f.WatchWhoIdx] == "requested" {
		who += " " + m.Text("pickerTracked")
	}
	authors := m.Text("pickerAllRoles")
	if !f.allAuthorsSelected() {
		for i, role := range roles {
			roles[i] = m.roleLabel(role)
		}
		list := roles[0]
		if last := len(roles) - 1; last > 0 {
			list = strings.Join(roles[:last], m.Text("pickerRoleSep")) + m.Text("pickerRoleOr") + roles[last]
		}
		authors = fmt.Sprintf(m.Text("pickerIntersection"), list)
		if f.usesDefaultAuthors() {
			authors += " " + m.Text("pickerDefaultFilter")
		}
	}
	return who + " " + authors + "\n" + m.Text("pickerRuntime")
}

func (m *Model) pickerScope(c *ui.Context, pal palette, name string) {
	ui.Text(c, m.repoScopeSummary()).FillWidth().FontSize(12).TextColor(pal.TextMuted)
	ui.Row(c).FillWidth().Wrap().Gap(6).Children(func() {
		if uiButtonSmall(c, m.Text("pickerEditScope"), btnSecondary).Clicked() {
			m.openRepoSettings(name, reposScope)
		}
		if name != "" && uiButtonSmall(c, m.Text("pickerEditRoutes"), btnSecondary).Clicked() {
			m.openRepoSettings(name, reposRoutes)
		}
	})
}

func (m *Model) repositoryCandidates(c *ui.Context, pal palette, d discoveryRead) {
	f := &m.cfgForm
	inv := d.inventory
	switch {
	case missingWatchRoute(d.err):
		ui.Text(c, m.Text("discoveryLegacy")+" "+m.Text("pickerManual")).FontSize(12).TextColor(pal.TextMuted)
		return
	case d.err != nil || inv.State == "failed":
		ui.Text(c, m.Text("pickerReadFailed")+" "+m.Text("pickerManual")).FontSize(12).TextColor(pal.Danger)
		return
	case inv.ConfigRevision != "" && inv.ConfigRevision != m.cfgRevision:
		ui.Text(c, m.Text("discoverySync")+" "+m.Text("pickerManual")).FontSize(12).TextColor(pal.TextMuted)
		return
	case inv.State != "complete":
		ui.Text(c, m.discoveryState(d)+" "+m.Text("pickerManual")).FontSize(12).TextColor(pal.TextMuted)
	}
	name := pickerRepoName(f.NewRepoName)
	query := f.NewRepoName
	if name != "" {
		query = name
	}
	matches := selectInventory(inv.Repos, inventoryAll, query).rows
	var selected *api.WatchRepo
	for i := range matches {
		if strings.EqualFold(matches[i].Name, name) {
			selected = &matches[i]
			break
		}
	}
	if selected != nil {
		label := m.scanLabel(*selected)
		if issueRepo(*selected) {
			ui.Row(c).FillWidth().Gap(8).Wrap().AlignItems(ui.Center).Children(func() {
				ui.Text(c, label).FontSize(12).Bold().TextColor(pal.Danger)
				if uiButtonSmall(c, m.Text("pickerBlockers"), btnSecondary).Clicked() {
					m.openRepoList(selected.Name)
					m.manualRepoOpen = false
				}
			})
		} else {
			ui.Text(c, label).FontSize(12).TextColor(pal.TextMuted)
		}
		// An exact match may still be a prefix of the intended repository.
		matches = slices.DeleteFunc(matches, func(r api.WatchRepo) bool { return strings.EqualFold(r.Name, name) })
	} else if name != "" && inv.State == "complete" {
		ui.Text(c, m.Text("discovery_not_attempted")).FontSize(12).TextColor(pal.TextMuted)
	}
	if len(matches) == 0 {
		return
	}
	const maxChoices = 5
	ui.Row(c).FillWidth().Wrap().Gap(5).Children(func() {
		for _, repo := range matches[:min(len(matches), maxChoices)] {
			if uiButtonSmall(c, repo.Name, btnSecondary).Key("candidate:" + store.RepoKey(repo.Name)).Clicked() {
				f.NewRepoName = repo.Name
				m.cfgEditRev++
			}
		}
	})
	if len(matches) > maxChoices {
		ui.Text(c, fmt.Sprintf(m.Text("pickerLimit"), maxChoices)).FontSize(12).TextColor(pal.TextMuted)
	}
}

func (m *Model) addRepository(c *ui.Context, pal palette) {
	m.addRepositoryWith(c, pal, m.discoverySnapshot(), nil)
}

func (m *Model) addRepositoryWith(c *ui.Context, pal palette, d discoveryRead, shownAccess map[string]bool) {
	if !m.manualRepoOpen {
		return
	}
	f := &m.cfgForm
	ui.Column(c).Key("repo-picker").FillWidth().Padding(12, 14, 12, 14).Gap(8).Draw(func(p *ui.Painter, r ui.Rect) { drawPanel(p, r, pal.SurfaceMuted, pal.Border) }).Children(func() {
		if uiField(c, m.Text("pickerInput"), &f.NewRepoName, "owner/repo").Changed() {
			m.cfgEditRev++
		}
		m.repositoryCandidates(c, pal, d)
		name := pickerRepoName(f.NewRepoName)
		ids := store.RepoIndices(store.Config{Repos: f.Repos}, name)
		existing := name != "" && len(ids) > 0
		if name != "" {
			label := name
			if len(ids) > 1 {
				label += " · " + m.Text("discovery_config_conflict")
			} else if existing {
				label += " · " + m.Text("discoveryExisting")
			}
			ui.Text(c, label).FontSize(12).Bold().TextColor(pal.Accent)
			revSynced := d.inventory.ConfigRevision == "" || d.inventory.ConfigRevision == m.cfgRevision
			if !d.updating && d.err == nil && revSynced && d.inventory.Login != "" && !shownAccess[store.RepoKey(name)] {
				var selected *api.WatchRepo
				for i := range d.inventory.Repos {
					if strings.EqualFold(d.inventory.Repos[i].Name, name) {
						selected = &d.inventory.Repos[i]
						break
					}
				}
				if selected != nil && repoHasAccessIssue(*selected) {
					kind := inviteHelperNoAccess
					if repoHasPendingInvite(*selected) {
						kind = inviteHelperPending
					}
					m.repoInviteHelper(c, pal, name, d.inventory.Login, kind)
				} else if selected == nil && d.inventory.State == "complete" {
					m.repoInviteHelper(c, pal, name, d.inventory.Login, inviteHelperUnlisted)
				}
			}
		} else if strings.TrimSpace(f.NewRepoName) != "" {
			ui.Text(c, m.Text("pickerInvalid")).FontSize(12).TextColor(pal.Danger)
		}
		if !existing {
			before := f.NewRepoMode
			ui.Row(c).FillWidth().Wrap().Gap(8).AlignItems(ui.Center).Children(func() {
				m.repoWatchSelector(c, pal, &f.NewRepoMode, "repo-add-mode")
			})
			if name != "" {
				reason := m.inheritedRepoReason(name)
				if reason == "owner_unconfigured" && f.NewRepoMode != 1 && uiButtonSmall(c, m.Text("discoverySetAlways"), btnSecondary).Clicked() {
					f.NewRepoMode = 1
				}
				mode := repoWatchModeAt(f.NewRepoMode)
				m.showRepoWatchImpact(c, pal, name, mode, reason)
				ui.Text(c, m.Text("pickerRepoOnly")).FontSize(12).TextColor(pal.TextMuted)
			}
			if before != f.NewRepoMode {
				m.cfgEditRev++
			}
		}
		m.pickerScope(c, pal, "")
		if name != "" && !existing {
			sources := m.copyableRepoSources(name)
			ui.Column(c).FillWidth().Gap(5).Children(func() {
				if uiButtonSmall(c, m.Text("pickerCopyToggle"), btnSecondary).Clicked() {
					m.repoCopyOpen = !m.repoCopyOpen
				}
				if !m.repoCopyOpen {
					return
				}
				if len(sources) == 0 {
					ui.Text(c, m.Text("pickerCopyEmpty")).FontSize(12).TextColor(pal.TextMuted)
					return
				}
				ui.Text(c, m.Text("pickerCopyHint")).FontSize(12).TextColor(pal.TextMuted)
				ui.Row(c).FillWidth().Wrap().Gap(5).Children(func() {
					for _, src := range sources {
						src := src
						if uiButtonSmall(c, src.Name, btnSecondary).Key("copy-src:" + store.RepoKey(src.Name)).Clicked() {
							if err := m.addRepoFromSource(src); err != nil {
								_ = m.record(err)
							}
						}
					}
				})
			})
		}
		ui.Row(c).FillWidth().Wrap().Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Spacer(c)
			if uiButtonSmall(c, m.Text("cancel"), btnSecondary).Clicked() {
				m.manualRepoOpen = false
				m.repoCopyOpen = false
				f.NewRepoName, f.NewRepoMode = "", 0
				m.cfgEditRev++
			}
			label := m.Text("cfgAddRepo")
			if existing {
				label = m.Text("pickerLocate")
			}
			disabled := name == ""
			variant := btnPrimary
			if disabled {
				variant = btnSecondary
			}
			if uiButtonSmall(c, label, variant).Disabled(disabled).Clicked() {
				if err := m.addRepoDraft(); err != nil {
					_ = m.record(err)
				} else {
					m.openRepoList(name)
				}
			}
		})
	})
}
