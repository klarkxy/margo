package llm

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/store"
)

func TestListMagpieModelsSingleflightCancelIsolation(t *testing.T) {
	ResetMagpieCache()
	defer ResetMagpieCache()

	started := make(chan struct{})
	release := make(chan struct{})
	var hits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			if hits.Add(1) == 1 {
				close(started)
				<-release
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"gpt-5","tool_call":true,"context_window":128000,"native_endpoints":["/v1/responses"]}]}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	provider := Provider{Name: "magpie", BaseURL: srv.URL, APIKey: "k"}
	ctx1, cancel1 := context.WithCancel(context.Background())

	var wg sync.WaitGroup
	var err1, err2 error
	var models2 []MagpieModel

	wg.Add(2)
	go func() {
		defer wg.Done()
		_, err1 = ListMagpieModels(ctx1, provider)
	}()
	<-started
	go func() {
		defer wg.Done()
		models2, err2 = ListMagpieModels(context.Background(), provider)
	}()
	// Give caller 2 time to join the in-flight call, then cancel caller 1.
	time.Sleep(30 * time.Millisecond)
	cancel1()
	close(release)
	wg.Wait()

	if err1 == nil {
		t.Fatal("expected caller 1 to receive context cancellation error")
	}
	if err2 != nil {
		t.Fatalf("caller 2 failed after caller 1 canceled: %v", err2)
	}
	if len(models2) != 1 || models2[0].ID != "gpt-5" {
		t.Fatalf("unexpected models2: %+v", models2)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected 1 HTTP request, got %d", hits.Load())
	}
}

func TestResetMagpieCachePreventsStaleWriteback(t *testing.T) {
	ResetMagpieCache()
	defer ResetMagpieCache()

	started := make(chan struct{})
	release := make(chan struct{})
	var hits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			close(started)
			<-release
			_, _ = w.Write([]byte(`{"data":[{"id":"stale-model","tool_call":true,"context_window":1000}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"fresh-model","tool_call":true,"context_window":2000}]}`))
	}))
	defer srv.Close()

	provider := Provider{Name: "magpie", BaseURL: srv.URL, APIKey: "k"}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = ListMagpieModels(context.Background(), provider)
	}()
	<-started
	ResetMagpieCache()
	close(release)
	<-done

	models, err := ListMagpieModels(context.Background(), provider)
	if err != nil {
		t.Fatalf("second ListMagpieModels failed: %v", err)
	}
	if len(models) != 1 || models[0].ID != "fresh-model" {
		t.Fatalf("got %+v, want fresh-model (stale writeback should be ignored)", models)
	}
}

func TestClientForModelMagpieMissAndPenetrationError(t *testing.T) {
	ResetMagpieCache()
	defer ResetMagpieCache()
	origBackoff := listModelsRetryBackoff
	listModelsRetryBackoff = time.Millisecond
	defer func() { listModelsRetryBackoff = origBackoff }()

	var hits atomic.Int32
	var failRefresh atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Errorf("unexpected request to %s (doctor should not run on refresh error)", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		hits.Add(1)
		if failRefresh.Load() {
			http.Error(w, "upstream down", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"model-a","tool_call":true,"context_window":100000,"native_endpoints":["/v1/responses"]}]}`))
	}))
	defer srv.Close()

	cfg := store.Config{
		Providers: []store.ProviderConfig{
			{Name: "magpie", BaseURL: srv.URL},
		},
	}

	// 1. Cold miss for unknown model with explicit protocol should NOT issue a
	// duplicate penetration request because the initial fetch was already live.
	cfgWithProto := store.Config{
		Providers: []store.ProviderConfig{
			{Name: "magpie", BaseURL: srv.URL, Protocol: "openai-responses"},
		},
	}
	if _, err := ClientForModel(context.Background(), cfgWithProto, "magpie/unknown-cold"); err != nil {
		t.Fatalf("cold lookup with explicit protocol failed: %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("cold miss sent %d /v1/models requests, want 1", hits.Load())
	}

	// 2. Now cache is warm with model-a; looking up model-b triggers a
	// penetration refresh which fails with 500 -> must error (not run doctor).
	failRefresh.Store(true)
	if _, err := ClientForModel(context.Background(), cfg, "magpie/model-b"); err == nil {
		t.Fatal("expected error when penetration refresh fails and protocol is unset")
	}

	// 3. With explicit protocol, penetration refresh failure adds a warning.
	resolved, err := ClientForModel(context.Background(), cfgWithProto, "magpie/model-b")
	if err != nil {
		t.Fatalf("expected warning with explicit protocol, got error: %v", err)
	}
	if len(resolved.Warnings) == 0 {
		t.Fatal("expected warning when penetration refresh fails with explicit protocol")
	}
}
