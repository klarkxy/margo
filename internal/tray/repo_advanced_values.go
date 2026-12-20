package tray

import (
	"fmt"
	"strings"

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
	f.RepoTokenInputs, f.RepoMaxLinesInputs = nil, nil
	cfg, draftErr := f.toConfig(m.cfgBase)
	err := draftErr
	var repo store.RepoConfig
	if ids := store.RepoIndices(store.Config{Repos: f.Repos}, name); len(ids) == 1 {
		repo = f.Repos[ids[0]]
	}
	var badTokens, badLines bool
	if raw, ok := m.cfgForm.RepoTokenInputs[key]; ok {
		n, e := parseOptTokenBudget(raw, "repos."+key+".tokens_per_day")
		repo.TokensPerDay, badTokens = n, e != nil
	}
	if raw, ok := m.cfgForm.RepoMaxLinesInputs[key]; ok {
		n, e := parseOptInt(raw, "repos."+key+".max_lines")
		repo.MaxLines, badLines = n, e != nil
	}
	var p runPreview
	if err == nil {
		p, err = resolveRunPreview(cfg, store.RunScope{RepoName: name})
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
	if badTokens {
		budget, v.Budget = invalid, invalid
	}
	lines := m.Text("repoAdvNoLines")
	if n := store.MaxLinesFor(cfg, &repo); n > 0 {
		lines = fmt.Sprintf(m.Text("repoAdvLines"), n)
	}
	v.MaxLines = lines + " · " + origin(repo.MaxLines > 0, cfg.MaxLines > 0)
	if badLines {
		lines, v.MaxLines = invalid, invalid
	}
	inline := m.inlineMinSeverityLabel(store.InlineMinSeverityFor(cfg, &repo))
	v.Inline = inline + " · " + origin(repo.InlineMinSeverity != "", cfg.InlineMinSeverity != "") + " · " + m.Text("repoAdvInlineHint")
	if draftErr != nil {
		budget, lines, inline = invalid, invalid, invalid
		v.Budget, v.MaxLines, v.Inline = invalid, invalid, invalid
	}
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
