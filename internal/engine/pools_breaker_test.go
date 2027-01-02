package engine

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"iter"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/secret"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

func TestPerEndpointBreakerIsolatesHealthyProvidersAndPools(t *testing.T) {
	h := newHarness(t)
	h.cfg.Concurrency = 1
	h.cfg.Watch.Debounce = "1ms"
	h.cfg.Watch.Limits.PerHour = 20
	h.cfg.Watch.Limits.PerDay = 100
	h.cfg.Model = "p1/flaky"
	h.cfg.Pools = map[string]store.PoolConfig{
		"resilient": {
			Strategy: store.PoolStrategyFailover,
			Models:   []string{"p1/flaky", "p2/good"},
		},
	}
	h.cfg.Routes = []store.RouteConfig{
		{Name: "healthy-repo", Repos: []string{"good/*"}, Model: "p2/good"},
		{Name: "pooled-repo", Repos: []string{"pool/*"}, Model: "@resilient"},
	}

	// First poll only flaky repos so p1/flaky trips its breaker cleanly, then
	// introduce healthy good/r1 and pooled pool/r1 while p1/flaky is OPEN.
	h.watcher.results = []watch.Result{
		{
			Me:      "me",
			Outcome: &watch.PollOutcome{},
			Repos: []watch.RepoPulls{
				{Repo: "flaky/r1", Owner: "flaky", RepoName: "r1", Pulls: []gh.Pull{openPull(1, "me", "h1")}},
				{Repo: "flaky/r2", Owner: "flaky", RepoName: "r2", Pulls: []gh.Pull{openPull(2, "me", "h2")}},
				{Repo: "flaky/r3", Owner: "flaky", RepoName: "r3", Pulls: []gh.Pull{openPull(3, "me", "h3")}},
				{Repo: "flaky/r4", Owner: "flaky", RepoName: "r4", Pulls: []gh.Pull{openPull(4, "me", "h4")}},
			},
		},
	}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)

	// Trip p1/flaky breaker via flaky/r1..r3.
	for range 3 {
		att := h.awaitStarted()
		h.finishAndWait(att.ID, ExecResult{
			Model: "p1/flaky",
			Err:   &llm.HTTPError{StatusCode: 503, Body: "upstream overloaded"},
		})
	}
	if h.engine.IsEndpointHealthy("p1/flaky") {
		t.Fatal("p1/flaky endpoint should be marked unhealthy while breaker is open")
	}
	if !h.engine.IsEndpointHealthy("p2/good") {
		t.Fatal("p2/good endpoint must remain healthy")
	}

	// Now introduce good/r1 and pool/r1 while p1/flaky is OPEN: both must start
	// immediately while flaky/r4 remains held in breaker_open!
	if err := h.engine.call(h.ctx, func() error {
		now := h.clock.Now()
		h.engine.observeOpenPull(state.NewPRKey("good", "r1", 1), openPull(1, "me", "h5"), now)
		h.engine.observeOpenPull(state.NewPRKey("pool", "r1", 1), openPull(1, "me", "h6"), now)
		h.engine.decideAndDispatch(nil)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	h.advance(2 * time.Millisecond)

	startedRepos := map[string]bool{}
	for range 2 {
		att := h.awaitStarted()
		startedRepos[att.PR.FullName()] = true
		h.finishAndWait(att.ID, ExecResult{
			Model: "p2/good",
			Draft: draftFor(att.PR.Owner, att.PR.Repo, att.PR.Number, att.Head),
		})
	}
	if !startedRepos["good/r1"] || !startedRepos["pool/r1"] {
		t.Fatalf("expected good/r1 and pool/r1 to bypass open p1/flaky breaker, started=%v", startedRepos)
	}
	h.expectNoStart()

	snap := h.engine.Snapshot()
	byPR := map[string]*PRView{}
	for _, pv := range snap.PRs {
		byPR[pv.Key.String()] = pv
	}
	if got := byPR["flaky/r4#4"]; got == nil || got.Reason != policy.ReasonBreakerOpen {
		t.Fatalf("flaky/r4#4 view = %+v, want breaker_open", got)
	}
}

func TestSingleModelTransientFailureCountsOnceTowardBreaker(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	t.Cleanup(store.SetConfigDirForTest(t.TempDir()))
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	secret.UseMemoryForTest(t)

	_, baseSHA, headSHA := setupEngineCheckpointRepo(t)
	cpStore := review.NewCheckpointStore(t.TempDir())

	ghSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/r/pulls/9":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number":             9,
				"state":              "open",
				"title":              "breaker test pr",
				"body":               "",
				"html_url":           "https://github.com/o/r/pull/9",
				"author_association": "OWNER",
				"user":               map[string]any{"login": "me"},
				"base":               map[string]any{"sha": baseSHA},
				"head":               map[string]any{"sha": headSHA},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ghSrv.Close()

	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "300")
		http.Error(w, `{"error":{"message":"upstream overloaded"}}`, http.StatusServiceUnavailable)
	}))
	defer llmSrv.Close()

	if err := secret.Set("up", "sk-test"); err != nil {
		t.Fatal(err)
	}
	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	book, err := state.OpenBook(st, nil)
	if err != nil {
		t.Fatal(err)
	}
	clock := newFakeClock()
	watcher := newFakeWatcher()
	pub := newFakePublisher()

	cfg := store.DefaultConfig()
	cfg.Concurrency = 1
	cfg.Model = "up/m1"
	cfg.Plan = "groups"
	cfg.Providers = []store.ProviderConfig{
		{Name: "up", Protocol: store.ProtocolOpenAIChat, BaseURL: llmSrv.URL + "/v1"},
	}
	cfg.Repos = []store.RepoConfig{{Name: "o/r"}}

	ghClient := &gh.Client{
		BaseURL: ghSrv.URL,
		Token:   "gh-token",
		HTTP:    ghSrv.Client(),
	}
	eng, err := New(Options{
		LoadConfig: func() (store.Config, error) { return cfg, nil },
		Store:      st,
		Book:       book,
		Watcher:    watcher,
		Executor: &RunnerExecutor{
			GitHub:      ghClient,
			Book:        book,
			Checkpoints: cpStore,
		},
		Publisher: pub,
		Clock:     clock,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = eng.Run(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()
	watcher.release <- struct{}{}

	key := state.NewPRKey("o", "r", 9)
	waitAttempt := func(prevID string) AttemptView {
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			snap := eng.Snapshot()
			for _, pv := range snap.PRs {
				if pv.Key == key && pv.Last != nil && pv.Last.ID != prevID && pv.Last.Outcome != "" {
					return *pv.Last
				}
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for attempt after %q", prevID)
		return AttemptView{}
	}

	if _, err := eng.Request(ctx, key, state.ReviewParams{}, "cli"); err != nil {
		t.Fatal(err)
	}
	a1 := waitAttempt("")
	if a1.Outcome != state.OutcomeFailed || a1.ErrorClass != policy.ErrClassProviderTransient {
		t.Fatalf("attempt 1 = %+v, want failed / provider_transient", a1)
	}
	if !eng.IsEndpointHealthy("up/m1") {
		t.Fatal("breaker opened after 1st failure (double-counting regression)")
	}

	if current := eng.Snapshot().PRs[0].Current; !current.NextAt.Equal(clock.Now().Add(5 * time.Minute)) {
		t.Fatalf("503 Retry-After ignored: %+v", current)
	}
	clock.Advance(5 * time.Minute)
	a2 := waitAttempt(a1.ID)
	if a2.Outcome != state.OutcomeFailed || a2.ErrorClass != policy.ErrClassProviderTransient {
		t.Fatalf("attempt 2 = %+v, want failed / provider_transient", a2)
	}
	if !eng.IsEndpointHealthy("up/m1") {
		t.Fatal("breaker opened after 2nd failure; threshold is 3 (double-counting regression)")
	}

	clock.Advance(5 * time.Minute)
	a3 := waitAttempt(a2.ID)
	if a3.Outcome != state.OutcomeFailed || a3.ErrorClass != policy.ErrClassProviderTransient {
		t.Fatalf("attempt 3 = %+v, want failed / provider_transient", a3)
	}
	if eng.IsEndpointHealthy("up/m1") {
		t.Fatal("breaker should open after 3rd transient failure")
	}
}

func TestIncompleteDraftDoesNotResetEndpointBreaker(t *testing.T) {
	checkDraftBreakerReset(t, false)
}

func TestPendingRecheckDoesNotMaskSuccessfulWorkers(t *testing.T) {
	checkDraftBreakerReset(t, true)
}

func checkDraftBreakerReset(t *testing.T, pendingOnly bool) {
	t.Helper()
	h := newHarness(t)
	h.cfg.Concurrency = 1
	h.cfg.Watch.Debounce = "1ms"
	h.cfg.Watch.Limits.PerHour = 20
	h.cfg.Watch.Limits.PerDay = 100
	h.cfg.Model = "p1/flaky"
	h.watcher.results = []watch.Result{
		{
			Me:      "me",
			Outcome: &watch.PollOutcome{},
			Repos: []watch.RepoPulls{
				{Repo: "o/r1", Owner: "o", RepoName: "r1", Pulls: []gh.Pull{openPull(1, "me", "h1")}},
				{Repo: "o/r2", Owner: "o", RepoName: "r2", Pulls: []gh.Pull{openPull(2, "me", "h2")}},
				{Repo: "o/r3", Owner: "o", RepoName: "r3", Pulls: []gh.Pull{openPull(3, "me", "h3")}},
				{Repo: "o/r4", Owner: "o", RepoName: "r4", Pulls: []gh.Pull{openPull(4, "me", "h4")}},
			},
		},
	}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)

	// 2 transient 503 failures leave breaker closed (threshold=3).
	for range 2 {
		att := h.awaitStarted()
		h.finishAndWait(att.ID, ExecResult{
			Model: "p1/flaky",
			Err:   &llm.HTTPError{StatusCode: 503, Body: "overloaded"},
		})
	}
	if !h.engine.IsEndpointHealthy("p1/flaky") {
		t.Fatal("p1/flaky should remain healthy after 2 failures")
	}

	// A new pending request blocks publication independently of worker success.
	att3 := h.awaitStarted()
	partial := draftFor(att3.PR.Owner, att3.PR.Repo, att3.PR.Number, att3.Head)
	if pendingOnly {
		partial.PendingRechecks = []string{"queued"}
	} else {
		partial.IncompleteDirections = []string{"2. edge"}
	}
	h.finishAndWait(att3.ID, ExecResult{Model: "p1/flaky", Draft: partial})
	if !h.engine.IsEndpointHealthy("p1/flaky") {
		t.Fatal("p1/flaky should still be healthy after partial draft")
	}

	// The next failure trips the breaker only if the previous review failed.
	att4 := h.awaitStarted()
	h.finishAndWait(att4.ID, ExecResult{
		Model: "p1/flaky",
		Err:   &llm.HTTPError{StatusCode: 503, Body: "overloaded"},
	})
	if h.engine.IsEndpointHealthy("p1/flaky") != pendingOnly {
		t.Fatalf("unexpected breaker state for pendingOnly=%t", pendingOnly)
	}
}

func TestMixedTimeoutAndRejectionStopsRetryAndAccountsForEachWorker(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.Debounce = "1ms"
	h.cfg.Model = "p1/home"
	h.watcher.results = []watch.Result{pullResult("o/r", "o", "r", openPull(1, "me", "h1"))}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)
	a := h.awaitStarted()
	auth := &llm.HTTPError{StatusCode: 401}
	view := h.finishAndWait(a.ID, ExecResult{
		Model: "p1/home",
		Err: &review.IncompleteRetryableError{FailedAgents: []string{"slow", "denied"}, Cause: errors.Join(
			review.ErrReviewTimeout, &review.EndpointError{Endpoint: "p2/denied", Err: auth})},
		endpointLimits: map[string]error{"p2/denied": auth, "p3/other": &llm.HTTPError{StatusCode: 402, Body: "credits exhausted"}},
	})
	if view.ErrorClass != policy.ErrClassProviderRejected || policy.Transient(view.ErrorClass) || view.Outcome != state.OutcomeFailed {
		t.Fatalf("non-retryable rejection lost: %+v", view)
	}
	if !h.engine.IsEndpointHealthy("p1/home") || h.engine.IsEndpointHealthy("p2/denied") || h.engine.IsEndpointHealthy("p3/other") {
		t.Fatal("wrong cooldown attribution")
	}
	h.advance(policy.DefaultAuthCooldown + time.Second)
	if !h.engine.IsEndpointHealthy("p2/denied") || h.engine.IsEndpointHealthy("p3/other") {
		t.Fatal("cooldowns not isolated")
	}
	h.expectNoStart()
}

func TestIncompleteRetryPreservesOtherWorkersLimits(t *testing.T) {
	h := newHarness(t)
	h.cfg.Concurrency = 1
	h.cfg.Watch.Debounce = "1ms"
	h.cfg.Model = "p1/home"
	h.watcher.results = []watch.Result{{
		Me: "me", Outcome: &watch.PollOutcome{},
		Repos: []watch.RepoPulls{{Repo: "o/r", Owner: "o", RepoName: "r", Pulls: []gh.Pull{openPull(1, "me", "h1")}}},
	}}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)
	att := h.awaitStarted()
	view := h.finishAndWait(att.ID, ExecResult{
		Model: "p1/home",
		Err:   &review.IncompleteRetryableError{FailedAgents: []string{"transient"}, Cause: &llm.HTTPError{StatusCode: 503}},
		endpointLimits: map[string]error{
			"p1/home": &llm.HTTPError{StatusCode: 401},
			"p2/peer": &llm.HTTPError{StatusCode: 402, Body: "credits exhausted"},
		},
	})
	if view.Outcome != state.OutcomeFailed || view.ErrorClass != policy.ErrClassProviderTransient {
		t.Fatalf("changed retry cause: %+v", view)
	}
	if h.engine.IsEndpointHealthy("p1/home") || h.engine.IsEndpointHealthy("p2/peer") || !h.engine.IsEndpointHealthy("p3/other") {
		t.Fatal("lost a worker rejection or cooled down an unrelated endpoint")
	}
	h.advance(policy.DefaultAuthCooldown + time.Second)
	if !h.engine.IsEndpointHealthy("p1/home") || h.engine.IsEndpointHealthy("p2/peer") {
		t.Fatal("worker-specific cooldowns expired together")
	}
}

func TestDistinctUnnamedAndNamedModelBreakers(t *testing.T) {
	h := newHarness(t)
	h.cfg.Providers = []store.ProviderConfig{{BaseURL: "https://one.invalid"}, {Name: "p2", BaseURL: "https://two.invalid"}}
	if err := store.ValidateProviders(h.cfg.Providers); err != nil {
		t.Fatal(err)
	}
	const escaped, qualified = "//p2/model", "p2/model"
	providers := []llm.Provider{{}, {Name: "p2"}}
	p1, m1, err1 := llm.ResolveModel(escaped, providers)
	p2, m2, err2 := llm.ResolveModel(qualified, providers)
	if err1 != nil || err2 != nil || p1.Name == p2.Name || m1 != "p2/model" || m2 != "model" {
		t.Fatal("invalid endpoint fixture")
	}
	h.cfg.Pools = map[string]store.PoolConfig{"daily": {Models: []string{escaped, qualified}}}
	h.start()
	defer h.stop()
	h.releasePoll()
	e := h.engine
	e.RecordEndpointFailure(escaped, &llm.HTTPError{StatusCode: 401})
	h.barrier()
	if e.IsEndpointHealthy(escaped) || !e.IsEndpointHealthy(qualified) {
		t.Fatal("escaped model cooled down a different provider")
	}
	if err := e.call(h.ctx, func() error {
		if !e.breakerOpenUntilForSelection("@daily", h.clock.Now()).IsZero() {
			t.Error("healthy named candidate was blocked")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	e.recordEndpointAuth(e.breakerKey(qualified), true)
	if e.IsEndpointHealthy(escaped) {
		t.Fatal("unrelated success reset authentication")
	}
	single := store.Config{Providers: h.cfg.Providers[:1]}
	if store.CanonicalModelEndpoint(single, escaped) != store.CanonicalModelEndpoint(single, qualified) {
		t.Fatal("split aliases on one unnamed provider")
	}
}

func TestDispatchKeysSurviveProviderReload(t *testing.T) {
	h := newHarness(t)
	h.cfg.Providers = []store.ProviderConfig{{BaseURL: "https://old.invalid"}}
	rx := &RunnerExecutor{Book: h.book}
	e, err := New(Options{Store: h.store, Book: h.book, Watcher: h.watcher, Executor: rx, Clock: h.clock, LoadConfig: func() (store.Config, error) { return h.cfg, nil }})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = e
	h.start()
	defer h.stop()
	h.releasePoll()
	key := e.breakerKey("model")
	if err := e.call(h.ctx, func() error {
		h.cfg.Providers = []store.ProviderConfig{{Name: "p2", BaseURL: "https://new.invalid"}}
		e.reloadConfig()
		e.publishSnapshot("")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	e.recordEndpointAuth(key, false)
	if rx.IsEndpointHealthy(key) || !e.IsEndpointHealthy("model") {
		t.Fatal("old rejection applied to new provider")
	}
	e.recordEndpointAuth(key, true)
	rx.OnFailover(key, &llm.HTTPError{StatusCode: 429})
	h.barrier()
	if rx.IsEndpointHealthy(key) || !e.IsEndpointHealthy("p2/model") {
		t.Fatal("failover re-resolved a dispatch key")
	}
	e.RecordEndpointFailure("model", &llm.HTTPError{StatusCode: 401})
	h.barrier()
	e.recordEndpointAuth(key, true)
	if e.IsEndpointHealthy("model") {
		t.Fatal("old success reset new provider")
	}
}

func TestSameProviderNewAddressIsolatesRunningAttempt(t *testing.T) {
	h := newHarness(t)
	h.cfg.Model = "model"
	h.cfg.Providers = []store.ProviderConfig{{Name: "p", BaseURL: "https://old.invalid/v1"}, {Name: "q", BaseURL: "https://other.invalid"}}
	h.cfg.Pools = map[string]store.PoolConfig{"daily": {Models: []string{"model", "q/peer"}}}
	h.cfg.Watch.Debounce = "1ms"
	h.watcher.results = []watch.Result{pullResult("o/r", "o", "r", openPull(1, "me", "same"))}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)
	a := h.awaitStarted()
	e := h.engine
	old := e.breakerKey("model")
	rx := &RunnerExecutor{}
	rx.bindEngine(e)
	dispatched := runner.Deps{Config: e.Snapshot().config}
	rx.bindEndpoints(&dispatched)
	e.recordEndpointAuth(old, false)
	if e.IsEndpointHealthy("p/model") {
		t.Fatal("old alias did not share the rejection")
	}
	if err := e.call(h.ctx, func() error {
		h.cfg.Providers[0].BaseURL = "https://new.invalid/v1"
		e.reloadConfig()
		e.publishSnapshot("")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if dispatched.IsEndpointHealthy("model") || !e.IsEndpointHealthy("p/model") || !e.IsEndpointHealthy("model") {
		t.Error("old cooldown carried into new address")
	}
	e.recordEndpointAuth(old, false)
	e.RecordEndpointFailure("p/model", &llm.HTTPError{StatusCode: 401})
	h.barrier()
	e.recordEndpointAuth(old, true)
	if e.IsEndpointHealthy("model") {
		t.Error("old success cleared new rejection")
	}
	h.advance(policy.DefaultAuthCooldown + time.Second)
	dispatched.OnFailover("p/model", &llm.HTTPError{StatusCode: 429})
	h.barrier()
	if !e.IsEndpointHealthy("model") {
		t.Error("late old failure affected new address")
	}
	e.recordEndpointAuth(e.breakerKey("p/model"), true)
	e.RecordEndpointFailure("p/model", &llm.HTTPError{StatusCode: 401})
	h.barrier()
	if err := e.call(h.ctx, func() error {
		now := h.clock.Now()
		if until := e.breakerOpenUntilForSelection("model", now); !until.Equal(now.Add(policy.DefaultAuthCooldown)) {
			t.Errorf("scheduler cooldown: %v", until)
		}
		e.cfg.Model = "@daily"
		if endpoints := e.admissionEndpointsForPR(nil); len(endpoints) != 1 || endpoints[0] != "q/peer" {
			t.Errorf("incorrect worker names or admission: %q", endpoints)
		}
		e.cfg.Model = "model"
		if until := e.breakerOpenUntilForSelection("@daily", now); !until.IsZero() {
			t.Error("healthy peer was blocked")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	h.advance(policy.DefaultAuthCooldown + time.Second)
	view := h.finishAndWait(a.ID, ExecResult{Model: "model", Err: &llm.HTTPError{StatusCode: 401},
		endpointLimits: map[string]error{"q/peer": &llm.HTTPError{StatusCode: 429}}})
	if view.Model != "model" || !e.IsEndpointHealthy("p/model") || e.IsEndpointHealthy("q/peer") {
		t.Fatalf("terminal result crossed addresses or dropped peer limit: model=%s", view.Model)
	}
}

func TestEndpointHookNamesAndURLIdentity(t *testing.T) {
	h := newHarness(t)
	h.cfg.Providers = []store.ProviderConfig{{Name: "p", BaseURL: "https://host.invalid/one/v1/"}}
	key := breakerKeyFor(h.cfg, "model")
	h.cfg.Providers[0].BaseURL = "https://host.invalid/one"
	if key != breakerKeyFor(h.cfg, "p/model") {
		t.Fatal("equivalent /v1 addresses have separate cooldowns")
	}
	h.cfg.Providers[0].BaseURL = "https://host.invalid/two"
	if key == breakerKeyFor(h.cfg, "model") {
		t.Fatal("different API paths shared a cooldown")
	}
	var health, failed string
	x := RunnerExecutor{
		IsEndpointHealthy: func(name string) bool { health = name; return true },
		OnFailover:        func(name string, _ error) { failed = name },
	}
	x.bindEngine(h.engine)
	deps := runner.Deps{Config: h.cfg}
	x.bindEndpoints(&deps)
	if !deps.IsEndpointHealthy("model") {
		t.Fatal("custom health hook lost")
	}
	deps.OnFailover("model", &llm.HTTPError{StatusCode: 429})
	if health != "p/model" || failed != health {
		t.Fatalf("private key escaped to a custom hook: %q %q", health, failed)
	}
}

func TestAliasBreakerAccounting(t *testing.T) {
	h := newHarness(t)
	h.cfg.Model = "model"
	h.cfg.Providers = []store.ProviderConfig{{Name: "p1"}, {Name: "p2"}}
	h.cfg.Pools = map[string]store.PoolConfig{"daily": {Models: []string{"model", "p2/model"}}}
	h.cfg.Watch.Debounce = "1ms"
	h.watcher.results = []watch.Result{pullResult("o/r", "o", "r", openPull(1, "me", "abc"))}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)
	att := h.awaitStarted()
	e := h.engine
	e.RecordEndpointFailure("model", &llm.HTTPError{StatusCode: 401})
	h.barrier()
	if e.IsEndpointHealthy("p1/model") || !e.IsEndpointHealthy("p2/model") {
		t.Fatal("alias split or providers merged")
	}
	e.recordEndpointAuth("p1/model", true)
	if !e.IsEndpointHealthy("model") {
		t.Fatal("qualified success did not reset bare model")
	}
	h.advance(policy.DefaultAuthCooldown)
	e.RecordEndpointFailure("model", &llm.HTTPError{StatusCode: 401})
	e.RecordEndpointFailure("p2/model", &llm.HTTPError{StatusCode: 401})
	h.barrier()
	now := h.clock.Now()
	want := now.Add(policy.DefaultAuthCooldown)
	if err := e.call(h.ctx, func() error {
		for _, selection := range []string{"model", "p1/model", "@daily"} {
			if got := e.breakerOpenUntilForSelection(selection, now); !got.Equal(want) {
				t.Errorf("cooldown for %s = %v want %v", selection, got, want)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	h.advance(policy.DefaultAuthCooldown)
	view := h.finishAndWait(att.ID, ExecResult{Model: "model", Err: &llm.HTTPError{StatusCode: 429, RetryAfter: time.Minute}})
	if view.Model != "model" || e.IsEndpointHealthy("p1/model") || !e.IsEndpointHealthy("p2/model") {
		t.Fatalf("terminal result lost display name or endpoint isolation: %q", view.Model)
	}
}

func TestSkippedReviewDoesNotResetAuthStreak(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.Debounce = "1ms"
	h.cfg.Model = "p1/home"
	h.watcher.results = []watch.Result{pullResult("o/r", "o", "r", openPull(1, "me", "head"))}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)
	att := h.awaitStarted()
	h.engine.recordEndpointAuth(h.cfg.Model, false)
	h.advance(policy.DefaultAuthCooldown)
	h.finishAndWait(att.ID, ExecResult{Model: h.cfg.Model, SkippedNoOp: true})
	h.engine.recordEndpointAuth(h.cfg.Model, false)
	now := h.clock.Now()
	if got := h.engine.breakers.OpenUntil(h.cfg.Model, now); !got.Equal(now.Add(2 * policy.DefaultAuthCooldown)) {
		t.Fatalf("no-op reset auth streak, open until %v", got)
	}
}

type unauthorizedStream struct{}

func (unauthorizedStream) Stream(context.Context, llm.Request) iter.Seq2[llm.Event, error] {
	return func(yield func(llm.Event, error) bool) {
		yield(llm.Event{}, &llm.HTTPError{StatusCode: http.StatusUnauthorized})
	}
}

func TestUnauthorizedHeadersPrecedeBodyAndRecovery(t *testing.T) {
	for _, canceled := range []bool{false, true} {
		dir := t.TempDir()
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			set := policy.NewBreakerSet()
			var denied []time.Time
			ctx = review.WithEndpointAuth(ctx, func(name string, success bool) {
				if !success {
					denied = append(denied, time.Now())
				}
				set.RecordAuthForPR(name, success, time.Now(), "")
			})
			client := &llm.Client{
				Provider: llm.Provider{Protocol: llm.ProtocolOpenAIChat, BaseURL: "https://provider.invalid"},
				HTTPClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					r, w := io.Pipe()
					go func() {
						defer w.Close()
						time.Sleep(10 * time.Second)
						set.RecordAuthForPR("p/home", true, time.Now(), "")
						if canceled {
							cancel()
						}
						select {
						case <-req.Context().Done():
						case <-time.After(30 * time.Second):
						}
					}()
					return &http.Response{StatusCode: http.StatusUnauthorized, Body: r}, nil
				})},
			}
			start := time.Now()
			res, err := review.Run(ctx, review.Options{Input: authReviewInput(dir), Model: "home", EndpointModel: "p/home", Client: client, Artifacts: &review.Artifacts{Dir: dir}})
			if len(denied) != 1 || !denied[0].Equal(start) {
				t.Fatalf("cancel=%v rejection times=%v want only %v", canceled, denied, start)
			}
			if canceled {
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("lost cancellation: %v", err)
				}
			} else if policy.ClassifyError(err) != policy.ErrClassProviderRejected {
				t.Fatalf("lost typed rejection: %v", err)
			}
			for name, cause := range review.EndpointFailuresWithLimits(err, "p/home", res.EndpointLimits()) {
				set.RecordErrorForPR(name, cause, policy.ClassifyError(cause), time.Now(), "")
			}
			if !set.IsHealthy("p/home", time.Now()) {
				t.Fatal("late body reopened recovered endpoint")
			}
		})
	}
}

func authReviewInput(dir string) *source.ReviewInput {
	return &source.ReviewInput{Mode: source.ModeWorktree, RepoDir: dir, MainDir: dir, Diff: &diff.Set{Files: []*diff.File{
		{Path: "x.go", Status: diff.StatusModified, Added: 1, Hunks: []*diff.Hunk{{HeadStart: 1, HeadCount: 1, Lines: []diff.Line{{Kind: diff.LineAdded, Text: "package x", HeadLine: 1}}}}},
	}}}
}

func TestDelayedWorkerAuthFailureIsCountedOnce(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.Debounce = "1ms"
	h.cfg.Model = "p1/home"
	h.watcher.results = []watch.Result{pullResult("o/r", "o", "r", openPull(1, "me", "head"))}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)
	att := h.awaitStarted()
	at := h.clock.Now()
	h.engine.recordEndpointAuth(h.cfg.Model, false)
	h.advance(time.Second)
	dir := t.TempDir()
	input := authReviewInput(dir)
	observed := 0
	ctx := review.WithEndpointAuth(t.Context(), func(endpoint string, success bool) {
		if endpoint != h.cfg.Model || success {
			t.Errorf("unexpected model response: %s success=%v", endpoint, success)
		}
		observed++
		h.engine.recordEndpointAuth(endpoint, success)
	})
	res, err := review.Run(ctx, review.Options{Input: input, Model: "home", EndpointModel: h.cfg.Model, Client: unauthorizedStream{}, Artifacts: &review.Artifacts{Dir: dir}})
	res.Model = h.cfg.Model
	limits := res.EndpointLimits()
	if observed != 1 || policy.ClassifyError(err) != policy.ErrClassProviderRejected || policy.ClassifyError(limits[h.cfg.Model]) != policy.ErrClassProviderRejected {
		t.Fatalf("observations=%d err=%v limits=%v", observed, err, limits)
	}
	if got := h.engine.breakers.OpenUntil(h.cfg.Model, h.clock.Now()); !got.Equal(at.Add(policy.DefaultAuthCooldown)) {
		t.Fatalf("concurrent rejection changed cooldown: %v", got)
	}
	// The other workers outlive the original cooldown. Both the failover
	// callback and the terminal result must retain the cause without replaying it.
	h.advance(3 * time.Minute)
	h.engine.RecordEndpointFailure(h.cfg.Model, err)
	h.barrier()
	if !h.engine.IsEndpointHealthy(h.cfg.Model) {
		t.Fatal("failover replayed a rejection")
	}
	h.engine.recordEndpointAuth(h.cfg.Model, true)
	limits["p2/peer"] = &llm.HTTPError{StatusCode: http.StatusTooManyRequests}
	view := h.finishAndWait(att.ID, ExecResult{Model: h.cfg.Model, Err: err, endpointLimits: limits})
	if view.ErrorClass != policy.ErrClassProviderRejected || !h.engine.IsEndpointHealthy(h.cfg.Model) || h.engine.IsEndpointHealthy("p2/peer") {
		t.Fatalf("late rejection or missing peer limit: %+v", view)
	}
}

func TestPartialDraftPreservesEndpointLimits(t *testing.T) {
	h := newHarness(t)
	h.cfg.Concurrency = 1
	h.cfg.Watch.Debounce = "1ms"
	h.cfg.Model = "p1/home"
	h.watcher.results = []watch.Result{{
		Me: "me", Outcome: &watch.PollOutcome{},
		Repos: []watch.RepoPulls{{Repo: "o/r", Owner: "o", RepoName: "r", Pulls: []gh.Pull{openPull(1, "me", "h1")}}},
	}}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)
	att := h.awaitStarted()
	partial := draftFor(att.PR.Owner, att.PR.Repo, att.PR.Number, att.Head)
	partial.IncompleteDirections = []string{"2. edge"}
	view := h.finishAndWait(att.ID, ExecResult{Model: "p1/home", Draft: partial, endpointLimits: map[string]error{
		"p1/home": &llm.HTTPError{StatusCode: 401},
		"p2/peer": &llm.HTTPError{StatusCode: 429, Body: "credits exhausted"},
	}})
	if view.Outcome != state.OutcomeSucceeded || view.DraftID == "" {
		t.Fatalf("partial draft was lost: %+v", view)
	}
	if h.engine.IsEndpointHealthy("p1/home") || h.engine.IsEndpointHealthy("p2/peer") || !h.engine.IsEndpointHealthy("p3/other") {
		t.Fatal("cooldowns did not isolate failed endpoints")
	}
	h.advance(policy.DefaultAuthCooldown + time.Second)
	if !h.engine.IsEndpointHealthy("p1/home") || h.engine.IsEndpointHealthy("p2/peer") {
		t.Fatal("billing and authentication cooldowns should expire independently")
	}
}

func TestPoolImmediate429CooldownMarksEndpointUnhealthy(t *testing.T) {
	h := newHarness(t)
	h.cfg.Concurrency = 1
	h.cfg.Watch.Debounce = "1ms"
	h.cfg.Watch.Limits.PerHour = 20
	h.cfg.Watch.Limits.PerDay = 100
	h.cfg.Pools = map[string]store.PoolConfig{
		"daily": {
			Strategy: store.PoolStrategyFailover,
			Models:   []string{"p1/kimi", "p2/deepseek"},
		},
	}
	h.cfg.Model = "@daily"
	h.watcher.results = []watch.Result{
		{
			Me:      "me",
			Outcome: &watch.PollOutcome{},
			Repos: []watch.RepoPulls{
				{Repo: "o/r1", Owner: "o", RepoName: "r1", Pulls: []gh.Pull{openPull(1, "me", "h1")}},
			},
		},
	}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)

	att := h.awaitStarted()
	// Simulate pool failover reporting a single HTTP 429 on primary member p1/kimi.
	h.engine.RecordEndpointFailure("p1/kimi", &llm.HTTPError{StatusCode: 429, Body: "usage limit"})
	h.barrier()

	if h.engine.IsEndpointHealthy("p1/kimi") {
		t.Fatal("p1/kimi should be immediately unhealthy after single HTTP 429 failover")
	}
	if !h.engine.IsEndpointHealthy("p2/deepseek") {
		t.Fatal("p2/deepseek must remain healthy")
	}
	// Finish the attempt on the backup model.
	h.finishAndWait(att.ID, ExecResult{
		Model: "p2/deepseek",
		Draft: draftFor("o", "r1", 1, "h1"),
	})
	// Primary stays in cooldown until DefaultRateLimitCooldown elapses, then recovers.
	if h.engine.IsEndpointHealthy("p1/kimi") {
		t.Fatal("p1/kimi should remain in cooldown before expiry")
	}
	h.advance(policy.DefaultRateLimitCooldown)
	if !h.engine.IsEndpointHealthy("p1/kimi") {
		t.Fatal("p1/kimi should recover after 429 cooldown")
	}

	h.engine.RecordEndpointFailure("p1/kimi", &llm.HTTPError{StatusCode: http.StatusUnauthorized})
	h.engine.RecordEndpointFailure("p2/deepseek", &llm.HTTPError{StatusCode: http.StatusBadRequest})
	h.barrier()
	if h.engine.IsEndpointHealthy("p1/kimi") || !h.engine.IsEndpointHealthy("p2/deepseek") {
		t.Fatal("only the endpoint that rejected authentication should be cooling down")
	}
	h.advance(policy.DefaultAuthCooldown)
	if !h.engine.IsEndpointHealthy("p1/kimi") {
		t.Fatal("primary should become eligible for a fresh login after the auth cooldown")
	}
}

func TestFinishAttemptDoesNotMisattributeOverflow429ToPrimary(t *testing.T) {
	h := newHarness(t)
	h.cfg.Concurrency = 1
	h.cfg.Watch.Debounce = "1ms"
	h.cfg.Watch.Limits.PerHour = 20
	h.cfg.Watch.Limits.PerDay = 100
	h.cfg.Model = "p1/primary"
	h.watcher.results = []watch.Result{
		{
			Me:      "me",
			Outcome: &watch.PollOutcome{},
			Repos: []watch.RepoPulls{
				{Repo: "o/r1", Owner: "o", RepoName: "r1", Pulls: []gh.Pull{openPull(1, "me", "h1")}},
			},
		},
	}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)

	att := h.awaitStarted()
	// Attempt fails with a joined error where p1/primary got 503 and overflow p2/overflow got 429.
	h.finishAndWait(att.ID, ExecResult{
		Model: "p1/primary",
		Err: errors.Join(
			&review.EndpointError{Endpoint: "p1/primary", Err: &llm.HTTPError{StatusCode: 503, Body: "overloaded"}},
			&review.EndpointError{Endpoint: "p2/overflow", Err: &llm.HTTPError{StatusCode: 429, Body: "rate limit"}},
		),
	})
	if h.engine.IsEndpointHealthy("p2/overflow") {
		t.Fatal("overflow rejection did not reach the overflow breaker")
	}
	// Single 503 on primary must NOT trigger immediate 429 cooldown on p1/primary.
	if !h.engine.IsEndpointHealthy("p1/primary") {
		t.Fatal("p1/primary should remain healthy after single 503 when 429 came from overflow endpoint")
	}

	// Same-endpoint [503, 429] across directions must preserve the 429 and trigger immediate cooldown.
	h.advance(time.Minute + 2*time.Millisecond)
	att2 := h.awaitStarted()
	h.finishAndWait(att2.ID, ExecResult{
		Model: "p1/primary",
		Err: errors.Join(
			&review.EndpointError{Endpoint: "p1/primary", Err: &llm.HTTPError{StatusCode: 503, Body: "overloaded"}},
			&review.EndpointError{Endpoint: "p1/primary", Err: &llm.HTTPError{StatusCode: 429, Body: "rate limit"}},
		),
	})
	if h.engine.IsEndpointHealthy("p1/primary") {
		t.Fatal("p1/primary should enter immediate 429 cooldown when one direction returned 503 and another returned 429")
	}
}

func TestHalfOpenBreakerProbesOnePRAtATimeAndEscalatesOnFailure(t *testing.T) {
	h := newHarness(t)
	h.cfg.Concurrency = 3
	h.cfg.Watch.Debounce = "1ms"
	h.cfg.Watch.Limits.PerHour = 20
	h.cfg.Watch.Limits.PerDay = 100
	h.cfg.Model = "p1/flaky"
	h.watcher.results = []watch.Result{{
		Me:      "me",
		Outcome: &watch.PollOutcome{},
		Repos: []watch.RepoPulls{
			{Repo: "o/r1", Owner: "o", RepoName: "r1", Pulls: []gh.Pull{openPull(1, "me", "h1")}},
			{Repo: "o/r2", Owner: "o", RepoName: "r2", Pulls: []gh.Pull{openPull(2, "me", "h2")}},
			{Repo: "o/r3", Owner: "o", RepoName: "r3", Pulls: []gh.Pull{openPull(3, "me", "h3")}},
			{Repo: "o/r4", Owner: "o", RepoName: "r4", Pulls: []gh.Pull{openPull(4, "me", "h4")}},
		},
	}}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)

	// Start 3 concurrent PRs; as the 1st fails, the 4th takes the freed slot.
	// Failing all 4 trips p1/flaky (5m cooldown) and leaves all 4 PRs waiting.
	a1 := h.awaitStarted()
	a2 := h.awaitStarted()
	a3 := h.awaitStarted()
	h.finishAndWait(a1.ID, ExecResult{
		Model: "p1/flaky",
		Err:   &llm.HTTPError{StatusCode: http.StatusServiceUnavailable, Body: "overloaded"},
	})
	a4 := h.awaitStarted()
	for _, att := range []Attempt{a2, a3, a4} {
		h.finishAndWait(att.ID, ExecResult{
			Model: "p1/flaky",
			Err:   &llm.HTTPError{StatusCode: http.StatusServiceUnavailable, Body: "overloaded"},
		})
	}
	if h.engine.IsEndpointHealthy("p1/flaky") {
		t.Fatal("p1/flaky should be open after 3 failures")
	}
	h.expectNoStart()

	// After 5m cooldown expires, ONLY ONE PR may run as the half-open probe.
	h.advance(5*time.Minute + time.Second)
	probe1 := h.awaitStarted()
	h.expectNoStart()

	// Probe fails -> cooldown escalates to 10m; no sibling PR starts during 10m.
	h.finishAndWait(probe1.ID, ExecResult{
		Model: "p1/flaky",
		Err:   &llm.HTTPError{StatusCode: http.StatusServiceUnavailable, Body: "still overloaded"},
	})
	h.advance(6 * time.Minute)
	if h.engine.IsEndpointHealthy("p1/flaky") {
		t.Fatal("p1/flaky should still be in escalated 10m cooldown after 6m")
	}
	h.expectNoStart()

	// After full 10m expires, again ONLY ONE PR starts as the probe.
	h.advance(4*time.Minute + time.Second)
	probe2 := h.awaitStarted()
	h.expectNoStart()

	// Probe succeeds -> remaining waiting PRs immediately fan out concurrently.
	h.finishAndWait(probe2.ID, ExecResult{
		Model: "p1/flaky",
		Draft: draftFor(probe2.PR.Owner, probe2.PR.Repo, probe2.PR.Number, probe2.Head),
	})
	rest := []Attempt{h.awaitStarted(), h.awaitStarted(), h.awaitStarted()}
	for _, att := range rest {
		h.finishAndWait(att.ID, ExecResult{
			Model: "p1/flaky",
			Draft: draftFor(att.PR.Owner, att.PR.Repo, att.PR.Number, att.Head),
		})
	}
}

func TestHalfOpenProbeInPoolRoutesOtherPRsToHealthyBackup(t *testing.T) {
	h := newHarness(t)
	h.cfg.Concurrency = 2
	h.cfg.Watch.Debounce = "1ms"
	h.cfg.Watch.Limits.PerHour = 20
	h.cfg.Watch.Limits.PerDay = 100
	h.cfg.Pools = map[string]store.PoolConfig{
		"daily": {
			Strategy: store.PoolStrategyFailover,
			Models:   []string{"p1/flaky", "p2/good"},
		},
	}
	h.cfg.Model = "@daily"
	h.watcher.results = []watch.Result{{
		Me:      "me",
		Outcome: &watch.PollOutcome{},
		Repos: []watch.RepoPulls{
			{Repo: "o/r1", Owner: "o", RepoName: "r1", Pulls: []gh.Pull{openPull(1, "me", "h1")}},
			{Repo: "o/r2", Owner: "o", RepoName: "r2", Pulls: []gh.Pull{openPull(2, "me", "h2")}},
		},
	}}
	h.start()
	defer h.stop()

	// Pre-trip p1/flaky before PRs arrive so cooldown expires right after poll.
	for range 3 {
		h.engine.RecordEndpointFailure("p1/flaky", &llm.HTTPError{StatusCode: http.StatusServiceUnavailable})
	}
	h.barrier()
	h.advance(5*time.Minute + time.Second)
	h.releasePoll()
	h.advance(2 * time.Millisecond)

	// Both PRs dispatch concurrently: first claims p1/flaky probe, second routes to p2/good.
	att1 := h.awaitStarted()
	att2 := h.awaitStarted()

	keyFlaky := h.engine.breakerKey("p1/flaky")
	keyGood := h.engine.breakerKey("p2/good")
	if !h.engine.healthyKeyForAttempt(keyFlaky, att1.ID) {
		t.Fatal("probe owner att1 should see p1/flaky as available")
	}
	if h.engine.healthyKeyForAttempt(keyFlaky, att2.ID) {
		t.Fatal("non-owner att2 must not concurrently probe p1/flaky")
	}
	if !h.engine.healthyKeyForAttempt(keyGood, att2.ID) {
		t.Fatal("healthy backup p2/good must remain available for att2")
	}
	h.finishAndWait(att1.ID, ExecResult{Model: "p1/flaky", Draft: draftFor(att1.PR.Owner, att1.PR.Repo, att1.PR.Number, att1.Head)})
	h.finishAndWait(att2.ID, ExecResult{Model: "p2/good", Draft: draftFor(att2.PR.Owner, att2.PR.Repo, att2.PR.Number, att2.Head)})
}

func TestHalfOpenProbeReleasedOnCancelAllowsNextPR(t *testing.T) {
	h := newHarness(t)
	h.cfg.Concurrency = 2
	h.cfg.Watch.Debounce = "1ms"
	h.cfg.Watch.Limits.PerHour = 20
	h.cfg.Watch.Limits.PerDay = 100
	h.cfg.Model = "p1/flaky"
	h.watcher.results = []watch.Result{{
		Me:      "me",
		Outcome: &watch.PollOutcome{},
		Repos: []watch.RepoPulls{
			{Repo: "o/r1", Owner: "o", RepoName: "r1", Pulls: []gh.Pull{openPull(1, "me", "h1")}},
			{Repo: "o/r2", Owner: "o", RepoName: "r2", Pulls: []gh.Pull{openPull(2, "me", "h2")}},
		},
	}}
	h.start()
	defer h.stop()
	for range 3 {
		h.engine.RecordEndpointFailure("p1/flaky", &llm.HTTPError{StatusCode: http.StatusServiceUnavailable})
	}
	h.barrier()
	h.advance(5*time.Minute + time.Second)
	h.releasePoll()
	h.advance(2 * time.Millisecond)

	probe := h.awaitStarted()
	h.expectNoStart()
	if err := h.engine.Cancel(h.ctx, probe.PR); err != nil {
		t.Fatal(err)
	}
	h.exec.waitCanceled(t, probe.ID)
	h.finishAndWait(probe.ID, ExecResult{Model: "p1/flaky", Err: context.Canceled})

	// Releasing the canceled probe must immediately dispatch the waiting PR as next probe.
	next := h.awaitStarted()
	if next.PR == probe.PR {
		t.Fatalf("expected waiting PR to probe after cancel, got same PR %s", next.PR)
	}
	h.finishAndWait(next.ID, ExecResult{Model: "p1/flaky", Draft: draftFor(next.PR.Owner, next.PR.Repo, next.PR.Number, next.Head)})
}

func TestHalfOpenProbeExemptsManualRequest(t *testing.T) {
	h := newHarness(t)
	h.cfg.Concurrency = 2
	h.cfg.Watch.Debounce = "1ms"
	h.cfg.Watch.Limits.PerHour = 20
	h.cfg.Watch.Limits.PerDay = 100
	h.cfg.Model = "p1/flaky"
	h.watcher.results = []watch.Result{{
		Me:      "me",
		Outcome: &watch.PollOutcome{},
		Repos: []watch.RepoPulls{
			{Repo: "o/r1", Owner: "o", RepoName: "r1", Pulls: []gh.Pull{openPull(1, "me", "h1")}},
			{Repo: "o/r2", Owner: "o", RepoName: "r2", Pulls: []gh.Pull{openPull(2, "me", "h2")}},
		},
	}}
	h.start()
	defer h.stop()
	for range 3 {
		h.engine.RecordEndpointFailure("p1/flaky", &llm.HTTPError{StatusCode: http.StatusServiceUnavailable})
	}
	h.barrier()
	h.advance(5*time.Minute + time.Second)
	h.releasePoll()
	h.advance(2 * time.Millisecond)

	// Watch starts only one probe while the second watched PR waits.
	probe := h.awaitStarted()
	h.expectNoStart()

	// An explicit manual request bypasses the background half-open probe hold,
	// matching TestBreakerBlocksWatchNotManual.
	other := state.NewPRKey("o", "r2", 2)
	if probe.PR == other {
		other = state.NewPRKey("o", "r1", 1)
	}
	if _, err := h.engine.Request(h.ctx, other, state.ReviewParams{}, "api"); err != nil {
		t.Fatal(err)
	}
	manual := h.awaitStarted()
	if manual.PR != other || manual.Trigger != policy.TriggerManual {
		t.Fatalf("expected manual request for %s to start immediately, got %+v", other, manual)
	}
	h.finishAndWait(probe.ID, ExecResult{Model: "p1/flaky", Draft: draftFor(probe.PR.Owner, probe.PR.Repo, probe.PR.Number, probe.Head)})
	h.finishAndWait(manual.ID, ExecResult{Model: "p1/flaky", Draft: draftFor(manual.PR.Owner, manual.PR.Repo, manual.PR.Number, manual.Head)})
}
