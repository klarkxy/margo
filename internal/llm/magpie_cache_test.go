package llm

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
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

func TestMagpieRefreshWinsOverOlderInflightRead(t *testing.T) {
	ResetMagpieCache()
	t.Cleanup(ResetMagpieCache)
	started, release := make(chan struct{}), make(chan struct{})
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if hits.Add(1) == 1 {
			close(started)
			<-release
			_, _ = w.Write([]byte(`{"data":[{"id":"old","tool_call":true}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"new","tool_call":true}]}`))
	}))
	defer server.Close()
	provider := Provider{Name: "magpie", BaseURL: server.URL}
	done := make(chan struct{})
	go func() {
		defer close(done)
		models, err := ListProviderModels(t.Context(), provider, false)
		if err != nil || len(models) != 1 || models[0].ID != "old" {
			t.Errorf("first caller: %v, %v", models, err)
		}
	}()
	<-started
	fresh, err := ListProviderModels(t.Context(), provider, true)
	close(release)
	<-done
	if err != nil || len(fresh) != 1 || fresh[0].ID != "new" {
		t.Fatalf("refresh: %v, %v", fresh, err)
	}
	cached, err := ListProviderModels(t.Context(), provider, false)
	if err != nil || len(cached) != 1 || cached[0].ID != "new" || hits.Load() != 2 {
		t.Fatalf("stale writeback: %v, %v, calls %d", cached, err, hits.Load())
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

	failRefresh.Store(true)
	if _, err := ClientForModel(context.Background(), cfg, "magpie/model-b"); err == nil {
		t.Fatal("expected error when penetration refresh fails and protocol is unset")
	}

	resolved, err := ClientForModel(context.Background(), cfgWithProto, "magpie/model-b")
	if err != nil {
		t.Fatalf("expected warning with explicit protocol, got error: %v", err)
	}
	if len(resolved.Warnings) == 0 {
		t.Fatal("expected warning when penetration refresh fails with explicit protocol")
	}
}

func TestMagpieCatalogFollowsInstanceAndIsolatesPublicSlices(t *testing.T) {
	ResetMagpieCache()
	t.Cleanup(ResetMagpieCache)
	var hits atomic.Int32
	var instance atomic.Int32
	instance.Store(1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/hello":
			fmt.Fprintf(w, `{"name":"magpie","instance_id":"instance-%d"}`, instance.Load())
		case "/v1/models":
			hits.Add(1)
			fmt.Fprintf(w, `{"data":[{"id":"test","tool_call":true,"context_window":%d,"native_endpoints":["/v1/messages"]},{"id":"test","tool_call":true,"context_window":9},{"id":"skip","tool_call":false}]}`, instance.Load()*100)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	p := Provider{Name: "magpie", BaseURL: srv.URL, InstanceID: "instance-1"}
	models, err := ListMagpieModels(t.Context(), p)
	if err != nil || len(models) != 2 || len(models[0].NativeEndpoints) != 1 {
		t.Fatalf("initial models %+v, %v", models, err)
	}
	models[0].ID = "changed"
	models[0].NativeEndpoints[0] = "changed"
	for _, i := range []int32{1, 2, 2} {
		instance.Store(i)
		p.InstanceID = fmt.Sprintf("instance-%d", i)
		catalog, err := listMagpieModelsFor(t.Context(), p, false, "test")
		item, ok := catalog.lookup("test")
		if err != nil || !ok || item.ID != "test" || item.ContextWindow != int(i)*100 || item.NativeEndpoints[0] != "/v1/messages" || hits.Load() != i {
			t.Fatalf("instance %d, entry %+v, %d hits, err=%v", i, item, hits.Load(), err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := ListMagpieModels(ctx, p); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled catalog read: %v", err)
	}
}

func TestMagpieCatalogConcurrentMissSharesRefresh(t *testing.T) {
	ResetMagpieCache()
	t.Cleanup(ResetMagpieCache)
	var hits atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch hits.Add(1) {
		case 1:
			fmt.Fprint(w, `{"data":[{"id":"old","tool_call":true}]}`)
			return
		case 2:
			close(started)
		}
		<-release
		fmt.Fprint(w, `{"data":[{"id":"old","tool_call":true},{"id":"new","tool_call":true,"context_window":10000}]}`)
	}))
	defer srv.Close()
	p := Provider{Name: "magpie", BaseURL: srv.URL}
	if _, err := ListMagpieModels(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			catalog, err := listMagpieModelsFor(t.Context(), p, false, "new")
			item, ok := catalog.lookup("new")
			if err != nil || !ok || item.ContextWindow != 10000 {
				t.Errorf("refresh returned %+v, %v", item, err)
			}
		})
	}
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Error("cold model did not initiate a refresh")
	}
	close(release)
	wg.Wait()
	if hits.Load() != 2 {
		t.Fatalf("expected 1 initial fetch and 1 refresh, got %d calls", hits.Load())
	}
}

func TestMagpieCatalogStopsAfterLastWaiterOrRejection(t *testing.T) {
	ResetMagpieCache()
	t.Cleanup(ResetMagpieCache)
	var hits atomic.Int32
	started, stopped := make(chan struct{}), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			close(started)
			select {
			case <-r.Context().Done():
				close(stopped)
			case <-time.After(4 * time.Second):
			}
			return
		}
		http.Error(w, "denied", http.StatusUnauthorized)
	}))
	defer srv.Close()
	p := Provider{Name: "magpie", BaseURL: srv.URL}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := ListMagpieModels(ctx, p); done <- err }()
	<-started
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("caller error: %v", err)
	}
	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("upstream read survived its last waiter")
	}
	_, err := ListMagpieModels(t.Context(), p)
	var status *HTTPError
	if !errors.As(err, &status) || status.StatusCode != 401 || hits.Load() != 2 {
		t.Fatalf("unexpected retry or cached failure: %d calls, %v", hits.Load(), err)
	}
}

func BenchmarkMagpieCatalogLookup(b *testing.B) {
	var source strings.Builder
	source.WriteString(`{"data":[`)
	for i := range 1200 {
		if i > 0 {
			source.WriteByte(',')
		}
		fmt.Fprintf(&source, `{"id":"model-%d","tool_call":true,"context_window":128000,"native_endpoints":["/v1/responses","/v1/chat/completions"]}`, i)
	}
	source.WriteString("]}")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(source.String())) }))
	defer server.Close()
	ResetMagpieCache()
	defer ResetMagpieCache()
	p := Provider{Name: "magpie", BaseURL: server.URL}
	const id = "model-1199"
	if _, err := ListMagpieModels(b.Context(), p); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		catalog, err := listMagpieModelsFor(b.Context(), p, false, id)
		item, ok := catalog.lookup(id)
		if err != nil || !ok || item.ContextWindow != 128000 {
			b.Fatal("lookup failed")
		}
	}
}
