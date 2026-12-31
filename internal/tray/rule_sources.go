package tray

import (
	"reflect"
	"strconv"
	"strings"

	s "github.com/egoist/mygo/style"
	"github.com/klarkxy/margo/internal/store"
)

// Source indices are only meaningful within the draft used for the trial.
func indexedSource(source string) (string, int) {
	scope, rest, ok := strings.Cut(source, "[")
	if !ok {
		return "", -1
	}
	raw, _, ok := strings.Cut(rest, "]")
	i, err := strconv.Atoi(raw)
	if !ok || err != nil || i < 0 {
		return "", -1
	}
	return scope, i
}

func trialRepository(ref string) string {
	if repo, _, ok := pastedPR(ref); ok {
		return repo
	}
	if repo := strings.TrimSpace(ref); store.ValidRepoName(repo) {
		return repo
	}
	return ""
}

func (a *App) openScopeSource(name, key string) {
	a.jumpWatchSettings(name)
	switch key {
	case "model", "effort", "intensity", "plan", "language", "inline_min_severity":
		a.repos.reviewOpen = true
	case "timeout", "idle_timeout", "max_lines", "repo.tokens_per_day", "owner.tokens_per_day":
		a.repos.limitsOpen = true
	}
	a.bump()
}

func (a *App) sourceTarget(st store.EffectiveSetting, ref string) (string, func()) {
	cfg := &a.cfg.work
	label := a.settingOrigin(st)
	repo := trialRepository(ref)
	scope, i := indexedSource(st.Source)
	switch scope {
	case "routes":
		if i < len(cfg.Routes) && (st.Source == store.RouteExplainLabel(i, cfg.Routes[i]) || st.Source == store.RouteExplainLabel(i, cfg.Routes[i])+".auto_post") {
			return label, func() { a.jumpRules(rulesList); a.editRule(i) }
		}
		return label, func() { a.jumpRules(rulesList) }
	case "people":
		if i < len(cfg.People) {
			return "@" + cfg.People[i].Login, func() { a.jumpRules(rulesAuthors); a.editPerson(i) }
		}
	case "repos":
		if i < len(cfg.Repos) {
			name := cfg.Repos[i].Name
			return name, func() { a.openScopeSource(name, st.Key) }
		}
	case "owners":
		if i < len(cfg.Owners) {
			name := cfg.Owners[i].Name
			return a.Tf("rule.ownerSource", name), func() { a.openScopeSource(name, st.Key) }
		}
	}
	switch st.Source {
	case "no_rule_matched":
		return label, func() { a.jumpRules(rulesList) }
	case "watch.owners":
		if owner, _, ok := strings.Cut(repo, "/"); ok {
			return a.Tf("rule.ownerSource", owner), func() { a.openScopeSource(owner, st.Key) }
		}
	case "default", "config", "watch.auto_post":
		section := "review"
		switch st.Key {
		case "model":
			section = "defaultModel"
		case "watch.job_timeout", "idle_timeout":
			section = "advanced"
		case "review.auto_post", "inline_min_severity":
			section = "post"
		case "repo.watch_mode", "repo.tokens_per_day":
			if repo == "" {
				return label, nil
			}
			return label, func() { a.openScopeSource(repo, st.Key) }
		case "owner.tokens_per_day":
			owner, _, ok := strings.Cut(repo, "/")
			if !ok {
				return label, nil
			}
			return label, func() { a.openScopeSource(owner, st.Key) }
		}
		if st.Source == "default" {
			label = a.T("rule.globalDefault")
		}
		return label, func() { a.jumpSettings(section) }
	}
	if strings.HasPrefix(st.Source, "models[") || strings.HasPrefix(st.Source, "pools[") {
		return label, func() { a.jumpSettings("models") }
	}
	return label, nil
}

func (a *App) sourceLink(st store.EffectiveSetting, ref string, t *reviewTrial) {
	label, goTo := a.sourceTarget(st, ref)
	if goTo == nil {
		muted(label).Style(s.MaxWidth(185)).Tooltip(st.Source).Selectable()
		return
	}
	snapshot := a.repos.rule.resultConfig
	actionButton(label, func() {
		if t != nil {
			if !a.currentTrial(t) {
				return
			}
			t.open = false
			a.trial = nil
		} else if snapshot == nil || snapshot != a.repos.rule.resultConfig || a.repos.rule.ref != ref || len(a.repos.rule.result) == 0 || !reflect.DeepEqual(*snapshot, cloneConfig(a.cfg.work)) {
			return
		}
		goTo()
	}).Style(s.MaxWidth(215)).Tooltip(st.Source)
}
