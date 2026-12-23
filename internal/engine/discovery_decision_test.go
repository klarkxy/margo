package engine

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

func (h *harness) injectOpenPull(key state.PRKey, p gh.Pull) error {
	return h.engine.call(h.ctx, func() error {
		h.engine.observeOpenPull(key, p, h.clock.Now())
		h.engine.decideAndDispatch([]state.PRKey{key})
		return nil
	})
}

func (h *harness) waitFailedChecks(calls int) time.Time {
	h.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		s := h.engine.Snapshot()
		if len(s.PRs) == 1 && s.PRs[0].Reason == policy.ReasonChecksFailed && s.PRs[0].Action == policy.ActionWait && s.PRs[0].At.After(h.clock.Now()) && h.watcher.checksCallCount() == calls {
			return s.PRs[0].At
		}
		time.Sleep(time.Millisecond)
	}
	h.t.Fatalf("no failed-checks deadline after %d calls: %+v", calls, h.engine.Snapshot())
	return time.Time{}
}

func TestDiscovery_T26SameHeadFailureRecovers(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.WaitForChecks = new(true)
	h.cfg.Watch.Debounce = "1ms"
	h.watcher.checksState = gh.ChecksFailed
	h.watcher.results = []watch.Result{pullResult("o/r", "o", "r", openPull(1, "me", "aaa111"))}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(time.Millisecond)
	due := h.waitFailedChecks(1)
	if want := h.clock.Now().Add(10 * time.Minute); !due.Equal(want) {
		t.Fatalf("retry at %v want %v", due, want)
	}
	<-h.watcher.checksStarted
	h.watcher.mu.Lock()
	h.watcher.checksState = gh.ChecksNone
	h.watcher.checksErr = errors.New("unavailable")
	gate := make(chan struct{})
	h.watcher.checksGate = gate
	h.watcher.mu.Unlock()
	h.advance(10*time.Minute - time.Nanosecond)
	if n := h.watcher.checksCallCount(); n != 1 {
		t.Fatalf("early recheck: %d", n)
	}
	h.advance(time.Nanosecond)
	select {
	case <-h.watcher.checksStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("no retry")
	}
	for range 4 {
		h.engine.DocChanged(state.NewPRKey("o", "r", 1))
	}
	h.barrier()
	close(gate)
	due = h.waitFailedChecks(2)
	h.expectNoStart()
	h.watcher.mu.Lock()
	h.watcher.checksErr = nil
	h.watcher.checksState = gh.ChecksPassed
	h.watcher.mu.Unlock()
	h.advance(due.Sub(h.clock.Now()))
	a := h.awaitStarted()
	if a.Head != "aaa111" || a.Trigger != policy.TriggerWatch || h.watcher.checksCallCount() != 3 {
		t.Fatalf("attempt %+v calls %d", a, h.watcher.checksCallCount())
	}
	h.finishAndWait(a.ID, ExecResult{Draft: draftFor("o", "r", 1, a.Head)})
	h.advance(10 * time.Minute)
	h.expectNoStart()
}

func TestDiscovery_T26StaleCheckIgnored(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.WaitForChecks = new(true)
	h.cfg.Watch.Debounce = "1ms"
	h.watcher.checksGate = make(chan struct{})
	h.watcher.checksGateSHA = "old"
	h.watcher.results = []watch.Result{pullResult("o/r", "o", "r", openPull(1, "me", "old"))}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(time.Millisecond)
	select {
	case <-h.watcher.checksStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("checks not started")
	}
	h.watcher.mu.Lock()
	h.watcher.checksState = gh.ChecksFailed
	h.watcher.mu.Unlock()
	next := openPull(1, "me", "new")
	next.State = "open"
	if err := h.injectOpenPull(state.NewPRKey("o", "r", 1), next); err != nil {
		t.Fatal(err)
	}
	h.advance(time.Millisecond)
	h.waitFailedChecks(2)
	close(h.watcher.checksGate)
	h.expectNoStart()
	h.waitFailedChecks(2)
}

func requestedPull(n int, reviewers ...string) gh.Pull {
	p := openPull(n, "author", "abc")
	p.State = "open"
	p.ReviewersKnown = true
	p.RequestedReviewers = append([]string{}, reviewers...)
	return p
}

func TestDiscovery_T27WithdrawalStopsRunningAndQueued(t *testing.T) {
	h := newHarness(t)
	h.cfg.Concurrency = 1
	h.cfg.Watch.AutoPost = true
	h.cfg.Watch.Who = "requested"
	h.cfg.Watch.Debounce = "1ms"
	h.watcher.results = []watch.Result{pullResult("o/r", "o", "r", requestedPull(1, "ME"), requestedPull(2, "me"))}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(time.Millisecond)
	a := h.awaitStarted()
	other := 3 - a.PR.Number
	for _, n := range []int{other, a.PR.Number} {
		key := state.NewPRKey("o", "r", n)
		if err := h.injectOpenPull(key, requestedPull(n)); err != nil {
			t.Fatal(err)
		}
	}
	h.exec.waitCanceled(t, a.ID)
	if v := h.finishAndWait(a.ID, ExecResult{Draft: draftFor("o", "r", a.PR.Number, "abc")}); v.Outcome != state.OutcomeStopped {
		t.Fatalf("outcome %s", v.Outcome)
	}
	h.expectNoStart()
	if len(h.publisher.posts) != 0 {
		t.Fatal("revoked attempt published")
	}
	if _, err := h.engine.Request(h.ctx, state.NewPRKey("o", "r", other), state.ReviewParams{}, "test"); err != nil {
		t.Fatal(err)
	}
	manual := h.awaitStarted()
	if manual.Trigger != policy.TriggerManual {
		t.Fatalf("manual attempt: %+v", manual)
	}
	h.finishAndWait(manual.ID, ExecResult{Draft: draftFor("o", "r", other, "abc")})
	if len(h.publisher.posts) != 0 {
		t.Fatal("manual attempt auto-published")
	}
}

func TestDiscovery_T27MissingIsNotWithdrawalOrInvitation(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.Who = "requested"
	p := requestedPull(1, "ME", "second")
	unknown := requestedPull(1)
	unknown.ReviewersKnown = false
	unknown.RequestedReviewers = nil
	changed := pullResult("o/r", "o", "r", unknown)
	changed.Me = "second"
	h.watcher.results = []watch.Result{pullResult("o/r", "o", "r", p), changed, changed}
	h.cfg.Watch.Debounce = "30m"
	h.start()
	defer h.stop()
	h.releasePoll()
	key := state.NewPRKey("o", "r", 1)
	check := func(p gh.Pull, reason policy.Reason) {
		t.Helper()
		if err := h.injectOpenPull(key, p); err != nil {
			t.Fatal(err)
		}
		if got := h.engine.Snapshot().PRs[0].Reason; got != reason {
			t.Fatalf("%+v: %s want %s", p, got, reason)
		}
	}
	check(unknown, policy.ReasonDebounce)
	h.advance(10 * time.Minute)
	// The identity transition may force a fresh poll before recording.
	h.watcher.release <- struct{}{}
	h.releasePoll()
	check(unknown, policy.ReasonReviewersUnknown)
	check(p, policy.ReasonDebounce)
	check(requestedPull(1), policy.ReasonNoRuleMatched)
	check(unknown, policy.ReasonNoRuleMatched)
	check(p, policy.ReasonDebounce)
	unknown.HeadSHA = "other"
	check(unknown, policy.ReasonReviewersUnknown)
}

func TestDiscovery_T27ExecutorWithdrawalPreventsAutoPost(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.Who = "requested"
	h.cfg.Watch.AutoPost = true
	h.cfg.Watch.Debounce = "1ms"
	h.watcher.results = []watch.Result{pullResult("o/r", "o", "r", requestedPull(1, "Me"))}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(time.Millisecond)
	a := h.awaitStarted()
	empty := requestedPull(1)
	finished := h.finishAndWait(a.ID, ExecResult{Draft: draftFor("o", "r", 1, "abc"), Pull: &empty})
	if finished.Outcome != state.OutcomeSucceeded || finished.DraftID == "" {
		t.Fatalf("draft lost: %+v", finished)
	}
	view := h.engine.Snapshot().PRs[0]
	if view.Publishing || view.Reason != policy.ReasonNoRuleMatched || len(h.publisher.posts) > 0 {
		t.Fatalf("withdrawn before auto-post: %+v", view)
	}
}

func TestDiscovery_T27ProbeAndManualReopenPreserveExplicitEmpty(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/repos/o/r/pulls/1" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `{"number":1,"state":"open","base":{"repo":{"full_name":"o/r"}},"head":{"sha":"abc"},"requested_reviewers":[]}`)
	}))
	defer server.Close()
	client := &gh.Client{BaseURL: server.URL, HTTP: server.Client()}
	w := watch.New(watch.Options{GitHub: client})
	key := state.NewPRKey("o", "r", 1)
	p := w.ProbePRs(t.Context(), []state.PRKey{key})[key]
	if p.State != watch.ProbeOpen || !p.Pull.ReviewersKnown || p.Pull.RequestedReviewers == nil || len(p.Pull.RequestedReviewers) != 0 {
		t.Fatalf("probe: %+v", p)
	}
	h := newHarness(t)
	h.start()
	defer h.stop()
	h.releasePoll()
	if err := h.engine.call(h.ctx, func() error {
		h.engine.pr(key).obs = &policy.Observation{State: "closed"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.engine.RecheckClosed(h.ctx, key, client); err != nil {
		t.Fatal(err)
	}
	obs, err := callActor(h.engine, h.ctx, func() (policy.Observation, error) { return *h.engine.pr(key).obs, nil })
	if err != nil || obs.State != "open" || !obs.ReviewersKnown || obs.RequestedReviewers == nil || len(obs.RequestedReviewers) != 0 {
		t.Fatalf("reopened: %+v %v", obs, err)
	}
}

func TestDiscovery_T27LiveWithdrawalBeforeFreshPublish(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.Who = "requested"
	h.cfg.Watch.AutoPost = true
	h.cfg.Watch.Debounce = "1ms"
	h.watcher.results = []watch.Result{pullResult("o/r", "o", "r", requestedPull(1, "Me"))}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/repos/o/r/pulls/1" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `{"number":1,"state":"open","base":{"repo":{"full_name":"o/r"}},"head":{"sha":"abc"},"user":{"login":"author"},"author_association":"MEMBER","requested_reviewers":[]}`)
	}))
	defer server.Close()
	h.engine.publisher = RunnerPublisher{
		GitHub: &gh.Client{BaseURL: server.URL, HTTP: server.Client()},
		Book:   h.book, LoadForPost: func() (store.Config, error) { return h.cfg, nil },
	}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(time.Millisecond)
	a := h.awaitStarted()
	finished := h.finishAndWait(a.ID, ExecResult{Draft: draftFor("o", "r", 1, "abc")})
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		v, _ := h.engine.Attempt(a.ID)
		if v.Publish == nil {
			time.Sleep(time.Millisecond)
			continue
		}
		d, err := h.book.LoadDraft(finished.DraftID)
		if v.Publish.Status != "skipped" || err != nil || d.Status != store.DraftOpen || d.PublishIntent != nil {
			t.Fatalf("publication: %+v draft %+v err %v", v.Publish, d, err)
		}
		return
	}
	t.Fatal("publication decision did not complete")
}

func TestDiscovery_T27PausedAccountSwitchDropsReviewerFacts(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/user" {
			t.Errorf("unexpected paused request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `{"login":"other"}`)
	}))
	defer server.Close()
	h := newHarness(t)
	h.cfg.Watch.Who = "requested"
	h.watcher.results = []watch.Result{pullResult("o/r", "o", "r", requestedPull(1, "me", "other"))}
	h.start()
	defer h.stop()
	h.releasePoll()
	if err := h.engine.SetPaused(h.ctx, true); err != nil {
		t.Fatal(err)
	}
	key := state.NewPRKey("o", "r", 1)
	if err := h.engine.call(h.ctx, func() error {
		p := h.engine.pr(key)
		p.checks = &policy.Checks{State: gh.ChecksPassed, At: h.clock.Now()}
		p.checksSha = p.obs.HeadSHA
		h.engine.watcher = watch.New(watch.Options{GitHub: &gh.Client{BaseURL: server.URL, HTTP: server.Client()}})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.engine.RefreshWatch(h.ctx); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for h.engine.Snapshot().Me != "other" {
		if time.Now().After(deadline) {
			t.Fatalf("replacement account not observed: %+v", h.engine.Snapshot())
		}
		time.Sleep(time.Millisecond)
	}
	stale, err := callActor(h.engine, h.ctx, func() (bool, error) {
		p := h.engine.pr(key)
		return p.checks != nil || p.obs.ReviewersKnown || p.obs.RequestedReviewers != nil, nil
	})
	if err != nil || stale {
		t.Fatalf("retained reviewer facts after paused account switch: stale=%v err=%v", stale, err)
	}
}

func TestDiscovery_T27ShutdownDrainsLiveApproval(t *testing.T) {
	for _, withdraw := range []bool{false, true} {
		t.Run(fmt.Sprint("withdraw=", withdraw), func(t *testing.T) {
			h := newHarness(t)
			h.engine.shutdownGrace = 4 * time.Second
			h.cfg.Watch.Who = "requested"
			h.cfg.Watch.Debounce = "1ms"
			h.cfg.Watch.AutoPost = true
			h.watcher.results = []watch.Result{pullResult("o/r", "o", "r", requestedPull(1, "me"))}
			reading, release := make(chan struct{}), make(chan struct{})
			var posts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == "GET" && r.URL.Path == "/repos/o/r/pulls/1":
					close(reading)
					select {
					case <-release:
					case <-r.Context().Done():
						return
					}
					reviewers := `[{"login":"me"}]`
					if withdraw {
						reviewers = "[]"
					}
					fmt.Fprintf(w, `{"number":1,"state":"open","base":{"repo":{"full_name":"o/r"}},"head":{"sha":"abc"},"user":{"login":"author"},"author_association":"MEMBER","requested_reviewers":%s}`, reviewers)
				case r.Method == "POST" && r.URL.Path == "/repos/o/r/pulls/1/reviews":
					posts.Add(1)
					fmt.Fprint(w, `{"id":42,"submitted_at":"2026-12-10T00:00:00Z"}`)
				default:
					t.Errorf("unexpected fake request: %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			h.engine.publisher = RunnerPublisher{GitHub: &gh.Client{BaseURL: server.URL, HTTP: server.Client()}, Book: h.book, LoadForPost: func() (store.Config, error) { return h.cfg, nil }}
			h.start()
			defer h.stop()
			h.releasePoll()
			h.advance(time.Millisecond)
			a := h.awaitStarted()
			h.finishAndWait(a.ID, ExecResult{Draft: draftFor("o", "r", 1, "abc")})
			select {
			case <-reading:
			case <-time.After(3 * time.Second):
				t.Fatal("no live read")
			}
			h.cancel()
			deadline := time.Now().Add(2 * time.Second)
			for !errors.Is(h.engine.call(t.Context(), func() error { return nil }), ErrStopped) {
				if time.Now().After(deadline) {
					close(release)
					t.Fatal("actor failed to stop new work")
				}
				time.Sleep(time.Millisecond)
			}
			close(release)
			h.stop()
			v, _ := h.engine.Attempt(a.ID)
			if v.Publish == nil {
				t.Fatal("missing publication receipt")
			}
			if withdraw {
				if v.Publish.Status != "skipped" || posts.Load() != 0 || len(v.Publish.Warnings) == 0 {
					t.Fatalf("withdrawal during drain: %+v posts=%d", v.Publish, posts.Load())
				}
			} else if v.Publish.Status != "posted" || v.Publish.ReviewID != 42 || posts.Load() != 1 {
				t.Fatalf("admitted publication lost: %+v posts=%d", v.Publish, posts.Load())
			}
		})
	}
}

func TestDiscovery_T27FirstIdentityPreservesLiveReviewer(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.Who = "requested"
	h.watcher.results = []watch.Result{pullResult("o/r", "o", "r")}
	h.start()
	defer h.stop()
	h.awaitPollStarted()
	key := state.NewPRKey("o", "r", 1)
	if err := h.injectOpenPull(key, requestedPull(1, "me")); err != nil {
		t.Fatal(err)
	}
	h.watcher.release <- struct{}{}
	select {
	case <-h.watcher.recorded:
	case <-time.After(3 * time.Second):
		t.Fatal("poll not applied")
	}
	h.barrier()
	if got := h.engine.Snapshot().PRs[0].Reason; got != policy.ReasonDebounce {
		t.Fatalf("first login lost reviewer: %v", got)
	}
}

func TestDiscovery_T26PauseCancelsInflightAndRefreshesOnResume(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.WaitForChecks = new(true)
	h.cfg.Watch.Debounce = "1ms"
	h.watcher.checksGate = make(chan struct{})
	h.watcher.checksState = gh.ChecksPassed
	h.watcher.results = []watch.Result{pullResult("o/r", "o", "r", openPull(1, "me", "abc"))}
	h.watcher.results = append(h.watcher.results, h.watcher.results[0])
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(time.Millisecond)
	select {
	case <-h.watcher.checksStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("no initial checks")
	}
	if err := h.engine.SetPaused(h.ctx, true); err != nil {
		t.Fatal(err)
	}
	if v := h.engine.Snapshot().PRs[0]; v.Reason != policy.ReasonPaused || !v.At.IsZero() {
		t.Fatalf("pause did not suspend checks: %+v", v)
	}
	key := state.NewPRKey("o", "r", 1)
	active, err := callActor(h.engine, h.ctx, func() (bool, error) { return h.engine.pr(key).checksCancel != nil, nil })
	if err != nil || active {
		t.Fatalf("in-flight check not canceled: %v %v", active, err)
	}
	close(h.watcher.checksGate)
	h.advance(20 * time.Minute)
	h.expectNoStart()
	if calls := h.watcher.checksCallCount(); calls != 1 {
		t.Fatalf("paused check calls=%d", calls)
	}
	if err := h.engine.SetPaused(h.ctx, false); err != nil {
		t.Fatal(err)
	}
	h.releasePoll()
	a := h.awaitStarted()
	if calls := h.watcher.checksCallCount(); calls != 2 {
		t.Fatalf("stale pass accepted, calls=%d", calls)
	}
	h.finishAndWait(a.ID, ExecResult{Draft: draftFor("o", "r", 1, a.Head)})
}

func TestDiscovery_T26FirstUnreadableDoesNotRun(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.WaitForChecks = new(true)
	h.cfg.Watch.Debounce = "1ms"
	h.watcher.checksErr = &gh.APIError{Status: 429, RateLimited: true, RetryAfter: 25 * time.Minute}
	h.watcher.results = []watch.Result{pullResult("o/r", "o", "r", openPull(1, "me", "abc"))}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(time.Millisecond)
	due := h.clock.Now().Add(25 * time.Minute)
	deadline := time.Now().Add(3 * time.Second)
	for {
		v := h.engine.Snapshot().PRs[0]
		if v.Reason == policy.ReasonChecksUnknown && v.At.Equal(due) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("missing safe retry after 429: %+v", v)
		}
		time.Sleep(time.Millisecond)
	}
	h.watcher.mu.Lock()
	h.watcher.checksErr = nil
	h.watcher.checksState = gh.ChecksNone
	h.watcher.mu.Unlock()
	h.advance(25*time.Minute - time.Nanosecond)
	h.expectNoStart()
	if n := h.watcher.checksCallCount(); n != 1 {
		t.Fatalf("early calls: %d", n)
	}
	h.advance(time.Nanosecond)
	a := h.awaitStarted()
	if n := h.watcher.checksCallCount(); n != 2 {
		t.Fatalf("missed confirmed empty response: %d", n)
	}
	h.finishAndWait(a.ID, ExecResult{Draft: draftFor("o", "r", 1, a.Head)})
}
