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

func TestEngineAutoPostKeepsIncompleteDirectionsLocal(t *testing.T) {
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

	// Exercise legacy drafts as well as current summaries, then check that only
	// the complete draft reaches the publisher.
	a1 := h.awaitStarted()
	d1 := draftFor("o", "r", 1, "h1")
	d1.IncompleteDirections = []string{"2. concurrency"}
	v1 := h.finishAndWait(a1.ID, ExecResult{Model: "m", Draft: d1})

	a2 := h.awaitStarted()
	d2 := draftFor("o", "r", 2, "h2")
	d2.Excluded = []store.DraftExcluded{{Path: "pkg/a.go", Reason: diff.ExclusionAgentFailed}}
	v2 := h.finishAndWait(a2.ID, ExecResult{Model: "m", Draft: d2})

	a3 := h.awaitStarted()
	d3 := draftFor("o", "r", 3, "h3")
	d3.Coverage = &store.CoverageSummary{Status: store.CoveragePartial, FailedDirections: 1}
	v3 := h.finishAndWait(a3.ID, ExecResult{Model: "m", Draft: d3})
	for _, v := range []AttemptView{v1, v2, v3} {
		saved, err := h.book.LoadDraft(v.DraftID)
		if err != nil || !saved.BlocksAutoPost() {
			t.Fatalf("missing incomplete local draft %q: %v", v.DraftID, err)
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

func TestPublisherAndClaimedDraftBlockPartialAutoPost(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.AutoPost = true
	draft := draftFor("o", "r", 1, "h1")
	draft.Coverage = &store.CoverageSummary{Status: store.CoveragePartial, FailedFiles: 1}
	if err := h.book.SaveDraft(draft); err != nil {
		t.Fatal(err)
	}
	pub := RunnerPublisher{Book: h.book, LoadForPost: func() (store.Config, error) { return h.cfg, nil }}
	if res := pub.AutoPost(t.Context(), draft.ID, nil); res.Status != "skipped" || len(res.Warnings) == 0 {
		t.Fatalf("partial auto-post = %+v", res)
	}
	deps := runner.Deps{Ledger: h.book, SkipDraft: true}
	if _, err := runner.Post(t.Context(), deps, draft.ID, nil, nil); err != runner.ErrAutoPostSkipped {
		t.Fatalf("claimed draft was not blocked: %v", err)
	}
	// Explicit manual posting still reaches the confirmation checks.
	deps.SkipDraft = false
	if _, err := runner.Post(t.Context(), deps, draft.ID, nil, nil); err == nil || !strings.Contains(err.Error(), "confirm callback") {
		t.Fatalf("manual post did not reach confirmation: %v", err)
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
	cpDir := t.TempDir()
	cpStore := review.NewCheckpointStore(cpDir)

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

	disableFilter := false
	cfg := store.DefaultConfig()
	cfg.Concurrency = 1
	cfg.ConservativeFilter = &disableFilter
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

	// Keep a copy for a separate fresh request after the normal retry completes.
	files, err := filepath.Glob(filepath.Join(cpDir, "*.json"))
	if err != nil || len(files) != 1 {
		t.Fatalf("checkpoint files = %v, err=%v", files, err)
	}
	saved, err := cpStore.Load(strings.TrimSuffix(filepath.Base(files[0]), ".json"))
	if err != nil || saved == nil || len(saved.CompletedReviewers) != 1 {
		t.Fatalf("missing partial checkpoint: %v", err)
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

	// Retry 1 can also be the first actual review after a failed preflight.
	// In that case the policy still requests a fresh run of all four stages.
	freshExec := realExec
	freshExec.Checkpoints = review.NewCheckpointStore(t.TempDir())
	if err := freshExec.Checkpoints.Save(saved); err != nil {
		t.Fatal(err)
	}
	fresh := freshExec.Run(ctx, cfg, Attempt{
		PR: key, Head: headSHA, Trigger: policy.TriggerManual, Retry: 1,
		Params: state.ReviewParams{Fresh: true},
	}, func(Progress) {})
	if fresh.Err != nil || fresh.Draft == nil || fresh.Draft.Coverage == nil {
		t.Fatalf("missing fresh review after preflight: %v", fresh.Err)
	}
	if fresh.Usage == nil || fresh.Usage.UncachedInput+fresh.Usage.Output != 185+90 ||
		fresh.Draft.Coverage.ReusedDirections != 0 || fresh.Draft.Coverage.CompletedDirections != 2 {
		t.Fatalf("first review after preflight reused old work: usage=%+v coverage=%+v", fresh.Usage, fresh.Draft.Coverage)
	}
}
