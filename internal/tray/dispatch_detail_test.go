package tray

import (
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func TestDispatchTranslationsAndWaitReasonsAllThreeLanguages(t *testing.T) {
	keys := []string{
		"why.model_pr_capacity",
		"why.model_worker_capacity",
		"why.global_pr_capacity",
		"why.global_worker_capacity",
		"why.model_probe",
		"why.model_degraded",
		"why.model_resolve_error",
		"why.priority_queue",
		"why.preflight",
		"why.batch_pacing",
		"why.publishing",
		"why.reply_writing",
		"dispatch.target",
		"dispatch.targetWithSource",
		"dispatch.active",
		"dispatch.unbound",
		"dispatch.preferred",
		"dispatch.historyModel",
		"dispatch.event",
		"dispatch.health.healthy",
		"dispatch.health.degraded",
		"dispatch.health.open",
		"dispatch.health.half_open",
		"dispatch.health.probing",
		"manual.followRules",
		"manual.followRuleModel",
		"model.maxPR",
		"model.prConcurrency",
	}
	for _, k := range keys {
		m, ok := catalog[k]
		if !ok {
			t.Fatalf("missing i18n catalog key %q", k)
		}
		if m.zh == "" || m.en == "" || m.ja == "" {
			t.Fatalf("incomplete translation for %q: %+v", k, m)
		}
	}
}

func TestPRReasonUsesDispatchWaitReasonForQueuedPR(t *testing.T) {
	f := &fakeClient{}
	a := newTestApp(f)
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	a.now = func() time.Time { return now }

	it := PRItem{
		Key:  "acme/app#42",
		Kind: kindQueued,
		View: engine.PRView{
			Key:    state.NewPRKey("acme", "app", 42),
			Action: policy.ActionRun,
			Reason: policy.ReasonReady,
			Dispatch: &engine.DispatchView{
				Selection:      "@regular",
				Source:         "route",
				SourceLabel:    "route fast",
				PreferredModel: "provider/model-b",
				WaitReason:     engine.WaitReasonModelPRCapacity,
				RecheckAt:      now.Add(5 * time.Minute),
				Candidates: []engine.DispatchCandidate{
					{Model: "provider/model-a", Health: "open", Until: now.Add(10 * time.Minute)},
					{Model: "provider/model-b", Health: "healthy", PRInUse: 8, PRLimit: 8},
				},
			},
		},
	}

	for _, lang := range []string{"zh", "en", "ja"} {
		a.lang = lang
		got := a.prReason(it, false)
		want := a.T("why.model_pr_capacity")
		if got != want {
			t.Fatalf("lang=%s prReason = %q, want %q", lang, got, want)
		}
	}

	// Verify manual review dialog keeps Model empty (follow rules) rather than
	// copying cfg.base.Model as an explicit override.
	a.cfg.base = store.Config{Model: "provider/default-a"}
	a.prs.manual = manualForm{open: true, repo: "acme/app", number: "42"}
	if a.prs.manual.params.Model != "" {
		t.Fatalf("manual dialog unexpectedly pre-populated Model override: %q", a.prs.manual.params.Model)
	}
}
