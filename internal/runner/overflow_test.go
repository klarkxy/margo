package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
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

func writeChatContent(w http.ResponseWriter, content string) {
	data, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": content}}}})
	w.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", data)
}

func lastUserText(r *http.Request) string {
	body, _ := io.ReadAll(r.Body)
	var payload struct {
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	_ = json.Unmarshal(body, &payload)
	if len(payload.Messages) == 0 {
		return ""
	}
	return string(payload.Messages[len(payload.Messages)-1].Content)
}

func streamDirectionUntilBackup(t *testing.T, w http.ResponseWriter, r *http.Request, backupSawDirection <-chan struct{}) {
	t.Helper()
	// Open the launch gate with a content delta, but keep the only home
	// slot busy until the sibling direction reaches the backup.
	const delta = `data: {"choices":[{"delta":{"content":%q}}]}` + "\n\n"
	w.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprintf(w, delta, `{"findings":`)
	if err := http.NewResponseController(w).Flush(); err != nil {
		t.Errorf("flush first direction delta: %v", err)
		return
	}
	select {
	case <-backupSawDirection:
	case <-r.Context().Done():
		return
	case <-time.After(5 * time.Second):
		t.Error("timed out waiting for backup to receive a review direction")
	}
	fmt.Fprintf(w, delta, `[]}`)
	fmt.Fprint(w, "data: [DONE]\n\n")
}

func TestExecuteReviewOverflowsDirectionsToIdlePoolMember(t *testing.T) {
	t.Cleanup(store.SetConfigDirForTest(t.TempDir()))
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	secret.UseMemoryForTest(t)
	llm.ResetPoolCursorsForTest()

	backupSawDirection := make(chan struct{})
	var once sync.Once
	var backupDirections atomic.Int32
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		text := lastUserText(r)
		switch {
		case strings.Contains(text, "plan the review"):
			writeChatContent(w, `{"directions":[{"name":"first","focus":"f","questions":["q"]},{"name":"second","focus":"f","questions":["q"]}]}`)
		case strings.Contains(text, "review direction"):
			streamDirectionUntilBackup(t, w, r, backupSawDirection)
		default:
			writeChatContent(w, "survey facts")
		}
	}))
	defer primary.Close()
	backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(lastUserText(r), "review direction") {
			backupDirections.Add(1)
			once.Do(func() { close(backupSawDirection) })
		}
		writeChatContent(w, `{"findings":[]}`)
	}))
	defer backup.Close()
	for _, name := range []string{"primary", "backup"} {
		if err := secret.Set(name, "sk-"+name); err != nil {
			t.Fatal(err)
		}
	}

	cfg := store.DefaultConfig()
	cfg.Providers = []store.ProviderConfig{
		{Name: "primary", Protocol: store.ProtocolOpenAIChat, BaseURL: primary.URL + "/v1"},
		{Name: "backup", Protocol: store.ProtocolOpenAIChat, BaseURL: backup.URL + "/v1"},
	}
	cfg.Models = map[string]store.ModelSettings{"primary/deepseek-v4.1-flash": {MaxConcurrency: 1}}
	cfg.Pools = map[string]store.PoolConfig{
		"daily": {Models: []string{"primary/deepseek-v4.1-flash", "backup/glm-5.3-flash"}, Overflow: true},
	}
	var files []*diff.File
	for _, name := range []string{"a.go", "b.go", "c.go", "d.go"} {
		files = append(files, &diff.File{Path: name, Status: diff.StatusModified, Added: 1, Hunks: []*diff.Hunk{{HeadStart: 1, HeadCount: 1, Lines: []diff.Line{{Kind: diff.LineAdded, Text: "package x", HeadLine: 1}}}}})
	}
	repoDir := t.TempDir()
	input := &source.ReviewInput{Mode: source.ModeWorktree, RepoDir: repoDir, MainDir: repoDir, Diff: &diff.Set{Files: files}}

	var failovers []string
	var stderr bytes.Buffer
	var homeSuccess, peerSuccess atomic.Int32
	ctx := review.WithEndpointAuth(t.Context(), func(endpoint string, success bool) {
		switch {
		case success && endpoint == "primary/deepseek-v4.1-flash":
			homeSuccess.Add(1)
		case success && endpoint == "backup/glm-5.3-flash":
			peerSuccess.Add(1)
		default:
			t.Errorf("unexpected request outcome for %s: success=%v", endpoint, success)
		}
	})
	res, err := ExecuteReview(ctx, cfg, ReviewOptions{
		Model:      "@daily",
		Plan:       "survey",
		Stderr:     &stderr,
		OnFailover: func(model string, err error) { failovers = append(failovers, model) },
	}, input)
	if err != nil {
		t.Fatalf("ExecuteReview: %v\nstderr:\n%s", err, stderr.String())
	}
	if res.Model != "primary/deepseek-v4.1-flash" || len(failovers) != 0 {
		t.Fatalf("model=%q failovers=%v", res.Model, failovers)
	}
	if homeSuccess.Load() != 3 || peerSuccess.Load() != 1 {
		t.Fatalf("successful turns: home=%d peer=%d", homeSuccess.Load(), peerSuccess.Load())
	}
	if backupDirections.Load() != 1 {
		t.Fatalf("backup directions = %d, want 1", backupDirections.Load())
	}
	spilled := 0
	for _, a := range res.Agents {
		if a.Model == "backup/glm-5.3-flash" {
			spilled++
		}
	}
	if spilled != 1 {
		t.Fatalf("agents = %+v", res.Agents)
	}
}

func TestExecuteReviewWithoutOverflowKeepsOneModel(t *testing.T) {
	t.Cleanup(store.SetConfigDirForTest(t.TempDir()))
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	secret.UseMemoryForTest(t)
	llm.ResetPoolCursorsForTest()

	var backupCalls atomic.Int32
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		text := lastUserText(r)
		if strings.Contains(text, "plan the review") {
			writeChatContent(w, `{"directions":[{"name":"first","focus":"f","questions":["q"]},{"name":"second","focus":"f","questions":["q"]}]}`)
			return
		}
		writeChatContent(w, `{"findings":[]}`)
	}))
	defer primary.Close()
	backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backupCalls.Add(1)
		writeChatContent(w, `{"findings":[]}`)
	}))
	defer backup.Close()
	for _, name := range []string{"primary", "backup"} {
		if err := secret.Set(name, "sk-"+name); err != nil {
			t.Fatal(err)
		}
	}
	cfg := store.DefaultConfig()
	cfg.Providers = []store.ProviderConfig{
		{Name: "primary", Protocol: store.ProtocolOpenAIChat, BaseURL: primary.URL + "/v1"},
		{Name: "backup", Protocol: store.ProtocolOpenAIChat, BaseURL: backup.URL + "/v1"},
	}
	cfg.Models = map[string]store.ModelSettings{"primary/deepseek-v4.1-flash": {MaxConcurrency: 1}}
	cfg.Pools = map[string]store.PoolConfig{
		"daily": {Models: []string{"primary/deepseek-v4.1-flash", "backup/glm-5.3-flash"}},
	}
	var files []*diff.File
	for _, name := range []string{"a.go", "b.go", "c.go", "d.go"} {
		files = append(files, &diff.File{Path: name, Status: diff.StatusModified, Added: 1, Hunks: []*diff.Hunk{{HeadStart: 1, HeadCount: 1, Lines: []diff.Line{{Kind: diff.LineAdded, Text: "package x", HeadLine: 1}}}}})
	}
	repoDir := t.TempDir()
	input := &source.ReviewInput{Mode: source.ModeWorktree, RepoDir: repoDir, MainDir: repoDir, Diff: &diff.Set{Files: files}}
	res, err := ExecuteReview(context.Background(), cfg, ReviewOptions{Model: "@daily", Plan: "survey"}, input)
	if err != nil {
		t.Fatal(err)
	}
	if backupCalls.Load() != 0 || res.Model != "primary/deepseek-v4.1-flash" {
		t.Fatalf("backup calls=%d model=%q", backupCalls.Load(), res.Model)
	}
}

func TestExecuteReviewOverflowMemberFailureContinuesOnHealthyHome(t *testing.T) {
	t.Cleanup(store.SetConfigDirForTest(t.TempDir()))
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	secret.UseMemoryForTest(t)
	llm.ResetPoolCursorsForTest()

	backupSawDirection := make(chan struct{})
	var once sync.Once
	var primaryDirections atomic.Int32
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		text := lastUserText(r)
		switch {
		case strings.Contains(text, "plan the review"):
			writeChatContent(w, `{"directions":[{"name":"first","focus":"f","questions":["q"]},{"name":"second","focus":"f","questions":["q"]}]}`)
		case strings.Contains(text, "review direction"):
			if primaryDirections.Add(1) == 1 {
				streamDirectionUntilBackup(t, w, r, backupSawDirection)
				return
			}
			writeChatContent(w, `{"findings":[]}`)
		default:
			writeChatContent(w, "survey facts")
		}
	}))
	defer primary.Close()
	backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(lastUserText(r), "review direction") {
			once.Do(func() { close(backupSawDirection) })
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":{"message":"upstream overloaded"}}`))
	}))
	defer backup.Close()
	for _, name := range []string{"primary", "backup"} {
		if err := secret.Set(name, "sk-"+name); err != nil {
			t.Fatal(err)
		}
	}

	cfg := store.DefaultConfig()
	cfg.Providers = []store.ProviderConfig{
		{Name: "primary", Protocol: store.ProtocolOpenAIChat, BaseURL: primary.URL + "/v1"},
		{Name: "backup", Protocol: store.ProtocolOpenAIChat, BaseURL: backup.URL + "/v1"},
	}
	cfg.Models = map[string]store.ModelSettings{"primary/deepseek-v4.1-flash": {MaxConcurrency: 1}}
	cfg.Pools = map[string]store.PoolConfig{
		"daily": {Models: []string{"primary/deepseek-v4.1-flash", "backup/glm-5.3-flash"}, Overflow: true},
	}
	var files []*diff.File
	for _, name := range []string{"a.go", "b.go", "c.go", "d.go"} {
		files = append(files, &diff.File{Path: name, Status: diff.StatusModified, Added: 1, Hunks: []*diff.Hunk{{HeadStart: 1, HeadCount: 1, Lines: []diff.Line{{Kind: diff.LineAdded, Text: "package x", HeadLine: 1}}}}})
	}
	repoDir := t.TempDir()
	input := &source.ReviewInput{Mode: source.ModeWorktree, RepoDir: repoDir, MainDir: repoDir, Diff: &diff.Set{Files: files}}

	var failovers []string
	res, err := ExecuteReview(context.Background(), cfg, ReviewOptions{
		Model:      "@daily",
		Plan:       "survey",
		OnFailover: func(model string, err error) { failovers = append(failovers, model) },
	}, input)
	if err != nil {
		t.Fatalf("ExecuteReview failed when only overflow member returned 503: %v", err)
	}
	if res.Model != "primary/deepseek-v4.1-flash" {
		t.Fatalf("res.Model = %q, want healthy primary/deepseek-v4.1-flash", res.Model)
	}
	if len(failovers) != 1 || failovers[0] != "backup/glm-5.3-flash" {
		t.Fatalf("failovers = %v, want only [backup/glm-5.3-flash]", failovers)
	}
	if primaryDirections.Load() != 2 {
		t.Fatalf("primaryDirections = %d, want 2 (second retried on healthy home)", primaryDirections.Load())
	}
}

func TestOverflowRejectionRetriesIncompleteRecheckOnHealthyHome(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	t.Cleanup(store.SetConfigDirForTest(t.TempDir()))
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	secret.UseMemoryForTest(t)
	for _, name := range []string{"primary", "backup"} {
		if err := secret.Set(name, "test-key"); err != nil {
			t.Fatal(err)
		}
	}
	var directions, rechecks, spill atomic.Int32
	backupStarted := make(chan struct{})
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		task := lastUserText(r)
		switch {
		case strings.Contains(task, "plan the review"):
			writeChatContent(w, `{"directions":[{"name":"first","focus":"f","questions":["q"]},{"name":"second","focus":"f","questions":["q"]}]}`)
		case strings.Contains(task, "review direction"):
			if directions.Add(1) == 1 {
				// Release the launch gate but retain the only home slot until
				// the sibling direction is actually running on overflow.
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: "+`{"choices":[{"delta":{"content":"{\"findings\":[]}"}}]}`+"\n\n")
				w.(http.Flusher).Flush()
				select {
				case <-backupStarted:
				case <-r.Context().Done():
					return
				}
				fmt.Fprint(w, "data: [DONE]\n\n")
				return
			}
			writeChatContent(w, `{"findings":[]}`)
		case strings.Contains(task, "rechecker"):
			if rechecks.Add(1) == 1 {
				writeChatContent(w, `{"rechecks":[]}`)
			} else {
				writeChatContent(w, `{"rechecks":[{"id":"f1","status":"open"}]}`)
			}
		default:
			writeChatContent(w, "survey facts")
		}
	}))
	defer primary.Close()
	backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		if spill.Add(1) == 1 {
			close(backupStarted)
		}
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}))
	defer backup.Close()
	const home, spare = "primary/deepseek-v4.1-flash", "backup/glm-5.3-flash"
	cfg := store.DefaultConfig()
	cfg.Providers = []store.ProviderConfig{
		{Name: "primary", Protocol: store.ProtocolOpenAIChat, BaseURL: primary.URL + "/v1"},
		{Name: "backup", Protocol: store.ProtocolOpenAIChat, BaseURL: backup.URL + "/v1"},
	}
	cfg.Models = map[string]store.ModelSettings{home: {MaxConcurrency: 1}}
	cfg.Pools = map[string]store.PoolConfig{"daily": {Models: []string{home, spare}, Strategy: store.PoolStrategyFailover, Overflow: true}}
	input := multiFileSurveyInput(t)
	input.Prior = []source.PriorFinding{{Finding: postTestFinding()}}
	var failed []string
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	res, err := ExecuteReview(ctx, cfg, ReviewOptions{
		Model: "@daily", Plan: "survey", RetriesRemaining: 1,
		// Run the recheck on home after both reviewer slots are released.
		RefreshPrior: func(context.Context) ([]source.PriorFinding, error) { return input.Prior, nil },
		OnFailover:   func(model string, err error) { failed = append(failed, model) },
	}, input)
	if err != nil || res.Model != home || len(failed) != 1 || failed[0] != spare || spill.Load() < 1 ||
		res.Coverage == nil || res.Coverage.ReusedDirections < 1 || res.Coverage.ReusedDirections+res.Coverage.CompletedDirections != 2 ||
		directions.Load() != 2 || rechecks.Load() != 2 || len(res.Rechecks) != 1 || res.Rechecks[0].ExecutionFailed || res.Rechecks[0].Status != "open" {
		t.Fatalf("model=%q failed=%v spill=%d home directions=%d rechecks=%d result=%+v err=%v", res.Model, failed, spill.Load(), directions.Load(), rechecks.Load(), res.Rechecks, err)
	}
}
