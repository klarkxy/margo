package api

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/engine/enginetest"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func TestGeneratedReviewAndReplyKinds(t *testing.T) {
	f := newAPIFixtureOpts(t, enginetest.Options{NoAutoStart: true}, stubRepoInfo{})
	h := f.harness
	key := state.NewPRKey("o", "reply-service", 7)
	now := h.Clock.Now()
	review := store.Draft{Owner: key.Owner, Repo: key.Repo, Number: key.Number, HeadSHA: "abcdef0123456789", Rechecks: []finding.Recheck{{ID: "finding"}}}
	replies := []store.Draft{{
		Owner: key.Owner, Repo: key.Repo, Number: key.Number, HeadSHA: review.HeadSHA, Rechecks: review.Rechecks,
		Reply: &store.ReplyDraft{RootID: 91, RequestID: 105, OriginID: "origin", FindingID: "finding"},
	}}
	const parent, child = "0000000000001aaaa", "0000000000002bbbb"
	start := state.AttemptEvent{Ev: state.EvStarted, ID: parent, PR: key.String(), Head: review.HeadSHA, At: now.Add(-time.Minute), Trigger: "watch"}
	finish := state.AttemptEvent{Ev: state.EvFinished, ID: parent, PR: key.String(), Head: review.HeadSHA, At: now, Outcome: state.OutcomeSucceeded}
	if err := h.Store.AppendAttempt(start); err != nil {
		t.Fatal(err)
	}
	// Exercise both ID allocators and the pending-finish recovery path. A
	// parent with linked replies must still be a whole-PR review.
	if err := h.Book.SaveDraftWithReplies(&review, finish, nil, nil, replies); err != nil {
		t.Fatal(err)
	}
	reply := replies[0]
	if review.ID != "reply-service-7-abcdef0-1" || reply.ID != state.ReplyID(91, 105) || len(review.ReplyDraftIDs) != 1 {
		t.Fatalf("unexpected generated pair %q, %q, links %v", review.ID, reply.ID, review.ReplyDraftIDs)
	}
	start.ID, start.Trigger, finish.ID, finish.DraftID = child, "recheck", child, reply.ID
	for _, ev := range []state.AttemptEvent{start, finish} {
		if err := h.Store.AppendAttempt(ev); err != nil {
			t.Fatal(err)
		}
	}
	h.Start()
	h.Barrier()
	c := NewClient("http://"+f.addr, f.token)
	ctx := t.Context()
	want := map[string]store.DraftKind{review.ID: store.DraftKindReview, reply.ID: store.DraftKindReply}
	drafts, err := c.DraftsForTray(ctx)
	if err != nil || len(drafts) != 2 {
		t.Fatalf("drafts: %+v %v", drafts, err)
	}
	for _, d := range drafts {
		if d.Kind == "" || d.Kind != want[d.ID] {
			t.Fatalf("summary %s kind %q", d.ID, d.Kind)
		}
	}
	pulls, _, err := c.Workbench(ctx)
	if err != nil || len(pulls) != 1 || pulls[0].Review.DraftID != review.ID || pulls[0].Review.Attention != "draft" {
		t.Fatalf("workbench: %+v %v", pulls, err)
	}
	timeline, err := c.Timeline(ctx, key, "")
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	for _, ev := range timeline.Events {
		if a := ev.Attempt; a != nil {
			if a.DraftKind == "" || a.DraftKind != want[a.DraftID] {
				t.Fatalf("replayed attempt %+v", a)
			}
			seen++
		}
	}
	if seen != 2 {
		t.Fatalf("got %d attempts", seen)
	}
	// The original client decodes the same list without the additive kind.
	var legacy struct {
		Drafts []struct {
			ID     string `json:"id"`
			Status string `json:"status"`
		} `json:"drafts"`
	}
	if err := c.do(ctx, http.MethodGet, "/api/drafts", nil, &legacy); err != nil || len(legacy.Drafts) != 2 {
		t.Fatalf("legacy client: %+v %v", legacy, err)
	}
	for _, d := range legacy.Drafts {
		if want[d.ID] == "" || d.Status != store.DraftOpen {
			t.Fatalf("legacy record: %+v", d)
		}
	}
}

func TestReviewDraftKindPrecedence(t *testing.T) {
	key := state.NewPRKey("o", "r", 7)
	v := engine.PRView{Key: key, Head: "abc"}
	review := store.Draft{ID: state.ReplyID(2, 3), Owner: key.Owner, Repo: key.Repo, Number: key.Number, HeadSHA: "abc", Status: store.DraftOpen}
	reply := review
	reply.ID = "opaque"
	reply.Reply = &store.ReplyDraft{RootID: 11, RequestID: 13}
	reply.PublishIntent = &store.PublishIntent{ID: "pending"}
	summaries := []store.DraftSummary{store.SummarizeDraft(reply, false), store.SummarizeDraft(review, false)}
	if got := ReviewDraft(v, summaries); got == nil || got.ID != review.ID {
		t.Fatalf("explicit kinds ignored: %+v", got)
	}
	if IsReviewDraft(" \t", "") || IsReviewDraft(" \n", store.DraftKindReview) {
		t.Fatal("blank IDs must never expose review actions")
	}
	if IsReviewDraft("opaque", "future") {
		t.Fatal("unknown kind exposed as review")
	}
	var old []store.DraftSummary
	if err := json.Unmarshal([]byte(`[{"id":"reply-9223372036854775807-99"},{"id":"reply-7-1234567-1"},{"id":"reply-42-91-7-abcdef0-1"}]`), &old); err != nil {
		t.Fatal(err)
	}
	for i, d := range old {
		if IsReviewDraft(d.ID, d.Kind) != (i != 0) {
			t.Fatalf("legacy ID %s", d.ID)
		}
	}
}
