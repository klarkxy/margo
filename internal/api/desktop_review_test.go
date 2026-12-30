package api

import (
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/assistant"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/engine/enginetest"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/store"
)

func TestRuleComparisonAuthenticatedAndReadOnly(t *testing.T) {
	f := newAPIFixtureOpts(t, enginetest.Options{}, stubRepoInfo{})
	for _, path := range []string{"/api/rules/compare", "/api/assistant/compose", "/api/assistant/proposal"} {
		if w := f.request(t, http.MethodPost, path, "", f.addr, "{}"); w.Code != http.StatusUnauthorized {
			t.Fatalf("%s unauthorized %d", path, w.Code)
		}
	}
	client, err := DiscoverIn(f.state)
	if err != nil {
		t.Fatal(err)
	}
	st, err := client.Status(t.Context())
	if err != nil || !st.RulePreviews || !st.AssistantDrafts {
		t.Fatalf("capabilities %+v %v", st, err)
	}
	base := store.DefaultConfig()
	base.Model = "test"
	base.Repos = []store.RepoConfig{{Name: "acme/app", Timeout: "20m"}}
	base.Routes = []store.RouteConfig{
		{Name: "External", Authors: []string{"author"}, Timeout: "10m"},
		{Name: "Review", Action: store.RouteActionReview},
	}
	next := base
	next.Repos = []store.RepoConfig{{Name: "acme/app", Timeout: "30m"}}
	req := RuleComparison{Before: base, After: next, Examples: []RuleExample{{Ref: "acme/app#1", Author: "author"}, {Ref: "acme/app#2", Author: "other"}, {Ref: "acme/app#3"}}}
	rows, err := client.CompareRules(t.Context(), req)
	if err != nil || len(rows) != 3 {
		t.Fatalf("rows %+v %v", rows, err)
	}
	read := func(settings []store.EffectiveSetting, key string) store.EffectiveSetting {
		t.Helper()
		j := slices.IndexFunc(settings, func(s store.EffectiveSetting) bool { return s.Key == key })
		if j < 0 {
			t.Fatalf("missing %s", key)
		}
		return settings[j]
	}
	timeout := func(settings []store.EffectiveSetting) time.Duration {
		t.Helper()
		v, err := time.ParseDuration(read(settings, "timeout").Value)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	if timeout(rows[0].Before) != 10*time.Minute || timeout(rows[0].After) != 10*time.Minute ||
		read(rows[0].After, "timeout").Source != store.RouteExplainLabel(0, base.Routes[0]) ||
		timeout(rows[1].Before) != 20*time.Minute || timeout(rows[1].After) != 30*time.Minute || !rows[2].Unavailable {
		t.Fatalf("rules and provenance: %+v", rows)
	}
	req.After = base
	req.OnceTimeout = "15m"
	rows, err = client.CompareRules(t.Context(), req)
	if err != nil || timeout(rows[0].After) != 15*time.Minute || timeout(rows[1].After) != 20*time.Minute || read(rows[0].After, "timeout").Source != "flag" {
		t.Fatalf("one-off %v %+v", err, rows)
	}
	req.OnceTimeout = "-10m"
	if _, err := client.CompareRules(t.Context(), req); err == nil {
		t.Fatal("negative timeout accepted")
	}
	req.OnceTimeout = ""
	req.Examples = make([]RuleExample, 9)
	if _, err := client.CompareRules(t.Context(), req); err == nil {
		t.Fatal("unbounded sample accepted")
	}
	if f.harness.Cfg.Model == "test" {
		t.Fatal("preview wrote configuration")
	}
}

func TestAssistantFocusFiltersHistoricalAndLiveData(t *testing.T) {
	f := assistant.Focus{PR: "acme/app#1", Head: "h", Attempt: "attempt"}
	at := engine.AttemptView{PR: f.PR, Head: f.Head, ID: f.Attempt, ReviewLogin: "reviewer", LogDir: "private-log-location"}
	scope := assistantReviewScope{login: "reviewer"}
	clean, ok := scope.focusAttempt(at, f)
	if !ok || clean.LogDir != "" {
		t.Fatal("attempt was not sanitized")
	}
	if _, ok := (assistantReviewScope{login: "other"}).focusAttempt(at, f); ok {
		t.Fatal("account mismatch")
	}
	for _, bad := range []assistant.Focus{{PR: "acme/app#2", Head: f.Head, Attempt: f.Attempt}, {PR: f.PR, Head: "next", Attempt: f.Attempt}, {PR: f.PR, Head: f.Head, Attempt: "later"}} {
		if _, ok := scope.focusAttempt(at, bad); ok {
			t.Fatalf("mismatched focus %+v", bad)
		}
	}
	workers := []review.LiveWorker{{AttemptID: at.ID, PR: f.PR, ID: "wanted", LastActivity: "raw text"}, {AttemptID: at.ID, PR: "acme/app#2", ID: "other"}, {AttemptID: "later", PR: f.PR, ID: "next"}}
	out := focusedWorkers(workers, at)
	if len(out) != 1 || out[0].ID != "wanted" || out[0].LastActivity != "" || workers[0].LastActivity == "" {
		t.Fatalf("filtered workers %+v", out)
	}
}
