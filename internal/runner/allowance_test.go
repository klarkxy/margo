package runner

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/store"
)

func TestAllowanceStopsReplayAndOnlyFailsOverWithinSelectedPool(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	t.Setenv("ALLOWANCE_TEST_KEY", "test-key")
	var primary, backup atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		switch r.URL.Path {
		case "/primary/v1/chat/completions":
			primary.Add(1)
			w.Header().Set("Retry-After-Ms", "1")
			http.Error(w, `{"error":{"code":"usage_limit_reached","message":"ChatGPT: The usage limit has been reached"}}`, http.StatusTooManyRequests)
		case "/backup/v1/chat/completions":
			backup.Add(1)
			writeChatContent(w, `{"findings":[]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	cfg := store.DefaultConfig()
	for _, name := range []string{"primary", "backup"} {
		cfg.Providers = append(cfg.Providers, store.ProviderConfig{
			Name: name, Protocol: store.ProtocolOpenAIChat, BaseURL: server.URL + "/" + name, APIKeyEnv: "ALLOWANCE_TEST_KEY",
		})
	}
	cfg.Pools = map[string]store.PoolConfig{"daily": {Strategy: store.PoolStrategyFailover, Models: []string{"primary/m", "backup/m"}}}
	checkQuota := func(err error) {
		t.Helper()
		var status *llm.HTTPError
		if !errors.As(err, &status) || !status.IsQuotaExhausted() || llm.IsTransientError(err) {
			t.Fatalf("lost quota error: %v", err)
		}
	}
	var failovers int
	opts := ReviewOptions{
		Model: "primary/m", Plan: "survey", RetriesRemaining: 3,
		OnFailover: func(name string, err error) {
			failovers++
			if name != "primary/m" {
				t.Fatalf("wrong endpoint reported: %s", name)
			}
			checkQuota(err)
		},
	}
	_, err := ExecuteReview(t.Context(), cfg, opts, multiFileSurveyInput(t))
	checkQuota(err)
	if primary.Load() != 1 || backup.Load() != 0 || failovers != 0 {
		t.Fatalf("direct selection: primary=%d backup=%d failovers=%d", primary.Load(), backup.Load(), failovers)
	}
	opts.Model = "@daily"
	result, err := ExecuteReview(t.Context(), cfg, opts, multiFileSurveyInput(t))
	if err != nil || result.Model != "backup/m" || primary.Load() != 2 || backup.Load() == 0 || failovers != 1 {
		t.Fatalf("pool result=%s err=%v primary=%d backup=%d failovers=%d", result.Model, err, primary.Load(), backup.Load(), failovers)
	}
}
