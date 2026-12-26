package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/secret"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/store"
)

func TestExecuteReviewPoolFailoverAndHealthSkip(t *testing.T) {
	t.Cleanup(store.SetConfigDirForTest(t.TempDir()))
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	secret.UseMemoryForTest(t)
	llm.ResetPoolCursorsForTest()

	var primaryCalls, backupCalls atomic.Int32
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryCalls.Add(1)
		http.Error(w, `{"error":{"message":"upstream overloaded"}}`, http.StatusServiceUnavailable)
	}))
	defer primary.Close()

	backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backupCalls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"{\\\"findings\\\":[]}\"}}]}\n\ndata: [DONE]\n\n"))
	}))
	defer backup.Close()

	if err := secret.Set("primary", "sk-primary"); err != nil {
		t.Fatal(err)
	}
	if err := secret.Set("backup", "sk-backup"); err != nil {
		t.Fatal(err)
	}

	cfg := store.DefaultConfig()
	cfg.Providers = []store.ProviderConfig{
		{Name: "primary", Protocol: store.ProtocolOpenAIChat, BaseURL: primary.URL + "/v1"},
		{Name: "backup", Protocol: store.ProtocolOpenAIChat, BaseURL: backup.URL + "/v1"},
	}
	cfg.Pools = map[string]store.PoolConfig{
		"daily": {
			Strategy: store.PoolStrategyFailover,
			Models:   []string{"primary/deepseek-v4.1-flash", "backup/glm-5.3-flash"},
		},
	}

	// Empty diff input finishes review.Run cleanly after ClientForModel, so let's supply
	// a 1-file reviewed diff to force an actual LLM call against primary -> 503 -> failover to backup!
	parsedDiff, err := diff.Parse([]byte(`diff --git a/hello.go b/hello.go
new file mode 100644
index 0000000..1111111
--- /dev/null
+++ b/hello.go
@@ -0,0 +1,3 @@
+package hello
+
+func Add(a, b int) int { return a + b }
`))
	if err != nil {
		t.Fatal(err)
	}
	repoDir := t.TempDir()
	input := &source.ReviewInput{
		RepoDir: repoDir,
		MainDir: repoDir,
		Diff:    parsedDiff,
	}

	var failedModels []string
	var stderr bytes.Buffer
	res, err := ExecuteReview(context.Background(), cfg, ReviewOptions{
		Model:       "@daily",
		Plan:        "groups",
		ModelSource: "route feicraft",
		Stderr:      &stderr,
		OnFailover: func(failedModel string, err error) {
			failedModels = append(failedModels, failedModel)
		},
	}, input)
	if err != nil {
		t.Fatalf("ExecuteReview failover error: %v\nstderr:\n%s", err, stderr.String())
	}
	if primaryCalls.Load() == 0 {
		t.Fatal("expected primary endpoint to be attempted first")
	}
	if backupCalls.Load() == 0 {
		t.Fatal("expected backup endpoint to handle failover review")
	}
	if len(failedModels) != 1 || failedModels[0] != "primary/deepseek-v4.1-flash" {
		t.Fatalf("OnFailover = %v, want [primary/deepseek-v4.1-flash]", failedModels)
	}
	if res.Model != "backup/glm-5.3-flash" {
		t.Fatalf("res.Model = %q, want backup/glm-5.3-flash", res.Model)
	}
	if res.ModelSource != "route feicraft (@daily -> backup/glm-5.3-flash)" {
		t.Fatalf("res.ModelSource = %q", res.ModelSource)
	}
	if !strings.Contains(stderr.String(), "failing over to backup/glm-5.3-flash") {
		t.Fatalf("expected failover warning in stderr, got:\n%s", stderr.String())
	}

	// Second run when primary breaker is marked open: primary receives ZERO new requests!
	beforePrimary := primaryCalls.Load()
	cfg.Models = map[string]store.ModelSettings{"backup/glm-5.3-flash": {Effort: "medium"}}
	stderr.Reset()
	res2, err := ExecuteReview(context.Background(), cfg, ReviewOptions{
		Effort:       "high",
		EffortSource: "flag",
		Model:        "@daily",
		Plan:         "groups",
		ModelSource:  "route feicraft",
		Stderr:       &stderr,
		IsEndpointHealthy: func(model string) bool {
			return model != "primary/deepseek-v4.1-flash"
		},
	}, input)
	if err != nil {
		t.Fatalf("ExecuteReview with open primary breaker: %v", err)
	}
	if primaryCalls.Load() != beforePrimary {
		t.Fatalf("primary received %d calls while marked unhealthy, want 0 new calls", primaryCalls.Load()-beforePrimary)
	}
	if res2.Effort != "high" {
		t.Fatalf("explicit effort lost: %q", res2.Effort)
	}
	if res2.Model != "backup/glm-5.3-flash" {
		t.Fatalf("res2.Model = %q", res2.Model)
	}
}

func TestExecuteReviewOnFailoverAvoidsDoubleCountingTerminalCandidate(t *testing.T) {
	t.Cleanup(store.SetConfigDirForTest(t.TempDir()))
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	secret.UseMemoryForTest(t)
	llm.ResetPoolCursorsForTest()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "300")
		http.Error(w, `{"error":{"message":"rate limited"}}`, http.StatusTooManyRequests)
	}))
	defer srv.Close()
	if err := secret.Set("p1", "sk-1"); err != nil {
		t.Fatal(err)
	}
	if err := secret.Set("p2", "sk-2"); err != nil {
		t.Fatal(err)
	}

	parsedDiff, err := diff.Parse([]byte("diff --git a/a.go b/a.go\nnew file mode 100644\nindex 0000000..1111111\n--- /dev/null\n+++ b/a.go\n@@ -0,0 +1,2 @@\n+package a\n+var X = 1\n"))
	if err != nil {
		t.Fatal(err)
	}
	repoDir := t.TempDir()
	input := &source.ReviewInput{RepoDir: repoDir, MainDir: repoDir, Diff: parsedDiff}

	cfg := store.DefaultConfig()
	cfg.Providers = []store.ProviderConfig{
		{Name: "p1", Protocol: store.ProtocolOpenAIChat, BaseURL: srv.URL + "/v1"},
		{Name: "p2", Protocol: store.ProtocolOpenAIChat, BaseURL: srv.URL + "/v1"},
	}
	cfg.Pools = map[string]store.PoolConfig{
		"pair": {Strategy: store.PoolStrategyFailover, Models: []string{"p1/m1", "p2/m2"}},
	}

	// Single model: no failover happens, so OnFailover must not fire (caller records finishAttempt once).
	var singleFailovers []string
	res, err := ExecuteReview(context.Background(), cfg, ReviewOptions{
		Model:      "p1/m1",
		Plan:       "groups",
		OnFailover: func(m string, err error) { singleFailovers = append(singleFailovers, m) },
	}, input)
	if err == nil {
		t.Fatal("expected single model 429 error")
	}
	if res.Model != "p1/m1" || len(singleFailovers) != 0 {
		t.Fatalf("single model res.Model=%q OnFailover=%v, want p1/m1 and empty OnFailover", res.Model, singleFailovers)
	}

	// Pool where both fail: p1/m1 fails over to p2/m2 (OnFailover fires once for p1/m1),
	// while terminal p2/m2 is returned as res.Model without firing OnFailover.
	var poolFailovers []string
	res, err = ExecuteReview(context.Background(), cfg, ReviewOptions{
		Model:      "@pair",
		Plan:       "groups",
		OnFailover: func(m string, err error) { poolFailovers = append(poolFailovers, m) },
	}, input)
	if err == nil {
		t.Fatal("expected pool exhaustion 429 error")
	}
	if res.Model != "p2/m2" {
		t.Fatalf("pool terminal res.Model = %q, want p2/m2", res.Model)
	}
	if len(poolFailovers) != 1 || poolFailovers[0] != "p1/m1" {
		t.Fatalf("pool OnFailover = %v, want [p1/m1] only", poolFailovers)
	}

	// A sorted pool still contains the cooled member at the end. Losing the
	// only healthy member must not route to that cooled member.
	poolFailovers = nil
	res, err = ExecuteReview(t.Context(), cfg, ReviewOptions{
		Model: "@pair", Plan: "groups",
		IsEndpointHealthy: func(m string) bool { return m == "p2/m2" },
		OnFailover:        func(m string, err error) { poolFailovers = append(poolFailovers, m) },
	}, input)
	if err == nil || res.Model != "p2/m2" || len(poolFailovers) != 0 {
		t.Fatalf("cooled primary was reconsidered: model=%q, failovers=%v, err=%v", res.Model, poolFailovers, err)
	}
}

func TestPreparePRReviewRecordsSelectedMemberEffort(t *testing.T) {
	t.Cleanup(store.SetConfigDirForTest(t.TempDir()))
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	secret.UseMemoryForTest(t)
	llm.ResetPoolCursorsForTest()
	_, base, head := setupReviewPRRepo(t)
	var primary, backup atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/r/pulls/7":
			fmt.Fprintf(w, `{"number":7,"state":"open","user":{"login":"reviewer"},"head":{"sha":%q},"base":{"repo":{"full_name":"o/r"},"sha":%q,"ref":"main"}}`, head, base)
		case "/v1/chat/completions":
			var payload struct {
				Model  string `json:"model"`
				Effort string `json:"reasoning_effort"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Error(err)
			}
			if payload.Model == "primary" {
				primary.Add(1)
				if payload.Effort != "low" {
					t.Errorf("primary effort: %q", payload.Effort)
				}
				http.Error(w, "unavailable", http.StatusBadRequest)
				return
			}
			backup.Add(1)
			if payload.Model != "backup" || payload.Effort != "medium" {
				t.Errorf("unexpected backup request: %+v", payload)
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"{\"findings\":[]}"}}]}`)
			fmt.Fprint(w, "\ndata: [DONE]\n\n")
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	cfg := store.DefaultConfig()
	cfg.Repos = []store.RepoConfig{{Name: "o/r"}}
	cfg.Providers = []store.ProviderConfig{{Name: "test", Protocol: store.ProtocolOpenAIChat, BaseURL: server.URL + "/v1"}}
	cfg.Model, cfg.Effort, cfg.Plan = "@daily", "high", "groups"
	cfg.Pools = map[string]store.PoolConfig{"daily": {Strategy: store.PoolStrategyFailover, Models: []string{"test/primary", "test/backup"}}}
	cfg.Models = map[string]store.ModelSettings{"test/primary": {Effort: "low"}, "test/backup": {Effort: "medium"}}
	db := openBookLedger(t)
	result, err := reviewPRForTest(t.Context(), Deps{Config: cfg, Ledger: db, GitHub: &gh.Client{BaseURL: server.URL, HTTP: server.Client()}}, PRRequest{Owner: "o", Repo: "r", Number: 7})
	if err != nil {
		t.Fatal(err)
	}
	draft, err := db.LoadDraft(result.Draft.ID)
	if err != nil {
		t.Fatal(err)
	}
	if primary.Load() == 0 || backup.Load() == 0 {
		t.Fatalf("expected failover: %d / %d calls", primary.Load(), backup.Load())
	}
	if draft.Model != "test/backup" || draft.Effort != "medium" || result.Effort != "medium" || result.Review.Effort != "medium" {
		t.Fatalf("actual backup requested medium, got draft %s %s and result effort %q", draft.Model, draft.Effort, result.Effort)
	}
}

func TestPreparePRReviewAppliesWhoRouteModelAndEffort(t *testing.T) {
	t.Cleanup(store.SetConfigDirForTest(t.TempDir()))
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	secret.UseMemoryForTest(t)
	_, base, head := setupReviewPRRepo(t)
	var seenModel, seenEffort string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/r/pulls/7":
			fmt.Fprintf(w, `{"number":7,"state":"open","user":{"login":"alice"},"author_association":"CONTRIBUTOR","requested_reviewers":[{"login":"bot-me"}],"head":{"sha":%q},"base":{"repo":{"full_name":"o/r"},"sha":%q,"ref":"main"}}`, head, base)
		case "/v1/chat/completions":
			var payload struct {
				Model  string `json:"model"`
				Effort string `json:"reasoning_effort"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Error(err)
			}
			seenModel, seenEffort = payload.Model, payload.Effort
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"{\"findings\":[]}"}}]}`)
			fmt.Fprint(w, "\ndata: [DONE]\n\n")
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	cfg := store.DefaultConfig()
	cfg.Providers = []store.ProviderConfig{{Name: "test", Protocol: store.ProtocolOpenAIChat, BaseURL: server.URL + "/v1"}}
	cfg.Model, cfg.Effort = "test/fallback", "low"
	cfg.Routes = []store.RouteConfig{
		{Name: "requested-high", Who: []string{store.RouteWhoRequested}, Action: store.RouteActionReview, Model: "test/req-model", Effort: "high"},
	}
	db := openBookLedger(t)
	result, err := reviewPRForTest(t.Context(), Deps{Config: cfg, Ledger: db, GitHub: &gh.Client{BaseURL: server.URL, HTTP: server.Client()}}, PRRequest{
		Owner: "o", Repo: "r", Number: 7, Me: "bot-me",
	})
	if err != nil {
		t.Fatal(err)
	}
	if seenModel != "req-model" || seenEffort != "high" || result.Model != "test/req-model" || result.Effort != "high" {
		t.Fatalf("who:requested route model/effort ignored: seen=(%q,%q) result=(%q,%q)", seenModel, seenEffort, result.Model, result.Effort)
	}
}

func TestPreparePRReviewIgnoresUntrackedPostedDraftAndVerifiesIdentity(t *testing.T) {
	t.Cleanup(store.SetConfigDirForTest(t.TempDir()))
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	secret.UseMemoryForTest(t)
	_, base, head := setupReviewPRRepo(t)
	var seenModels []string
	var userCalls atomic.Int32
	var authorIsBot atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			userCalls.Add(1)
			fmt.Fprint(w, `{"login":"verified-bot"}`)
		case "/repos/o/r/pulls/7":
			if authorIsBot.Load() {
				fmt.Fprintf(w, `{"number":7,"state":"open","user":{"login":"verified-bot"},"author_association":"OWNER","requested_reviewers":[],"head":{"sha":%q},"base":{"repo":{"full_name":"o/r"},"sha":%q,"ref":"main"}}`, head, base)
				return
			}
			fmt.Fprintf(w, `{"number":7,"state":"open","user":{"login":"alice"},"author_association":"CONTRIBUTOR","requested_reviewers":[],"head":{"sha":%q},"base":{"repo":{"full_name":"o/r"},"sha":%q,"ref":"main"}}`, head, base)
		case "/v1/chat/completions":
			var payload struct {
				Model string `json:"model"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Error(err)
			}
			seenModels = append(seenModels, payload.Model)
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"{\"findings\":[]}"}}]}`)
			fmt.Fprint(w, "\ndata: [DONE]\n\n")
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	cfg := store.DefaultConfig()
	cfg.Providers = []store.ProviderConfig{{Name: "test", Protocol: store.ProtocolOpenAIChat, BaseURL: server.URL + "/v1"}}
	cfg.Model = "test/fallback"
	cfg.Routes = []store.RouteConfig{
		{Name: "req", Who: []string{store.RouteWhoRequested}, Action: store.RouteActionReview, Model: "test/req-model"},
		{Name: "mine", Who: []string{store.RouteWhoMe}, Action: store.RouteActionReview, Model: "test/me-model"},
	}

	// 1. Save a posted draft WITHOUT Tracked=true (simulating manual margo pr + margo post).
	db := openBookLedger(t)
	d := &store.Draft{
		Owner:   "o",
		Repo:    "r",
		Number:  7,
		HeadSHA: head,
	}
	if err := db.SaveDraft(d); err != nil {
		t.Fatal(err)
	}
	if err := db.MarkDraftPosted(d.ID, store.PostRecord{ReviewID: 123}); err != nil {
		t.Fatal(err)
	}
	res1, err := reviewPRForTest(t.Context(), Deps{Config: cfg, Ledger: db, GitHub: &gh.Client{BaseURL: server.URL, HTTP: server.Client()}}, PRRequest{
		Owner: "o", Repo: "r", Number: 7, Me: "verified-bot",
	})
	if err != nil {
		t.Fatal(err)
	}
	if res1.Model != "test/fallback" {
		t.Fatalf("untracked posted draft falsely matched who:requested rule: model=%q", res1.Model)
	}

	// 2. When github.user and req.Me are both empty, PreparePRReview resolves
	// identity via client.VerifyIdentity so who:me routes still match.
	authorIsBot.Store(true)
	res2, err := reviewPRForTest(t.Context(), Deps{Config: cfg, Ledger: openBookLedger(t), GitHub: &gh.Client{BaseURL: server.URL, HTTP: server.Client()}}, PRRequest{
		Owner: "o", Repo: "r", Number: 7,
	})
	if err != nil {
		t.Fatal(err)
	}
	if userCalls.Load() == 0 || res2.Model != "test/me-model" {
		t.Fatalf("empty github.user failed VerifyIdentity resolution: userCalls=%d model=%q", userCalls.Load(), res2.Model)
	}
}
