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

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/secret"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

func TestEngineAutoPostSkipsIncompleteDraftsAndLeavesOpen(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.AutoPost = true
	h.cfg.Watch.Debounce = "1ms"
	noChecks := false
	h.cfg.Watch.WaitForChecks = &noChecks
	h.watcher.results = []watch.Result{
		{
			Me:      "me",
			Outcome: &watch.PollOutcome{},
			Repos: []watch.RepoPulls{
				{
					Repo: "o/r", Owner: "o", RepoName: "r",
					Pulls: []gh.Pull{
						openPull(1, "me", "h1"),
						openPull(2, "me", "h2"),
						openPull(3, "me", "h3"),
						openPull(4, "me", "h4"),
					},
				},
			},
		},
	}
	h.cfg.Concurrency = 1
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)

	// PR #1: IncompleteDirections -> auto-post MUST be skipped.
	a1 := h.awaitStarted()
	d1 := draftFor("o", "r", 1, "h1")
	d1.IncompleteDirections = []string{"2. concurrency"}
	v1 := h.finishAndWait(a1.ID, ExecResult{Model: "m", Draft: d1})
	if v1.Publish == nil || v1.Publish.Status != "skipped" || len(v1.Publish.Warnings) == 0 {
		t.Fatalf("PR #1 incomplete direction publish = %+v, want skipped with warning", v1.Publish)
	}

	// PR #2: ExclusionAgentFailed -> auto-post MUST be skipped.
	a2 := h.awaitStarted()
	d2 := draftFor("o", "r", 2, "h2")
	d2.Excluded = []store.DraftExcluded{{Path: "pkg/a.go", Reason: diff.ExclusionAgentFailed}}
	v2 := h.finishAndWait(a2.ID, ExecResult{Model: "m", Draft: d2})
	if v2.Publish == nil || v2.Publish.Status != "skipped" || len(v2.Publish.Warnings) == 0 {
		t.Fatalf("PR #2 agent-failed exclusion publish = %+v, want skipped with warning", v2.Publish)
	}

	// PR #3: ExclusionTimedOut -> auto-post MUST be skipped.
	a3 := h.awaitStarted()
	d3 := draftFor("o", "r", 3, "h3")
	d3.Excluded = []store.DraftExcluded{{Path: "pkg/b.go", Reason: diff.ExclusionTimedOut}}
	v3 := h.finishAndWait(a3.ID, ExecResult{Model: "m", Draft: d3})
	if v3.Publish == nil || v3.Publish.Status != "skipped" || len(v3.Publish.Warnings) == 0 {
		t.Fatalf("PR #3 timed-out exclusion publish = %+v, want skipped with warning", v3.Publish)
	}

	// Confirm zero publisher calls were emitted for PRs #1..#3 and all 3 drafts remain open.
	select {
	case unexpected := <-h.publisher.posts:
		t.Fatalf("incomplete draft %s was sent to publisher", unexpected)
	default:
	}
	for _, vid := range []string{v1.DraftID, v2.DraftID, v3.DraftID} {
		saved, err := h.book.LoadDraft(vid)
		if err != nil || saved.Status != store.DraftOpen {
			t.Fatalf("draft %s status = %q err=%v, want open", vid, saved.Status, err)
		}
		// Defense-in-depth check on RunnerPublisher.AutoPost directly.
		rpub := RunnerPublisher{
			Book:        h.book,
			LoadForPost: func() (store.Config, error) { return h.cfg, nil },
		}
		direct := rpub.AutoPost(context.Background(), vid, nil)
		if direct.Status != "skipped" || len(direct.Warnings) == 0 {
			t.Fatalf("RunnerPublisher.AutoPost(%s) = %+v, want skipped with warning", vid, direct)
		}
	}

	// PR #4: Complete draft -> auto-post proceeds normally.
	a4 := h.awaitStarted()
	d4 := draftFor("o", "r", 4, "h4")
	v4 := h.finishAndWait(a4.ID, ExecResult{Model: "m", Draft: d4})
	select {
	case postedID := <-h.publisher.posts:
		if postedID != v4.DraftID {
			t.Fatalf("auto-posted draft = %q, want %q", postedID, v4.DraftID)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("complete draft was not sent to publisher")
	}
}

func runTestGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %s", args, out)
	}
	return strings.TrimSpace(string(out))
}

func setupEngineCheckpointRepo(t *testing.T) (localDir, baseSHA, headSHA string) {
	t.Helper()
	root := t.TempDir()
	remote := filepath.Join(root, "remote.git")
	seed := filepath.Join(root, "seed")
	local := filepath.Join(root, "local")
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

	for i := 1; i <= 5; i++ {
		var sb strings.Builder
		sb.WriteString("package pkg\n")
		for line := 2; line <= 20; line++ {
			fmt.Fprintf(&sb, "var Item%d_%d = %d\n", i, line, line)
		}
		if err := os.WriteFile(filepath.Join(seed, "pkg", fmt.Sprintf("f%d.go", i)), []byte(sb.String()), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	runTestGit(t, seed, "add", ".")
	runTestGit(t, seed, "commit", "-m", "head")
	headSHA = runTestGit(t, seed, "rev-parse", "HEAD")
	runTestGit(t, seed, "remote", "add", "origin", remote)
	runTestGit(t, seed, "push", "origin", baseSHA+":refs/heads/main")
	runTestGit(t, seed, "push", "origin", headSHA+":refs/pull/9/head")

	if err := os.MkdirAll(local, 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, local, "init")
	runTestGit(t, local, "remote", "add", "origin", "https://github.com/o/r")
	runTestGit(t, local, "config", "url."+filepath.ToSlash(remote)+".insteadOf", "https://github.com/o/r")
	cached, err := runner.CachedRepoDir("o", "r")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(cached), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", "clone", remote, cached)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git clone cache: %s", out)
	}
	return local, baseSHA, headSHA
}

func TestEngineRunnerExecutorResumesCheckpointAcrossRetryWithDeltaUsage(t *testing.T) {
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
				"title":              "checkpoint retry pr",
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

	var mu sync.Mutex
	failD2 := true
	stageCalls := map[string]int{}
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			http.NotFound(w, r)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		stage := "survey"
		switch {
		case strings.Contains(body, "plan the review"):
			stage = "planner"
		case strings.Contains(body, "review direction 1"):
			stage = "d1"
		case strings.Contains(body, "review direction 2"):
			stage = "d2"
		}
		mu.Lock()
		shouldFailD2 := failD2
		if stage != "d2" || !shouldFailD2 {
			stageCalls[stage]++
		}
		mu.Unlock()

		writeSSE := func(content string, inTok, outTok int) {
			w.Header().Set("Content-Type", "text/event-stream")
			cJSON, _ := json.Marshal(content)
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%s},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":%d,\"completion_tokens\":%d}}\n\ndata: [DONE]\n\n", cJSON, inTok, outTok)
		}
		switch stage {
		case "survey":
			writeSSE("survey overview", 50, 10)
		case "planner":
			writeSSE(`{"directions":[{"name":"flow","focus":"f1","questions":["q1?"]},{"name":"edge","focus":"f2","questions":["q2?"]}]}`, 40, 10)
		case "d1":
			writeSSE(`{"findings":[{"kind":"bug","severity":"error","path":"pkg/f1.go","start_line":2,"end_line":2,"title":"d1 bug","scenario":"bad","evidence":[]}]}`, 60, 15)
		case "d2":
			if shouldFailD2 {
				http.Error(w, `{"error":{"message":"transient 503"}}`, http.StatusServiceUnavailable)
				return
			}
			writeSSE(`{"findings":[{"kind":"security","severity":"warning","path":"pkg/f2.go","start_line":3,"end_line":3,"title":"d2 sec","scenario":"bad2","evidence":[]}]}`, 70, 20)
		}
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
	cfg.Plan = "survey"
	cfg.Providers = []store.ProviderConfig{
		{Name: "up", Protocol: store.ProtocolOpenAIChat, BaseURL: llmSrv.URL + "/v1"},
	}
	cfg.Repos = []store.RepoConfig{{Name: "o/r"}}

	ghClient := &gh.Client{
		BaseURL: ghSrv.URL,
		Token:   "gh-token",
		HTTP:    ghSrv.Client(),
	}
	realExec := RunnerExecutor{
		GitHub:      ghClient,
		Book:        book,
		Checkpoints: cpStore,
	}
	eng, err := New(Options{
		LoadConfig: func() (store.Config, error) { return cfg, nil },
		Store:      st,
		Book:       book,
		Watcher:    watcher,
		Executor:   realExec,
		Publisher:  pub,
		Clock:      clock,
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
	att0ID, err := eng.Request(ctx, key, state.ReviewParams{Fresh: true}, "cli")
	if err != nil {
		t.Fatal(err)
	}

	// Wait for Attempt 0 to fail transiently on d2 (agent.callWithRetries sleeps 2s+4s+8s=14s on 503,
	// plus Windows git.exe worktree overhead, so allow a generous 60s ceiling).
	var att0 AttemptView
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		if att0ID == "" {
			if history := eng.Attempts("", 1); len(history) > 0 {
				att0ID = history[0].ID
			}
		}
		v, ok := eng.Attempt(att0ID)
		if ok && v.Outcome != "" {
			att0 = v
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if att0.Outcome != state.OutcomeFailed || att0.ErrorClass != policy.ErrClassProviderTransient {
		t.Fatalf("attempt 0 = %+v, want failed / provider_transient", att0)
	}
	if att0.Usage == nil || (att0.Usage.UncachedInput+att0.Usage.Output) != 185 {
		t.Fatalf("attempt 0 usage = %+v, want 185 tokens (survey 60 + planner 50 + d1 75)", att0.Usage)
	}

	// Flip d2 to succeed and advance clock past Retry 1 backoff (1m); Fresh must NOT wipe checkpoint!
	mu.Lock()
	failD2 = false
	mu.Unlock()
	clock.Advance(policy.Backoff(1) + time.Second)

	var att1 AttemptView
	deadline = time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		snap := eng.Snapshot()
		for _, pv := range snap.PRs {
			if pv.Key == key && pv.Last != nil && pv.Last.ID != att0ID && pv.Last.Outcome != "" {
				att1 = *pv.Last
				break
			}
		}
		if att1.ID != "" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if att1.Outcome != state.OutcomeSucceeded || att1.Retry != 1 || att1.DraftID == "" {
		t.Fatalf("attempt 1 = %+v, want succeeded retry=1 with draft", att1)
	}
	// Attempt 1 must report ONLY delta tokens for d2 (70 + 20 = 90), never double-counting Attempt 0's 185 tokens!
	if att1.Usage == nil || (att1.Usage.UncachedInput+att1.Usage.Output) != 90 {
		t.Fatalf("attempt 1 delta usage = %+v, want 90 tokens (d2 only)", att1.Usage)
	}
	mu.Lock()
	if stageCalls["survey"] != 1 || stageCalls["planner"] != 1 || stageCalls["d1"] != 1 || stageCalls["d2"] != 1 {
		mu.Unlock()
		t.Fatalf("stageCalls across retry = %+v, want each stage executed cleanly exactly once", stageCalls)
	}
	mu.Unlock()

	savedDraft, err := book.LoadDraft(att1.DraftID)
	if err != nil || len(savedDraft.Findings) != 2 || savedDraft.IsIncomplete() {
		t.Fatalf("saved draft = %+v err=%v, want 2 complete findings", savedDraft, err)
	}
}
