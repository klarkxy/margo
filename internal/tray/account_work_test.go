package tray

import (
	"context"
	"fmt"
	"testing"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func TestReviewScopeLegacyAndManualWork(t *testing.T) {
	s := Snapshot{Online: true, AuthLoaded: true, Auth: api.GitHubAuthStatus{VerifiedLogin: "alice"}, Status: api.Status{Workbench: true},
		InventoryLoaded: true, Inventory: api.WatchInventory{Login: "Alice", InventoryVersion: "v2", Repos: []api.WatchRepo{
			{Name: "team/project", ReadPulls: string(gh.AccessAvailable)},
			{Name: "prior/private", Sources: []string{"open_work"}, ReadPulls: string(gh.AccessUndetermined)},
		}}}
	scope := s.reviewScope()
	if !scope.includes("other/manual", "ALICE") || scope.includes("team/project", "bob") || !scope.includes("TEAM/PROJECT", "") || scope.includes("prior/private", "") || scope.includes("missing/repo", "") {
		t.Fatal("mixed recorded attribution with repository visibility")
	}
	s.Status.Workbench = false
	if legacy := s.reviewScope(); !legacy.includes("other/manual", "") || legacy.includes("team/project", "bob") {
		t.Fatal("lost old service compatibility or ignored explicit owner")
	}
}

type sharedJournalClient struct {
	*identityClient
	history []engine.AttemptView
}

func (c *sharedJournalClient) Attempts(_ context.Context, limit int, before string) ([]engine.AttemptView, error) {
	if before == "" {
		return c.history[:limit], nil
	}
	if before == c.history[limit-1].ID {
		return c.history[limit:], nil
	}
	return nil, fmt.Errorf("unexpected cursor %s", before)
}

func TestAccountSharedJournalSurvivesSwitch(t *testing.T) {
	a, f := identityFixture(t)
	oldKey := state.NewPRKey("old", "private", 1)
	shared := state.NewPRKey("org", "app", 2)
	old := engine.AttemptView{ID: "old", PR: oldKey.String(), ReviewLogin: "margorita", DraftID: "old-draft"}
	other := engine.AttemptView{ID: "other", PR: shared.String(), ReviewLogin: "margorita", DraftID: "other-draft", Publish: &state.Publication{Status: "failed", Error: "private"}}
	own := engine.AttemptView{ID: "own", PR: shared.String(), ReviewLogin: "BOB", DraftID: "own-draft", Outcome: state.OutcomeSucceeded}
	f.prs = []engine.PRView{
		{Key: oldKey, State: "open", Last: &old},
		{Key: shared, State: "open", Last: &other, Current: &engine.RunStatus{State: "done", Latest: &own}},
	}
	f.drafts = []store.DraftSummary{
		{ID: old.DraftID, Owner: "old", Repo: "private", Number: 1, Status: store.DraftOpen, ReviewLogin: "margorita"},
		{ID: other.DraftID, Owner: "org", Repo: "app", Number: 2, Status: store.DraftOpen, ReviewLogin: "margorita", HasPublishIntent: true},
		{ID: own.DraftID, Owner: "org", Repo: "app", Number: 2, Status: store.DraftOpen, ReviewLogin: "bob"},
		{ID: "unpaired", Owner: "old", Repo: "private", Number: 3, Status: store.DraftOpen},
	}
	f.attempts[shared.String()] = []engine.AttemptView{other, own}
	c := &sharedJournalClient{identityClient: f}
	a.client = c
	f.useAccount("bob")
	a.accountAction("switch", "bob")
	settle(t, a, func() bool { return !a.isBusy("github.action") })
	f.status.RepoAccess, f.status.WatchedRepos = nil, nil
	f.status.InventoryVersion = "inv-2"
	f.inventory = api.WatchInventory{Login: "bob", InventoryVersion: "inv-2", Repos: []api.WatchRepo{
		{Name: "org/app", Sources: []string{"owner"}, ReadPulls: string(gh.AccessAvailable)},
		{Name: "old/private", Sources: []string{"open_work"}, ReadPulls: string(gh.AccessUndetermined)},
	}}
	for range 2 {
		if ev := refreshIdentity(t, a); len(ev) != 0 {
			t.Fatal("shared work triggered notification")
		}
	}
	for _, s := range []*Snapshot{a.snap, a.last} {
		if len(s.Items) != 1 || len(s.PRs) != 1 || len(s.Drafts) != 1 || s.Items[0].Draft == nil || s.Items[0].Draft.ID != own.DraftID || s.PRs[0].Last != nil {
			t.Fatalf("mixed account data: rows=%d pulls=%d drafts=%d", len(s.Items), len(s.PRs), len(s.Drafts))
		}
	}
	f.drafts = append(f.drafts, store.DraftSummary{ID: "late", Owner: "org", Repo: "app", Number: 4, Status: store.DraftOpen, ReviewLogin: "margorita"})
	if events := refreshIdentity(t, a); len(events) != 0 || len(a.snap.Items) != 1 {
		t.Fatalf("announced a late old draft: %v", events)
	}
	d := &prDetails{key: shared.String()}
	a.prs.detail = d
	a.loadTimeline(d, shared, "")
	settle(t, a, func() bool { return !d.loading })
	if len(d.timeline.Events) != 1 || d.timeline.Events[0].Attempt == nil || d.timeline.Events[0].Attempt.ID != own.ID {
		t.Fatalf("foreign timeline: %+v", d.timeline)
	}
	for i := range 100 {
		x := other
		x.ID = fmt.Sprint(i)
		c.history = append(c.history, x)
	}
	c.history = append(c.history, own)
	a.moreHistory()
	settle(t, a, func() bool { return !a.isBusy("history") })
	if len(a.prs.history.rows) != 0 || a.prs.history.done || a.prs.history.before != "99" {
		t.Fatalf("lost raw cursor: %+v", a.prs.history)
	}
	a.moreHistory()
	settle(t, a, func() bool { return !a.isBusy("history") })
	if len(a.prs.history.rows) != 1 || !a.prs.history.done || a.prs.history.rows[0].View.Last.ID != own.ID {
		t.Fatal("lost current history after a filtered page")
	}
	if f.prs[1].Last != &other || len(f.drafts) != 5 || len(f.attempts[shared.String()]) != 2 {
		t.Fatal("mutated the service's shared journal")
	}
}
