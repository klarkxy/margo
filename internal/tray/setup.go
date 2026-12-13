package tray

import (
	"strings"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/store"
)

type setupStep struct {
	Detail  string
	Key     string
	Done    bool
	Pending bool
	Go      suggestion
}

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

	repoStep := m.discoverySetup(online, cfgSnap, rows)
	statuses, _ := m.providerStateSnapshot()
	return []setupStep{
		{Key: "setupConnect", Done: online, Go: suggestNone},
		{Key: "setupModel", Detail: model, Done: model != "" && validModelOrPoolSelectionLocal(cfgSnap.Config.Providers, cfgSnap.Config.Pools, statuses, cfgSnap.Config.AllowLocalMagpie, model), Go: suggestModel},
		{Key: "setupDoctor", Done: doctorDone, Pending: doctorPending, Go: suggestModel},
		{Key: "setupGitHub", Done: githubDone, Pending: githubPending, Go: suggestPublish},
		repoStep,
	}
}
