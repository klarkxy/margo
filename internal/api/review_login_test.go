package api

import (
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/engine/enginetest"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

// Read the actual replayed journal through the local HTTP client. A review
// belongs to the original attempt, irrespective of the current viewer.
func TestWorkbenchReviewLoginFromJournal(t *testing.T) {
	f := newAPIFixtureOpts(t, enginetest.Options{NoAutoStart: true}, stubRepoInfo{})
	key := state.NewPRKey("org", "app", 41)
	draft := store.Draft{Owner: key.Owner, Repo: key.Repo, Number: key.Number, HeadSHA: "abc", Status: store.DraftOpen}
	if err := f.harness.Book.SaveDraft(&draft); err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(-time.Hour)
	for _, e := range []state.AttemptEvent{
		{Ev: state.EvStarted, ID: "a-1", At: at, Login: "alice", PR: key.String(), Head: "abc", Trigger: "manual"},
		{Ev: state.EvFinished, ID: "a-1", At: at.Add(time.Minute), PR: key.String(), Outcome: state.OutcomeSucceeded, DraftID: draft.ID},
		{Ev: state.EvPublished, ID: "a-1", At: at.Add(90 * time.Second), DraftID: draft.ID, Publish: &state.Publication{Status: "skipped"}},
		{Ev: state.EvStarted, ID: "b-1", At: at.Add(2 * time.Minute), PR: key.String(), Head: "abc", Trigger: "manual"},
		{Ev: state.EvFinished, ID: "b-1", At: at.Add(3 * time.Minute), Login: "bob", PR: key.String(), Outcome: state.OutcomeFailed},
	} {
		if err := f.harness.Store.AppendAttempt(e); err != nil {
			t.Fatal(err)
		}
	}
	f.harness.Start()
	f.harness.Barrier()
	c, err := DiscoverIn(f.state)
	if err != nil {
		t.Fatal(err)
	}
	drafts, err := c.DraftsForTray(t.Context())
	if err != nil || len(drafts) != 1 || drafts[0].ID != draft.ID || drafts[0].ReviewLogin != "alice" {
		t.Fatalf("draft attribution: %+v %v", drafts, err)
	}
	ats, err := c.Attempts(t.Context(), 100, "")
	if err != nil || len(ats) != 2 || ats[0].ReviewLogin != "bob" || ats[1].ReviewLogin != "alice" {
		t.Fatalf("journal: %+v %v", ats, err)
	}
	prs, _, err := c.Workbench(t.Context())
	if err != nil || len(prs) != 1 || prs[0].Last == nil || prs[0].Last.ReviewLogin != "bob" {
		t.Fatalf("retained PR: %+v %v", prs, err)
	}
	page, err := c.Timeline(t.Context(), key, "")
	if err != nil || len(page.Events) != 3 {
		t.Fatalf("events: %+v %v", page, err)
	}
	for _, e := range page.Events {
		if e.Publication != nil && e.ReviewLogin != "alice" || e.Attempt != nil && e.Attempt.ReviewLogin == "" {
			t.Fatalf("unattributed event: %+v", e)
		}
	}
}
