package review

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/store"
)

func TestAutoAstraAllowancePreservesReviewPrefixAndCoverage(t *testing.T) {
	const model = "auto/gpt-6.3-astra"
	reset := time.Now().UTC().Add(2 * time.Hour).Truncate(time.Minute)
	type prefix struct{ system, tools, context, key string }
	var mu sync.Mutex
	var first prefix
	var calls, secondDirection int
	var recovered bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" && r.URL.Path == "/api/hello" {
			fmt.Fprint(w, `{"name":"magpie","instance_id":"mock"}`)
			return
		}
		if r.Method != "POST" || r.URL.Path != "/v1/responses" {
			http.NotFound(w, r)
			return
		}
		var req struct {
			Model, Instructions string
			Tools               json.RawMessage
			Input               []json.RawMessage
			Key                 string `json:"prompt_cache_key"`
			Reasoning           struct{ Effort string }
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Input) < 2 {
			t.Errorf("missing shared message: %v", err)
			http.Error(w, "bad input", 400)
			return
		}
		var shared struct {
			Role    string
			Content []struct{ Text string }
		}
		if err := json.Unmarshal(req.Input[0], &shared); err != nil || shared.Role != "user" || len(shared.Content) != 2 || shared.Content[0].Text == "" || shared.Content[1].Text == "" {
			t.Error("repository and change must precede the separate task message")
		}
		mu.Lock()
		defer mu.Unlock()
		got := prefix{req.Instructions, string(req.Tools), string(req.Input[0]), req.Key}
		if calls == 0 {
			first = got
		}
		calls++
		if got != first || got.system == "" || got.tools == "" || got.key == "" || req.Model != model || req.Reasoning.Effort != "medium" {
			t.Errorf("request %d changed the shared prefix, cache key, model or effort (%q)", calls, req.Reasoning.Effort)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		task := string(req.Input[len(req.Input)-1])
		reply := `{"findings":[]}`
		switch {
		case strings.Contains(task, "survey the change"):
			reply = "Survey facts."
		case strings.Contains(task, "plan the review"):
			reply = strings.Replace(directionsJSON(2), "{", `{"assessment":{"verdict":"approved","summary":"ok","direction":""},`, 1)
		case strings.Contains(task, "review direction 2"):
			secondDirection++
			if !recovered {
				fmt.Fprintf(w, "data: "+`{"type":"response.failed","response":{"error":{"code":"usage_limit_reached","message":"out of its allowance: not asked again before %s"}}}`+"\n\n", reset.Format("Jan 2 15:04 UTC"))
				return
			}
		case strings.Contains(task, "review direction 1"):
		default:
			t.Error("unexpected review stage")
		}
		delta, _ := json.Marshal(reply)
		fmt.Fprintf(w, "data: "+`{"type":"response.output_text.delta","delta":%s}`+"\n\ndata: "+`{"type":"response.completed","response":{}}`+"\n\n", delta)
	}))
	defer server.Close()
	client := &llm.Client{Provider: llm.Provider{Name: "magpie", Protocol: llm.ProtocolOpenAIResponses, BaseURL: server.URL, InstanceID: "mock"}, HTTPClient: server.Client()}
	opts := Options{Input: surveyTestInput(t), Model: model, Client: client, Plan: "survey", Language: "en", Checkpoints: NewCheckpointStore(t.TempDir())}
	res, err := Run(t.Context(), opts)
	var quota *llm.HTTPError
	var incomplete *IncompleteRetryableError
	if !errors.As(err, &incomplete) || !errors.As(err, &quota) || !quota.IsQuotaExhausted() || !quota.RetryAfterAt.Equal(reset) || llm.IsTransientError(err) ||
		res.Coverage == nil || res.Coverage.Status != store.CoveragePartial || res.Coverage.CompletedDirections != 1 || res.Coverage.FailedDirections != 1 ||
		res.Assessment == nil || res.Assessment.Verdict != finding.AssessmentNeedsDecision {
		t.Fatalf("quota=%+v assessment=%+v coverage=%+v err=%v", quota, res.Assessment, res.Coverage, err)
	}
	mu.Lock()
	if calls != 4 || secondDirection != 1 {
		t.Errorf("unexpected quota replay: requests=%d direction 2=%d", calls, secondDirection)
	}
	recovered = true
	mu.Unlock()
	// A later explicit attempt can reuse completed work and the original plan.
	next, err := Run(t.Context(), opts)
	mu.Lock()
	defer mu.Unlock()
	if err != nil || calls != 5 || secondDirection != 2 || next.Coverage == nil || next.Coverage.Status != store.CoverageComplete || next.Coverage.ReusedDirections != 1 ||
		next.Assessment == nil || next.Assessment.Verdict != finding.AssessmentApproved {
		t.Fatalf("retry: requests=%d assessment=%+v coverage=%+v err=%v", calls, next.Assessment, next.Coverage, err)
	}
}
