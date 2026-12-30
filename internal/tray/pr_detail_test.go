package tray

import (
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/policy"
)

func TestDraftOpensWithFindingsVisible(t *testing.T) {
	f := sampleClient()
	draft := f.full["draft-chat-7"]
	draft.Findings = append(draft.Findings,
		finding.Finding{ID: "i1", Kind: finding.KindBug, Path: "internal/stream/note.go", StartLine: 10, Severity: finding.SeverityInfo, Title: "info note stays folded"},
		finding.Finding{ID: "o1", Kind: finding.KindBug, Path: "internal/stream/other.go", StartLine: 15, Severity: finding.Severity("custom"), Title: "other note stays folded"},
	)
	f.full["draft-chat-7"] = draft

	a, tt := newWindow(t, f)
	a.OpenNotification(EventDraftReady{Repo: "example/chat", Number: 7})
	group := a.T("severity.critical") + "   1"
	framesUntil(t, tt, func() bool { return tt.HasText(group) })
	settleFrames(tt)
	if !tt.HasText(a.T("pr.include")) {
		t.Fatalf("findings are still folded: %q", tt.Texts())
	}
	for _, sev := range []string{"critical", "error", "warning"} {
		if open := a.prs.detail.opened["severity-"+sev]; open == nil || !*open {
			t.Fatalf("severity %q should start open", sev)
		}
	}
	for _, sev := range []string{"info", "other"} {
		if open := a.prs.detail.opened["severity-"+sev]; open == nil || *open {
			t.Fatalf("severity %q should start folded", sev)
		}
	}
	if tt.HasText("info note stays folded") || tt.HasText("other note stays folded") {
		t.Fatalf("minor findings should start folded: %q", tt.Texts())
	}
	// The reader's own choice survives a refresh of the same draft.
	click(t, tt, group)
	settleFrames(tt)
	if open := *a.prs.detail.opened["severity-critical"]; open {
		t.Fatal("severity group did not fold")
	}
	syncFrame(a, tt)
	if *a.prs.detail.opened["severity-critical"] {
		t.Fatal("refresh reopened a folded group")
	}
	publish, ok := tt.Find(a.T("pr.publish"))
	more, okMore := tt.Find(a.T("common.more"))
	if !ok || !okMore || publish.X >= more.X || tt.HasText(a.T("pr.discard")) {
		t.Fatalf("discard must be away from publish: %+v %+v", publish, more)
	}
	click(t, tt, a.T("common.more"))
	syncFrame(a, tt)
	link, okLink := tt.Find(a.T("common.openGH"))
	discard, okDiscard := tt.Find(a.T("pr.discard"))
	if !okLink || !okDiscard || discard.Y <= link.Y {
		t.Fatalf("discard must be last in More: %q", tt.Texts())
	}
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if tt.HasText(a.T("pr.discard")) || a.prs.dialog.open {
		t.Fatal("dismissing the menu must leave the draft alone")
	}
}

func TestModelFailurePutsRetryBeforeModels(t *testing.T) {
	f := sampleClient()
	for i := range f.prs {
		if f.prs[i].Key.String() == "acme/web-app#4616" && f.prs[i].Last != nil {
			f.prs[i].Last.ErrorClass = policy.ErrClassProviderTransient
			f.prs[i].Last.Error = "model API returned HTTP 429: rate_limited"
		}
	}
	a, tt := newWindow(t, f)
	a.openPR("acme/web-app", 4616)
	framesUntil(t, tt, func() bool { return tt.HasText(a.T("failure.models")) })
	settleFrames(tt)
	retry, okRetry := tt.Find(a.T("common.retry"))
	models, okModels := tt.Find(a.T("failure.models"))
	link, okLink := tt.Find(a.T("common.more"))
	if !okRetry || !okModels || !okLink || retry.X >= models.X || models.X >= link.X {
		t.Fatalf("unexpected model failure button order: retry=%+v models=%+v link=%+v", retry, models, link)
	}
}
