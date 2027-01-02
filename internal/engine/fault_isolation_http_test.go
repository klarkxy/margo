package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/secret"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

func setupEngineMultiPRRepo(t *testing.T, owner, repo string, prNums ...int) (baseSHA, headSHA string) {
	t.Helper()
	root := t.TempDir()
	remote := filepath.Join(root, "remote.git")
	seed := filepath.Join(root, "seed")
	if err := os.MkdirAll(remote, 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, remote, "init", "--bare")
	if err := os.MkdirAll(seed, 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, seed, "init")
	runTestGit(t, seed, "config", "user.email", "test@example.com")
	runTestGit(t, seed, "config", "user.name", "test")
	if err := os.MkdirAll(filepath.Join(seed, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seed, "pkg", "base.go"), []byte("package pkg\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, seed, "add", ".")
	runTestGit(t, seed, "commit", "-m", "base")
	baseSHA = runTestGit(t, seed, "rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(seed, "pkg", "change.go"), []byte("package pkg\nfunc Hello() int { return 1 }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, seed, "add", ".")
	runTestGit(t, seed, "commit", "-m", "head")
	headSHA = runTestGit(t, seed, "rev-parse", "HEAD")
	runTestGit(t, seed, "remote", "add", "origin", remote)
	runTestGit(t, seed, "push", "origin", baseSHA+":refs/heads/main")
	for _, n := range prNums {
		runTestGit(t, seed, "push", "origin", fmt.Sprintf("%s:refs/pull/%d/head", headSHA, n))
	}

	cached, err := runner.CachedRepoDir(owner, repo)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(cached), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", "clone", remote, cached)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git clone cache for %s/%s: %s", owner, repo, out)
	}
	return baseSHA, headSHA
}

type mockLLMBehavior struct {
	block       chan struct{} // when non-nil, hold connection open until closed or request canceled
	hangHeaders bool          // write 200 SSE headers + flush before blocking
	blocked     chan bool     // whether headers were flushed at the barrier
	statusCode  int           // non-zero HTTP error status
	retryAfter  string
	emptySSE    bool
	truncated   bool
}

type mockLLMServer struct {
	srv      *httptest.Server
	mu       sync.Mutex
	behavior map[string]mockLLMBehavior
	arrived  map[string]chan string
	requests map[string]int
}

func newMockLLMServer(t *testing.T) *mockLLMServer {
	t.Helper()
	m := &mockLLMServer{
		behavior: map[string]mockLLMBehavior{},
		arrived:  map[string]chan string{},
		requests: map[string]int{},
	}
	m.srv = httptest.NewServer(http.HandlerFunc(m.handle))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *mockLLMServer) URL() string { return m.srv.URL + "/v1" }

func (m *mockLLMServer) SetBehavior(model string, b mockLLMBehavior) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.behavior[model] = b
}

func (m *mockLLMServer) Arrivals(model string) <-chan string {
	m.mu.Lock()
	defer m.mu.Unlock()
	ch := m.arrived[model]
	if ch == nil {
		ch = make(chan string, 128)
		m.arrived[model] = ch
	}
	return ch
}

func (m *mockLLMServer) RequestCount(model string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.requests[model]
}

func (m *mockLLMServer) handle(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		http.NotFound(w, r)
		return
	}
	raw, _ := io.ReadAll(r.Body)
	var payload struct {
		Model string `json:"model"`
	}
	_ = json.Unmarshal(raw, &payload)
	model := payload.Model
	body := string(raw)
	stage := "survey"
	switch {
	case strings.Contains(body, "plan the review"):
		stage = "planner"
	case strings.Contains(body, "review direction") || strings.Contains(body, "# Your task: review the change"):
		stage = "reviewer"
	}

	m.mu.Lock()
	m.requests[model]++
	b := m.behavior[model]
	ch := m.arrived[model]
	if ch == nil {
		ch = make(chan string, 128)
		m.arrived[model] = ch
	}
	m.mu.Unlock()

	select {
	case ch <- stage:
	default:
	}

	if b.block != nil {
		flushed := false
		if b.hangHeaders {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			flushed = http.NewResponseController(w).Flush() == nil
		}
		if b.blocked != nil {
			select {
			case b.blocked <- flushed:
			case <-r.Context().Done():
				return
			}
		}
		select {
		case <-b.block:
		case <-r.Context().Done():
			return
		}
	}
	if b.statusCode != 0 {
		if b.retryAfter != "" {
			w.Header().Set("Retry-After", b.retryAfter)
		}
		http.Error(w, fmt.Sprintf(`{"error":{"message":"synthetic %d"}}`, b.statusCode), b.statusCode)
		return
	}
	if b.emptySSE {
		w.Header().Set("Content-Type", "text/event-stream")
		// EOF without events or [DONE] is a failed stream, even before the first delta.
		w.WriteHeader(http.StatusOK)
		return
	}
	if b.truncated {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"choices":[{"delta":{"content":"partial"}}]}`+"\n\n")
		return
	}

	writeSSE := func(content string, inTok, outTok int) {
		w.Header().Set("Content-Type", "text/event-stream")
		cJSON, _ := json.Marshal(content)
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%s},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":%d,\"completion_tokens\":%d}}\n\ndata: [DONE]\n\n", cJSON, inTok, outTok)
	}
	switch stage {
	case "survey":
		writeSSE("survey overview", 40, 10)
	case "planner":
		writeSSE(`{"directions":[{"name":"flow","focus":"check flow","questions":["is flow safe?"]}]}`, 40, 10)
	default:
		writeSSE(`{"findings":[]}`, 50, 10)
	}
}

func assertHTTPFault(t *testing.T, mode string, a AttemptView, requests int) {
	t.Helper()
	if a.Model != "p1/model-a" || a.DraftID != "" || a.Retry != 0 {
		t.Fatalf("unexpected A result for %s: %+v", mode, a)
	}
	switch mode {
	case "hang_before_headers", "hang_after_headers":
		if a.Outcome != state.OutcomeStopped || requests != 1 {
			t.Fatalf("canceling the blocked request should stop A, got %s after %d requests", a.Outcome, requests)
		}
	case "empty_sse", "truncated_sse":
		if a.Outcome != state.OutcomeFailed || a.ErrorClass != policy.ErrClassProviderStreamBreaker || requests != 3 {
			t.Fatalf("expected stream breaker after three dropped streams, got %+v after %d requests", a, requests)
		}
	default:
		if a.Outcome != state.OutcomeFailed || a.ErrorClass != policy.ErrClassProviderTransient || !strings.Contains(a.Error, strings.TrimPrefix(mode, "http_")) {
			t.Fatalf("expected %s transient failure, got %+v", mode, a)
		}
	}
}

// C01 exercises ordinary watch admission, live model binding and real HTTP
// recovery. A holds eight PR slots until B finishes, then returns 503s.
func TestLocalHTTPWorkerIsolationHealthyBCompletesWhileAHangs(t *testing.T) {
	t.Run("C01_shared", func(t *testing.T) { testHTTPRecovery(t, false) })
	t.Run("C01_split", func(t *testing.T) { testHTTPRecovery(t, true) })
}

func testHTTPRecovery(t *testing.T, split bool) {
	store.IsolateUserDirsForTest(t)
	t.Cleanup(store.SetConfigDirForTest(t.TempDir()))
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	secret.UseMemoryForTest(t)

	// Separate clones keep repository locks independent while sharing immutable test refs.
	baseSHA, headSHA := setupEngineMultiPRRepo(t, "o", "a1", 1)
	seed, err := runner.CachedRepoDir("o", "a1")
	if err != nil {
		t.Fatal(err)
	}
	remote := runTestGit(t, seed, "remote", "get-url", "origin")
	var keys []state.PRKey
	var repos []watch.RepoPulls
	mux := http.NewServeMux()
	for i := 1; i <= 10; i++ {
		repo := fmt.Sprintf("a%d", i)
		if i == 10 {
			repo = "b"
		}
		if i > 1 {
			dir, err := runner.CachedRepoDir("o", repo)
			if err != nil {
				t.Fatal(err)
			}
			runTestGit(t, seed, "clone", remote, dir)
		}
		key := state.NewPRKey("o", repo, 1)
		keys = append(keys, key)
		repos = append(repos, watch.RepoPulls{Repo: key.FullName(), Owner: key.Owner, RepoName: key.Repo, Pulls: []gh.Pull{openPull(1, "me", headSHA)}})
		mux.HandleFunc("/repos/"+key.FullName()+"/pulls/1", func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number": 1, "state": "open", "title": repo, "author_association": "OWNER",
				"html_url": "https://github.com/" + key.FullName() + "/pull/1", "user": map[string]any{"login": "me"},
				"base": map[string]any{"sha": baseSHA}, "head": map[string]any{"sha": headSHA},
			})
		})
	}
	cpStore := review.NewCheckpointStore(t.TempDir())
	ghSrv := httptest.NewServer(mux)
	t.Cleanup(ghSrv.Close)

	llmSrv := newMockLLMServer(t)
	srvB := llmSrv
	if split {
		srvB = newMockLLMServer(t)
	}
	blockA, probe := make(chan struct{}), make(chan struct{})
	releaseA := sync.OnceFunc(func() { close(blockA) })
	releaseProbe := sync.OnceFunc(func() { close(probe) })
	llmSrv.SetBehavior("model-a", mockLLMBehavior{block: blockA, statusCode: http.StatusServiceUnavailable, retryAfter: "120"})

	if err := secret.Set("p1", "sk-test-a"); err != nil {
		t.Fatal(err)
	}
	if err := secret.Set("p2", "sk-test-b"); err != nil {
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

	disableFilter := false
	noChecks := false
	cfg := store.DefaultConfig()
	cfg.Concurrency = 10
	cfg.WorkerConcurrency = 40
	cfg.Watch.Limits.PerHour = 100
	cfg.Watch.Limits.PerDay = 200
	cfg.Watch.Interval = "30m"
	watcher.results = []watch.Result{
		{Me: "me", Repos: repos[:9]},
		{Me: "me", Repos: repos},
	}
	cfg.ConservativeFilter = &disableFilter
	cfg.Model = "p1/model-a"
	cfg.Plan = "survey"
	cfg.Watch.WaitForChecks = &noChecks
	cfg.Watch.Debounce = "1ms"
	cfg.Providers = []store.ProviderConfig{
		{Name: "p1", Protocol: store.ProtocolOpenAIChat, BaseURL: llmSrv.URL()},
		{Name: "p2", Protocol: store.ProtocolOpenAIChat, BaseURL: srvB.URL()},
	}
	cfg.Models = map[string]store.ModelSettings{
		"p1/model-a": {MaxPRConcurrency: 8, MaxConcurrency: 32},
		"p2/model-b": {MaxPRConcurrency: 8, MaxConcurrency: 32},
	}
	cfg.Routes = []store.RouteConfig{
		{Name: "b", Repos: []string{"o/b"}, Action: store.RouteActionReview, Model: "p2/model-b"},
		{Name: "a", Action: store.RouteActionReview},
	}

	ghClient := &gh.Client{BaseURL: ghSrv.URL, Token: "gh-token", HTTP: ghSrv.Client()}
	eng, err := New(Options{
		LoadConfig: func() (store.Config, error) { return cfg, nil },
		Store:      st,
		Book:       book,
		Watcher:    watcher,
		Executor: &RunnerExecutor{
			GitHub:      ghClient,
			Book:        book,
			Checkpoints: cpStore,
			Logf:        t.Logf,
		},
		Publisher: pub,
		Clock:     clock,
		Logf:      t.Logf,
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
	t.Cleanup(func() {
		releaseA()
		releaseProbe()
		cancel()
		<-done
	})
	h := &harness{t: t, engine: eng, watcher: watcher, clock: clock}
	poll := func() {
		t.Helper()
		watcher.release <- struct{}{}
		select {
		case <-watcher.recorded:
		case <-done:
			t.Fatal("engine exited before processing the poll")
		case <-time.After(30 * time.Second):
			t.Fatal("timed out waiting for watch discovery")
		}
		h.barrier()
		h.advance(2 * time.Millisecond)
	}
	poll()
	awaitRequest := func(s *mockLLMServer, model string) {
		t.Helper()
		select {
		case <-s.Arrivals(model):
		case <-time.After(30 * time.Second):
			t.Fatalf("waiting for %s request after %d arrivals: %+v", model, s.RequestCount(model), eng.Attempts("", 12))
		}
	}
	for range 8 {
		awaitRequest(llmSrv, "model-a")
	}
	checkBlocked := func() {
		t.Helper()
		snap := eng.Snapshot()
		if snap.Running != 8 || !eng.IsEndpointHealthy("p1/model-a") || llmSrv.RequestCount("model-a") != 8 {
			t.Fatalf("expected eight blocked A requests, running=%d requests=%d", snap.Running, llmSrv.RequestCount("model-a"))
		}
		for _, key := range keys[:8] {
			v := viewByKey(snap, key)
			if v == nil || v.Last != nil || v.Running == nil || v.Dispatch == nil || v.Dispatch.ActiveModel != "p1/model-a" {
				t.Fatalf("expected %s blocked on model-a: %+v", key, v)
			}
		}
		if v := viewByKey(snap, keys[8]); v == nil || v.Running != nil || v.Last != nil || v.Dispatch == nil || v.Dispatch.WaitReason != WaitReasonModelPRCapacity {
			t.Fatalf("ninth A should wait for PR capacity: %+v", v)
		}
	}
	checkBlocked()
	eng.events <- func() { eng.startPoll(ctx) }
	poll()
	awaitRequest(srvB, "model-b")
	b := waitForCheckpointAttempt(t, eng, keys[9], "")
	if b.Outcome != state.OutcomeSucceeded || b.Model != "p2/model-b" || b.DraftID == "" {
		t.Fatalf("B did not finish before release: %+v", b)
	}
	checkBlocked()
	releaseA()
	var failed [9]string
	for i, key := range keys[:8] {
		a := waitForCheckpointAttempt(t, eng, key, "")
		if a.Outcome != state.OutcomeFailed || a.ErrorClass != policy.ErrClassProviderTransient || !strings.Contains(a.Error, "503") || a.DraftID != "" {
			t.Fatalf("expected 503 for %s: %+v", key, a)
		}
		failed[i] = a.ID
	}
	breaker := eng.breakerKey("p1/model-a")
	until := eng.breakers.OpenUntil(breaker, clock.Now())
	if !until.After(clock.Now()) || !eng.IsEndpointHealthy("p2/model-b") {
		t.Fatalf("expected A-only cooldown, until=%v", until)
	}
	llmSrv.SetBehavior("model-a", mockLLMBehavior{block: probe})
	h.advance(until.Sub(clock.Now()) - time.Millisecond)
	if eng.Snapshot().Running != 0 || llmSrv.RequestCount("model-a") != 8 {
		t.Fatalf("early recovery: %+v", eng.Attempts("", 12))
	}
	h.advance(time.Millisecond)
	awaitRequest(llmSrv, "model-a")
	h.barrier()
	if eng.Snapshot().Running != 1 || llmSrv.RequestCount("model-a") != 9 || eng.breakers.IsAvailableFor(breaker, "other", clock.Now()) {
		t.Fatalf("expected a single recovery probe: %+v", eng.Attempts("", 12))
	}
	releaseProbe()
	for i, key := range keys[:9] {
		a := waitForCheckpointAttempt(t, eng, key, failed[i])
		if a.Outcome != state.OutcomeSucceeded || a.Model != "p1/model-a" || a.DraftID == "" || !book.HasOpenDraft(key) {
			t.Fatalf("failed to recover %s: %+v", key, a)
		}
	}
	h.barrier()
	in, reserved, _, caps := eng.pool.EndpointCapacities([]string{"p1/model-a", "p2/model-b"})
	if in != 0 || reserved != 0 || eng.Snapshot().Running != 0 || !eng.IsEndpointHealthy("p1/model-a") {
		t.Fatalf("incomplete recovery: in=%d reserved=%d capacities=%+v", in, reserved, caps)
	}
	for _, c := range caps {
		if c.PRInUse != 0 || c.WorkerInUse != 0 || c.WorkerReserved != 0 {
			t.Fatalf("leaked capacity: %+v", c)
		}
	}
	// Only complete reviews incurred usage. Each 1-file PR runs the single-pass
	// fast path and receives one metered SSE response.
	const tokensPerReview = 50 + 10
	if got := eng.StatusSummary(clock.Now()).DayTokens; got != int64(len(keys)*tokensPerReview) {
		t.Fatalf("daily tokens = %d, want %d", got, len(keys)*tokensPerReview)
	}
	drafts, err := book.ListDraftSummaries(100, 0, "")
	if err != nil || len(drafts) != len(keys) || !book.HasOpenDraft(keys[9]) {
		t.Fatalf("expected one persisted draft per PR, got %d, err=%v", len(drafts), err)
	}
}
