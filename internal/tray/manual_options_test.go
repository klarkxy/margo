package tray

import (
	"context"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/state"
)

type manualReviewClient struct {
	*fakeClient
	requests []state.ReviewParams
}

func (f *manualReviewClient) RequestReview(ctx context.Context, pr string, p state.ReviewParams, via string) (state.PRKey, string, error) {
	f.requests = append(f.requests, p)
	return f.fakeClient.RequestReview(ctx, pr, p, via)
}

func TestManualReviewOptions(t *testing.T) {
	f := &manualReviewClient{fakeClient: sampleClient()}
	a, tt := newWindow(t, f.fakeClient)
	a.client = f
	clickField := func(role ui.AccessRole, key string) {
		t.Helper()
		field, ok := tt.AccessByRole(role, a.T(key))
		if !ok || field.Offscreen {
			t.Fatalf("missing field %s", key)
		}
		tt.ClickAt(field.Bounds.Center())
		settleFrames(tt)
	}
	submit := func() {
		t.Helper()
		click(t, tt, a.T("pr.start"))
		framesUntil(t, tt, func() bool { return !a.isBusy("pr.action") })
		settleFrames(tt)
	}

	click(t, tt, a.T("pr.manual"))
	a.prs.manual.repo = "example/cli#12"
	syncFrame(a, tt)
	if a.prs.manual.advanced || tt.HasText(a.T("set.backend")) {
		t.Fatal("advanced options should start collapsed")
	}
	clickField(ui.RoleTextField, "field.timeout")
	tt.Type("0s")
	click(t, tt, a.T("set.advanced"))
	clickField(ui.RolePopUpButton, "field.intensity")
	click(t, tt, a.T("opt.heavy"))
	clickField(ui.RolePopUpButton, "field.plan")
	click(t, tt, a.T("opt.survey"))
	clickField(ui.RolePopUpButton, "set.backend")
	click(t, tt, a.T("opt.git-tree"))
	submit()
	want := state.ReviewParams{Intensity: "heavy", Plan: "survey", FSBackend: "git-tree", Timeout: "0s"}
	if len(f.requests) != 1 || f.requests[0] != want || a.cfg.dirty() {
		t.Fatalf("unexpected manual review: %+v", f.requests)
	}

	// Expanding advanced options with no prefilled params persists across refreshes,
	// and default intensity/plan show generic "follow config" rather than global values.
	a.prs.manual = manualForm{open: true}
	syncFrame(a, tt)
	settleFrames(tt)
	click(t, tt, a.T("set.advanced"))
	a.bump()
	syncFrame(a, tt)
	if !a.prs.manual.advanced || !tt.HasText(a.T("set.backend")) {
		t.Fatal("manually expanded advanced options collapsed on refresh")
	}
	a.prs.manual.open = false
	syncFrame(a, tt)

	// Suggestions can prefill options without going through a retry, and
	// manually collapsing advanced options stays collapsed across refreshes.
	a.prs.manual = manualForm{open: true, repo: "example/cli", number: "12",
		params: state.ReviewParams{Intensity: "heavy", FollowAutoPost: true}}
	syncFrame(a, tt)
	settleFrames(tt)
	if !a.prs.manual.advanced || !tt.HasText(a.T("opt.heavy")) {
		t.Fatal("prefilled review intensity hidden")
	}
	click(t, tt, a.T("set.advanced"))
	a.bump()
	syncFrame(a, tt)
	if a.prs.manual.advanced {
		t.Fatal("manually collapsed advanced options re-expanded on refresh")
	}
	submit()
	if len(f.requests) != 2 || f.requests[1] != (state.ReviewParams{Intensity: "heavy"}) {
		t.Fatalf("expected inherited timeout and manual publication: %+v", f.requests)
	}

	// Plan and FSBackend prefill also auto-expand advanced options.
	for _, params := range []state.ReviewParams{{Plan: "groups"}, {FSBackend: "layerfs"}} {
		a.prs.manual = manualForm{open: true, repo: "example/cli", number: "12", params: params}
		syncFrame(a, tt)
		settleFrames(tt)
		if !a.prs.manual.advanced || !tt.HasText(a.T("set.backend")) {
			t.Fatalf("advanced options did not expand for %+v", params)
		}
		a.prs.manual.open = false
		syncFrame(a, tt)
	}
}

func TestManualReviewBackendOptionsRegisteredInAllLanguages(t *testing.T) {
	for _, key := range []string{"opt.local", "opt.git-tree", "opt.layerfs", "pr.timeoutInvalid"} {
		m, ok := catalog[key]
		if !ok || m.zh == "" || m.en == "" || m.ja == "" {
			t.Fatalf("missing three-language catalog entry for %q: %+v", key, m)
		}
	}
}

func TestTrialRequiresPositiveTimeout(t *testing.T) {
	a, tt := newWindow(t, sampleGuidedClient())
	click(t, tt, a.T("trial.tune"))
	waitTrial(t, a, tt)
	click(t, tt, a.T("trial.rule"))
	v := waitTrial(t, a, tt)
	click(t, tt, a.T("field.timeout"))
	tt.Key(ui.Cmd, ui.KeyA)
	tt.Type("0s")
	if v.duration != "0s" || !tt.HasText(a.T("trial.invalid")) || a.trialActionReady(v) {
		t.Fatal("a persistent rule accepted a zero timeout")
	}
}
