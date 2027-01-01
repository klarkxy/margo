package tray

import (
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
)

func TestDispatchTranslationsAndWaitReasonsAllThreeLanguages(t *testing.T) {
	keys := []string{
		"why.failed",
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
		"dispatch.global",
		"dispatch.candidatesUnknown",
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
		if waitBucketFor(it) == waitReady {
			t.Fatal("capacity-blocked PR shown as ready")
		}
		got := a.prReason(it, false)
		want := a.T("why.model_pr_capacity")
		if got != want {
			t.Fatalf("lang=%s prReason = %q, want %q", lang, got, want)
		}
	}
}

func TestManualDispatchFollowsRulesAfterOverride(t *testing.T) {
	f := &manualReviewClient{fakeClient: sampleClient()}
	if f.config.Config.Model == "" {
		t.Fatal("fixture needs a configured default model")
	}
	for i := range f.prs {
		f.prs[i].Dispatch = &engine.DispatchView{Source: "manual", Selection: "provider/previous"}
	}
	a, tt := newWindow(t, f.fakeClient)
	a.client = f
	click(t, tt, a.T("pr.manual"))
	a.prs.manual.repo = "example/cli#12"
	syncFrame(a, tt)
	if tt.HasText(a.Tf("manual.followRuleModel", "provider/previous")) {
		t.Fatal("previous override shown as inherited model")
	}
	click(t, tt, a.T("pr.start"))
	framesUntil(t, tt, func() bool { return !a.isBusy("pr.action") })
	if len(f.requests) != 1 || f.requests[0].Model != "" {
		t.Fatalf("manual request should inherit model: %+v", f.requests)
	}
}

func TestPRDispatchDetailsAndRepeatedTransitions(t *testing.T) {
	f := sampleClient()
	for i := range f.prs {
		if f.prs[i].Key == mustKey("acme/web-app#4616") {
			f.prs[i].Dispatch = &engine.DispatchView{Selection: "@pool", Error: "invalid selection"}
		}
	}
	a, tt := newWindow(t, f)
	framesUntil(t, tt, func() bool { return a.prs.detail != nil && !a.prs.detail.loading })
	d := a.prs.detail
	x := engine.DispatchEvent{At: time.Now(), Selection: "provider/one", ActiveModel: "provider/one"}
	y := engine.DispatchEvent{At: x.At, ActiveModel: "provider/two"}
	d.timeline.Dispatch = []engine.DispatchEvent{x, y, x, x}
	d.timelineRev++
	syncFrame(a, tt)
	if !tt.HasText(a.T("why.model_resolve_error")) || tt.HasText("@pool") || tt.HasText("provider/one") {
		t.Fatal(tt.Texts())
	}
	click(t, tt, a.T("pr.timeline"))
	text := strings.Join(tt.Texts(), "\n")
	if strings.Count(text, "provider/one") != 2 || strings.Count(text, "provider/two") != 1 {
		t.Fatal(text)
	}
}

func TestDispatchUpdatesHeaderAndTimeline(t *testing.T) {
	a := newTestApp(sampleClient())
	a.drain()
	it := PRItem{Key: "example/cli#12", Kind: kindQueued, View: engine.PRView{Key: mustKey("example/cli#12"), Dispatch: &engine.DispatchView{Version: 1, Source: "manual", Selection: "provider/model-a"}}}
	d := a.details(it)
	settle(t, a, func() bool { return !d.loading })
	st := prDetailState{ok: true, it: it, detail: d}
	if text := a.dispatchSummaryText(it); !strings.Contains(text, a.T("dispatch.source.manual")) || !strings.Contains(text, a.T("dispatch.unbound")) {
		t.Fatal(text)
	}
	key := a.headerKey(st)
	it.View.Dispatch.SourceLabel = "updated"
	if a.headerKey(st) == key {
		t.Fatal("source label did not invalidate the header")
	}
	rev := d.timelineRev
	it.View.Dispatch.Version++
	a.details(it)
	settle(t, a, func() bool { return !d.loading })
	if d.timelineRev <= rev {
		t.Fatal("dispatch-only transition left the timeline stale")
	}
}
