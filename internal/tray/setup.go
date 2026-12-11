package tray

import (
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/store"
)

type setupStep struct {
	Key     string
	Done    bool
	Pending bool
	Go      suggestion
}

func setupDone(step setupStep) bool { return step.Done || step.Pending }

func doctorMatchesModel(result store.DoctorResult, configuredModel string) bool {
	target := strings.TrimSpace(configuredModel)
	if target == "" {
		return true
	}
	resModel := strings.TrimSpace(result.Model)
	resProv := strings.TrimSpace(result.Provider)
	if resModel == "" {
		return false
	}
	if strings.EqualFold(resModel, target) {
		return true
	}
	if resProv != "" && strings.EqualFold(resProv+"/"+resModel, target) {
		return true
	}
	if bare, ok := strings.CutPrefix(target, "//"); ok {
		return strings.EqualFold(resModel, bare)
	}
	return false
}

func doctorStepStateForConfig(cfg store.Config, model string, metrics api.Metrics) (done, pending bool) {
	if store.IsPoolSyntax(model) {
		candidates, _, _, err := store.ExpandModelCandidates(cfg, model)
		if err != nil || len(candidates) == 0 {
			return false, false
		}
		anyPending := false
		for _, candidate := range candidates {
			d, p := doctorStepState(candidate, metrics)
			if d {
				return true, false
			}
			if p {
				anyPending = true
			}
		}
		return false, anyPending
	}
	return doctorStepState(model, metrics)
}

func doctorStepState(model string, metrics api.Metrics) (done, pending bool) {
	if strings.TrimSpace(metrics.DoctorError) != "" {
		return false, false
	}
	if len(metrics.Doctor) == 0 {
		return false, true
	}
	matched := 0
	for _, result := range metrics.Doctor {
		if !doctorMatchesModel(result, model) {
			continue
		}
		matched++
		if !doctorProbeFailed(result) {
			return true, false
		}
	}
	if matched > 0 {
		return false, false
	}
	return false, true
}

func (m *Model) setupSteps(online bool, cfgSnap api.ConfigSnapshot, status api.Status, rows []repoRow) []setupStep {
	model := strings.TrimSpace(cfgSnap.Config.Model)
	if model == "" {
		effective, _ := m.EffectiveFallback("model", "")
		if effective != "(unconfigured)" {
			model = strings.TrimSpace(effective)
		}
	}

	_, metrics := m.ConfigAndMetrics()
	doctorDone, doctorPending := doctorStepStateForConfig(cfgSnap.Config, model, metrics)

	identityFailed := status.Health != nil && status.Health.PollSummary != nil && status.Health.PollSummary.FailureKind == "identity"
	githubDone := false
	githubPending := false
	if online && !identityFailed {
		if strings.TrimSpace(cfgSnap.ActiveGitHubUser) != "" ||
			(status.Health != nil && status.Health.LastSuccessfulPollAt != nil) {
			githubDone = true
		} else {
			githubPending = true
		}
	}

	watched := false
	for _, row := range rows {
		if row.Watched {
			watched = true
			break
		}
	}
	if !watched {
		owners := cfgSnap.Config.Watch.Owners
		if m.cfgFormInit {
			owners = splitCSV(m.cfgForm.WatchOwners)
		}
		for _, owner := range owners {
			if strings.TrimSpace(owner) != "" {
				watched = true
				break
			}
		}
	}

	statuses, _ := m.providerStateSnapshot()
	return []setupStep{
		{Key: "setupConnect", Done: online, Go: suggestNone},
		{Key: "setupModel", Done: model != "" && validModelOrPoolSelectionLocal(cfgSnap.Config.Providers, cfgSnap.Config.Pools, statuses, cfgSnap.Config.AllowLocalMagpie, model), Go: suggestModel},
		{Key: "setupDoctor", Done: doctorDone, Pending: doctorPending, Go: suggestModel},
		{Key: "setupGitHub", Done: githubDone, Pending: githubPending, Go: suggestPublish},
		{Key: "setupRepo", Done: watched, Go: suggestRepos},
	}
}

func anySetupStepIncomplete(steps []setupStep) bool {
	for _, step := range steps {
		if !setupDone(step) {
			return true
		}
	}
	return false
}

func (m *Model) setupChecklist(c *ui.Context, steps []setupStep) {
	if len(steps) == 0 || !anySetupStepIncomplete(steps) {
		return
	}
	pal := dohnaPal(c)
	ui.Column(c).
		Key("setup-checklist").
		FillWidth().
		Padding(10, 12, 10, 12).
		Gap(7).
		Shrink(0).
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawChamferSurface(p, r, 9, pal.Surface, pal.Border, dohnaMagenta, accentTop, 3, false, false, ui.Transparent)
		}).
		Children(func() {
			ui.Text(c, m.Text("setupTitle")).FontSize(12).Bold().TextColor(pal.Text)
			for _, step := range steps {
				step := step
				ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
					stateKey, stateColor := "setupStateNotDone", dohnaCoral
					if step.Done {
						stateKey, stateColor = "setupStateDone", dohnaLime
					} else if step.Pending {
						stateKey, stateColor = "setupStatePending", pal.Dim
					}
					ui.Text(c, m.Text(stateKey)).FontSize(10).Bold().TextColor(stateColor).Shrink(0).NoWrap()
					ui.Text(c, m.Text(step.Key)).FontSize(11.5).TextColor(pal.Text).Grow(1).Shrink(1).MinWidth(0).MaxLines(1).Ellipsis("...")
					if !step.Done && step.Go != suggestNone {
						if dohnaButtonSmall(c, m.suggestionLabel(step.Go), variantSecondary).Clicked() {
							m.runSuggestion(step.Go, "", 0)
						}
					}
				})
			}
		})
}
