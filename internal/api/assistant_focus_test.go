package api

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/assistant"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/engine/enginetest"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

func TestAssistantReviewScope(t *testing.T) {
	h := enginetest.New(t, enginetest.Options{NoAutoStart: true})
	key := state.NewPRKey("acme", "app", 1)
	save := func(head string, pending bool) store.Draft {
		t.Helper()
		d := store.Draft{Owner: key.Owner, Repo: key.Repo, Number: key.Number, HeadSHA: head,
			Findings: []finding.Finding{{ID: "chosen", Title: "selected text"}, {ID: "other", Title: "other text"}}}
		if pending {
			d.PublishIntent = &store.PublishIntent{ID: "pending"}
		}
		if err := h.Book.SaveDraft(&d); err != nil {
			t.Fatal(err)
		}
		return d
	}
	old := save("aaa111", true)
	legacy := save("bbb222", false)
	unlinked := save("bbb222", false)
	foreign := save("bbb222", true)
	when := h.Clock.Now().Add(-time.Hour)
	record := func(id, login string, d store.Draft) {
		t.Helper()
		when = when.Add(time.Minute)
		for _, ev := range []state.AttemptEvent{
			{Ev: state.EvStarted, At: when, ID: id, PR: key.String(), Head: d.HeadSHA, Login: login, Trigger: "manual"},
			{Ev: state.EvFinished, At: when.Add(time.Second), ID: id, PR: key.String(), DraftID: d.ID, Outcome: state.OutcomeSucceeded},
		} {
			if err := h.Store.AppendAttempt(ev); err != nil {
				t.Fatal(err)
			}
		}
	}
	record("original", "ME", old)
	record("legacy", "", legacy)
	record("foreign", "other", foreign)
	h.Watcher.Results = append(h.Watcher.Results, enginetest.PullResult(key.FullName(), key.Owner, key.Repo, enginetest.OpenPull(1, "author", legacy.HeadSHA)))
	h.Start()
	h.ReleasePoll()
	b := &apiAssistantBackend{h: &Handler{engine: h.Engine}}
	f := assistant.Focus{Area: "review", PR: key.String(), Head: legacy.HeadSHA, Attempt: "legacy", DraftID: legacy.ID, Finding: "chosen"}
	detail := func(f *assistant.Focus) map[string]any {
		t.Helper()
		v, err := b.GetPRDetail(t.Context(), key.String(), f)
		if err != nil {
			t.Fatal(err)
		}
		return v.(map[string]any)
	}
	if out := detail(&f); out["attempt_unavailable"] != true || out["draft_unavailable"] != true || out["finding"] != nil {
		t.Errorf("unverified review: %+v", out)
	}
	for _, focus := range []*assistant.Focus{nil, {PR: "acme/app#2"}, {PR: f.PR, DraftID: unlinked.ID, Head: f.Head}} {
		data, err := json.Marshal(detail(focus))
		if err != nil || strings.Contains(string(data), "foreign") || strings.Contains(string(data), "legacy") || strings.Contains(string(data), unlinked.ID) {
			t.Errorf("unscoped history or draft: %s, %v", data, err)
		}
	}
	listed, err := b.ListPulls(t.Context(), "", "", "", 10)
	data, marshalErr := json.Marshal(listed)
	if err != nil || marshalErr != nil || strings.Contains(string(data), foreign.ID) || !strings.Contains(string(data), old.ID) {
		t.Errorf("wrong account in list: %s, %v, %v", data, err, marshalErr)
	}
	snap := *h.Engine.Snapshot()
	snap.Watch = engine.WatchInventory{Login: "Me", InventoryVersion: "1", Repos: []engine.WatchRepo{{Name: "ACME/APP", ReadPulls: string(gh.AccessAvailable)}}}
	ats := h.Engine.PRAttempts(key, "", 20)
	check := func(f assistant.Focus) map[string]any {
		return b.focusedReview(t.Context(), f, snap.PRs[0], &snap, key, ats).(map[string]any)
	}
	if out := check(f); out["attempt"] == nil || out["finding"] == nil || out["findings"] != nil {
		t.Errorf("verified legacy record: %+v", out)
	}
	f.DraftID, f.Attempt = foreign.ID, "foreign"
	if out := check(f); out["attempt_unavailable"] != true || out["draft_unavailable"] != true {
		t.Errorf("readable repo exposed another login: %+v", out)
	}
	f.DraftID = unlinked.ID
	if out := check(f); out["draft_unavailable"] != true {
		t.Errorf("missing journal link: %+v", out)
	}
	f.DraftID, f.Attempt = old.ID, "original"
	if out := detail(&f); out["head_changed"] != true || out["draft_head"] != old.HeadSHA || out["attempt"] == nil ||
		out["finding"] == nil || out["findings"] != nil || len(out["recent_attempts"].([]engine.AttemptView)) != 0 {
		t.Errorf("pending finding: %+v", out)
	}
	f.Attempt = "legacy"
	if out := check(f); out["attempt"] != nil || out["finding"] == nil || out["head_changed"] != true {
		t.Errorf("mixed current and pending revisions: %+v", out)
	}
	f.Head = "ccc333"
	if out := check(f); out["draft_unavailable"] != true || out["attempt"] != nil {
		t.Errorf("unrelated revision: %+v", out)
	}
	f.Head, f.Finding = legacy.HeadSHA, ""
	if out := check(f); out["draft_unavailable"] != true {
		t.Errorf("whole draft retargeted: %+v", out)
	}
	b.h.github = &gh.Client{}
	b.h.identityCache = cachedGitHubIdentity{client: b.h.github, ready: true, login: "other", token: "previous"}
	if _, err := b.reviewResult(h.Engine.Snapshot(), true); err != nil {
		t.Fatal("obsolete identity cache overrode a refreshed account")
	}
	b.h.identityCache.token = b.h.github.CurrentToken()
	if got, err := b.reviewResult(h.Engine.Snapshot(), true); err == nil || got != nil {
		t.Fatal("ignored current verified identity")
	}
	b.h.identityCache = cachedGitHubIdentity{}
	b.h.github = &gh.Client{User: "other"}
	if v, err := b.GetPRDetail(t.Context(), key.String(), nil); err == nil || v != nil {
		t.Fatal("previous account remained visible during client change")
	}
	b.h.github, b.h.watcher = nil, watch.New(watch.Options{})
	if v, err := b.GetPRDetail(t.Context(), key.String(), &f); err == nil || v != nil {
		t.Fatal("previous account remained visible after logout")
	}
}

func TestAssistantReviewEvidence(t *testing.T) {
	snap := &engine.Snapshot{Me: "me", Watch: engine.WatchInventory{Login: "ME", InventoryVersion: "v1", Repos: []engine.WatchRepo{
		{Name: "acme/visible", ReadPulls: string(gh.AccessAvailable)},
		{Name: "acme/listed", Sources: []string{"owner"}, ReadPulls: string(gh.AccessUndetermined)},
		{Name: "acme/unknown", Sources: []string{"open_work"}, ReadPulls: string(gh.AccessUndetermined)},
		{Name: "acme/denied", Sources: []string{"owner"}, ReadPulls: string(gh.AccessNoAccess)},
		{Name: "acme/pending", Sources: []string{"owner"}, ReadPulls: string(gh.AccessPending)},
		{Name: "acme/blocked", Sources: []string{"owner"}, ReadPulls: string(gh.AccessUndetermined), Scan: "blocked", WriteReview: string(gh.AccessPending)},
		{Name: "acme/invited", Sources: []string{"owner"}, WriteReview: string(gh.AccessPending)},
	}}}
	scope := assistantReviews(snap)
	for _, tc := range []struct {
		repo, reviewer, publisher string
		want                      bool
	}{
		{"visible", "", "", true}, {"listed", "", "", true}, {"unknown", "", "", false},
		{"denied", "", "", false}, {"pending", "", "", false}, {"missing", "", "", false},
		{"blocked", "", "", false}, {"invited", "", "", false},
		{"manual", "ME", "", true}, {"manual", "", "me", true},
		{"visible", "", "other", false}, {"visible", "me", "other", false}, {"visible", "other", "me", false},
	} {
		at := engine.AttemptView{ID: "a", PR: "acme/" + tc.repo + "#1", ReviewLogin: tc.reviewer, Publish: &state.Publication{Account: tc.publisher}}
		if scope.attempt(at) != tc.want {
			t.Errorf("wrong review visibility: %+v", tc)
		}
	}
	for _, reason := range []string{engine.ReasonAccountChanged, engine.ReasonAccountUnverified} {
		at := engine.AttemptView{ID: "held", PR: "acme/visible#1", Publish: &state.Publication{Status: "skipped", Reason: reason}}
		if scope.attempt(at) {
			t.Errorf("treated an unverified publication as legacy history: %s", reason)
		}
	}
	for _, tc := range []struct{ me, login, version string }{{"", "", "v1"}, {"me", "other", "v1"}, {"me", "me", ""}} {
		snap.Me, snap.Watch.Login, snap.Watch.InventoryVersion = tc.me, tc.login, tc.version
		if assistantReviews(snap).attempt(engine.AttemptView{ID: "a", PR: "acme/visible#1"}) {
			t.Errorf("unverified inventory: %+v", tc)
		}
	}
}

func TestAssistantReviewUsesScopedDecisions(t *testing.T) {
	s := assistantReviewScope{login: "me", readable: map[string]bool{store.RepoKey("acme/app"): true}}
	posted := true
	now := time.Now()
	for _, tc := range []struct {
		name   string
		action policy.Action
		reason policy.Reason
		at     time.Time
		state  string
	}{
		{"terminal failure", policy.ActionIdle, policy.ReasonFailed, time.Time{}, "failed"},
		{"retry backoff", policy.ActionWait, policy.ReasonRetryBackoff, now, "retry"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := engine.PRView{
				Key: state.NewPRKey("Acme", "App", 1), HasPostedDraft: &posted,
				Action: tc.action, Reason: tc.reason, At: tc.at,
				Current: &engine.RunStatus{State: "unknown"},
			}
			v := s.pull(row, true)
			if v == nil || v.HasPostedDraft != nil || v.Reason != "" || v.Action != "" || !v.At.IsZero() {
				t.Fatalf("inherited global draft or retry facts: %+v", v)
			}
			row.Current = &engine.RunStatus{State: tc.state, Reason: string(tc.reason)}
			v = s.pull(row, false)
			if v == nil || v.Action != tc.action || v.Reason != tc.reason || !v.At.Equal(tc.at) {
				t.Fatalf("removed a scoped decision or missed case-folded readable repo: %+v", v)
			}
		})
	}
}
