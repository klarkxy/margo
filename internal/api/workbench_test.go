package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/engine/enginetest"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func TestWorkbenchPullStates(t *testing.T) {
	key := state.NewPRKey("o", "r", 2)
	for _, tc := range []struct {
		run             string
		reason          policy.Reason
		want, attention string
	}{
		{"failed", policy.ReasonFailed, "failed", "failed"}, {"publish", "", "failed", "publish"}, {"running", "", "running", ""},
		{"ci", policy.ReasonChecksPending, "ci", ""}, {"candidate", policy.ReasonReady, "queued", ""},
		{"verify", policy.ReasonVerificationPending, "queued", "verify"}, {"filtered", policy.ReasonRuleSkip, "skipped", ""},
		{"filtered", policy.ReasonAccessBlocked, "skipped", "blocked"},
		{"verify", policy.ReasonAccessBlocked, "queued", "blocked"},
		{"candidate", policy.ReasonTokenBudgetOwner, "queued", "blocked"},
		{"candidate", policy.ReasonTokenBudgetRepo, "queued", "blocked"}, {"done", policy.ReasonAlreadyReviewed, "done", ""},
		{"candidate", policy.ReasonTokenBudgetGlobal, "queued", "blocked"},
		{"candidate", policy.ReasonQuotaHour, "queued", "blocked"},
		{"candidate", policy.ReasonQuotaDay, "queued", "blocked"},
		{"filtered", policy.ReasonClosed, "closed", ""},
	} {
		got := DescribePull(engine.PRView{Key: key, Reason: tc.reason, Current: &engine.RunStatus{State: tc.run}}, nil)
		if got.State != tc.want || got.Attention != tc.attention {
			t.Errorf("%s %s = %+v", tc.run, tc.reason, got)
		}
	}
	draft := store.DraftSummary{ID: "d", Owner: "O", Repo: "R", Number: 2, HeadSHA: "current", Status: store.DraftOpen}
	foreign := draft
	foreign.Number = 3
	foreign.ID = "other"
	older := draft
	older.HeadSHA = "old"
	older.ID = "stale"
	reply := draft
	reply.ID = state.ReplyID(1, 2)
	v := engine.PRView{Key: key, Head: "current"}
	got := workbenchPulls([]engine.PRView{v}, []store.DraftSummary{foreign, older, reply, draft})
	if len(got) != 1 || got[0].Review.Attention != "draft" || got[0].Review.DraftID != "d" {
		t.Fatalf("draft attribution %+v", got)
	}
	older.HasPublishIntent = true
	v.State = "closed"
	got = workbenchPulls([]engine.PRView{v}, []store.DraftSummary{draft, older})
	if got[0].Review.Attention != "reconcile" || got[0].Review.DraftID != "stale" {
		t.Fatalf("pending intent lost %+v", got)
	}
}

func TestWorkbenchLocalHTTP(t *testing.T) {
	f := newAPIFixtureOpts(t, enginetest.Options{NoAutoStart: true}, stubRepoInfo{})
	at := time.Now().Add(-time.Hour)
	for j := range 43 {
		id := fmt.Sprintf("attempt-%04d", j)
		for _, e := range []state.AttemptEvent{
			{Ev: state.EvStarted, ID: id, At: at, PR: "o/r#4", Head: "rev", Trigger: "watch"},
			{Ev: state.EvFinished, ID: id, At: at.Add(time.Second), Outcome: state.OutcomeSucceeded},
		} {
			if err := f.harness.Store.AppendAttempt(e); err != nil {
				t.Fatal(err)
			}
		}
		at = at.Add(time.Minute)
	}
	f.harness.Start()
	f.harness.Barrier()
	client, err := DiscoverIn(f.state)
	if err != nil {
		t.Fatal(err)
	}
	key := state.NewPRKey("o", "r", 4)
	first, err := client.Timeline(t.Context(), key, "")
	if err != nil || first.Before == "" || len(first.Events) != 40 {
		t.Fatalf("page one: %d, %q, %v", len(first.Events), first.Before, err)
	}
	second, err := client.Timeline(t.Context(), key, first.Before)
	if err != nil || second.Before != "" || len(second.Events) != 3 {
		t.Fatalf("page two: %d, %q, %v", len(second.Events), second.Before, err)
	}
	if first.Events[0].Attempt.ID != "attempt-0042" || second.Events[2].Attempt.ID != "attempt-0000" {
		t.Fatal("unexpected history order")
	}
	_, _, err = client.Workbench(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	alerts, err := client.Alerts(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	st, err := client.Status(t.Context())
	if err != nil || !st.Workbench || !reflect.DeepEqual(st.Alerts, alerts) {
		t.Fatal("different alert semantics", err)
	}
	if w := f.request(t, "GET", "/api/status", "Bearer "+f.token, f.addr, ""); w.Code != http.StatusOK || strings.Contains(w.Body.String(), "direction_limits") {
		t.Fatalf("status should omit direction_limits: code=%d body=%s", w.Code, w.Body.String())
	}
	cfg := store.DefaultConfig()
	cfg.Model = "test"
	cfg.Routes = []store.RouteConfig{{Name: "ignore bots", Authors: []string{"robot"}, Action: "skip"}}
	in := RuleTest{Ref: "o/r", Author: "robot", Config: cfg}
	got, err := client.TestRules(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	values := map[string]store.EffectiveSetting{}
	for _, s := range got {
		values[s.Key] = s
	}
	if !strings.Contains(values["review.rule"].Value, "ignore bots") || values["review.decision"].Value != "skip" || values["model"].Source == "" {
		t.Fatalf("no decision or provenance: %+v", values)
	}
	if f.harness.Cfg.Model == "test" {
		t.Fatal("rule preview wrote config")
	}
	for _, v := range []struct{ method, path string }{{"GET", "/api/alerts"}, {"GET", "/api/pulls/o/r/4/timeline"}, {"POST", "/api/rules/test"}} {
		if w := f.request(t, v.method, v.path, "", f.addr, "{}"); w.Code != http.StatusUnauthorized {
			t.Errorf("unauthorized %s got %d", v.path, w.Code)
		}
	}
	for _, v := range []struct{ method, path, body string }{{"GET", "/api/pulls/o/r/0/timeline", ""}, {"POST", "/api/rules/test", "{}"}, {"POST", "/api/rules/test", `{"bad":true}`}} {
		if w := f.request(t, v.method, v.path, "Bearer "+f.token, f.addr, v.body); w.Code != 400 {
			t.Errorf("%s should reject invalid input, got %d", v.path, w.Code)
		}
	}
}

func TestPostRequiresConfirmedAccount(t *testing.T) {
	f := newAPIFixture(t)
	f.backend.GitHub = nil
	w := f.request(t, "POST", "/api/drafts/d-example/post", "Bearer "+f.token, f.addr, `{"confirm":true,"expected_login":"alice","expected_head":"old"}`)
	if w.Code != http.StatusConflict {
		t.Fatalf("missing account accepted: %d %s", w.Code, w.Body.String())
	}
}

func TestRulePreviewPullAuthorAndOverrides(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Model = "base"
	cfg.Routes = []store.RouteConfig{{Name: "alice", Action: "review", Authors: []string{"alice"}, Model: "rule"}}
	cfg.Repos = []store.RepoConfig{{Name: "o/r", Model: "repo"}}
	cfg.People = []store.PersonConfig{{Login: "alice", Effort: "high"}}
	v := &engine.PRView{Key: state.NewPRKey("o", "r", 7), Author: "alice", AuthorAssociation: "OWNER"}
	snap := &engine.Snapshot{Me: "me", PRs: []*engine.PRView{v}}
	work, err := testRules(RuleTest{Ref: "https://github.com/o/r/pull/7", Config: cfg}, snap)
	if err != nil {
		t.Fatal(err)
	}
	values := map[string]string{}
	for _, s := range work {
		values[s.Key] = s.Value
	}
	if values["model"] != "rule" || values["effort"] != "high" {
		t.Fatal(values)
	}
	if _, err := testRules(RuleTest{Ref: "o/r#8", Config: cfg}, snap); err == nil {
		t.Error("unknown author silently accepted")
	}
}

func TestAlertPriorityAndRecovery(t *testing.T) {
	now := time.Now()
	later := now.Add(time.Minute)
	st := Status{Health: &DaemonHealth{Readiness: DaemonStarting, PollSummary: &PollSummary{RateLimited: true, RateLimitResetAt: &later}}, BreakerOpenUntil: &later}
	st.Watch.DayLimit, st.Watch.Day = 20, 20
	alerts := ServiceAlerts(st, now)
	want := []string{"starting", "rate_limited", "breaker_open", "dayQuota"}
	if len(alerts) != len(want) {
		t.Fatal(alerts)
	}
	for j, v := range alerts {
		if v.Code != want[j] {
			t.Fatal(alerts)
		}
	}
	if got := ServiceAlerts(Status{BreakerOpenUntil: &now}, later); len(got) != 0 {
		t.Fatal(got)
	}
}

func TestScanFailureBeforeRepositoryEnumeration(t *testing.T) {
	for kind, code := range map[string]string{"identity": "poll_identity", "timeout": "poll_timeout", "other": "poll_failed"} {
		ps := &PollSummary{FailureKind: kind}
		st := Status{Health: &DaemonHealth{PollSummary: ps}}
		if list := ServiceAlerts(st, time.Now()); len(list) != 1 || list[0].Code != code {
			t.Fatalf("failure %q returned %v", kind, list)
		}
		ps.RateLimited = true
		if list := ServiceAlerts(st, time.Now()); len(list) != 1 || list[0].Code != "rate_limited" {
			t.Fatalf("duplicate alerts for limited scan: %v", list)
		}
		*ps = PollSummary{}
		if list := ServiceAlerts(st, time.Now()); len(list) != 0 {
			t.Fatalf("failure retained after recovery: %v", list)
		}
	}
}

func TestTimelineIncludesWaitRequestAndPublication(t *testing.T) {
	now := time.Now()
	v := &engine.PRView{Current: &engine.RunStatus{NextAt: now.Add(time.Minute), Reason: "debounce"}, Request: &state.Request{RequestedAt: now.Add(-time.Minute)}}
	events := BuildTimeline(v, []engine.AttemptView{{ID: "a", StartedAt: now, Publish: &state.Publication{Status: "posted"}}}, 40)
	order := []string{"wait", "publication", "attempt", "request"}
	if len(events.Events) != len(order) {
		t.Fatal(events)
	}
	for i, e := range events.Events {
		if e.Kind != order[i] {
			t.Fatal(events)
		}
	}
}

func TestTrendUsesAllAttemptsBeyondRecentLimit(t *testing.T) {
	base := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)
	var attempts []engine.AttemptView
	for i := range 52 {
		attempts = append(attempts, engine.AttemptView{StartedAt: base.Add(time.Duration(i) * time.Hour), Outcome: state.OutcomeSucceeded, Usage: &state.Usage{CacheRead: 100, UncachedInput: 30, Output: 12}})
	}
	m := buildMetricsForWindow(attempts, nil, nil, nil, MetricsRange7d, base, base.Add(72*time.Hour))
	var count int
	var total int64
	for _, b := range m.Trend {
		count += b.Reviews
		total += b.Tokens
	}
	if count != 52 || total != int64(m.Usage.Total()) || len(m.Recent) != 20 {
		t.Fatalf("trend count %d tokens %d recent %d", count, total, len(m.Recent))
	}
	attempts[0].FinishedAt = base.AddDate(-3, 0, 0)
	if n := len(metricTrend(attempts, time.Time{}, time.Time{})); n > 48 || n < 2 {
		t.Fatal("unbounded trend", n)
	}
}

func TestTimelineETagCaching(t *testing.T) {
	synctest.Test(t, checkTimelineETagCaching)
}

func checkTimelineETagCaching(t *testing.T) {
	h := enginetest.New(t, enginetest.Options{NoAutoStart: true})
	at := h.Clock.Now().Add(-time.Hour)
	for j := range 2 {
		id := fmt.Sprintf("attempt-%04d", j)
		for _, e := range []state.AttemptEvent{
			{Ev: state.EvStarted, ID: id, At: at, PR: "o/r#4", Head: "rev", Trigger: "watch"},
			{Ev: state.EvFinished, ID: id, At: at.Add(time.Second), Outcome: state.OutcomeSucceeded},
		} {
			if err := h.Store.AppendAttempt(e); err != nil {
				t.Fatal(err)
			}
		}
		at = at.Add(time.Minute)
	}
	h.Start()
	// An actor barrier can run before the initial poll and worker pool
	// notifications publish their snapshots. Drain both before reading the ETag.
	synctest.Wait()

	handler := NewServer(Backend{Engine: h.Engine})
	handler.addr, handler.token = "127.0.0.1:0", "test"
	get := func(path, ifNoneMatch string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest("GET", "http://"+handler.addr+path, nil)
		req.Header.Set("Authorization", "Bearer "+handler.token)
		if ifNoneMatch != "" {
			req.Header.Set("If-None-Match", ifNoneMatch)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w
	}

	path := "/api/pulls/o/r/4/timeline"
	w1 := get(path, "")
	if w1.Code != http.StatusOK {
		t.Fatalf("initial timeline status = %d, body = %s", w1.Code, w1.Body.String())
	}
	etag1 := w1.Header().Get("ETag")
	if etag1 == "" {
		t.Fatal("timeline response missing ETag header")
	}
	var tl1 Timeline
	if err := json.Unmarshal(w1.Body.Bytes(), &tl1); err != nil {
		t.Fatal(err)
	}
	if len(tl1.Events) != 2 {
		t.Fatalf("initial timeline events = %d, want 2", len(tl1.Events))
	}

	// Matching If-None-Match returns 304 Not Modified with empty body.
	w304 := get(path, etag1)
	if w304.Code != http.StatusNotModified || w304.Body.Len() != 0 {
		t.Fatalf("cached timeline = (%d, %q), want (304, empty)", w304.Code, w304.Body.String())
	}

	// Different before cursor yields a distinct ETag and caches independently.
	beforePath := path + "?before=attempt-0001"
	wBefore := get(beforePath, etag1)
	if wBefore.Code != http.StatusOK {
		t.Fatalf("before timeline status = %d", wBefore.Code)
	}
	etagBefore := wBefore.Header().Get("ETag")
	if etagBefore == "" || etagBefore == etag1 {
		t.Fatalf("before timeline ETag = %q, want distinct from %q", etagBefore, etag1)
	}
	if wBefore304 := get(beforePath, etagBefore); wBefore304.Code != http.StatusNotModified {
		t.Fatalf("cached before timeline status = %d, want 304", wBefore304.Code)
	}

	// Advance snap.Version by requesting a review on o/r#4; old ETag now returns 200 with updated timeline.
	key := state.NewPRKey("o", "r", 4)
	if _, err := h.Engine.Request(t.Context(), key, state.ReviewParams{}, "api"); err != nil {
		t.Fatal(err)
	}
	started := h.AwaitStarted()
	defer h.Executor.Finish(started.ID, engine.ExecResult{})

	w2 := get(path, etag1)
	if w2.Code != http.StatusOK {
		t.Fatalf("updated timeline status = %d, want 200", w2.Code)
	}
	etag2 := w2.Header().Get("ETag")
	if etag2 == "" || etag2 == etag1 {
		t.Fatalf("updated timeline ETag = %q, want new ETag different from %q", etag2, etag1)
	}
	var tl2 Timeline
	if err := json.Unmarshal(w2.Body.Bytes(), &tl2); err != nil {
		t.Fatal(err)
	}
	if len(tl2.Events) <= len(tl1.Events) {
		t.Fatalf("updated timeline events = %d, want > %d", len(tl2.Events), len(tl1.Events))
	}
}
