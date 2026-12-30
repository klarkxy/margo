package tray

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/assistant"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func sampleGuidedClient() *fakeClient {
	f := sampleClient()
	f.config.Config.Repos[0].Timeout = "20m"
	f.config.Config.Routes = []store.RouteConfig{
		{Name: "External", Repos: []string{"acme/web-app"}, Authors: []string{"alice", "dave"}, Timeout: "10m"},
		{Name: "Review", Action: store.RouteActionReview},
	}
	f.attempts["acme/web-app#4616"][1].ErrorClass = policy.ErrClassTimeout
	return f
}

func waitTrial(t *testing.T, a *App, tt *ui.Tester) *reviewTrial {
	t.Helper()
	framesUntil(t, tt, func() bool { return a.trial != nil && !a.trial.loading })
	settleFrames(tt)
	if a.trial.errorText != "" || len(a.trial.effects) == 0 {
		t.Fatalf("trial not ready: %v %q", a.trial.errorText, tt.Texts())
	}
	return a.trial
}

func TestGuidedRetryBranches(t *testing.T) {
	f := sampleGuidedClient()
	f.config.Config.Watch.AutoPost = false
	a, tt := newWindow(t, f)
	framesUntil(t, tt, func() bool { return tt.HasText(a.Tf("trial.timeouts", 2)) })
	click(t, tt, a.T("trial.tune"))
	v := waitTrial(t, a, tt)
	if v.mode != trialOnce || v.duration != "15m" || v.rule != 0 || !a.trialActionReady(v) {
		t.Fatalf("unexpected initial trial %s %q %d %v", v.mode, v.duration, v.rule, tt.Texts())
	}
	check := func(want ...string) {
		t.Helper()
		var got []string
		for _, row := range v.effects {
			got = append(got, a.settingValue(settingOf(row.After, "timeout")))
		}
		if !reflect.DeepEqual(want, got) {
			t.Fatalf("scope %q %q want %q", v.mode, got, want)
		}
	}
	check("15m", "20m", "10m")
	click(t, tt, a.T("trial.repo"))
	waitTrial(t, a, tt)
	check("10m", "25m", "10m")
	if a.cfg.dirty() || !tt.HasText(a.Tf("trial.covered", a.settingOrigin(settingOf(v.effects[0].After, "timeout")), "10m")) {
		t.Fatalf("override missing: %q", tt.Texts())
	}
	click(t, tt, a.T("trial.rule"))
	waitTrial(t, a, tt)
	check("15m", "20m", "15m")
	click(t, tt, a.T("guide.take"))
	waitForApplied(t, a, tt)
	if a.cfg.dirty() || a.cfg.base.Routes[0].Timeout != "15m" || a.cfg.base.Repos[0].Timeout != "20m" || !f.called("save config") {
		t.Fatal("rule not applied")
	}
	click(t, tt, a.T("common.more"))
	click(t, tt, a.T("trial.effective"))
	v = waitTrial(t, a, tt)
	if v.mode != trialInspect || settingOf(v.effects[0].Before, "timeout").Value != "15m0s" {
		t.Fatalf("bad saved comparison: %q", tt.Texts())
	}
	click(t, tt, a.T("trial.once"))
	waitTrial(t, a, tt)
	click(t, tt, a.T("trial.checkRetry"))
	if !a.prs.manual.open || a.prs.manual.params.Timeout != "20m" || a.prs.manual.params.FollowAutoPost || a.prs.manual.retryID != "att-fail" {
		t.Fatalf("retry %+v", a.prs.manual)
	}
	if a.cfg.work.Routes[0].Timeout != "15m" || f.called("retry acme/web-app#4616 att-fail aaa111 reviewer") {
		t.Fatal("lost edits or auto-dispatched")
	}
	click(t, tt, a.T("pr.start"))
	framesUntil(t, tt, func() bool { return !a.isBusy("pr.action") })
	if !f.called("retry acme/web-app#4616 att-fail aaa111 reviewer") {
		t.Fatal("no targeted retry")
	}
}

func TestGuidedTrialRejectsStaleDraftAndPR(t *testing.T) {
	f := sampleGuidedClient()
	a, tt := newWindow(t, f)
	click(t, tt, a.T("trial.tune"))
	v := waitTrial(t, a, tt)
	it, _ := a.selectedPR()
	for i := range a.snap.Items {
		if a.snap.Items[i].Key == it.Key {
			a.snap.Items[i].View.Head = "new"
		}
	}
	a.acceptTrial(v)
	if a.prs.manual.open || a.cfg.dirty() {
		t.Fatal("stale retry was opened")
	}
	a.openPR("acme/web-app", 4616)
	if a.trial != nil {
		t.Fatal("stale trial after navigation")
	}
	if validManualTimeout("bad") || validManualTimeout("-10m") || !validManualTimeout("0s") || !validManualTimeout("1m30s") {
		t.Fatal("timeout validation")
	}
}

func TestGuidedFocusIsExplicitAndPinned(t *testing.T) {
	f := sampleGuidedClient()
	a, tt := newWindow(t, f)
	defer a.stopAssistantStream()
	click(t, tt, a.T("guide.diagnose"))
	framesUntil(t, tt, func() bool { return a.assistant.loaded })
	if !a.assistant.drawer || a.page != string(PagePRs) || a.assistant.focus.PR != "acme/web-app#4616" || a.assistant.focus.Attempt != "att-fail" || a.assistant.input != a.T("guide.failurePrompt") || len(f.assistant.Messages) != 0 {
		t.Fatal("context not pinned or sent without consent")
	}
	click(t, tt, a.T("asst.send"))
	framesUntil(t, tt, func() bool { return !a.isBusy("assistant.send") && len(a.assistant.snap.Messages) == 2 })
	if !tt.HasText("Received: " + a.T("guide.failurePrompt")) {
		t.Fatalf("response not shown in drawer: %q", tt.Texts())
	}
	click(t, tt, a.T("guide.full"))
	if a.page != string(PageAssistant) || a.assistant.drawer || a.assistant.focus.PR != "acme/web-app#4616" {
		t.Fatal("lost focus on expand")
	}
	click(t, tt, a.T("nav.usage"))
	click(t, tt, a.T("usage.7d"))
	click(t, tt, a.T("guide.inspectUsage"))
	if a.assistant.focus.Window != "7d" || !a.assistant.drawer || a.assistant.input != a.T("guide.usagePrompt") {
		t.Fatal("usage context")
	}
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if a.assistant.drawer {
		t.Fatal("escape failed")
	}
	a.askAt(assistant.Focus{Area: "review", PR: "acme/app#2"}, "new question")
	syncFrame(a, tt)
	if a.assistant.suggestion == "" || a.assistant.focus.Window != "7d" {
		t.Fatal("new PR retargeted unsent question")
	}
	click(t, tt, a.T("common.cancel"))
	if a.assistant.input != a.T("guide.usagePrompt") || a.assistant.focus.Window != "7d" {
		t.Fatal("lost original draft or focus")
	}
}

func TestGuidedLegacyServiceReadOnly(t *testing.T) {
	f := sampleClient()
	f.status.AssistantDrafts = false
	a, tt := newWindow(t, f)
	defer a.stopAssistantStream()
	click(t, tt, a.T("nav.assistant"))
	a.sendAssistant("try to save")
	if !tt.HasText(a.T("guide.upgrade")) || a.isBusy("assistant.send") || f.called("assistant send try to save") {
		t.Fatal("fell back to immediate-write service")
	}
}

type proposalClient struct {
	*fakeClient
	started, resume chan struct{}
}

func (f *proposalClient) ResolveAssistantProposal(ctx context.Context, q assistant.ProposalDecision) (assistant.ProposalResult, error) {
	close(f.started)
	select {
	case <-ctx.Done():
		return assistant.ProposalResult{}, ctx.Err()
	case <-f.resume:
	}
	cfg := cloneConfig(*q.Draft)
	cfg.Concurrency = 3
	cfg.Watch.AutoPost = true
	return assistant.ProposalResult{Config: &cfg}, nil
}

func populateGuidedProposal(f *fakeClient) {
	f.config.Config.Watch.AutoPost = false
	f.assistant = assistant.Snapshot{SessionID: "example", Messages: []assistant.Message{
		{ID: "q", Role: "user", Context: &assistant.Focus{Area: "settings", Section: "schedule"}, Blocks: []assistant.Block{{Kind: assistant.BlockText, Text: "并行审查 3 条 PR，开启自动发布。"}}},
		{ID: "a", Role: "assistant", Blocks: []assistant.Block{{Kind: assistant.BlockText, Text: "我准备了两项设置建议。保存前还要核对受影响的仓库。"}}},
	}, Proposal: &assistant.Proposal{ID: "a", Revision: "rev-1", Changes: []assistant.FieldChange{
		{Field: "concurrency", Before: "10", After: "3"}, {Field: "watch.auto_post", Before: "false", After: "true"},
	}}}
}

func TestGuidedProposalDoesNotOverwriteEdits(t *testing.T) {
	for _, changed := range []bool{false, true} {
		f := sampleClient()
		populateGuidedProposal(f)
		client := &proposalClient{f, make(chan struct{}), make(chan struct{})}
		a, tt := newWindow(t, f)
		a.client = client
		a.cfg.work.Language = "ja"
		click(t, tt, a.T("nav.assistant"))
		framesUntil(t, tt, func() bool { return a.assistant.snap.Proposal != nil })
		if a.assistantReady() {
			t.Fatal("proposal can be superseded")
		}
		click(t, tt, a.T("guide.take"))
		select {
		case <-client.started:
		case <-time.After(time.Second):
			t.Fatal("no resolution")
		}
		if changed {
			a.cfg.work.Language = "en"
		}
		close(client.resume)
		framesUntil(t, tt, func() bool { return !a.isBusy("assistant.proposal") })
		a.stopAssistantStream()
		if f.called("save config") {
			t.Fatal("saved before user requested")
		}
		if changed {
			if a.cfg.work.Language != "en" || a.cfg.work.Concurrency != 10 || a.cfg.work.Watch.AutoPost {
				t.Fatal("overwrote new local changes")
			}
		} else {
			if a.cfg.work.Language != "ja" || a.cfg.work.Concurrency != 3 || !a.cfg.work.Watch.AutoPost {
				t.Fatal("failed to retain user changes")
			}
			framesUntil(t, tt, func() bool { return a.cfg.confirm != nil })
			if f.called("save config") {
				t.Fatal("bypassed auto-post confirmation")
			}
		}
	}
}

func TestWorkbenchShotsGuided(t *testing.T) {
	dir := os.Getenv("MARGO_WORKBENCH_SHOTS")
	if dir == "" {
		t.Skip("set MARGO_WORKBENCH_SHOTS to render screenshots")
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	for _, dim := range []struct {
		name string
		w, h float32
	}{{"wide", 1180, 760}, {"small", 800, 560}} {
		for _, dark := range []bool{false, true} {
			f := sampleGuidedClient()
			a := newTestApp(f)
			a.OpenURL = func(string) error { return nil }
			tt, done := newScopedTester(t, a.View, dim.w, dim.h, ui.TesterOptions{Dark: dark})
			shot := func(name string) {
				settleFrames(tt)
				if dark {
					name += "-dark"
				}
				writePNG(t, filepath.Join(dir, "guided-"+dim.name+"-"+name+".png"), tt)
			}
			settleFrames(tt)
			framesUntil(t, tt, func() bool { return a.prs.detail != nil && !a.prs.detail.loading })
			shot("inbox")
			click(t, tt, a.T("common.more"))
			shot("more")
			tt.Key(0, ui.KeyEscape)
			tt.Frame()
			click(t, tt, a.T("trial.tune"))
			waitTrial(t, a, tt)
			shot("once")
			click(t, tt, a.T("trial.repo"))
			waitTrial(t, a, tt)
			shot("repo")
			click(t, tt, a.T("trial.effective"))
			waitTrial(t, a, tt)
			click(t, tt, a.T("trial.sources"))
			shot("sources")
			a.trial.open = false
			syncFrame(a, tt)
			click(t, tt, a.T("guide.diagnose"))
			framesUntil(t, tt, func() bool { return a.assistant.loaded })
			shot("drawer")
			a.stopAssistantStream()
			done()
			f = sampleClient()
			populateGuidedProposal(f)
			a = newTestApp(f)
			a.drain()
			a.jumpSettings("schedule")
			a.settings.section = 3
			a.askAt(assistant.Focus{Area: "settings", Section: "schedule"}, "")
			tt, done = newScopedTester(t, a.View, dim.w, dim.h, ui.TesterOptions{Dark: dark})
			framesUntil(t, tt, func() bool { return a.assistant.snap.Proposal != nil })
			shot("proposal")
			a.stopAssistantStream()
			done()
		}
	}
}

func TestGuidedFailureStreakRequiresEvidence(t *testing.T) {
	f := sampleGuidedClient()
	it := classifyPRs(f.prs, f.drafts)
	for _, item := range it {
		if !strings.HasSuffix(item.Key, "#4616") {
			continue
		}
		rows := f.attempts[item.Key]
		rows = append(rows, engine.AttemptView{ID: "older", Head: "other", Outcome: state.OutcomeTimedOut})
		if count, timed := consecutiveFailures(item, api.BuildTimeline(nil, rows, 0)); count != 2 || !timed {
			t.Fatalf("failures %d %t", count, timed)
		}
		rows[1].Outcome = state.OutcomeSucceeded
		if count, _ := consecutiveFailures(item, api.BuildTimeline(nil, rows, 0)); count != 1 {
			t.Fatal(count)
		}
	}
}
