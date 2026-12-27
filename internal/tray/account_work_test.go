package tray

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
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

func TestReviewScopeMixedCurrentEvidence(t *testing.T) {
	for _, foreign := range []string{"latest", "failure"} {
		t.Run(foreign, func(t *testing.T) {
			key := state.NewPRKey("org", "shared", 2)
			latest := &engine.AttemptView{ID: "latest", ReviewLogin: "bob", Outcome: state.OutcomeSucceeded}
			failure := &engine.AttemptView{ID: "failure", ReviewLogin: "bob", Outcome: state.OutcomeFailed}
			source := &engine.RunStatus{State: "failed", Reason: "failed", Attempts: 7, NextAt: time.Now(), Latest: latest, LastFailure: failure}
			wantLatest, wantFailure := latest, failure
			if foreign == "latest" {
				latest.ReviewLogin, wantLatest = "alice", nil
				source.State = "running"
			} else {
				failure.ReviewLogin, wantFailure = "alice", nil
			}
			v := engine.PRView{Key: key, Current: source, Reason: policy.ReasonFailed}
			row := api.WorkbenchPull{PRView: v, Review: api.DescribePull(v, nil)}
			s := Snapshot{Online: true, AuthLoaded: true, Auth: api.GitHubAuthStatus{VerifiedLogin: "bob"}, PRs: []api.WorkbenchPull{row}}
			s.scopeReviews()
			items := inbox(s.PRs, s.Drafts)
			if len(items) != 1 {
				t.Fatal("lost the visible record")
			}
			it := items[0]
			c := it.View.Current
			if c == nil || c.Latest != wantLatest || c.LastFailure != wantFailure {
				t.Fatalf("incorrectly filtered attempt evidence: %+v", c)
			}
			if c == source || source.Latest != latest || source.LastFailure != failure || source.Attempts != 7 {
				t.Fatal("mutated shared workbench response")
			}
			if c.State != "unknown" || c.Attempts != 0 || c.Reason != "" || !c.NextAt.IsZero() ||
				it.Kind != kindSkipped || it.Reason != "" || it.Attention != attnNone || len(failedIDs(items)) != 0 {
				t.Fatalf("mixed state retained an action or untrusted summary: %+v, %+v", c, it)
			}
		})
	}
}

func TestReviewScopeDropsForeignBatchDecision(t *testing.T) {
	own := &engine.AttemptView{ID: "own", ReviewLogin: "bob", Outcome: state.OutcomeSucceeded}
	v := engine.PRView{Key: state.NewPRKey("org", "shared", 1),
		Request: &state.Request{ID: "old", BatchAccount: "alice", Via: "batch_retry"},
		Current: &engine.RunStatus{State: "candidate", Latest: own, NextAt: time.Now()},
		Action:  policy.ActionWait, Reason: policy.ReasonQuotaDay, At: time.Now(),
		VerificationPending: true}
	s := Snapshot{Online: true, AuthLoaded: true, Auth: api.GitHubAuthStatus{VerifiedLogin: "bob"},
		PRs: []api.WorkbenchPull{{PRView: v, Review: api.DescribePull(v, nil)}}}
	s.scopeReviews()
	s.Items = inbox(s.PRs, s.Drafts)
	if len(s.Items) != 1 || s.Items[0].View.Current == nil || s.Items[0].View.Current.Latest != own {
		t.Fatal("lost independent evidence for the current account")
	}
	it := s.Items[0]
	if it.View.Request != nil || it.View.Action != "" || it.View.Reason != "" || !it.View.At.IsZero() ||
		it.View.VerificationPending || it.View.Current.State != "unknown" || !it.View.Current.NextAt.IsZero() ||
		it.Kind != kindSkipped || it.Attention != attnNone || s.queueStats().counts[queueWaiting] != 0 {
		t.Fatalf("a foreign batch still contributes work: %+v", it)
	}
	if v.Request == nil || v.Current.State != "candidate" {
		t.Fatal("mutated original PR")
	}
}

func TestReviewScopeKeepsOnlyConfirmedLiveWork(t *testing.T) {
	own := &engine.AttemptView{ID: "current", ReviewLogin: "bob"}
	old := &engine.AttemptView{ID: "old", ReviewLogin: "alice", Outcome: state.OutcomeFailed}
	c := &engine.RunStatus{State: "running", Latest: own, LastFailure: old}
	s := Snapshot{Online: true, AuthLoaded: true, Auth: api.GitHubAuthStatus{VerifiedLogin: "bob"}}
	for _, at := range []*engine.AttemptView{nil, old, own} {
		v := engine.PRView{Key: state.NewPRKey("org", "shared", 1), Current: c, Running: at}
		s.PRs = []api.WorkbenchPull{{PRView: v, Review: api.DescribePull(v, nil)}}
		s.scopeReviews()
		row := s.PRs[0]
		if row.Current.Latest != own || row.Current.LastFailure != nil ||
			(row.Current.State == "running") != (at == own) || (row.Review.State == "running") != (at == own) {
			t.Fatalf("unverified live state for %+v: %+v", at, row)
		}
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
	a.loadHistory(true)
	settle(t, a, func() bool { return !a.isBusy("history") })
	if len(a.prs.history.attempts) != 0 || len(a.prs.history.rows) != 0 || a.prs.history.done || a.prs.history.before != "99" {
		t.Fatalf("lost raw cursor: %+v", a.prs.history)
	}
	a.loadHistory(true)
	settle(t, a, func() bool { return !a.isBusy("history") })
	if len(a.prs.history.attempts) != 1 || a.prs.history.attempts[0].ID != own.ID || len(a.prs.history.rows) != 1 || !a.prs.history.done || a.prs.history.rows[0].View.Last.ID != own.ID {
		t.Fatal("lost current history after a filtered page")
	}
	if f.prs[1].Last != &other || len(f.drafts) != 5 || len(f.attempts[shared.String()]) != 2 {
		t.Fatal("mutated the service's shared journal")
	}
}
