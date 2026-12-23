package tray

import (
	"fmt"
	"slices"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/store"
)

type ownerInputError struct {
	index int
	login string
}

func (e ownerInputError) Error() string {
	if strings.HasPrefix(e.login, "@") {
		return fmt.Sprintf("watch.owners[%d]: remove the @ prefix", e.index)
	}
	return fmt.Sprintf("watch.owners[%d]: expected one GitHub login", e.index)
}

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
			// display. watchInputs still rejects the entire write.
			if err == nil {
				err = ownerInputError{i, login}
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
	ui.Text(c, m.Text("cfgOwners")).FontSize(14).Bold().TextColor(pal.Text)
	ui.Text(c, m.Text("cfgOwnersHint")).FontSize(12).TextColor(pal.TextMuted)
	ownersInput := ui.TextAreaBase(c, &f.WatchOwners).FillWidth().Height(52).Padding(8).Background(pal.Surface).Border(1, pal.BorderStrong).Radius(6).Placeholder("org-or-user").FontSize(13).TextColor(pal.Text)
	m.focusConfigEditor("watch.owners", ownersInput)
	if ownersInput.Changed() {
		f.ConfirmOwnerRepair = false
		m.stageConfigEdit()
	}
	owners, duplicates, err := parseWatchOwners(f.WatchOwners)
	if invalid, ok := err.(ownerInputError); ok {
		key := "sourceInvalid"
		if strings.HasPrefix(invalid.login, "@") {
			key = "sourcePrefix"
		}
		ui.Text(c, fmt.Sprintf(m.Text(key), invalid.index+1, invalid.login)).FontSize(12).TextColor(pal.Danger)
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

func (f configForm) allAuthorsSelected() bool {
	return normalizeCSVRoles(f.WatchAuthors) == normalizeCSVRoles(strings.Join(knownRoles, ", "))
}

func (m *Model) roleMode(c *ui.Context, pal palette) {
	f := &m.cfgForm
	roles, invalid := parseAuthorRoles(f.WatchAuthors)
	isDefault := f.usesDefaultAuthors()
	isNone := !isDefault && invalid == "" && len(roles) == 0
	isAll := !m.customAuthorSelection && invalid == "" && len(roles) >= len(knownRoles)
	for _, role := range knownRoles {
		isAll = isAll && slices.Contains(roles, role)
	}
	isCustom := !isDefault && !isNone && !isAll
	selectRoles := func(raw string, inherit bool) {
		m.customAuthorSelection = false
		f.ConfirmRoleRepair = false
		f.UseDefaultAuthors = inherit
		f.WatchAuthors = raw
		m.stageConfigEdit()
	}
	ui.Row(c).FillWidth().Gap(6).Wrap().Children(func() {
		if uiButtonChoice(c, m.Text("repoRolesDefault"), isDefault).Clicked() && !isDefault {
			selectRoles(strings.Join(store.DefaultWatchAuthors(), ", "), true)
		}
		if uiButtonChoice(c, m.Text("repoRolesAll"), isAll).Clicked() && !isAll {
			selected := slices.DeleteFunc(allDisplayRoles(f.WatchAuthors), func(role string) bool { return !store.IsGitHubAuthorRole(role) })
			selectRoles(strings.Join(selected, ", "), false)
		}
		if uiButtonChoice(c, m.Text("repoRolesCustom"), isCustom).Clicked() && !isCustom {
			if isAll {
				m.customAuthorSelection = true
			} else {
				selectRoles(strings.Join(store.DefaultWatchAuthors(), ", "), false)
			}
		}
		if uiButtonChoice(c, m.Text("repoRolesNone"), isNone).Clicked() && !isNone {
			selectRoles("", false)
		}
	})
	if invalid != "" {
		ui.Text(c, fmt.Sprintf(m.Text("repoInvalidRole"), invalid)).FillWidth().FontSize(12).TextColor(pal.Danger)
		return
	}
	if isNone {
		ui.Text(c, m.Text("repoRolesEmpty")).FillWidth().FontSize(12).TextColor(pal.Danger)
	}
	for _, issue := range store.ConfigIssues(m.cfgBase) {
		if issue.Code == "invalid_role" && !f.ConfirmRoleRepair {
			ui.Text(c, fmt.Sprintf("%q → %q", m.cfgBase.Watch.Authors, roles)).FillWidth().FontSize(12).TextColor(pal.Text)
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
		f.Repos = append(f.Repos, r)
		m.applyRepoWatchMode(&f.Repos[len(f.Repos)-1], f.NewRepoMode)
		if f.Repos[len(f.Repos)-1].EffectiveWatchMode() == store.RepoWatchInclude {
			m.justAddedRepo = name
		}
	}
	f.NewRepoName, f.NewRepoMode = "", 0
	m.manualRepoOpen = false
	m.repoCopyOpen = false
	return nil
}

// The selected source for each field is explicit; no first/last winner.
// watch_mode and the legacy watch bit are one logical field.
// Choices are one-based positions within the candidates for this repository.
type repoChoices struct {
	Name, Mode, Model, Effort                                                                                            int
	Intensity, Plan, Timeout, IdleTimeout, Language, TokensPerDay, MaxLines, InlineMinSeverity, AutoPost, GeneratedGlobs int
	Rename                                                                                                               string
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
		ui.Text(c, m.Text("repoConflictSources")).FontSize(12).TextColor(pal.TextMuted)
		for _, id := range ids {
			candidate := strings.TrimSpace(m.cfgForm.Repos[id].Name)
			if store.LooksLikeLocalPath(candidate) || !store.ValidRepoName(candidate) && strings.ContainsAny(candidate, "/\\:") {
				ui.Text(c, m.Text("repoConflictLocalPath")).FontSize(12).TextColor(pal.Warning)
				break
			}
		}
		column := func(label string, selected *int, value func(store.RepoConfig) string) {
			ui.Row(c).FillWidth().Gap(6).Wrap().Children(func() {
				ui.Text(c, label).FontSize(12).TextColor(pal.TextMuted)
				for pos, id := range ids {
					if uiButtonChoice(c, fmt.Sprintf("[%d] %q", id, value(m.cfgForm.Repos[id])), *selected == pos+1).Clicked() {
						*selected = pos + 1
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
				*selected = 1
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

type repoResolution struct {
	Config  store.RepoConfig
	Sources map[string]int  // field key -> source entry index selected by the user
	Diffs   map[string]bool // fields where conflicting entries differed
}

func (m *Model) roleRepairPending() bool {
	if m.cfgForm.ConfirmRoleRepair {
		return false
	}
	for _, issue := range store.ConfigIssues(m.cfgBase) {
		if issue.Code == "invalid_role" {
			return true
		}
	}
	return false
}

func (m *Model) repoResolutionSummary(res repoResolution) string {
	cfg := res.Config
	pick := func(key string) string {
		if id, ok := res.Sources[key]; ok {
			return fmt.Sprintf(m.Text("repoSourceLabel"), id)
		}
		return ""
	}
	var parts []string
	add := func(key, label, value string) {
		if value == "" {
			if !res.Diffs[key] {
				return
			}
			value = "—"
		}
		if src := pick(key); src != "" {
			parts = append(parts, fmt.Sprintf("%s=%s (%s)", label, value, src))
		} else {
			parts = append(parts, fmt.Sprintf("%s=%s", label, value))
		}
	}
	add("name", m.Text("repoNameLabel"), cfg.Name)
	add("watch", m.Text("repoWatchMode"), m.modeLabel(cfg.EffectiveWatchMode()))
	add("model", m.Text("repoModelLabel"), cfg.Model)
	if cfg.Effort != "" {
		add("effort", m.Text("cfgEffort"), m.effortValueLabel(cfg.Effort))
	}
	if cfg.Intensity != "" {
		add("intensity", m.Text("cfgIntensity"), m.intensityValueLabel(cfg.Intensity))
	}
	if cfg.Plan != "" {
		add("plan", m.Text("cfgPlan"), m.planValueLabel(cfg.Plan))
	}
	add("language", m.Text("cfgLanguage"), cfg.Language)
	add("timeout", m.Text("cfgTimeout"), cfg.Timeout)
	add("idle_timeout", m.Text("qIdleTimeout"), cfg.IdleTimeout)
	if cfg.TokensPerDay > 0 {
		add("tokens_per_day", m.Text("quotaTokensDay"), formatEditableTokenBudget(cfg.TokensPerDay))
	}
	if cfg.MaxLines > 0 {
		add("max_lines", m.Text("qMaxLines"), intToStr(cfg.MaxLines))
	}
	inlineSeverity := cfg.InlineMinSeverity
	if inlineSeverity != "" {
		inlineSeverity = m.inlineMinSeverityLabel(inlineSeverity)
	}
	add("inline_min_severity", m.Text("inlineMinSeverityLabel"), inlineSeverity)
	if cfg.AutoPost != nil {
		val := m.Text("followDefault")
		if *cfg.AutoPost {
			val = m.Text("cfgOn")
		} else {
			val = m.Text("cfgOff")
		}
		add("auto_post", m.Text("repoAutoPostLabel"), val)
	}
	if len(cfg.GeneratedGlobs) > 0 {
		add("generated_globs", m.Text("repoGeneratedGlobsLabel"), strings.Join(cfg.GeneratedGlobs, ", "))
	}
	if len(parts) == 0 {
		return ""
	}
	return m.Text("repoResolvedPending") + ": " + strings.Join(parts, " · ")
}

func (m *Model) resolveRepoConflict(ids []int, choice repoChoices) {
	repos := m.cfgForm.Repos
	pick := func(sel int) int {
		if sel <= 0 || sel > len(ids) {
			return ids[0]
		}
		return ids[sel-1]
	}
	var generatedGlobs []string
	generatedGlobsSource := pick(choice.Name)
	if choice.GeneratedGlobs > 0 {
		generatedGlobsSource = pick(choice.GeneratedGlobs)
		generatedGlobs = slices.Clone(repos[generatedGlobsSource].GeneratedGlobs)
	} else {
		generatedGlobs = slices.Clone(repos[generatedGlobsSource].GeneratedGlobs)
		if len(generatedGlobs) == 0 {
			for _, id := range ids {
				if len(repos[id].GeneratedGlobs) > 0 {
					generatedGlobsSource = id
					generatedGlobs = slices.Clone(repos[id].GeneratedGlobs)
					break
				}
			}
		}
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
		GeneratedGlobs:    generatedGlobs,
	}
	r.SetWatchMode(repos[pick(choice.Mode)].EffectiveWatchMode())
	sources := map[string]int{
		"name": pick(choice.Name), "watch": pick(choice.Mode), "model": pick(choice.Model), "effort": pick(choice.Effort),
		"intensity": pick(choice.Intensity), "plan": pick(choice.Plan), "timeout": pick(choice.Timeout),
		"idle_timeout": pick(choice.IdleTimeout), "language": pick(choice.Language), "tokens_per_day": pick(choice.TokensPerDay),
		"max_lines": pick(choice.MaxLines), "inline_min_severity": pick(choice.InlineMinSeverity),
		"auto_post": pick(choice.AutoPost), "generated_globs": generatedGlobsSource,
	}
	fieldValue := func(id int, key string) string {
		rr := repos[id]
		switch key {
		case "name":
			return rr.Name
		case "watch":
			return rr.EffectiveWatchMode()
		case "model":
			return rr.Model
		case "effort":
			return rr.Effort
		case "intensity":
			return rr.Intensity
		case "plan":
			return rr.Plan
		case "timeout":
			return rr.Timeout
		case "idle_timeout":
			return rr.IdleTimeout
		case "language":
			return rr.Language
		case "tokens_per_day":
			return fmt.Sprintf("%d", rr.TokensPerDay)
		case "max_lines":
			return intToStr(rr.MaxLines)
		case "inline_min_severity":
			return rr.InlineMinSeverity
		case "auto_post":
			if rr.AutoPost == nil {
				return "inherit"
			}
			if *rr.AutoPost {
				return "true"
			}
			return "false"
		case "generated_globs":
			return strings.Join(rr.GeneratedGlobs, ", ")
		}
		return ""
	}
	diffs := map[string]bool{}
	for key := range sources {
		first := fieldValue(ids[0], key)
		for _, id := range ids[1:] {
			if fieldValue(id, key) != first {
				diffs[key] = true
				break
			}
		}
	}
	repos[ids[0]] = r
	// The merged row carries the picked value; a pending input for the same
	// repository would otherwise overwrite it on the next projection.
	delete(m.cfgForm.RepoMaxLinesInputs, store.RepoKey(r.Name))
	for i := len(ids) - 1; i > 0; i-- {
		m.deleteRepoRule(ids[i])
	}
	if m.repoResolutions == nil {
		m.repoResolutions = map[string]repoResolution{}
	}
	m.repoResolutions[store.RepoKey(r.Name)] = repoResolution{Config: store.CloneRepoConfig(r), Sources: sources, Diffs: diffs}
	m.stageConfigEdit()
}

// Keep typing separate from the row identity. Mutating its name on each key
// would remount the field, hide the row, or transiently merge two identities.
func (m *Model) repoNameRepair(c *ui.Context, pal palette, idx int) func() {
	f := &m.cfgForm
	if idx < 0 || idx >= len(f.Repos) {
		return nil
	}
	key := store.RepoKey(f.Repos[idx].Name)
	choice := m.repositoryChoices(key)
	var stage func()
	ui.Column(c).Key("rename:" + key).FillWidth().Gap(6).Children(func() {
		ui.Text(c, m.Text("repoRenameHint")).FontSize(12).TextColor(pal.TextMuted)
		ui.Row(c).FillWidth().Gap(8).Wrap().AlignItems(ui.Center).Children(func() {
			input := uiField(c, "", &choice.Rename, "owner/repo")
			m.focusConfigEditor(fmt.Sprintf("repos[%d].name", idx), input)
			if input.Changed() {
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
					m.moveRepoGroups(key, store.RepoKey(name))
					m.SetExpanded("inventory:"+store.RepoKey(name), true)
					delete(m.repoChoices, key)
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
