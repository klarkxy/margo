package tray

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/review"
)

func TestWorkbenchShotsDispatch(t *testing.T) {
	dir := os.Getenv("MARGO_WORKBENCH_SHOTS")
	if dir == "" {
		t.Skip("set MARGO_WORKBENCH_SHOTS to render dispatch diagnostics")
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	for _, lang := range []string{"zh", "en", "ja"} {
		for _, theme := range []string{"light", "dark"} {
			t.Run(lang+"-"+theme, func(t *testing.T) {
				f := sampleClient()
				for i := range f.prs {
					if f.prs[i].Key == mustKey("example/archive#8") {
						f.prs[i].Dispatch = &engine.DispatchView{Selection: "@daily", Source: "config", PreferredModel: "provider/model-c", Candidates: []engine.DispatchCandidate{{Model: "provider/model-c", Health: "probing", PRInUse: 1, PRLimit: 15, WorkerInUse: 1}}}
					}
				}
				a := newTestApp(f)
				a.drain()
				defer a.stopAssistantStream()
				a.navigate(PagePRs)
				a.mu.Lock()
				a.lang = lang
				a.mu.Unlock()
				until := time.Now().Add(10 * time.Minute)
				a.snap.Status.WaitingPRs = 3
				a.snap.Status.Concurrency = 10
				a.snap.Status.Workers = &review.PoolSnapshot{Active: 25, Limit: 40}
				a.snap.Status.Models = []engine.ModelStatus{
					{Model: "provider/model-a", Health: "open", Cause: "provider_transient", Until: until, WaitingPRs: 3},
					{Model: "provider/model-b", Health: "healthy", PRInUse: 8, PRLimit: 8, WorkerInUse: 24, WorkerReserved: 2, WorkerLimit: 32, WaitingPRs: 2},
					{Model: "provider/model-c", Health: "probing", PRInUse: 1, PRLimit: 15, WorkerInUse: 1},
				}
				for i := range a.snap.Items {
					it := &a.snap.Items[i]
					if it.Key != "acme/web-app#4616" {
						continue
					}
					it.Kind, it.Attention, it.Reason = kindQueued, attnNone, string(policy.ReasonReady)
					it.View.Action, it.View.Reason = policy.ActionRun, policy.ReasonReady
					it.View.Last.Model = "provider/history"
					idx := 0
					it.View.Dispatch = &engine.DispatchView{Selection: "@regular", Source: "route", RuleName: "review", RuleIndex: &idx, PoolStrategy: "failover", PreferredModel: "provider/model-b", WaitReason: engine.WaitReasonModelPRCapacity, ExtraReasons: []string{engine.WaitReasonBreakerOpen}, Candidates: []engine.DispatchCandidate{
						{Model: "provider/model-a", Health: "open", Cause: "provider_transient", Until: until},
						{Model: "provider/model-b", Health: "healthy", PRInUse: 8, PRLimit: 8, WorkerInUse: 24, WorkerReserved: 2, WorkerLimit: 32},
					}}
				}
				a.openPR("acme/web-app", 4616)
				tt := openTester(t, a.View, 1164, 840, ui.TesterOptions{Dark: theme == "dark"})
				shot := func(name string) {
					syncFrame(a, tt)
					settleFrames(tt)
					writePNG(t, filepath.Join(dir, "dispatch-"+name+"-"+lang+"-"+theme+".png"), tt)
				}
				settleFrames(tt)
				framesUntil(t, tt, func() bool { return a.prs.detail != nil && !a.prs.detail.loading })
				d := a.prs.detail
				d.timeline.Dispatch = []engine.DispatchEvent{{At: time.Now(), Selection: "@regular", PreferredModel: "provider/model-b", WaitReason: engine.WaitReasonModelPRCapacity}}
				d.timelineRev++
				shot("pr")
				click(t, tt, a.T("pr.dispatch"))
				shot("expanded")
				click(t, tt, a.T("service.details"))
				settleFrames(tt)
				click(t, tt, a.T("dispatch.models"))
				shot("health")
				click(t, tt, a.T("common.close"))
				a.prs.manual = manualForm{open: true, repo: "acme/web-app", number: "4616"}
				shot("manual")
				click(t, tt, a.T("common.cancel"))
				for i := range a.snap.Items {
					it := &a.snap.Items[i]
					if it.Key == "example/core#414" {
						it.View.Dispatch = &engine.DispatchView{
							Selection: "@regular", Source: "manual", PreferredModel: "provider/model-a", ActiveModel: "provider/model-b",
							Candidates: []engine.DispatchCandidate{{Model: "provider/model-a", Health: "degraded"}, {Model: "provider/model-b", Health: "healthy", PRInUse: 1, WorkerInUse: 2}},
						}
					}
				}
				a.openPR("example/core", 414)
				shot("active")
				a.openPR("example/archive", 8)
				syncFrame(a, tt)
				click(t, tt, a.T("pr.dispatch"))
				framesUntil(t, tt, func() bool {
					d := a.prs.detail
					return d != nil && !d.loading && d.fullDispatch != nil && tt.HasText(a.capacityText(1, 15, 1, 0, 0))
				})
				shot("compact")
			})
		}
	}
}
