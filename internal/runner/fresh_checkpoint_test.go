package runner

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/secret"
	"github.com/klarkxy/margo/internal/store"
)

// A fresh run holds one lease across candidates. Neither acquiring it nor
// publishing the v8 cutoff is a successful save for the engine's handoff.
func TestExecuteReviewFreshPendingAcrossFailedSaveAndFailover(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	t.Cleanup(store.SetConfigDirForTest(t.TempDir()))
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	secret.UseMemoryForTest(t)
	llm.ResetPoolCursorsForTest()
	ctx := review.TrackFreshCheckpoint(t.Context())
	dir := t.TempDir()
	checkpoints := review.NewCheckpointStore(dir)
	keyForRun := func() string {
		markers, err := filepath.Glob(filepath.Join(dir, ".*.finished"))
		if err != nil || len(markers) != 1 {
			t.Errorf("expected one stable input cutoff, got %v, err=%v", markers, err)
			return ""
		}
		return strings.TrimSuffix(strings.TrimPrefix(filepath.Base(markers[0]), "."), ".finished")
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		plan := strings.Contains(body, "plan the review")
		switch {
		case strings.HasPrefix(r.URL.Path, "/last/"):
			if review.FreshCheckpointPending(ctx) || !strings.Contains(body, "persisted survey") || strings.Contains(body, "unsaved survey") {
				t.Error("final candidate did not resume the saved survey")
			}
			if plan {
				writeOpenAIChatTextSSE(w, `{"directions":[{"name":"only","focus":"f","questions":["q?"]}]}`, 20, 10)
			} else {
				if !strings.Contains(body, "review direction 1") {
					t.Error("final candidate repeated survey")
				}
				writeOpenAIChatTextSSE(w, `{"findings":[]}`, 20, 10)
			}
		case plan:
			http.Error(w, `{"error":{"message":"quota exceeded"}}`, http.StatusPaymentRequired)
		case strings.HasPrefix(r.URL.Path, "/first/"):
			// Fail only the atomic JSON publication after the cutoff exists.
			if err := os.Mkdir(filepath.Join(dir, keyForRun()+".json"), 0700); err != nil {
				t.Error(err)
			}
			writeOpenAIChatTextSSE(w, "unsaved survey", 20, 10)
		default:
			if !review.FreshCheckpointPending(ctx) {
				t.Error("failed save consumed fresh intent")
			}
			writeOpenAIChatTextSSE(w, "persisted survey", 20, 10)
		}
	}))
	defer server.Close()
	cfg := store.DefaultConfig()
	off := false
	cfg.ConservativeFilter = &off
	cfg.Concurrency = 1
	for _, name := range []string{"first", "second", "last"} {
		if err := secret.Set(name, "sk-test"); err != nil {
			t.Fatal(err)
		}
		cfg.Providers = append(cfg.Providers, store.ProviderConfig{Name: name, Protocol: store.ProtocolOpenAIChat, BaseURL: server.URL + "/" + name + "/v1"})
	}
	cfg.Pools = map[string]store.PoolConfig{"fresh": {Strategy: store.PoolStrategyFailover, Models: []string{"first/m1", "second/m2", "last/m3"}}}
	var failed []string
	_, err := ExecuteReview(ctx, cfg, ReviewOptions{Model: "@fresh", Plan: "survey", Fresh: true, Checkpoints: checkpoints, Stderr: io.Discard,
		OnFailover: func(model string, _ error) {
			failed = append(failed, model)
			key := keyForRun()
			if release, err := store.AcquireCheckpoint(dir, key); !errors.Is(err, store.ErrCheckpointBusy) {
				if release != nil {
					release()
				}
				t.Fatalf("lease gap after %s: %v", model, err)
			}
			if model == "first/m1" {
				if !review.FreshCheckpointPending(ctx) {
					t.Fatal("failed save consumed fresh intent")
				}
				if err := os.Remove(filepath.Join(dir, key+".json")); err != nil {
					t.Fatal(err)
				}
				return
			}
			cp, err := checkpoints.Load(key)
			if err != nil || cp == nil || cp.SurveyText != "persisted survey" || review.FreshCheckpointPending(ctx) {
				t.Fatalf("successful save did not transfer ownership: %v", err)
			}
		},
	}, multiFileSurveyInput(t))
	if err != nil || strings.Join(failed, ",") != "first/m1,second/m2" || review.FreshCheckpointPending(ctx) {
		t.Fatalf("failovers=%v pending=%t err=%v", failed, review.FreshCheckpointPending(ctx), err)
	}
	release, err := store.AcquireCheckpoint(dir, keyForRun())
	if err != nil {
		t.Fatalf("lease survived run: %v", err)
	}
	release()
}
