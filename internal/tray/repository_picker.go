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
}

func (m *Model) repoScopeSummary() string {
	f := &m.cfgForm
	who := m.Text([]string{"whoMine", "whoReq", "whoAll"}[f.WatchWhoIdx])
	authors := splitCSV(f.WatchAuthors)
	roles := strings.Join(authors, ", ")
	var unknown []string
	for _, a := range authors {
		if !store.IsGitHubAuthorRole(a) {
			unknown = append(unknown, a)
		}
	}
	note := ""
	switch {
	case len(unknown) > 0:
		note = fmt.Sprintf(m.Text("pickerRoleUnknown"), strings.Join(unknown, ", "))
	case len(authors) == 0:
		roles = m.Text("repoRolesEmpty")
	case f.usesDefaultAuthors():
		roles = m.Text("pickerRoleDefault") + " · " + roles
		if whoValues[f.WatchWhoIdx] == "all" && !hasCSVRole(f.WatchAuthors, "CONTRIBUTOR") {
			note = m.Text("pickerDefaultFilter")
		}
	}
	result := fmt.Sprintf(m.Text("pickerIntersection"), who, roles)
	if note != "" {
		result += "\n" + note
	}
	return result
}

func (m *Model) pickerScope(c *ui.Context, pal palette) {
	ui.Text(c, m.repoScopeSummary()).FontSize(12).TextColor(pal.TextMuted)
	if uiButtonSmall(c, m.Text("pickerEditScope"), btnSecondary).Clicked() {
		m.repoTab = reposScope
	}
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
				f.NewRepoPath = ""
				m.cfgEditRev++
			}
		}
	})
	if len(matches) > maxChoices {
		ui.Text(c, fmt.Sprintf(m.Text("pickerLimit"), maxChoices)).FontSize(12).TextColor(pal.TextMuted)
	}
}

func (m *Model) addRepository(c *ui.Context, pal palette) {
	if !m.manualRepoOpen {
		return
	}
	f := &m.cfgForm
	ui.Column(c).Key("repo-picker").FillWidth().Padding(12, 14, 12, 14).Gap(8).Draw(func(p *ui.Painter, r ui.Rect) { drawPanel(p, r, pal.SurfaceMuted, pal.Border) }).Children(func() {
		previous := pickerRepoName(f.NewRepoName)
		if uiField(c, m.Text("pickerInput"), &f.NewRepoName, "owner/repo").Changed() {
			if !strings.EqualFold(previous, pickerRepoName(f.NewRepoName)) {
				f.NewRepoPath = ""
			}
			m.cfgEditRev++
		}
		m.repositoryCandidates(c, pal, m.discoverySnapshot())
		name := pickerRepoName(f.NewRepoName)
		existing := name != "" && len(store.RepoIndices(store.Config{Repos: f.Repos}, name)) > 0
		if name != "" {
			ui.Text(c, name+" · "+m.Text("discoveryAfter")+": "+m.newRepoEffect(name)).FontSize(12).Bold().TextColor(pal.Accent)
		} else if strings.ContainsAny(f.NewRepoName, "/:#") {
			ui.Text(c, m.Text("pickerInvalid")).FontSize(12).TextColor(pal.Danger)
		}
		if !existing {
			before := f.NewRepoMode
			uiSegmented(c, &f.NewRepoMode, []string{m.Text("repoWatchInherit"), m.Text("repoWatchInclude"), m.Text("repoWatchExclude")}, "repo-add-mode")
			if before != f.NewRepoMode {
				m.cfgEditRev++
			}
		}
		needsPath := name != "" && !existing && f.newRepoNeedsPath(name)
		if needsPath {
			ui.Row(c).FillWidth().Gap(8).AlignItems(ui.End).Wrap().Children(func() {
				if uiField(c, m.Text("cfgRepoPath"), &f.NewRepoPath, m.Text("cfgRepoPath")).Changed() {
					m.cfgEditRev++
				}
				m.browseRepository(c, name, f.NewRepoPath, true)
			})
			ui.Text(c, m.Text("pickerPathOnly")).FontSize(12).TextColor(pal.TextMuted)
			m.repoPathNotice(c, pal, name, f.NewRepoPath)
		}
		m.pickerScope(c, pal)
		ui.Row(c).FillWidth().Wrap().Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Spacer(c)
			if uiButtonSmall(c, m.Text("cancel"), btnSecondary).Clicked() {
				m.manualRepoOpen = false
				f.NewRepoName, f.NewRepoPath, f.NewRepoMode = "", "", 0
				m.cfgEditRev++
			}
			label := m.Text("cfgAddRepo")
			if existing {
				label = m.Text("pickerLocate")
			}
			disabled := name == "" || needsPath && strings.TrimSpace(f.NewRepoPath) == ""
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

func (f configForm) newRepoNeedsPath(name string) bool {
	return f.NewRepoMode == 1 && f.repoNeedsPath(store.RepoConfig{Name: name, WatchMode: store.RepoWatchInclude})
}
