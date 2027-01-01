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
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/secret"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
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
	case strings.Contains(body, "review direction"):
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
		if b.hangHeaders {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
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
		fmt.Fprint(w, "data: [DONE]\n\n")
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

// TestLocalHTTPWorkerIsolationHealthyBCompletesWhileAHangs verifies via real
// local HTTP/SSE mock services and RunnerExecutor that when model-a hangs
// (no error, no breaker trip) at its worker cap while reporting live ActiveModel,
// model-b still dispatches, executes through the real HTTP server, and finishes
// BEFORE model-a's blocking barrier is released.
func TestLocalHTTPWorkerIsolationHealthyBCompletesWhileAHangs(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	t.Cleanup(store.SetConfigDirForTest(t.TempDir()))
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	secret.UseMemoryForTest(t)

	baseSHA, headSHA := setupEngineMultiPRRepo(t, "o", "r", 1, 2)
	cpStore := review.NewCheckpointStore(t.TempDir())

	ghSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/r/pulls/1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number": 1, "state": "open", "title": "PR A1", "body": "",
				"html_url": "https://github.com/o/r/pull/1", "author_association": "OWNER",
				"user": map[string]any{"login": "me"},
				"base": map[string]any{"sha": baseSHA}, "head": map[string]any{"sha": headSHA},
			})
		case "/repos/o/r/pulls/2":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number": 2, "state": "open", "title": "PR B2", "body": "",
				"html_url": "https://github.com/o/r/pull/2", "author_association": "OWNER",
				"user": map[string]any{"login": "me"},
				"base": map[string]any{"sha": baseSHA}, "head": map[string]any{"sha": headSHA},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ghSrv.Close)

	llmSrv := newMockLLMServer(t)
	blockA := make(chan struct{})
	var releaseOnce sync.Once
	releaseA := func() { releaseOnce.Do(func() { close(blockA) }) }
	t.Cleanup(releaseA)
	llmSrv.SetBehavior("model-a", mockLLMBehavior{block: blockA, hangHeaders: true})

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
	cfg.Concurrency = 4
	cfg.WorkerConcurrency = 4
	cfg.ConservativeFilter = &disableFilter
	cfg.Model = "p1/model-a"
	cfg.Plan = "survey"
	cfg.Watch.WaitForChecks = &noChecks
	cfg.Watch.Debounce = "1ms"
	cfg.Providers = []store.ProviderConfig{
		{Name: "p1", Protocol: store.ProtocolOpenAIChat, BaseURL: llmSrv.URL()},
		{Name: "p2", Protocol: store.ProtocolOpenAIChat, BaseURL: llmSrv.URL()},
	}
	cfg.Models = map[string]store.ModelSettings{
		"p1/model-a": {MaxConcurrency: 1},
		"p2/model-b": {MaxConcurrency: 2},
	}
	cfg.Repos = []store.RepoConfig{{Name: "o/r"}}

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
		cancel()
		<-done
	})
	watcher.release <- struct{}{}

	keyA := state.NewPRKey("o", "r", 1)
	keyB := state.NewPRKey("o", "r", 2)

	// Start A and wait until its real HTTP request arrives and is permanently hanging.
	if _, err := eng.Request(ctx, keyA, state.ReviewParams{Model: "p1/model-a"}, "api"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-llmSrv.Arrivals("model-a"):
	case <-time.After(15 * time.Second):
		av := viewByKey(eng.Snapshot(), keyA)
		t.Fatalf("model-a request never arrived at local mock server; A view=%+v dispatch=%+v last=%+v reqs=%d",
			av, av.Dispatch, av.Last, llmSrv.RequestCount("model-a"))
	}

	// Confirm A has NOT tripped any breaker and live ActiveModel is reported.
	if !eng.IsEndpointHealthy("p1/model-a") {
		t.Fatal("model-a breaker should still be closed while hanging")
	}
	if av := viewByKey(eng.Snapshot(), keyA); av == nil || av.Dispatch == nil || av.Dispatch.ActiveModel != "p1/model-a" {
		t.Fatalf("expected live ActiveModel=p1/model-a for hanging PR A, got %+v", av)
	}

	// Submit B while A is STILL hanging.
	if _, err := eng.Request(ctx, keyB, state.ReviewParams{Model: "p2/model-b"}, "api"); err != nil {
		t.Fatal(err)
	}

	// Wait for B to complete its ENTIRE review BEFORE releasing A's barrier!
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		bv := viewByKey(eng.Snapshot(), keyB)
		if bv != nil && bv.Last != nil && bv.Last.Outcome == state.OutcomeSucceeded {
			if bv.Last.Model != "p2/model-b" {
				t.Fatalf("B finished with model %q, want p2/model-b", bv.Last.Model)
			}
			if llmSrv.RequestCount("model-b") == 0 {
				t.Fatal("B did not send a real request to mock LLM server")
			}
			// Confirm A is still running (barrier has NOT been released!).
			if av := viewByKey(eng.Snapshot(), keyA); av == nil || av.Running == nil {
				t.Fatalf("expected A to still be running when B completed, got %+v", av)
			}
			releaseA()
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("B did not complete while A was hanging; snapshot B=%+v", viewByKey(eng.Snapshot(), keyB))
}
