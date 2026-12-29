package tray

import (
	"slices"
	"strings"

	"github.com/ELY-Open-Source/CrychicUI/icon"
	"github.com/ELY-Open-Source/CrychicUI/kit"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/assistant"
	"github.com/klarkxy/margo/internal/store"
)

// The first settings view describes the working draft. The full editors,
// search and save bar remain the only sources of editable settings.
func (a *App) settingsOverview() {
	state := &a.settings
	ui.Show(func() bool {
		a.watch()
		return a.snap.Status.AssistantDrafts && a.snap.Status.Assistant && a.modelReady()
	}, func() {
		intent := bindSignal(a, &state.intent)
		ui.Column().Style(fillW, s.Gap(sp2), s.Padding(sp2, 0, sp3, 0)).Children(func() {
			ui.Text(a.T("overview.intent")).Style(s.FontSize(fsSection), s.FontWeight(s.Semibold))
			ui.Row().Style(fillW, s.Gap(sp2), s.Align(s.Center)).Children(func() {
				ui.TextInput(intent).Key("settings-goal").Label(a.T("overview.input")).Placeholder(a.T("overview.input")).Style(grow1).OnChange(func() {
					state.intent = intent.Peek()
					a.bump()
				})
				primaryButton(a.T("overview.ask"), func() {
					prompt := strings.TrimSpace(state.intent)
					if prompt == "" {
						prompt = a.T("overview.plan")
					}
					a.askAt(assistant.Focus{Area: "settings", Section: "overview"}, prompt)
					if a.assistant.input == prompt && a.assistant.suggestion == "" {
						state.intent = ""
					}
				}).Disabled(func() bool { a.watch(); return !a.snap.Online || a.snap.Status.Draining() })
			})
		})
	})
	ui.Dynamic(func() {
		a.watch()
		cfg := a.cfg.work
		w, err := store.ResolveWatch(cfg)
		ui.Row().Style(fillW, s.Gap(sp2), s.Align(s.Center), s.Padding(sp3, 0, sp1, 0)).Children(func() {
			ui.Text(a.T("overview.behavior")).Style(s.FontSize(fsSection), s.FontWeight(s.Semibold))
			if a.cfg.dirty() {
				chip(a.T("overview.unsaved"), toneWarning)
			}
			ui.Spacer()
		})
		row := func(title, detail, action string, open func()) {
			kit.Press(ui.ButtonBase().Key(title).Label(a.T(action)).Tooltip(a.T(action))).Style(
				fillW, s.Direction(s.Horizontal), s.Gap(sp3), s.Align(s.Center), s.Padding(sp3, 0),
				s.Hover(s.Background(s.Palette.SurfaceHover)), s.Pressed(s.Background(colAccentSoft))).OnClick(open).Children(func() {
				ui.Text(a.T(title)).Style(s.Width(132), s.NoShrink(true), s.FontWeight(s.Semibold))
				ui.Text(detail).Style(grow1, s.MaxLines(2), s.TextColor(s.Palette.TextMuted)).Tooltip(detail)
				ui.Icon(icon.Must("chevron-right")).Style(s.Width(14), s.Height(14), s.TextColor(colFaint))
			})
		}
		owners := strings.Join(cfg.Watch.Owners, ", ")
		included := 0
		for _, r := range cfg.Repos {
			if r.EffectiveWatchMode() == store.RepoWatchInclude {
				included++
			}
		}
		if included > 0 {
			if owners != "" {
				owners += "  ·  "
			}
			owners += a.Tf("overview.included", included)
		}
		row("overview.watch", fallback(owners, a.T("overview.noWatch")), "overview.choose", func() { a.jumpRepos(repoFilterAll) })
		rules := store.EffectiveRoutes(cfg)
		policy := a.Tf("overview.ruleCount", len(rules), len(cfg.People))
		if len(rules) == 1 {
			r := rules[0]
			switch {
			case len(r.Who) == 1 && len(r.Authors) == 0 && len(r.Repos) == 0 && r.Who[0] == store.RouteWhoMe && r.Action == store.RouteActionReview:
				policy = a.T("overview.mine")
			case len(r.Who) == 0 && len(r.Authors) == 0 && len(r.Repos) == 0 && r.Action == store.RouteActionReview:
				policy = a.T("overview.all")
			default:
				policy = a.ruleSummary(r)
			}
		}
		if !slices.ContainsFunc(rules, func(r store.RouteConfig) bool { return r.Action == store.RouteActionReview }) {
			policy = a.T("overview.noReview")
		}
		row("overview.which", policy, "overview.rules", func() { a.jumpRepos(repoFilterAll); a.repos.tab = 1; a.bump() })
		model := fallback(cfg.Model, a.T("overview.noModel"))
		row("overview.model", model, "overview.models", func() { a.jumpSettings("models") })
		mode := a.choices(fallback(cfg.Intensity, "light"), fallback(cfg.Language, "zh"))
		row("overview.review", mode[0].label+"  ·  "+mode[1].label, "overview.reviewEdit", func() { a.jumpSettings("review") })
		when, limits := a.T("common.unknown"), a.T("common.unknown")
		if err == nil {
			when = a.Tf("overview.delay", compactDuration(w.Debounce), w.MaxJobs)
			if w.WaitForChecks {
				when += "  ·  " + a.T("overview.ci")
			}
			limits = a.Tf("overview.quota", w.PerHour, w.PerDay)
			if w.TokensPerDay > 0 {
				limits += "  ·  " + a.Tf("overview.budget", fmtTokens(w.TokensPerDay))
			}
		}
		row("overview.when", when, "overview.schedule", func() { a.jumpSettings("schedule") })
		post := a.T("trial.local")
		switch {
		case cfg.Watch.AutoPost:
			post = a.T("overview.auto")
		case cfg.AnyAutoPostEnabled():
			post = a.T("overview.some")
		}
		row("overview.post", post, "overview.postEdit", func() { a.jumpSettings("github") })
		row("overview.limits", limits, "overview.limitEdit", func() { a.jumpLimits() })
		if err != nil {
			ui.Text(firstLine(errText(err))).Style(fillW, s.TextColor(colDangerInk))
		}
	})
	a.examplePicker()
}

func (a *App) sampleChoice() string {
	if a.settings.example != "" {
		return a.settings.example
	}
	if len(a.snap.Items) > 0 {
		return a.snap.Items[0].Key
	}
	return ""
}

func (a *App) examplePicker() {
	ui.Show(func() bool { a.watch(); return a.snap.Status.RulePreviews && len(a.snap.Items) > 0 }, func() {
		ui.Row().Style(fillW, s.Gap(sp2), s.Align(s.Center), s.Padding(sp3, 0)).Children(func() {
			ui.Text(a.T("overview.try")).Style(s.Width(132), s.FontWeight(s.Semibold))
			ref := bindValue(a, a.sampleChoice)
			items := ui.NewMemoFunc(func() []string {
				a.watch()
				var options []string
				for _, it := range a.snap.Items {
					options = append(options, it.Key)
				}
				return options
			}, slices.Equal)
			ui.Combobox(ref, items).Key("settings-example").Label(a.T("rule.ref")).Placeholder(a.T("rule.ref")).Style(grow1).OnChange(func() {
				a.settings.example = ref.Peek()
				a.bump()
			})
			actionButton(a.T("trial.calculate"), func() {
				repo, num, ok := pastedPR(a.sampleChoice())
				if !ok {
					return
				}
				ex := PRItem{Key: prKey(repo, num), Repo: repo, Number: num}
				for _, it := range a.snap.Items {
					if it.Key == ex.Key {
						ex = it
						break
					}
				}
				a.openTrial(ex, false)
			}).Disabled(func() bool { a.watch(); _, _, ok := pastedPR(a.sampleChoice()); return !ok || !a.configReady() })
		})
	})
}
