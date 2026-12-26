package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/secret"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/store"
)

func multiFileSurveyInput(t *testing.T) *source.ReviewInput {
	t.Helper()
	var patch strings.Builder
	for i := 1; i <= 5; i++ {
		name := fmt.Sprintf("pkg/file%d.go", i)
		fmt.Fprintf(&patch, "diff --git a/%s b/%s\nnew file mode 100644\nindex 0000000..1111111\n--- /dev/null\n+++ b/%s\n@@ -0,0 +1,20 @@\n+package pkg\n", name, name, name)
		for line := 2; line <= 20; line++ {
			fmt.Fprintf(&patch, "+var V%d_%d = %d\n", i, line, line)
		}
	}
	parsed, err := diff.Parse([]byte(patch.String()))
	if err != nil {
		t.Fatal(err)
	}
	repoDir := t.TempDir()
	return &source.ReviewInput{
		RepoDir: repoDir,
		MainDir: repoDir,
		Diff:    parsed,
	}
}

func writeAnthropicTextSSE(w http.ResponseWriter, thinking, sig, text string, inputTokens, outputTokens int) {
	w.Header().Set("Content-Type", "text/event-stream")
	var b strings.Builder
	fmt.Fprintf(&b, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":%d,\"output_tokens\":0}}}\n\n", inputTokens)
	idx := 0
	if thinking != "" {
		fmt.Fprintf(&b, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":%d,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\"}}\n\n", idx)
		tJSON, _ := json.Marshal(thinking)
		fmt.Fprintf(&b, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":%d,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":%s}}\n\n", idx, tJSON)
		sJSON, _ := json.Marshal(sig)
		fmt.Fprintf(&b, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":%d,\"delta\":{\"type\":\"signature_delta\",\"signature\":%s}}\n\n", idx, sJSON)
		fmt.Fprintf(&b, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":%d}\n\n", idx)
		idx++
	}
	fmt.Fprintf(&b, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":%d,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n", idx)
	txtJSON, _ := json.Marshal(text)
	fmt.Fprintf(&b, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":%d,\"delta\":{\"type\":\"text_delta\",\"text\":%s}}\n\n", idx, txtJSON)
	fmt.Fprintf(&b, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":%d}\n\n", idx)
	fmt.Fprintf(&b, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":%d}}\n\n", outputTokens)
	b.WriteString("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	_, _ = io.WriteString(w, b.String())
}

func writeOpenAIChatTextSSE(w http.ResponseWriter, text string, promptTokens, completionTokens int) {
	w.Header().Set("Content-Type", "text/event-stream")
	txtJSON, _ := json.Marshal(text)
	payload := fmt.Sprintf(
		"data: {\"choices\":[{\"delta\":{\"content\":%s},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":%d,\"completion_tokens\":%d}}\n\ndata: [DONE]\n\n",
		txtJSON, promptTokens, completionTokens,
	)
	_, _ = io.WriteString(w, payload)
}

func TestExecuteReviewPoolPartialStageFailoverResumesAndAccumulatesUsage(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	t.Cleanup(store.SetConfigDirForTest(t.TempDir()))
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	secret.UseMemoryForTest(t)
	llm.ResetPoolCursorsForTest()

	cpDir := t.TempDir()
	cpStore := review.NewCheckpointStore(cpDir)

	var mu sync.Mutex
	primaryStages := map[string]int{}
	backupStages := map[string]int{}
	var backupSawThinking bool

	classifyPrompt := func(body string) string {
		switch {
		case strings.Contains(body, "plan the review"):
			return "planner"
		case strings.Contains(body, "review direction 1"):
			return "d1"
		case strings.Contains(body, "review direction 2"):
			return "d2"
		default:
			return "survey"
		}
	}

	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			http.NotFound(w, r)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		stage := classifyPrompt(body)
		mu.Lock()
		primaryStages[stage]++
		mu.Unlock()

		switch stage {
		case "survey":
			writeAnthropicTextSSE(w, "anthropic-thinking", "sig-abc", "architectural survey summary", 100, 25)
		case "planner":
			writeAnthropicTextSSE(w, "", "", `{"directions":[{"name":"data flow","focus":"check v1","questions":["q1?"]},{"name":"bounds","focus":"check v2","questions":["q2?"]}]}`, 80, 20)
		case "d1":
			writeAnthropicTextSSE(w, "", "", `{"findings":[{"kind":"bug","severity":"error","path":"pkg/file1.go","start_line":2,"end_line":2,"title":"primary bug","scenario":"bad v1","evidence":[]}]}`, 90, 30)
		case "d2":
			http.Error(w, `{"type":"error","error":{"type":"overloaded_error","message":"overloaded"}}`, http.StatusServiceUnavailable)
		}
	}))
	defer primary.Close()

	backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			http.NotFound(w, r)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		stage := classifyPrompt(body)
		mu.Lock()
		backupStages[stage]++
		if strings.Contains(body, "anthropic-thinking") || strings.Contains(body, "sig-abc") {
			backupSawThinking = true
		}
		mu.Unlock()

		switch stage {
		case "d2":
			writeOpenAIChatTextSSE(w, `{"findings":[{"kind":"security","severity":"warning","path":"pkg/file2.go","start_line":3,"end_line":3,"title":"backup sec","scenario":"bad v2","evidence":[]}]}`, 70, 15)
		default:
			http.Error(w, "unexpected stage on backup: "+stage, http.StatusInternalServerError)
		}
	}))
	defer backup.Close()

	if err := secret.Set("primary", "sk-primary"); err != nil {
		t.Fatal(err)
	}
	if err := secret.Set("backup", "sk-backup"); err != nil {
		t.Fatal(err)
	}

	disableFilter := false
	cfg := store.DefaultConfig()
	cfg.Concurrency = 1
	cfg.ConservativeFilter = &disableFilter
	cfg.Providers = []store.ProviderConfig{
		{Name: "primary", Protocol: store.ProtocolAnthropic, BaseURL: primary.URL + "/v1"},
		{Name: "backup", Protocol: store.ProtocolOpenAIChat, BaseURL: backup.URL + "/v1"},
	}
	cfg.Pools = map[string]store.PoolConfig{
		"resilient": {
			Strategy: store.PoolStrategyFailover,
			Models:   []string{"primary/claude-sonnet-4-5", "backup/gpt-4.1"},
		},
	}

	input := multiFileSurveyInput(t)
	var failedModels []string
	var stderr bytes.Buffer
	res, err := ExecuteReview(context.Background(), cfg, ReviewOptions{
		Model:       "@resilient",
		Plan:        "survey",
		Checkpoints: cpStore,
		Stderr:      &stderr,
		OnFailover: func(failedModel string, err error) {
			failedModels = append(failedModels, failedModel)
		},
	}, input)
	if err != nil {
		t.Fatalf("ExecuteReview partial failover failed: %v\nstderr:\n%s", err, stderr.String())
	}

	mu.Lock()
	defer mu.Unlock()
	if primaryStages["survey"] != 1 || primaryStages["planner"] != 1 || primaryStages["d1"] != 1 {
		t.Fatalf("primary stages = %+v, want survey=1 planner=1 d1=1", primaryStages)
	}
	if backupStages["survey"] != 0 || backupStages["planner"] != 0 || backupStages["d1"] != 0 || backupStages["d2"] != 1 {
		t.Fatalf("backup stages = %+v, want only d2=1 (completed stages reused from checkpoint)", backupStages)
	}
	if backupSawThinking {
		t.Fatal("foreign Anthropic thinking block leaked into OpenAI backup request")
	}
	if len(failedModels) != 1 || failedModels[0] != "primary/claude-sonnet-4-5" {
		t.Fatalf("failedModels = %v, want [primary/claude-sonnet-4-5]", failedModels)
	}
	if len(res.Findings) != 2 {
		t.Fatalf("expected 2 merged findings (d1 from primary + d2 from backup), got %+v", res.Findings)
	}
	// Primary spent (100+25) + (80+20) + (90+30) = 345 tokens; Backup spent (70+15) = 85 tokens; cumulative = 430.
	if res.Usage.Total() != 430 {
		t.Fatalf("cumulative usage across pool failover = %d, want 430 (primary 345 + backup 85)", res.Usage.Total())
	}
	entries, _ := os.ReadDir(cpDir)
	if len(entries) != 0 {
		t.Fatalf("expected checkpoint cleaned up after completion, got %d files", len(entries))
	}
}

func TestExecuteReviewFreshPurgesFirstRunningCandidateAndPreservesLaterFailover(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	t.Cleanup(store.SetConfigDirForTest(t.TempDir()))
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	secret.UseMemoryForTest(t)
	llm.ResetPoolCursorsForTest()
	t.Setenv("MARGO_UNSET_TEST_KEY", "")

	cpDir := t.TempDir()
	cpStore := review.NewCheckpointStore(cpDir)
	input := multiFileSurveyInput(t)

	var mu sync.Mutex
	seedSurvey := 0
	// Seed a partial checkpoint on disk (survey succeeds, planner fails with non-retried failover-eligible HTTP error).
	seedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			http.NotFound(w, r)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		if strings.Contains(string(raw), "plan the review") {
			http.Error(w, `{"error":{"message":"quota exceeded"}}`, http.StatusPaymentRequired)
			return
		}
		mu.Lock()
		seedSurvey++
		mu.Unlock()
		writeOpenAIChatTextSSE(w, "stale survey text", 20, 10)
	}))
	defer seedSrv.Close()

	if err := secret.Set("seed", "sk-seed"); err != nil {
		t.Fatal(err)
	}
	seedCfg := store.DefaultConfig()
	seedCfg.Providers = []store.ProviderConfig{{Name: "seed", Protocol: store.ProtocolOpenAIChat, BaseURL: seedSrv.URL + "/v1"}}
	_, _ = ExecuteReview(context.Background(), seedCfg, ReviewOptions{
		Model:            "seed/m1",
		Plan:             "survey",
		Checkpoints:      cpStore,
		RetriesRemaining: 1,
	}, input)
	entries, _ := os.ReadDir(cpDir)
	if len(entries) != 1 {
		t.Fatalf("expected 1 seeded checkpoint file, got %d", len(entries))
	}

	// Run ExecuteReview with Fresh: true across a 3-model pool:
	// - Candidate 0 (unconfigured/m0) fails ClientForModel before review.Run is ever called.
	// - Candidate 1 (p1/m1) is the FIRST candidate to enter review.Run: it MUST purge the stale checkpoint and re-run survey, then fail planner with 402.
	// - Candidate 2 (p2/m2) MUST NOT purge Candidate 1's new survey checkpoint!
	primarySurvey := 0
	backupSurvey := 0
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			http.NotFound(w, r)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		if strings.Contains(string(raw), "plan the review") {
			http.Error(w, `{"error":{"message":"quota exceeded"}}`, http.StatusPaymentRequired)
			return
		}
		mu.Lock()
		primarySurvey++
		mu.Unlock()
		writeOpenAIChatTextSSE(w, "fresh primary survey", 30, 10)
	}))
	defer primary.Close()

	backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			http.NotFound(w, r)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		switch {
		case strings.Contains(body, "plan the review"):
			writeOpenAIChatTextSSE(w, `{"directions":[{"name":"only","focus":"f","questions":["q?"]}]}`, 20, 10)
		case strings.Contains(body, "review direction 1"):
			writeOpenAIChatTextSSE(w, `{"findings":[]}`, 20, 10)
		default:
			mu.Lock()
			backupSurvey++
			mu.Unlock()
			writeOpenAIChatTextSSE(w, "unexpected backup survey", 20, 10)
		}
	}))
	defer backup.Close()

	_ = secret.Set("p1", "sk-1")
	_ = secret.Set("p2", "sk-2")
	cfg := store.DefaultConfig()
	cfg.Providers = []store.ProviderConfig{
		{Name: "unconfigured", Protocol: store.ProtocolOpenAIChat, BaseURL: "https://missing.example/v1", APIKeyEnv: "MARGO_UNSET_TEST_KEY"},
		{Name: "p1", Protocol: store.ProtocolOpenAIChat, BaseURL: primary.URL + "/v1"},
		{Name: "p2", Protocol: store.ProtocolOpenAIChat, BaseURL: backup.URL + "/v1"},
	}
	cfg.Pools = map[string]store.PoolConfig{
		"freshpool": {
			Strategy: store.PoolStrategyFailover,
			Models:   []string{"unconfigured/m0", "p1/m1", "p2/m2"},
		},
	}

	if _, err := ExecuteReview(context.Background(), cfg, ReviewOptions{
		Model:       "@freshpool",
		Plan:        "survey",
		Checkpoints: cpStore,
		Fresh:       true,
	}, input); err != nil {
		t.Fatalf("ExecuteReview with Fresh:true failed: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if primarySurvey != 1 || backupSurvey != 0 {
		t.Fatalf("primarySurvey=%d backupSurvey=%d, want 1 and 0 (Fresh purges first running candidate and preserves later failover)", primarySurvey, backupSurvey)
	}
}

func TestMalformedPlannerStreamCannotBecomeGenericReview(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch {
		case bytes.Contains(body, []byte("# Next task: plan the review")):
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {broken\n\n")
		case bytes.Contains(body, []byte("# Next task: review direction 1")):
			t.Error("a damaged provider stream triggered a generic reviewer")
			writeOpenAIChatTextSSE(w, `{"findings":[]}`, 10, 2)
		default:
			writeOpenAIChatTextSSE(w, "Survey facts.", 10, 2)
		}
	}))
	defer server.Close()
	client := &llm.Client{Provider: llm.Provider{BaseURL: server.URL, Protocol: llm.ProtocolOpenAIChat, APIKey: "test-key"}}
	res, err := review.Run(t.Context(), review.Options{Client: client, Model: "fake", Plan: "survey", Input: multiFileSurveyInput(t)})
	var protocol *llm.StreamProtocolError
	if !errors.As(err, &protocol) || !llm.IsFailoverEligibleError(err) || res.Coverage == nil || res.Coverage.RunFailure == nil || res.Coverage.RunFailure.Classification != store.FailureProvider {
		t.Fatalf("damaged planner response: err=%v, coverage=%+v", err, res.Coverage)
	}
}

func TestMagpiePlannerProbeCannotFallBackToGenericReview(t *testing.T) {
	for _, tc := range []struct {
		name      string
		status    int
		body      string
		transient bool
	}{
		{"unavailable", http.StatusServiceUnavailable, "untrusted response", true},
		{"malformed", http.StatusOK, "{broken", false},
		{"wrong gateway", http.StatusOK, `{"name":"other","instance_id":"local"}`, false},
		{"wrong instance", http.StatusOK, `{"name":"magpie","instance_id":"impostor"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var probes, posts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/hello" {
					if r.Method != http.MethodGet || r.Header.Get("Authorization") != "" || r.Header.Get("x-api-key") != "" {
						t.Error("the identity probe must be an unauthenticated GET")
					}
					if probes.Add(1) == 2 {
						// A long backoff makes the final provider error deterministic.
						w.Header().Set("Retry-After", "120")
						w.WriteHeader(tc.status)
						_, _ = io.WriteString(w, tc.body)
						return
					}
					_, _ = io.WriteString(w, `{"name":"magpie","instance_id":"local"}`)
					return
				}
				if posts.Add(1) == 1 {
					writeOpenAIChatTextSSE(w, "Survey facts.", 10, 2)
				} else {
					writeOpenAIChatTextSSE(w, `{"findings":[]}`, 10, 2)
				}
			}))
			defer server.Close()
			client := &llm.Client{Provider: llm.Provider{Name: store.LocalMagpieProviderName, BaseURL: server.URL, InstanceID: "local", Protocol: llm.ProtocolOpenAIChat, APIKey: "test-key"}}
			res, err := review.Run(t.Context(), review.Options{Client: client, Model: "fake", Plan: "survey", Input: multiFileSurveyInput(t)})
			if err == nil || probes.Load() != 2 || posts.Load() != 1 || res.Coverage == nil || res.Coverage.RunFailure == nil || res.Coverage.RunFailure.Classification != store.FailureProvider {
				t.Fatalf("unexpected planner fallback: probes=%d posts=%d err=%v coverage=%+v", probes.Load(), posts.Load(), err, res.Coverage)
			}
			var httpErr *llm.HTTPError
			if tc.transient {
				if !errors.As(err, &httpErr) || httpErr.StatusCode != tc.status || httpErr.RetryAfter != 120*time.Second {
					t.Fatalf("lost probe status or Retry-After: %v", err)
				}
			} else if !errors.As(err, new(*llm.MagpieIdentityError)) {
				t.Fatalf("missing identity refusal: %v", err)
			}
			if llm.IsTransientError(err) != tc.transient || llm.IsFailoverEligibleError(err) != tc.transient || strings.Contains(err.Error(), tc.body) {
				t.Fatalf("unexpected probe classification or leaked response: %v", err)
			}
		})
	}
}
