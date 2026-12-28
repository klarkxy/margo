package runner

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/secret"
	"github.com/klarkxy/margo/internal/store"
)

func TestExecuteReviewAutoRestartsFailedDirectionAndOuterRetryReusesCompleted(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	t.Cleanup(store.SetConfigDirForTest(t.TempDir()))
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	secret.UseMemoryForTest(t)
	t.Cleanup(review.SetWorkerRetryDelaysForTest([]time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}))

	cpStore := review.NewCheckpointStore(t.TempDir())
	var d1Starts, d2Starts atomic.Int32
	var failD2Forever atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			http.NotFound(w, r)
			return
		}
		text := lastUserText(r)
		switch {
		case strings.Contains(text, "plan the review"):
			writeChatContent(w, `{"directions":[{"name":"first","focus":"check a","questions":["q1?"]},{"name":"second","focus":"check b","questions":["q2?"]}]}`)
		case strings.Contains(text, "review direction 1"):
			d1Starts.Add(1)
			writeChatContent(w, `{"findings":[{"kind":"bug","severity":"error","path":"pkg/file1.go","start_line":2,"end_line":2,"title":"d1 finding","scenario":"s1","evidence":[]}]}`)
		case strings.Contains(text, "review direction 2"):
			n := d2Starts.Add(1)
			if failD2Forever.Load() || n <= 3 {
				// Return invalid JSON on the first 3 worker starts (initial + 2 retries);
				// format-repair turns hit the default branch and also return non-JSON,
				// causing each worker attempt to fail cleanly without slow HTTP backoff.
				writeChatContent(w, `not json`)
				return
			}
			writeChatContent(w, `{"findings":[{"kind":"bug","severity":"warning","path":"pkg/file2.go","start_line":2,"end_line":2,"title":"d2 finding","scenario":"s2","evidence":[]}]}`)
		default:
			writeChatContent(w, "survey overview")
		}
	}))
	defer srv.Close()
	if err := secret.Set("primary", "sk-primary"); err != nil {
		t.Fatal(err)
	}

	disableFilter := false
	cfg := store.DefaultConfig()
	cfg.ConservativeFilter = &disableFilter
	cfg.Providers = []store.ProviderConfig{
		{Name: "primary", Protocol: store.ProtocolOpenAIChat, BaseURL: srv.URL + "/v1"},
	}

	// Case 1: Single-model ExecuteReview automatically restarts failed d2 up to 3 times in-pass and completes in one pass.
	input := multiFileSurveyInput(t)
	res, err := ExecuteReview(context.Background(), cfg, ReviewOptions{
		Model:       "primary/deepseek-v4.1-flash",
		Plan:        "survey",
		Checkpoints: cpStore,
	}, input)
	if err != nil {
		t.Fatalf("ExecuteReview failed despite in-pass worker retry: %v", err)
	}
	if len(res.Findings) != 2 || len(res.IncompleteDirections) != 0 {
		t.Fatalf("findings=%+v incomplete=%v", res.Findings, res.IncompleteDirections)
	}
	if d1Starts.Load() != 1 || d2Starts.Load() != 4 {
		t.Fatalf("starts d1=%d d2=%d, want d1=1 d2=4 (initial + 3 in-pass retries)", d1Starts.Load(), d2Starts.Load())
	}

	// Case 2: When d2 exhausts all 3 in-pass retries, outer retry reuses d1 and runs only d2.
	d1Starts.Store(0)
	d2Starts.Store(0)
	failD2Forever.Store(true)
	cpStore2 := review.NewCheckpointStore(t.TempDir())
	_, err = ExecuteReview(context.Background(), cfg, ReviewOptions{
		Model:            "primary/deepseek-v4.1-flash",
		Plan:             "survey",
		Checkpoints:      cpStore2,
		RetriesRemaining: 1,
	}, input)
	if err == nil {
		t.Fatal("expected error after d2 exhausted all 3 in-pass retries")
	}
	if d1Starts.Load() != 1 {
		t.Fatalf("pass 1 d1Starts = %d, want 1", d1Starts.Load())
	}
	if d2Starts.Load() != 4 {
		t.Fatalf("pass 1 d2Starts = %d, want 4 (1 initial + 3 in-pass retries)", d2Starts.Load())
	}

	// Outer retry: d1 MUST be reused from checkpoint (0 new starts), only d2 runs.
	failD2Forever.Store(false)
	d2Starts.Store(3) // Immediately return valid JSON on first start.
	res2, err := ExecuteReview(context.Background(), cfg, ReviewOptions{
		Model:            "primary/deepseek-v4.1-flash",
		Plan:             "survey",
		Checkpoints:      cpStore2,
		RetriesRemaining: 0,
	}, input)
	if err != nil {
		t.Fatalf("outer retry failed: %v", err)
	}
	if d1Starts.Load() != 1 {
		t.Fatalf("outer retry re-ran completed d1: d1Starts = %d, want 1", d1Starts.Load())
	}
	if len(res2.Findings) != 2 || res2.Coverage == nil || res2.Coverage.ReusedDirections != 1 {
		t.Fatalf("outer retry did not reuse d1: findings=%+v coverage=%+v", res2.Findings, res2.Coverage)
	}
}
