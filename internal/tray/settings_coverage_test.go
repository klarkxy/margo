package tray

import (
	"fmt"
	"path"
	"reflect"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/store"
)

// Walk types even for nil pointers and empty collections. Keep the fake
// client's scalar values as independent evidence of the UI's field bindings.
// Lists of strings have one control. Collections of records have one editor
// per field, represented by the first row (or the sole model in the fixture).
func settingsConfigFields(t *testing.T, cfg store.Config) map[string]reflect.Value {
	t.Helper()
	fields := make(map[string]reflect.Value)
	var walk func(reflect.Value, string)
	walk = func(v reflect.Value, path string) {
		for v.Kind() == reflect.Pointer {
			if v.IsNil() {
				v = reflect.Zero(v.Type().Elem())
			} else {
				v = v.Elem()
			}
		}
		typ := v.Type()
		switch v.Kind() {
		case reflect.Struct:
			for i := range typ.NumField() {
				f := typ.Field(i)
				if !f.IsExported() {
					continue
				}
				name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
				if name == "-" {
					continue
				}
				if name == "" && f.Anonymous {
					walk(v.Field(i), path)
					continue
				}
				if name == "" {
					name = f.Name
				}
				if path != "" {
					name = path + "." + name
				}
				walk(v.Field(i), name)
			}
			return
		case reflect.Map, reflect.Array, reflect.Slice:
			elem := typ.Elem()
			for elem.Kind() == reflect.Pointer {
				elem = elem.Elem()
			}
			if elem.Kind() == reflect.Struct {
				row := reflect.Zero(elem)
				if v.Kind() == reflect.Map {
					if v.Len() > 1 {
						t.Errorf("settingsConfigFields: map %q has %d entries; expected at most 1 for deterministic sampling", path, v.Len())
					} else if v.Len() == 1 {
						row = v.MapIndex(v.MapKeys()[0])
					}
					walk(row, path+"[*]")
				} else {
					if v.Len() > 0 {
						row = v.Index(0)
					}
					walk(row, path+"[]")
				}
				return
			}
		}
		if _, exists := fields[path]; exists {
			t.Errorf("ambiguous store.Config JSON path %q", path)
		}
		fields[path] = v
	}
	walk(reflect.ValueOf(cfg), "")
	return fields
}

// A section identifies the canonical inline editor. A button identifies a
// dialog opened from that section. The repository detail is a separate scope.
// Setup and search reuse sections, and one-off PR overrides are not Config.
type settingsEditorSpec struct {
	section, button string
	fields          []settingsControlSpec
}

type settingsControlSpec struct {
	path, label string
}

// Use sequences, not a path-keyed map: two owners for one path must be visible.
// Labels are accessibility keys, not search terms or explanatory captions.
var settingsEditorSpecs = []settingsEditorSpec{
	{"schedule", "", []settingsControlSpec{{"watch.include_forks", "repo.forks"}}},
	{"addTarget", "repo.add", []settingsControlSpec{{"repos[].name", "repo.target"}}},
	{"owner", "", []settingsControlSpec{
		{"watch.owners", "repo.discoverOwner"},
		{"owners[].include_forks", "repo.forks"},
		{"owners[].auto_review", "repo.autoReview"},
		{"owners[].model", "field.model"},
		{"owners[].effort", "field.effort"},
		{"owners[].intensity", "field.intensity"},
		{"owners[].plan", "field.plan"},
		{"owners[].timeout", "field.timeout"},
		{"owners[].idle_timeout", "field.idle"},
		{"owners[].max_lines", "field.lines"},
		{"owners[].inline_min_severity", "field.threshold"},
		{"owners[].language", "field.lang"},
		{"owners[].tokens_per_day", "field.tokens"},
		{"owners[].auto_post", "field.auto"},
		{"owners[].generated_globs", "field.globs"},
	}},
	{"rules", "rule.add", []settingsControlSpec{
		{"routes[].name", "rule.name"},
		{"routes[].repos", "rule.repos"},
		{"routes[].authors", "rule.authors"},
		{"routes[].who", "rule.who"},
		{"routes[].action", "rule.action"},
		{"routes[].auto_post", "field.auto"},
		{"routes[].model", "field.model"},
		{"routes[].effort", "field.effort"},
		{"routes[].intensity", "field.intensity"},
		{"routes[].plan", "field.plan"},
		{"routes[].timeout", "field.timeout"},
	}},
	{"authors", "rule.addPerson", []settingsControlSpec{
		{"people[].login", "rule.author"},
		{"people[].model", "field.model"},
		{"people[].effort", "field.effort"},
	}},
	{"defaultModel", "", []settingsControlSpec{
		{"model", "field.model"},
	}},
	{"models", "model.new", []settingsControlSpec{
		{"providers[].name", "model.name"},
		{"providers[].protocol", "model.protocol"},
		{"providers[].base_url", "model.url"},
		{"providers[].api_key_env", "model.env"},
	}},
	{"models", "model.newPool", []settingsControlSpec{
		{"pools[*].strategy", "model.strategy"},
		{"pools[*].models", "model.members"},
		{"pools[*].effort", "field.effort"},
		{"pools[*].idle_timeout", "field.idle"},
		{"pools[*].overflow", "model.overflow"},
	}},
	{"models", "common.add", []settingsControlSpec{
		{"models[*].protocol", "model.protocol"},
		{"models[*].effort", "field.effort"},
		{"models[*].idle_timeout", "field.idle"},
		{"models[*].max_pr_concurrency", "model.prConcurrency"},
		{"models[*].max_concurrency", "model.concurrency"},
	}},
	{"review", "", []settingsControlSpec{
		{"effort", "field.effort"},
		{"intensity", "field.intensity"},
		{"plan", "field.plan"},
		{"language", "field.lang"},
		{"max_lines", "field.lines"},
		{"timeout", "field.timeout"},
	}},
	{"schedule", "", []settingsControlSpec{
		{"watch.interval", "set.interval"},
		{"watch.debounce", "set.debounce"},
		{"concurrency", "set.concurrent"},
		{"watch.wait_for_checks", "set.ci"},
		{"watch.followup", "set.follow"},
	}},
	{"post", "", []settingsControlSpec{
		{"watch.auto_post", "field.auto"},
		{"inline_min_severity", "field.threshold"},
		{"labels.approved", "set.approved"},
		{"labels.changes_requested", "set.changes"},
		{"labels.needs_decision", "set.decision"},
		{"labels.re_review", "set.reReview"},
		{"labels.reviewer", "set.reviewer"},
	}},
	{"limits", "", []settingsControlSpec{
		{"watch.limits.per_hour", "service.hourStarts"},
		{"watch.limits.per_day", "service.dayStarts"},
		{"watch.limits.tokens_per_day", "field.tokens"},
	}},
	// Managed by dedicated account actions. Never read or submit credentials.
	{"github", "", []settingsControlSpec{
		{"github.user", "gh.switch"},
		{"github.accounts", "gh.import"},
	}},
	{"fs", "", []settingsControlSpec{
		{"fs.backend", "set.backend"},
		{"fs.layerfs.root", "set.layerfs.root"},
		{"fs.layerfs.wsl_distro", "set.layerfs.wsl_distro"},
		{"fs.layerfs.sync_timeout", "set.layerfs.sync_timeout"},
		{"fs.layerfs.call_timeout", "set.layerfs.call_timeout"},
	}},
	{"fs", "set.layerfs.edit", []settingsControlSpec{
		{"fs.layerfs.command", "set.layerfs.command"},
		{"fs.layerfs.args", "set.layerfs.arg"},
	}},
	{"advanced", "", []settingsControlSpec{
		{"survey_turns.first_reminder", "set.surveyFirst"},
		{"survey_turns.second_reminder", "set.surveySecond"},
		{"survey_turns.max", "set.surveyMax"},
		{"reviewer_turns.first_reminder", "set.reviewerFirst"},
		{"reviewer_turns.interval", "set.reviewerInterval"},
		{"idle_timeout", "field.idle"},
		{"generated_globs", "field.globs"},
		{"conservative_filter", "set.filter"},
		{"worker_concurrency", "set.workers"},
		{"watch.max_retries", "set.retries"},
		{"watch.job_timeout", "set.jobTimeout"},
		{"process_priority", "set.priority"},
		{"logs.keep_days", "set.keep"},
		{"logs.debug", "set.debug"},
		{"logs.max_debug_runs", "set.debugRuns"},
	}},
	{"repository", "", []settingsControlSpec{
		{"repos[].watch_mode", "repo.mode"},
		{"repos[].auto_review", "repo.autoReview"},
		{"repos[].model", "field.model"},
		{"repos[].effort", "field.effort"},
		{"repos[].intensity", "field.intensity"},
		{"repos[].plan", "field.plan"},
		{"repos[].timeout", "field.timeout"},
		{"repos[].idle_timeout", "field.idle"},
		{"repos[].max_lines", "field.lines"},
		{"repos[].inline_min_severity", "field.threshold"},
		{"repos[].language", "field.lang"},
		{"repos[].tokens_per_day", "field.tokens"},
		{"repos[].auto_post", "field.auto"},
		{"repos[].generated_globs", "field.globs"},
	}},
}

var settingsCoverageExceptions = map[string]string{
	"owners[].name":  "The add-target dialog accepts both owner and repository names. The selected owner is immutable.",
	"repos[].watch":  "RepoConfig.SetWatchMode maintains the legacy flag together with watch_mode",
	"watch.who":      "LegacyWatchRule migrates the selector to routes[].who",
	"watch.authors":  "LegacyWatchRule migrates roles to routes[].authors, invalid roles require repair",
	"watch.max_jobs": "Deprecated and ignored by the scheduler, concurrency limits active reviews",
}

func TestSettingsCoverageSchema(t *testing.T) {
	paths := settingsConfigFields(t, store.Config{})
	owners := make(map[string]string)
	claim := func(path, owner string) {
		t.Helper()
		if _, ok := paths[path]; !ok {
			t.Errorf("%s claims unknown or removed store.Config field %q", owner, path)
		}
		if prev, ok := owners[path]; ok {
			t.Errorf("%s has duplicate owners %q and %q", path, prev, owner)
		}
		owners[path] = owner
	}
	for path, reason := range settingsCoverageExceptions {
		if strings.TrimSpace(reason) == "" {
			t.Errorf("%s needs a specific exemption reason", path)
		}
		claim(path, "exempt: "+reason)
	}
	seen := map[string]string{}
	// Companion PR #519 adds per-model bounds controls; reserve their paths
	// and control IDs separately so they are checked for duplicates without
	// being counted as verified editor bindings in this branch.
	reserved := map[string]string{
		"models[*].context_window": "models/common.add/model.contextWindow",
		"models[*].max_output":     "models/common.add/model.maxOutput",
	}
	for p, control := range reserved {
		if prev, ok := seen[control]; ok {
			t.Errorf("%s and %s reuse the same control %q", prev, p, control)
		}
		seen[control] = p
		claim(p, "reserved: "+control)
	}
	for _, editor := range settingsEditorSpecs {
		for _, field := range editor.fields {
			if _, ok := catalog[field.label]; !ok {
				t.Errorf("%s has unregistered control label %q", field.path, field.label)
			}
			control := path.Join(editor.section, editor.button, field.label)
			if prev, ok := seen[control]; ok {
				t.Errorf("%s and %s reuse the same control %q", prev, field.path, control)
			}
			seen[control] = field.path
			claim(field.path, control)
		}
	}
	for path := range paths {
		if _, ok := owners[path]; !ok {
			t.Errorf("uncovered store.Config field %q: add its editor or document an explicit exemption", path)
		}
	}
	verifiedBindings := len(owners) - len(settingsCoverageExceptions) - len(reserved)
	t.Logf("%d persisted paths, %d verified editor bindings, %d reserved companion bindings, %d compatibility exemptions", len(paths), verifiedBindings, len(reserved), len(settingsCoverageExceptions))
}

// Ignore static captions, summary rows and shortcuts. Radio groups and token
// inputs each expose one named control independently of their option count.
func (f settingsControlSpec) find(a *App, nodes []ui.AccessInfo) []ui.AccessInfo {
	label := a.T(f.label)
	if f.path == "fs.layerfs.args" {
		label = a.Tf(f.label, 1)
	}
	var found []ui.AccessInfo
	for _, n := range nodes {
		if n.Name != label {
			continue
		}
		switch n.Role {
		case ui.RoleTextField, ui.RoleComboBox, ui.RolePopUpButton, ui.RoleRadioGroup, ui.RoleSwitch, ui.RoleCheckBox:
			found = append(found, n)
		case ui.RoleButton:
			if strings.HasPrefix(f.path, "github.") {
				found = append(found, n)
			}
		}
	}
	return found
}

func (e settingsEditorSpec) check(t *testing.T, a *App, nodes []ui.AccessInfo, want int, values map[string]reflect.Value) {
	t.Helper()
	for _, field := range e.fields {
		found := field.find(a, nodes)
		if values != nil && field.path == "providers[].name" {
			// Only the add dialog can set the provider's credential identity.
			if len(found) > 0 {
				t.Error("existing provider name must not be editable")
			}
			continue
		}
		if len(found) != want {
			t.Errorf("%s (%s): found %d editor controls, want %d", field.path, field.label, len(found), want)
		}
		if len(found) != 1 || want == 0 {
			continue
		}
		n := found[0]
		if n.Disabled || n.ReadOnly {
			t.Errorf("%s (%s) cannot be edited", field.path, field.label)
		}
		if field.path == "fs.layerfs.command" || field.path == "fs.layerfs.args" {
			if !n.Password {
				t.Errorf("%s must be masked when the program editor opens", field.path)
			}
			continue
		}
		// Check actual values, not placeholders. New-record dialogs have no
		// saved row, and localized choices and lists have custom presentations.
		value, ok := values[field.path]
		if !ok {
			continue
		}
		switch n.Role {
		case ui.RoleTextField, ui.RoleComboBox:
			switch value.Kind() {
			case reflect.String, reflect.Int, reflect.Int64:
				if !value.IsZero() && n.Value != fmt.Sprint(value.Interface()) {
					t.Errorf("%s (%s) value = %q, want %v", field.path, field.label, n.Value, value.Interface())
				}
			}
		case ui.RoleSwitch, ui.RoleCheckBox:
			if value.Kind() == reflect.Bool && n.Checked != value.Bool() {
				t.Errorf("%s checked = %t, want %t", field.path, n.Checked, value.Bool())
			}
		}
	}
}

func TestSettingsCoverageEditors(t *testing.T) {
	for _, lang := range []string{"zh", "en", "ja"} {
		t.Run(lang, func(t *testing.T) { checkSettingsEditors(t, lang) })
	}
}

// Visit all sections, including local preferences, to catch a second copy
// of an inline control or a dedicated dialog in another section.
func checkSettingsEditors(t *testing.T, lang string) {
	t.Helper()
	app := newTestApp(sampleClient())
	app.drain()
	local := map[string]bool{"repository": true, "owner": true, "addTarget": true, "rules": true, "authors": true}
	sections := map[string]bool{}
	for _, group := range app.sections() {
		if sections[group.id] {
			t.Errorf("duplicate settings section %q", group.id)
		}
		sections[group.id] = true
		t.Run(group.id, func(t *testing.T) {
			a, tt := settingsCoverageWindow(t, lang, group.id)
			if len(group.fields) > 0 {
				title := a.T(fallback(group.title, "set."+group.id))
				if row, ok := tt.AccessByRole(ui.RoleDisclosure, title); !ok || !row.Expanded || row.Disabled {
					t.Errorf("settings section %q did not expand in place", group.id)
				}
			}
			nodes := tt.AccessAll()
			values := settingsConfigFields(t, a.cfg.base)
			for _, e := range settingsEditorSpecs {
				if local[e.section] {
					continue
				}
				if e.button != "" {
					if e.section == group.id {
						t.Run(e.button, func(t *testing.T) { e.checkDialog(t, a, tt) })
					} else if e.button != "common.add" {
						e.checkNoDialog(t, a, tt)
					}
					continue
				}
				want := 0
				if e.section == group.id {
					want = 1
				}
				e.check(t, a, nodes, want, values)
			}
		})
	}
	for _, e := range settingsEditorSpecs {
		if !local[e.section] {
			if !sections[e.section] {
				t.Errorf("missing settings section %q", e.section)
			}
			continue
		}
		t.Run(e.section, func(t *testing.T) {
			a, tt := settingsCoverageWindow(t, lang, e.section)
			for _, other := range settingsEditorSpecs {
				if other.button != "" && other.section != e.section && (other.section == "rules" || other.section == "authors") {
					other.checkNoDialog(t, a, tt)
				}
			}
			if e.button != "" {
				e.checkDialog(t, a, tt)
			} else {
				e.check(t, a, tt.AccessAll(), 1, settingsConfigFields(t, a.cfg.base))
			}
		})
	}
}

func (e settingsEditorSpec) checkNoDialog(t *testing.T, a *App, tt *ui.Tester) {
	t.Helper()
	if _, ok := tt.AccessByRole(ui.RoleButton, a.T(e.button)); ok {
		t.Errorf("unexpected second %q editor entry outside %s", e.button, e.section)
	}
}

func (e settingsEditorSpec) checkDialog(t *testing.T, a *App, tt *ui.Tester) {
	t.Helper()
	var buttons []ui.AccessInfo
	for _, n := range tt.AccessAll() {
		if n.Role == ui.RoleButton && n.Name == a.T(e.button) {
			buttons = append(buttons, n)
		}
	}
	if len(buttons) != 1 || buttons[0].Disabled || buttons[0].Offscreen {
		t.Fatalf("expected one reachable %q dialog button in %s, found %d", e.button, e.section, len(buttons))
	}
	tt.ClickAt(buttons[0].Bounds.Center())
	tt.Frame()
	settleFrames(tt)
	e.check(t, a, tt.AccessAll(), 1, nil)
	click(t, tt, a.T("common.cancel"))
	settleFrames(tt)

	// The add path proves reachability. Reopen a populated row via the
	// corresponding edit handler to catch misbound, identically typed fields.
	switch e.button {
	case "model.new":
		a.editProvider(0)
	case "model.newPool":
		a.openPool(strings.TrimPrefix(a.cfg.base.Model, "@"))
	case "common.add":
		a.openSingle(a.cfg.base.Repos[0].Model)
	case "rule.add":
		a.editRule(0)
	case "rule.addPerson":
		a.editPerson(0)
	default:
		return
	}
	syncFrame(a, tt)
	settleFrames(tt)
	e.check(t, a, tt.AccessAll(), 1, settingsConfigFields(t, a.cfg.base))
	click(t, tt, a.T("common.cancel"))
	settleFrames(tt)
}

// Give similar-looking inputs different values so swapped or shared pointers
// cannot pass on labels alone. Everything here stays inside the fake client.
func settingsCoverageWindow(t *testing.T, lang, section string) (*App, *ui.Tester) {
	t.Helper()
	f := sampleClient()
	c := &f.config.Config
	c.FS.Backend = "layerfs"
	c.FS.LayerFS.Command = "example-reader"
	c.FS.LayerFS.Args = []string{"--example"}
	c.FS.LayerFS.Root, c.FS.LayerFS.WSLDistro = "example-root", "example-distro"
	c.FS.LayerFS.SyncTimeout, c.FS.LayerFS.CallTimeout = "71s", "19s"
	c.SurveyTurns = store.TurnLimits{FirstReminder: 7, SecondReminder: 15, Max: 24}
	c.ReviewerTurns = store.ReviewerTurns{FirstReminder: 11, Interval: 4}
	c.WorkerConcurrency, c.MaxLines, c.Timeout, c.IdleTimeout = 17, 1200, "28m", "93s"
	c.Logs = store.LogsConfig{KeepDays: 16, MaxDebugRuns: 25, Debug: true}
	c.Labels = store.LabelsConfig{Approved: "approved", ChangesRequested: "changes", NeedsDecision: "decision", ReReview: "again", Reviewer: "reviewer"}
	c.Watch.IncludeForks, c.Watch.MaxRetries, c.Watch.Limits.TokensPerDay = true, new(6), 210000
	repo := &c.Repos[0]
	owner, _, _ := strings.Cut(repo.Name, "/")
	c.Owners = []store.OwnerConfig{{Name: owner, Model: "owner-model", Timeout: "17m", IdleTimeout: "34s", TokensPerDay: 88000}}
	repo.Model, repo.Timeout, repo.IdleTimeout, repo.TokensPerDay = "example-model", "12m", "47s", 31000
	c.Providers[0].APIKeyEnv = "EXAMPLE_MODEL_KEY"
	c.Models = map[string]store.ModelSettings{repo.Model: {ContextWindow: 64000, MaxOutput: 8192, MaxConcurrency: 3, IdleTimeout: "54s"}}
	c.Model = "@example-pool"
	c.Pools = map[string]store.PoolConfig{"example-pool": {Models: []string{repo.Model}, IdleTimeout: "59s", Overflow: true}}
	c.Routes[0].Model, c.Routes[0].Timeout = "rule-model", "21m"
	c.People = []store.PersonConfig{{Login: "other-author", Model: "author-model"}}
	c.GitHub.Accounts = append(c.GitHub.Accounts, "other-reviewer")
	f.auth.Accounts = append(f.auth.Accounts, api.GitHubManagedAccount{Login: "other-reviewer"})
	a := newTestApp(f)
	a.drain()
	t.Cleanup(a.stopAssistantStream)
	a.mu.Lock()
	a.lang = lang
	a.mu.Unlock()
	switch section {
	case "repository", "addTarget":
		a.jumpRepos(repoFilterAll)
	case "owner":
		a.jumpWatchSettings(owner)
	case "authors":
		a.jumpRules(rulesAuthors)
	default:
		a.jumpSettings(section)
	}
	tt := openTester(t, a.View, 1280, 2200, ui.TesterOptions{})
	settleFrames(tt)
	if section == "repository" || section == "owner" {
		if section == "repository" {
			click(t, tt, repo.Name)
		}
		for _, k := range []string{"repo.parameters", "repo.resources"} {
			if row, ok := tt.AccessByRole(ui.RoleDisclosure, a.T(k)); ok && !row.Expanded {
				click(t, tt, a.T(k))
			}
		}
		settleFrames(tt)
	}
	t.Cleanup(func() {
		if a.cfg.dirty() || f.called("save config") {
			t.Errorf("inspecting %s changed the configuration", section)
		}
	})
	return a, tt
}
