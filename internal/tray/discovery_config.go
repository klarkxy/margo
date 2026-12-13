package tray

import (
	"fmt"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/store"
)

// Owner separators belong to this editor only. Config files contain one
// login per element; generic route and author CSV syntax is not changed.
func parseWatchOwners(raw string) (owners, duplicates []string, err error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil, nil
	}
	normalized := strings.NewReplacer("\r\n", ",", "\n", ",", "\r", ",", "，", ",").Replace(raw)
	seen := map[string]bool{}
	for i, s := range strings.Split(normalized, ",") {
		login := strings.TrimSpace(s)
		if strings.HasPrefix(login, "@") {
			return nil, nil, fmt.Errorf("watch.owners[%d]: remove the @ prefix", i)
		}
		if !store.ValidOwner(login) {
			return nil, nil, fmt.Errorf("watch.owners[%d]: expected one GitHub login", i)
		}
		key := strings.ToLower(login)
		if seen[key] {
			duplicates = append(duplicates, login)
			continue
		}
		seen[key] = true
		owners = append(owners, login)
	}
	return owners, duplicates, nil
}

func (f configForm) watchInputs(base store.Config) ([]string, []string, error) {
	for _, issue := range store.ConfigIssues(base) {
		if issue.Code == "invalid_owner" && !f.ConfirmOwnerRepair {
			return nil, nil, fieldConfigError("watch.owners", fmt.Errorf("%s: %s", issue.Field, issue.Message))
		}
		if issue.Code == "invalid_role" && !f.ConfirmRoleRepair && !f.UseDefaultAuthors {
			return nil, nil, fieldConfigError("watch.authors", fmt.Errorf("%s: %s", issue.Field, issue.Message))
		}
	}
	owners, _, err := parseWatchOwners(f.WatchOwners)
	if err != nil {
		return nil, nil, fieldConfigError("watch.owners", err)
	}
	if f.UseDefaultAuthors && f.WatchAuthors == strings.Join(store.DefaultWatchAuthors(), ", ") {
		return nil, owners, nil
	}
	authors := []string{}
	for _, role := range splitCSV(f.WatchAuthors) {
		if !store.IsGitHubAuthorRole(role) {
			return nil, nil, fieldConfigError("watch.authors", fmt.Errorf("invalid GitHub role %q", role))
		}
		authors = append(authors, strings.ToUpper(role))
	}
	return authors, owners, nil
}

func (m *Model) ownerField(c *ui.Context, pal palette) {
	f := &m.cfgForm
	ui.Text(c, m.Text("cfgOwners")).FontSize(12).Bold().TextColor(pal.TextMuted)
	if ui.TextAreaBase(c, &f.WatchOwners).FillWidth().Height(52).Padding(8).Background(pal.Surface).Border(1, pal.BorderStrong).Radius(6).Placeholder("org-or-user").FontSize(13).TextColor(pal.Text).Changed() {
		f.ConfirmOwnerRepair = false
		m.markConfigEdited()
	}
	owners, duplicates, err := parseWatchOwners(f.WatchOwners)
	if err != nil {
		ui.Text(c, err.Error()).FontSize(12).TextColor(pal.Danger)
		return
	}
	if len(duplicates) > 0 {
		ui.Text(c, fmt.Sprintf(m.Text("repoOwnerDuplicates"), strings.Join(duplicates, ", "))).FontSize(12).TextColor(pal.TextMuted)
	}
	for _, issue := range store.ConfigIssues(m.cfgBase) {
		if issue.Code == "invalid_owner" && !f.ConfirmOwnerRepair {
			ui.Text(c, fmt.Sprintf("%q → %q", m.cfgBase.Watch.Owners, owners)).FontSize(12).TextColor(pal.Text)
			if uiButtonSmall(c, m.Text("repoConfirmOwners"), btnSecondary).Clicked() {
				f.ConfirmOwnerRepair = true
				m.stageConfigEdit()
			}
			break
		}
	}
}

func (m *Model) roleMode(c *ui.Context, pal palette) {
	f := &m.cfgForm
	ui.Row(c).FillWidth().Gap(6).Wrap().Children(func() {
		if uiButtonChoice(c, m.Text("repoRolesDefault"), f.UseDefaultAuthors).Clicked() {
			f.UseDefaultAuthors = true
			f.WatchAuthors = strings.Join(store.DefaultWatchAuthors(), ", ")
			m.stageConfigEdit()
		}
		if uiButtonChoice(c, m.Text("repoRolesCustom"), !f.UseDefaultAuthors).Clicked() {
			f.UseDefaultAuthors = false
			m.stageConfigEdit()
		}
	})
	if !f.UseDefaultAuthors && len(splitCSV(f.WatchAuthors)) == 0 {
		ui.Text(c, m.Text("repoRolesEmpty")).FontSize(12).TextColor(pal.Danger)
	}
	for _, issue := range store.ConfigIssues(m.cfgBase) {
		if issue.Code == "invalid_role" && !f.UseDefaultAuthors && !f.ConfirmRoleRepair {
			ui.Text(c, fmt.Sprintf("%q → %q", m.cfgBase.Watch.Authors, splitCSV(strings.ToUpper(f.WatchAuthors)))).FontSize(12).TextColor(pal.Text)
			if uiButtonSmall(c, m.Text("repoConfirmRoles"), btnSecondary).Clicked() {
				f.ConfirmRoleRepair = true
				m.stageConfigEdit()
			}
			break
		}
	}
}

func (m *Model) addRepoDraft() error {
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
		if f.newRepoNeedsPath(name) {
			r.Path = strings.TrimSpace(f.NewRepoPath)
		}
		switch f.NewRepoMode {
		case 1:
			r.SetWatchMode(store.RepoWatchInclude)
		case 2:
			r.SetWatchMode(store.RepoWatchExclude)
		}
		if f.repoNeedsPath(r) {
			return fmt.Errorf("%s", m.Text("cfgRepoPathNeeded"))
		}
		f.Repos = append(f.Repos, r)
		m.stageConfigEdit()
	}
	f.NewRepoName, f.NewRepoPath, f.NewRepoMode = "", "", 0
	m.manualRepoOpen = false
	return nil
}

// The selected source for each field is explicit; no first/last winner.
// watch_mode and the legacy watch bit are one logical field.
type repoChoices struct{ Name, Mode, Path, Model, Effort int }

func (m *Model) conflictEditor(c *ui.Context, pal palette, name string, ids []int) func() {
	key := store.RepoKey(name)
	if m.repoChoices == nil {
		m.repoChoices = map[string]*repoChoices{}
	}
	if m.repoChoices[key] == nil {
		m.repoChoices[key] = &repoChoices{}
	}
	choice := m.repoChoices[key]
	var commit func()
	ui.Column(c).Key("conflict:" + key).FillWidth().Padding(12).Gap(7).Background(pal.Surface).Children(func() {
		ui.Text(c, fmt.Sprintf(m.Text("repoDuplicate"), name, ids)).TextColor(pal.Danger).Bold().FontSize(13)
		column := func(label string, selected *int, value func(store.RepoConfig) string) {
			ui.Row(c).FillWidth().Gap(6).Wrap().Children(func() {
				ui.Text(c, label).FontSize(12).TextColor(pal.TextMuted)
				for _, id := range ids {
					if uiButtonChoice(c, fmt.Sprintf("[%d] %q", id, value(m.cfgForm.Repos[id])), *selected == id+1).Clicked() {
						*selected = id + 1
					}
				}
			})
		}
		column("name", &choice.Name, func(r store.RepoConfig) string { return r.Name })
		column("watch", &choice.Mode, func(r store.RepoConfig) string { return r.EffectiveWatchMode() })
		column("path", &choice.Path, func(r store.RepoConfig) string { return r.Path })
		column("model", &choice.Model, func(r store.RepoConfig) string { return r.Model })
		column("effort", &choice.Effort, func(r store.RepoConfig) string { return r.Effort })
		if choice.Name != 0 && choice.Mode != 0 && choice.Path != 0 && choice.Model != 0 && choice.Effort != 0 && uiButtonSmall(c, m.Text("repoResolve"), btnPrimary).Clicked() {
			commit = func() { m.resolveRepoConflict(ids, *choice) }
		}
	})
	return commit
}

func (m *Model) resolveRepoConflict(ids []int, choice repoChoices) {
	repos := m.cfgForm.Repos
	r := store.RepoConfig{Name: repos[choice.Name-1].Name, Path: repos[choice.Path-1].Path, Model: repos[choice.Model-1].Model, Effort: repos[choice.Effort-1].Effort}
	r.SetWatchMode(repos[choice.Mode-1].EffectiveWatchMode())
	repos[ids[0]] = r
	for i := len(ids) - 1; i > 0; i-- {
		repos = append(repos[:ids[i]], repos[ids[i]+1:]...)
	}
	m.cfgForm.Repos = repos
	m.repoChoices = nil
	m.stageConfigEdit()
}
