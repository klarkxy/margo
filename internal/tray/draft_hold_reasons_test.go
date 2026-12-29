package tray

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func TestDraftHoldLabels(t *testing.T) {
	for _, tc := range []struct {
		name  string
		draft store.DraftSummary
		want  string
	}{
		{"unknown", store.DraftSummary{}, "delivery.draft"},
		{"manual summary alone", store.DraftSummary{Trigger: "manual"}, "delivery.draft"},
		{"skipped incomplete", store.DraftSummary{PublishStatus: "skipped", PublishReason: engine.ReasonDraftIncomplete}, "delivery.incompleteHold"},
		{"takeover", store.DraftSummary{PublishStatus: "skipped", PublishReason: engine.ReasonManualTakeover}, "delivery.postSkipped"},
		{"deferred", store.DraftSummary{PublishStatus: engine.PublicationDeferred, Incomplete: true, PendingRecheckCount: 1}, "delivery.postDeferred"},
		{"failed", store.DraftSummary{PublishStatus: "failed", Incomplete: true}, "delivery.postFailed"},
		{"unconfirmed", store.DraftSummary{HasPublishIntent: true, PublishStatus: "failed"}, "queue.unconfirmed"},
		{"rechecks", store.DraftSummary{PendingRecheckCount: 1, Incomplete: true}, "delivery.recheck.pending"},
		{"partial coverage alone", store.DraftSummary{CoverageStatus: store.CoveragePartial}, "delivery.incomplete"},
		{"legacy incomplete", store.DraftSummary{Incomplete: true}, "delivery.incomplete"},
	} {
		st := tc.draft
		st.ID, st.Owner, st.Repo, st.Number, st.Status = "d", "acme", "app", 1, store.DraftOpen
		it := classifyPRs(nil, []store.DraftSummary{st})[0]
		if queueFor(it) != queueDraft || !inFilter(it, prFilterAttention) || inFilter(it, prFilterActive) {
			t.Fatalf("%s changed draft membership", tc.name)
		}
		for _, lang := range []string{"zh", "en", "ja"} {
			a := &App{lang: lang}
			label, _ := a.rowStatus(it)
			if label != a.T(tc.want) {
				t.Errorf("%s/%s: got %q, want %q", tc.name, lang, label, a.T(tc.want))
			}
		}
	}
}

func TestDraftHoldAttemptEvidence(t *testing.T) {
	a := &App{lang: "zh"}
	st := &store.DraftSummary{ID: "d", HeadSHA: "abc", Status: store.DraftOpen, Trigger: "manual"}
	at := &engine.AttemptView{DraftID: st.ID, Head: "ABC", Trigger: policy.TriggerManual}
	it := PRItem{Kind: kindDraft, Attention: attnDraft, Draft: st, View: engine.PRView{Last: at}}
	check := func(want string) {
		t.Helper()
		if got, _ := a.itemStatusChip(it); got != a.T(want) {
			t.Fatalf("chip = %q, want %q", got, a.T(want))
		}
	}
	check("delivery.draftOnly")
	at.Head = "def"
	check("delivery.draft")
	at.Head, at.DraftID = st.HeadSHA, "other"
	check("delivery.draft")
	latest := &engine.AttemptView{DraftID: st.ID, Head: st.HeadSHA, Trigger: policy.TriggerManual, Params: &state.ReviewParams{Full: true}}
	it.View.Current = &engine.RunStatus{Latest: latest}
	check("delivery.draftOnly")
	latest.Params.FollowAutoPost = true
	check("delivery.draft")
	at.DraftID = st.ID
	check("delivery.draft")
	latest.Publish = &state.Publication{Status: "skipped", Reason: engine.ReasonDraftIncomplete}
	check("delivery.incompleteHold")
	st.PublishStatus = engine.PublicationDeferred
	check("delivery.postDeferred")
	it.Kind, it.Attention = kindFailed, attnPublishErr
	check("delivery.postFailed")
	if queueFor(it) != queueFailed {
		t.Fatal("publication failure moved out of the failed queue")
	}
	it.Kind, it.Attention, it.View.Publishing = kindRunning, attnNone, true
	check("stage.publishing")
	it.Kind, it.Attention, it.View = kindDraft, attnDraft, engine.PRView{}
	st.PublishStatus = ""
	d := &prDetails{timeline: api.Timeline{Events: []api.TimelineEvent{{Attempt: at}}}}
	if !manualDraftOnly(it, d) {
		t.Fatal("matching manual attempt in timeline was ignored")
	}
	d.timeline.Events = append(d.timeline.Events, api.TimelineEvent{Attempt: latest})
	if manualDraftOnly(it, d) {
		t.Fatal("timeline opt-in was ignored")
	}
}

func TestDraftHoldWorkbench(t *testing.T) {
	dir := os.Getenv("MARGO_WORKBENCH_SHOTS")
	for _, tc := range []struct{ mode, label string }{
		{"manual", "delivery.draftOnly"},
		{"opt-in", "delivery.draft"},
		{"incomplete", "delivery.incompleteHold"},
	} {
		for _, dark := range []bool{false, true} {
			name := "draft-" + tc.mode
			if dark {
				name += "-dark"
			}
			t.Run(name, func(t *testing.T) {
				f := sampleClient()
				if tc.mode == "incomplete" {
					f = deliveryFixture("coverage").fakeClient
				}
				st := &f.drafts[0]
				at := f.prs[2].Last
				at.Trigger, st.Trigger = policy.TriggerManual, "manual"
				if tc.mode == "opt-in" {
					at.Params = &state.ReviewParams{FollowAutoPost: true}
				} else if tc.mode == "incomplete" {
					at.Trigger, st.Trigger = policy.TriggerWatch, "watch"
					st.Incomplete, st.PublishStatus, st.PublishReason = true, "skipped", engine.ReasonDraftIncomplete
					at.Publish = &state.Publication{Status: st.PublishStatus, Reason: st.PublishReason}
				}
				f.attempts[at.PR] = []engine.AttemptView{*at}
				a := newTestApp(f)
				a.drain()
				a.prs.filter, a.prs.scope, a.prs.filterChosen = prFilterAttention, queueDraft, true
				tt := openTester(t, a.View, 1180, 760, ui.TesterOptions{Dark: dark})
				framesUntil(t, tt, func() bool { return a.prs.detail != nil && !a.prs.detail.loading && !a.prs.detail.fetching })
				settleFrames(tt)
				if !tt.HasText("草稿 1") || !tt.HasText(a.T("pr.publish")) || tt.HasText(a.T("delivery.manualReason")) != (tc.mode == "manual") {
					t.Fatalf("unexpected draft detail: %q", tt.Texts())
				}
				count := 0
				for _, s := range tt.Texts() {
					if s == a.T(tc.label) {
						count++
					}
				}
				if count != 2 {
					t.Fatalf("expected the same label in list and detail: %q", tt.Texts())
				}
				if tc.mode == "incomplete" && !tt.HasText(a.T("delivery.skipped")+" · "+a.T("delivery.reason.draft_incomplete")) {
					t.Fatal("missing skip reason")
				}
				if dir != "" {
					if err := os.MkdirAll(dir, 0755); err != nil {
						t.Fatal(err)
					}
					writePNG(t, filepath.Join(dir, name+".png"), tt)
				}
			})
		}
	}
}
