package engine

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/watch"
)

func TestCurrentPRStatusVersusFailedAttempt(t *testing.T) {
	q := newPrepareQueue(t, map[string]int{"bad": 1}, false)
	q.waitCooldown("o/bad", "repo", time.Minute)
	deadline := time.Now().Add(5 * time.Second)
	for len(q.engine.Attempts("", 1)) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("503 was not recorded")
		}
		time.Sleep(time.Millisecond)
	}
	first := q.engine.Snapshot().PRs[0].Current
	if first == nil || first.State != "github" || first.Attempts != 1 || first.LastFailure == nil || first.LastFailure.ErrorClass != policy.ErrClassGitHubTransient || first.Latest == nil || first.Latest.ID != first.LastFailure.ID || !first.NextAt.Equal(q.clock.Now().Add(time.Minute)) {
		t.Fatalf("initial 503: %+v", first)
	}
	q.online.Store(true)
	q.advance(time.Minute - time.Nanosecond)
	waiting := q.engine.Snapshot().PRs[0].Current
	if waiting.State != "github" || waiting.Attempts != 1 || !waiting.NextAt.Equal(first.NextAt) || q.failed.Load() != 1 || q.recovered.Load() != 0 {
		t.Fatalf("during cooldown: %+v", waiting)
	}
	q.advance(time.Nanosecond)
	a := q.awaitStarted()
	q.barrier()
	running := q.engine.Snapshot().PRs[0].Current
	if running.State != "running" || running.Attempts != 2 || running.Latest == nil || running.Latest.ID != a.ID || !running.NextAt.IsZero() {
		t.Fatalf("retry: %+v", running)
	}
	q.finishAndWait(a.ID, ExecResult{Draft: draftFor("o", "bad", 1, "abc")})
	done := q.engine.Snapshot().PRs[0].Current
	if done.State != "done" || done.Attempts != 2 || done.Latest == nil || done.Latest.Outcome != state.OutcomeSucceeded || done.LastFailure == nil || done.LastFailure.ID != first.Latest.ID || !done.NextAt.IsZero() {
		t.Fatalf("after recovery: %+v", done)
	}
	if history := q.engine.Attempts("", 10); len(history) != 2 || history[1].Outcome != state.OutcomeFailed || running.Latest.Outcome != "" {
		t.Fatalf("history or earlier snapshot changed: %+v", history)
	}
	q.stop()
	replay, _ := recoverFinishForTest(t, q.harness)
	key := a.PR
	replay.observeOpenPull(key, openPull(1, "me", "abc"), q.clock.Now())
	pr := replay.prs[key]
	pr.decision = policy.Decision{Action: policy.ActionIdle, Reason: policy.ReasonAlreadyReviewed}
	for _, login := range []string{"", "other", "ME"} {
		replay.me = login
		got := replay.buildPRView(pr).Current
		if login == "ME" {
			if got.State != "done" || got.Attempts != 2 || got.Latest == nil || got.Latest.ID != a.ID || got.LastFailure == nil || got.LastFailure.ID != first.Latest.ID {
				t.Fatalf("same login after restart: %+v", got)
			}
		} else if got.State != "unknown" || got.Attempts != 0 || got.Latest != nil || got.LastFailure != nil {
			t.Fatalf("unverified or changed login %q after restart: %+v", login, got)
		}
	}
	t.Logf("503 GETs=%d, recovery GETs=%d, attempts=%d", q.failed.Load(), q.recovered.Load(), done.Attempts)
}

func TestCurrentRunScope(t *testing.T) {
	h := newHarness(t)
	e := h.engine
	key := state.NewPRKey("o", "r", 1)
	pr := e.pr(key)
	now := h.clock.Now()
	e.observeOpenPull(key, openPull(1, "me", "abc"), now)
	e.indexPreflightFailure(pr, state.AttemptEvent{ID: "first", PR: key.String(), Head: "ABC", At: now, Trigger: string(policy.TriggerManual), RequestID: "old", Outcome: state.OutcomeFailed})
	pr.decision = policy.Decision{Action: policy.ActionIdle, Reason: policy.ReasonFailed, FailedAttemptID: "first"}
	if got := e.buildPRView(pr).Current; got.State != "failed" || got.Attempts != 1 {
		t.Fatalf("same head: %+v", got)
	}
	if err := h.book.SetRequest(key, state.Request{ID: "new", RequestedAt: now}); err != nil {
		t.Fatal(err)
	}
	pr.decision = policy.Decision{Action: policy.ActionRun, Reason: policy.ReasonManualRequest, Trigger: policy.TriggerManual, RequestID: "new"}
	if got := e.buildPRView(pr).Current; got.State != "candidate" || got.Attempts != 0 || got.Latest != nil || got.LastFailure != nil {
		t.Fatalf("new request: %+v", got)
	}
	if err := h.book.ClearRequest(key); err != nil {
		t.Fatal(err)
	}
	e.observeOpenPull(key, openPull(1, "me", "def"), now)
	pr.decision = policy.Decision{Action: policy.ActionWait, Reason: policy.ReasonChecksUnknown}
	v := e.buildPRView(pr)
	if v.Last == nil || v.Current.State != "ci" || v.Current.Attempts != 0 || v.Current.Latest != nil || v.Current.LastFailure != nil || !v.Current.NextAt.IsZero() {
		t.Fatalf("new head: %+v", v.Current)
	}
	e.observeOpenPull(key, openPull(1, "me", "abc"), now)
	e.clearReviewerFacts()
	pr.decision = policy.Decision{Action: policy.ActionWait, Reason: policy.ReasonIdentityUnknown}
	if got := e.buildPRView(pr).Current; got.State != "verify" || got.Latest != nil || got.Attempts != 0 {
		t.Fatalf("new identity: %+v", got)
	}
	var old PRView
	if err := json.Unmarshal([]byte(`{"pr":"o/r#1","reason":"failed"}`), &old); err != nil || old.Current != nil {
		t.Fatalf("legacy payload: %+v, %v", old, err)
	}
}

func TestCurrentRunDoesNotRestoreAnotherReviewersBoundFailure(t *testing.T) {
	h := newHarness(t)
	e, now := h.engine, h.clock.Now()
	e.reloadConfig()
	key := state.NewPRKey("o", "r", 1)
	e.observeOpenPull(key, openPull(1, "author", "abc"), now)
	pr := e.pr(key)
	fail := func(id, login string, trigger policy.Trigger) {
		e.indexPreflightFailure(pr, state.AttemptEvent{
			ID: id, Login: login, At: now, PR: key.String(), Head: "abc", Trigger: string(trigger),
			Outcome: state.OutcomeFailed, ErrorClass: string(policy.ErrClassInternal),
		})
	}
	// Discovery bound the initially untagged failure to the first viewer.
	fail("old-watch", "", policy.TriggerWatch)
	e.bindUntaggedAttempts("alice")
	e.me = "alice"
	e.clearReviewerFacts()
	e.me = "bob"
	e.observeOpenPull(key, openPull(1, "author", "abc"), now)
	fail("new-manual", "bob", policy.TriggerManual)
	fail("new-batch", "bob", policy.TriggerBatchRetry)
	pr.decision = policy.Decide(e.input(pr, now))
	if pr.decision.FailedAttemptID != "old-watch" {
		t.Fatalf("expected the earlier watch failure to explain the policy hold: %+v", pr.decision)
	}
	got := e.buildPRView(pr).Current
	if got.State != "unknown" || got.Latest == nil || got.Latest.ID != "new-batch" ||
		got.LastFailure == nil || got.LastFailure.ID != "new-batch" || got.LastFailure.ReviewLogin != "bob" {
		t.Fatalf("old watch failure displaced the current viewer's evidence: %+v", got)
	}
}

func TestCurrentRunReplayUnknownOwner(t *testing.T) {
	h := newHarness(t)
	key := state.NewPRKey("o", "r", 1)
	for _, login := range []string{"", "other"} {
		ev := state.AttemptEvent{Ev: state.EvPreflightFailed, ID: "failed-" + login, Login: login,
			PR: key.String(), Head: "abc", Trigger: string(policy.TriggerWatch), At: h.clock.Now(),
			Outcome: state.OutcomeFailed, ErrorClass: string(policy.ErrClassInternal)}
		if err := h.store.AppendAttempt(ev); err != nil {
			t.Fatal(err)
		}
	}
	e, _ := recoverFinishForTest(t, h)
	e.watcher = h.watcher
	e.me = "me"
	e.observeOpenPull(key, openPull(1, "me", "abc"), h.clock.Now())
	pr := e.prs[key]
	pr.decision = policy.Decide(e.input(pr, h.clock.Now()))
	v := e.buildPRView(pr)
	if v.Reason != policy.ReasonFailed || len(e.attemptsPage("", 10)) != 2 {
		t.Fatalf("history or policy changed: %+v", v)
	}
	if got := v.Current; got.State != "unknown" || got.Latest != nil || got.LastFailure != nil || got.Attempts != 0 {
		t.Fatalf("unattributed history after restart: %+v", got)
	}
	e.me = "OTHER"
	if got := e.buildPRView(pr).Current; got.State != "failed" || got.Attempts != 1 || got.LastFailure == nil || got.LastFailure.ID != "failed-other" {
		t.Fatalf("matching login after restart: %+v", got)
	}
}

func TestCurrentRunRetryOwnership(t *testing.T) {
	h := newHarness(t)
	key := state.NewPRKey("o", "r", 1)
	now := h.clock.Now()
	ev := state.AttemptEvent{Ev: state.EvPreflightFailed, ID: "old-failure", Login: "alice", PR: key.String(), Head: "abc", Trigger: string(policy.TriggerWatch), At: now, Outcome: state.OutcomeFailed, ErrorClass: string(policy.ErrClassGitHubTransient)}
	if err := h.store.AppendAttempt(ev); err != nil {
		t.Fatal(err)
	}
	e, _ := recoverFinishForTest(t, h)
	e.watcher = h.watcher
	e.me = "alice"
	e.observeOpenPull(key, openPull(1, "me", "abc"), now)
	pr := e.prs[key]
	d := policy.Decide(e.input(pr, now))
	if d.Reason != policy.ReasonRetryBackoff || d.Retry != 1 {
		t.Fatalf("expected automatic backoff: %+v", d)
	}
	pr.decision = d
	if s := e.buildPRView(pr).Current; s.State != "retry" || s.LastFailure == nil || !s.NextAt.Equal(d.At) {
		t.Fatalf("owner lost retry: %+v", s)
	}
	check := func(label string) {
		t.Helper()
		for _, decision := range []policy.Decision{d, {Action: policy.ActionRun, Trigger: policy.TriggerWatch, Retry: 1}} {
			pr.decision = decision
			s := e.buildPRView(pr).Current
			if s.State != "unknown" || s.Attempts != 0 || s.Latest != nil || s.LastFailure != nil || !s.NextAt.IsZero() || s.Reason != "" {
				t.Errorf("%s inherited %+v: %+v", label, decision, s)
			}
		}
	}
	e.me = ""
	check("unidentified replay")
	e.me = "alice"
	e.clearReviewerFacts()
	e.me = "bob"
	check("account switch")
	if len(e.attemptsPage("", 10)) != 1 {
		t.Fatal("lost original history")
	}
	ev.ID, ev.Login = "bob-failure", "bob"
	e.indexPreflightFailure(pr, ev)
	pr.decision = d
	if s := e.buildPRView(pr).Current; s.State != "retry" || s.LastFailure == nil || s.LastFailure.ID != ev.ID {
		t.Fatalf("new owner's own failure: %+v", s)
	}
	ev.ID, ev.Login = "late-alice-failure", "alice"
	e.indexPreflightFailure(pr, ev)
	if s := e.buildPRView(pr).Current; s.State != "unknown" || !s.NextAt.IsZero() || s.LastFailure == nil || s.LastFailure.ID != "bob-failure" {
		t.Fatalf("earlier own failure must not authorize another login's retry: %+v", s)
	}
}

func TestCurrentRunReplayMixedFailure(t *testing.T) {
	h := newHarness(t)
	key := state.NewPRKey("o", "r", 1)
	for i, login := range []string{"alice", "bob"} {
		class := policy.ErrClassGitHubTransient
		if i == 1 {
			class = policy.ErrClassInternal
		}
		ev := state.AttemptEvent{Ev: state.EvPreflightFailed, ID: "failure-" + login, Login: login, PR: key.String(), Head: "abc", Trigger: string(policy.TriggerWatch), At: h.clock.Now(), Outcome: state.OutcomeFailed, ErrorClass: string(class)}
		if err := h.store.AppendAttempt(ev); err != nil {
			t.Fatal(err)
		}
	}
	e, _ := recoverFinishForTest(t, h)
	e.watcher = h.watcher
	e.observeOpenPull(key, openPull(1, "me", "abc"), h.clock.Now())
	pr := e.prs[key]
	for _, login := range []string{"alice", "bob"} {
		e.me = login
		pr.decision = policy.Decide(e.input(pr, h.clock.Now()))
		got := e.buildPRView(pr).Current
		want := "unknown"
		if login == "bob" {
			want = "failed"
		}
		if pr.decision.Reason != policy.ReasonFailed || got.State != want || got.LastFailure == nil || got.LastFailure.ID != "failure-"+login || got.Attempts != 1 || len(e.attemptsPage("", 10)) != 2 || want == "unknown" && got.Reason != "" {
			t.Errorf("%s: decision=%s status=%+v", login, pr.decision.Reason, got)
		}
	}
}

func TestCurrentRunUnwatchedManual(t *testing.T) {
	for _, tc := range []struct{ outcome, want string }{{state.OutcomeFailed, "failed"}, {state.OutcomeSucceeded, "done"}} {
		t.Run(tc.want, func(t *testing.T) {
			h := newHarness(t)
			key := state.NewPRKey("ext", "repo", 1)
			now := h.clock.Now()
			h.watcher.scopes[key.FullName()] = policy.RepoScope{WriteReview: true}
			if err := h.book.SetRequest(key, state.Request{ID: "manual-1", Head: "abc", RequestedAt: now}); err != nil {
				t.Fatal(err)
			}
			start := state.AttemptEvent{Ev: state.EvStarted, ID: "manual-attempt", Login: "alice", PR: key.String(), Head: "abc", Trigger: string(policy.TriggerManual), RequestID: "manual-1", At: now}
			finish := state.AttemptEvent{Ev: state.EvFinished, ID: start.ID, At: now, Head: "abc", Outcome: tc.outcome}
			if tc.want == "failed" {
				finish.ErrorClass = string(policy.ErrClassInternal)
			}
			for _, ev := range []state.AttemptEvent{start, finish} {
				if err := h.store.AppendAttempt(ev); err != nil {
					t.Fatal(err)
				}
			}
			e, _ := recoverFinishForTest(t, h)
			e.me = "alice"
			e.watcher = h.watcher
			e.observeOpenPull(key, openPull(1, "author", "abc"), now)
			pr := e.prs[key]
			decide := func() *PRView {
				e.applyDecision(pr, policy.Decide(e.input(pr, now)), now)
				return e.buildPRView(pr)
			}
			for range 2 {
				v := decide()
				s := v.Current
				if v.Action != policy.ActionIdle || v.Reason != policy.ReasonNotWatched || v.Request != nil ||
					s.State != tc.want || s.Reason == string(policy.ReasonNotWatched) || s.Attempts != 1 ||
					s.Latest == nil || s.Latest.ID != start.ID || (s.LastFailure != nil) != (tc.want == "failed") {
					t.Fatalf("decision=%s/%s request=%v current=%+v", v.Action, v.Reason, v.Request, s)
				}
			}
			e.me = "bob"
			if s := decide().Current; s.State == tc.want || s.Attempts != 0 {
				t.Fatalf("other login: %+v", s)
			}
			e.me = "alice"
			if err := e.book.SetRequest(key, state.Request{ID: "manual-2", Head: "abc", RequestedAt: now}); err != nil {
				t.Fatal(err)
			}
			if s := decide().Current; s.State != "candidate" || s.Latest != nil || s.Attempts != 0 {
				t.Fatalf("new request: %+v", s)
			}
			if err := e.book.ClearRequest(key); err != nil {
				t.Fatal(err)
			}
			e.observeOpenPull(key, openPull(1, "author", "def"), now)
			if s := decide().Current; s.State != "filtered" || s.Latest != nil || s.Attempts != 0 {
				t.Fatalf("new head: %+v", s)
			}
		})
	}
}

type liveClientWatcher struct {
	*fakeWatcher
	client *gh.Client
}

func (w *liveClientWatcher) GitHub() *gh.Client { return w.client }

func TestCurrentRunSurvivesInitialIdentityDiscovery(t *testing.T) {
	h := newHarness(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/o/r/pulls/1" {
			fmt.Fprint(w, `{"number":1,"state":"open","head":{"sha":"abc"},"base":{"repo":{"full_name":"o/r"}}}`)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	client := &gh.Client{BaseURL: srv.URL, Token: "tok-a", HTTP: srv.Client()}
	cw := &liveClientWatcher{fakeWatcher: h.watcher, client: client}
	h.engine.watcher = cw
	key := state.NewPRKey("o", "r", 1)
	h.watcher.scopes[key.FullName()] = policy.RepoScope{WriteReview: true}
	h.watcher.results = []watch.Result{
		pullResult("o/r", "o", "r", openPull(1, "author", "abc")),
	}
	h.start()
	defer h.stop()

	// Start a manual review while the first poll is still in flight (e.me == "").
	if _, err := h.engine.Request(h.ctx, key, state.ReviewParams{}, "cli"); err != nil {
		t.Fatalf("Request: %v", err)
	}
	a := h.awaitStarted()
	h.barrier()
	before := h.engine.Snapshot().PRs[0]
	if before.Running == nil || before.Current == nil || before.Current.State != "running" || before.Current.Attempts != 1 || before.Current.Latest == nil || before.Current.Latest.ID != a.ID {
		t.Fatalf("before identity discovery: running=%+v current=%+v", before.Running, before.Current)
	}

	// Complete the first poll so e.me transitions "" -> "me" on the same client.
	h.releasePoll()
	h.barrier()
	after := h.engine.Snapshot().PRs[0]
	if after.Running == nil || after.Current == nil || after.Current.State != "running" || after.Current.Attempts != 1 || after.Current.Latest == nil || after.Current.Latest.ID != a.ID {
		t.Fatalf("after identity discovery: running=%+v current=%+v", after.Running, after.Current)
	}

	// Finish after identity discovery and verify both live state and restart replay preserve ownership.
	h.finishAndWait(a.ID, ExecResult{Draft: draftFor("o", "r", 1, "abc")})
	done := h.engine.Snapshot().PRs[0].Current
	if done == nil || done.State != "done" || done.Attempts != 1 || done.Latest == nil || done.Latest.ID != a.ID {
		t.Fatalf("after finish: %+v", done)
	}
	h.stop()

	replay, _ := recoverFinishForTest(t, h)
	replay.observeOpenPull(key, openPull(1, "author", "abc"), h.clock.Now())
	pr := replay.prs[key]
	pr.decision = policy.Decision{Action: policy.ActionIdle, Reason: policy.ReasonAlreadyReviewed}
	for _, login := range []string{"", "other", "ME"} {
		replay.me = login
		got := replay.buildPRView(pr).Current
		if login == "ME" {
			if got.State != "done" || got.Attempts != 1 || got.Latest == nil || got.Latest.ID != a.ID {
				t.Fatalf("replay for same login: %+v", got)
			}
		} else if got.State != "unknown" || got.Attempts != 0 || got.Latest != nil {
			t.Fatalf("replay for %q should not inherit attempt: %+v", login, got)
		}
	}
}

func TestCurrentRunUntaggedInProcessIsolatedAcrossClientOrAccountSwitch(t *testing.T) {
	t.Run("client_swap_before_discovery", func(t *testing.T) {
		h := newHarness(t)
		clientA := &gh.Client{Token: "tok-a"}
		clientB := &gh.Client{Token: "tok-b"}
		cw := &liveClientWatcher{fakeWatcher: h.watcher, client: clientA}
		h.engine.watcher = cw
		key := state.NewPRKey("o", "r", 1)
		now := h.clock.Now()
		h.engine.observeOpenPull(key, openPull(1, "author", "abc"), now)
		if err := h.book.SetRequest(key, state.Request{ID: "req-1", RequestedAt: now, Via: "cli"}); err != nil {
			t.Fatal(err)
		}
		pr := h.engine.prs[key]
		pr.decision = policy.Decision{Action: policy.ActionRun, Reason: policy.ReasonManualRequest, Trigger: policy.TriggerManual, RequestID: "req-1", Head: "abc"}
		if !h.engine.startAttempt(pr, now, nil) {
			t.Fatal("startAttempt returned false")
		}
		defer func() {
			pr.running.cancel()
			pr.running = nil
		}()
		if got := h.engine.buildPRView(pr).Current; got.State != "running" {
			t.Fatalf("initial running state = %+v", got)
		}

		// Swapping to a different client must invalidate the untagged in-process attempt.
		cw.client = clientB
		h.engine.me = "bob"
		if got := h.engine.buildPRView(pr).Current; got.State == "running" || got.Attempts != 0 || got.Latest != nil {
			t.Fatalf("swapped client inherited untagged running attempt: %+v", got)
		}
	})

	t.Run("token_change_before_discovery", func(t *testing.T) {
		h := newHarness(t)
		client := &gh.Client{Token: "tok-a"}
		cw := &liveClientWatcher{fakeWatcher: h.watcher, client: client}
		h.engine.watcher = cw
		key := state.NewPRKey("o", "r", 1)
		now := h.clock.Now()
		h.engine.observeOpenPull(key, openPull(1, "author", "abc"), now)
		if err := h.book.SetRequest(key, state.Request{ID: "req-1", RequestedAt: now, Via: "cli"}); err != nil {
			t.Fatal(err)
		}
		pr := h.engine.prs[key]
		pr.decision = policy.Decision{Action: policy.ActionRun, Reason: policy.ReasonManualRequest, Trigger: policy.TriggerManual, RequestID: "req-1", Head: "abc"}
		if !h.engine.startAttempt(pr, now, nil) {
			t.Fatal("startAttempt returned false")
		}
		defer func() {
			pr.running.cancel()
			pr.running = nil
		}()

		client.Token = "tok-b"
		h.engine.me = "bob"
		if got := h.engine.buildPRView(pr).Current; got.State == "running" || got.Attempts != 0 || got.Latest != nil {
			t.Fatalf("changed token inherited untagged running attempt: %+v", got)
		}
	})

	t.Run("account_switch_clears_boundary", func(t *testing.T) {
		h := newHarness(t)
		client := &gh.Client{Token: "tok-a"}
		cw := &liveClientWatcher{fakeWatcher: h.watcher, client: client}
		h.engine.watcher = cw
		key := state.NewPRKey("o", "r", 1)
		now := h.clock.Now()
		h.engine.observeOpenPull(key, openPull(1, "author", "abc"), now)
		if err := h.book.SetRequest(key, state.Request{ID: "req-1", RequestedAt: now, Via: "cli"}); err != nil {
			t.Fatal(err)
		}
		pr := h.engine.prs[key]
		pr.decision = policy.Decision{Action: policy.ActionRun, Reason: policy.ReasonManualRequest, Trigger: policy.TriggerManual, RequestID: "req-1", Head: "abc"}
		if !h.engine.startAttempt(pr, now, nil) {
			t.Fatal("startAttempt returned false")
		}
		defer func() {
			pr.running.cancel()
			pr.running = nil
		}()

		h.engine.me = "alice"
		if got := h.engine.buildPRView(pr).Current; got.State != "running" {
			t.Fatalf("initial owner lost running state: %+v", got)
		}
		h.engine.clearReviewerFacts()
		h.engine.me = "bob"
		if got := h.engine.buildPRView(pr).Current; got.State == "running" || got.Attempts != 0 || got.Latest != nil {
			t.Fatalf("new account inherited running attempt across boundary: %+v", got)
		}
	})

	t.Run("same_account_token_rotation_after_discovery_preserves_running", func(t *testing.T) {
		h := newHarness(t)
		client := &gh.Client{Token: "tok-a"}
		cw := &liveClientWatcher{fakeWatcher: h.watcher, client: client}
		h.engine.watcher = cw
		key := state.NewPRKey("o", "r", 1)
		now := h.clock.Now()
		h.engine.observeOpenPull(key, openPull(1, "author", "abc"), now)
		if err := h.book.SetRequest(key, state.Request{ID: "req-1", RequestedAt: now, Via: "cli"}); err != nil {
			t.Fatal(err)
		}
		pr := h.engine.prs[key]
		pr.decision = policy.Decision{Action: policy.ActionRun, Reason: policy.ReasonManualRequest, Trigger: policy.TriggerManual, RequestID: "req-1", Head: "abc"}
		if !h.engine.startAttempt(pr, now, nil) {
			t.Fatal("startAttempt returned false")
		}
		defer func() {
			if pr.running != nil {
				pr.running.cancel()
				pr.running = nil
			}
		}()

		// First poll discovers "alice" on tok-a, binding the in-process untagged attempt.
		h.engine.bindUntaggedAttempts("alice")
		h.engine.me = "alice"
		if got := h.engine.buildPRView(pr).Current; got.State != "running" {
			t.Fatalf("after discovery = %+v", got)
		}

		// In-place 401 refresh rotates token for the same account.
		client.Token = "tok-a-rotated"
		if got := h.engine.buildPRView(pr).Current; got.State != "running" || got.Attempts != 1 {
			t.Fatalf("same-account token rotation dropped running state: %+v", got)
		}
	})

	t.Run("run_history_invalidates_on_token_change_without_login_change", func(t *testing.T) {
		h := newHarness(t)
		client := &gh.Client{Token: "tok-a"}
		cw := &liveClientWatcher{fakeWatcher: h.watcher, client: client}
		h.engine.watcher = cw
		key := state.NewPRKey("o", "r", 1)
		now := h.clock.Now()
		h.engine.observeOpenPull(key, openPull(1, "author", "abc"), now)
		pr := h.engine.prs[key]
		h.engine.indexPreflightFailure(pr, state.AttemptEvent{
			ID: "pre-1", PR: key.String(), Head: "abc", At: now,
			Trigger: string(policy.TriggerWatch), Outcome: state.OutcomeFailed,
		})
		pr.decision = policy.Decision{Action: policy.ActionIdle, Reason: policy.ReasonFailed, FailedAttemptID: "pre-1"}
		if got := h.engine.buildPRView(pr).Current; got.State != "failed" || got.Attempts != 1 {
			t.Fatalf("before token change = %+v", got)
		}
		client.Token = "tok-b"
		if got := h.engine.buildPRView(pr).Current; got.State == "failed" || got.Attempts != 0 || got.LastFailure != nil {
			t.Fatalf("stale runHistory after token change = %+v", got)
		}
	})

	t.Run("initial_login_does_not_seed_me_before_first_poll", func(t *testing.T) {
		h := newHarness(t)
		eng, err := New(Options{
			Store:        h.store,
			Book:         h.book,
			Watcher:      h.watcher,
			Clock:        h.clock,
			InitialLogin: "smoke-bot",
		})
		if err != nil {
			t.Fatal(err)
		}
		if eng.me != "" {
			t.Fatalf("eng.me = %q, want empty before first poll completes", eng.me)
		}
		if eng.displayLogin() != "smoke-bot" {
			t.Fatalf("eng.displayLogin() = %q, want smoke-bot", eng.displayLogin())
		}
	})
}

func TestCurrentRunLegacyUntaggedReplay(t *testing.T) {
	t.Run("already reviewed", func(t *testing.T) {
		h := newHarness(t)
		key := state.NewPRKey("o", "r", 1)
		now := h.clock.Now()
		for _, ev := range []state.AttemptEvent{
			{Ev: state.EvStarted, ID: "legacy-done", PR: key.String(), Head: "abc", Trigger: string(policy.TriggerWatch), At: now},
			{Ev: state.EvFinished, ID: "legacy-done", PR: key.String(), Head: "abc", Trigger: string(policy.TriggerWatch), At: now, Outcome: state.OutcomeSucceeded},
		} {
			if err := h.store.AppendAttempt(ev); err != nil {
				t.Fatal(err)
			}
		}
		e, _ := recoverFinishForTest(t, h)
		e.watcher = h.watcher
		e.observeOpenPull(key, openPull(1, "author", "abc"), now)
		pr := e.prs[key]
		pr.decision = policy.Decision{Action: policy.ActionIdle, Reason: policy.ReasonAlreadyReviewed}
		e.me = ""
		if got := e.buildPRView(pr).Current; got.State != "unknown" {
			t.Fatalf("unverified login: %+v", got)
		}
		e.me = "me"
		if got := e.buildPRView(pr).Current; got.State != "done" || got.Attempts != 0 || got.Latest != nil {
			t.Fatalf("legacy already reviewed: %+v", got)
		}
		e.observeOpenPull(key, openPull(1, "author", "def"), now)
		if got := e.buildPRView(pr).Current; got.State != "done" {
			t.Fatalf("reviewed new head with older legacy attempt: %+v", got)
		}
		// Another named account's attempt on a different head must remain isolated.
		e.indexPreflightFailure(pr, state.AttemptEvent{
			ID: "other-head", Login: "other", PR: key.String(), Head: "otherhead",
			Trigger: string(policy.TriggerWatch), At: now, Outcome: state.OutcomeFailed,
		})
		if got := e.buildPRView(pr).Current; got.State != "unknown" {
			t.Fatalf("other account attempt on different head must stay unknown: %+v", got)
		}
	})

	t.Run("terminal failure", func(t *testing.T) {
		h := newHarness(t)
		key := state.NewPRKey("o", "r", 2)
		now := h.clock.Now()
		ev := state.AttemptEvent{
			Ev: state.EvPreflightFailed, ID: "legacy-fail", PR: key.String(), Head: "abc",
			Trigger: string(policy.TriggerWatch), At: now,
			Outcome: state.OutcomeFailed, ErrorClass: string(policy.ErrClassProviderRejected),
		}
		if err := h.store.AppendAttempt(ev); err != nil {
			t.Fatal(err)
		}
		e, _ := recoverFinishForTest(t, h)
		e.watcher = h.watcher
		e.observeOpenPull(key, openPull(2, "author", "abc"), now)
		pr := e.prs[key]
		pr.decision = policy.Decide(e.input(pr, now))
		e.me = ""
		if got := e.buildPRView(pr).Current; got.State != "unknown" {
			t.Fatalf("unverified login: %+v", got)
		}
		e.me = "me"
		if got := e.buildPRView(pr).Current; got.State != "failed" || got.Attempts != 0 || got.LastFailure == nil || got.LastFailure.ID != "legacy-fail" || got.Latest == nil || got.Latest.ID != "legacy-fail" || got.RetryEligible == nil || *got.RetryEligible {
			t.Fatalf("legacy terminal failure: %+v", got)
		}
	})
}
