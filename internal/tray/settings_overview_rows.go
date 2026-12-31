package tray

import (
	"slices"
	"strconv"
	"strings"

	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

// Summaries follow the shared draft. Resolve independent groups separately so
// an unfinished duration cannot hide the limits or the rest of the form.
func (a *App) settingsSummary(id string) string {
	cfg := &a.cfg.work
	const sep = "  ·  "
	switch id {
	case "watch":
		parts := []string{}
		if owners := watch.WatchedOwners(*cfg); len(owners) > 0 {
			parts = append(parts, strings.Join(owners, ", "))
			if cfg.Watch.IncludeForks {
				parts = append(parts, a.T("overview.forks"))
			}
		}
		var included, excluded int
		for _, ids := range store.RepoIndex(*cfg) {
			if len(ids) != 1 || !store.ValidRepoName(cfg.Repos[ids[0]].Name) {
				continue
			}
			switch cfg.Repos[ids[0]].EffectiveWatchMode() {
			case store.RepoWatchInclude:
				included++
			case store.RepoWatchExclude:
				excluded++
			}
		}
		if included > 0 {
			parts = append(parts, a.Tf("overview.included", included))
		}
		if len(parts) == 0 {
			parts = append(parts, a.T("overview.noWatch"))
		}
		if excluded > 0 {
			parts = append(parts, a.Tf("overview.excluded", excluded))
		}
		return strings.Join(parts, sep)
	case "rules":
		rules := store.EffectiveRoutes(*cfg)
		if !slices.ContainsFunc(rules, func(r store.RouteConfig) bool { return r.Action == store.RouteActionReview }) {
			if len(rules) == 0 && len(cfg.People) == 0 {
				return a.T("overview.noReview")
			}
			return a.T("overview.noReview") + sep + a.Tf("overview.ruleCount", len(rules), len(cfg.People))
		}
		if len(rules) != 1 || len(cfg.People) > 0 {
			return a.Tf("overview.ruleCount", len(rules), len(cfg.People))
		}
		r := rules[0]
		if len(r.Authors) == 0 && len(r.Repos) == 0 {
			if len(r.Who) == 0 {
				return a.T("overview.all")
			}
			if len(r.Who) == 1 && r.Who[0] == store.RouteWhoMe {
				return a.T("overview.mine")
			}
		}
		return a.ruleSummary(r)
	case "models":
		return a.Tf("scope.providerCount", len(cfg.Providers), len(cfg.Pools))
	case "defaultModel":
		return fallback(cfg.Model, a.T("overview.noModel"))
	case "review":
		defaults := store.DefaultConfig()
		mode := a.choices(store.ResolveIntensity(cfg.Intensity, ""), fallback(cfg.Plan, defaults.Plan), fallback(cfg.Language, defaults.Language))
		summary := mode[0].label + sep + mode[1].label + sep + mode[2].label
		if cfg.Timeout != "" {
			summary += sep + a.T("field.timeout") + " " + cfg.Timeout
		}
		return summary
	case "schedule":
		// The scheduler uses Config.Concurrency. Legacy watch.max_jobs is ignored.
		w, err := store.ResolveWatch(store.Config{Watch: store.WatchConfig{
			Debounce: cfg.Watch.Debounce, WaitForChecks: cfg.Watch.WaitForChecks,
		}})
		if err != nil {
			return a.T("set.debounce") + sep + a.T("field.duration")
		}
		jobs := cfg.Concurrency
		if jobs <= 0 {
			jobs = store.DefaultConfig().Concurrency
		}
		when := a.Tf("overview.delay", compactDuration(w.Debounce), jobs)
		if w.WaitForChecks {
			when += sep + a.T("overview.ci")
		}
		return when
	case "post":
		if cfg.Watch.AutoPost {
			return a.T("overview.auto")
		}
		if cfg.AnyAutoPostEnabled() {
			return a.T("overview.some")
		}
		return a.T("trial.local")
	case "limits":
		w, err := store.ResolveWatch(store.Config{Watch: store.WatchConfig{Limits: cfg.Watch.Limits}})
		if err != nil {
			return firstLine(errText(err))
		}
		limits := a.Tf("overview.quota", w.PerHour, w.PerDay)
		if w.TokensPerDay > 0 {
			limits += sep + a.Tf("overview.budget", strconv.FormatInt(w.TokensPerDay, 10))
		}
		return limits
	case "github":
		if login := a.identity(); login != "" {
			return "@" + login
		}
		return a.T("overview.disconnected")
	case "general":
		notify := "common.off"
		if a.NotificationsEnabled() {
			notify = "common.on"
		}
		return a.T("opt."+a.Language()) + sep + a.T("set."+themeName(a.theme)) + sep + a.T("set.notify") + " " + a.T(notify)
	case "fs":
		return a.fsBackendSummary(cfg.FS.Backend)
	case "advanced":
		return a.Tf("overview.advanced", cfg.SurveyTurns.Resolved().Max, store.EffectiveWorkerConcurrency(*cfg))
	case "about":
		return fallback(a.snap.Status.Version, a.T("common.unknown")) + sep + "API " + strconv.Itoa(a.snap.Status.APIVersion)
	}
	return ""
}
