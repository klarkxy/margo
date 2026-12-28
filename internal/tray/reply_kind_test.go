package tray

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

// Old services sent no kind. Their workbench could also omit the draft
// even when the paginated draft endpoint had an actionable review.
func TestLegacyReplyNamedRepositories(t *testing.T) {
	for _, repo := range []string{"reply-service", "reply", "reply-42-91"} {
		t.Run(repo, func(t *testing.T) {
			key := state.NewPRKey("o", repo, 7)
			review := store.DraftSummary{ID: repo + "-7-1234567-1", Owner: "o", Repo: repo, Number: 7, HeadSHA: "123456789", Status: store.DraftOpen}
			reply := review
			reply.ID = state.ReplyID(42, 91)
			reply.HasPublishIntent = true
			reply.PublishIntentID = "reply-receipt"
			drafts := []store.DraftSummary{reply, review}
			var n notifyTracker
			n.observe(nil, nil)
			rows := inbox([]api.WorkbenchPull{{PRView: engine.PRView{Key: key, Head: review.HeadSHA}, Review: api.ReviewState{State: "done"}}}, drafts)
			if len(rows) != 1 || rows[0].Attention != attnDraft || rows[0].Draft == nil || rows[0].Draft.ID != review.ID {
				t.Fatalf("review missing or reply selected: %+v", rows)
			}
			if orphan := inbox(nil, drafts); len(orphan) != 1 || orphan[0].Draft.ID != review.ID {
				t.Fatalf("orphan review: %+v", orphan)
			}
			drafts[0].HasPublishIntent = false
			events := n.observe(rows, drafts)
			if len(events) != 1 {
				t.Fatalf("ready events: %+v", events)
			}
			if ready, ok := events[0].(EventDraftReady); !ok || ready.DraftID != review.ID {
				t.Fatalf("ready: %+v", events)
			}
			for i := range drafts {
				drafts[i].Status = store.DraftPosted
			}
			events = n.observe(nil, drafts)
			if len(events) != 1 {
				t.Fatalf("posted events: %+v", events)
			}
			if posted, ok := events[0].(EventDraftPosted); !ok || posted.DraftID != review.ID {
				t.Fatalf("posted: %+v", events)
			}
			if len(n.observe(nil, drafts)) != 0 {
				t.Fatal("duplicate notification")
			}
		})
	}
}

func TestShotsReplyNamedReview(t *testing.T) {
	for _, dark := range []bool{false, true} {
		f := sampleClient()
		key := state.NewPRKey("o", "reply-service", 7)
		review := f.full["draft-dorothy-7"]
		review.ID, review.Owner, review.Repo, review.HeadSHA = "reply-service-7-aaa111-1", key.Owner, key.Repo, "aaa111"
		review.CreatedAt = time.Now()
		reply := store.Draft{ID: state.ReplyID(91, 105), Owner: key.Owner, Repo: key.Repo, Number: key.Number, HeadSHA: review.HeadSHA, Status: store.DraftOpen, Reply: &store.ReplyDraft{RootID: 91, RequestID: 105}, PublishIntent: &store.PublishIntent{ID: "check-reply"}}
		f.full[review.ID], f.full[reply.ID] = review, reply
		f.drafts = []store.DraftSummary{store.SummarizeDraft(reply, false), store.SummarizeDraft(review, false)}
		for i := range f.drafts {
			f.drafts[i].ReviewLogin = f.auth.VerifiedLogin
		}
		f.inventory.Repos = append(f.inventory.Repos, engine.WatchRepo{Name: key.FullName(), ReadPulls: "ok"})
		f.prs = []engine.PRView{{Key: key, Title: review.Title, Head: review.HeadSHA, State: "open"}}
		a := newTestApp(f)
		a.OpenURL = func(string) error { return nil }
		tt, done := newScopedTester(t, a.View, 800, 560, ui.TesterOptions{Dark: dark})
		framesUntil(t, tt, func() bool { return a.prs.detail != nil && !a.prs.detail.fetching && !a.prs.detail.loading })
		settleFrames(tt)
		if a.prs.detail.draft.ID != review.ID || !tt.HasText(a.T("pr.publish")) || !tt.HasText(a.T("pr.discard")) || tt.HasText(a.T("pr.reconcile")) {
			t.Fatalf("incorrect review controls: %v", tt.Texts())
		}
		if dir := os.Getenv("MARGO_SHOTS"); dir != "" {
			if err := os.MkdirAll(dir, 0755); err != nil {
				t.Fatal(err)
			}
			name := "reply-service"
			if dark {
				name += "-dark"
			}
			writePNG(t, filepath.Join(dir, name+".png"), tt)
		}
		click(t, tt, a.T("pr.publish"))
		framesUntil(t, tt, func() bool { return a.prs.dialog.open })
		if q := a.prs.dialog; q.id != review.ID || !a.reviewValid(q) {
			t.Fatalf("preview not bound to review: %+v", q)
		}
		click(t, tt, a.T("common.cancel"))
		if f.called("post "+review.ID) || f.called("post "+reply.ID) {
			t.Fatal("preview wrote a draft")
		}
		done()
	}
}

func TestAttemptHistoryFiltersOnlyReplies(t *testing.T) {
	for _, tc := range []struct {
		id   string
		kind store.DraftKind
		show bool
	}{
		{"reply-service-7-abcdef0-1", "", true},
		{state.ReplyID(91, 105), "", false},
		{"opaque", store.DraftKindReply, false},
		{state.ReplyID(91, 105), store.DraftKindReview, true},
	} {
		a := newTestApp(sampleClient())
		a.drain()
		d := &prDetails{opened: map[string]*bool{}}
		*d.expanded("attempt-old") = true
		at := &engine.AttemptView{ID: "old", DraftID: tc.id, DraftKind: tc.kind, Outcome: state.OutcomeSucceeded}
		tt, done := newScopedTester(t, func() { a.attemptRow(d, at) }, 800, 560, ui.TesterOptions{})
		tt.Frame()
		if tt.HasText(a.T("pr.older")) != tc.show {
			t.Errorf("history button for %q (%s): %v", tc.id, tc.kind, tt.Texts())
		}
		done()
	}
}

func TestLegacyReplyNamedAttemptDetail(t *testing.T) {
	f := sampleClient()
	a := newTestApp(f)
	a.drain()
	key := state.NewPRKey("o", "reply-service", 7)
	draft := store.Draft{ID: "reply-service-7-abcdef0-1", Owner: key.Owner, Repo: key.Repo, Number: key.Number, HeadSHA: "abcdef0123", CreatedAt: time.Now(), Status: store.DraftPosted}
	f.full[draft.ID] = draft
	last := &engine.AttemptView{ID: "last", PR: key.String(), Head: draft.HeadSHA, DraftID: draft.ID}
	it := PRItem{Key: key.String(), Kind: kindDone, View: engine.PRView{Key: key, Head: last.Head, Last: last}}
	d := a.details(it)
	settle(t, a, func() bool { return !d.loading && !d.fetching })
	if d.draft.ID != draft.ID || d.draftErr != nil {
		t.Fatalf("history fallback lost review %q: %v", d.draft.ID, d.draftErr)
	}
	last.DraftID = state.ReplyID(42, 91)
	d = a.details(it)
	settle(t, a, func() bool { return !d.loading && !d.fetching })
	if d.draftID != "" || d.draftErr != nil {
		t.Fatalf("reply shown as review: %q %v", d.draftID, d.draftErr)
	}
}
