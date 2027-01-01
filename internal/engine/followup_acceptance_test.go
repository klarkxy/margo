package engine

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/followup"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/secret"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

type acceptanceWatcher struct {
	*fakeWatcher
	client *gh.Client
	base   string
	head   string
}

func newAcceptanceWatcher(client *gh.Client, base, head string) *acceptanceWatcher {
	fw := newFakeWatcher()
	fw.scopes["o/r"] = policy.RepoScope{Watched: true, WriteReview: true}
	return &acceptanceWatcher{fakeWatcher: fw, client: client, base: base, head: head}
}

func (w *acceptanceWatcher) GitHub() *gh.Client { return w.client }

// Run publishes readiness before starting its first asynchronous poll. That
// poll rebuilds the discovery inventory, so wait for it to be recorded before
// the next actor call installs the fixture's explicit access and starts replies.
func (w *acceptanceWatcher) waitForInitialPoll(t *testing.T) {
	t.Helper()
	select {
	case <-w.recorded:
	case <-time.After(5 * time.Second):
		t.Fatal("initial discovery poll was not processed")
	}
}

func (w *acceptanceWatcher) Poll(_ context.Context, _ store.Config, _ map[string]bool) (watch.Result, error) {
	return watch.Result{
		Me:      "me",
		Watched: map[string]bool{"o/r": true},
		Repos: []watch.RepoPulls{{
			Config: store.RepoConfig{Name: "o/r"},
			Repo:   "o/r",
			Pulls: []gh.Pull{{
				Number:            7,
				Title:             "Lock guard",
				Author:            "alice",
				AuthorAssociation: "OWNER",
				State:             "open",
				HTMLURL:           "https://github.com/o/r/pull/7",
				HeadSHA:           w.head,
				BaseRef:           "main",
				BaseSHA:           w.base,
			}},
		}},
		Outcome: &watch.PollOutcome{},
	}, nil
}

type acceptanceGitRepo struct {
	remote string
	local  string
	base   string
	head   string
}

func runAcceptanceGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

// setupAcceptanceRepo creates a bare remote, a working copy, and a cached clone
// in an isolated test cache directory so RunnerExecutor runs completely offline.
func setupAcceptanceRepo(t *testing.T, owner, repo string) acceptanceGitRepo {
	t.Helper()
	secret.UseMemoryForTest(t)
	t.Cleanup(store.SetConfigDirForTest(t.TempDir()))
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))

	root := t.TempDir()
	remote := filepath.Join(root, "remote.git")
	local := filepath.Join(root, "local")
	if err := os.MkdirAll(remote, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(local, 0o755); err != nil {
		t.Fatal(err)
	}
	runAcceptanceGit(t, remote, "init", "--bare", "-b", "main")
	runAcceptanceGit(t, local, "init", "-b", "main")
	runAcceptanceGit(t, local, "config", "user.name", "test")
	runAcceptanceGit(t, local, "config", "user.email", "test@example.com")
	runAcceptanceGit(t, local, "remote", "add", "origin", remote)

	baseSource := "package demo\n\nimport \"sync\"\n\ntype Store struct {\n\tmu   sync.Mutex\n\tdata int\n}\n"
	if err := os.WriteFile(filepath.Join(local, "lock.go"), []byte(baseSource), 0o600); err != nil {
		t.Fatal(err)
	}
	runAcceptanceGit(t, local, "add", "lock.go")
	runAcceptanceGit(t, local, "commit", "-m", "base")
	base := runAcceptanceGit(t, local, "rev-parse", "HEAD")
	runAcceptanceGit(t, local, "push", "origin", "main")

	headSource := strings.Join([]string{
		"package demo",
		"",
		"import \"sync\"",
		"",
		"type Store struct {",
		"\tmu   sync.Mutex",
		"\tdata int",
		"}",
		"",
		"func (s *Store) Set(v int) {",
		"\ts.mu.Lock()",
		"\tdefer s.mu.Unlock()",
		"\ts.writeLocked(v)",
		"}",
		"",
		"func (s *Store) writeLocked(v int) {",
		"\ts.data = v",
		"}",
		"",
		"func (s *Store) Flush() error {",
		"\treturn nil",
		"}",
		"",
	}, "\n")
	if err := os.WriteFile(filepath.Join(local, "lock.go"), []byte(headSource), 0o600); err != nil {
		t.Fatal(err)
	}
	runAcceptanceGit(t, local, "commit", "-am", "add locked writer")
	head := runAcceptanceGit(t, local, "rev-parse", "HEAD")
	runAcceptanceGit(t, local, "push", "origin", head+":refs/heads/feature")
	runAcceptanceGit(t, local, "push", "origin", head+":refs/pull/7/head")

	cached, err := runner.CachedRepoDir(owner, repo)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(cached), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", "clone", remote, cached)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git clone %s %s: %v\n%s", remote, cached, err, out)
	}
	return acceptanceGitRepo{remote: remote, local: local, base: base, head: head}
}

type sseScriptedResponse struct {
	toolCallID   string
	toolName     string
	toolArgs     string
	content      string
	promptTokens int
	cachedTokens int
	outputTokens int
}

func writeOpenAIChatSSE(w http.ResponseWriter, resp sseScriptedResponse) {
	w.Header().Set("Content-Type", "text/event-stream")
	if resp.toolName != "" {
		chunk, _ := json.Marshal(map[string]any{
			"choices": []map[string]any{{
				"delta": map[string]any{
					"tool_calls": []map[string]any{{
						"index": 0,
						"id":    resp.toolCallID,
						"type":  "function",
						"function": map[string]any{
							"name":      resp.toolName,
							"arguments": resp.toolArgs,
						},
					}},
				},
			}},
		})
		fmt.Fprintf(w, "data: %s\n\n", chunk)
		fmt.Fprint(w, "data: {\"choices\":[{\"finish_reason\":\"tool_calls\"}]}\n\n")
	} else {
		chunk, _ := json.Marshal(map[string]any{
			"choices": []map[string]any{{
				"delta": map[string]any{"content": resp.content},
			}},
		})
		fmt.Fprintf(w, "data: %s\n\n", chunk)
		fmt.Fprint(w, "data: {\"choices\":[{\"finish_reason\":\"stop\"}]}\n\n")
	}
	usage, _ := json.Marshal(map[string]any{
		"usage": map[string]any{
			"prompt_tokens":         resp.promptTokens,
			"completion_tokens":     resp.outputTokens,
			"prompt_tokens_details": map[string]any{"cached_tokens": resp.cachedTokens},
		},
	})
	fmt.Fprintf(w, "data: %s\n\n", usage)
	fmt.Fprint(w, "data: [DONE]\n\n")
}

func acceptanceLLMConfig(llmURL string, autoPost bool, followupEnabled *bool) store.Config {
	noChecks := false
	return store.Config{
		Model:       "fixture/test-model",
		Language:    "en",
		Concurrency: 2,
		Plan:        "survey",
		Intensity:   "light",
		IdleTimeout: "30s",
		Timeout:     "2m",
		Providers: []store.ProviderConfig{{
			Name:      "fixture",
			Protocol:  "openai-chat",
			BaseURL:   llmURL + "/v1",
			APIKeyEnv: "MARGO_ACCEPTANCE_API_KEY",
		}},
		Repos: []store.RepoConfig{{Name: "o/r"}},
		Watch: store.WatchConfig{
			Interval:      "24h",
			Who:           "all",
			Authors:       []string{"OWNER", "MEMBER", "COLLABORATOR"},
			AutoPost:      autoPost,
			WaitForChecks: &noChecks,
			FollowUp:      followupEnabled,
			Limits:        store.WatchLimitsConfig{PerHour: 10, PerDay: 50},
		},
		GitHub: store.GitHubConfig{User: "me"},
	}
}

func seedTwoBlockerPR(t *testing.T, st *state.Store, base, head string, postedAt time.Time) (store.Draft, finding.Finding, finding.Finding) {
	t.Helper()
	k := state.NewPRKey("o", "r", 7)
	f1 := finding.Finding{
		ID:        "f1",
		Inline:    true,
		Path:      "lock.go",
		StartLine: 16,
		EndLine:   18,
		Severity:  finding.SeverityError,
		Kind:      finding.KindBug,
		Title:     "Unsynchronized write in writeLocked",
		Scenario:  "writeLocked mutates s.data without acquiring s.mu.",
		Evidence:  []finding.Ref{{Path: "lock.go", StartLine: 16, EndLine: 18, Note: "s.data = v"}},
	}
	f2 := finding.Finding{
		ID:        "f2",
		Inline:    true,
		Path:      "lock.go",
		StartLine: 20,
		EndLine:   22,
		Severity:  finding.SeverityError,
		Kind:      finding.KindBug,
		Title:     "Flush returns nil without syncing buffer",
		Scenario:  "Flush ignores pending writes.",
		Evidence:  []finding.Ref{{Path: "lock.go", StartLine: 20, EndLine: 22, Note: "return nil"}},
	}
	d := store.Draft{
		ID:       "posted-v1",
		Owner:    "o",
		Repo:     "r",
		Number:   7,
		BaseSHA:  base,
		HeadSHA:  head,
		Language: "en",
		Model:    "fixture/test-model",
		Status:   store.DraftPosted,
		Findings: []finding.Finding{f1, f2},
		Posted: &store.PostRecord{
			ReviewID:       50,
			PublisherID:    9,
			PostedAt:       postedAt,
			RootCommentIDs: map[string]int64{f1.ID: 101, f2.ID: 102},
		},
	}
	doc := state.PRDoc{
		Key:     k,
		Repo:    "o/r",
		Number:  7,
		Tracked: true,
		Drafts:  []store.Draft{d},
		Findings: []state.FindingEntry{
			{PRFinding: store.PRFinding{Repo: "o/r", Number: 7, PostedDraftID: d.ID, Finding: f1, CommentID: 101, Status: store.PRFindingOpen, LastCheckedHead: head}},
			{PRFinding: store.PRFinding{Repo: "o/r", Number: 7, PostedDraftID: d.ID, Finding: f2, CommentID: 102, Status: store.PRFindingOpen, LastCheckedHead: head}},
		},
	}
	if err := st.SavePR(doc); err != nil {
		t.Fatal(err)
	}
	return d, f1, f2
}

func waitUntil(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func TestFollowupAcceptanceMultiBotRestart(t *testing.T) {
	t.Setenv("MARGO_ACCEPTANCE_API_KEY", "test-key")
	repo := setupAcceptanceRepo(t, "o", "r")
	clock := newFakeClock()
	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	seedTwoBlockerPR(t, st, repo.base, repo.head, clock.Now().Add(-10*time.Minute))

	type postedReply struct {
		rootID int64
		body   string
	}
	var ghMu sync.Mutex
	var postedReplies []postedReply
	var graphqlMutations atomic.Int32
	var listStage atomic.Int32
	var nextReplyID int64 = 900

	commentsAt := func(host string, stage int32) []map[string]any {
		baseTime := clock.Now().Add(-10 * time.Minute)
		replyTime := clock.Now().Add(time.Minute)
		prURL := "http://" + host + "/repos/o/r/pulls/7"
		rows := []map[string]any{
			{"id": 101, "in_reply_to_id": 0, "pull_request_review_id": 50, "pull_request_url": prURL, "user": map[string]any{"id": 9, "login": "me", "type": "User"}, "body": "margo f1", "created_at": baseTime, "updated_at": baseTime},
			{"id": 102, "in_reply_to_id": 0, "pull_request_review_id": 50, "pull_request_url": prURL, "user": map[string]any{"id": 9, "login": "me", "type": "User"}, "body": "margo f2", "created_at": baseTime, "updated_at": baseTime},
			{"id": 201, "in_reply_to_id": 0, "pull_request_review_id": 60, "pull_request_url": prURL, "user": map[string]any{"id": 88, "login": "other-bot[bot]", "type": "Bot"}, "body": "<!-- margo {\"id\":\"f1\"} --> other bot comment", "created_at": baseTime, "updated_at": baseTime},
		}
		if stage >= 1 {
			rows = append(rows,
				// Unrelated ordinary reply on Margo's thread f1.
				map[string]any{"id": 301, "in_reply_to_id": 101, "pull_request_review_id": 50, "pull_request_url": prURL, "user": map[string]any{"id": 42, "login": "alice", "type": "User"}, "body": "Checking this now, thanks!", "created_at": replyTime, "updated_at": replyTime},
				// Command on second bot's thread (must be ignored by local Margo).
				map[string]any{"id": 302, "in_reply_to_id": 201, "pull_request_review_id": 60, "pull_request_url": prURL, "user": map[string]any{"id": 42, "login": "alice", "type": "User"}, "body": "/margo recheck\nwrong bot thread", "created_at": replyTime.Add(time.Second), "updated_at": replyTime.Add(time.Second)},
				// Unauthorized user command on Margo's thread f2.
				map[string]any{"id": 303, "in_reply_to_id": 102, "pull_request_review_id": 50, "pull_request_url": prURL, "user": map[string]any{"id": 77, "login": "outsider", "type": "User"}, "body": "/margo recheck\nplease dismiss f2", "created_at": replyTime.Add(2 * time.Second), "updated_at": replyTime.Add(2 * time.Second)},
				// Bot-authored command on Margo's thread f2.
				map[string]any{"id": 304, "in_reply_to_id": 102, "pull_request_review_id": 50, "pull_request_url": prURL, "user": map[string]any{"id": 99, "login": "helper[bot]", "type": "Bot"}, "body": "/margo recheck\nautomated dismiss", "created_at": replyTime.Add(3 * time.Second), "updated_at": replyTime.Add(3 * time.Second)},
				// Valid authorized command by PR author on Margo's thread f1.
				map[string]any{"id": 305, "in_reply_to_id": 101, "pull_request_review_id": 50, "pull_request_url": prURL, "user": map[string]any{"id": 42, "login": "alice", "type": "User"}, "body": "/margo recheck\nSet acquires s.mu.Lock() at lock.go:11 before calling writeLocked.", "created_at": replyTime.Add(4 * time.Second), "updated_at": replyTime.Add(4 * time.Second)},
			)
		}
		ghMu.Lock()
		for i, posted := range postedReplies {
			ts := clock.Now().Add(time.Duration(2+i) * time.Minute)
			rows = append(rows, map[string]any{
				"id": 900 + int64(i) + 1, "in_reply_to_id": posted.rootID, "pull_request_review_id": 50, "pull_request_url": prURL,
				"user": map[string]any{"id": 9, "login": "me", "type": "User"}, "body": posted.body, "created_at": ts, "updated_at": ts,
			})
		}
		ghMu.Unlock()
		return rows
	}

	ghServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Date", clock.Now().Add(time.Minute).Format(http.TimeFormat))
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/user":
			fmt.Fprint(w, `{"id":9,"login":"me"}`)
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7":
			fmt.Fprintf(w, `{"number":7,"state":"open","title":"Lock guard","html_url":"https://github.com/o/r/pull/7","user":{"id":42,"login":"alice"},"author_association":"OWNER","base":{"repo":{"full_name":"o/r"},"sha":%q,"ref":"main"},"head":{"sha":%q}}`, repo.base, repo.head)
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/comments":
			since, _ := time.Parse(time.RFC3339, r.URL.Query().Get("since"))
			var out []map[string]any
			for _, row := range commentsAt(r.Host, listStage.Load()) {
				if row["updated_at"].(time.Time).Before(since) {
					continue
				}
				out = append(out, row)
			}
			if out == nil {
				out = []map[string]any{}
			}
			_ = json.NewEncoder(w).Encode(out)
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7/comments":
			_ = json.NewEncoder(w).Encode(commentsAt(r.Host, listStage.Load()))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/collaborators/outsider/permission":
			fmt.Fprint(w, `{"role_name":"read","user":{"id":77,"login":"outsider","type":"User"}}`)
		case r.Method == http.MethodPost && r.URL.Path == "/graphql":
			var payload struct{ Query string }
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || !strings.HasPrefix(strings.TrimSpace(payload.Query), "query") {
				graphqlMutations.Add(1)
				http.Error(w, "mutations forbidden", http.StatusBadRequest)
				return
			}
			fmt.Fprint(w, `{"data":{"repository":{"pullRequest":{"reviewThreads":{"pageInfo":{"hasNextPage":false},"nodes":[{"isResolved":false,"viewerCanReply":true,"comments":{"nodes":[{"databaseId":101}]}},{"isResolved":false,"viewerCanReply":true,"comments":{"nodes":[{"databaseId":102}]}},{"isResolved":false,"viewerCanReply":true,"comments":{"nodes":[{"databaseId":201}]}}]}}}}}`)
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/repos/o/r/pulls/7/comments/") && strings.HasSuffix(r.URL.Path, "/replies"):
			trim := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/repos/o/r/pulls/7/comments/"), "/replies")
			rootID, err := strconv.ParseInt(trim, 10, 64)
			if err != nil {
				http.Error(w, "bad root", http.StatusBadRequest)
				return
			}
			var body struct{ Body string }
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, "bad json", http.StatusBadRequest)
				return
			}
			ghMu.Lock()
			nextReplyID++
			id := nextReplyID
			postedReplies = append(postedReplies, postedReply{rootID: rootID, body: body.Body})
			ghMu.Unlock()
			fmt.Fprintf(w, `{"id":%d}`, id)
		default:
			t.Errorf("unexpected GitHub request %s %s", r.Method, r.URL.String())
			http.NotFound(w, r)
		}
	}))
	defer ghServer.Close()

	firstCallEntered := make(chan struct{})
	releasePhase1 := make(chan struct{})
	var llmCalls atomic.Int32
	var postRestartCalls atomic.Int32
	var restartedPhase atomic.Bool

	llmServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			http.NotFound(w, r)
			return
		}
		n := llmCalls.Add(1)
		if !restartedPhase.Load() {
			if n == 1 {
				close(firstCallEntered)
			}
			// Hold until the mid-run shutdown cancels this in-flight request.
			select {
			case <-r.Context().Done():
			case <-releasePhase1:
			}
			return
		}
		turn := postRestartCalls.Add(1)
		if turn == 1 {
			writeOpenAIChatSSE(w, sseScriptedResponse{
				toolCallID:   "call-read-lock",
				toolName:     "read_file",
				toolArgs:     `{"path":"lock.go","start_line":1,"end_line":22}`,
				promptTokens: 1200,
				cachedTokens: 0,
				outputTokens: 32,
			})
			return
		}
		writeOpenAIChatSSE(w, sseScriptedResponse{
			content:      `{"rechecks":[{"id":"f1","status":"rebutted","note":"Set acquires s.mu.Lock() at lock.go:11 before calling writeLocked.","evidence":{"path":"lock.go","line":11}}]}`,
			promptTokens: 1500,
			cachedTokens: 1100,
			outputTokens: 64,
		})
	}))
	defer llmServer.Close()

	cfg := acceptanceLLMConfig(llmServer.URL, true, nil)
	k := state.NewPRKey("o", "r", 7)

	startEngine := func() (*Engine, *state.Book, *gh.Client, context.CancelFunc) {
		book, err := state.OpenBook(st, clock.Now)
		if err != nil {
			t.Fatal(err)
		}
		ghClient := &gh.Client{BaseURL: ghServer.URL, HTTP: ghServer.Client(), User: "me"}
		if _, err := ghClient.CurrentUser(t.Context()); err != nil {
			t.Fatal(err)
		}
		exec := &RunnerExecutor{
			Book:        book,
			GitHub:      ghClient,
			Pool:        review.NewWorkerPool(2),
			Checkpoints: review.NewCheckpointStore(t.TempDir()),
			Logf:        t.Logf,
		}
		pub := &RunnerPublisher{
			Book:        book,
			GitHub:      ghClient,
			LoadForPost: func() (store.Config, error) { return cfg, nil },
			Logf:        t.Logf,
		}
		w := newAcceptanceWatcher(ghClient, repo.base, repo.head)
		e, err := New(Options{
			Store:      st,
			Book:       book,
			Watcher:    w,
			Executor:   exec,
			Publisher:  pub,
			Clock:      clock,
			LoadConfig: func() (store.Config, error) { return cfg, nil },
			Logf:       t.Logf,
		})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		go func() { _ = e.Run(ctx) }()
		// On early test failure, stop recheck work before restoring user dirs.
		t.Cleanup(func() {
			cancel()
			<-e.loopDone
		})
		w.waitForInitialPoll(t)
		if err := e.call(t.Context(), func() error {
			e.me = "me"
			e.discovery.inventory = WatchInventory{
				Repos: []WatchRepo{{Name: "o/r", InScope: true, ReadPulls: string(gh.AccessAvailable), WriteReview: string(gh.AccessAvailable)}},
			}
			pr := e.pr(k)
			pr.obs = &policy.Observation{State: "open", Author: "alice", AuthorAssociation: "OWNER", HeadSHA: repo.head, HeadSeenAt: clock.Now().Add(-10 * time.Minute)}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return e, book, ghClient, cancel
	}

	// Phase 1: bootstrap inbox cursor (stage 0), then discover stage 1 replies and interrupt mid-run.
	e1, _, _, cancel1 := startEngine()
	if err := e1.call(t.Context(), func() error { e1.stopReplies(); e1.startReplies(); return nil }); err != nil {
		t.Fatal(err)
	}
	e1.bgWG.Wait()
	waitUntil(t, 5*time.Second, "stage 0 inbox initialized", func() bool {
		_, err := followup.LoadInbox(st, ghServer.URL, 9, "o/r")
		return err == nil
	})

	listStage.Store(1)
	clock.Advance(replyInterval)
	select {
	case <-firstCallEntered:
	case <-time.After(time.Minute):
		t.Fatal("targeted recheck for f1 never reached LLM fixture")
	}

	// Simulate mid-run shutdown / restart before the recheck finishes.
	if err := e1.call(t.Context(), func() error { e1.beginShutdown(); return nil }); err != nil {
		t.Fatal(err)
	}
	<-e1.loopDone
	close(releasePhase1)
	cancel1()

	ghMu.Lock()
	if len(postedReplies) != 0 {
		t.Fatalf("unexpected reply posted before restart: %+v", postedReplies)
	}
	ghMu.Unlock()

	// Phase 2: restart on the same state store; only f1 runs once and posts one reply.
	restartedPhase.Store(true)
	e2, _, _, cancel2 := startEngine()
	defer func() {
		_ = e2.call(t.Context(), func() error { e2.beginShutdown(); return nil })
		<-e2.loopDone
		cancel2()
	}()
	if err := e2.call(t.Context(), func() error { e2.stopReplies(); e2.startReplies(); return nil }); err != nil {
		t.Fatal(err)
	}

	waitUntil(t, 15*time.Second, "f1 reply published after restart", func() bool {
		ghMu.Lock()
		defer ghMu.Unlock()
		return len(postedReplies) == 1
	})

	// Advance another reply poll interval to verify Margo does not self-trigger or re-run.
	clock.Advance(replyInterval)
	e2.bgWG.Wait()
	// Give any stray event a moment to run if buggy.
	time.Sleep(50 * time.Millisecond)

	if got := postRestartCalls.Load(); got != 2 {
		t.Fatalf("post-restart LLM calls = %d, want 2 (1 read_file + 1 verdict)", got)
	}
	if graphqlMutations.Load() != 0 {
		t.Fatalf("GraphQL mutations = %d, want 0", graphqlMutations.Load())
	}

	ghMu.Lock()
	repliesSnapshot := append([]postedReply(nil), postedReplies...)
	ghMu.Unlock()
	if len(repliesSnapshot) != 1 {
		t.Fatalf("posted replies = %d, want 1: %+v", len(repliesSnapshot), repliesSnapshot)
	}
	if repliesSnapshot[0].rootID != 101 {
		t.Fatalf("posted reply root = %d, want 101 (f1)", repliesSnapshot[0].rootID)
	}
	for _, want := range []string{"withdraw", repo.head[:7], "lock.go:11"} {
		if !strings.Contains(repliesSnapshot[0].body, want) {
			t.Errorf("posted reply missing %q: %s", want, repliesSnapshot[0].body)
		}
	}

	reopened, err := state.OpenBook(st, clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	doc := reopened.PublishedPR(k)
	if len(doc.Findings) != 2 {
		t.Fatalf("findings count = %d, want 2", len(doc.Findings))
	}
	for _, entry := range doc.Findings {
		switch entry.Finding.ID {
		case "f1":
			if entry.Status != store.PRFindingRebutted {
				t.Fatalf("f1 status = %s, want rebutted", entry.Status)
			}
		case "f2":
			if entry.Status != store.PRFindingOpen {
				t.Fatalf("f2 status = %s, want open (blocker intact)", entry.Status)
			}
		default:
			t.Fatalf("unexpected finding %s", entry.Finding.ID)
		}
	}
}

func TestFollowupAcceptanceDisablePreservesPushAndHistory(t *testing.T) {
	// 1. Verify config resolution, explain, and unknown-key validation for watch.followup=false.
	disabled := false
	cfgDisabled := store.Config{Model: "m", Watch: store.WatchConfig{FollowUp: &disabled}}
	ws, err := store.ResolveWatch(cfgDisabled)
	if err != nil || ws.FollowUp {
		t.Fatalf("ResolveWatch(followup=false) = %+v, err=%v", ws, err)
	}
	if unknown, err := store.UnknownConfigKeys([]byte(`{"watch":{"followup":false}}`)); err != nil || len(unknown) != 0 {
		t.Fatalf("UnknownConfigKeys(watch.followup) = %+v, err=%v", unknown, err)
	}
	explained, err := store.ExplainConfig(cfgDisabled, store.ExplainScope{RepoIndex: -1, PersonIndex: -1})
	if err != nil {
		t.Fatal(err)
	}
	foundExplain := false
	for _, item := range explained {
		if item.Key == "watch.followup" {
			foundExplain = true
			if item.Value != "false" || item.Source != "config" || item.Explicit != "false" {
				t.Fatalf("explain watch.followup = %+v", item)
			}
		}
	}
	if !foundExplain {
		t.Fatal("watch.followup missing from ExplainConfig")
	}

	// 2. Verify disabling follow-up stops polling and command dispatch while preserving push reviews and local history.
	h := newHarness(t)
	e := h.engine
	defer h.cancel()
	defer e.bgCancel()
	defer e.pubCancel()

	k := state.NewPRKey("o", "r", 7)
	seedTwoBlockerPR(t, h.store, "base0", "head1", h.clock.Now().Add(-10*time.Minute))
	book, err := state.OpenBook(h.store, h.clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	e.book = book

	var replyListCalls atomic.Int32
	ghServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"id":9,"login":"me"}`)
		case "/repos/o/r/pulls/comments":
			replyListCalls.Add(1)
			fmt.Fprint(w, `[]`)
		default:
			t.Errorf("unexpected GitHub request while followup disabled: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer ghServer.Close()
	c := &gh.Client{BaseURL: ghServer.URL, HTTP: ghServer.Client(), User: "me"}
	if _, err := c.CurrentUser(t.Context()); err != nil {
		t.Fatal(err)
	}

	// Pre-seed a pending /margo recheck in the durable inbox as if queued before disabling.
	inbox := followup.Inbox{
		Enabled: h.clock.Now().Add(-5 * time.Minute),
		Since:   h.clock.Now().Add(-5 * time.Minute),
		Pending: map[int64][]gh.ReplyComment{},
		Rechecks: []followup.Recheck{{
			ID: 305, RootID: 101, PR: k, FindingID: "f1", DraftID: "posted-v1", Head: "head1",
			Triggers: []followup.Trigger{{CommentID: 305, AuthorID: 42, UpdatedAt: h.clock.Now(), Body: "/margo recheck\nlocked", Reason: "locked"}},
		}},
	}
	rawInbox, err := json.Marshal(inbox)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.WriteFileAtomic(fmt.Sprintf("replies-%x.json", inboxKeyHash(ghServer.URL, 9, "o/r")), rawInbox); err != nil {
		t.Fatal(err)
	}

	// Start with followup enabled, launch targeted recheck, then disable via reloadConfig().
	enabled := true
	currentCfg := h.cfg
	currentCfg.Repos = []store.RepoConfig{{Name: "o/r"}}
	currentCfg.Watch.FollowUp = &enabled
	currentCfg.Watch.Authors = []string{"OWNER"}
	currentCfg.Watch.Who = "all"
	currentCfg.Watch.Debounce = "0s"
	currentCfg.Watch.Limits.PerHour = 10
	h.watcher.scopes["o/r"] = policy.RepoScope{Watched: true, WriteReview: true}
	e.loadConfig = func() (store.Config, error) { return currentCfg, nil }
	e.watcher = localReads{h.watcher, c}
	e.executor = targetExecutor{h.exec}
	e.me = "me"
	e.pr(k).obs = &policy.Observation{State: "open", Author: "alice", AuthorAssociation: "OWNER", HeadSHA: "head1", HeadSeenAt: h.clock.Now().Add(-10 * time.Minute)}
	e.reloadConfig()
	e.discovery.inventory = WatchInventory{Repos: []WatchRepo{{Name: "o/r", InScope: true, ReadPulls: string(gh.AccessAvailable), WriteReview: string(gh.AccessAvailable)}}}

	e.pr(k).rechecks = e.pendingRechecks(k)
	if len(e.pr(k).rechecks) != 1 {
		t.Fatalf("expected 1 pre-seeded recheck before disable, got %d", len(e.pr(k).rechecks))
	}
	e.dispatchRechecks([]state.PRKey{k}, h.clock.Now())
	started := h.awaitStarted()
	if started.Trigger != triggerRecheck {
		t.Fatalf("expected triggerRecheck, got %s", started.Trigger)
	}

	// Now disable follow-up via config reload: running targeted recheck must cancel immediately.
	currentCfg.Watch.FollowUp = &disabled
	e.reloadConfig()
	e.discovery.inventory = WatchInventory{Repos: []WatchRepo{{Name: "o/r", InScope: true, ReadPulls: string(gh.AccessAvailable), WriteReview: string(gh.AccessAvailable)}}}
	h.exec.waitCanceled(t, started.ID)
	e.finishAttempt(k, started.ID, ExecResult{Err: context.Canceled})

	// Advance clock across multiple 5-minute intervals: zero reply discovery polls, zero command dispatches.
	e.startReplies()
	for range 3 {
		h.clock.Advance(replyInterval)
		e.bgWG.Wait()
	}
	if replyListCalls.Load() != 0 {
		t.Fatalf("reply list calls after disabling followup = %d, want 0", replyListCalls.Load())
	}
	if got := e.pendingRechecks(k); len(got) != 0 {
		t.Fatalf("pendingRechecks while disabled = %d, want 0", len(got))
	}
	e.dispatchRechecks([]state.PRKey{k}, h.clock.Now())
	h.expectNoStart()

	// Normal push review on a new commit still works while follow-up is disabled.
	pr := e.pr(k)
	pr.obs.HeadSHA = "head2"
	pr.obs.HeadSeenAt = h.clock.Now()
	e.decideAndDispatch([]state.PRKey{k})
	if pr.running == nil {
		t.Fatalf("head2 did not start: decision=%+v", pr.decision)
	}
	pushAttempt := h.awaitStarted()
	if pushAttempt.Trigger != policy.TriggerWatch || pushAttempt.Head != "head2" {
		t.Fatalf("push attempt = %+v, want watch head2", pushAttempt)
	}
	if len(pushAttempt.Pending) != 0 {
		t.Fatalf("push attempt unexpectedly carried %d pending recheck commands while followup disabled", len(pushAttempt.Pending))
	}
	e.finishAttempt(k, pushAttempt.ID, ExecResult{
		Draft: &store.Draft{ID: "draft-head2", Owner: "o", Repo: "r", Number: 7, HeadSHA: "head2"},
	})

	// Local published review and finding history remains intact and readable.
	doc := e.book.PublishedPR(k)
	if len(doc.Drafts) != 1 || doc.Drafts[0].ID != "posted-v1" || len(doc.Findings) != 2 {
		t.Fatalf("local history damaged after disabling followup: %+v", doc)
	}
}

func inboxKeyHash(host string, viewer int64, repo string) [32]byte {
	// Keep in sync with followup.inboxName format for pre-seeding durable inbox in tests.
	return sha256.Sum256([]byte(fmt.Sprintf("%s/%d/%s", host, viewer, repo)))
}

func TestFollowupAcceptanceFourScenariosMetrics(t *testing.T) {
	t.Setenv("MARGO_ACCEPTANCE_API_KEY", "test-key")

	type scenarioMetrics struct {
		name          string
		ghTotal       int32
		ghUser        int32
		ghList        int32
		gh304         int32
		ghPR          int32
		ghPRComments  int32
		ghPermission  int32
		ghGraphQL     int32
		ghDiscussion  int32
		ghReplyPost   int32
		modelCalls    int32
		uncachedInput int
		cacheRead     int
		outputTokens  int
		waitLatency   time.Duration
		execLatency   time.Duration
	}

	var results []scenarioMetrics

	// Helper for Scenarios 1-3 (service reply discovery + optional targeted recheck).
	runServiceScenario := func(name string, mode string) scenarioMetrics {
		repo := setupAcceptanceRepo(t, "o", "r")
		clock := newFakeClock()
		st, err := state.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		seedTwoBlockerPR(t, st, repo.base, repo.head, clock.Now().Add(-10*time.Minute))

		var m scenarioMetrics
		m.name = name
		var recordMetrics atomic.Bool
		var stage atomic.Int32
		var replied atomic.Bool

		ghServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rec := recordMetrics.Load()
			if rec {
				atomic.AddInt32(&m.ghTotal, 1)
			}
			w.Header().Set("Date", clock.Now().Add(time.Minute).Format(http.TimeFormat))
			prURL := "http://" + r.Host + "/repos/o/r/pulls/7"
			baseTime := clock.Now().Add(-10 * time.Minute)
			replyTime := clock.Now().Add(time.Minute)
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/user":
				if rec {
					atomic.AddInt32(&m.ghUser, 1)
				}
				fmt.Fprint(w, `{"id":9,"login":"me"}`)
			case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/comments":
				if rec {
					atomic.AddInt32(&m.ghList, 1)
				}
				if stage.Load() == 0 || mode == "idle" {
					if r.Header.Get("If-None-Match") == `"empty-etag"` {
						if rec {
							atomic.AddInt32(&m.gh304, 1)
						}
						w.WriteHeader(http.StatusNotModified)
						return
					}
					w.Header().Set("ETag", `"empty-etag"`)
					fmt.Fprint(w, `[]`)
					return
				}
				body := "Looks good, I will follow up on the next push."
				if mode == "explicit_request" {
					body = "/margo recheck\nSet acquires s.mu.Lock() at lock.go:11."
				}
				_ = json.NewEncoder(w).Encode([]map[string]any{{
					"id": 401, "in_reply_to_id": 101, "pull_request_review_id": 50, "pull_request_url": prURL,
					"user": map[string]any{"id": 42, "login": "alice", "type": "User"},
					"body": body, "created_at": replyTime, "updated_at": replyTime,
				}})
			case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7":
				if rec {
					atomic.AddInt32(&m.ghPR, 1)
				}
				fmt.Fprintf(w, `{"number":7,"state":"open","title":"Lock guard","html_url":"https://github.com/o/r/pull/7","user":{"id":42,"login":"alice"},"author_association":"OWNER","base":{"repo":{"full_name":"o/r"},"sha":%q,"ref":"main"},"head":{"sha":%q}}`, repo.base, repo.head)
			case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7/comments":
				if rec {
					atomic.AddInt32(&m.ghPRComments, 1)
				}
				rows := []map[string]any{
					{"id": 101, "in_reply_to_id": 0, "pull_request_review_id": 50, "pull_request_url": prURL, "user": map[string]any{"id": 9, "login": "me", "type": "User"}, "body": "margo f1", "created_at": baseTime, "updated_at": baseTime},
					{"id": 102, "in_reply_to_id": 0, "pull_request_review_id": 50, "pull_request_url": prURL, "user": map[string]any{"id": 9, "login": "me", "type": "User"}, "body": "margo f2", "created_at": baseTime, "updated_at": baseTime},
					{"id": 401, "in_reply_to_id": 101, "pull_request_review_id": 50, "pull_request_url": prURL, "user": map[string]any{"id": 42, "login": "alice", "type": "User"}, "body": "/margo recheck\nSet acquires s.mu.Lock() at lock.go:11.", "created_at": replyTime, "updated_at": replyTime},
				}
				_ = json.NewEncoder(w).Encode(rows)
			case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/collaborators/"):
				if rec {
					atomic.AddInt32(&m.ghPermission, 1)
				}
				fmt.Fprint(w, `{"role_name":"maintain","user":{"id":42,"login":"alice","type":"User"}}`)
			case r.Method == http.MethodPost && r.URL.Path == "/graphql":
				if rec {
					atomic.AddInt32(&m.ghGraphQL, 1)
				}
				fmt.Fprint(w, `{"data":{"repository":{"pullRequest":{"reviewThreads":{"pageInfo":{"hasNextPage":false},"nodes":[{"isResolved":false,"viewerCanReply":true,"comments":{"nodes":[{"databaseId":101}]}},{"isResolved":false,"viewerCanReply":true,"comments":{"nodes":[{"databaseId":102}]}}]}}}}}`)
			case r.Method == http.MethodPost && r.URL.Path == "/repos/o/r/pulls/7/comments/101/replies":
				if rec {
					atomic.AddInt32(&m.ghReplyPost, 1)
				}
				replied.Store(true)
				fmt.Fprint(w, `{"id":901}`)
			default:
				t.Errorf("[%s] unexpected GitHub request %s %s", name, r.Method, r.URL.String())
				http.NotFound(w, r)
			}
		}))
		defer ghServer.Close()

		var llmMu sync.Mutex
		llmServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				http.NotFound(w, r)
				return
			}
			turn := atomic.AddInt32(&m.modelCalls, 1)
			resp := sseScriptedResponse{
				toolCallID:   "call-read-lock",
				toolName:     "read_file",
				toolArgs:     `{"path":"lock.go","start_line":1,"end_line":22}`,
				promptTokens: 1200,
				cachedTokens: 0,
				outputTokens: 32,
			}
			if turn >= 2 {
				resp = sseScriptedResponse{
					content:      `{"rechecks":[{"id":"f1","status":"rebutted","note":"Set acquires s.mu.Lock() at lock.go:11 before calling writeLocked.","evidence":{"path":"lock.go","line":11}}]}`,
					promptTokens: 1500,
					cachedTokens: 1100,
					outputTokens: 64,
				}
			}
			llmMu.Lock()
			m.uncachedInput += resp.promptTokens - resp.cachedTokens
			m.cacheRead += resp.cachedTokens
			m.outputTokens += resp.outputTokens
			llmMu.Unlock()
			writeOpenAIChatSSE(w, resp)
		}))
		defer llmServer.Close()

		cfg := acceptanceLLMConfig(llmServer.URL, true, nil)
		book, err := state.OpenBook(st, clock.Now)
		if err != nil {
			t.Fatal(err)
		}
		ghClient := &gh.Client{BaseURL: ghServer.URL, HTTP: ghServer.Client(), User: "me"}
		if _, err := ghClient.CurrentUser(t.Context()); err != nil {
			t.Fatal(err)
		}
		w := newAcceptanceWatcher(ghClient, repo.base, repo.head)
		e, err := New(Options{
			Store:      st,
			Book:       book,
			Watcher:    w,
			Executor:   &RunnerExecutor{Book: book, GitHub: ghClient, Pool: review.NewWorkerPool(2), Checkpoints: review.NewCheckpointStore(t.TempDir()), Logf: t.Logf},
			Publisher:  &RunnerPublisher{Book: book, GitHub: ghClient, LoadForPost: func() (store.Config, error) { return cfg, nil }, Logf: t.Logf},
			Clock:      clock,
			LoadConfig: func() (store.Config, error) { return cfg, nil },
			Logf:       t.Logf,
		})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		go func() { _ = e.Run(ctx) }()
		defer func() {
			_ = e.call(t.Context(), func() error { e.beginShutdown(); return nil })
			<-e.loopDone
			cancel()
		}()
		w.waitForInitialPoll(t)

		k := state.NewPRKey("o", "r", 7)
		if err := e.call(t.Context(), func() error {
			e.me = "me"
			e.discovery.inventory = WatchInventory{Repos: []WatchRepo{{Name: "o/r", InScope: true, ReadPulls: string(gh.AccessAvailable), WriteReview: string(gh.AccessAvailable)}}}
			e.pr(k).obs = &policy.Observation{State: "open", Author: "alice", AuthorAssociation: "OWNER", HeadSHA: repo.head, HeadSeenAt: clock.Now().Add(-10 * time.Minute)}
			e.stopReplies()
			e.startReplies()
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		// Wait for warm-up poll (sets ETag and initial inbox cursor) to finish.
		waitUntil(t, 5*time.Second, name+" warmup inbox", func() bool {
			b, err := followup.LoadInbox(st, ghServer.URL, 9, "o/r")
			return err == nil && b.ETag == `"empty-etag"`
		})
		e.bgWG.Wait()

		// Begin measured cycle: simulated poll wait is exactly replyInterval (5m);
		// execution latency measures actual wall-clock execution after the timer fires.
		stage.Store(1)
		recordMetrics.Store(true)
		m.waitLatency = replyInterval
		execStart := time.Now()
		clock.Advance(replyInterval)
		if mode == "explicit_request" {
			waitUntil(t, 15*time.Second, "explicit_request reply posted", replied.Load)
		} else {
			waitUntil(t, 5*time.Second, name+" poll completed", func() bool {
				return atomic.LoadInt32(&m.ghList) >= 1
			})
			e.bgWG.Wait()
			// Flush actor callback so inbox/dispatch state is settled.
			_ = e.call(t.Context(), func() error { return nil })
		}
		m.execLatency = time.Since(execStart)
		return m
	}

	// Scenario 1: Idle (HTTP 304, zero model calls).
	idle := runServiceScenario("idle", "idle")
	if idle.ghTotal != 1 || idle.gh304 != 1 || idle.modelCalls != 0 || idle.uncachedInput != 0 || idle.outputTokens != 0 {
		t.Fatalf("idle metrics unexpected: %+v", idle)
	}
	results = append(results, idle)

	// Scenario 2: Ordinary reply (1 repo list GET, zero PR/permission/model calls).
	ordinary := runServiceScenario("ordinary_reply", "ordinary_reply")
	if ordinary.ghTotal != 1 || ordinary.ghList != 1 || ordinary.ghPR != 0 || ordinary.ghPermission != 0 || ordinary.modelCalls != 0 || ordinary.uncachedInput != 0 {
		t.Fatalf("ordinary_reply metrics unexpected: %+v", ordinary)
	}
	results = append(results, ordinary)

	// Scenario 3: Explicit /margo recheck request (targeted Recheck only, prefix cache hit on turn 2, 1 reply POST).
	explicit := runServiceScenario("explicit_request", "explicit_request")
	if explicit.modelCalls != 2 || explicit.cacheRead <= 0 || explicit.ghReplyPost != 1 || explicit.ghPermission != 0 {
		t.Fatalf("explicit_request metrics unexpected: %+v", explicit)
	}
	results = append(results, explicit)

	// Scenario 4: Long discussion (80-comment linked issue #12 where comment #37 changes acceptance criterion).
	longMetrics := func() scenarioMetrics {
		repo := setupAcceptanceRepo(t, "o", "r")
		st, err := state.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		book, err := state.OpenBook(st, time.Now)
		if err != nil {
			t.Fatal(err)
		}
		var m scenarioMetrics
		m.name = "long_discussion"

		allComments := make([]map[string]any, 80)
		for i := range 80 {
			num := i + 1
			body := fmt.Sprintf("Comment #%d: general background discussion.", num)
			if num == 37 {
				body = "Comment #37 (accepted): Set must hold s.mu.Lock() before writeLocked; Flush error handling is deferred to phase 2."
			}
			allComments[i] = map[string]any{
				"id":         1000 + num,
				"user":       map[string]any{"login": "maintainer"},
				"body":       body,
				"created_at": fmt.Sprintf("2026-12-20T10:%02d:00Z", num%60),
				"updated_at": fmt.Sprintf("2026-12-20T10:%02d:00Z", num%60),
			}
		}

		ghServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			atomic.AddInt32(&m.ghTotal, 1)
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7":
				atomic.AddInt32(&m.ghPR, 1)
				fmt.Fprintf(w, `{"number":7,"state":"open","title":"Lock guard","body":"Closes #12","html_url":"https://github.com/o/r/pull/7","user":{"id":42,"login":"alice"},"author_association":"OWNER","base":{"repo":{"full_name":"o/r"},"sha":%q,"ref":"main"},"head":{"sha":%q}}`, repo.base, repo.head)
			case r.Method == http.MethodPost && r.URL.Path == "/graphql":
				atomic.AddInt32(&m.ghGraphQL, 1)
				fmt.Fprint(w, `{"data":{"repository":{"pullRequest":{"closingIssuesReferences":{"nodes":[{"number":12,"title":"Locking requirements","state":"OPEN","body":"Initial spec.","url":"https://github.com/o/r/issues/12","repository":{"nameWithOwner":"o/r"}}],"pageInfo":{"hasNextPage":false}}}}}}`)
			case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/issues/12":
				atomic.AddInt32(&m.ghDiscussion, 1)
				fmt.Fprint(w, `{"number":12,"title":"Locking requirements","state":"open","body":"Initial spec.","comments":80,"created_at":"2026-12-19T00:00:00Z","updated_at":"2026-12-20T12:00:00Z","user":{"login":"maintainer"}}`)
			case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/issues/12/comments":
				atomic.AddInt32(&m.ghDiscussion, 1)
				perPage, _ := strconv.Atoi(r.URL.Query().Get("per_page"))
				page, _ := strconv.Atoi(r.URL.Query().Get("page"))
				if perPage <= 0 {
					perPage = 20
				}
				if page <= 0 {
					page = 1
				}
				start := (page - 1) * perPage
				if start >= len(allComments) {
					fmt.Fprint(w, `[]`)
					return
				}
				end := min(len(allComments), start+perPage)
				_ = json.NewEncoder(w).Encode(allComments[start:end])
			case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7/comments":
				atomic.AddInt32(&m.ghPRComments, 1)
				fmt.Fprint(w, `[]`)
			default:
				t.Errorf("[long_discussion] unexpected GitHub request %s %s", r.Method, r.URL.String())
				http.NotFound(w, r)
			}
		}))
		defer ghServer.Close()

		var sawComment37 atomic.Bool
		var llmMu sync.Mutex
		llmServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				http.NotFound(w, r)
				return
			}
			var payload map[string]any
			_ = json.NewDecoder(r.Body).Decode(&payload)
			rawPayload, _ := json.Marshal(payload)
			if strings.Contains(string(rawPayload), "Comment #37 (accepted)") {
				sawComment37.Store(true)
			}
			turn := atomic.AddInt32(&m.modelCalls, 1)
			var resp sseScriptedResponse
			switch turn {
			case 1:
				// Survey turn 1: request discussion page 2 with keyword "accepted".
				resp = sseScriptedResponse{
					toolCallID:   "call-disc-p2",
					toolName:     "read_discussion",
					toolArgs:     `{"number":12,"kind":"comments","page":2,"keyword":"accepted"}`,
					promptTokens: 1800,
					cachedTokens: 0,
					outputTokens: 40,
				}
			case 2:
				// Survey turn 2: summarize verified discussion requirement.
				resp = sseScriptedResponse{
					content:      "1. Purpose\nVerify lock.go against issue #12 comment #37 (accepted).\n2. Facts\nSet holds s.mu.Lock() before writeLocked.\n3. Open questions\nDoes every caller hold s.mu.Lock()?",
					promptTokens: 2150,
					cachedTokens: 1650,
					outputTokens: 55,
				}
			case 3:
				// Planner: produce 1 direction + assessment.
				resp = sseScriptedResponse{
					content:      `{"assessment":{"verdict":"approved","summary":"Verified lock.go against issue #12 comment #37.","direction":""},"directions":[{"name":"locking","focus":"check lock.go","questions":["does Set hold s.mu.Lock()?"]}]}`,
					promptTokens: 2250,
					cachedTokens: 2100,
					outputTokens: 60,
				}
			default:
				// Direction 1 reviewer.
				resp = sseScriptedResponse{
					content:      `{"findings":[]}`,
					promptTokens: 2250,
					cachedTokens: 2100,
					outputTokens: 20,
				}
			}
			llmMu.Lock()
			m.uncachedInput += resp.promptTokens - resp.cachedTokens
			m.cacheRead += resp.cachedTokens
			m.outputTokens += resp.outputTokens
			llmMu.Unlock()
			writeOpenAIChatSSE(w, resp)
		}))
		defer llmServer.Close()

		cfg := acceptanceLLMConfig(llmServer.URL, false, nil)
		cfg.Plan = "survey"
		ghClient := &gh.Client{BaseURL: ghServer.URL, HTTP: ghServer.Client(), User: "me"}
		execStart := time.Now()
		res, err := runner.PreparePRReview(t.Context(), runner.Deps{
			Config:      cfg,
			Ledger:      book,
			GitHub:      ghClient,
			Pool:        review.NewWorkerPool(2),
			Checkpoints: review.NewCheckpointStore(t.TempDir()),
		}, runner.PRRequest{
			Owner: "o", Repo: "r", Number: 7, ExpectedHead: repo.head,
		})
		m.execLatency = time.Since(execStart)
		if err != nil {
			t.Fatalf("long_discussion PreparePRReview failed: %v", err)
		}
		if !sawComment37.Load() {
			t.Fatal("model never received comment #37 from read_discussion page 2")
		}
		if res.Review.Usage.CacheRead != 5850 || res.Review.Usage.UncachedInput != 2600 || res.Review.Usage.Output != 175 {
			t.Fatalf("unexpected aggregated review usage: %+v", res.Review.Usage)
		}
		return m
	}()
	if longMetrics.modelCalls < 2 || longMetrics.cacheRead <= 0 || longMetrics.ghDiscussion < 2 {
		t.Fatalf("long_discussion metrics unexpected: %+v", longMetrics)
	}
	results = append(results, longMetrics)

	var table strings.Builder
	table.WriteString("\nScenario | GH Req (304/user/list/pr/cmts/perm/gql/disc/post) | Model Calls | Uncached In | Cache Read | Output | Cache Hit % | Poll Wait | Exec Latency\n")
	for _, r := range results {
		totalIn := r.uncachedInput + r.cacheRead
		hitPct := 0.0
		if totalIn > 0 {
			hitPct = float64(r.cacheRead) * 100 / float64(totalIn)
		}
		fmt.Fprintf(&table, "%-16s | %2d (%d/%d/%d/%d/%d/%d/%d/%d/%d) | %11d | %11d | %10d | %6d | %10.1f%% | %9s | %s\n",
			r.name, r.ghTotal, r.gh304, r.ghUser, r.ghList, r.ghPR, r.ghPRComments, r.ghPermission, r.ghGraphQL, r.ghDiscussion, r.ghReplyPost,
			r.modelCalls, r.uncachedInput, r.cacheRead, r.outputTokens, hitPct, r.waitLatency, r.execLatency.Round(time.Millisecond))
	}
	t.Log(table.String())
}
