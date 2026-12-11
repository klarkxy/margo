package runner

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/klarkxy/margo/internal/diff"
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
	stderr.Reset()
	res2, err := ExecuteReview(context.Background(), cfg, ReviewOptions{
		Model:       "@daily",
		Plan:        "groups",
		ModelSource: "route feicraft",
		Stderr:      &stderr,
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
	if res2.Model != "backup/glm-5.3-flash" {
		t.Fatalf("res2.Model = %q", res2.Model)
	}
}
