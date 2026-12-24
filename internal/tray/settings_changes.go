package tray

import (
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/store"
)

// Temporarily set aside invalid fields in a scratch projection so other
// changes can still be inspected and undone. A preexisting scope problem
// is not itself a new edit. Apply always validates the untouched live draft.
func (m *Model) pendingConfigFields() []string {
	draft, base := m.cfgForm, m.cfgBase
	var invalid []string
	for key := range draft.emptyLimits {
		invalid = append(invalid, key)
	}
	draft.emptyLimits = nil
	for {
		fields, err := draft.changedFields(base)
		if err == nil {
			if len(invalid) == 0 {
				return fields
			}
			fields = append(fields, invalid...)
			slices.Sort(fields)
			return slices.Compact(fields)
		}
		var e *configFieldError
		if !errors.As(err, &e) || slices.Contains(invalid, e.field) {
			return invalid
		}
		switch {
		case e.field == "watch.authors":
			original := newConfigForm(base)
			if draft.WatchAuthors != original.WatchAuthors || draft.UseDefaultAuthors != original.UseDefaultAuthors || draft.ConfirmRoleRepair {
				invalid = append(invalid, e.field)
			}
			base.Watch.Authors = nil
			draft.WatchAuthors = strings.Join(store.DefaultWatchAuthors(), ", ")
			draft.UseDefaultAuthors, draft.ConfirmRoleRepair = true, false
			continue
		case e.field == "watch.owners":
			if draft.WatchOwners != strings.Join(base.Watch.Owners, ", ") || draft.ConfirmOwnerRepair {
				invalid = append(invalid, e.field)
			}
			base.Watch.Owners = nil
			draft.WatchOwners, draft.ConfirmOwnerRepair = "", false
			continue
		case strings.HasPrefix(e.field, "models.") && strings.HasSuffix(e.field, ".max_concurrency"):
			modelKey := strings.TrimSuffix(strings.TrimPrefix(e.field, "models."), ".max_concurrency")
			invalid = append(invalid, e.field)
			draft.ModelConcurrencyInputs = maps.Clone(draft.ModelConcurrencyInputs)
			delete(draft.ModelConcurrencyInputs, modelKey)
			draft.Models = maps.Clone(draft.Models)
			baseVal := base.Models[modelKey].MaxConcurrency
			if cur, ok := draft.Models[modelKey]; ok || baseVal > 0 {
				if draft.Models == nil {
					draft.Models = map[string]store.ModelSettings{}
				}
				cur.MaxConcurrency = baseVal
				if cur == (store.ModelSettings{}) {
					delete(draft.Models, modelKey)
					if len(draft.Models) == 0 {
						draft.Models = nil
					}
				} else {
					draft.Models[modelKey] = cur
				}
			}
			continue
		case strings.HasPrefix(e.field, "repos.") && strings.HasSuffix(e.field, ".tokens_per_day"):
			repoKey := strings.TrimSuffix(strings.TrimPrefix(e.field, "repos."), ".tokens_per_day")
			invalid = append(invalid, e.field)
			draft.RepoTokenInputs = maps.Clone(draft.RepoTokenInputs)
			delete(draft.RepoTokenInputs, repoKey)
			continue
		case strings.HasPrefix(e.field, "repos.") && strings.HasSuffix(e.field, ".max_lines"):
			repoKey := strings.TrimSuffix(strings.TrimPrefix(e.field, "repos."), ".max_lines")
			invalid = append(invalid, e.field)
			draft.RepoMaxLinesInputs = maps.Clone(draft.RepoMaxLinesInputs)
			delete(draft.RepoMaxLinesInputs, repoKey)
			continue
		case strings.HasPrefix(e.field, "repos["):
			if !slices.EqualFunc(draft.Repos, base.Repos, store.EqualRepoConfig) {
				invalid = append(invalid, "repos")
			}
			base.Repos, draft.Repos = nil, nil
			continue
		}
		invalid = append(invalid, e.field)
		switch e.field {
		case "concurrency":
			draft.Concurrency = intToStr(m.cfgBase.Concurrency)
		case "worker_concurrency":
			draft.WorkerConcurrency = intToStr(m.cfgBase.WorkerConcurrency)
		case "watch.limits.per_hour":
			draft.LimitPerHour = intToStr(m.cfgBase.Watch.Limits.PerHour)
		case "watch.limits.per_day":
			draft.LimitPerDay = intToStr(m.cfgBase.Watch.Limits.PerDay)
		case "watch.limits.tokens_per_day":
			draft.LimitTokensPerDay = formatEditableTokenBudget(m.cfgBase.Watch.Limits.TokensPerDay)
		case "watch.max_retries":
			draft.WatchMaxRetries = optIntPtrToStr(m.cfgBase.Watch.MaxRetries)
		case "logs.keep_days":
			draft.LogsKeepDays = intToStr(m.cfgBase.Logs.KeepDays)
		case "max_lines":
			draft.MaxLines = intToStr(m.cfgBase.MaxLines)
		default:
			return invalid
		}
	}
}

type draftChange struct {
	object, title, from, to string
	undo                    func()
}

func (d draftChange) label() string {
	if d.object != "" && d.object != d.title {
		return d.object + " · " + d.title
	}
	return d.title
}

func (m *Model) configChangeObject(key string) string {
	switch key {
	case "model", "models":
		return m.Text("cfgObjectModel")
	case "effort", "plan", "intensity", "timeout", "idle_timeout", "max_lines":
		return m.Text("cfgObjectReview")
	case "concurrency", "worker_concurrency", "watch.interval", "watch.debounce", "watch.job_timeout", "watch.max_retries",
		"watch.limits.per_hour", "watch.limits.per_day", "watch.limits.tokens_per_day", "watch.wait_for_checks":
		return m.Text("subPolling")
	case "inline_min_severity", "watch.auto_post":
		return m.Text("cfgObjectPublish")
	case "watch.owners", "watch.authors", "watch.who":
		return m.Text("cfgReposSec")
	case "providers":
		return m.Text("cfgProvSec")
	case "people":
		return m.Text("cfgPeopleSec")
	case "pools":
		return m.Text("poolsSectionTitle")
	case "routes":
		return m.Text("routesTab")
	case "repos":
		return m.Text("cfgReposSec")
	case "language", "logs.keep_days":
		return m.Text("cfgObjectGeneral")
	default:
		if strings.HasPrefix(key, "models.") {
			return m.Text("cfgObjectModel")
		}
		if strings.HasPrefix(key, "labels.") {
			return m.Text("cfgObjectPublish")
		}
		return m.Text("cfgObjectReview")
	}
}

func (m *Model) configChange(key string, b *configForm) draftChange {
	f := &m.cfgForm
	object := m.configChangeObject(key)
	unset := m.Text("cfgMissing")
	value := func(s string) string {
		if s == "" {
			return unset
		}
		return s
	}
	text := func(label, old string, now *string) draftChange {
		to := value(*now)
		if f.emptyLimits[key] {
			to = m.Text("cfgUnfinished")
		}
		return draftChange{object: object, title: m.Text(label), from: value(old), to: to, undo: func() { *now = old }}
	}
	choice := func(label string, old int, now *int, labels []string) draftChange {
		return draftChange{object: object, title: m.Text(label), from: labels[old], to: labels[*now], undo: func() { *now = old }}
	}
	toggle := func(label string, old bool, now *bool) draftChange {
		show := func(on bool) string {
			if on {
				return m.Text("cfgOn")
			}
			return m.Text("cfgOff")
		}
		return draftChange{object: object, title: m.Text(label), from: show(old), to: show(*now), undo: func() { *now = old }}
	}
	// Only allowlisted, non-credential configuration values reach this view.
	// Provider URLs are projected separately; never stringify the whole form.
	group := func(label string, old, now any, undo func()) draftChange {
		render := m.configGroupSummary
		return draftChange{object: object, title: m.Text(label), from: render(old), to: render(now), undo: undo}
	}
	switch key {
	case "model":
		return text("runPreviewModel", b.Model, &f.Model)
	case "effort":
		return choice("cfgEffort", b.EffortIdx, &f.EffortIdx, m.effortChoiceLabels())
	case "language":
		return choice("cfgLanguage", b.LangIdx, &f.LangIdx, langValues)
	case "plan":
		return choice("cfgPlan", b.PlanIdx, &f.PlanIdx, []string{m.Text("planSurvey"), m.Text("planGroups")})
	case "intensity":
		return choice("cfgIntensity", b.IntensityIdx, &f.IntensityIdx, m.intensityChoiceLabels()[1:])
	case "concurrency":
		return text("cfgConcurrency", b.Concurrency, &f.Concurrency)
	case "worker_concurrency":
		return text("cfgWorkerConcurrency", b.WorkerConcurrency, &f.WorkerConcurrency)
	case "timeout":
		return text("cfgTimeout", b.Timeout, &f.Timeout)
	case "idle_timeout":
		return text("qIdleTimeout", b.IdleTimeout, &f.IdleTimeout)
	case "max_lines":
		return text("qMaxLines", b.MaxLines, &f.MaxLines)
	case "inline_min_severity":
		return choice("inlineMinSeverityLabel", b.InlineMinSeverityIdx, &f.InlineMinSeverityIdx, m.inlineMinSeverityChoiceLabels())
	case "watch.interval":
		return text("qInterval", b.WatchInterval, &f.WatchInterval)
	case "watch.debounce":
		return text("qDebounce", b.WatchDebounce, &f.WatchDebounce)
	case "watch.job_timeout":
		return text("qJobTimeout", b.WatchTimeout, &f.WatchTimeout)
	case "watch.max_retries":
		return text("qMaxRetries", b.WatchMaxRetries, &f.WatchMaxRetries)
	case "watch.limits.per_hour":
		return text("quotaHour", b.LimitPerHour, &f.LimitPerHour)
	case "watch.limits.per_day":
		return text("quotaDay", b.LimitPerDay, &f.LimitPerDay)
	case "watch.limits.tokens_per_day":
		from := m.Text("tokenUnlimited")
		if m.cfgBase.Watch.Limits.TokensPerDay > 0 {
			from = formatEditableTokenBudget(m.cfgBase.Watch.Limits.TokensPerDay)
		}
		to := m.Text("tokenUnlimited")
		if f.emptyLimits[key] {
			to = m.Text("cfgUnfinished")
		} else if raw := strings.TrimSpace(f.LimitTokensPerDay); raw != "" {
			if n, err := store.ParseTokenCount(raw); err == nil {
				if n > 0 {
					to = formatEditableTokenBudget(n)
				}
			} else {
				to = raw
			}
		}
		return draftChange{object: object, title: m.Text("quotaTokensDay"), from: from, to: to, undo: func() { f.LimitTokensPerDay = b.LimitTokensPerDay }}
	case "watch.wait_for_checks":
		return toggle("cfgWaitForChecks", b.WatchWaitForChecks, &f.WatchWaitForChecks)
	case "watch.auto_post":
		return toggle("cfgAutoPost", b.WatchAutoPost, &f.WatchAutoPost)
	case "watch.authors":
		change := text("cfgAuthors", b.WatchAuthors, &f.WatchAuthors)
		if m.cfgBase.Watch.Authors == nil {
			change.from = m.Text("cfgEffortAuto") + " · " + b.WatchAuthors
		}
		if f.usesDefaultAuthors() {
			change.to = m.Text("cfgEffortAuto") + " · " + f.WatchAuthors
		} else if f.WatchAuthors == "" {
			change.to = m.Text("cfgEmpty")
		}
		change.undo = func() {
			f.WatchAuthors, f.UseDefaultAuthors, f.ConfirmRoleRepair = b.WatchAuthors, b.UseDefaultAuthors, b.ConfirmRoleRepair
		}
		return change
	case "watch.owners":
		change := text("cfgOwners", b.WatchOwners, &f.WatchOwners)
		change.undo = func() { f.WatchOwners, f.ConfirmOwnerRepair = b.WatchOwners, b.ConfirmOwnerRepair }
		return change
	case "watch.who":
		return choice("cfgWho", b.WatchWhoIdx, &f.WatchWhoIdx, []string{m.Text("whoMine"), m.Text("whoReq"), m.Text("whoAll")})
	case "logs.keep_days":
		return text("qKeepDays", b.LogsKeepDays, &f.LogsKeepDays)
	case "labels.approved":
		return text("publishLabelApproved", b.LabelApproved, &f.LabelApproved)
	case "labels.changes_requested":
		return text("publishLabelChanges", b.LabelChanges, &f.LabelChanges)
	case "labels.needs_decision":
		return text("publishLabelDecision", b.LabelDecision, &f.LabelDecision)
	case "labels.re_review":
		return text("publishLabelReReview", b.LabelReReview, &f.LabelReReview)
	case "labels.reviewer":
		return text("publishLabelReviewer", b.LabelReviewer, &f.LabelReviewer)
	case "providers":
		old, next := providerSummary(b.Providers), providerSummary(f.Providers)
		if old == next {
			next += " · " + m.Text("cfgProviderHidden")
		}
		return draftChange{object: object, title: m.Text("cfgProvSec"), from: old, to: next, undo: func() { f.Providers = b.Providers }}
	case "people":
		return group("cfgPeopleSec", b.People, f.People, func() { f.People = b.People })
	case "pools":
		return group("poolsSectionTitle", b.Pools, f.Pools, func() { f.Pools = b.Pools })
	case "models":
		return group("cfgModelOverrides", b.Models, f.Models, func() {
			f.Models = maps.Clone(b.Models)
			if len(f.Models) == 0 {
				f.Models = nil
			}
			f.ModelConcurrencyInputs = nil
		})
	case "routes":
		return group("routesTab", b.Routes, f.Routes, func() {
			if m.canUndoRouteMove() && m.routeMove.origin == m.routePreviewOrigin() {
				m.routePreviewState = m.routeMove.before
			}
			f.Routes = b.Routes
			f.routeOriginalNames = b.routeOriginalNames
			m.clearIndexedRouteEditors()
			m.routeMove = routeReorder{}
		})
	case "repos":
		return group("cfgReposSec", b.Repos, f.Repos, func() {
			f.Repos = store.CloneRepos(b.Repos)
			clear(f.RepoTokenInputs)
			clear(f.RepoMaxLinesInputs)
		})
	}
	if strings.HasPrefix(key, "models.") && strings.HasSuffix(key, ".max_concurrency") {
		modelKey := strings.TrimSuffix(strings.TrimPrefix(key, "models."), ".max_concurrency")
		from := m.Text("modelConcurrencyUnlimited")
		if ms, ok := b.Models[modelKey]; ok && ms.MaxConcurrency > 0 {
			from = intToStr(ms.MaxConcurrency)
		}
		to := strings.TrimSpace(f.ModelConcurrencyInputs[modelKey])
		if to == "" || to == "0" {
			to = m.Text("modelConcurrencyUnlimited")
		}
		return draftChange{
			object: modelKey,
			title:  m.Text("modelConcurrencyLabel"),
			from:   from,
			to:     to,
			undo: func() {
				delete(f.ModelConcurrencyInputs, modelKey)
				if len(f.ModelConcurrencyInputs) == 0 {
					f.ModelConcurrencyInputs = nil
				}
				baseVal := b.Models[modelKey].MaxConcurrency
				cur := f.Models[modelKey]
				cur.MaxConcurrency = baseVal
				if cur == (store.ModelSettings{}) {
					delete(f.Models, modelKey)
					if len(f.Models) == 0 {
						f.Models = nil
					}
				} else {
					if f.Models == nil {
						f.Models = map[string]store.ModelSettings{}
					}
					f.Models[modelKey] = cur
				}
			},
		}
	}
	return m.repoChange(key, b.Repos)
}

// Collections are one setting in changedFields. Show their editable values,
// in priority order where it matters, instead of raw storage JSON.
func (m *Model) configGroupSummary(group any) string {
	var parts []string
	switch v := group.(type) {
	case []store.RouteConfig:
		for _, route := range v {
			parts = append(parts, strings.TrimSpace(route.Name+" "+m.routeSummary(route)+" "+m.planValueLabel(route.Plan)+" "+route.Timeout))
		}
	case []store.PersonConfig:
		for _, person := range v {
			parts = append(parts, strings.TrimSpace("@"+person.Login+" · "+person.Model+" "+m.effortValueLabel(person.Effort)))
		}
	case map[string]store.PoolConfig:
		for _, name := range slices.Sorted(maps.Keys(v)) {
			pool := v[name]
			line := "@" + name + " · " + pool.EffectiveStrategy() + " · " + strings.Join(pool.Models, ", ")
			if pool.Overflow {
				line += " · " + m.Text("poolOverflowTag")
			}
			var extras []string
			if strings.TrimSpace(pool.Effort) != "" {
				extras = append(extras, m.effortValueLabel(pool.Effort))
			}
			if strings.TrimSpace(pool.IdleTimeout) != "" {
				extras = append(extras, pool.IdleTimeout)
			}
			if len(extras) > 0 {
				line += " · " + strings.Join(extras, " ")
			}
			parts = append(parts, strings.TrimSpace(line))
		}
	case map[string]store.ModelSettings:
		for _, name := range slices.Sorted(maps.Keys(v)) {
			model := v[name]
			var details []string
			if model.Protocol != "" {
				details = append(details, model.Protocol)
			}
			if strings.TrimSpace(model.Effort) != "" {
				details = append(details, m.effortValueLabel(model.Effort))
			}
			if model.IdleTimeout != "" {
				details = append(details, model.IdleTimeout)
			}
			if model.MaxConcurrency > 0 {
				details = append(details, fmt.Sprintf("%s %d", m.Text("modelConcurrencyShort"), model.MaxConcurrency))
			}
			parts = append(parts, strings.TrimSpace(name+" · "+strings.Join(details, " ")))
		}
	case []store.RepoConfig:
		for _, repo := range v {
			var extras []string
			for _, s := range []string{
				repo.Model,
				repo.Effort,
				repo.Intensity,
				repo.Plan,
				repo.Timeout,
				repo.IdleTimeout,
				repo.Language,
			} {
				if s != "" {
					extras = append(extras, s)
				}
			}
			if repo.TokensPerDay > 0 {
				extras = append(extras, store.FormatTokenCount(repo.TokensPerDay)+"/d")
			}
			if repo.MaxLines > 0 {
				extras = append(extras, m.Text("qMaxLines")+" "+intToStr(repo.MaxLines))
			}
			if repo.InlineMinSeverity != "" {
				extras = append(extras, m.Text("inlineMinSeverityLabel")+" "+m.inlineMinSeverityLabel(repo.InlineMinSeverity))
			}
			if repo.AutoPost != nil {
				if *repo.AutoPost {
					extras = append(extras, m.Text("repoAutoPostSummaryOn"))
				} else {
					extras = append(extras, m.Text("repoAutoPostSummaryOff"))
				}
			}
			line := repo.Name + " · " + repo.EffectiveWatchMode()
			if len(extras) > 0 {
				line += " " + strings.Join(extras, " ")
			}
			parts = append(parts, strings.TrimSpace(line))
		}
	}
	if len(parts) == 0 {
		return m.Text("cfgEmpty")
	}
	return strings.Join(parts, "\n")
}

func providerSummary(providers []store.ProviderConfig) string {
	var parts []string
	for _, p := range providers {
		host := "…"
		if u, err := url.Parse(p.BaseURL); err == nil && u.Host != "" && (u.Scheme == "https" || u.Scheme == "http") {
			host = u.Scheme + "://" + u.Host
		}
		parts = append(parts, strings.TrimSpace(p.Name+" · "+host+" "+p.Protocol))
	}
	if len(parts) == 0 {
		return "–"
	}
	return strings.Join(parts, ", ")
}

func (m *Model) repoChange(key string, before []store.RepoConfig) draftChange {
	f := &m.cfgForm
	name := strings.TrimPrefix(key, "repos.")
	index := func(rows []store.RepoConfig, id string) int {
		return slices.IndexFunc(rows, func(r store.RepoConfig) bool { return store.RepoKey(r.Name) == id })
	}
	if name == "order" {
		var sorted []store.RepoConfig
		after := store.CloneRepos(f.Repos)
		names := func(rows []store.RepoConfig) string {
			var list []string
			for _, r := range rows {
				list = append(list, r.Name)
			}
			return strings.Join(list, ", ")
		}
		for _, r := range before {
			if i := index(after, store.RepoKey(r.Name)); i >= 0 {
				sorted = append(sorted, after[i])
			}
		}
		for i, r := range after {
			if index(before, store.RepoKey(r.Name)) >= 0 && len(sorted) > 0 {
				after[i], sorted = sorted[0], sorted[1:]
			}
		}
		return draftChange{object: m.Text("cfgReposSec"), title: m.Text("cfgRepoOrder"), from: names(after), to: names(f.Repos), undo: func() { f.Repos = store.CloneRepos(after) }}
	}
	undoRow := func(edit func(int)) func() {
		return func() {
			ids := store.RepoIndices(store.Config{Repos: f.Repos}, name)
			if len(ids) == 1 {
				edit(ids[0])
			}
		}
	}
	dot := strings.LastIndexByte(name, '.')
	rowKey := dot < 0 || !isRepoField(name[dot+1:])
	if strings.HasSuffix(name, ".") && repoRowChangeKey(strings.TrimSuffix(name, ".")) == key {
		name = strings.TrimSuffix(name, ".")
	}
	a, z := index(before, name), index(f.Repos, name)
	if rowKey && a < 0 && z >= 0 {
		row := f.Repos[z].Name
		return draftChange{object: row, title: m.Text("cfgReposSec"), from: "–", to: row, undo: undoRow(m.deleteRepoRule)}
	}
	if rowKey && a >= 0 && z < 0 {
		row := before[a].Name
		return draftChange{object: row, title: m.Text("cfgReposSec"), from: row, to: "–", undo: func() {
			if index(f.Repos, name) >= 0 {
				return
			}
			// Keep the relative position of the restored row even when earlier
			// rows have also been deleted.
			pos := len(f.Repos)
			for _, next := range before[a+1:] {
				if i := index(f.Repos, store.RepoKey(next.Name)); i >= 0 {
					pos = i
					break
				}
			}
			f.Repos = slices.Insert(f.Repos, pos, store.CloneRepoConfig(before[a]))
		}}
	}
	// A repository name can itself contain dots.
	i := strings.LastIndexByte(name, '.')
	if i < 0 {
		return draftChange{object: m.Text("cfgReposSec"), title: key}
	}
	name, part := name[:i], name[i+1:]
	a, z = index(before, name), index(f.Repos, name)
	if a < 0 && z >= 0 && part == "tokens_per_day" {
		r := &f.Repos[z]
		to := m.Text("repoAdvNoBudget")
		if raw, ok := f.RepoTokenInputs[name]; ok {
			to = raw
		} else if r.TokensPerDay > 0 {
			to = formatEditableTokenBudget(r.TokensPerDay)
		}
		return draftChange{
			object: r.Name,
			title:  m.Text("quotaTokensDay"),
			from:   m.Text("repoAdvNoBudget"),
			to:     to,
			undo: undoRow(func(z int) {
				r := &f.Repos[z]
				r.TokensPerDay = 0
				delete(f.RepoTokenInputs, name)
				if r.WatchMode == "" && !r.Watch && !r.HasReviewOverrides() && store.FindRepo(m.cfgBase, r.Name) == nil {
					m.deleteRepoRule(z)
				}
			}),
		}
	}
	if a < 0 && z >= 0 && part == "max_lines" {
		r := &f.Repos[z]
		to := m.Text("followDefault")
		if raw, ok := f.RepoMaxLinesInputs[name]; ok {
			to = raw
		} else if r.MaxLines > 0 {
			to = intToStr(r.MaxLines)
		}
		return draftChange{
			object: r.Name,
			title:  m.Text("qMaxLines"),
			from:   m.Text("followDefault"),
			to:     to,
			undo: undoRow(func(z int) {
				r := &f.Repos[z]
				r.MaxLines = 0
				delete(f.RepoMaxLinesInputs, name)
				if r.WatchMode == "" && !r.Watch && !r.HasReviewOverrides() && store.FindRepo(m.cfgBase, r.Name) == nil {
					m.deleteRepoRule(z)
				}
			}),
		}
	}
	if a < 0 || z < 0 {
		return draftChange{object: m.Text("cfgReposSec"), title: key}
	}
	old, r := before[a], &f.Repos[z]
	show := func(value string) string {
		if value == "" {
			return m.Text("cfgMissing")
		}
		return value
	}
	undoField := func(edit func(*store.RepoConfig)) func() {
		return undoRow(func(i int) { edit(&f.Repos[i]) })
	}
	change := func(label, from, to string, edit func(*store.RepoConfig)) draftChange {
		return draftChange{object: old.Name, title: m.Text(label), from: show(from), to: show(to), undo: undoField(edit)}
	}
	switch part {
	case "name":
		return change("cfgReposSec", old.Name, r.Name, func(r *store.RepoConfig) { r.Name = old.Name })
	case "model":
		return change("repoModelLabel", old.Model, r.Model, func(r *store.RepoConfig) { r.Model = old.Model })
	case "effort":
		return change("cfgEffort", old.Effort, r.Effort, func(r *store.RepoConfig) { r.Effort = old.Effort })
	case "intensity":
		format := func(v string) string {
			if v == "" {
				return ""
			}
			return m.intensityValueLabel(v)
		}
		return change("cfgIntensity", format(old.Intensity), format(r.Intensity), func(r *store.RepoConfig) { r.Intensity = old.Intensity })
	case "plan":
		format := func(v string) string {
			if v == "" {
				return ""
			}
			return m.planValueLabel(v)
		}
		return change("cfgPlan", format(old.Plan), format(r.Plan), func(r *store.RepoConfig) { r.Plan = old.Plan })
	case "timeout":
		return change("cfgTimeout", old.Timeout, r.Timeout, func(r *store.RepoConfig) { r.Timeout = old.Timeout })
	case "idle_timeout":
		return change("qIdleTimeout", old.IdleTimeout, r.IdleTimeout, func(r *store.RepoConfig) { r.IdleTimeout = old.IdleTimeout })
	case "max_lines":
		to := intToStr(r.MaxLines)
		if raw, ok := f.RepoMaxLinesInputs[name]; ok {
			to = raw
		}
		return change("qMaxLines", orDefault(intToStr(old.MaxLines), m.Text("followDefault")), orDefault(to, m.Text("followDefault")), func(r *store.RepoConfig) {
			r.MaxLines = old.MaxLines
			delete(f.RepoMaxLinesInputs, name)
		})
	case "inline_min_severity":
		format := func(v string) string {
			if v == "" {
				return ""
			}
			return m.severityText(finding.Severity(v))
		}
		return change("inlineMinSeverityLabel", format(old.InlineMinSeverity), format(r.InlineMinSeverity), func(r *store.RepoConfig) { r.InlineMinSeverity = old.InlineMinSeverity })
	case "language":
		return change("cfgLanguage", old.Language, r.Language, func(r *store.RepoConfig) { r.Language = old.Language })
	case "tokens_per_day":
		from := m.Text("repoAdvNoBudget")
		if old.TokensPerDay > 0 {
			from = formatEditableTokenBudget(old.TokensPerDay)
		}
		to := m.Text("repoAdvNoBudget")
		if raw, ok := f.RepoTokenInputs[name]; ok {
			if n, err := store.ParseTokenCount(raw); err != nil {
				to = raw
			} else if n > 0 {
				to = formatEditableTokenBudget(n)
			}
		} else if r.TokensPerDay > 0 {
			to = formatEditableTokenBudget(r.TokensPerDay)
		}
		return draftChange{
			object: old.Name,
			title:  m.Text("quotaTokensDay"),
			from:   from,
			to:     to,
			undo: undoField(func(r *store.RepoConfig) {
				r.TokensPerDay = old.TokensPerDay
				delete(f.RepoTokenInputs, name)
			}),
		}
	case "auto_post":
		format := func(v *bool) string {
			if v == nil {
				return m.Text("followDefault")
			}
			if *v {
				return m.Text("cfgOn")
			}
			return m.Text("cfgOff")
		}
		return draftChange{
			object: old.Name,
			title:  m.Text("repoAutoPostLabel"),
			from:   format(old.AutoPost),
			to:     format(r.AutoPost),
			undo: undoField(func(r *store.RepoConfig) {
				r.AutoPost = cloneBoolPtr(old.AutoPost)
			}),
		}
	case "generated_globs":
		return draftChange{
			object: old.Name,
			title:  m.Text("repoGeneratedGlobsLabel"),
			from:   show(strings.Join(old.GeneratedGlobs, ", ")),
			to:     show(strings.Join(r.GeneratedGlobs, ", ")),
			undo: undoField(func(r *store.RepoConfig) {
				r.GeneratedGlobs = slices.Clone(old.GeneratedGlobs)
			}),
		}
	case "watch":
		return change("cfgWho", old.EffectiveWatchMode(), r.EffectiveWatchMode(), func(r *store.RepoConfig) {
			r.Watch, r.WatchMode = old.Watch, old.WatchMode
		})
	}
	return draftChange{object: m.Text("cfgReposSec"), title: key}
}
