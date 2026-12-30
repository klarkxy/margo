package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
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

type checkpointResumeMode int

const (
	resumeAfterFailure checkpointResumeMode = iota
	resumeAfterHandoff
	resumeDuringFlashReplay
	resumeAfterRetryAfterRestart
)

func TestEngineRunnerExecutorResumesCheckpointAcrossRetryWithDeltaUsage(t *testing.T) {
	testRunnerCheckpointResume(t, resumeAfterFailure)
}

func TestEngineRunnerExecutorResumesCheckpointAfterRestartDuringRetryAfter(t *testing.T) {
	testRunnerCheckpointResume(t, resumeAfterRetryAfterRestart)
}

func TestEngineRunnerExecutorResumesCheckpointAcrossHandoffWithDeltaUsage(t *testing.T) {
	testRunnerCheckpointResume(t, resumeAfterHandoff)
}

func TestEngineRunnerExecutorHandoffDuringFlashReplay(t *testing.T) {
	testRunnerCheckpointResume(t, resumeDuringFlashReplay)
}

func testRunnerCheckpointResume(t *testing.T, mode checkpointResumeMode) {
	t.Helper()
	flash, restart := mode == resumeDuringFlashReplay, mode == resumeAfterRetryAfterRestart
	handoff := mode == resumeAfterHandoff || flash
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	store.IsolateUserDirsForTest(t)
	t.Cleanup(store.SetConfigDirForTest(t.TempDir()))
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	secret.UseMemoryForTest(t)

	_, baseSHA, headSHA := setupEngineCheckpointRepo(t)
	stateDir, checkpointDir := t.TempDir(), t.TempDir()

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
	t.Cleanup(ghSrv.Close)

	var mu sync.Mutex
	failD2 := !handoff
	d2Started, d2Canceled := make(chan struct{}), make(chan struct{})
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
		// Ignore transport retries of the synthetic 503. A handoff counts
		// both the canceled stream and the successor's completed stream.
		if stage != "d2" || !shouldFailD2 {
			stageCalls[stage]++
		}
		call := stageCalls[stage]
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
			if flash {
				// Save a tool turn, bill a reasoning-only failure, and interrupt its
				// compact replay. After restart the next billed failure can retry
				// but cannot use a second compact instruction or repeat the tool.
				if !strings.Contains(body, `"reasoning_effort":"low"`) || !strings.Contains(body, `"max_tokens":`) ||
					strings.Contains(body, "Output limit reached.") != (call == 3) ||
					strings.Contains(body, `"tool_call_id":"read-f2"`) != (call > 1) {
					t.Errorf("unexpected Flash history or request policy on d2 call %d", call)
				}
				w.Header().Set("Content-Type", "text/event-stream")
				switch call {
				case 1:
					fmt.Fprint(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"read-f2","function":{"name":"read_file","arguments":"{\"path\":\"pkg/f2.go\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":10,"completion_tokens":2}}`+"\n\ndata: [DONE]\n\n")
					return
				case 2, 4:
					fmt.Fprint(w, `data: {"choices":[{"delta":{"reasoning_content":"thinking"},"finish_reason":"length"}],"usage":{"prompt_tokens":20,"prompt_cache_hit_tokens":8,"completion_tokens":14,"completion_tokens_details":{"reasoning_tokens":14}}}`+"\n\ndata: [DONE]\n\n")
					return
				}
			}
			if handoff && ((!flash && call == 1) || (flash && call == 3)) {
				// Leave this stream open without sending a result or usage.
				w.Header().Set("Content-Type", "text/event-stream")
				w.(http.Flusher).Flush()
				close(d2Started)
				select {
				case <-r.Context().Done():
					close(d2Canceled)
				case <-t.Context().Done():
				}
				return
			}
			if shouldFailD2 {
				// Use a Retry-After beyond the in-pass retry cap so this test
				// exercises outer engine retry and checkpoint resume directly.
				w.Header().Set("Retry-After", "120")
				http.Error(w, `{"error":{"message":"transient 503"}}`, http.StatusServiceUnavailable)
				return
			}
			writeSSE(`{"findings":[{"kind":"security","severity":"warning","path":"pkg/f2.go","start_line":3,"end_line":3,"title":"d2 sec","scenario":"bad2","evidence":[]}]}`, 70, 20)
		}
	}))
	t.Cleanup(llmSrv.Close)

	if err := secret.Set("up", "sk-test"); err != nil {
		t.Fatal(err)
	}

	disableFilter := false
	cfg := store.DefaultConfig()
	cfg.Concurrency = 1
	cfg.ConservativeFilter = &disableFilter
	cfg.Model = "up/m1"
	if flash {
		cfg.Model, cfg.Effort = "up/deepseek-v4.1-flash", "low"
	}
	cfg.Plan = "survey"
	cfg.Providers = []store.ProviderConfig{
		{Name: "up", Protocol: store.ProtocolOpenAIChat, BaseURL: llmSrv.URL + "/v1"},
	}
	cfg.Repos = []store.RepoConfig{{Name: "o/r"}}

	openEngine := func() (*Engine, *fakeClock) {
		t.Helper()
		st, err := state.Open(stateDir)
		if err != nil {
			t.Fatal(err)
		}
		book, err := state.OpenBook(st, nil)
		if err != nil {
			t.Fatal(err)
		}
		clock := newFakeClock()
		watcher := newFakeWatcher()
		// Both service instances must verify the same owner. An unbound
		// CLI request cannot be recovered from another process's client.
		watcher.results = []watch.Result{{Me: "me"}}
		watcher.release <- struct{}{}
		eng, err := New(Options{
			InitialLogin: "me",
			LoadConfig:   func() (store.Config, error) { return cfg, nil },
			Store:        st,
			Book:         book,
			Watcher:      watcher,
			Executor: RunnerExecutor{
				GitHub:      &gh.Client{BaseURL: ghSrv.URL, User: "me", Token: "gh-token", HTTP: ghSrv.Client()},
				Book:        book,
				Checkpoints: review.NewCheckpointStore(checkpointDir),
			},
			Publisher: newFakePublisher(),
			Clock:     clock,
		})
		if err != nil {
			t.Fatal(err)
		}
		return eng, clock
	}
	start := func(eng *Engine) <-chan struct{} {
		done := make(chan struct{})
		ctx := t.Context()
		go func() {
			defer close(done)
			if err := eng.Run(ctx); err != nil {
				t.Errorf("engine run: %v", err)
			}
		}()
		t.Cleanup(func() {
			select {
			case <-done:
			case <-time.After(20 * time.Second):
				t.Error("engine did not stop after test cancellation")
			}
		})
		return done
	}

	eng, clock := openEngine()
	done := start(eng)
	key := state.NewPRKey("o", "r", 9)
	att0ID, err := eng.Request(t.Context(), key, state.ReviewParams{Fresh: true}, "cli")
	if err != nil {
		t.Fatal(err)
	}

	wantOutcome, wantClass := state.OutcomeFailed, policy.ErrClassProviderTransient
	wantRetry, wantD2 := 1, 1
	var request *state.Request
	if handoff {
		select {
		case <-d2Started:
		case <-time.After(60 * time.Second):
			t.Fatalf("d2 never started: %+v", eng.Attempts("", 2))
		}
		waitForD1Checkpoint(t, checkpointDir)
		select {
		case <-d2Canceled:
			t.Fatal("d2 was canceled before handoff")
		default:
		}
		request = eng.Book().Request(key)
		if request == nil || request.ID == "" || !request.Params.Fresh || request.Account != "me" || request.AwaitingAccount {
			t.Fatalf("missing original fresh request: %+v", request)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		if err := eng.BeginHandoff(ctx); err != nil {
			t.Fatal(err)
		}
		select {
		case <-done:
		case <-ctx.Done():
			t.Fatal("first engine did not finish handoff")
		}
		select {
		case <-d2Canceled:
		case <-ctx.Done():
			t.Fatal("handoff did not cancel the d2 stream")
		}
		wantOutcome, wantClass = state.OutcomeInterrupted, policy.ErrClassHandoff
		wantRetry, wantD2 = 0, 2
	}

	att0 := waitForCheckpointAttempt(t, eng, key, "")
	if att0ID != "" && att0.ID != att0ID {
		t.Fatalf("first attempt = %s, request returned %s", att0.ID, att0ID)
	}
	if att0.Outcome != wantOutcome || att0.ErrorClass != wantClass || att0.Retry != 0 || att0.DraftID != "" ||
		att0.Trigger != policy.TriggerManual || att0.Params == nil || !att0.Params.Fresh {
		t.Fatalf("attempt 0 = %+v, want %s / %s without a draft", att0, wantOutcome, wantClass)
	}
	firstUsage := state.Usage{UncachedInput: 150, Output: 35} // Survey, planner and d1.
	nextUsage := state.Usage{UncachedInput: 70, Output: 20}   // Completed d2 only.
	if flash {
		wantD2 = 5
		firstUsage = state.Usage{UncachedInput: 172, CacheRead: 8, Output: 51, Reasoning: 14}
		nextUsage = state.Usage{UncachedInput: 82, CacheRead: 8, Output: 34, Reasoning: 14}
	}
	if att0.Usage == nil || *att0.Usage != firstUsage {
		t.Fatalf("attempt 0 usage = %+v, want %+v", att0.Usage, firstUsage)
	}

	var saved *review.Checkpoint
	if handoff {
		// Reopen every store. Do not submit a second request or advance a retry timer.
		eng, clock = openEngine()
		if got := eng.Book().Request(key); got == nil || got.ID != request.ID || got.Params != request.Params || got.Via != request.Via ||
			got.Account != request.Account || got.AwaitingAccount {
			t.Fatalf("reopened request = %+v, want %+v", got, request)
		}
		start(eng)
	} else {
		saved = waitForD1Checkpoint(t, checkpointDir)
		nextAt := clock.Now().Add(2 * time.Minute)
		if current := eng.Snapshot().PRs[0].Current; current == nil || !current.NextAt.Equal(nextAt) {
			t.Fatalf("503 Retry-After cooldown not scheduled: %+v", current)
		}
		if restart {
			request = eng.Book().Request(key)
			if request == nil || request.ID == "" {
				t.Fatal("lost pending request")
			}
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			if err := eng.BeginHandoff(ctx); err != nil {
				t.Fatal(err)
			}
			select {
			case <-done:
			case <-ctx.Done():
				t.Fatal("service did not stop during backoff")
			}
			eng, clock = openEngine()
			start(eng)
			if err := eng.call(ctx, func() error { return nil }); err != nil {
				t.Fatal(err)
			}
			if resumed := eng.Book().Request(key); resumed == nil || resumed.ID != request.ID {
				t.Fatal("request replaced during restart")
			}
			deadline := time.Now().Add(15 * time.Second)
			var resumedView *PRView
			for time.Now().Before(deadline) {
				for _, pv := range eng.Snapshot().PRs {
					if pv.Key == key && pv.Action == policy.ActionWait && pv.Reason == policy.ReasonRetryBackoff {
						resumedView = pv
						break
					}
				}
				if resumedView != nil {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			if resumedView == nil || !resumedView.At.Equal(nextAt) {
				t.Fatalf("persisted Retry-After cooldown lost on restart: %+v", resumedView)
			}
		}
		mu.Lock()
		failD2 = false
		mu.Unlock()
		if restart {
			// Ordinary backoff (policy.Backoff(1) = 1m) must not fire before the persisted 120s Retry-After.
			clock.Advance(policy.Backoff(1) + time.Second)
			if err := eng.call(t.Context(), func() error { return nil }); err != nil {
				t.Fatal(err)
			}
			for _, pv := range eng.Snapshot().PRs {
				if pv.Key == key && (pv.Running != nil || pv.Last != nil && pv.Last.ID != att0.ID) {
					t.Fatalf("retry fired before persisted Retry-After cooldown: %+v", pv)
				}
			}
		}
		clock.Advance(nextAt.Sub(clock.Now()))
	}

	att1 := waitForCheckpointAttempt(t, eng, key, att0.ID)
	if att1.Outcome != state.OutcomeSucceeded || att1.Retry != wantRetry || att1.DraftID == "" ||
		att1.Trigger != policy.TriggerManual || att1.Params != nil && att1.Params.Fresh {
		t.Fatalf("attempt 1 = %+v, want manual continuation retry=%d with draft", att1, wantRetry)
	}
	if att1.Usage == nil || *att1.Usage != nextUsage {
		t.Fatalf("attempt 1 delta usage = %+v, want %+v", att1.Usage, nextUsage)
	}
	if handoff || restart {
		// The public receipt and both durable starts must identify the same request.
		p, err := eng.ReviewRequest(t.Context(), request.ID)
		if err != nil || p.State != "finished" || p.Account != request.Account || p.Attempt == nil ||
			p.Attempt.ID != att1.ID || att0.RequestID != request.ID || att1.RequestID != request.ID {
			t.Fatalf("handoff lost receipt: %+v, err=%v", p, err)
		}
		var starts []state.AttemptEvent
		report, err := eng.store.ScanAttempts(func(ev state.AttemptEvent) error {
			if ev.Ev == state.EvStarted {
				starts = append(starts, ev)
			}
			return nil
		})
		if err != nil || len(report.Skipped) != 0 || len(starts) != 2 || starts[0].ID != att0.ID || starts[1].ID != att1.ID ||
			starts[0].RequestID != request.ID || starts[1].RequestID != request.ID {
			t.Fatalf("handoff starts = %+v, want two attempts for %s (scan=%+v, err=%v)", starts, request.ID, report, err)
		}
		if pending := eng.Book().Request(key); pending != nil {
			t.Fatalf("completed request still pending: %+v", pending)
		}
		wantTokens := int64(275) // 185 from the first pass and 90 from the second.
		if flash {
			wantTokens += 12 + 2*34 // One tool turn and two billed cuts, including reasoning.
		}
		if got := eng.StatusSummary(clock.Now()).DayTokens; got != wantTokens {
			t.Fatalf("usage across handoff = %d, want %d", got, wantTokens)
		}
	}
	mu.Lock()
	calls := maps.Clone(stageCalls)
	mu.Unlock()
	want := map[string]int{"survey": 1, "planner": 1, "d1": 1, "d2": wantD2}
	if !maps.Equal(calls, want) {
		t.Fatalf("stage calls = %v, want %v", calls, want)
	}

	savedDraft, err := eng.Book().LoadDraft(att1.DraftID)
	if err != nil || savedDraft.HeadSHA != headSHA || len(savedDraft.Findings) != 2 || savedDraft.IsIncomplete() {
		t.Fatalf("saved draft = %+v err=%v, want 2 complete findings", savedDraft, err)
	}
	paths := map[string]bool{}
	for _, f := range savedDraft.Findings {
		paths[f.Path] = true
	}
	if !paths["pkg/f1.go"] || !paths["pkg/f2.go"] {
		t.Fatalf("missing restored or resumed finding: %+v", savedDraft.Findings)
	}
	if handoff || restart {
		return
	}

	// Retry 1 can also be the first actual review after a failed preflight.
	// In that case the policy still requests a fresh run of all four stages.
	freshExec := eng.executor.(RunnerExecutor)
	freshExec.Checkpoints = review.NewCheckpointStore(t.TempDir())
	if err := freshExec.Checkpoints.Save(saved); err != nil {
		t.Fatal(err)
	}
	fresh := freshExec.Run(t.Context(), cfg, Attempt{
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

func waitForCheckpointAttempt(t *testing.T, eng *Engine, key state.PRKey, previous string) AttemptView {
	t.Helper()
	// Allow for Windows git.exe worktree setup and the 503 transport backoff.
	for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); {
		for _, pr := range eng.Snapshot().PRs {
			if pr.Key == key && pr.Last != nil && pr.Last.ID != previous && pr.Last.Outcome != "" {
				return *pr.Last
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("no completion for %s after %q: %+v", key, previous, eng.Attempts("", 3))
	return AttemptView{}
}

func waitForD1Checkpoint(t *testing.T, dir string) *review.Checkpoint {
	t.Helper()
	cpStore := review.NewCheckpointStore(dir)
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); {
		files, err := filepath.Glob(filepath.Join(dir, "*.json"))
		if err != nil {
			t.Fatal(err)
		}
		for _, file := range files {
			cp, err := cpStore.Load(strings.TrimSuffix(filepath.Base(file), ".json"))
			if err != nil {
				t.Fatal(err)
			}
			if cp == nil || !cp.SurveyDone || len(cp.Directions) != 2 {
				continue
			}
			d1 := cp.CompletedReviewers["d:1"]
			if len(cp.CompletedReviewers) == 1 && len(d1.Candidates) == 1 && d1.Candidates[0].Path == "pkg/f1.go" {
				return cp
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("d1 result did not reach the on-disk checkpoint")
	return nil
}
