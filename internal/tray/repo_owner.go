package tray

import (
	"fmt"
	"slices"
	"strings"

	cuiChoice "github.com/ELY-Open-Source/CrychicUI/choice"
	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/store"
)

// Project only the review fields into the shared editor. Discovery and
// explicit repository monitoring are edited independently.
func ownerReview(o store.OwnerConfig) store.RepoConfig {
	return store.CloneRepoConfig(store.RepoConfig{
		Name: o.Name, Model: o.Model, Effort: o.Effort, Intensity: o.Intensity,
		Plan: o.Plan, Language: o.Language, InlineMinSeverity: o.InlineMinSeverity,
		MaxLines: o.MaxLines, Timeout: o.Timeout, IdleTimeout: o.IdleTimeout,
		TokensPerDay: o.TokensPerDay, GeneratedGlobs: o.GeneratedGlobs,
		AutoReview: o.AutoReview, AutoPost: o.AutoPost,
	})
}

// Legacy invalid repository entries must stay editable as conflicts.
func (a *App) isOwnerTarget(name string) bool {
	return store.ValidOwner(name) && len(store.RepoIndices(a.cfg.work, name)) == 0
}

func (a *App) currentReview(name string) store.RepoConfig {
	if !a.isOwnerTarget(name) {
		return a.currentRepoConfig(name)
	}
	if o := store.FindOwner(a.cfg.work, name); o != nil {
		return ownerReview(*o)
	}
	return store.RepoConfig{Name: name}
}

func (a *App) updateOwner(name string, update func(*store.OwnerConfig)) {
	cfg := &a.cfg.work
	if !store.ValidOwner(name) {
		return
	}
	o := store.OwnerConfig{Name: name}
	index := -1
	for i, item := range cfg.Owners {
		if strings.EqualFold(item.Name, name) {
			if index >= 0 {
				return
			}
			index = i
			o = store.CloneOwnerConfig(item)
		}
	}
	update(&o)
	if !o.HasReviewOverrides() && o.IncludeForks == nil {
		if index >= 0 {
			cfg.Owners = slices.Delete(cfg.Owners, index, index+1)
		}
		if len(cfg.Owners) == 0 && a.cfg.base.Owners == nil {
			cfg.Owners = nil
		}
	} else if index >= 0 {
		cfg.Owners[index] = o
	} else {
		cfg.Owners = append(cfg.Owners, o)
	}
}

func (a *App) storeReview(r store.RepoConfig) {
	if !a.isOwnerTarget(r.Name) {
		a.storeRepo(r)
		return
	}
	a.updateOwner(r.Name, func(o *store.OwnerConfig) {
		o.Model, o.Effort, o.Intensity, o.Plan = r.Model, r.Effort, r.Intensity, r.Plan
		o.Language, o.InlineMinSeverity = r.Language, r.InlineMinSeverity
		o.MaxLines, o.Timeout, o.IdleTimeout = r.MaxLines, r.Timeout, r.IdleTimeout
		o.TokensPerDay, o.GeneratedGlobs = r.TokensPerDay, r.GeneratedGlobs
		o.AutoReview, o.AutoPost = r.AutoReview, r.AutoPost
	})
}

func (a *App) ownerMonitoring(name string) {
	cfg := &a.cfg.work
	enabled := bindValue(a, func() bool { return cfg.Watch.HasOwner(name) })
	cuiChoice.Check(a.T("repo.discoverOwner"), enabled).OnChange(func() { a.changeSetting(func() { a.setOwnerDiscovery(name, enabled.Peek()) }) })
	muted(a.T("repo.discoveryHelp")).Style(fillW)
	ui.DynamicOn(func() bool { a.watch(); return cfg.Watch.IncludeForks }, func(global bool) {
		label := a.T("common.off")
		if global {
			label = a.T("common.on")
		}
		labels := []string{a.Tf("common.inherit", label), a.T("common.on"), a.T("common.off")}
		current := bindValue(a, func() string {
			if o := store.FindOwner(*cfg, name); o != nil && o.IncludeForks != nil {
				if *o.IncludeForks {
					return labels[1]
				}
				return labels[2]
			}
			return labels[0]
		})
		fieldRow(a.T("repo.forks"), "", func() {
			cuiChoice.Dropdown(a.T("repo.forks"), labels, current).Style(grow1).Disabled(func() bool { a.watch(); return !a.snap.Status.Workbench }).OnChange(func() {
				a.changeSetting(func() {
					a.updateOwner(name, func(o *store.OwnerConfig) {
						i := slices.Index(labels, current.Peek())
						o.IncludeForks = nil
						if i > 0 {
							on := i == 1
							o.IncludeForks = &on
						}
					})
				})
			})
		})
	})
}

// A comparable snapshot refreshes inherited placeholders when the service
// changes an ancestor, without remounting controls for local keystrokes.
type reviewDefaults struct {
	model, effort, intensity, plan, language, severity, lines, timeout, idle, globs string
	review, post, source                                                            string
	ownerBudget                                                                     int64
}

func (a *App) reviewDefaults(name string) reviewDefaults {
	cfg := a.cfg.work
	parent := store.RepoConfig{}
	if store.ValidRepoName(name) {
		if o := store.FindOwner(cfg, name); o != nil {
			parent = ownerReview(*o)
		}
	}
	label := func(v bool) string {
		if v {
			return a.T("common.on")
		}
		return a.T("common.off")
	}
	d := reviewDefaults{
		model: fallback(parent.Model, cfg.Model), effort: fallback(parent.Effort, cfg.Effort),
		intensity: fallback(parent.Intensity, fallback(cfg.Intensity, "light")), plan: fallback(parent.Plan, fallback(cfg.Plan, "survey")),
		language: fallback(parent.Language, fallback(cfg.Language, "zh")), severity: fallback(parent.InlineMinSeverity, fallback(cfg.InlineMinSeverity, store.DefaultInlineMinSeverity)),
		lines: a.T("service.unlimited"), timeout: fallback(parent.Timeout, fallback(cfg.Timeout, a.T("field.autoTime"))), idle: fallback(parent.IdleTimeout, cfg.IdleTimeout),
		globs:  strings.Join(slices.Concat(cfg.GeneratedGlobs, parent.GeneratedGlobs), ", "),
		review: a.T("repo.byRules"), post: label(cfg.Watch.AutoPost), ownerBudget: parent.TokensPerDay,
	}
	if parent.AutoReview != nil {
		d.review = label(*parent.AutoReview)
	}
	if parent.AutoPost != nil {
		d.post = label(*parent.AutoPost)
	}
	if parent.MaxLines > 0 {
		d.lines = fmt.Sprint(parent.MaxLines)
	} else if cfg.MaxLines > 0 {
		d.lines = fmt.Sprint(cfg.MaxLines)
	}
	// Shared budgets and generated globs contribute to the effective review.
	if fields := a.overrideLabels(parent); fields != "" {
		d.source = a.Tf("repo.parent", parent.Name, fields)
	}
	return d
}
