package tray

import (
	"fmt"
	"slices"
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
		if !store.ValidOwner(login) {
			// Retain valid logins on either side of an incomplete token for
			// the path hint only. watchInputs still rejects the entire write.
			if err == nil {
				err = fmt.Errorf("watch.owners[%d]: expected one GitHub login", i)
				if strings.HasPrefix(login, "@") {
					err = fmt.Errorf("watch.owners[%d]: remove the @ prefix", i)
				}
			}
			continue
		}
		key := strings.ToLower(login)
		if seen[key] {
			duplicates = append(duplicates, login)
			continue
		}
		seen[key] = true
		owners = append(owners, login)
	}
	return owners, duplicates, err
}

// Chips edit membership, not the explicit mode choice. Restoring all the
// default roles by chip should inherit again unless Custom was selected.
func (f configForm) usesDefaultAuthors() bool {
	return f.UseDefaultAuthors && !watchAuthorsCustomized(f.WatchAuthors)
}

func (f configForm) watchInputs(base store.Config) ([]string, []string, error) {
	for _, issue := range store.ConfigIssues(base) {
		if issue.Code == "invalid_owner" && !f.ConfirmOwnerRepair {
			return nil, nil, fieldConfigError("watch.owners", fmt.Errorf("%s: %s", issue.Field, issue.Message))
		}
		if issue.Code == "invalid_role" && !f.ConfirmRoleRepair {
			return nil, nil, fieldConfigError("watch.authors", fmt.Errorf("%s: %s", issue.Field, issue.Message))
		}
	}
	owners, _, err := parseWatchOwners(f.WatchOwners)
	if err != nil {
		return nil, nil, fieldConfigError("watch.owners", err)
	}
	// Validate before restoring any original representation, and never
	// restore malformed literals over an explicitly confirmed repair.
	if !f.ConfirmOwnerRepair && f.WatchOwners == strings.Join(base.Watch.Owners, ", ") {
		owners = slices.Clone(base.Watch.Owners)
	}
	if f.usesDefaultAuthors() {
		return nil, owners, nil
	}
	authors, invalid := parseAuthorRoles(f.WatchAuthors)
	if invalid != "" {
		return nil, nil, fieldConfigError("watch.authors", fmt.Errorf("invalid GitHub role %q", invalid))
	}
	if !f.ConfirmRoleRepair && base.Watch.Authors != nil &&
		normalizeCSVRoles(f.WatchAuthors) == normalizeCSVRoles(strings.Join(base.Watch.Authors, ", ")) {
		authors = slices.Clone(base.Watch.Authors)
	}
	return authors, owners, nil
}

// A custom empty list is deny-all; nil is reserved for the default roles.
func parseAuthorRoles(raw string) ([]string, string) {
	authors := []string{}
	for _, role := range splitCSV(raw) {
		if !store.IsGitHubAuthorRole(role) {
			return nil, role
		}
		authors = append(authors, strings.ToUpper(role))
	}
	return authors, ""
}

func (m *Model) ownerField(c *ui.Context, pal palette) {
	f := &m.cfgForm
	ui.Text(c, m.Text("cfgOwners")).FontSize(12).Bold().TextColor(pal.TextMuted)
	if ui.TextAreaBase(c, &f.WatchOwners).FillWidth().Height(52).Padding(8).Background(pal.Surface).Border(1, pal.BorderStrong).Radius(6).Placeholder("org-or-user").FontSize(13).TextColor(pal.Text).Changed() {
		f.ConfirmOwnerRepair = false
		m.stageConfigEdit()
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
		if uiButtonChoice(c, m.Text("repoRolesDefault"), f.usesDefaultAuthors()).Clicked() {
			f.ConfirmRoleRepair = false
			m.advRepoRulesOpen = true // Keep any pending repair confirmation visible.
			f.UseDefaultAuthors = true
			f.WatchAuthors = strings.Join(store.DefaultWatchAuthors(), ", ")
			m.stageConfigEdit()
		}
		if uiButtonChoice(c, m.Text("repoRolesCustom"), !f.usesDefaultAuthors()).Clicked() {
			f.ConfirmRoleRepair = false
			f.UseDefaultAuthors = false
			m.stageConfigEdit()
		}
	})
	roles, invalid := parseAuthorRoles(f.WatchAuthors)
	if invalid != "" {
		ui.Text(c, fmt.Sprintf(m.Text("repoInvalidRole"), invalid)).FontSize(12).TextColor(pal.Danger)
		return
	}
	if !f.usesDefaultAuthors() && len(roles) == 0 {
		ui.Text(c, m.Text("repoRolesEmpty")).FontSize(12).TextColor(pal.Danger)
	}
	for _, issue := range store.ConfigIssues(m.cfgBase) {
		if issue.Code == "invalid_role" && !f.ConfirmRoleRepair {
			ui.Text(c, fmt.Sprintf("%q → %q", m.cfgBase.Watch.Authors, roles)).FontSize(12).TextColor(pal.Text)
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
		switch f.NewRepoMode {
		case 1:
			r.SetWatchMode(store.RepoWatchInclude)
		case 2:
			r.SetWatchMode(store.RepoWatchExclude)
		}
		f.Repos = append(f.Repos, r)
		m.stageConfigEdit()
	}
	f.NewRepoName, f.NewRepoMode = "", 0
	m.manualRepoOpen = false
	return nil
}

// The selected source for each field is explicit; no first/last winner.
// watch_mode and the legacy watch bit are one logical field.
type repoChoices struct {
	Name, Mode, Model, Effort                                                                            int
	Intensity, Plan, Timeout, IdleTimeout, Language, TokensPerDay, MaxLines, InlineMinSeverity, AutoPost int
	Rename                                                                                               string
}

func (m *Model) repositoryChoices(key string) *repoChoices {
	if m.repoChoices == nil {
		m.repoChoices = map[string]*repoChoices{}
	}
	if m.repoChoices[key] == nil {
		m.repoChoices[key] = &repoChoices{}
	}
	return m.repoChoices[key]
}

func (m *Model) conflictEditor(c *ui.Context, pal palette, name string, ids []int) func() {
	key := store.RepoKey(name)
	choice := m.repositoryChoices(key)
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
		column("model", &choice.Model, func(r store.RepoConfig) string { return r.Model })
		column("effort", &choice.Effort, func(r store.RepoConfig) string { return r.Effort })
		optionalColumn := func(label string, selected *int, value func(store.RepoConfig) string) {
			first := value(m.cfgForm.Repos[ids[0]])
			differs := false
			for _, id := range ids[1:] {
				if value(m.cfgForm.Repos[id]) != first {
					differs = true
					break
				}
			}
			if !differs {
				*selected = ids[0] + 1
				return
			}
			column(label, selected, value)
		}
		optionalColumn("intensity", &choice.Intensity, func(r store.RepoConfig) string { return r.Intensity })
		optionalColumn("plan", &choice.Plan, func(r store.RepoConfig) string { return r.Plan })
		optionalColumn("timeout", &choice.Timeout, func(r store.RepoConfig) string { return r.Timeout })
		optionalColumn("idle_timeout", &choice.IdleTimeout, func(r store.RepoConfig) string { return r.IdleTimeout })
		optionalColumn("language", &choice.Language, func(r store.RepoConfig) string { return r.Language })
		optionalColumn("tokens_per_day", &choice.TokensPerDay, func(r store.RepoConfig) string {
			if r.TokensPerDay <= 0 {
				return "0"
			}
			return formatEditableTokenBudget(r.TokensPerDay)
		})
		optionalColumn("max_lines", &choice.MaxLines, func(r store.RepoConfig) string { return intToStr(r.MaxLines) })
		optionalColumn("inline_min_severity", &choice.InlineMinSeverity, func(r store.RepoConfig) string { return r.InlineMinSeverity })
		optionalColumn("auto_post", &choice.AutoPost, func(r store.RepoConfig) string {
			if r.AutoPost == nil {
				return "inherit"
			}
			if *r.AutoPost {
				return "true"
			}
			return "false"
		})
		ready := choice.Name != 0 && choice.Mode != 0 && choice.Model != 0 && choice.Effort != 0 &&
			choice.Intensity != 0 && choice.Plan != 0 && choice.Timeout != 0 && choice.IdleTimeout != 0 && choice.Language != 0 && choice.TokensPerDay != 0 && choice.MaxLines != 0 && choice.InlineMinSeverity != 0 && choice.AutoPost != 0
		if ready && uiButtonSmall(c, m.Text("repoResolve"), btnPrimary).Clicked() {
			commit = func() { m.resolveRepoConflict(ids, *choice) }
		}
	})
	return commit
}

func (m *Model) resolveRepoConflict(ids []int, choice repoChoices) {
	repos := m.cfgForm.Repos
	pick := func(sel int) int {
		if sel <= 0 || sel > len(repos) {
			return ids[0]
		}
		return sel - 1
	}
	r := store.RepoConfig{
		Name:              repos[pick(choice.Name)].Name,
		Model:             repos[pick(choice.Model)].Model,
		Effort:            repos[pick(choice.Effort)].Effort,
		Intensity:         repos[pick(choice.Intensity)].Intensity,
		Plan:              repos[pick(choice.Plan)].Plan,
		Timeout:           repos[pick(choice.Timeout)].Timeout,
		IdleTimeout:       repos[pick(choice.IdleTimeout)].IdleTimeout,
		Language:          repos[pick(choice.Language)].Language,
		TokensPerDay:      repos[pick(choice.TokensPerDay)].TokensPerDay,
		MaxLines:          repos[pick(choice.MaxLines)].MaxLines,
		InlineMinSeverity: repos[pick(choice.InlineMinSeverity)].InlineMinSeverity,
		AutoPost:          cloneBoolPtr(repos[pick(choice.AutoPost)].AutoPost),
	}
	r.SetWatchMode(repos[pick(choice.Mode)].EffectiveWatchMode())
	repos[ids[0]] = r
	// The merged row carries the picked value; a pending input for the same
	// repository would otherwise overwrite it on the next projection.
	delete(m.cfgForm.RepoMaxLinesInputs, store.RepoKey(r.Name))
	for i := len(ids) - 1; i > 0; i-- {
		m.deleteRepoRule(ids[i])
	}
	m.stageConfigEdit()
}

// Keep typing separate from the row identity. Mutating its name on each key
// would remount the field, hide the row, or transiently merge two identities.
func (m *Model) repoNameRepair(c *ui.Context, pal palette, idx int) func() {
	f := &m.cfgForm
	key := store.RepoKey(f.Repos[idx].Name)
	choice := m.repositoryChoices(key)
	var stage func()
	ui.Column(c).Key("rename:" + key).FillWidth().Gap(6).Children(func() {
		ui.Text(c, m.Text("repoRenameHint")).FontSize(12).TextColor(pal.TextMuted)
		ui.Row(c).FillWidth().Gap(8).Wrap().AlignItems(ui.Center).Children(func() {
			if uiField(c, "", &choice.Rename, "owner/repo").Changed() {
				m.cfgEditRev++
			}
			name := strings.TrimSpace(choice.Rename)
			if !store.ValidRepoName(name) {
				if name != "" {
					ui.Text(c, m.Text("repoNameInvalid")).FontSize(12).TextColor(pal.Danger)
				}
				return
			}
			if len(store.RepoIndices(store.Config{Repos: f.Repos}, name)) > 0 {
				ui.Text(c, m.Text("repoRenameTaken")).FontSize(12).TextColor(pal.Danger)
				return
			}
			if uiButtonSmall(c, m.Text("repoRename"), btnPrimary).Clicked() {
				stage = func() {
					f.Repos[idx].Name = name
					delete(m.repoChoices, key)
					delete(m.repoMoreOpen, key)
					delete(f.RepoTokenInputs, key)
					delete(f.RepoMaxLinesInputs, key)
					m.clearRepoQuery()
					m.stageConfigEdit()
				}
			}
		})
	})
	return stage
}
