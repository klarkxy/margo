package tray

import "testing"

func TestDraftOpensWithFindingsVisible(t *testing.T) {
	f := sampleClient()
	a, tt := newWindow(t, f)
	a.OpenNotification(EventDraftReady{Repo: "klarkxy/dorothy", Number: 7})
	group := a.T("severity.critical") + "   1"
	framesUntil(t, tt, func() bool { return tt.HasText(group) })
	settleFrames(tt)
	if !tt.HasText(a.T("pr.include")) {
		t.Fatalf("findings are still folded: %q", tt.Texts())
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
	link, okLink := tt.Find(a.T("common.openGH"))
	discard, okDiscard := tt.Find(a.T("pr.discard"))
	if !ok || !okLink || !okDiscard || publish.X >= link.X || link.X >= discard.X {
		t.Fatalf("discard sits beside publish: %+v %+v %+v", publish, link, discard)
	}
}
