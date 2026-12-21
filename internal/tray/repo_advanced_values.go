package tray

import (
	"fmt"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/store"
)

type repoAdvancedView struct {
	Model, Intensity, Effort, Plan, Language                string
	Budget, MaxLines, Timeout, IdleTimeout, Inline          string
	FullModel, ModelSummary, ResourceSummary, InlineSummary string
}

func (m *Model) repoAdvancedValues(name string) repoAdvancedView {
	// Numeric editors can contain partial input. Parse those separately so a
	// typo in a quota doesn't hide the model or revive a previous limit.
	f := m.cfgForm
	key := strings.ToLower(strings.TrimSpace(name))
	cfg := f.reviewDraft(m.cfgBase)
	var repo store.RepoConfig
	ids := store.RepoIndices(cfg, name)
	if len(ids) == 1 {
		repo = cfg.Repos[ids[0]]
	}
	var budgetErr, linesErr error
	cfg.Watch.Limits.TokensPerDay, budgetErr = parseOptTokenBudget(f.LimitTokensPerDay, "watch.limits.tokens_per_day")
	cfg.MaxLines, linesErr = parseOptInt(f.MaxLines, "max_lines")
	var badTokens, badLines bool
	if raw, ok := m.cfgForm.RepoTokenInputs[key]; ok {
		n, e := parseOptTokenBudget(raw, "repos."+key+".tokens_per_day")
		badTokens = e != nil
		if !badTokens {
			repo.TokensPerDay = n
		}
	}
	if raw, ok := m.cfgForm.RepoMaxLinesInputs[key]; ok {
		n, e := parseOptInt(raw, "repos."+key+".max_lines")
		badLines = e != nil
		if !badLines {
			repo.MaxLines = n
		}
	}
	// Preserve precedence while an incomplete duration is being typed. Mask it
	// only when that source wins over rules, models and repository overrides.
	sanitize := func(raw *string) bool {
		if *raw == "" {
			return false
		}
		d, e := time.ParseDuration(*raw)
		if e == nil && d >= 0 {
			return false
		}
		*raw = "0s"
		return true
	}
	badTimeout, badIdle := sanitize(&cfg.Timeout), sanitize(&cfg.IdleTimeout)
	var localTimeout, localIdle bool
	if len(ids) == 1 {
		r := &cfg.Repos[ids[0]]
		localTimeout, localIdle = sanitize(&r.Timeout), sanitize(&r.IdleTimeout)
	}
	p, err := resolveReviewFields(cfg, store.RunScope{RepoName: name}, true)
	if p.Model.Value == "" && p.Model.Unknown == "" {
		p.Model.Unknown = "repoAdvNoModel"
	}
	if badTimeout && p.Timeout.Source == "config" || localTimeout && strings.HasPrefix(p.Timeout.Source, "repos[") {
		p.Timeout.Unknown = "repoAdvUnavailable"
	}
	if badIdle && p.IdleTimeout.Source == "config" || localIdle && strings.HasPrefix(p.IdleTimeout.Source, "repos[") {
		p.IdleTimeout.Unknown = "repoAdvUnavailable"
	}
	invalid := m.Text("repoAdvUnavailable")
	field := func(f previewField, value string) string {
		if err != nil {
			return invalid
		}
		if f.Unknown != "" {
			return m.Text(f.Unknown)
		}
		return value + " · " + m.localizedResolutionSource(f.Source)
	}
	model := p.Model.Value
	if store.IsPoolSyntax(model) {
		model = fmt.Sprintf(m.Text("previewPool"), model)
	}
	timeout := p.Timeout.Value
	if timeout == "0s" {
		timeout = m.Text("cfgTimeoutNone")
	}
	language := p.Language.Value
	switch language {
	case "zh":
		language = "简体中文"
	case "ja":
		language = "日本語"
	case "en":
		language = "English"
	}
	v := repoAdvancedView{
		FullModel:   p.Model.Value,
		Model:       field(p.Model, model),
		Intensity:   field(p.Intensity, m.intensityValueLabel(p.Intensity.Value)),
		Effort:      field(p.Effort, m.effortValueLabel(p.Effort.Value)),
		Plan:        field(p.Plan, m.planValueLabel(p.Plan.Value)),
		Language:    field(p.Language, language),
		Timeout:     field(p.Timeout, timeout),
		IdleTimeout: field(p.IdleTimeout, p.IdleTimeout.Value),
	}
	origin := func(local, global bool) string {
		if local {
			return m.Text("sourceRepoShort")
		}
		if global {
			return m.Text("sourceGlobalDefault")
		}
		return m.Text("sourceBuiltinDefault")
	}
	budget := m.Text("repoAdvNoBudget")
	if repo.TokensPerDay > 0 {
		budget = formatEditableTokenBudget(repo.TokensPerDay) + " · " + m.Text("sourceRepoShort")
	}
	v.Budget = budget
	if limit := cfg.Watch.Limits.TokensPerDay; limit > 0 {
		global := fmt.Sprintf(m.Text("repoAdvGlobalBudget"), formatEditableTokenBudget(limit))
		v.Budget += " · " + global
		if repo.TokensPerDay == 0 {
			budget = global
		}
	}
	if badTokens || budgetErr != nil {
		budget, v.Budget = invalid, invalid
	}
	lines := m.Text("repoAdvNoLines")
	if n := store.MaxLinesFor(cfg, &repo); n > 0 {
		lines = fmt.Sprintf(m.Text("repoAdvLines"), n)
	}
	v.MaxLines = lines + " · " + origin(repo.MaxLines > 0, cfg.MaxLines > 0)
	if badLines || linesErr != nil && repo.MaxLines == 0 {
		lines, v.MaxLines = invalid, invalid
	}
	inline := m.inlineMinSeverityLabel(store.InlineMinSeverityFor(cfg, &repo))
	v.Inline = inline + " · " + origin(repo.InlineMinSeverity != "", cfg.InlineMinSeverity != "") + " · " + m.Text("repoAdvInlineHint")
	summary := func(text string, overrides ...bool) string {
		count := 0
		for _, set := range overrides {
			if set {
				count++
			}
		}
		return text + " · " + fmt.Sprintf(m.Text("repoAdvCount"), count)
	}
	short := v.Model
	if v.FullModel != "" {
		short = shortModelName(v.FullModel)
	}
	v.ModelSummary = summary(short, repo.Model != "", repo.Intensity != "", repo.Effort != "", repo.Plan != "", repo.Language != "")
	v.ResourceSummary = summary(budget+" · "+lines, repo.TokensPerDay > 0, repo.MaxLines > 0, repo.Timeout != "", repo.IdleTimeout != "")
	v.InlineSummary = summary(inline, repo.InlineMinSeverity != "")
	return v
}
